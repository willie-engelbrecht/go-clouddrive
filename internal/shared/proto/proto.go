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
	HeaderReencrypt    = "X-Gocd-Reencrypt"   // "1": the upload re-encrypts the current content (no version is kept)
	// HeaderCompression says how an upload's content was stored: "zstd"
	// (compressed, then encrypted) or "none" (it did not shrink). Without it
	// the upload is from a client before compression.
	HeaderCompression = "X-Gocd-Compression"
	HeaderCipherSize  = "X-Gocd-Cipher-Size" // size of the encrypted body, with "zstd"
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
	Username string `json:"username"`
	Token    string `json:"token"`
	// PairingCode signs in instead of Token: a one-time code from POST
	// /pairing, shown as a QR code by a signed-in desktop client.
	PairingCode string `json:"pairing_code,omitempty"`
	DeviceName  string `json:"device_name"`
	OS          string `json:"os"`
	// DeviceKey (hex SHA-256 of a stable ID of the device, the install and
	// the user) lets the server know a device that signs in again: it keeps
	// its row in the device list instead of getting a new one. Empty: always new.
	DeviceKey string `json:"device_key,omitempty"`
}

// Pairing is a one-time sign-in code (POST /api/v1/pairing).
type Pairing struct {
	Code    string `json:"code"`
	Expires int64  `json:"expires"` // unix ms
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
	Vault    bool   `json:"vault,omitempty"` // a shared space that also needs a password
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

	// The master key wrapped by the recovery key (optional), and the user's
	// key pair for sharing: others seal space keys to PublicKey.
	RecoverySalt             []byte `json:"recovery_salt,omitempty"`
	RecoveryWrappedMasterKey []byte `json:"recovery_wrapped_master_key,omitempty"`
	PublicKey                []byte `json:"public_key,omitempty"`
	WrappedPrivateKey        []byte `json:"wrapped_private_key,omitempty"` // by the master key
	RecoveryPublicKey        []byte `json:"recovery_public_key,omitempty"` // derived from the recovery key, for vaults

	// Sent by the server only (PUT /keys ignores them).
	SpaceKeyVersions map[int64]map[int64][]byte `json:"space_key_versions,omitempty"` // space id -> version -> wrapped key
	SealedSpaceKeys  map[int64]map[int64][]byte `json:"sealed_space_keys,omitempty"`  // as above, sealed to PublicKey (shared with the user)
	CurrentVersions  map[int64]int64            `json:"current_versions,omitempty"`   // space id -> version new uploads use
	OldFiles         map[int64]int64            `json:"old_files,omitempty"`          // space id -> live files under an older version
	VaultRecovery    map[int64][]byte           `json:"vault_recovery,omitempty"`     // space id -> the user's VaultRecovery copy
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

	WrappedPrivateKey        []byte `json:"wrapped_private_key,omitempty"` // the same private key, wrapped by the new master key
	RecoverySalt             []byte `json:"recovery_salt,omitempty"`       // a new recovery key; none clears it
	RecoveryWrappedMasterKey []byte `json:"recovery_wrapped_master_key,omitempty"`
	RecoveryPublicKey        []byte `json:"recovery_public_key,omitempty"`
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

// FileVersion is an earlier content of a file, or a deleted file in the
// trash (Deleted). Restoring it makes it the current content again.
type FileVersion struct {
	ID         int64  `json:"id"`
	Path       string `json:"path"`
	Version    int64  `json:"version"`
	Size       int64  `json:"size"`
	MTime      int64  `json:"mtime"`       // unix ms
	ReplacedAt int64  `json:"replaced_at"` // unix ms: when it was replaced or deleted
	Deleted    bool   `json:"deleted"`
	Device     string `json:"device,omitempty"` // that wrote this content
}

// CreateShareRequest makes a shared folder (POST /shares). WrappedKey is its
// new space key, wrapped by the owner's master key.
type CreateShareRequest struct {
	Name       string `json:"name"`
	WrappedKey []byte `json:"wrapped_key"`

	// For a vault WrappedKey is the key locked by the vault's password and
	// sealed to the owner's public key. Recovery is the copy for the owner's
	// recovery key: the public key it is sealed to, then the sealed key.
	Vault    bool   `json:"vault,omitempty"`
	Recovery []byte `json:"recovery,omitempty"`
}

// VaultPasswordRequest replaces a vault's password (PUT
// /spaces/{sid}/vault-password, owner only): for every member the key locked
// by the new password, sealed to their public key.
type VaultPasswordRequest struct {
	Keys map[int64][]byte `json:"keys"` // user id -> sealed locked key
}

// VaultRecoveryRequest stores the caller's own recovery copy of a vault's
// key (PUT /spaces/{sid}/vault-recovery).
type VaultRecoveryRequest struct {
	Recovery []byte `json:"recovery"`
}

// PublicKey is what GET /users/{name}/public-key returns.
type PublicKey struct {
	Key []byte `json:"key"`
}

// Member is a user with access to a space (GET /spaces/{sid}/members).
type Member struct {
	UserID   int64  `json:"user_id"`
	Username string `json:"username"`
	Role     string `json:"role"` // owner | editor | viewer

	PublicKey []byte `json:"public_key,omitempty"`
}

// AddMemberRequest shares a folder with a user, or changes a member's role
// (POST /spaces/{sid}/members, owner only). SealedKeys holds every version
// of the space key, sealed to the user's public key.
type AddMemberRequest struct {
	Username   string           `json:"username"`
	Role       string           `json:"role"` // editor | viewer
	SealedKeys map[int64][]byte `json:"sealed_keys,omitempty"`
}

// UploadStatus describes a resumable upload session: POST
// /spaces/{sid}/uploads starts one (with the headers of a plain upload),
// PUT .../uploads/{id}?offset=N appends a chunk, GET reports how much
// arrived and POST .../uploads/{id}/commit finishes it.
type UploadStatus struct {
	ID       string `json:"id"`
	Received int64  `json:"received"`
}

// RestoreRequest restores a version (POST /spaces/{sid}/restore), at its
// own path unless Path is set.
type RestoreRequest struct {
	VersionID int64  `json:"version_id"`
	Path      string `json:"path,omitempty"`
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
	Type    string `json:"type"` // "changed" (a space), or "spaces" (the list of the user's spaces)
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
