package core

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"go-clouddrive/internal/client/apiclient"
	"go-clouddrive/internal/client/syncengine"
	"go-clouddrive/internal/shared/gcrypto"
	"go-clouddrive/internal/shared/proto"
)

// Vaults: folders that need a password of their own. The key of an unlocked
// vault is only ever in memory (Client.unlocked), so vaults are locked
// whenever the client starts.

var (
	ErrWrongVaultPassword = errors.New("that password is not correct")
	errNoVaultRecovery    = errors.New("your recovery key cannot open vaults yet, because it was made by an older version; " +
		"create a new recovery key first (Settings, New recovery key)")
	errWrongRecovery = errors.New("this recovery key does not open this vault; if you made a new recovery key and have not " +
		"unlocked the vault since, use the previous one")
)

// Vault is a vault as the UI shows it.
type Vault struct {
	proto.Space
	Unlocked bool
	Folder   string // where its files are while it is unlocked
}

// Vaults lists the user's vaults.
func (c *Client) Vaults() []Vault {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []Vault
	for _, sp := range c.spaces {
		if sp.Vault {
			out = append(out, Vault{Space: sp, Unlocked: c.unlocked[sp.ID] != nil,
				Folder: filepath.Join(c.Cfg.SyncDir, filepath.FromSlash(syncengine.MountOf(c.State, sp.ID)))})
		}
	}
	return out
}

// AnyUnlocked reports whether a vault is open.
func (c *Client) AnyUnlocked() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.unlocked) > 0
}

func checkVaultPassword(password string) error {
	if len(password) < 8 {
		return errors.New("the password needs at least 8 characters")
	}
	return nil
}

// recoveryCopy seals a vault key to the public key of the recovery key.
func recoveryCopy(recoveryPub, key []byte) ([]byte, error) {
	s, err := gcrypto.Seal(recoveryPub, key)
	if err != nil {
		return nil, err
	}
	return append(bytes.Clone(recoveryPub), s...), nil
}

// CreateVault makes a new vault; it starts out locked.
func (c *Client) CreateVault(ctx context.Context, name, password string) (*proto.Space, error) {
	if err := checkVaultPassword(password); err != nil {
		return nil, err
	}
	api := c.API()
	if api == nil {
		return nil, ErrNotLoggedIn
	}
	k, err := api.GetKeys(ctx)
	if err != nil {
		return nil, err
	}
	if len(k.RecoveryPublicKey) == 0 || len(k.PublicKey) == 0 {
		return nil, errNoVaultRecovery
	}
	key := gcrypto.NewKey()
	req := proto.CreateShareRequest{Name: strings.TrimSpace(name), Vault: true}
	locked, err := gcrypto.LockKey(password, key)
	if err != nil {
		return nil, err
	}
	if req.WrappedKey, err = gcrypto.Seal(k.PublicKey, locked); err != nil {
		return nil, err
	}
	if req.Recovery, err = recoveryCopy(k.RecoveryPublicKey, key); err != nil {
		return nil, err
	}
	sp, err := api.CreateShare(ctx, req)
	if err != nil {
		return nil, err
	}
	if !sp.Vault {
		// A server from before vaults made a plain shared folder of it.
		api.DeleteShare(ctx, sp.ID)
		return nil, errors.New("the server does not support vaults yet; update it first")
	}
	c.refreshSpaces()
	return sp, nil
}

// lockedVaultKey fetches a vault's key as the server has it now: still
// locked by the vault's password.
func (c *Client) lockedVaultKey(k *proto.Keys, p Prompter, id int64) ([]byte, error) {
	sealed := k.SealedSpaceKeys[id][1]
	if sealed == nil {
		return nil, errors.New("you no longer have access to this vault")
	}
	c.mu.Lock()
	priv := c.secrets.PrivateKey
	c.mu.Unlock()
	if priv == nil {
		master, err := c.currentMaster(k, p)
		if err != nil {
			return nil, err
		}
		if priv, err = gcrypto.Unwrap(master, k.WrappedPrivateKey); err != nil {
			return nil, err
		}
	}
	return gcrypto.Open(priv, sealed)
}

// openVaultKey returns a vault's key, given its password or the recovery
// key. viaRecovery says which it was.
func (c *Client) openVaultKey(k *proto.Keys, p Prompter, id int64, password string) (key []byte, viaRecovery bool, err error) {
	locked, err := c.lockedVaultKey(k, p, id)
	if err != nil {
		return nil, false, err
	}
	key, err = gcrypto.UnlockKey(password, locked)
	if err == nil {
		return key, false, nil
	}
	if !errors.Is(err, gcrypto.ErrWrongKey) {
		return nil, false, err
	}
	rk, ok := gcrypto.NormalizeRecoveryKey(password)
	if !ok {
		return nil, false, ErrWrongVaultPassword
	}
	sealed := k.VaultRecovery[id]
	if len(sealed) <= gcrypto.KeySize {
		return nil, false, errWrongRecovery
	}
	_, priv := gcrypto.RecoveryKeyPair(rk)
	if key, err = gcrypto.Open(priv, sealed[gcrypto.KeySize:]); err != nil {
		return nil, false, errWrongRecovery
	}
	return key, true, nil
}

// UnlockVault opens a vault with its password, or the user's recovery key,
// and starts syncing it. With the recovery key viaRecovery is true: the
// password should then be changed. p asks for the passphrase in the rare
// case that this device does not hold the user's private key.
func (c *Client) UnlockVault(ctx context.Context, p Prompter, id int64, password string) (viaRecovery bool, err error) {
	c.vaultMu.Lock()
	defer c.vaultMu.Unlock()
	api := c.API()
	if api == nil {
		return false, ErrNotLoggedIn
	}
	if !c.Status().Started || c.Cfg.Paused {
		return false, errors.New("syncing is stopped or paused; start it first, so the vault's files can be fetched")
	}
	k, err := api.GetKeys(ctx)
	if err != nil {
		return false, fmt.Errorf("the server is needed to unlock a vault: %w", err)
	}
	key, viaRecovery, err := c.openVaultKey(k, p, id, password)
	if err != nil {
		return false, err
	}
	// Keep the copy for the recovery key up to date: a new recovery key
	// opens the vault only from here on, and a new member has none yet.
	if pub := k.RecoveryPublicKey; len(pub) > 0 && !bytes.HasPrefix(k.VaultRecovery[id], pub) {
		if rec, err := recoveryCopy(pub, key); err != nil {
			c.Log.Warn("vault recovery copy", "err", err)
		} else if err := api.SetVaultRecovery(ctx, id, rec); err != nil {
			c.Log.Warn("vault recovery copy", "err", err)
		}
	}
	c.mu.Lock()
	if c.api != api {
		c.mu.Unlock()
		return false, ErrNotLoggedIn // signed out meanwhile
	}
	if c.unlocked[id] == nil {
		c.unlocked[id] = key
		api.SetNames(id, gcrypto.NewNames(key))
	}
	c.mu.Unlock()
	c.Log.Info("vault unlocked", "vault", id, "recovery", viaRecovery)
	c.Stop()
	return viaRecovery, c.Start()
}

// LockVaults locks the given vaults, or all if none are given: what changed
// in them is uploaded first, until ctx ends, then their files are removed
// from this device. Files that could not be uploaded, or are open in a
// program, stay; left counts them.
func (c *Client) LockVaults(ctx context.Context, ids ...int64) (left int, err error) {
	c.vaultMu.Lock()
	defer c.vaultMu.Unlock()
	var open []Vault
	var openIDs []int64
	for _, v := range c.Vaults() {
		if v.Unlocked && (len(ids) == 0 || slices.Contains(ids, v.ID)) {
			open, openIDs = append(open, v), append(openIDs, v.ID)
		}
	}
	if len(open) == 0 {
		return 0, nil
	}
	c.mu.Lock()
	e := c.engine
	c.mu.Unlock()
	if e != nil && !c.Cfg.Paused {
		for _, v := range open {
			if err := e.Settle(ctx, v.ID); err != nil {
				c.Log.Warn("vault locks before everything was uploaded", "vault", v.ID, "err", err)
			}
		}
	}
	err = c.relock(openIDs, true)
	for _, v := range open {
		left += syncengine.CountFiles(v.Folder)
	}
	c.Log.Info("vaults locked", "count", len(open), "files_left", left)
	return left, err
}

// forgetVault drops the key of a vault from memory. Call with mu held and
// the engine stopped.
func (c *Client) forgetVault(id int64) {
	clear(c.unlocked[id])
	delete(c.unlocked, id)
	if c.api != nil {
		c.api.SetNames(id, nil)
	}
}

// relock stops syncing, forgets the keys of vaults and removes their files.
// With resume it then goes on syncing, if it did before.
func (c *Client) relock(ids []int64, resume bool) error {
	c.runMu.Lock()
	defer c.runMu.Unlock()
	c.mu.Lock()
	running := c.engine != nil
	c.mu.Unlock()
	c.stop()
	if len(ids) == 0 {
		return nil
	}
	c.mu.Lock()
	for _, id := range ids {
		c.forgetVault(id)
	}
	c.mu.Unlock()
	// Preparing an engine removes the files of locked vaults.
	if running && resume {
		return c.start()
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	_, err := c.newEngine()
	return err
}

// lockNow stops syncing and locks every vault without waiting for uploads:
// before signing out, and when closing.
func (c *Client) lockNow() {
	c.mu.Lock()
	ids := slices.Collect(maps.Keys(c.unlocked))
	c.mu.Unlock()
	if err := c.relock(ids, false); err != nil {
		c.Log.Error("lock vaults", "err", err)
	}
}

// ChangeVaultPassword sets a new password for a vault the user owns, given
// the current one or the recovery key. Other members need the new password
// from then on.
func (c *Client) ChangeVaultPassword(ctx context.Context, p Prompter, id int64, current, password string) error {
	if err := checkVaultPassword(password); err != nil {
		return err
	}
	api := c.API()
	if api == nil {
		return ErrNotLoggedIn
	}
	k, err := api.GetKeys(ctx)
	if err != nil {
		return err
	}
	key, _, err := c.openVaultKey(k, p, id, current)
	if err != nil {
		return err
	}
	locked, err := gcrypto.LockKey(password, key)
	if err != nil {
		return err
	}
	members, err := api.Members(ctx, id)
	if err != nil {
		return err
	}
	keys := map[int64][]byte{}
	for _, m := range members {
		if keys[m.UserID], err = gcrypto.Seal(m.PublicKey, locked); err != nil {
			return fmt.Errorf("%s: %w", m.Username, err)
		}
	}
	err = api.SetVaultPassword(ctx, id, keys)
	if apiclient.StatusOf(err) == http.StatusConflict {
		return errors.New("the vault's members changed meanwhile; try again")
	}
	return err
}

// VaultLockTimeout is how long locking waits for uploads.
const VaultLockTimeout = time.Minute
