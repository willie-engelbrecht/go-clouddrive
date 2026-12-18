package client_test

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"go-clouddrive/internal/client/apiclient"
	"go-clouddrive/internal/client/core"
	"go-clouddrive/internal/shared/proto"
)

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(30 * time.Second); !ok(); time.Sleep(200 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("timed out: %s", what)
		}
	}
}

func share(c *core.Client) *proto.Space {
	for _, sp := range c.Spaces() {
		if sp.Kind == "shared" {
			return &sp
		}
	}
	return nil
}

// TestSharing shares a folder between two users and checks roles, private
// files staying private, and that neither removing a member nor deleting
// the folder locally loses anyone's files.
func TestSharing(t *testing.T) {
	ctx := context.Background()
	srv, url := startServer(t)
	for _, u := range []string{"alice", "bob", "carol"} {
		if _, err := srv.Store.CreateUser(ctx, u, "user", 0); err != nil {
			t.Fatal(err)
		}
	}
	ca, a, err := signIn(t, srv, url, "alice", "A", autoPrompt{"alice passphrase"})
	if err != nil {
		t.Fatal(err)
	}
	cb, b, err := signIn(t, srv, url, "bob", "B", autoPrompt{"bob's passphrase"})
	if err != nil {
		t.Fatal(err)
	}
	// Bob has a folder of his own where the shared one would go.
	write(t, filepath.Join(b, "Shared", "Team", "private.txt"), []byte("bob only"))
	eventually(t, "bob's private file uploads", func() bool {
		return cb.Status().State.String() == "Up to date" && onServer(t, cb, 0)["Shared/Team/private.txt"]
	})

	sp, err := ca.CreateShare(ctx, nil, "Team")
	if err != nil {
		t.Fatal(err)
	}
	if err := ca.Invite(ctx, sp.ID, "nobody", "editor"); err == nil || !strings.Contains(err.Error(), "no user") {
		t.Fatalf("inviting an unknown user: %v", err)
	}
	if err := ca.Invite(ctx, sp.ID, "carol", "editor"); apiclient.StatusOf(err) != http.StatusConflict {
		t.Fatalf("inviting a user without a key pair: %v", err)
	}
	if err := ca.Invite(ctx, sp.ID, "bob", "editor"); err != nil {
		t.Fatal(err)
	}
	ta := filepath.Join(a, "Shared", "Team")
	write(t, filepath.Join(ta, "plan.txt"), []byte("plan"))
	eventually(t, "bob sees the share", func() bool { return share(cb) != nil })
	tb := ""
	eventually(t, "bob gets the file", func() bool {
		m, _ := filepath.Glob(filepath.Join(b, "Shared", "Team (*)", "plan.txt"))
		if len(m) == 1 {
			tb = filepath.Dir(m[0])
		}
		return tb != ""
	})
	waitFile(t, filepath.Join(tb, "plan.txt"), "plan")

	t.Run("editor writes, private files stay private", func(t *testing.T) {
		write(t, filepath.Join(tb, "sub", "from-bob.txt"), []byte("hi"))
		waitFile(t, filepath.Join(ta, "sub", "from-bob.txt"), "hi")
		for p := range onServer(t, ca, sp.ID) {
			if strings.Contains(p, "private") {
				t.Fatalf("bob's private file is in the shared folder: %s", p)
			}
		}
		for p := range onServer(t, ca, 0) {
			if strings.HasPrefix(p, "Shared/Team") {
				t.Fatalf("shared file also in alice's own space: %s", p)
			}
		}
		if id, rel, err := ca.Locate(filepath.Join(ta, "plan.txt")); err != nil || id != sp.ID || rel != "plan.txt" {
			t.Fatalf("locate: %d %q %v", id, rel, err)
		}
	})

	t.Run("only the owner manages members", func(t *testing.T) {
		if err := cb.API().AddMember(ctx, sp.ID, proto.AddMemberRequest{Username: "alice", Role: "viewer"}); apiclient.StatusOf(err) != http.StatusForbidden {
			t.Fatalf("editor added a member: %v", err)
		}
		if err := cb.API().DeleteShare(ctx, sp.ID); apiclient.StatusOf(err) != http.StatusForbidden {
			t.Fatalf("editor deleted the share: %v", err)
		}
		ms, err := cb.API().Members(ctx, sp.ID)
		if err != nil || len(ms) != 2 || ms[0].Username != "alice" || ms[0].Role != "owner" {
			t.Fatalf("members: %+v %v", ms, err)
		}
		if err := cb.API().RemoveMember(ctx, sp.ID, ms[0].UserID); apiclient.StatusOf(err) != http.StatusForbidden {
			t.Fatalf("editor removed the owner: %v", err)
		}
		// A personal space cannot be shared.
		if err := ca.API().AddMember(ctx, ca.Spaces()[0].ID, proto.AddMemberRequest{Username: "bob", Role: "editor",
			SealedKeys: map[int64][]byte{1: make([]byte, 92)}}); apiclient.StatusOf(err) != http.StatusBadRequest {
			t.Fatalf("personal space shared: %v", err)
		}
	})

	t.Run("folder deleted locally comes back", func(t *testing.T) {
		aside := filepath.Join(t.TempDir(), "moved")
		if err := os.Rename(ta, aside); err != nil {
			t.Fatal(err)
		}
		waitFile(t, filepath.Join(ta, "plan.txt"), "plan")
		waitFile(t, filepath.Join(ta, "sub", "from-bob.txt"), "hi")
		time.Sleep(3 * time.Second)
		if s := onServer(t, cb, sp.ID); !s["plan.txt"] || !s["sub/from-bob.txt"] {
			t.Fatalf("files were deleted for everyone: %v", s)
		}
	})

	t.Run("passphrase change keeps the share", func(t *testing.T) {
		if _, err := cb.ChangePassphrase(ctx, nil, "bob's new passphrase", true); err != nil {
			t.Fatal(err)
		}
		write(t, filepath.Join(ta, "after.txt"), []byte("after"))
		waitFile(t, filepath.Join(tb, "after.txt"), "after")
	})

	t.Run("viewer", func(t *testing.T) {
		if err := ca.Invite(ctx, sp.ID, "bob", "viewer"); err != nil {
			t.Fatal(err)
		}
		eventually(t, "bob becomes a viewer", func() bool { s := share(cb); return s != nil && s.ReadOnly })
		if err := cb.API().Mkdir(ctx, sp.ID, "nope"); apiclient.StatusOf(err) != http.StatusForbidden {
			t.Fatalf("viewer wrote: %v", err)
		}
		write(t, filepath.Join(ta, "plan.txt"), []byte("plan 2"))
		waitFile(t, filepath.Join(tb, "plan.txt"), "plan 2")
	})

	t.Run("removed member keeps a copy outside the sync folder", func(t *testing.T) {
		ms, _ := ca.API().Members(ctx, sp.ID)
		if err := ca.API().RemoveMember(ctx, sp.ID, ms[1].UserID); err != nil {
			t.Fatal(err)
		}
		waitFile(t, filepath.Join(b+" - no longer shared", filepath.Base(tb), "plan.txt"), "plan 2")
		if _, err := cb.API().Changes(ctx, sp.ID, 0); apiclient.StatusOf(err) != http.StatusNotFound {
			t.Fatalf("removed member still reads: %v", err)
		}
		waitFile(t, filepath.Join(b, "Shared", "Team", "private.txt"), "bob only")
		if s := onServer(t, ca, sp.ID); !s["plan.txt"] || !s["sub/from-bob.txt"] {
			t.Fatalf("the owner lost files: %v", s)
		}
	})

	t.Run("owner deletes only an empty share", func(t *testing.T) {
		if err := ca.LeaveShare(ctx, *share(ca)); apiclient.StatusOf(err) != http.StatusConflict {
			t.Fatalf("deleted a share with files: %v", err)
		}
		for _, n := range []string{"plan.txt", "after.txt", "sub"} {
			os.RemoveAll(filepath.Join(ta, n))
		}
		eventually(t, "share is empty", func() bool { return len(onServer(t, ca, sp.ID)) == 0 })
		if err := ca.LeaveShare(ctx, *share(ca)); err != nil {
			t.Fatal(err)
		}
		if share(ca) != nil {
			t.Fatal("deleted share still listed")
		}
	})
}

// onServer lists the live paths of a space (0: the personal one).
func onServer(t *testing.T, c *core.Client, space int64) map[string]bool {
	t.Helper()
	if space == 0 {
		for _, sp := range c.Spaces() {
			if sp.Kind == "personal" {
				space = sp.ID
			}
		}
	}
	ch, err := c.API().Changes(context.Background(), space, 0)
	if err != nil {
		t.Fatal(err)
	}
	m := map[string]bool{}
	for _, e := range ch.Entries {
		if !e.Deleted {
			m[e.Path] = true
		} else {
			delete(m, e.Path)
		}
	}
	return m
}
