package ui

import (
	"image/color"
	"math"
	"time"

	"fyne.io/fyne/v2"
	"fyne.io/fyne/v2/canvas"
	"fyne.io/fyne/v2/driver/desktop"
	"fyne.io/fyne/v2/theme"
	"fyne.io/fyne/v2/widget"

	"go-clouddrive/internal/client/stats"
)

// Series is one line of a chart.
type Series struct {
	Name   string
	Color  color.Color
	Points []stats.Sample
}

// LineChart draws time series on one y-axis, with a hover crosshair and
// tooltip. Lines are 2 px, the grid is recessive and the y-axis starts at 0.
type LineChart struct {
	widget.BaseWidget
	Format func(float64) string // y-axis and tooltip values
	series []Series
	from   time.Time
	to     time.Time
	hoverX float32 // -1: not hovering
}

func NewLineChart(format func(float64) string) *LineChart {
	c := &LineChart{Format: format, hoverX: -1}
	c.ExtendBaseWidget(c)
	return c
}

// SetData replaces the series shown for the window [from, to].
func (c *LineChart) SetData(from, to time.Time, series []Series) {
	c.from, c.to, c.series = from, to, series
	c.Refresh()
}

func (c *LineChart) MinSize() fyne.Size { return fyne.NewSize(420, 180) }

func (c *LineChart) MouseIn(e *desktop.MouseEvent)    { c.hoverX = e.Position.X; c.Refresh() }
func (c *LineChart) MouseMoved(e *desktop.MouseEvent) { c.hoverX = e.Position.X; c.Refresh() }
func (c *LineChart) MouseOut()                        { c.hoverX = -1; c.Refresh() }

func (c *LineChart) CreateRenderer() fyne.WidgetRenderer {
	r := &chartRenderer{c: c}
	return r
}

type chartRenderer struct {
	c       *LineChart
	objects []fyne.CanvasObject
}

func (r *chartRenderer) Destroy()                     {}
func (r *chartRenderer) Layout(fyne.Size)             { r.Refresh() }
func (r *chartRenderer) MinSize() fyne.Size           { return r.c.MinSize() }
func (r *chartRenderer) Objects() []fyne.CanvasObject { return r.objects }

func text(s string, size float32, col color.Color) *canvas.Text {
	t := canvas.NewText(s, col)
	t.TextSize = size
	return t
}

// niceMax rounds a maximum up to 1, 2 or 5 times a power of ten.
func niceMax(v float64) float64 {
	if v <= 0 {
		return 1
	}
	p := math.Pow(10, math.Floor(math.Log10(v)))
	for _, m := range []float64{1, 2, 5, 10} {
		if v <= m*p {
			return m * p
		}
	}
	return 10 * p
}

func (r *chartRenderer) Refresh() {
	c := r.c
	size := c.Size()
	th := c.Theme()
	v := fyne.CurrentApp().Settings().ThemeVariant()
	fg := th.Color(theme.ColorNameForeground, v)
	muted := th.Color(theme.ColorNamePlaceHolder, v)
	grid := th.Color(theme.ColorNameSeparator, v)
	ts := th.Size(theme.SizeNameCaptionText)

	var objs []fyne.CanvasObject
	const left, right, top, bottom = 64, 8, 22, 20
	w, h := size.Width-left-right, size.Height-top-bottom
	if w < 10 || h < 10 || c.to.Sub(c.from) <= 0 {
		r.objects = objs
		return
	}
	maxV := 0.0
	for _, s := range c.series {
		for _, p := range s.Points {
			maxV = math.Max(maxV, p.V)
		}
	}
	maxV = niceMax(maxV)
	span := c.to.Sub(c.from).Seconds()
	xOf := func(t time.Time) float32 { return left + float32(t.Sub(c.from).Seconds()/span)*w }
	yOf := func(val float64) float32 { return top + h - float32(val/maxV)*h }

	// Grid and y labels.
	for i := 0; i <= 4; i++ {
		val := maxV * float64(i) / 4
		y := yOf(val)
		ln := canvas.NewLine(grid)
		ln.StrokeWidth = 1
		ln.Position1, ln.Position2 = fyne.NewPos(left, y), fyne.NewPos(left+w, y)
		lb := text(c.Format(val), ts, muted)
		lb.Alignment = fyne.TextAlignTrailing
		lb.Move(fyne.NewPos(0, y-ts*0.75))
		lb.Resize(fyne.NewSize(left-6, ts))
		objs = append(objs, ln, lb)
	}
	// X labels: start, middle, end.
	for i, t := range []time.Time{c.from, c.from.Add(c.to.Sub(c.from) / 2), c.to} {
		lb := text(t.Format("15:04:05"), ts, muted)
		ms := lb.MinSize()
		x := xOf(t) - ms.Width/2
		if i == 0 {
			x = left
		} else if i == 2 {
			x = left + w - ms.Width
		}
		lb.Move(fyne.NewPos(x, top+h+4))
		objs = append(objs, lb)
	}
	// Legend (only for more than one series).
	if len(c.series) > 1 {
		x := float32(left)
		for _, s := range c.series {
			sw := canvas.NewRectangle(s.Color)
			sw.Move(fyne.NewPos(x, 8))
			sw.Resize(fyne.NewSize(12, 3))
			lb := text(s.Name, ts, fg)
			lb.Move(fyne.NewPos(x+16, 1))
			objs = append(objs, sw, lb)
			x += 16 + lb.MinSize().Width + 16
		}
	}
	// Lines (downsampled to about one point per 2 px).
	maxPts := int(w / 2)
	for _, s := range c.series {
		pts := downsample(s.Points, maxPts)
		for i := 1; i < len(pts); i++ {
			ln := canvas.NewLine(s.Color)
			ln.StrokeWidth = 2
			ln.Position1 = fyne.NewPos(xOf(pts[i-1].T), yOf(pts[i-1].V))
			ln.Position2 = fyne.NewPos(xOf(pts[i].T), yOf(pts[i].V))
			objs = append(objs, ln)
		}
	}
	// Hover: crosshair, markers and a tooltip with the values.
	if hx := c.hoverX; hx >= left && hx <= left+w {
		t := c.from.Add(time.Duration(float64(hx-left) / float64(w) * span * float64(time.Second)))
		cross := canvas.NewLine(muted)
		cross.StrokeWidth = 1
		cross.Position1, cross.Position2 = fyne.NewPos(hx, top), fyne.NewPos(hx, top+h)
		objs = append(objs, cross)
		lines := []string{t.Format("15:04:05")}
		for _, s := range c.series {
			if p, ok := nearest(s.Points, t); ok {
				dot := canvas.NewCircle(s.Color)
				dot.StrokeColor = th.Color(theme.ColorNameBackground, v)
				dot.StrokeWidth = 2
				dot.Move(fyne.NewPos(xOf(p.T)-5, yOf(p.V)-5))
				dot.Resize(fyne.NewSize(10, 10))
				objs = append(objs, dot)
				name := s.Name + ": "
				if len(c.series) == 1 {
					name = ""
				}
				lines = append(lines, name+c.Format(p.V))
			}
		}
		var tw float32
		var labels []*canvas.Text
		for i, l := range lines {
			lb := text(l, ts, fg)
			if i == 0 {
				lb.Color = muted
			}
			tw = max(tw, lb.MinSize().Width)
			labels = append(labels, lb)
		}
		boxW, boxH := tw+16, float32(len(lines))*(ts+4)+8
		bx := hx + 10
		if bx+boxW > size.Width {
			bx = hx - 10 - boxW
		}
		bg := canvas.NewRectangle(th.Color(theme.ColorNameOverlayBackground, v))
		bg.StrokeColor = grid
		bg.StrokeWidth = 1
		bg.CornerRadius = 4
		bg.Move(fyne.NewPos(bx, top))
		bg.Resize(fyne.NewSize(boxW, boxH))
		objs = append(objs, bg)
		for i, lb := range labels {
			lb.Move(fyne.NewPos(bx+8, top+4+float32(i)*(ts+4)))
			objs = append(objs, lb)
		}
	}
	r.objects = objs
	canvas.Refresh(c)
}

func downsample(pts []stats.Sample, n int) []stats.Sample {
	if n < 2 || len(pts) <= n {
		return pts
	}
	out := make([]stats.Sample, 0, n)
	step := float64(len(pts)) / float64(n)
	for i := 0; i < n; i++ {
		a, b := int(float64(i)*step), int(float64(i+1)*step)
		var sum float64
		for _, p := range pts[a:b] {
			sum += p.V
		}
		out = append(out, stats.Sample{T: pts[(a+b)/2].T, V: sum / float64(b-a)})
	}
	return out
}

func nearest(pts []stats.Sample, t time.Time) (stats.Sample, bool) {
	best, bestD := stats.Sample{}, time.Duration(math.MaxInt64)
	for _, p := range pts {
		d := p.T.Sub(t)
		if d < 0 {
			d = -d
		}
		if d < bestD {
			best, bestD = p, d
		}
	}
	return best, bestD != time.Duration(math.MaxInt64)
}
