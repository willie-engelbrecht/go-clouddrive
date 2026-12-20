package syncengine

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path"
	"strconv"
	"strings"
)

// IgnoreFile names the file at the top of a synced folder that lists
// patterns of names not to sync, one per line:
//
//	# a comment
//	*.log          any file or folder named like this, at any depth
//	build          the same, for an exact name
//	/out           only at the top of the folder
//	docs/*.pdf     a path from the top; * does not cross a /
//
// A trailing / is ignored, so a pattern matches files and folders alike.
// The file itself syncs, so all devices use the same rules.
const IgnoreFile = ".gocdignore"

// rules is what a space does not sync besides the built-in list.
type rules struct {
	names []string // patterns matched against each path element
	paths []string // patterns matched against the leading path elements
	skip  []string // folders synced elsewhere or excluded: skipped with all below them
}

func parseRules(text string) *rules {
	r := &rules{}
	for _, line := range strings.Split(text, "\n") {
		t := strings.TrimSpace(line)
		p := strings.Trim(t, "/")
		if p == "" || strings.HasPrefix(t, "#") {
			continue
		}
		if _, err := path.Match(p, ""); err != nil {
			continue // malformed pattern
		}
		if strings.HasPrefix(t, "/") || strings.Contains(p, "/") {
			r.paths = append(r.paths, p)
		} else {
			r.names = append(r.names, p)
		}
	}
	return r
}

func (r *rules) match(rel string) bool {
	parts := strings.Split(rel, "/")
	for _, part := range parts {
		for _, p := range r.names {
			if ok, _ := path.Match(p, part); ok {
				return true
			}
		}
	}
	for _, p := range r.paths {
		n := strings.Count(p, "/") + 1
		if n <= len(parts) {
			if ok, _ := path.Match(p, strings.Join(parts[:n], "/")); ok {
				return true
			}
		}
	}
	for _, s := range r.skip {
		// Any case: on Windows and macOS it is the same folder.
		if len(rel) >= len(s) && strings.EqualFold(rel[:len(s)], s) && (len(rel) == len(s) || rel[len(s)] == '/') {
			return true
		}
	}
	return false
}

// skip reports whether rel is not synced in this space.
func (s *space) skip(rel string) bool {
	if ignored(rel) {
		return true
	}
	r := s.rules.Load()
	return r != nil && r.match(rel)
}

func rulesKey(space int64) string { return "rules/" + strconv.FormatInt(space, 10) }

// loadRules reads the space's ignore file. If the rules differ from those
// last used, it forgets the change cursor so files no longer ignored are
// fetched, and reports true so the caller rescans the folder.
func (e *Engine) loadRules(sp *space) bool {
	b, _ := os.ReadFile(sp.abs(IgnoreFile))
	r := parseRules(string(b))
	r.skip = sp.skipDirs
	sum := sha256.Sum256([]byte(strings.Join(r.names, "\n") + "\x00" + strings.Join(r.paths, "\n") + "\x00" + strings.Join(r.skip, "\n")))
	id := hex.EncodeToString(sum[:])
	sp.rules.Store(r)
	key := rulesKey(sp.id)
	prev := e.st.GetMeta(key)
	if prev == id {
		return false
	}
	e.st.SetMeta(key, id)
	if prev == "" {
		return false // first use: nothing was skipped before
	}
	e.log.Info("sync rules changed, checking all files again", "space", sp.name)
	e.st.SetCursor(sp.id, 0)
	sp.rewind.Store(true) // a pull under way would store its cursor over this
	return true
}
