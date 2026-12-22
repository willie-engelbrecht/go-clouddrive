package server_test

import (
	"bytes"
	"context"
	"encoding/json"
	"testing"

	"go-clouddrive/internal/shared/proto"
)

func TestPairing(t *testing.T) {
	srv, hs := newTestServer(t)
	alice := login(t, srv, hs, "alice")
	login(t, srv, hs, "bob")

	pair := func() string {
		p := decode[proto.Pairing](t, alice.do("POST", "/pairing", nil, nil), 200)
		if p.Code == "" || p.Expires == 0 {
			t.Fatalf("pairing: %+v", p)
		}
		return p.Code
	}
	try := func(user, code string, want int) {
		t.Helper()
		c := &client{t: t, base: hs.URL + proto.APIPrefix}
		b, _ := json.Marshal(proto.LoginRequest{Username: user, PairingCode: code, DeviceName: "phone", OS: "android"})
		lr := decode[proto.LoginResponse](t, c.do("POST", "/login", bytes.NewReader(b), nil), want)
		if want == 200 && (lr.Session == "" || len(lr.Spaces) == 0) {
			t.Fatalf("login: %+v", lr)
		}
	}

	// Pairing needs a session.
	anon := &client{t: t, base: hs.URL + proto.APIPrefix}
	decode[any](t, anon.do("POST", "/pairing", nil, nil), 401)

	code := pair()
	try("bob", code, 401) // another user's code
	try("alice", code, 200)
	try("alice", code, 401) // used once only

	code = pair()
	if _, err := srv.Store.DB.ExecContext(context.Background(), `UPDATE pairing_codes SET expires_at=NOW(3) - INTERVAL 1 SECOND`); err != nil {
		t.Fatal(err)
	}
	try("alice", code, 401) // expired
	try("alice", "gcp_wrong", 401)
}
