package server_test

import (
	"bytes"
	"context"
	"encoding/json"
	"testing"

	"go-clouddrive/internal/shared/proto"
)

// A device that signs in again with the same key keeps its row in the
// device list (and its earlier sessions end); signing out takes it off the
// list.
func TestDeviceKey(t *testing.T) {
	srv, hs := newTestServer(t)
	ctx := context.Background()
	u, err := srv.Store.CreateUser(ctx, "dora", "user", 0)
	if err != nil {
		t.Fatal(err)
	}
	signIn := func(key string) (*client, int64) {
		t.Helper()
		tok, err := srv.Store.CreateToken(ctx, u.ID, "test")
		if err != nil {
			t.Fatal(err)
		}
		c := &client{t: t, base: hs.URL + proto.APIPrefix}
		b, _ := json.Marshal(proto.LoginRequest{Username: "dora", Token: tok, DeviceName: "phone", OS: "android", DeviceKey: key})
		lr := decode[proto.LoginResponse](t, c.do("POST", "/login", bytes.NewReader(b), nil), 200)
		c.session = lr.Session
		return c, lr.DeviceID
	}
	listed := func() map[int64]bool {
		t.Helper()
		ds, err := srv.Store.ListDevices(ctx)
		if err != nil {
			t.Fatal(err)
		}
		m := map[int64]bool{}
		for _, d := range ds {
			if d.UserID == u.ID {
				m[d.ID] = true
			}
		}
		return m
	}

	c1, d1 := signIn("aaaa")
	c2, d2 := signIn("aaaa")
	if d2 != d1 {
		t.Fatalf("same key: device %d, then %d", d1, d2)
	}
	decode[any](t, c1.do("GET", "/spaces", nil, nil), 401) // the earlier session ended
	decode[any](t, c2.do("GET", "/spaces", nil, nil), 200)

	_, d3 := signIn("bbbb")
	_, d4 := signIn("")
	_, d5 := signIn("")
	if d3 == d1 || d4 == d1 || d4 == d3 || d5 == d4 {
		t.Fatalf("other key or none must be a new device: %d %d %d %d %d", d1, d3, d4, d5, d1)
	}
	if got := listed(); len(got) != 4 {
		t.Fatalf("listed %v, want 4 devices", got)
	}

	decode[any](t, c2.do("POST", "/logout", nil, nil), 204)
	if listed()[d1] {
		t.Fatal("signed-out device is still listed")
	}
	decode[any](t, c2.do("GET", "/spaces", nil, nil), 401)

	_, d6 := signIn("aaaa") // signing in again brings it back
	if d6 != d1 || !listed()[d1] {
		t.Fatalf("signing in again: device %d (want %d), listed %v", d6, d1, listed())
	}
}
