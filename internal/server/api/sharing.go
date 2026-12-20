package api

import (
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"unicode/utf8"

	"go-clouddrive/internal/server/db"
	"go-clouddrive/internal/shared/gcrypto"
	"go-clouddrive/internal/shared/proto"
)

func (a *API) sharingRoutes(mux *http.ServeMux, p string) {
	mux.HandleFunc("POST "+p+"/shares", a.auth(a.createShare))
	mux.HandleFunc("GET "+p+"/users/{name}/public-key", a.auth(a.publicKey))
	mux.HandleFunc("GET "+p+"/spaces/{sid}/members", a.auth(a.space(false, a.members)))
	mux.HandleFunc("POST "+p+"/spaces/{sid}/members", a.auth(a.space(false, a.owner(a.addMember))))
	mux.HandleFunc("DELETE "+p+"/spaces/{sid}/members/{uid}", a.auth(a.space(false, a.removeMember)))
	mux.HandleFunc("PUT "+p+"/spaces/{sid}/vault-password", a.auth(a.space(false, a.owner(a.vaultPassword))))
	mux.HandleFunc("PUT "+p+"/spaces/{sid}/vault-recovery", a.auth(a.space(false, a.vaultRecovery)))
	mux.HandleFunc("DELETE "+p+"/spaces/{sid}", a.auth(a.space(false, a.owner(a.deleteShare))))
}

// owner lets only the owner of the space through.
func (a *API) owner(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if spaceOf(r).Access.Role != "owner" {
			writeErr(w, http.StatusForbidden, "only the owner of the folder can do this")
			return
		}
		next(w, r)
	}
}

func writeShareErr(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, db.ErrNotEmpty), errors.Is(err, db.ErrNoPublicKey):
		writeErr(w, http.StatusConflict, err.Error())
	case errors.Is(err, db.ErrBadShare):
		writeErr(w, http.StatusBadRequest, err.Error())
	default:
		writeDBErr(w, err)
	}
}

func (a *API) createShare(w http.ResponseWriter, r *http.Request) {
	s := session(r)
	var req proto.CreateShareRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "bad request")
		return
	}
	req.Name = strings.TrimSpace(req.Name)
	if req.Name == "" || utf8.RuneCountInString(req.Name) > 100 || len(req.WrappedKey) == 0 || len(req.WrappedKey) > 256 || len(req.Recovery) > 256 {
		writeErr(w, http.StatusBadRequest, "a name of at most 100 characters is needed")
		return
	}
	u, err := a.Store.GetUser(r.Context(), s.UserID)
	if err != nil {
		writeDBErr(w, err)
		return
	}
	if u.ReadOnly {
		writeErr(w, http.StatusForbidden, "read-only")
		return
	}
	sp, err := a.Store.CreateShare(r.Context(), s.UserID, req)
	if err != nil {
		writeDBErr(w, err)
		return
	}
	slog.Info("shared folder created", "space", sp.ID, "user", s.UserID)
	a.Hub.NotifyUser(s.UserID)
	writeJSON(w, http.StatusOK, sp)
}

// vaultPassword stores a vault's key locked by a new password.
func (a *API) vaultPassword(w http.ResponseWriter, r *http.Request) {
	var req proto.VaultPasswordRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "bad request")
		return
	}
	for _, k := range req.Keys {
		if len(k) <= gcrypto.KeySize || len(k) > 256 {
			writeErr(w, http.StatusBadRequest, "bad sealed key")
			return
		}
	}
	if err := a.Store.SetVaultPassword(r.Context(), spaceOf(r).ID, req.Keys); err != nil {
		writeShareErr(w, err)
		return
	}
	slog.Info("vault password changed", "space", spaceOf(r).ID)
	w.WriteHeader(http.StatusNoContent)
}

func (a *API) vaultRecovery(w http.ResponseWriter, r *http.Request) {
	var req proto.VaultRecoveryRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&req); err != nil ||
		len(req.Recovery) <= gcrypto.KeySize || len(req.Recovery) > 256 {
		writeErr(w, http.StatusBadRequest, "bad request")
		return
	}
	if err := a.Store.SetVaultRecovery(r.Context(), spaceOf(r).ID, session(r).UserID, req.Recovery); err != nil {
		writeDBErr(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (a *API) publicKey(w http.ResponseWriter, r *http.Request) {
	key, err := a.Store.PublicKey(r.Context(), r.PathValue("name"))
	if err != nil {
		writeShareErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, proto.PublicKey{Key: key})
}

func (a *API) members(w http.ResponseWriter, r *http.Request) {
	m, err := a.Store.Members(r.Context(), spaceOf(r).ID)
	if err != nil {
		writeDBErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, m)
}

func (a *API) addMember(w http.ResponseWriter, r *http.Request) {
	var req proto.AddMemberRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 256<<10)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "bad request")
		return
	}
	for _, k := range req.SealedKeys {
		if len(k) <= gcrypto.KeySize || len(k) > 256 {
			writeErr(w, http.StatusBadRequest, "bad sealed key")
			return
		}
	}
	uid, err := a.Store.AddMember(r.Context(), spaceOf(r).ID, strings.TrimSpace(req.Username), req.Role, req.SealedKeys)
	if err != nil {
		writeShareErr(w, err)
		return
	}
	slog.Info("shared folder member set", "space", spaceOf(r).ID, "user", uid, "role", req.Role)
	a.Hub.NotifyUser(uid)
	w.WriteHeader(http.StatusNoContent)
}

// removeMember removes {uid} (owner only), or the caller ("me": leave).
func (a *API) removeMember(w http.ResponseWriter, r *http.Request) {
	uid := session(r).UserID
	if id := r.PathValue("uid"); id != "me" {
		n, err := strconv.ParseInt(id, 10, 64)
		if err != nil {
			writeErr(w, http.StatusBadRequest, "bad user id")
			return
		}
		if n != uid && spaceOf(r).Access.Role != "owner" {
			writeErr(w, http.StatusForbidden, "only the owner of the shared folder can do this")
			return
		}
		uid = n
	}
	if err := a.Store.RemoveMember(r.Context(), spaceOf(r).ID, uid); err != nil {
		writeShareErr(w, err)
		return
	}
	slog.Info("shared folder member removed", "space", spaceOf(r).ID, "user", uid)
	a.Hub.NotifyUser(uid)
	w.WriteHeader(http.StatusNoContent)
}

func (a *API) deleteShare(w http.ResponseWriter, r *http.Request) {
	members, err := a.Store.Members(r.Context(), spaceOf(r).ID)
	if err != nil {
		writeDBErr(w, err)
		return
	}
	if err := a.Store.DeleteShare(r.Context(), spaceOf(r).ID); err != nil {
		writeShareErr(w, err)
		return
	}
	slog.Info("shared folder deleted", "space", spaceOf(r).ID)
	for _, m := range members {
		a.Hub.NotifyUser(m.UserID)
	}
	w.WriteHeader(http.StatusNoContent)
}
