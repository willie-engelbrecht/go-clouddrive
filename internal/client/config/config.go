// Package config stores the client's settings and secrets.
package config

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
)

type Config struct {
	ServerURL        string `json:"server_url"`
	Username         string `json:"username"`
	DeviceID         int64  `json:"device_id"`
	PinnedCertSHA256 string `json:"pinned_cert_sha256,omitempty"` // hex SHA-256 of a trusted self-signed cert

	SyncDir         string `json:"sync_dir"`
	DriveLetter     string `json:"drive_letter,omitempty"` // Windows: letter older versions mapped; removed at start
	UploadWorkers   int    `json:"upload_workers"`
	DownloadWorkers int    `json:"download_workers"`
	AutoStart       bool   `json:"auto_start"`
	AutoUpdate      bool   `json:"auto_update"` // Windows: install new versions; Linux: say when one is available
	Paused          bool   `json:"paused"`

	UploadLimitKBps   int      `json:"upload_limit_kbps,omitempty"`   // 0 = unlimited
	DownloadLimitKBps int      `json:"download_limit_kbps,omitempty"` // 0 = unlimited
	Excluded          []string `json:"excluded,omitempty"`            // top-level folders not synced here (selective sync)

	// VaultLockMinutes locks vaults when the computer was not used for this
	// long; 0 never does.
	VaultLockMinutes int `json:"vault_lock_minutes"`

	// MustChangePassphrase is set after signing in with the recovery key:
	// the user has to choose a new passphrase.
	MustChangePassphrase bool `json:"must_change_passphrase,omitempty"`

	dir string
}

// DefaultDir is the per-user configuration directory.
func DefaultDir() string {
	d, err := os.UserConfigDir()
	if err != nil {
		d = os.TempDir()
	}
	return filepath.Join(d, "GoCloudDrive")
}

// DefaultSyncDir is the default local folder that is kept in sync.
func DefaultSyncDir() string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, "GoCloudDrive")
}

// Load reads dir/config.json, returning defaults if it does not exist.
func Load(dir string) (*Config, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	c := &Config{SyncDir: DefaultSyncDir(), UploadWorkers: 4, DownloadWorkers: 4, AutoStart: true, AutoUpdate: true, VaultLockMinutes: 15, dir: dir}
	b, err := os.ReadFile(filepath.Join(dir, "config.json"))
	if errors.Is(err, os.ErrNotExist) {
		return c, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(b, c); err != nil {
		return nil, err
	}
	c.dir = dir
	if c.UploadWorkers < 1 {
		c.UploadWorkers = 4
	}
	if c.DownloadWorkers < 1 {
		c.DownloadWorkers = 4
	}
	return c, nil
}

func (c *Config) Dir() string { return c.dir }

func (c *Config) Save() error {
	b, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	return writeFileAtomic(filepath.Join(c.dir, "config.json"), b, 0o600)
}

func writeFileAtomic(path string, data []byte, perm os.FileMode) error {
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, perm); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// Secrets are kept separately from the settings: the device session and the
// unwrapped space keys. They are stored in the OS keyring when available,
// otherwise in a file only the user can read.
type Secrets struct {
	Session string `json:"session"`
	// Keys holds each space's keys by version; Current the version new
	// uploads use; KeyEpoch the server's key epoch they belong to.
	Keys     map[int64]map[int64][]byte `json:"keys"`
	Current  map[int64]int64            `json:"current"`
	KeyEpoch int64                      `json:"key_epoch"`

	// Master is the unwrapped master key and WrappedMaster the server's
	// wrapped copy it came from (a different one means the passphrase changed
	// and Master is stale). PrivateKey opens space keys others shared.
	Master        []byte `json:"master,omitempty"`
	WrappedMaster []byte `json:"wrapped_master,omitempty"`
	PrivateKey    []byte `json:"private_key,omitempty"`

	// SpaceKeys is how versions before key versions stored the (version 1)
	// keys; read once and converted.
	SpaceKeys map[int64][]byte `json:"space_keys,omitempty"`
}

// NewSecrets returns empty secrets.
func NewSecrets() *Secrets {
	return &Secrets{Keys: map[int64]map[int64][]byte{}, Current: map[int64]int64{}}
}

const keyringService = "Go-CloudDrive"

func (c *Config) keyringUser() string { return c.dir }

func (c *Config) secretsFile() string { return filepath.Join(c.dir, "secrets.json") }

// LoadSecrets returns the stored secrets, or empty ones if none are stored.
func (c *Config) LoadSecrets() (*Secrets, error) {
	s := NewSecrets()
	raw, err := keyringGet(keyringService, c.keyringUser())
	if err != nil {
		b, ferr := os.ReadFile(c.secretsFile())
		if errors.Is(ferr, os.ErrNotExist) {
			return s, nil
		}
		if ferr != nil {
			return nil, ferr
		}
		raw = string(b)
	}
	if err := json.Unmarshal([]byte(raw), s); err != nil {
		return nil, err
	}
	if s.Keys == nil {
		s.Keys = map[int64]map[int64][]byte{}
	}
	if s.Current == nil {
		s.Current = map[int64]int64{}
	}
	for id, k := range s.SpaceKeys {
		if s.Keys[id] == nil {
			s.Keys[id] = map[int64][]byte{1: k}
			s.Current[id] = 1
		}
	}
	s.SpaceKeys = nil
	return s, nil
}

func (c *Config) SaveSecrets(s *Secrets) error {
	b, err := json.Marshal(s)
	if err != nil {
		return err
	}
	if err := keyringSet(keyringService, c.keyringUser(), string(b)); err == nil {
		os.Remove(c.secretsFile())
		return nil
	}
	return writeFileAtomic(c.secretsFile(), b, 0o600)
}

func (c *Config) ClearSecrets() {
	keyringDelete(keyringService, c.keyringUser())
	os.Remove(c.secretsFile())
}

// keyring hooks; replaced in keyring.go. Tests and platforms without a
// keyring use the file fallback.
var (
	keyringGet    = func(service, user string) (string, error) { return "", errors.New("no keyring") }
	keyringSet    = func(service, user, secret string) error { return errors.New("no keyring") }
	keyringDelete = func(service, user string) error { return nil }
)

// OSName is reported to the server at login.
func OSName() string { return runtime.GOOS + "/" + runtime.GOARCH }
