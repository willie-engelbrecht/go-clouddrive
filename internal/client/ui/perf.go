package ui

import (
	"fmt"
	"time"

	"fyne.io/fyne/v2"
	"fyne.io/fyne/v2/canvas"
	"fyne.io/fyne/v2/container"
	"fyne.io/fyne/v2/layout"
	"fyne.io/fyne/v2/widget"

	"go-clouddrive/internal/client/stats"
)

// tile is a compact dark card with a caption, a headline number and a note.
type tile struct {
	value, sub *canvas.Text
	box        fyne.CanvasObject
}

func newTile(caption string) *tile {
	c := canvas.NewText(caption, tileCaption)
	c.TextSize = 12
	t := &tile{value: canvas.NewText("–", tileText), sub: canvas.NewText("", tileCaption)}
	t.value.TextSize = 20
	t.value.TextStyle = fyne.TextStyle{Bold: true}
	t.sub.TextSize = 11
	bg := canvas.NewRectangle(tileBg)
	bg.CornerRadius = 8
	body := container.New(layout.NewCustomPaddedLayout(8, 8, 12, 12), container.NewVBox(c, t.value, t.sub))
	t.box = container.NewStack(bg, body)
	return t
}

func (t *tile) set(v, sub string) {
	t.value.Text = v
	t.value.Refresh()
	t.sub.Text = sub
	t.sub.Refresh()
}

func formatMs(v float64) string {
	if v < 10 {
		return fmt.Sprintf("%.1f ms", v)
	}
	return fmt.Sprintf("%.0f ms", v)
}

// showPerformance shows network speed, latency and bandwidth totals.
func (a *App) showPerformance() {
	if _, ok := a.windows["perf"]; ok {
		a.window("perf", "", fyne.Size{}, nil) // show again; marks it visible so it updates
		return
	}
	st := a.c.Stats
	tUp, tDown, tLat := newTile("Upload speed"), newTile("Download speed"), newTile("Latency")
	tTotUp, tTotDown, tFiles := newTile("Total uploaded"), newTile("Total downloaded"), newTile("Files transferred")
	speed := NewLineChart(humanRate)
	latency := NewLineChart(formatMs)
	window := 5 * time.Minute
	rangeSel := widget.NewRadioGroup([]string{"5 minutes", "1 hour"}, func(s string) {
		if s == "1 hour" {
			window = time.Hour
		} else {
			window = 5 * time.Minute
		}
	})
	rangeSel.Horizontal = true
	rangeSel.SetSelected("5 minutes")

	update := func() {
		now := time.Now()
		from := now.Add(-window)
		vi := variantIndex()
		up, down, lat := st.UpRate.Since(from), st.DownRate.Since(from), st.Latency.Since(from)
		speed.SetData(from, now, []Series{
			{Name: "Upload", Color: seriesUp[vi], Points: up},
			{Name: "Download", Color: seriesDown[vi], Points: down},
		})
		latency.SetData(from, now, []Series{{Name: "Latency", Color: seriesUp[vi], Points: lat}})

		last := func(s []stats.Sample) float64 {
			if len(s) == 0 {
				return 0
			}
			return s[len(s)-1].V
		}
		peak := func(s []stats.Sample) float64 {
			m := 0.0
			for _, p := range s {
				m = max(m, p.V)
			}
			return m
		}
		tUp.set(humanRate(last(up)), "peak "+humanRate(peak(up)))
		tDown.set(humanRate(last(down)), "peak "+humanRate(peak(down)))
		if l, ok := st.Latency.Last(); ok {
			avg := 0.0
			for _, p := range lat {
				avg += p.V
			}
			if len(lat) > 0 {
				avg /= float64(len(lat))
			}
			tLat.set(formatMs(l.V), "average "+formatMs(avg))
		} else {
			tLat.set("–", "no measurement yet")
		}
		tTotUp.set(humanBytes(st.TotalUp.Load()), "this session "+humanBytes(st.SessionUp.Load()))
		tTotDown.set(humanBytes(st.TotalDown.Load()), "this session "+humanBytes(st.SessionDown.Load()))
		tFiles.set(fmt.Sprintf("%d ↑  %d ↓", st.FilesUp.Load(), st.FilesDown.Load()),
			"since "+st.Started().Format("15:04"))
	}

	a.window("perf", "Performance – Go-CloudDrive", fyne.NewSize(860, 680), func(w fyne.Window) {
		heading := func(s string) *widget.Label {
			return widget.NewLabelWithStyle(s, fyne.TextAlignLeading, fyne.TextStyle{Bold: true})
		}
		tiles := container.NewGridWithColumns(3, tUp.box, tDown.box, tLat.box, tTotUp.box, tTotDown.box, tFiles.box)
		w.SetContent(container.NewPadded(container.NewBorder(
			container.NewVBox(tiles, container.NewHBox(widget.NewLabel("Show the last"), rangeSel)),
			nil, nil, nil,
			container.NewGridWithRows(2,
				container.NewBorder(heading("Network speed"), nil, nil, nil, speed),
				container.NewBorder(heading("Latency to the server"), nil, nil, nil, latency),
			))))
	})
	update()
	go func() {
		t := time.NewTicker(time.Second)
		defer t.Stop()
		for range t.C {
			fyne.DoAndWait(func() {
				if a.visible["perf"] {
					update()
				}
			})
		}
	}()
}
