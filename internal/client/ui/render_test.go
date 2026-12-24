package ui

import (
	"encoding/json"
	"image/color"
	"image/png"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"fyne.io/fyne/v2"
	"fyne.io/fyne/v2/container"
	"fyne.io/fyne/v2/test"
	"fyne.io/fyne/v2/theme"
	"fyne.io/fyne/v2/widget"

	"go-clouddrive/internal/client/core"
	"go-clouddrive/internal/client/state"
	"go-clouddrive/internal/shared/proto"
)

// TestRenderWindows renders each window offscreen with synthetic data and,
// if GOCD_RENDER_DIR is set, saves PNG screenshots there for review.
func TestRenderWindows(t *testing.T) {
	t.Setenv("GOCD_NO_KEYRING", "1")
	fa := test.NewTempApp(t)
	fa.Settings().SetTheme(blueTheme{})

	c, err := core.Open(t.TempDir(), slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	c.Cfg.ServerURL, c.Cfg.Username = "https://cloud.example.com:8443", "willie"

	// The normal logo, not the Christmas one, whatever today's date.
	defer func(f func() time.Time) { now = f }(now)
	now = func() time.Time { return time.Date(2026, 6, 15, 12, 0, 0, 0, time.Local) }

	// Performance data: real server telemetry from a busy hour (testdata),
	// one row per second for 5 minutes.
	var perf struct {
		Up, Down []float64
		Latency  []*float64
	}
	b, err := os.ReadFile("testdata/perf.json")
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(b, &perf); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	for i := range perf.Up {
		ts := now.Add(-time.Duration(len(perf.Up)-i) * time.Second)
		c.Stats.UpRate.Add(ts, perf.Up[i])
		c.Stats.DownRate.Add(ts, perf.Down[i])
		if i%10 == 9 && perf.Latency[i/10] != nil {
			c.Stats.Latency.Add(ts, *perf.Latency[i/10])
		}
	}
	c.Stats.TotalUp.Store(5 << 30)
	c.Stats.TotalDown.Store(7 << 30)
	c.Stats.SessionUp.Store(420 << 20)
	c.Stats.SessionDown.Store(910 << 20)
	c.Stats.FilesUp.Store(314)
	c.Stats.FilesDown.Store(517)
	sent := []float64{0.99, 0.62, 0.31, 1} // compressed and encrypted, as a share of the size
	for i, p := range []string{"photos/2026/img_12.jpg", "big files/disk image.iso", "notes.txt", "proj1/suba/file6.dat"} {
		c.State.AddHistory(state.Record{Time: now.Add(-time.Duration(i) * time.Minute), Up: i%2 == 0, Path: p,
			Bytes: int64(1+i*i) << 20, Sent: int64(sent[i] * float64(int64(1+i*i)<<20)), Duration: time.Duration(200+i*300) * time.Millisecond, OK: i != 3, Err: map[bool]string{true: "", false: "server: 507 quota exceeded"}[i != 3]})
	}

	a := &App{fyne: fa, c: c, log: slog.Default(), cfgDir: t.TempDir(), windows: map[string]fyne.Window{}, visible: map[string]bool{},
		folder: c.Cfg.SyncDir}
	a.showPerformance()
	a.showHistory()
	a.showSettings()
	a.showLogin()
	c.Cfg.Excluded = []string{"Photos", "Videos"}
	a.showChooseFolders()
	a.showSharing()
	a.showRestore()
	v := core.Vault{Space: proto.Space{ID: 7, Name: "Private papers", Kind: "shared", Role: "owner", Vault: true}}
	a.showVaults()
	a.openVaultWindow(v)
	a.showVaultPassword(v, "")
	a.freshWindow("vault-rows", "", fyne.NewSize(600, 120), func(w fyne.Window) {
		shared := v
		shared.Role, shared.Unlocked = "viewer", true
		w.SetContent(container.NewVBox(a.vaultRow(v), a.vaultRow(shared)))
	})

	// Windows only refresh while visible: reopening one after closing it must
	// mark it visible again (it stayed frozen before).
	a.visible["perf"], a.visible["history"] = false, false // what the close button does
	a.showPerformance()
	a.showHistory()
	if !a.visible["perf"] || !a.visible["history"] {
		t.Error("reopened windows are not marked visible, so they stop updating")
	}

	// The history search box filters by file name.
	var search *widget.Entry
	var labels []string
	var walk func(o fyne.CanvasObject)
	walk = func(o fyne.CanvasObject) {
		switch v := o.(type) {
		case *widget.Entry:
			search = v
		case *widget.Label:
			labels = append(labels, v.Text)
		case *fyne.Container:
			for _, c := range v.Objects {
				walk(c)
			}
		case *container.ThemeOverride:
			walk(v.Content)
		}
	}
	walk(a.windows["history"].Content())
	if search == nil {
		t.Fatal("history window has no search box")
	}
	test.Type(search, "IMG")
	labels = nil
	walk(a.windows["history"].Content())
	if !slices.ContainsFunc(labels, func(s string) bool { return strings.HasPrefix(s, "1 matching") }) {
		t.Errorf("search for IMG: summary labels %q, want one starting with \"1 matching\"", labels)
	}
	search.SetText("")

	// The question when syncing finds the server's certificate changed.
	a.showTrust(strings.Repeat("3f9a", 16), true)
	for _, w := range fa.Driver().AllWindows() {
		if w.Title() == "Trust this server?" {
			a.windows["trust"] = w
		}
	}
	if a.windows["trust"] == nil {
		t.Error("no window asks to trust the changed certificate")
	}

	out := os.Getenv("GOCD_RENDER_DIR")
	for name, w := range a.windows {
		img := w.Canvas().Capture()
		if img.Bounds().Dx() < 100 {
			t.Errorf("%s: empty render", name)
		}
		if out == "" {
			continue
		}
		f, err := os.Create(filepath.Join(out, name+".png"))
		if err != nil {
			t.Fatal(err)
		}
		png.Encode(f, img)
		f.Close()
	}

	// The history in the light variant, where the "Verified" green must be readable.
	fa.Settings().SetTheme(lightOnly{})
	if out != "" {
		f, err := os.Create(filepath.Join(out, "history-light.png"))
		if err != nil {
			t.Fatal(err)
		}
		png.Encode(f, a.windows["history"].Canvas().Capture())
		f.Close()
	}
}

// lightOnly is blueTheme forced to its light variant.
type lightOnly struct{ blueTheme }

func (t lightOnly) Color(n fyne.ThemeColorName, _ fyne.ThemeVariant) color.Color {
	return t.blueTheme.Color(n, theme.VariantLight)
}
