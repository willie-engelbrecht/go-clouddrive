// Package core is the Go-CloudDrive client without a user interface: login,
// encryption keys and the sync engine's life cycle. The GUI and the headless
// mode both drive it.
package core

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"go-clouddrive/internal/client/apiclient"
	"go-clouddrive/internal/client/config"
	"go-clouddrive/internal/client/state"
	"go-clouddrive/internal/client/stats"
	"go-clouddrive/internal/client/syncengine"
	"go-clouddrive/internal/shared/gcrypto"
	"go-clouddrive/internal/shared/proto"
)

// Prompter asks the user for decisions during login.
type Prompter interface {
	// TrustCertificate asks whether to trust a server certificate that is
	// not signed by a known authority (e.g. self-signed).
	TrustCertificate(fingerprint string) bool
	// NewPassphrase asks for a new encryption passphrase (first device).
	NewPassphrase() (string, error)
	// Passphrase asks for the existing passphrase; retry is true after a
	// wrong one.
	Passphrase(retry bool) (string, error)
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

	mu       sync.Mutex
	api      *apiclient.Client
	secrets  *config.Secrets
	spaces   []proto.Space
	engine   *syncengine.Engine
	stopSamp chan struct{}
	closed   chan struct{}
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
	c := &Client{Cfg: cfg, State: st, Stats: stats.New(), Log: log, secrets: sec,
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
	}
	return c, nil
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
	c.Stop()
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
	c.Stop()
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
		if !p.TrustCertificate(untrusted.Fingerprint) {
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
		DeviceName: host, OS: config.OSName()})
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
	c.mu.Lock()
	c.api, c.secrets, c.spaces = api, sec, resp.Spaces
	c.mu.Unlock()
	c.Log.Info("signed in", "server", serverURL, "user", username, "device", resp.DeviceID)
	return nil
}

// unlockKeys asks for the passphrase and unwraps every space key version
// the server holds. On the first device it creates the master key, and it
// creates space keys where missing.
func (c *Client) unlockKeys(ctx context.Context, api *apiclient.Client, spaces []proto.Space, p Prompter) (*config.Secrets, error) {
	k, err := api.GetKeys(ctx)
	if err != nil {
		return nil, err
	}
	var master []byte
	upload := &proto.Keys{SpaceKeys: map[int64][]byte{}}
	if len(k.WrappedMasterKey) == 0 {
		pass, err := p.NewPassphrase()
		if err != nil {
			return nil, err
		}
		upload.Salt = gcrypto.NewSalt()
		master = gcrypto.NewKey()
		if upload.WrappedMasterKey, err = gcrypto.Wrap(gcrypto.DeriveKEK(pass, upload.Salt), master); err != nil {
			return nil, err
		}
	} else if master, err = unlockMaster(k, p); err != nil {
		return nil, err
	}
	sec := config.NewSecrets()
	sec.KeyEpoch = k.Epoch
	for _, sp := range spaces {
		cur := max(k.CurrentVersions[sp.ID], 1)
		sec.Current[sp.ID] = cur
		sec.Keys[sp.ID] = map[int64][]byte{}
		if vers := k.SpaceKeyVersions[sp.ID]; len(vers) > 0 {
			for v, w := range vers {
				key, err := gcrypto.Unwrap(master, w)
				if err != nil {
					return nil, fmt.Errorf("space %q: %w", sp.Name, err)
				}
				sec.Keys[sp.ID][v] = key
			}
			continue
		}
		key := gcrypto.NewKey()
		w, err := gcrypto.Wrap(master, key)
		if err != nil {
			return nil, err
		}
		upload.SpaceKeys[sp.ID] = w
		sec.Keys[sp.ID][cur] = key
	}
	if len(upload.WrappedMasterKey) > 0 || len(upload.SpaceKeys) > 0 {
		if err := api.PutKeys(ctx, upload); err != nil {
			if apiclient.StatusOf(err) == http.StatusConflict {
				return nil, errors.New("another device set up encryption at the same time; please sign in again")
			}
			return nil, err
		}
	}
	return sec, nil
}

// unlockMaster asks for the passphrase until it unwraps the master key.
func unlockMaster(k *proto.Keys, p Prompter) ([]byte, error) {
	for attempt := 0; ; attempt++ {
		if attempt == 5 {
			return nil, errors.New("wrong passphrase")
		}
		pass, err := p.Passphrase(attempt > 0)
		if err != nil {
			return nil, err
		}
		master, err := gcrypto.Unwrap(gcrypto.DeriveKEK(pass, k.Salt), k.WrappedMasterKey)
		if err == nil {
			return master, nil
		}
		if !errors.Is(err, gcrypto.ErrWrongKey) {
			return nil, err
		}
	}
}

// CheckKeys compares this device's keys with the server's. If the
// passphrase was changed on another device and this one lacks a key it now
// needs (after a re-encryption), it asks for the new passphrase and restarts
// syncing. It returns the change an administrator requested, if any
// ("passphrase" or "reencrypt").
func (c *Client) CheckKeys(ctx context.Context, p Prompter) (string, error) {
	c.mu.Lock()
	api, sec := c.api, c.secrets
	c.mu.Unlock()
	if api == nil {
		return "", ErrNotLoggedIn
	}
	k, err := api.GetKeys(ctx)
	if err != nil {
		return "", err
	}
	if k.Epoch == sec.KeyEpoch {
		return k.ChangeRequested, nil
	}
	if !missingKeys(k, sec) {
		// Only the passphrase changed: the keys this device holds still work.
		c.mu.Lock()
		c.secrets.KeyEpoch = k.Epoch
		err := c.Cfg.SaveSecrets(c.secrets)
		c.mu.Unlock()
		return k.ChangeRequested, err
	}
	c.Log.Info("encryption keys changed on another device; asking for the new passphrase")
	master, err := unlockMaster(k, p)
	if err != nil {
		return "", err
	}
	next := config.NewSecrets()
	next.Session, next.KeyEpoch = sec.Session, k.Epoch
	for sid, vers := range k.SpaceKeyVersions {
		next.Keys[sid] = map[int64][]byte{}
		next.Current[sid] = max(k.CurrentVersions[sid], 1)
		for v, w := range vers {
			key, err := gcrypto.Unwrap(master, w)
			if err != nil {
				return "", err
			}
			next.Keys[sid][v] = key
		}
	}
	if err := c.replaceSecrets(next); err != nil {
		return "", err
	}
	return k.ChangeRequested, nil
}

// missingKeys reports whether the server lists a space key version sec lacks.
func missingKeys(k *proto.Keys, sec *config.Secrets) bool {
	for sid, vers := range k.SpaceKeyVersions {
		for v := range vers {
			if sec.Keys[sid][v] == nil {
				return true
			}
		}
	}
	return false
}

// replaceSecrets stores new keys and restarts syncing with them.
func (c *Client) replaceSecrets(sec *config.Secrets) error {
	if err := c.Cfg.SaveSecrets(sec); err != nil {
		return err
	}
	c.mu.Lock()
	running := c.engine != nil
	c.secrets = sec
	c.mu.Unlock()
	if running {
		c.Stop()
		return c.Start()
	}
	return nil
}

// ChangePassphrase sets a new encryption passphrase, using the keys this
// device holds; the old passphrase is not needed. A new master key replaces
// the old one, so other devices ask for the new passphrase when they need a
// key they lack. With reencrypt, each space this user owns also gets a new
// key: new uploads use it, and the sync engine re-encrypts the existing
// files in the background.
func (c *Client) ChangePassphrase(ctx context.Context, pass string, reencrypt bool) error {
	c.mu.Lock()
	api, sec, spaces := c.api, c.secrets, c.spaces
	c.mu.Unlock()
	if api == nil {
		return ErrNotLoggedIn
	}
	if len(pass) < 8 {
		return errors.New("the passphrase needs at least 8 characters")
	}
	if spaces == nil {
		var err error
		if spaces, err = api.Spaces(ctx); err != nil {
			return err
		}
	}
	k, err := api.GetKeys(ctx)
	if err != nil {
		return err
	}
	if k.Epoch != sec.KeyEpoch && missingKeys(k, sec) {
		// Another device re-encrypted first: catch up before changing.
		return errors.New("the encryption keys were changed on another device; wait for this device to ask for the new passphrase, then try again")
	}
	next := config.NewSecrets()
	next.Session = sec.Session
	kc := &proto.KeyChange{Epoch: k.Epoch, Salt: gcrypto.NewSalt(), SpaceKeys: map[int64]map[int64][]byte{},
		CurrentVersions: map[int64]int64{}}
	master := gcrypto.NewKey()
	if kc.WrappedMasterKey, err = gcrypto.Wrap(gcrypto.DeriveKEK(pass, kc.Salt), master); err != nil {
		return err
	}
	for _, sp := range spaces {
		keys := map[int64][]byte{}
		for v, key := range sec.Keys[sp.ID] {
			keys[v] = key
		}
		cur := max(sec.Current[sp.ID], 1)
		if reencrypt && sp.Role == "owner" {
			cur++
			keys[cur] = gcrypto.NewKey()
		}
		kc.CurrentVersions[sp.ID] = cur
		kc.SpaceKeys[sp.ID] = map[int64][]byte{}
		for v, key := range keys {
			if kc.SpaceKeys[sp.ID][v], err = gcrypto.Wrap(master, key); err != nil {
				return err
			}
		}
		next.Keys[sp.ID], next.Current[sp.ID] = keys, cur
	}
	if err := api.ChangeKeys(ctx, kc); err != nil {
		if apiclient.StatusOf(err) == http.StatusConflict {
			return errors.New("the encryption keys were changed on another device meanwhile; try again in a minute")
		}
		return err
	}
	next.KeyEpoch = k.Epoch + 1
	c.Log.Info("encryption passphrase changed", "reencrypt", reencrypt)
	return c.replaceSecrets(next)
}

// Logout signs this device out. Local files are kept.
func (c *Client) Logout(ctx context.Context) error {
	c.Stop()
	c.mu.Lock()
	api := c.api
	c.api = nil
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
			// Offline: use the spaces we have keys for and sync when back.
			for id := range c.secrets.Keys {
				sp = append(sp, proto.Space{ID: id, Name: "My Drive", Kind: "personal"})
			}
		}
		c.spaces = sp
	}
	var scs []syncengine.SpaceConfig
	for _, sp := range c.spaces {
		scs = append(scs, syncengine.SpaceConfig{ID: sp.ID, Name: sp.Name, Kind: sp.Kind, Keys: c.secrets.Keys[sp.ID],
			KeyVersion: c.secrets.Current[sp.ID], ReadOnly: sp.ReadOnly})
	}
	host, _ := os.Hostname()
	e, err := syncengine.New(syncengine.Options{
		Root: c.Cfg.SyncDir, API: c.api, State: c.State, Stats: c.Stats, Spaces: scs,
		UploadWorkers: c.Cfg.UploadWorkers, DownloadWorkers: c.Cfg.DownloadWorkers,
		DeviceName: host, Paused: c.Cfg.Paused, Logger: c.Log,
		OnStatus:       func(syncengine.Status) { c.notify() },
		OnUnauthorized: c.sessionRevoked,
	})
	if err != nil {
		return err
	}
	c.engine = e
	e.Start()
	c.Log.Info("sync started", "folder", e.Root())
	go c.notify()
	return nil
}

// sessionRevoked handles a session the server no longer accepts.
func (c *Client) sessionRevoked() {
	c.Log.Warn("the server rejected this device's session; signing out")
	c.Logout(context.Background())
}

// Stop ends syncing (the session stays).
func (c *Client) Stop() {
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
