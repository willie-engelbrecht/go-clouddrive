// Package core is the Go-CloudDrive client without a user interface: login,
// encryption keys and the sync engine's life cycle. The GUI and the headless
// mode both drive it.
package core

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"go-clouddrive/internal/client/apiclient"
	"go-clouddrive/internal/client/config"
	"go-clouddrive/internal/client/platform"
	"go-clouddrive/internal/client/state"
	"go-clouddrive/internal/client/stats"
	"go-clouddrive/internal/client/syncengine"
	"go-clouddrive/internal/shared/proto"
)

// Prompter asks the user for decisions during login.
type Prompter interface {
	// TrustCertificate asks whether to trust a server certificate that is
	// not signed by a known authority (e.g. self-signed).
	TrustCertificate(fingerprint string, changed bool) bool
	// NewPassphrase asks for a new encryption passphrase (first device).
	NewPassphrase() (string, error)
	// Passphrase asks for the existing passphrase; retry is true after a
	// wrong one. The recovery key is accepted in its place.
	Passphrase(retry bool) (string, error)
	// ShowRecoveryKey shows a new recovery key for the user to store.
	ShowRecoveryKey(key string)
}

var ErrNotLoggedIn = errors.New("not signed in")

// Status is the client status shown by the UI.
type Status struct {
	syncengine.Status
	LoggedIn bool
	Started  bool // the sync engine runs
	Root     string
}

type Client struct {
	Cfg   *config.Config
	State *state.DB
	Stats *stats.Stats
	Log   *slog.Logger

	// OnStatus is called whenever the status changes.
	OnStatus func(Status)
	// OnUntrustedCert is called, on a goroutine of its own and once per
	// certificate, when the server's certificate is no longer trusted while
	// signed in: changed if it is not the pinned one, as after a reinstall
	// of the server. The UI asks the user and calls TrustCertificate.
	OnUntrustedCert func(fingerprint string, changed bool)

	refreshMu sync.Mutex // one refreshSpaces at a time
	vaultMu   sync.Mutex // one unlock or lock of vaults at a time

	// runMu serialises starting and stopping the engine: two engines must
	// never work on the sync folder at once. It is taken before mu.
	runMu sync.Mutex

	mu       sync.Mutex
	api      *apiclient.Client
	secrets  *config.Secrets
	spaces   []proto.Space
	unlocked map[int64][]byte // keys of the vaults that are open; never stored
	engine   *syncengine.Engine
	stopSamp chan struct{}
	closed   chan struct{}

	// askedMu guards asked; untrusted runs inside requests, some of them
	// made with mu held.
	askedMu sync.Mutex
	asked   string // the certificate OnUntrustedCert was last called for
}

// Open loads the configuration and local state from dir.
func Open(dir string, log *slog.Logger) (*Client, error) {
	cfg, err := config.Load(dir)
	if err != nil {
		return nil, err
	}
	st, err := state.Open(filepath.Join(dir, "state.db"))
	if err != nil {
		return nil, err
	}
	sec, err := cfg.LoadSecrets()
	if err != nil {
		st.Close()
		return nil, err
	}
	c := &Client{Cfg: cfg, State: st, Stats: stats.New(), Log: log, secrets: sec, unlocked: map[int64][]byte{},
		stopSamp: make(chan struct{}), closed: make(chan struct{})}
	c.Stats.TotalUp.Store(st.GetInt("total_up"))
	c.Stats.TotalDown.Store(st.GetInt("total_down"))
	go c.Stats.RunSampler(c.stopSamp)
	go c.persistTotals()
	if c.LoggedIn() {
		if c.api, err = apiclient.New(cfg.ServerURL, cfg.PinnedCertSHA256); err != nil {
			return nil, err
		}
		c.api.SetSession(sec.Session)
		c.api.Counter = c.Stats
		c.api.OnUntrusted = c.untrusted
		c.ApplyLimits()
	}
	return c, nil
}

// ApplyLimits sets the speed limits from the configuration.
func (c *Client) ApplyLimits() {
	if api := c.API(); api != nil {
		api.SetLimits(c.Cfg.UploadLimitKBps, c.Cfg.DownloadLimitKBps)
	}
}

func (c *Client) persistTotals() {
	t := time.NewTicker(time.Minute)
	defer t.Stop()
	for {
		select {
		case <-c.closed:
			return
		case <-t.C:
			c.saveTotals()
		}
	}
}

func (c *Client) saveTotals() {
	c.State.SetInt("total_up", c.Stats.TotalUp.Load())
	c.State.SetInt("total_down", c.Stats.TotalDown.Load())
}

// Close stops syncing and releases the local database.
func (c *Client) Close() {
	c.lockNow()
	close(c.closed)
	close(c.stopSamp)
	c.saveTotals()
	c.State.Close()
}

// LoggedIn reports whether a session and keys are stored.
func (c *Client) LoggedIn() bool {
	return c.secrets.Session != "" && len(c.secrets.Keys) > 0 && c.Cfg.ServerURL != ""
}

// API returns the server client (nil when logged out).
func (c *Client) API() *apiclient.Client {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.api
}

// Login signs in with a username and an admin-issued token, then unlocks
// (or, on the first device, creates) the encryption keys.
func (c *Client) Login(ctx context.Context, serverURL, username, token string, p Prompter) error {
	c.lockNow()
	serverURL = strings.TrimRight(strings.TrimSpace(serverURL), "/")
	if !strings.Contains(serverURL, "://") {
		serverURL = "https://" + serverURL
	}
	pin := ""
	if serverURL == c.Cfg.ServerURL {
		pin = c.Cfg.PinnedCertSHA256
	}
	api, err := apiclient.New(serverURL, pin)
	if err != nil {
		return err
	}
	_, err = api.Ping(ctx)
	var untrusted *apiclient.UntrustedCertError
	if errors.As(err, &untrusted) {
		if !p.TrustCertificate(untrusted.Fingerprint, untrusted.Changed) {
			return errors.New("the server's certificate was not trusted")
		}
		pin = untrusted.Fingerprint
		if api, err = apiclient.New(serverURL, pin); err != nil {
			return err
		}
		_, err = api.Ping(ctx)
	}
	if err != nil {
		return fmt.Errorf("cannot reach %s: %w", serverURL, err)
	}

	host, _ := os.Hostname()
	resp, err := api.Login(ctx, proto.LoginRequest{Username: strings.TrimSpace(username), Token: strings.TrimSpace(token),
		DeviceName: host, OS: config.OSName(), DeviceKey: deviceKey(platform.MachineID(), c.Cfg.Dir(), strings.TrimSpace(username))})
	if err != nil {
		if apiclient.StatusOf(err) == http.StatusUnauthorized {
			return errors.New("wrong username or token")
		}
		return err
	}
	sec, err := c.unlockKeys(ctx, api, resp.Spaces, p)
	if err != nil {
		api.Logout(context.WithoutCancel(ctx))
		return err
	}

	// A different account or server: forget the old index.
	if c.Cfg.ServerURL != serverURL || !strings.EqualFold(c.Cfg.Username, username) {
		if err := c.State.Reset(); err != nil {
			return err
		}
	}
	c.Cfg.ServerURL, c.Cfg.Username, c.Cfg.DeviceID, c.Cfg.PinnedCertSHA256 = serverURL, strings.TrimSpace(username), resp.DeviceID, pin
	if err := c.Cfg.Save(); err != nil {
		return err
	}
	sec.Session = resp.Session
	if err := c.Cfg.SaveSecrets(sec); err != nil {
		return err
	}
	api.Counter = c.Stats
	api.OnUntrusted = c.untrusted
	c.mu.Lock()
	c.api, c.secrets, c.spaces = api, sec, resp.Spaces
	c.mu.Unlock()
	c.ApplyLimits()
	c.saveSpaces(resp.Spaces)
	c.Log.Info("signed in", "server", serverURL, "user", username, "device", resp.DeviceID)
	return nil
}

// untrusted passes a certificate the server's requests fail on to
// OnUntrustedCert, the first time it is seen.
func (c *Client) untrusted(u *apiclient.UntrustedCertError) {
	c.askedMu.Lock()
	seen := u.Fingerprint == c.asked
	c.asked = u.Fingerprint
	c.askedMu.Unlock()
	if seen {
		return
	}
	c.Log.Warn("the server's certificate is not trusted", "fingerprint", u.Fingerprint, "changed", u.Changed)
	if c.OnUntrustedCert != nil {
		go c.OnUntrustedCert(u.Fingerprint, u.Changed)
	}
}

// TrustCertificate pins fingerprint as the server's certificate, after the
// user accepted it, and syncs again with it.
func (c *Client) TrustCertificate(fingerprint string) error {
	c.runMu.Lock()
	defer c.runMu.Unlock()
	c.mu.Lock()
	old := c.api
	c.mu.Unlock()
	if old == nil {
		return ErrNotLoggedIn
	}
	api, err := apiclient.New(c.Cfg.ServerURL, fingerprint)
	if err != nil {
		return err
	}
	api.SetSession(c.secrets.Session)
	api.Counter = c.Stats
	api.OnUntrusted = c.untrusted
	c.Cfg.PinnedCertSHA256 = fingerprint
	if err := c.Cfg.Save(); err != nil {
		return err
	}
	c.stop()
	c.mu.Lock()
	c.api = api
	c.mu.Unlock()
	c.ApplyLimits()
	c.Log.Info("trusting the server's new certificate", "fingerprint", fingerprint)
	return c.start()
}

// deviceKey lets the server know this install when it signs in again (see
// proto.LoginRequest): a hash of the computer's ID, the config folder (two
// installs on one computer, such as two Windows users, are two devices) and
// the user. "" when the computer has no ID.
func deviceKey(machineID, cfgDir, username string) string {
	if machineID == "" {
		return ""
	}
	if abs, err := filepath.Abs(cfgDir); err == nil {
		cfgDir = abs
	}
	h := sha256.Sum256([]byte("gocd-device-v1\x00" + machineID + "\x00" + cfgDir + "\x00" + username))
	return hex.EncodeToString(h[:])
}

// Logout signs this device out. Local files are kept, except in vaults.
func (c *Client) Logout(ctx context.Context) error {
	c.lockNow()
	c.mu.Lock()
	api := c.api
	c.api, c.spaces = nil, nil
	c.secrets = config.NewSecrets()
	c.mu.Unlock()
	if api != nil {
		lctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		api.Logout(lctx)
		cancel()
	}
	c.Cfg.ClearSecrets()
	c.Cfg.DeviceID = 0
	c.Cfg.Save()
	c.notify()
	return c.State.Reset()
}

// Start begins syncing.
func (c *Client) Start() error {
	c.runMu.Lock()
	defer c.runMu.Unlock()
	return c.start()
}

func (c *Client) start() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.engine != nil {
		return nil
	}
	if !c.LoggedIn() || c.api == nil {
		return ErrNotLoggedIn
	}
	if c.spaces == nil {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		sp, err := c.api.Spaces(ctx)
		cancel()
		if apiclient.StatusOf(err) == http.StatusUnauthorized {
			go c.sessionRevoked()
			return errors.New("this device was signed out by the server")
		}
		if err != nil {
			// Offline: use the spaces known from last time and sync when back.
			sp = c.loadSpaces()
		} else {
			c.saveSpaces(sp)
		}
		c.spaces = sp
	}
	e, err := c.newEngine()
	if err != nil {
		return err
	}
	c.engine = e
	e.Start()
	c.Log.Info("sync started", "folder", e.Root())
	go c.notify()
	return nil
}

// newEngine prepares an engine for the current spaces and keys. Call with
// mu held.
func (c *Client) newEngine() (*syncengine.Engine, error) {
	for id := range c.unlocked {
		if !slices.ContainsFunc(c.spaces, func(sp proto.Space) bool { return sp.ID == id }) {
			c.forgetVault(id) // no longer a member
		}
	}
	var scs []syncengine.SpaceConfig
	for _, sp := range c.spaces {
		sc := syncengine.SpaceConfig{ID: sp.ID, Name: sp.Name, Kind: sp.Kind, Keys: c.secrets.Keys[sp.ID],
			KeyVersion: c.secrets.Current[sp.ID], ReadOnly: sp.ReadOnly, Vault: sp.Vault}
		if sp.Vault {
			sc.Keys, sc.KeyVersion = nil, 1
			if key := c.unlocked[sp.ID]; key != nil {
				sc.Keys = map[int64][]byte{1: bytes.Clone(key)} // forgetVault clears ours
			}
		}
		scs = append(scs, sc)
	}
	host, _ := os.Hostname()
	return syncengine.New(syncengine.Options{
		Root: c.Cfg.SyncDir, API: c.api, State: c.State, Stats: c.Stats, Spaces: scs, Excluded: c.Cfg.Excluded,
		UploadWorkers: c.Cfg.UploadWorkers, DownloadWorkers: c.Cfg.DownloadWorkers,
		DeviceName: host, Paused: c.Cfg.Paused, Logger: c.Log,
		OnStatus:       func(syncengine.Status) { c.notify() },
		OnUnauthorized: c.sessionRevoked,
		OnSpaces:       c.refreshSpaces,
		WriteShortcut: func(path string, vault int64) (string, error) {
			return platform.WriteVaultShortcut(path, c.Cfg.Dir(), vault)
		},
	})
}

// sessionRevoked handles a session the server no longer accepts.
func (c *Client) sessionRevoked() {
	c.Log.Warn("the server rejected this device's session; signing out")
	c.Logout(context.Background())
}

// Stop ends syncing (the session stays).
func (c *Client) Stop() {
	c.runMu.Lock()
	defer c.runMu.Unlock()
	c.stop()
}

// restart stops and starts syncing as one step: callers of Start, Stop or
// running wait for it instead of seeing syncing stopped in between.
func (c *Client) restart() error {
	c.runMu.Lock()
	defer c.runMu.Unlock()
	c.stop()
	return c.start()
}

// running reports whether syncing runs, after any restart under way.
func (c *Client) running() bool {
	c.runMu.Lock()
	defer c.runMu.Unlock()
	return c.Status().Started
}

func (c *Client) stop() {
	c.mu.Lock()
	e := c.engine
	c.engine = nil
	c.mu.Unlock()
	if e != nil {
		e.Stop()
		c.Log.Info("sync stopped")
		c.notify()
	}
}

// SetPaused pauses or resumes transfers; the choice survives restarts.
func (c *Client) SetPaused(p bool) {
	c.Cfg.Paused = p
	c.Cfg.Save()
	c.mu.Lock()
	e := c.engine
	c.mu.Unlock()
	if e != nil {
		e.SetPaused(p)
	}
	c.notify()
}

// Rescan triggers a full check of both sides.
func (c *Client) Rescan() {
	c.mu.Lock()
	e := c.engine
	c.mu.Unlock()
	if e != nil {
		e.RescanNow()
	}
}

func (c *Client) Status() Status {
	c.mu.Lock()
	e := c.engine
	c.mu.Unlock()
	s := Status{LoggedIn: c.LoggedIn(), Started: e != nil, Root: c.Cfg.SyncDir}
	if e != nil {
		s.Status = e.Status()
		s.Root = e.Root()
	} else if c.Cfg.Paused {
		s.State = syncengine.Paused
	}
	return s
}

func (c *Client) notify() {
	if c.OnStatus != nil {
		c.OnStatus(c.Status())
	}
}

// saveSpaces remembers the spaces for starting while offline.
func (c *Client) saveSpaces(sp []proto.Space) {
	if b, err := json.Marshal(sp); err == nil {
		c.State.SetMeta("spaces", string(b))
	}
}

func (c *Client) loadSpaces() []proto.Space {
	var sp []proto.Space
	json.Unmarshal([]byte(c.State.GetMeta("spaces")), &sp)
	if len(sp) == 0 {
		// From before spaces were saved: only the personal space existed.
		for id := range c.secrets.Keys {
			sp = append(sp, proto.Space{ID: id, Name: "My Drive", Kind: "personal", Role: "owner"})
		}
	}
	return sp
}
