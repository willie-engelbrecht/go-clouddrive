package core

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"

	"go-clouddrive/internal/client/apiclient"
	"go-clouddrive/internal/client/config"
	"go-clouddrive/internal/shared/gcrypto"
	"go-clouddrive/internal/shared/proto"
)

// Keys: the passphrase (or the recovery key) unwraps the master key; the
// master key unwraps the space keys and the private key; the private key
// opens space keys other users shared (sealed to the public key).

// unlockKeys unwraps every key the user has, asking for the passphrase. On
// the first device it creates the master key and shows a new recovery key.
// It creates what is missing: a key pair, and keys for the user's own
// spaces.
func (c *Client) unlockKeys(ctx context.Context, api *apiclient.Client, spaces []proto.Space, p Prompter) (*config.Secrets, error) {
	k, err := api.GetKeys(ctx)
	if err != nil {
		return nil, err
	}
	var master []byte
	var recovery string
	first := len(k.WrappedMasterKey) == 0
	if first {
		pass, err := p.NewPassphrase()
		if err != nil {
			return nil, err
		}
		master = gcrypto.NewKey()
		k.Salt = gcrypto.NewSalt()
		if k.WrappedMasterKey, err = gcrypto.Wrap(gcrypto.DeriveKEK(pass, k.Salt), master); err != nil {
			return nil, err
		}
	} else {
		var viaRecovery bool
		if master, viaRecovery, err = unlockMaster(k, p); err != nil {
			return nil, err
		}
		if viaRecovery {
			c.Cfg.MustChangePassphrase = true
		}
	}
	sec, upload, err := buildSecrets(k, master, spaces)
	if err != nil {
		return nil, err
	}
	if first {
		upload.Salt, upload.WrappedMasterKey = k.Salt, k.WrappedMasterKey
		recovery = gcrypto.NewRecoveryKey()
		if upload.RecoverySalt, upload.RecoveryWrappedMasterKey, upload.RecoveryPublicKey, err = wrapRecovery(recovery, master); err != nil {
			return nil, err
		}
	}
	if err := putKeys(ctx, api, upload); err != nil {
		return nil, err
	}
	if recovery != "" {
		p.ShowRecoveryKey(recovery)
	}
	return sec, nil
}

func putKeys(ctx context.Context, api *apiclient.Client, upload *proto.Keys) error {
	if len(upload.WrappedMasterKey) == 0 && len(upload.SpaceKeys) == 0 && len(upload.PublicKey) == 0 && len(upload.RecoverySalt) == 0 {
		return nil
	}
	err := api.PutKeys(ctx, upload)
	if apiclient.StatusOf(err) == http.StatusConflict {
		return errors.New("another device set up encryption at the same time; please sign in again")
	}
	return err
}

// buildSecrets unwraps the server's key set with the master key. Missing
// pieces it creates are returned in upload, for PUT /keys.
func buildSecrets(k *proto.Keys, master []byte, spaces []proto.Space) (*config.Secrets, *proto.Keys, error) {
	sec := config.NewSecrets()
	sec.KeyEpoch, sec.Master, sec.WrappedMaster = k.Epoch, master, k.WrappedMasterKey
	upload := &proto.Keys{SpaceKeys: map[int64][]byte{}}
	if len(k.PublicKey) == 0 || len(k.WrappedPrivateKey) == 0 {
		pub, priv := gcrypto.NewKeyPair()
		w, err := gcrypto.Wrap(master, priv)
		if err != nil {
			return nil, nil, err
		}
		upload.PublicKey, upload.WrappedPrivateKey, sec.PrivateKey = pub, w, priv
	} else {
		priv, err := gcrypto.Unwrap(master, k.WrappedPrivateKey)
		if err != nil {
			return nil, nil, fmt.Errorf("private key: %w", err)
		}
		sec.PrivateKey = priv
	}
	for _, sp := range spaces {
		cur := max(k.CurrentVersions[sp.ID], 1)
		keys := map[int64][]byte{}
		for v, w := range k.SpaceKeyVersions[sp.ID] {
			key, err := gcrypto.Unwrap(master, w)
			if err != nil {
				return nil, nil, fmt.Errorf("space %q: %w", sp.Name, err)
			}
			keys[v] = key
		}
		for v, s := range k.SealedSpaceKeys[sp.ID] {
			key, err := gcrypto.Open(sec.PrivateKey, s)
			if err != nil {
				return nil, nil, fmt.Errorf("shared folder %q: %w", sp.Name, err)
			}
			keys[v] = key
		}
		if len(keys) == 0 {
			if sp.Role != "owner" {
				continue // shared with this user, but no key yet
			}
			key := gcrypto.NewKey()
			w, err := gcrypto.Wrap(master, key)
			if err != nil {
				return nil, nil, err
			}
			upload.SpaceKeys[sp.ID] = w
			keys[cur] = key
		}
		sec.Keys[sp.ID], sec.Current[sp.ID] = keys, cur
	}
	return sec, upload, nil
}

func wrapRecovery(recovery string, master []byte) (salt, wrapped, pub []byte, err error) {
	rk, _ := gcrypto.NormalizeRecoveryKey(recovery)
	salt = gcrypto.NewSalt()
	wrapped, err = gcrypto.Wrap(gcrypto.DeriveKEK(rk, salt), master)
	pub, _ = gcrypto.RecoveryKeyPair(rk)
	return salt, wrapped, pub, err
}

// unlockMaster asks for the passphrase until it unwraps the master key. The
// recovery key works too; viaRecovery then says so.
func unlockMaster(k *proto.Keys, p Prompter) (master []byte, viaRecovery bool, err error) {
	for attempt := 0; ; attempt++ {
		if attempt == 5 {
			return nil, false, errors.New("wrong passphrase")
		}
		pass, err := p.Passphrase(attempt > 0)
		if err != nil {
			return nil, false, err
		}
		if rk, ok := gcrypto.NormalizeRecoveryKey(pass); ok && len(k.RecoveryWrappedMasterKey) > 0 {
			if m, err := gcrypto.Unwrap(gcrypto.DeriveKEK(rk, k.RecoverySalt), k.RecoveryWrappedMasterKey); err == nil {
				return m, true, nil
			}
		}
		master, err := gcrypto.Unwrap(gcrypto.DeriveKEK(pass, k.Salt), k.WrappedMasterKey)
		if err == nil {
			return master, false, nil
		}
		if !errors.Is(err, gcrypto.ErrWrongKey) {
			return nil, false, err
		}
	}
}

// currentMaster returns the master key: the stored one if the server still
// has the same wrapped copy, otherwise by asking for the passphrase.
func (c *Client) currentMaster(k *proto.Keys, p Prompter) ([]byte, error) {
	c.mu.Lock()
	sec := c.secrets
	c.mu.Unlock()
	if sec.Master != nil && bytes.Equal(sec.WrappedMaster, k.WrappedMasterKey) {
		return sec.Master, nil
	}
	if p == nil {
		return nil, errors.New("the encryption passphrase is needed")
	}
	master, viaRecovery, err := unlockMaster(k, p)
	if err != nil {
		return nil, err
	}
	if viaRecovery {
		c.Cfg.MustChangePassphrase = true
		c.Cfg.Save()
	}
	// Remember it, so it is asked for only once.
	c.mu.Lock()
	defer c.mu.Unlock()
	next := *c.secrets
	next.Master, next.WrappedMaster = master, k.WrappedMasterKey
	c.secrets = &next
	return master, c.Cfg.SaveSecrets(&next)
}

// CheckKeys compares this device's keys with the server's. When keys were
// added (a folder shared with the user) or changed on another device, it
// unwraps them, asking for the passphrase only if the stored master key is
// out of date, and restarts syncing. It returns the change an administrator
// requested, if any ("passphrase" or "reencrypt").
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
	missing := missingKeys(k, sec)
	if k.Epoch == sec.KeyEpoch && !missing {
		return k.ChangeRequested, nil
	}
	if !missing {
		// Only the passphrase changed: the keys this device holds still work,
		// but the stored master key is no longer the server's.
		c.mu.Lock()
		c.secrets.KeyEpoch = k.Epoch
		if !bytes.Equal(c.secrets.WrappedMaster, k.WrappedMasterKey) {
			c.secrets.Master, c.secrets.WrappedMaster = nil, nil
		}
		err := c.Cfg.SaveSecrets(c.secrets)
		c.mu.Unlock()
		return k.ChangeRequested, err
	}
	if sec.Master == nil || !bytes.Equal(sec.WrappedMaster, k.WrappedMasterKey) {
		c.Log.Info("encryption keys changed on another device; asking for the passphrase")
	}
	master, err := c.currentMaster(k, p)
	if err != nil {
		return "", err
	}
	spaces, err := api.Spaces(ctx)
	if err != nil {
		return "", err
	}
	next, upload, err := buildSecrets(k, master, spaces)
	if err != nil {
		return "", err
	}
	if err := putKeys(ctx, api, upload); err != nil {
		return "", err
	}
	next.Session = sec.Session
	c.mu.Lock()
	c.spaces = spaces
	c.mu.Unlock()
	c.saveSpaces(spaces)
	if err := c.replaceSecrets(next); err != nil {
		return "", err
	}
	return k.ChangeRequested, nil
}

// missingKeys reports whether the server lists a space key version sec lacks.
func missingKeys(k *proto.Keys, sec *config.Secrets) bool {
	for _, m := range []map[int64]map[int64][]byte{k.SpaceKeyVersions, k.SealedSpaceKeys} {
		for sid, vers := range m {
			for v := range vers {
				if sec.Keys[sid][v] == nil {
					return true
				}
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

// HasRecoveryKey reports whether the account has a recovery key.
func (c *Client) HasRecoveryKey(ctx context.Context) (bool, error) {
	api := c.API()
	if api == nil {
		return false, ErrNotLoggedIn
	}
	k, err := api.GetKeys(ctx)
	if err != nil {
		return false, err
	}
	return len(k.RecoveryWrappedMasterKey) > 0, nil
}

// CreateRecoveryKey makes a new recovery key (the previous one stops
// working) and returns it for the user to store. It also sets up the key
// pair for sharing if the account has none. p asks for the passphrase if
// this device does not hold the current master key.
func (c *Client) CreateRecoveryKey(ctx context.Context, p Prompter) (string, error) {
	api := c.API()
	if api == nil {
		return "", ErrNotLoggedIn
	}
	k, err := api.GetKeys(ctx)
	if err != nil {
		return "", err
	}
	master, err := c.currentMaster(k, p)
	if err != nil {
		return "", err
	}
	recovery := gcrypto.NewRecoveryKey()
	upload := &proto.Keys{}
	if upload.RecoverySalt, upload.RecoveryWrappedMasterKey, upload.RecoveryPublicKey, err = wrapRecovery(recovery, master); err != nil {
		return "", err
	}
	c.mu.Lock()
	sec := *c.secrets
	c.mu.Unlock()
	sec.Master, sec.WrappedMaster = master, k.WrappedMasterKey
	if len(k.PublicKey) == 0 {
		pub, priv := gcrypto.NewKeyPair()
		if upload.WrappedPrivateKey, err = gcrypto.Wrap(master, priv); err != nil {
			return "", err
		}
		upload.PublicKey, sec.PrivateKey = pub, priv
	} else if sec.PrivateKey, err = gcrypto.Unwrap(master, k.WrappedPrivateKey); err != nil {
		return "", err
	}
	if err := api.PutKeys(ctx, upload); err != nil {
		return "", err
	}
	if err := c.Cfg.SaveSecrets(&sec); err != nil {
		return "", err
	}
	c.mu.Lock()
	c.secrets = &sec
	c.mu.Unlock()
	c.Log.Info("new recovery key created")
	return recovery, nil
}

// ChangePassphrase sets a new encryption passphrase, using the keys this
// device holds; the old passphrase is not needed (p is asked for it only if
// the private key is not on this device yet). A new master key replaces the
// old one, so other devices ask for the new passphrase when they need a key
// they lack. With reencrypt, each personal space the user owns also gets a
// new key: new uploads use it, and the sync engine re-encrypts the existing
// files in the background. It returns the new recovery key (the old one
// stops working).
func (c *Client) ChangePassphrase(ctx context.Context, p Prompter, pass string, reencrypt bool) (string, error) {
	c.mu.Lock()
	api, sec, spaces := c.api, c.secrets, c.spaces
	c.mu.Unlock()
	if api == nil {
		return "", ErrNotLoggedIn
	}
	if len(pass) < 8 {
		return "", errors.New("the passphrase needs at least 8 characters")
	}
	if spaces == nil {
		var err error
		if spaces, err = api.Spaces(ctx); err != nil {
			return "", err
		}
	}
	k, err := api.GetKeys(ctx)
	if err != nil {
		return "", err
	}
	if k.Epoch == sec.KeyEpoch && missingKeys(k, sec) {
		// A folder was shared with the user just now: pick up its key.
		if _, err := c.CheckKeys(ctx, p); err != nil {
			return "", err
		}
		c.mu.Lock()
		sec, spaces = c.secrets, c.spaces
		c.mu.Unlock()
	}
	if missingKeys(k, sec) {
		// Another device re-encrypted first: catch up before changing.
		return "", errors.New("the encryption keys were changed on another device; wait for this device to ask for the new passphrase, then try again")
	}
	priv := sec.PrivateKey
	if priv == nil && len(k.WrappedPrivateKey) > 0 {
		master, err := c.currentMaster(k, p)
		if err != nil {
			return "", err
		}
		if priv, err = gcrypto.Unwrap(master, k.WrappedPrivateKey); err != nil {
			return "", err
		}
	}
	next := config.NewSecrets()
	next.Session, next.PrivateKey = sec.Session, priv
	kc := &proto.KeyChange{Epoch: k.Epoch, Salt: gcrypto.NewSalt(), SpaceKeys: map[int64]map[int64][]byte{},
		CurrentVersions: map[int64]int64{}}
	master := gcrypto.NewKey()
	if kc.WrappedMasterKey, err = gcrypto.Wrap(gcrypto.DeriveKEK(pass, kc.Salt), master); err != nil {
		return "", err
	}
	if priv != nil {
		if kc.WrappedPrivateKey, err = gcrypto.Wrap(master, priv); err != nil {
			return "", err
		}
	}
	recovery := gcrypto.NewRecoveryKey()
	if kc.RecoverySalt, kc.RecoveryWrappedMasterKey, kc.RecoveryPublicKey, err = wrapRecovery(recovery, master); err != nil {
		return "", err
	}
	for _, sp := range spaces {
		keys := map[int64][]byte{}
		for v, key := range sec.Keys[sp.ID] {
			keys[v] = key
		}
		if len(keys) == 0 {
			continue
		}
		cur := max(sec.Current[sp.ID], 1)
		if reencrypt && sp.Role == "owner" && sp.Kind == "personal" {
			cur++
			keys[cur] = gcrypto.NewKey()
		}
		kc.CurrentVersions[sp.ID] = cur
		kc.SpaceKeys[sp.ID] = map[int64][]byte{}
		for v, key := range keys {
			if kc.SpaceKeys[sp.ID][v], err = gcrypto.Wrap(master, key); err != nil {
				return "", err
			}
		}
		next.Keys[sp.ID], next.Current[sp.ID] = keys, cur
	}
	if err := api.ChangeKeys(ctx, kc); err != nil {
		if apiclient.StatusOf(err) == http.StatusConflict {
			return "", errors.New("the encryption keys were changed on another device meanwhile; try again in a minute")
		}
		return "", err
	}
	next.KeyEpoch, next.Master, next.WrappedMaster = k.Epoch+1, master, kc.WrappedMasterKey
	c.Cfg.MustChangePassphrase = false
	c.Cfg.Save()
	c.Log.Info("encryption passphrase changed", "reencrypt", reencrypt)
	return recovery, c.replaceSecrets(next)
}
