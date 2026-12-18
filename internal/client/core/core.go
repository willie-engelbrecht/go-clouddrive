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
	return c.secrets.Session != "" && len(c.secrets.SpaceKeys) > 0 && c.Cfg.ServerURL != ""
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
	keys, err := c.unlockKeys(ctx, api, resp.Spaces, p)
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
	sec := &config.Secrets{Session: resp.Session, SpaceKeys: keys}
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

func (c *Client) unlockKeys(ctx context.Context, api *apiclient.Client, spaces []proto.Space, p Prompter) (map[int64][]byte, error) {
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
	} else {
		for attempt := 0; ; attempt++ {
			if attempt == 5 {
				return nil, errors.New("wrong passphrase")
			}
			pass, err := p.Passphrase(attempt > 0)
			if err != nil {
				return nil, err
			}
			master, err = gcrypto.Unwrap(gcrypto.DeriveKEK(pass, k.Salt), k.WrappedMasterKey)
			if err == nil {
				break
			}
			if !errors.Is(err, gcrypto.ErrWrongKey) {
				return nil, err
			}
		}
	}
	out := map[int64][]byte{}
	for _, sp := range spaces {
		if w, ok := k.SpaceKeys[sp.ID]; ok {
			key, err := gcrypto.Unwrap(master, w)
			if err != nil {
				return nil, fmt.Errorf("space %q: %w", sp.Name, err)
			}
			out[sp.ID] = key
			continue
		}
		key := gcrypto.NewKey()
		w, err := gcrypto.Wrap(master, key)
		if err != nil {
			return nil, err
		}
		upload.SpaceKeys[sp.ID] = w
		out[sp.ID] = key
	}
	if len(upload.WrappedMasterKey) > 0 || len(upload.SpaceKeys) > 0 {
		if err := api.PutKeys(ctx, upload); err != nil {
			if apiclient.StatusOf(err) == http.StatusConflict {
				return nil, errors.New("another device set up encryption at the same time; please sign in again")
			}
			return nil, err
		}
	}
	return out, nil
}

// Logout signs this device out. Local files are kept.
func (c *Client) Logout(ctx context.Context) error {
	c.Stop()
	c.mu.Lock()
	api := c.api
	c.api = nil
	c.secrets = &config.Secrets{SpaceKeys: map[int64][]byte{}}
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
			for id := range c.secrets.SpaceKeys {
				sp = append(sp, proto.Space{ID: id, Name: "My Drive", Kind: "personal"})
			}
		}
		c.spaces = sp
	}
	var scs []syncengine.SpaceConfig
	for _, sp := range c.spaces {
		scs = append(scs, syncengine.SpaceConfig{ID: sp.ID, Name: sp.Name, Kind: sp.Kind, Key: c.secrets.SpaceKeys[sp.ID], ReadOnly: sp.ReadOnly})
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
