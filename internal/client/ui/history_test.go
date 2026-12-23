package ui

import (
	"bytes"
	"image"
	"image/png"
	"io"
	"log/slog"
	"runtime"
	"testing"
	"time"

	"fyne.io/fyne/v2"
	"fyne.io/fyne/v2/container"
	"fyne.io/fyne/v2/test"
	"fyne.io/fyne/v2/widget"

	"go-clouddrive/internal/client/core"
	"go-clouddrive/internal/client/state"
)

// TestHistoryColumns checks that headings survive a column leaving the view
// and coming back, that a column width set by dragging is kept when the list
// updates, and that a failed transfer shows its error when selected.
func TestHistoryColumns(t *testing.T) {
	t.Setenv("GOCD_NO_KEYRING", "1")
	fa := test.NewTempApp(t)
	fa.Settings().SetTheme(blueTheme{})
	c, err := core.Open(t.TempDir(), slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	c.State.AddHistory(state.Record{Time: time.Now(), Up: true, Path: "bad.txt", Err: "server: 507 quota exceeded"})
	a := &App{fyne: fa, c: c, log: slog.Default(), windows: map[string]fyne.Window{}, visible: map[string]bool{}}
	a.showHistory()
	a.visible["history"] = false // no updates in the background
	w := a.windows["history"]

	var table *widget.Table
	var refresh *widget.Button
	var summary *widget.Label
	var walk func(o fyne.CanvasObject)
	walk = func(o fyne.CanvasObject) {
		switch v := o.(type) {
		case *widget.Table:
			table = v
		case *widget.Button:
			if v.Text == "Refresh" {
				refresh = v
			}
		case *widget.Label:
			summary = v
		case *fyne.Container:
			for _, c := range v.Objects {
				walk(c)
			}
		case *container.ThemeOverride:
			walk(v.Content)
		}
	}
	walk(w.Content())
	shot := func() []byte {
		var b bytes.Buffer
		img := w.Canvas().Capture()
		png.Encode(&b, img.(interface {
			SubImage(image.Rectangle) image.Image
		}).SubImage(image.Rect(0, 80, img.Bounds().Dx(), img.Bounds().Dy()))) // the table
		return b.Bytes()
	}

	test.Tap(refresh)
	before := shot()
	size := w.Canvas().Size()
	w.Resize(fyne.NewSize(350, size.Height)) // the last columns leave the view
	test.Tap(refresh)
	runtime.GC() // empties the table's pool of unused header cells,
	runtime.GC() // so it has to make new ones
	w.Resize(size)
	if !bytes.Equal(before, shot()) {
		t.Error("the table looks different after its columns left the view and came back")
	}

	table.SetColumnWidth(2, 300) // what dragging does
	before = shot()
	test.Tap(refresh)
	if !bytes.Equal(before, shot()) {
		t.Error("an update resets the column widths")
	}

	table.Select(widget.TableCellID{Row: 0, Col: 8})
	if want := "bad.txt: server: 507 quota exceeded"; summary.Text != want {
		t.Errorf("selected failed row shows %q, want %q", summary.Text, want)
	}
}
