// Package api implements the REST and WebSocket API used by sync clients.
package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/coder/websocket"

	"go-clouddrive/internal/server/db"
	"go-clouddrive/internal/server/metrics"
	"go-clouddrive/internal/server/storage"
	"go-clouddrive/internal/shared/gcrypto"
	"go-clouddrive/internal/shared/proto"
)

const sessionTTL = 90 * 24 * time.Hour

type API struct {
	Store   *db.Store
	Storage *storage.Storage
	Metrics *metrics.Metrics
	Hub     *Hub
	Limiter *Limiter
}

func (a *API) Register(mux *http.ServeMux) {
	p := proto.APIPrefix
	mux.HandleFunc("POST "+p+"/login", a.login)
	mux.HandleFunc("GET "+p+"/ping", a.ping)
	mux.HandleFunc("POST "+p+"/logout", a.auth(a.logout))
	mux.HandleFunc("POST "+p+"/pairing", a.auth(a.pairing))
	mux.HandleFunc("GET "+p+"/spaces", a.auth(a.spaces))
	mux.HandleFunc("GET "+p+"/keys", a.auth(a.getKeys))
	mux.HandleFunc("PUT "+p+"/keys", a.auth(a.putKeys))
	mux.HandleFunc("POST "+p+"/keys/change", a.auth(a.changeKeys))
	mux.HandleFunc("GET "+p+"/spaces/{sid}/old-key-files", a.auth(a.space(false, a.oldKeyFiles)))
	mux.HandleFunc("GET "+p+"/spaces/{sid}/unchecked-files", a.auth(a.space(false, a.uncheckedFiles)))
	mux.HandleFunc("GET "+p+"/spaces/{sid}/changes", a.auth(a.space(false, a.changes)))
	mux.HandleFunc("PUT "+p+"/spaces/{sid}/files", a.auth(a.space(true, a.upload)))
	mux.HandleFunc("DELETE "+p+"/spaces/{sid}/files", a.auth(a.space(true, a.deleteFile)))
	mux.HandleFunc("GET "+p+"/spaces/{sid}/files/{fid}/content", a.auth(a.space(false, a.download)))
	mux.HandleFunc("POST "+p+"/spaces/{sid}/mkdir", a.auth(a.space(true, a.mkdir)))
	mux.HandleFunc("POST "+p+"/spaces/{sid}/move", a.auth(a.space(true, a.move)))
	mux.HandleFunc("GET "+p+"/spaces/{sid}/versions", a.auth(a.space(false, a.versions)))
	mux.HandleFunc("GET "+p+"/spaces/{sid}/trash", a.auth(a.space(false, a.trash)))
	mux.HandleFunc("DELETE "+p+"/spaces/{sid}/trash/{vid}", a.auth(a.space(true, a.owner(a.deleteForever))))
	mux.HandleFunc("POST "+p+"/spaces/{sid}/restore", a.auth(a.space(true, a.restore)))
	mux.HandleFunc("POST "+p+"/spaces/{sid}/uploads", a.auth(a.space(true, a.startUpload)))
	mux.HandleFunc("GET "+p+"/spaces/{sid}/uploads/{id}", a.auth(a.space(true, a.uploadStatus)))
	mux.HandleFunc("PUT "+p+"/spaces/{sid}/uploads/{id}", a.auth(a.space(true, a.uploadChunk)))
	mux.HandleFunc("POST "+p+"/spaces/{sid}/uploads/{id}/commit", a.auth(a.space(true, a.commitUploadSession)))
	a.sharingRoutes(mux, p)
	mux.HandleFunc("GET "+p+"/ws", a.auth(a.ws))
}

// ---- helpers ----

type ctxKey int

const (
	keySession ctxKey = iota
	keySpace
)

type spaceCtx struct {
	ID     int64
	Access *db.SpaceAccess
}

func session(r *http.Request) *db.Session { return r.Context().Value(keySession).(*db.Session) }
func spaceOf(r *http.Request) *spaceCtx   { return r.Context().Value(keySpace).(*spaceCtx) }

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, proto.ErrorResponse{Error: msg})
}

// writeDBErr maps store errors to HTTP statuses.
func writeDBErr(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, db.ErrNotFound):
		writeErr(w, http.StatusNotFound, "not found")
	case errors.Is(err, db.ErrConflict):
		writeErr(w, http.StatusConflict, "conflict")
	case errors.Is(err, db.ErrExists):
		writeErr(w, http.StatusConflict, "already exists")
	case errors.Is(err, db.ErrKeyVersion):
		// Not 409: the client must refresh its keys, not resolve a conflict.
		writeErr(w, http.StatusPreconditionFailed, err.Error())
	default:
		slog.Error("api", "err", err)
		writeErr(w, http.StatusInternalServerError, "internal error")
	}
}

func ClientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

// clientVersion is the build the client reports; "" for clients that predate it.
func clientVersion(r *http.Request) string {
	return trunc(r.Header.Get(proto.HeaderVersion), 32)
}

func bearer(r *http.Request) string {
	h := r.Header.Get("Authorization")
	if t, ok := strings.CutPrefix(h, "Bearer "); ok {
		return strings.TrimSpace(t)
	}
	return ""
}

func (a *API) auth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		a.Metrics.Request()
		s, err := a.Store.LookupSession(r.Context(), bearer(r))
		if err != nil || s.DeviceID == 0 {
			writeErr(w, http.StatusUnauthorized, "not logged in")
			return
		}
		next(w, r.WithContext(context.WithValue(r.Context(), keySession, s)))
	}
}

// space resolves {sid} and enforces membership (and write access if write).
func (a *API) space(write bool, next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		sid, err := strconv.ParseInt(r.PathValue("sid"), 10, 64)
		if err != nil {
			writeErr(w, http.StatusBadRequest, "bad space id")
			return
		}
		acc, err := a.Store.Access(r.Context(), session(r).UserID, sid)
		if err != nil {
			writeDBErr(w, err)
			return
		}
		if write && !acc.CanWrite {
			writeErr(w, http.StatusForbidden, "read-only")
			return
		}
		next(w, r.WithContext(context.WithValue(r.Context(), keySpace, &spaceCtx{ID: sid, Access: acc})))
	}
}

func queryPath(r *http.Request, key string) (string, error) {
	p, err := proto.CleanPath(r.URL.Query().Get(key))
	if err == nil && p == "" {
		err = proto.ErrBadPath
	}
	return p, err
}

// ---- handlers ----

func (a *API) ping(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"time": time.Now().UnixMilli()})
}

func (a *API) login(w http.ResponseWriter, r *http.Request) {
	a.Metrics.Request()
	var req proto.LoginRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "bad request")
		return
	}
	var u *db.User
	var err error
	if req.PairingCode != "" {
		u, err = a.Store.AuthenticatePairingCode(r.Context(), strings.TrimSpace(req.Username), req.PairingCode)
	} else {
		u, err = a.Store.AuthenticateToken(r.Context(), strings.TrimSpace(req.Username), req.Token)
	}
	if err != nil {
		if !errors.Is(err, db.ErrNotFound) {
			slog.Error("login", "err", err)
		}
		time.Sleep(500 * time.Millisecond) // slow down guessing
		writeErr(w, http.StatusUnauthorized, "invalid username or token")
		return
	}
	name := req.DeviceName
	if name == "" {
		name = "device"
	}
	devID, err := a.Store.LoginDevice(r.Context(), u.ID, trunc(req.DeviceKey, 64), trunc(name, 100), trunc(req.OS, 32), ClientIP(r), clientVersion(r))
	if err != nil {
		writeDBErr(w, err)
		return
	}
	tok, _, err := a.Store.CreateSession(r.Context(), u.ID, devID, sessionTTL)
	if err != nil {
		writeDBErr(w, err)
		return
	}
	spaces, err := a.Store.ListSpaces(r.Context(), u.ID)
	if err != nil {
		writeDBErr(w, err)
		return
	}
	slog.Info("client login", "user", u.Username, "device", name, "ip", ClientIP(r))
	writeJSON(w, http.StatusOK, proto.LoginResponse{Session: tok, UserID: u.ID, DeviceID: devID, Spaces: spaces, ReadOnly: u.ReadOnly})
}

// pairingTTL is how long a code for connecting a phone works.
const pairingTTL = 5 * time.Minute

func (a *API) pairing(w http.ResponseWriter, r *http.Request) {
	code, exp, err := a.Store.CreatePairingCode(r.Context(), session(r).UserID, pairingTTL)
	if err != nil {
		writeDBErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, proto.Pairing{Code: code, Expires: exp.UnixMilli()})
}

func trunc(s string, n int) string {
	if len(s) > n {
		return s[:n]
	}
	return s
}

// logout signs the device out: it leaves the device list, and its sessions end.
func (a *API) logout(w http.ResponseWriter, r *http.Request) {
	if id := session(r).DeviceID; id != 0 {
		a.Store.RevokeDevice(r.Context(), id)
	} else {
		a.Store.DeleteSession(r.Context(), bearer(r))
	}
	w.WriteHeader(http.StatusNoContent)
}

func (a *API) spaces(w http.ResponseWriter, r *http.Request) {
	sp, err := a.Store.ListSpaces(r.Context(), session(r).UserID)
	if err != nil {
		writeDBErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, sp)
}

func (a *API) getKeys(w http.ResponseWriter, r *http.Request) {
	k, err := a.Store.GetKeys(r.Context(), session(r).UserID)
	if err != nil {
		writeDBErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, k)
}

func (a *API) putKeys(w http.ResponseWriter, r *http.Request) {
	var k proto.Keys
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&k); err != nil {
		writeErr(w, http.StatusBadRequest, "bad request")
		return
	}
	if err := a.Store.SetKeys(r.Context(), session(r).UserID, &k); err != nil {
		if errors.Is(err, db.ErrConflict) {
			writeErr(w, http.StatusConflict, "encryption key already set by another device")
			return
		}
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// changeKeys stores a new passphrase-wrapped key set made by a client.
func (a *API) changeKeys(w http.ResponseWriter, r *http.Request) {
	var kc proto.KeyChange
	if err := json.NewDecoder(io.LimitReader(r.Body, 4<<20)).Decode(&kc); err != nil {
		writeErr(w, http.StatusBadRequest, "bad request")
		return
	}
	err := a.Store.ChangeKeys(r.Context(), session(r).UserID, &kc)
	switch {
	case errors.Is(err, db.ErrConflict):
		writeErr(w, http.StatusConflict, "the encryption keys changed meanwhile; unlock with the current passphrase and try again")
	case errors.Is(err, db.ErrBadKeyChange):
		writeErr(w, http.StatusBadRequest, err.Error())
	case err != nil:
		writeDBErr(w, err)
	default:
		w.WriteHeader(http.StatusNoContent)
	}
}

// oldKeyFiles lists files still encrypted with an older space key.
func (a *API) oldKeyFiles(w http.ResponseWriter, r *http.Request) {
	after, _ := strconv.ParseInt(r.URL.Query().Get("after"), 10, 64)
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	if limit <= 0 || limit > 1000 {
		limit = 500
	}
	out, err := a.Store.OldKeyFiles(r.Context(), spaceOf(r).ID, after, limit)
	if err != nil {
		writeDBErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// uncheckedFiles lists files uploaded before compression, for a client to
// compress.
func (a *API) uncheckedFiles(w http.ResponseWriter, r *http.Request) {
	after, _ := strconv.ParseInt(r.URL.Query().Get("after"), 10, 64)
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	if limit <= 0 || limit > 1000 {
		limit = 500
	}
	out, err := a.Store.UncheckedFiles(r.Context(), spaceOf(r).ID, after, limit)
	if err != nil {
		writeDBErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (a *API) changes(w http.ResponseWriter, r *http.Request) {
	since, _ := strconv.ParseInt(r.URL.Query().Get("since"), 10, 64)
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	if limit <= 0 || limit > 5000 {
		limit = 1000
	}
	resp, err := a.Store.Changes(r.Context(), spaceOf(r).ID, since, limit)
	if err != nil {
		writeDBErr(w, err)
		return
	}
	a.Store.TouchDevice(r.Context(), session(r).DeviceID, ClientIP(r), clientVersion(r))
	writeJSON(w, http.StatusOK, resp)
}

// uploadMeta reads what an upload declares: the path, base version and the
// headers describing the encrypted content. It writes the error response
// and returns false if they are bad or over quota.
func (a *API) uploadMeta(w http.ResponseWriter, r *http.Request) (db.Upload, bool) {
	s, sp := session(r), spaceOf(r)
	p, err := queryPath(r, "path")
	if err != nil {
		writeErr(w, http.StatusBadRequest, "bad path")
		return db.Upload{}, false
	}
	base, _ := strconv.ParseInt(r.URL.Query().Get("base_version"), 10, 64)
	plainSize, err1 := strconv.ParseInt(r.Header.Get(proto.HeaderPlainSize), 10, 64)
	mtime, err2 := strconv.ParseInt(r.Header.Get(proto.HeaderMTime), 10, 64)
	sha := strings.ToLower(r.Header.Get(proto.HeaderCipherSHA256))
	mac := strings.ToLower(r.Header.Get(proto.HeaderContentMAC))
	keyVersion, err3 := int64(0), error(nil)
	if h := r.Header.Get(proto.HeaderKeyVersion); h != "" {
		keyVersion, err3 = strconv.ParseInt(h, 10, 64)
	}
	if err1 != nil || err2 != nil || err3 != nil || keyVersion < 0 || len(sha) != 64 || len(mac) != 64 || plainSize < 0 {
		writeErr(w, http.StatusBadRequest, "missing or bad upload headers")
		return db.Upload{}, false
	}
	cipherSize, compression := gcrypto.CipherSize(plainSize), db.CompressionUnchecked
	switch r.Header.Get(proto.HeaderCompression) {
	case "": // a client from before compression
	case "none":
		compression = db.CompressionNone
	case "zstd":
		compression = db.CompressionZstd
		// Clients compress what shrinks, but judge by the start of a file: allow
		// zstd's worst case for the rest.
		n, err := strconv.ParseInt(r.Header.Get(proto.HeaderCipherSize), 10, 64)
		if err != nil || n < gcrypto.CipherSize(0) || n > gcrypto.CipherSize(plainSize+plainSize/128+1024) {
			writeErr(w, http.StatusBadRequest, "missing or bad encrypted size")
			return db.Upload{}, false
		}
		cipherSize = n
	default:
		writeErr(w, http.StatusBadRequest, "unknown compression")
		return db.Upload{}, false
	}
	if q := sp.Access.OwnerQuota; q > 0 {
		used, err := a.Store.UsedBytes(r.Context(), sp.Access.OwnerID)
		if err != nil {
			writeDBErr(w, err)
			return db.Upload{}, false
		}
		if used+plainSize > q {
			writeErr(w, http.StatusInsufficientStorage, "quota exceeded")
			return db.Upload{}, false
		}
	}
	return db.Upload{SpaceID: sp.ID, UserID: s.UserID, DeviceID: s.DeviceID, Path: p, BaseVersion: base,
		Size: plainSize, CipherSize: cipherSize, MTime: mtime, ContentMAC: mac, CipherSHA256: sha,
		KeyVersion: keyVersion, Reencrypt: r.Header.Get(proto.HeaderReencrypt) == "1", Compression: compression}, true
}

func (a *API) upload(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	s, sp := session(r), spaceOf(r)
	u, ok := a.uploadMeta(w, r)
	if !ok {
		return
	}
	p, cipherSize, sha := u.Path, u.CipherSize, u.CipherSHA256
	if r.ContentLength != cipherSize {
		writeErr(w, http.StatusBadRequest, "content length does not match encrypted size")
		return
	}
	release := a.Limiter.TryAcquire(s.UserID)
	if release == nil {
		w.Header().Set("Retry-After", "2")
		writeErr(w, http.StatusTooManyRequests, "too many parallel transfers")
		return
	}
	defer release()

	rec := func(ok bool, n int64, msg string) {
		a.Store.RecordTransfer(context.WithoutCancel(r.Context()), db.Transfer{UserID: s.UserID,
			DeviceID: sql.NullInt64{Int64: s.DeviceID, Valid: true}, Direction: "up", Path: p, Bytes: n,
			PlainBytes: sql.NullInt64{Int64: u.Size, Valid: ok}, DurationMS: time.Since(start).Milliseconds(), OK: ok, Error: msg})
	}

	vol, err := a.Storage.PickVolume(r.Context(), cipherSize)
	if err != nil {
		rec(false, 0, err.Error())
		if errors.Is(err, storage.ErrNoVolume) {
			writeErr(w, http.StatusInsufficientStorage, err.Error())
			return
		}
		writeDBErr(w, err)
		return
	}
	blob, err := a.Storage.Receive(vol, a.Metrics.CountReader(s.DeviceID, r.Body), cipherSize, sha)
	if err != nil {
		rec(false, 0, err.Error())
		if errors.Is(err, storage.ErrHashMismatch) {
			writeErr(w, http.StatusUnprocessableEntity, err.Error())
			return
		}
		slog.Warn("upload receive", "path", p, "err", err)
		writeErr(w, http.StatusBadRequest, "upload interrupted")
		return
	}
	u.BlobID, u.VolumeID = blob.ID, vol.ID
	entry, seq, err := a.Store.CommitUpload(r.Context(), u)
	if err != nil {
		blob.Discard()
		rec(false, cipherSize, err.Error())
		writeDBErr(w, err)
		return
	}
	a.Metrics.UploadDone(s.DeviceID)
	rec(true, cipherSize, "")
	a.Hub.Notify(sp.ID, seq)
	writeJSON(w, http.StatusOK, entry)
}

// ---- resumable uploads ----

func (a *API) startUpload(w http.ResponseWriter, r *http.Request) {
	u, ok := a.uploadMeta(w, r)
	if !ok {
		return
	}
	// Fail early on a conflict rather than after the whole file arrived;
	// the commit checks again.
	v, isDir, err := a.Store.FileVersionAt(r.Context(), u.SpaceID, u.Path)
	if err != nil {
		writeDBErr(w, err)
		return
	}
	if isDir || v != u.BaseVersion {
		writeErr(w, http.StatusConflict, "file changed on the server")
		return
	}
	vol, err := a.Storage.PickVolume(r.Context(), u.CipherSize)
	if err != nil {
		if errors.Is(err, storage.ErrNoVolume) {
			writeErr(w, http.StatusInsufficientStorage, err.Error())
			return
		}
		writeDBErr(w, err)
		return
	}
	u.VolumeID = vol.ID
	id := storage.NewUploadID()
	if err := a.Store.CreateUploadSession(r.Context(), id, u); err != nil {
		writeDBErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, proto.UploadStatus{ID: id})
}

// uploadSession loads the session named in the URL and its partial file.
func (a *API) uploadSession(w http.ResponseWriter, r *http.Request) (*db.UploadSession, string, bool) {
	s, sp := session(r), spaceOf(r)
	u, err := a.Store.GetUploadSession(r.Context(), r.PathValue("id"), s.UserID, sp.ID)
	if err != nil {
		writeDBErr(w, err)
		return nil, "", false
	}
	vol, err := a.Store.GetVolume(r.Context(), u.VolumeID)
	if err != nil {
		writeDBErr(w, err)
		return nil, "", false
	}
	return u, storage.PartPath(vol, u.ID), true
}

func (a *API) uploadStatus(w http.ResponseWriter, r *http.Request) {
	u, part, ok := a.uploadSession(w, r)
	if !ok {
		return
	}
	writeJSON(w, http.StatusOK, proto.UploadStatus{ID: u.ID, Received: storage.PartSize(part)})
}

func (a *API) uploadChunk(w http.ResponseWriter, r *http.Request) {
	s := session(r)
	u, part, ok := a.uploadSession(w, r)
	if !ok {
		return
	}
	offset, err := strconv.ParseInt(r.URL.Query().Get("offset"), 10, 64)
	if err != nil || offset < 0 {
		writeErr(w, http.StatusBadRequest, "bad offset")
		return
	}
	release := a.Limiter.TryAcquire(s.UserID)
	if release == nil {
		w.Header().Set("Retry-After", "2")
		writeErr(w, http.StatusTooManyRequests, "too many parallel transfers")
		return
	}
	defer release()
	n, err := storage.AppendPart(part, offset, a.Metrics.CountReader(s.DeviceID, r.Body), u.CipherSize)
	if errors.Is(err, storage.ErrOffset) {
		writeJSON(w, http.StatusRequestedRangeNotSatisfiable, proto.UploadStatus{ID: u.ID, Received: n})
		return
	}
	if err != nil {
		slog.Warn("upload chunk", "path", u.Path, "err", err)
		writeErr(w, http.StatusBadRequest, "upload interrupted")
		return
	}
	writeJSON(w, http.StatusOK, proto.UploadStatus{ID: u.ID, Received: n})
}

func (a *API) commitUploadSession(w http.ResponseWriter, r *http.Request) {
	s, sp := session(r), spaceOf(r)
	u, part, ok := a.uploadSession(w, r)
	if !ok {
		return
	}
	rec := func(ok bool, msg string) {
		a.Store.RecordTransfer(context.WithoutCancel(r.Context()), db.Transfer{UserID: s.UserID,
			DeviceID: sql.NullInt64{Int64: s.DeviceID, Valid: true}, Direction: "up", Path: u.Path, Bytes: u.CipherSize,
			PlainBytes: sql.NullInt64{Int64: u.Size, Valid: ok}, DurationMS: time.Since(u.CreatedAt).Milliseconds(), OK: ok, Error: msg})
	}
	if got := storage.PartSize(part); got != u.CipherSize {
		writeJSON(w, http.StatusRequestedRangeNotSatisfiable, proto.UploadStatus{ID: u.ID, Received: got})
		return
	}
	vol, err := a.Store.GetVolume(r.Context(), u.VolumeID)
	if err != nil {
		writeDBErr(w, err)
		return
	}
	blob, err := a.Storage.AdoptPart(vol, part, u.CipherSize, u.CipherSHA256)
	if err != nil {
		a.Store.DeleteUploadSession(r.Context(), u.ID)
		rec(false, err.Error())
		if errors.Is(err, storage.ErrHashMismatch) {
			writeErr(w, http.StatusUnprocessableEntity, err.Error())
			return
		}
		writeDBErr(w, err)
		return
	}
	a.Store.DeleteUploadSession(r.Context(), u.ID)
	u.BlobID = blob.ID
	entry, seq, err := a.Store.CommitUpload(r.Context(), u.Upload)
	if err != nil {
		blob.Discard()
		rec(false, err.Error())
		writeDBErr(w, err)
		return
	}
	a.Metrics.UploadDone(s.DeviceID)
	rec(true, "")
	a.Hub.Notify(sp.ID, seq)
	writeJSON(w, http.StatusOK, entry)
}

func (a *API) download(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	s, sp := session(r), spaceOf(r)
	fid, _ := strconv.ParseInt(r.PathValue("fid"), 10, 64)
	f, err := a.Store.GetFileByID(r.Context(), sp.ID, fid)
	if err != nil {
		writeDBErr(w, err)
		return
	}
	if want := r.URL.Query().Get("version"); f.Deleted || f.IsDir || !f.BlobID.Valid ||
		(want != "" && want != strconv.FormatInt(f.Version, 10)) {
		writeErr(w, http.StatusGone, "this version is no longer available")
		return
	}
	release := a.Limiter.TryAcquire(s.UserID)
	if release == nil {
		w.Header().Set("Retry-After", "2")
		writeErr(w, http.StatusTooManyRequests, "too many parallel transfers")
		return
	}
	defer release()
	file, err := a.Storage.Open(r.Context(), f.BlobID.String)
	if err != nil {
		slog.Error("download open blob", "blob", f.BlobID.String, "err", err)
		writeErr(w, http.StatusInternalServerError, "blob unavailable")
		return
	}
	defer file.Close()

	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Length", strconv.FormatInt(f.CipherSize, 10))
	w.Header().Set(proto.HeaderCipherSHA256, f.CipherSHA256)
	w.Header().Set(proto.HeaderContentMAC, f.ContentMAC)
	n, err := io.Copy(a.Metrics.CountWriter(s.DeviceID, w), file)
	ok := err == nil && n == f.CipherSize
	msg := ""
	if err != nil {
		msg = err.Error()
	}
	if ok {
		a.Metrics.DownloadDone(s.DeviceID)
	}
	a.Store.RecordTransfer(context.WithoutCancel(r.Context()), db.Transfer{UserID: s.UserID,
		DeviceID: sql.NullInt64{Int64: s.DeviceID, Valid: true}, Direction: "down", Path: f.Path, Bytes: n,
		PlainBytes: sql.NullInt64{Int64: f.Size, Valid: ok}, DurationMS: time.Since(start).Milliseconds(), OK: ok, Error: msg})
}

func (a *API) deleteFile(w http.ResponseWriter, r *http.Request) {
	s, sp := session(r), spaceOf(r)
	p, err := queryPath(r, "path")
	if err != nil {
		writeErr(w, http.StatusBadRequest, "bad path")
		return
	}
	base, _ := strconv.ParseInt(r.URL.Query().Get("base_version"), 10, 64)
	seq, err := a.Store.Delete(r.Context(), sp.ID, s.UserID, s.DeviceID, p, base)
	if err != nil {
		writeDBErr(w, err)
		return
	}
	a.Hub.Notify(sp.ID, seq)
	writeJSON(w, http.StatusOK, map[string]int64{"seq": seq})
}

func (a *API) mkdir(w http.ResponseWriter, r *http.Request) {
	s, sp := session(r), spaceOf(r)
	var req proto.MkdirRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "bad request")
		return
	}
	p, err := proto.CleanPath(req.Path)
	if err != nil || p == "" {
		writeErr(w, http.StatusBadRequest, "bad path")
		return
	}
	seq, err := a.Store.Mkdir(r.Context(), sp.ID, s.UserID, s.DeviceID, p)
	if err != nil {
		writeDBErr(w, err)
		return
	}
	a.Hub.Notify(sp.ID, seq)
	writeJSON(w, http.StatusOK, map[string]int64{"seq": seq})
}

func (a *API) move(w http.ResponseWriter, r *http.Request) {
	s, sp := session(r), spaceOf(r)
	var req proto.MoveRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "bad request")
		return
	}
	from, err1 := proto.CleanPath(req.From)
	to, err2 := proto.CleanPath(req.To)
	if err1 != nil || err2 != nil || from == "" || to == "" {
		writeErr(w, http.StatusBadRequest, "bad path")
		return
	}
	entries, seq, err := a.Store.Move(r.Context(), sp.ID, s.UserID, s.DeviceID, from, to, req.BaseVersion)
	if err != nil {
		writeDBErr(w, err)
		return
	}
	a.Hub.Notify(sp.ID, seq)
	writeJSON(w, http.StatusOK, proto.MoveResponse{Seq: seq, Entries: entries})
}

// ws keeps a WebSocket open to push change events. The server pings the
// client every 5 s; the round trip time is the device's latency.
func (a *API) ws(w http.ResponseWriter, r *http.Request) {
	s := session(r)
	spaces, err := a.Store.ListSpaces(r.Context(), s.UserID)
	if err != nil {
		writeDBErr(w, err)
		return
	}
	c, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	defer c.CloseNow()
	ctx := c.CloseRead(r.Context())

	ids := make([]int64, len(spaces))
	for i, sp := range spaces {
		ids[i] = sp.ID
	}
	ch := make(chan proto.Event, 16)
	a.Hub.Subscribe(append(ids, userTopic(s.UserID)), ch)
	defer a.Hub.Unsubscribe(ch)
	a.Store.TouchDevice(ctx, s.DeviceID, ClientIP(r), clientVersion(r))

	ping := time.NewTicker(5 * time.Second) // < metrics.Interval: every interval gets a sample
	defer ping.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case ev := <-ch:
			b, _ := json.Marshal(ev)
			wctx, cancel := context.WithTimeout(ctx, 10*time.Second)
			err := c.Write(wctx, websocket.MessageText, b)
			cancel()
			if err != nil {
				return
			}
		case <-ping.C:
			pctx, cancel := context.WithTimeout(ctx, 10*time.Second)
			t0 := time.Now()
			err := c.Ping(pctx)
			cancel()
			if err != nil {
				return
			}
			rtt := time.Since(t0)
			a.Metrics.Latency(s.DeviceID, rtt)
			a.Store.SetDeviceLatency(ctx, s.DeviceID, float64(rtt.Microseconds())/1000)
		}
	}
}

// ---- versions and trash ----

func (a *API) versions(w http.ResponseWriter, r *http.Request) {
	p, err := queryPath(r, "path")
	if err != nil {
		writeErr(w, http.StatusBadRequest, "bad path")
		return
	}
	out, err := a.Store.Versions(r.Context(), spaceOf(r).ID, p)
	if err != nil {
		writeDBErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (a *API) trash(w http.ResponseWriter, r *http.Request) {
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	if limit <= 0 || limit > 5000 {
		limit = 1000
	}
	out, err := a.Store.Trash(r.Context(), spaceOf(r).ID, r.URL.Query().Get("q"), limit)
	if err != nil {
		writeDBErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// deleteForever removes a deleted file and its earlier versions for good.
func (a *API) deleteForever(w http.ResponseWriter, r *http.Request) {
	vid, err := strconv.ParseInt(r.PathValue("vid"), 10, 64)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "bad version id")
		return
	}
	if err := a.Store.DeleteForever(r.Context(), spaceOf(r).ID, vid); err != nil {
		writeDBErr(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (a *API) restore(w http.ResponseWriter, r *http.Request) {
	s, sp := session(r), spaceOf(r)
	var req proto.RestoreRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "bad request")
		return
	}
	to := ""
	if req.Path != "" {
		var err error
		if to, err = proto.CleanPath(req.Path); err != nil || to == "" {
			writeErr(w, http.StatusBadRequest, "bad path")
			return
		}
	}
	entry, seq, err := a.Store.Restore(r.Context(), sp.ID, s.UserID, s.DeviceID, req.VersionID, to)
	if err != nil {
		writeDBErr(w, err)
		return
	}
	a.Hub.Notify(sp.ID, seq)
	writeJSON(w, http.StatusOK, entry)
}
