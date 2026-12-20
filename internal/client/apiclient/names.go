package apiclient

import (
	"strings"

	"go-clouddrive/internal/shared/gcrypto"
	"go-clouddrive/internal/shared/proto"
)

// Names of files in vaults are encrypted here, on their way to and from the
// server, so the rest of the client only sees plain paths.

// SetNames sets the name cipher of a vault while it is unlocked; nil
// removes it.
func (c *Client) SetNames(space int64, n *gcrypto.Names) {
	if n == nil {
		c.names.Delete(space)
		return
	}
	c.names.Store(space, n)
}

func (c *Client) namesOf(space int64) *gcrypto.Names {
	n, _ := c.names.Load(space)
	names, _ := n.(*gcrypto.Names)
	return names
}

// encPath returns a path as the server knows it.
func (c *Client) encPath(space int64, p string) (string, error) {
	if n := c.namesOf(space); n != nil {
		return n.Encrypt(p)
	}
	return p, nil
}

// decEntries decrypts the paths of entries and leaves out those that are
// not valid: they were not made by a client with the vault's key.
func (c *Client) decEntries(space int64, in []proto.FileEntry) []proto.FileEntry {
	n := c.namesOf(space)
	if n == nil {
		return in
	}
	out := in[:0]
	for _, e := range in {
		p, err := n.Decrypt(e.Path)
		if err != nil {
			continue
		}
		e.Path = p
		out = append(out, e)
	}
	return out
}

// decEntry is decEntries for a single entry of a response.
func (c *Client) decEntry(space int64, e *proto.FileEntry) (*proto.FileEntry, error) {
	if n := c.namesOf(space); n != nil {
		p, err := n.Decrypt(e.Path)
		if err != nil {
			return nil, err
		}
		e.Path = p
	}
	return e, nil
}

// decVersions is decEntries for versions; it also applies the filter q,
// which the server cannot do on encrypted names.
func (c *Client) decVersions(space int64, in []proto.FileVersion, q string) []proto.FileVersion {
	n := c.namesOf(space)
	if n == nil {
		return in
	}
	out := in[:0]
	for _, v := range in {
		p, err := n.Decrypt(v.Path)
		if err != nil || !strings.Contains(strings.ToLower(p), strings.ToLower(q)) {
			continue
		}
		v.Path = p
		out = append(out, v)
	}
	return out
}
