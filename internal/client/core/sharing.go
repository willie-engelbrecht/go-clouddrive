package core

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"go-clouddrive/internal/client/apiclient"
	"go-clouddrive/internal/shared/gcrypto"
	"go-clouddrive/internal/shared/proto"
)

// Spaces returns the user's spaces: the personal one and shared folders.
func (c *Client) Spaces() []proto.Space {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.spaces)
}

// refreshSpaces picks up folders shared with the user, or no longer shared,
// and changed roles; it restarts syncing if anything changed.
func (c *Client) refreshSpaces() {
	c.refreshMu.Lock()
	defer c.refreshMu.Unlock()
	api := c.API()
	if api == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	spaces, err := api.Spaces(ctx)
	if err != nil {
		c.Log.Warn("refresh spaces", "err", err)
		return
	}
	if sameSpaces(c.Spaces(), spaces) {
		return
	}
	// New keys first; this restarts syncing with the new list by itself. If
	// it needs the passphrase, the periodic CheckKeys asks for it.
	if _, err := c.CheckKeys(ctx, nil); err != nil {
		c.Log.Warn("keys of shared folders", "err", err)
	}
	if sameSpaces(c.Spaces(), spaces) {
		return
	}
	c.mu.Lock()
	if c.api != api {
		c.mu.Unlock()
		return // signed out meanwhile
	}
	c.spaces = spaces
	running := c.engine != nil
	c.mu.Unlock()
	c.saveSpaces(spaces)
	if running {
		c.Stop()
		if err := c.Start(); err != nil {
			c.Log.Error("restart sync", "err", err)
		}
	}
}

func sameSpaces(a, b []proto.Space) bool {
	return slices.EqualFunc(a, b, func(x, y proto.Space) bool {
		x.Seq, y.Seq = 0, 0
		return x == y
	})
}

// CreateShare makes a new shared folder owned by the user. p asks for the
// passphrase if this device does not hold the master key.
func (c *Client) CreateShare(ctx context.Context, p Prompter, name string) (*proto.Space, error) {
	api := c.API()
	if api == nil {
		return nil, ErrNotLoggedIn
	}
	k, err := api.GetKeys(ctx)
	if err != nil {
		return nil, err
	}
	master, err := c.currentMaster(k, p)
	if err != nil {
		return nil, err
	}
	wrapped, err := gcrypto.Wrap(master, gcrypto.NewKey())
	if err != nil {
		return nil, err
	}
	sp, err := api.CreateShare(ctx, proto.CreateShareRequest{Name: strings.TrimSpace(name), WrappedKey: wrapped})
	if err != nil {
		return nil, err
	}
	c.refreshSpaces()
	return sp, nil
}

// Invite shares a folder with a user as "editor" or "viewer"; for a member
// it changes the role.
func (c *Client) Invite(ctx context.Context, space int64, username, role string) error {
	api := c.API()
	if api == nil {
		return ErrNotLoggedIn
	}
	username = strings.TrimSpace(username)
	if username == "" {
		return errors.New("enter a username")
	}
	pub, err := api.PublicKey(ctx, username)
	if apiclient.StatusOf(err) == http.StatusNotFound {
		return fmt.Errorf("there is no user %q", username)
	}
	if err != nil {
		return err
	}
	c.mu.Lock()
	keys := c.secrets.Keys[space]
	spaces := c.spaces
	c.mu.Unlock()
	for _, sp := range spaces {
		if sp.ID == space && sp.Vault {
			// Not the key stored here: the vault's password may have changed
			// since. What is shared is still locked by the password.
			k, err := api.GetKeys(ctx)
			if err != nil {
				return err
			}
			locked, err := c.lockedVaultKey(k, nil, space)
			if err != nil {
				return err
			}
			keys = map[int64][]byte{1: locked}
		}
	}
	if len(keys) == 0 {
		return errors.New("this device does not have the folder's key yet; try again in a minute")
	}
	req := proto.AddMemberRequest{Username: username, Role: role, SealedKeys: map[int64][]byte{}}
	for v, key := range keys {
		if req.SealedKeys[v], err = gcrypto.Seal(pub, key); err != nil {
			return err
		}
	}
	return api.AddMember(ctx, space, req)
}

// LeaveShare gives up access to a folder shared with the user, or, for its
// owner, deletes it (it must be empty). Local files move out of the sync
// folder.
func (c *Client) LeaveShare(ctx context.Context, sp proto.Space) error {
	api := c.API()
	if api == nil {
		return ErrNotLoggedIn
	}
	var err error
	if sp.Role == "owner" {
		err = api.DeleteShare(ctx, sp.ID)
	} else {
		err = api.LeaveShare(ctx, sp.ID)
	}
	if err != nil {
		return err
	}
	c.refreshSpaces()
	return nil
}

// Locate finds the space and path of a file in the sync folder.
func (c *Client) Locate(file string) (space int64, rel string, err error) {
	c.mu.Lock()
	e := c.engine
	c.mu.Unlock()
	if e == nil {
		return 0, "", errors.New("syncing is stopped; start it first")
	}
	abs, err := filepath.Abs(file)
	if err != nil {
		return 0, "", err
	}
	space, rel, ok := e.Locate(abs)
	if !ok {
		return 0, "", errors.New("this file is not in the sync folder, or is not synced")
	}
	return space, rel, nil
}
