package ui

import (
	"fmt"
	"math"
	"strings"
	"time"

	"fyne.io/fyne/v2"
	"fyne.io/fyne/v2/container"
	"fyne.io/fyne/v2/theme"
	"fyne.io/fyne/v2/widget"

	"go-clouddrive/internal/client/state"
)

func humanBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for m := n / unit; m >= unit; m /= unit {
		div *= unit
		exp++
	}
	v := float64(n) / float64(div)
	if v < 10 {
		return fmt.Sprintf("%.2f %cB", v, "KMGTPE"[exp])
	}
	return fmt.Sprintf("%.1f %cB", v, "KMGTPE"[exp])
}

func humanRate(bps float64) string { return humanBytes(int64(bps)) + "/s" }

// savedText is how much compression saved on a transfer of size bytes sent
// as sent bytes, such as "62%"; "–" when unknown (records from before
// compression).
func savedText(size, sent int64) string {
	if size <= 0 || sent <= 0 {
		return "–"
	}
	return fmt.Sprintf("%.0f%%", max(0, 100-100*float64(sent)/float64(size)))
}

// showHistory lists recent uploads and downloads with speeds and times.
func (a *App) showHistory() {
	if _, ok := a.windows["history"]; ok {
		a.window("history", "", fyne.Size{}, nil) // show again; marks it visible so it updates
		return
	}
	var all, records []state.Record // records: the rows shown, filtered by the search box
	// Size is the file's, Sent what went over the network (compressed and
	// encrypted), Saved what compression saved.
	headers := []string{"Time", "", "File", "Size", "Sent", "Saved", "Speed", "Duration", "Result"}
	// File (column 2) takes the width the others leave (see fitColumns). The
	// others fit the longest text they show.
	widths := []float32{textWidth("2006-01-02 15:04:05", false), 18, 0,
		textWidth("1023.9 MB", false), textWidth("1023.9 MB", false), textWidth("Saved", true),
		textWidth("1023.9 MB/s", false), textWidth("59m59.999s", false), textWidth(resultText(state.Record{OK: true}), false)}

	table := widget.NewTable(
		func() (int, int) { return len(records), len(headers) },
		func() fyne.CanvasObject { return container.New(cellLayout{}, widget.NewLabel(""), widget.NewIcon(nil)) },
		func(id widget.TableCellID, o fyne.CanvasObject) {
			cell := o.(*fyne.Container).Objects
			l, arrow := cell[0].(*widget.Label), cell[1].(*widget.Icon)
			arrow.Hidden = id.Col != 1
			r := records[id.Row]
			l.Importance = widget.MediumImportance
			l.Alignment = fyne.TextAlignLeading
			l.Truncation = fyne.TextTruncateEllipsis
			switch id.Col {
			case 0:
				l.SetText(r.Time.Local().Format("2006-01-02 15:04:05"))
			case 1:
				l.SetText("")
				if r.Up {
					arrow.SetResource(arrowUp)
				} else {
					arrow.SetResource(arrowDown)
				}
			case 2:
				l.SetText(r.Path)
			case 3:
				l.Alignment = fyne.TextAlignTrailing
				l.SetText(humanBytes(r.Bytes))
			case 4:
				l.Alignment = fyne.TextAlignTrailing
				if r.Sent > 0 {
					l.SetText(humanBytes(r.Sent))
				} else {
					l.SetText("–")
				}
			case 5:
				l.Alignment = fyne.TextAlignTrailing
				l.SetText(savedText(r.Bytes, r.Sent))
			case 6:
				l.Alignment = fyne.TextAlignTrailing
				n := r.Sent // network speed
				if n == 0 {
					n = r.Bytes
				}
				if r.Duration > 0 {
					l.SetText(humanRate(float64(n) / r.Duration.Seconds()))
				} else {
					l.SetText("–")
				}
			case 7:
				l.Alignment = fyne.TextAlignTrailing
				l.SetText(r.Duration.Round(time.Millisecond).String())
			case 8:
				if r.OK {
					l.Importance = widget.SuccessImportance
				} else {
					l.Importance = widget.DangerImportance
				}
				l.SetText(resultText(r))
			}
		})
	table.ShowHeaderRow = true
	table.CreateHeader = func() fyne.CanvasObject {
		// With a theme of its own: the table does not pass its theme on to
		// header cells it creates later.
		return container.NewThemeOverride(container.New(cellLayout{},
			widget.NewLabelWithStyle("", fyne.TextAlignLeading, fyne.TextStyle{Bold: true})), tableText{})
	}
	table.UpdateHeader = func(id widget.TableCellID, o fyne.CanvasObject) {
		if id.Col >= 0 {
			o.(*container.ThemeOverride).Content.(*fyne.Container).Objects[0].(*widget.Label).SetText(headers[id.Col])
		}
	}
	fit := &fitColumns{table: table, widths: widths}

	summary := widget.NewLabel("")
	totals := ""  // summary of all records; the filter adds the match count
	failure := "" // why the selected transfer failed, shown instead
	search := widget.NewEntry()
	search.SetPlaceHolder("Search files…")
	filter := func() {
		q := strings.ToLower(strings.TrimSpace(search.Text))
		records = all
		summary.SetText(totals)
		if q != "" {
			records = nil
			for _, r := range all {
				if strings.Contains(strings.ToLower(r.Path), q) {
					records = append(records, r)
				}
			}
			summary.SetText(fmt.Sprintf("%d matching · %s", len(records), totals))
		}
		if failure != "" {
			summary.SetText(failure)
		}
		table.Refresh()
	}
	table.OnSelected = func(id widget.TableCellID) {
		failure = ""
		if id.Row >= 0 && id.Row < len(records) && !records[id.Row].OK {
			failure = records[id.Row].Path + ": " + records[id.Row].Err
		}
		filter()
	}
	search.OnChanged = func(string) { failure = ""; filter() }
	load := func() {
		all = a.c.State.History(2000)
		var up, down, size, sent int64
		var nUp, nDown int
		for _, r := range all {
			if !r.OK {
				continue
			}
			if r.Sent > 0 {
				size, sent = size+r.Bytes, sent+r.Sent
			}
			if r.Up {
				up += r.Bytes
				nUp++
			} else {
				down += r.Bytes
				nDown++
			}
		}
		totals = fmt.Sprintf("%d uploads (%s) · %d downloads (%s)", nUp, humanBytes(up), nDown, humanBytes(down))
		if sent > 0 {
			totals += fmt.Sprintf(" · %s sent for %s (compression saved %s)", humanBytes(sent), humanBytes(size), savedText(size, sent))
		}
		totals += " · newest first"
		filter()
	}

	a.window("history", "Transfer history – Go-CloudDrive", fyne.NewSize(1140, 560), func(w fyne.Window) {
		refresh := widget.NewButton("Refresh", load)
		clear := widget.NewButton("Clear history", func() {
			a.confirm("Clear history", "Delete the transfer history on this computer?", func() {
				a.c.State.ClearHistory()
				failure = ""
				load()
			})
		})
		small := container.NewThemeOverride(container.NewBorder(
			container.NewPadded(container.NewVBox(
				container.NewBorder(nil, nil, nil, container.NewThemeOverride(container.NewHBox(refresh, clear), actionButton{smallText{}}), search),
				summary)),
			nil, nil, nil, container.NewThemeOverride(container.New(fit, table), tableText{})), smallText{})
		w.SetContent(small)
		small.Refresh() // also covers the table's header cells, made at the first layout
	})
	load()
	// Refresh while the window is visible.
	go func() {
		t := time.NewTicker(3 * time.Second)
		defer t.Stop()
		for range t.C {
			fyne.DoAndWait(func() {
				if a.visible["history"] {
					load()
				}
			})
		}
	}()
}

// Thick arrows: the font has none in bold. Blue for upload, orange for
// download.
var (
	arrowUp = theme.NewColoredResource(fyne.NewStaticResource("arrow-up.svg",
		[]byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 24 24"><path fill="#000" d="M12 1 L22 12 H15.5 V23 H8.5 V12 H2 Z"/></svg>`)), theme.ColorNamePrimary)
	arrowDown = theme.NewColoredResource(fyne.NewStaticResource("arrow-down.svg",
		[]byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 24 24"><path fill="#000" d="M12 23 L2 12 H8.5 V1 H15.5 V12 H22 Z"/></svg>`)), theme.ColorNameWarning)
)

// cellLayout makes a table cell just as high as its text.
type cellLayout struct{}

func (cellLayout) MinSize([]fyne.CanvasObject) fyne.Size {
	return fyne.NewSize(0, fyne.MeasureText("Ag", tableText{}.Size(theme.SizeNameText), fyne.TextStyle{}).Height)
}

func (cellLayout) Layout(objs []fyne.CanvasObject, size fyne.Size) {
	for i, o := range objs {
		in := float32(i) * 2 // the arrow (second) stays clear of the lines
		o.Move(fyne.NewPos(0, in))
		o.Resize(size.SubtractWidthHeight(0, 2*in))
	}
}

func resultText(r state.Record) string {
	if r.OK {
		return "✓ Verified"
	}
	return "✗ Failed" // selecting the row shows why
}

// textWidth is the width of a table cell that shows s in full.
func textWidth(s string, bold bool) float32 {
	return float32(math.Ceil(float64(fyne.MeasureText(s, tableText{}.Size(theme.SizeNameText), fyne.TextStyle{Bold: bold}).Width))) + 1
}

// fitColumns lays out the history table over the full width: the File
// column gets whatever the others leave. It only acts when the window width
// changes, so widths the user drags stay.
type fitColumns struct {
	table  *widget.Table
	widths []float32 // fixed widths; 0 for File
	width  float32   // the table's current width
}

func (f *fitColumns) apply() {
	// Columns are a padding apart; leave room for the vertical scroll bar.
	used := float32(len(f.widths))*theme.Padding() + theme.ScrollBarSize()
	for i, w := range f.widths {
		if i != 2 {
			f.table.SetColumnWidth(i, w)
			used += w
		}
	}
	f.table.SetColumnWidth(2, max(200, f.width-used))
}

func (f *fitColumns) Layout(objs []fyne.CanvasObject, size fyne.Size) {
	if size.Width != f.width {
		f.width = size.Width
		f.apply()
	}
	objs[0].Move(fyne.NewPos(0, 0))
	objs[0].Resize(size)
}

func (f *fitColumns) MinSize(objs []fyne.CanvasObject) fyne.Size { return objs[0].MinSize() }
