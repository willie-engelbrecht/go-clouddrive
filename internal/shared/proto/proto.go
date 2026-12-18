// Package proto holds the JSON types and path rules shared by the
// Go-CloudDrive server and client.
package proto

import (
	"errors"
	"path"
	"strings"
)

const APIPrefix = "/api/v1"

// HTTP headers used by the file transfer endpoints.
const (
	HeaderCipherSHA256 = "X-Gocd-Cipher-Sha256" // hex SHA-256 of the encrypted body
	HeaderContentMAC   = "X-Gocd-Content-Mac"   // hex keyed MAC of the plaintext
	HeaderPlainSize    = "X-Gocd-Plain-Size"
	HeaderMTime        = "X-Gocd-Mtime"       // unix milliseconds
	HeaderVersion      = "X-Gocd-Version"     // client build, dd-mm-yy.nn
	HeaderKeyVersion   = "X-Gocd-Key-Version" // version of the space key that encrypted an upload
)

// ClientUpdate is the client installer a server offers for an OS
// (GET /api/v1/client-update?os=windows|linux). Clients whose version
// differs update to it.
type ClientUpdate struct {
	Version string `json:"version"` // dd-mm-yy.nn
	File    string `json:"file"`    // download name, served at /downloads/<file>
	SHA256  string `json:"sha256"`  // hex SHA-256 of the file
	Size    int64  `json:"size"`
	Command string `json:"command,omitempty"` // Linux: the shell command that installs it
}

type LoginRequest struct {
	Username   string `json:"username"`
	Token      string `json:"token"`
	DeviceName string `json:"device_name"`
	OS         string `json:"os"`
}

type LoginResponse struct {
	Session  string  `json:"session"`
	UserID   int64   `json:"user_id"`
	DeviceID int64   `json:"device_id"`
	Spaces   []Space `json:"spaces"`
	ReadOnly bool    `json:"read_only"`
}

// Space is a set of files with its own change sequence. Every user has one
// personal space; shared spaces are a planned extension.
type Space struct {
	ID       int64  `json:"id"`
	Name     string `json:"name"`
	Kind     string `json:"kind"` // personal | shared
	Role     string `json:"role"` // owner | editor | viewer
	Seq      int64  `json:"seq"`
	ReadOnly bool   `json:"read_only"`
}

// Keys holds a user's wrapped key material. []byte fields are base64 in JSON.
//
// The passphrase wraps the master key, the master key wraps each space key,
// and space keys wrap the per-file keys. A space key can be replaced by a
// new version (re-encryption); files record the version that encrypted
// them, so a member keeps every version live files still use.
type Keys struct {
	Salt             []byte           `json:"salt,omitempty"`
	WrappedMasterKey []byte           `json:"wrapped_master_key,omitempty"`
	SpaceKeys        map[int64][]byte `json:"space_keys,omitempty"` // space id -> current space key, wrapped by the master key

	// Sent by the server only (PUT /keys ignores them).
	SpaceKeyVersions map[int64]map[int64][]byte `json:"space_key_versions,omitempty"` // space id -> version -> wrapped key
	CurrentVersions  map[int64]int64            `json:"current_versions,omitempty"`   // space id -> version new uploads use
	OldFiles         map[int64]int64            `json:"old_files,omitempty"`          // space id -> live files under an older version
	Epoch            int64                      `json:"epoch"`                        // changes whenever the passphrase or keys change
	ChangeRequested  string                     `json:"change_requested,omitempty"`   // "passphrase" or "reencrypt": an admin asked for a change
}

// KeyChange replaces a user's passphrase (POST /api/v1/keys/change): a new
// salt and master key, and every space key version wrapped by it. A space's
// current version may go up by one, with a new key, to re-encrypt it.
type KeyChange struct {
	Epoch            int64                      `json:"epoch"` // the Keys.Epoch this is based on; another device's change makes it fail
	Salt             []byte                     `json:"salt"`
	WrappedMasterKey []byte                     `json:"wrapped_master_key"`
	SpaceKeys        map[int64]map[int64][]byte `json:"space_keys"`       // space id -> version -> wrapped key
	CurrentVersions  map[int64]int64            `json:"current_versions"` // space id -> version new uploads use
}

// FileEntry is the server's view of one path in a space.
type FileEntry struct {
	ID           int64  `json:"id"`
	Path         string `json:"path"`
	IsDir        bool   `json:"is_dir"`
	Size         int64  `json:"size"`        // plaintext size
	CipherSize   int64  `json:"cipher_size"` // stored (encrypted) size
	MTime        int64  `json:"mtime"`       // unix milliseconds
	Version      int64  `json:"version"`
	Deleted      bool   `json:"deleted"`
	Seq          int64  `json:"seq"`
	ContentMAC   string `json:"content_mac,omitempty"`
	CipherSHA256 string `json:"cipher_sha256,omitempty"`
	KeyVersion   int64  `json:"key_version,omitempty"` // space key version that encrypted the content (0 means 1)
}

type ChangesResponse struct {
	Entries []FileEntry `json:"entries"`
	Seq     int64       `json:"seq"`      // highest seq included
	HasMore bool        `json:"has_more"` // fetch again with since=Seq
}

type MkdirRequest struct {
	Path string `json:"path"`
}

type MoveRequest struct {
	From        string `json:"from"`
	To          string `json:"to"`
	BaseVersion int64  `json:"base_version"`
}

// MoveResponse lists the entries at the destination of a move.
type MoveResponse struct {
	Seq     int64       `json:"seq"`
	Entries []FileEntry `json:"entries"`
}

// Event is pushed over the WebSocket when a space changes.
type Event struct {
	Type    string `json:"type"` // "changed"
	SpaceID int64  `json:"space_id"`
	Seq     int64  `json:"seq"`
}

type ErrorResponse struct {
	Error string `json:"error"`
}

var ErrBadPath = errors.New("invalid path")

// CleanPath normalises a client path to the canonical form stored on the
// server: forward slashes, no leading or trailing slash, no "." or ".."
// elements. The root is "".
func CleanPath(p string) (string, error) {
	p = strings.ReplaceAll(p, "\\", "/")
	if strings.ContainsRune(p, 0) {
		return "", ErrBadPath
	}
	for _, part := range strings.Split(p, "/") {
		if part == ".." {
			return "", ErrBadPath
		}
	}
	p = strings.Trim(path.Clean("/"+p), "/")
	if len(p) > 1024 {
		return "", ErrBadPath
	}
	return p, nil
}

// Parent returns the parent directory of a clean path ("" for top level).
func Parent(p string) string {
	if i := strings.LastIndexByte(p, '/'); i >= 0 {
		return p[:i]
	}
	return ""
}

// IsUnder reports whether p equals dir or is inside it.
func IsUnder(p, dir string) bool {
	return dir == "" || p == dir || strings.HasPrefix(p, dir+"/")
}
