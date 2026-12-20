package syncengine

import (
	"io/fs"
	"os"
	"path"

	"go-clouddrive/internal/client/state"
)

// Sync status in Explorer (Windows only, see package cloudfiles): a file
// is shown in sync when it matches its index entry, a folder when it is
// known to the server and everything in it is in sync. Files are marked as
// they are queued and as their transfer finishes; each time the queue runs
// empty the whole tree is checked, which also settles the folders.

// queued shows a local change waiting for upload as pending.
func (e *Engine) queued(o *op) {
	if e.cf == nil || o.kind != opPush {
		return
	}
	for p := o.path; ; p = path.Dir(p) {
		if p == "." {
			p = ""
		}
		e.cf.Mark(o.sp.abs(p), false) // fails harmlessly for deleted paths
		if p == "" {
			return
		}
	}
}

// settled shows a file as in sync after its transfer, if it now matches the
// index.
func (e *Engine) settled(sp *space, rel string) {
	if e.cf == nil {
		return
	}
	idx, known := e.st.Get(sp.id, rel)
	if l, exists, err := sp.stat(rel); err == nil && exists && known && l.unchanged(idx) {
		e.cf.Mark(sp.abs(rel), true)
	}
}

// markAll brings the status of every item up to date.
func (e *Engine) markAll() {
	if e.cf == nil {
		return
	}
	for _, sp := range e.spaces {
		e.cf.Mark(sp.root, e.markDir(sp, ""))
	}
	for _, p := range e.shortcuts {
		e.cf.Mark(p, true)
	}
}

// markDir marks the items in folder rel and reports whether all of them are
// in sync.
func (e *Engine) markDir(sp *space, rel string) bool {
	entries, err := os.ReadDir(sp.abs(rel))
	if err != nil {
		return false
	}
	all := true
	for _, d := range entries {
		if e.ctx.Err() != nil {
			return false
		}
		child := path.Join(rel, d.Name())
		if sp.skip(child) || d.Type()&fs.ModeSymlink != 0 || (!d.IsDir() && !isFile(d.Type())) {
			continue
		}
		idx, known := e.st.Get(sp.id, child)
		var ok bool
		if d.IsDir() {
			ok = e.markDir(sp, child) && known && idx.IsDir
		} else {
			ok = known && fileMatches(d, idx)
		}
		e.cf.Mark(sp.abs(child), ok)
		all = all && ok
	}
	return all
}

func fileMatches(d fs.DirEntry, idx state.Entry) bool {
	fi, err := d.Info()
	return err == nil && infoOf(fi).unchanged(idx)
}
