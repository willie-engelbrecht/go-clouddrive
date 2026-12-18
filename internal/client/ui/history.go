package ui

import (
	"fmt"
	"time"

	"fyne.io/fyne/v2"
	"fyne.io/fyne/v2/container"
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

// showHistory lists recent uploads and downloads with speeds and times.
func (a *App) showHistory() {
	if w, ok := a.windows["history"]; ok {
		w.Show()
		w.RequestFocus()
		return
	}
	var records []state.Record
	headers := []string{"Time", "", "File", "Size", "Speed", "Duration", "Result"}
	widths := []float32{150, 30, 380, 90, 100, 80, 220}

	table := widget.NewTable(
		func() (int, int) { return len(records), len(headers) },
		func() fyne.CanvasObject { return widget.NewLabel("") },
		func(id widget.TableCellID, o fyne.CanvasObject) {
			l := o.(*widget.Label)
			r := records[id.Row]
			l.Importance = widget.MediumImportance
			l.Alignment = fyne.TextAlignLeading
			l.Truncation = fyne.TextTruncateEllipsis
			switch id.Col {
			case 0:
				l.SetText(r.Time.Local().Format("2006-01-02 15:04:05"))
			case 1:
				if r.Up {
					l.SetText("↑")
				} else {
					l.SetText("↓")
				}
			case 2:
				l.SetText(r.Path)
			case 3:
				l.Alignment = fyne.TextAlignTrailing
				l.SetText(humanBytes(r.Bytes))
			case 4:
				l.Alignment = fyne.TextAlignTrailing
				if r.Duration > 0 {
					l.SetText(humanRate(float64(r.Bytes) / r.Duration.Seconds()))
				} else {
					l.SetText("–")
				}
			case 5:
				l.Alignment = fyne.TextAlignTrailing
				l.SetText(r.Duration.Round(time.Millisecond).String())
			case 6:
				if r.OK {
					l.Importance = widget.SuccessImportance
					l.SetText("✓ Verified")
				} else {
					l.Importance = widget.DangerImportance
					l.SetText("✗ " + r.Err)
				}
			}
		})
	table.ShowHeaderRow = true
	table.CreateHeader = func() fyne.CanvasObject {
		return widget.NewLabelWithStyle("", fyne.TextAlignLeading, fyne.TextStyle{Bold: true})
	}
	table.UpdateHeader = func(id widget.TableCellID, o fyne.CanvasObject) {
		if id.Col >= 0 {
			o.(*widget.Label).SetText(headers[id.Col])
		}
	}
	for i, wd := range widths {
		table.SetColumnWidth(i, wd)
	}

	summary := widget.NewLabel("")
	load := func() {
		records = a.c.State.History(2000)
		var up, down int64
		var nUp, nDown int
		for _, r := range records {
			if !r.OK {
				continue
			}
			if r.Up {
				up += r.Bytes
				nUp++
			} else {
				down += r.Bytes
				nDown++
			}
		}
		summary.SetText(fmt.Sprintf("%d uploads (%s) · %d downloads (%s) · newest first",
			nUp, humanBytes(up), nDown, humanBytes(down)))
		table.Refresh()
	}

	a.window("history", "Transfer history – Go-CloudDrive", fyne.NewSize(1100, 560), func(w fyne.Window) {
		refresh := widget.NewButton("Refresh", load)
		clear := widget.NewButton("Clear history", func() {
			a.confirm("Clear history", "Delete the transfer history on this computer?", func() {
				a.c.State.ClearHistory()
				load()
			})
		})
		w.SetContent(container.NewBorder(
			container.NewPadded(container.NewHBox(summary, layoutSpacer(), refresh, clear)), nil, nil, nil, table))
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
