package client_test

// A server and two desktop clients with known files, for testing the
// Android app (mobile/) against: its DriveTest and by hand. Runs only with
// GOCD_MOBILE_DIR set; see mobile/README.md.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"log/slog"
	"net"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"go-clouddrive/internal/client/core"
	"go-clouddrive/internal/server"
	"go-clouddrive/internal/server/config"
)

func picture(w, h int, c color.RGBA, jpg bool) []byte {
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.Set(x, y, color.RGBA{uint8(int(c.R) * x / w), c.G, uint8(int(c.B) * y / h), 255})
		}
	}
	var b bytes.Buffer
	if jpg {
		jpeg.Encode(&b, img, &jpeg.Options{Quality: 85})
	} else {
		png.Encode(&b, img)
	}
	return b.Bytes()
}

const minimalPDF = `%PDF-1.4
1 0 obj<</Type/Catalog/Pages 2 0 R>>endobj
2 0 obj<</Type/Pages/Kids[3 0 R]/Count 1>>endobj
3 0 obj<</Type/Page/Parent 2 0 R/MediaBox[0 0 300 400]/Contents 4 0 R/Resources<</Font<</F1 5 0 R>>>>>>endobj
4 0 obj<</Length 60>>stream
BT /F1 28 Tf 40 300 Td (Cloud Drive PDF) Tj ET
endstream endobj
5 0 obj<</Type/Font/Subtype/Type1/BaseFont/Helvetica>>endobj
trailer<</Root 1 0 R>>
%%EOF
`

func TestMobileHarness(t *testing.T) {
	base := os.Getenv("GOCD_MOBILE_DIR")
	if base == "" {
		t.Skip("GOCD_MOBILE_DIR not set")
	}
	t.Setenv("GOCD_NO_KEYRING", "1")
	os.RemoveAll(base)
	os.MkdirAll(base, 0o755)
	cfg, err := config.Load(os.Getenv("GOCD_TEST_ENV"))
	if err != nil {
		t.Fatal(err)
	}
	testDB := os.Getenv("DB_TEST_NAME") + "_mobile"
	if testDB == cfg.DBName || os.Getenv("DB_TEST_NAME") == "" {
		t.Fatal("DB_TEST_NAME")
	}
	root, _ := sql.Open("mysql", cfg.DSN(""))
	root.Exec("DROP DATABASE IF EXISTS `" + testDB + "`")
	root.Exec("CREATE DATABASE `" + testDB + "` CHARACTER SET utf8mb4 COLLATE utf8mb4_bin")
	root.Close()
	cfg.AdminPassword = "adminpass123"
	cfg.DefaultVolumePath = filepath.Join(base, "volume")
	srv, err := server.New(context.Background(), cfg, testDB)
	if err != nil {
		t.Fatal(err)
	}
	hs := httptest.NewUnstartedServer(srv.Handler)
	l, err := net.Listen("tcp", "127.0.0.1:8443")
	if err != nil {
		t.Fatal(err)
	}
	hs.Listener = l
	hs.StartTLS()
	defer hs.Close()
	sum := sha256.Sum256(hs.Certificate().Raw)
	pin := hex.EncodeToString(sum[:])
	url := "https://localhost:8443"
	ctx := context.Background()

	start := func(user, pass string) (*core.Client, string, string) {
		dir := filepath.Join(base, user)
		u, err := srv.Store.GetUserByName(ctx, user)
		if err != nil {
			u, _ = srv.Store.CreateUser(ctx, user, "user", 0)
		}
		logf, _ := os.Create(filepath.Join(base, user+".log"))
		c, err := core.Open(filepath.Join(dir, "cfg"), slog.New(slog.NewTextHandler(logf, nil)))
		if err != nil {
			t.Fatal(err)
		}
		c.Cfg.SyncDir = filepath.Join(dir, "sync")
		c.Cfg.PinnedCertSHA256 = pin
		tok, _ := srv.Store.CreateToken(ctx, u.ID, "desktop")
		if err := c.Login(ctx, url, user, tok, autoPrompt{pass}); err != nil {
			t.Fatal(err)
		}
		if err := c.Start(); err != nil {
			t.Fatal(err)
		}
		phoneTok, _ := srv.Store.CreateToken(ctx, u.ID, "phone")
		return c, c.Cfg.SyncDir, phoneTok
	}

	test, sync, phoneTok := start("test", "phone pass 123")
	defer test.Close()
	recovery := lastRecoveryKey
	w := func(rel string, b []byte) {
		p := filepath.Join(sync, filepath.FromSlash(rel))
		os.MkdirAll(filepath.Dir(p), 0o755)
		if err := os.WriteFile(p, b, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	w("Photos/sunset.jpg", picture(1600, 1200, color.RGBA{255, 120, 200, 0}, true))
	w("Photos/sea.png", picture(800, 600, color.RGBA{40, 160, 255, 0}, false))
	w("Photos/2024/forest.jpg", picture(1200, 1600, color.RGBA{30, 200, 60, 0}, true))
	w("Documents/report.pdf", []byte(minimalPDF))
	w("Documents/notes.txt", []byte("Hello from the desktop.\n"))
	w("Documents/budget.csv", []byte("item,cost\ncoffee,3\n"))
	w("Music/song.mp3", bytes.Repeat([]byte{0xff, 0xfb}, 4000))
	w("big.bin", random(12<<20))
	w("readme.md", []byte("# Cloud Drive test\n"))
	for i := 1; i <= 300; i++ {
		w(fmt.Sprintf("Many/file %03d.txt", i), []byte(fmt.Sprintf("file %d\n", i)))
	}

	v, err := test.CreateVault(ctx, "Secret", "vaultpass1")
	if err != nil {
		t.Fatal(err)
	}
	_ = v
	e2e, e2eSync, _ := start("e2etest", "e2e pass 123")
	defer e2e.Close()
	share, err := e2e.CreateShare(ctx, autoPrompt{"e2e pass 123"}, "Team")
	if err != nil {
		t.Fatal(err)
	}
	if err := e2e.Invite(ctx, share.ID, "test", "editor"); err != nil {
		t.Fatal(err)
	}
	time.Sleep(3 * time.Second)
	if _, err := test.UnlockVault(ctx, autoPrompt{"phone pass 123"}, v.ID, "vaultpass1"); err != nil {
		t.Logf("unlock vault: %v", err)
	}

	info := fmt.Sprintf("url=%s\nuser=test\ntoken=%s\npin=%s\npassphrase=phone pass 123\nvault=Secret / vaultpass1\nrecovery=%s\nsync=%s\ne2esync=%s\nvolume=%s\n",
		url, phoneTok, pin, recovery, sync, e2eSync, cfg.DefaultVolumePath)
	os.WriteFile(filepath.Join(base, "info.txt"), []byte(info), 0o644)
	t.Log(info)

	// Files for the vault and the shared folder, once they exist in the sync folders.
	put := func(dir, rel string, b []byte) {
		for i := 0; i < 60; i++ {
			if _, err := os.Stat(dir); err == nil {
				os.WriteFile(filepath.Join(dir, rel), b, 0o644)
				return
			}
			time.Sleep(time.Second)
		}
		t.Logf("%s never appeared", dir)
	}
	put(filepath.Join(sync, "Vaults", "Secret"), "diary.txt", []byte("secret diary\n"))
	put(filepath.Join(sync, "Vaults", "Secret"), "hidden.jpg", picture(600, 600, color.RGBA{200, 40, 40, 0}, true))
	put(filepath.Join(e2eSync, "Shared", "Team"), "plan.txt", []byte("team plan\n"))

	// Runs until GOCD_MOBILE_DIR/stop exists. Creating GOCD_MOBILE_DIR/pair
	// writes a pairing code for "test" to pairing.txt.
	for {
		if _, err := os.Stat(filepath.Join(base, "stop")); err == nil {
			return
		}
		if _, err := os.Stat(filepath.Join(base, "pair")); err == nil {
			os.Remove(filepath.Join(base, "pair"))
			if p, err := test.API().Pairing(ctx); err == nil {
				os.WriteFile(filepath.Join(base, "pairing.txt"), []byte(p.Code), 0o644)
			}
		}
		time.Sleep(time.Second)
	}
}
