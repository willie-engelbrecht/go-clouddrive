package core

import (
	"slices"
	"strings"

	"go-clouddrive/internal/client/syncengine"
)

// TopFolders lists the folders at the top of the personal space: those
// synced to this device and those excluded from it.
func (c *Client) TopFolders() []string {
	c.mu.Lock()
	spaces := c.spaces
	c.mu.Unlock()
	var out []string
	for _, sp := range spaces {
		if sp.Kind == "personal" {
			out = c.State.TopDirs(sp.ID)
		}
	}
	out = append(out, c.Cfg.Excluded...)
	out = slices.DeleteFunc(out, func(s string) bool {
		return strings.EqualFold(s, syncengine.SharedDirName) || strings.EqualFold(s, syncengine.VaultDirName)
	})
	slices.SortFunc(out, func(a, b string) int { return strings.Compare(strings.ToLower(a), strings.ToLower(b)) })
	return slices.Compact(out)
}

// SetExcluded chooses the top-level folders not synced to this device and
// restarts syncing. Local copies of newly excluded folders are removed
// unless they have changes that were not synced; the server keeps them.
func (c *Client) SetExcluded(folders []string) error {
	c.Cfg.Excluded = folders
	if err := c.Cfg.Save(); err != nil {
		return err
	}
	if c.Status().Started {
		c.Stop()
		return c.Start()
	}
	return nil
}
