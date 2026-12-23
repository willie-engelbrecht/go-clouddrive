// Package metrics counts server traffic in memory and stores a row every
// Interval in MySQL for the admin dashboard: one for the whole server and one
// per device that was active in that interval. (The tables keep their
// "_minute" names from when the interval was a minute.)
package metrics

import (
	"context"
	"io"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"go-clouddrive/internal/server/db"
)

// Interval is how often the counters are stored.
const Interval = 15 * time.Second

// counters is the traffic of the whole server or of one device.
type counters struct {
	bytesIn, bytesOut  atomic.Int64
	uploads, downloads atomic.Int64
	recentUp           window // finished in the last minute, for the dashboard
	recentDown         window

	mu          sync.Mutex
	latSum      float64
	latCount    int
	lastLatency *float64
}

type Metrics struct {
	all      counters
	requests atomic.Int64

	mu  sync.Mutex
	dev map[int64]*counters // one entry per device seen since start
}

func New() *Metrics { return &Metrics{dev: map[int64]*counters{}} }

// device returns the counters of a device, creating them on first use.
func (m *Metrics) device(id int64) *counters {
	m.mu.Lock()
	defer m.mu.Unlock()
	c := m.dev[id]
	if c == nil {
		c = &counters{}
		m.dev[id] = c
	}
	return c
}

func (m *Metrics) Request() { m.requests.Add(1) }

func (m *Metrics) UploadDone(dev int64) {
	now := time.Now()
	for _, c := range []*counters{&m.all, m.device(dev)} {
		c.uploads.Add(1)
		c.recentUp.add(now)
	}
}

func (m *Metrics) DownloadDone(dev int64) {
	now := time.Now()
	for _, c := range []*counters{&m.all, m.device(dev)} {
		c.downloads.Add(1)
		c.recentDown.add(now)
	}
}

// window counts events of the last 60 seconds, in one-second buckets.
type window struct {
	mu  sync.Mutex
	sec [60]int64 // the Unix second each bucket counts
	n   [60]int64
}

func (w *window) add(now time.Time) {
	s := now.Unix()
	i := s % 60
	w.mu.Lock()
	if w.sec[i] != s {
		w.sec[i], w.n[i] = s, 0
	}
	w.n[i]++
	w.mu.Unlock()
}

// count returns the number of events in the 60 seconds up to now.
func (w *window) count(now time.Time) int64 {
	s := now.Unix()
	var total int64
	w.mu.Lock()
	for i := range w.sec {
		if s-w.sec[i] < 60 {
			total += w.n[i]
		}
	}
	w.mu.Unlock()
	return total
}

// Latency records one round-trip time measurement to a device.
func (m *Metrics) Latency(dev int64, d time.Duration) {
	ms := float64(d.Microseconds()) / 1000
	for _, c := range []*counters{&m.all, m.device(dev)} {
		c.mu.Lock()
		c.latSum += ms
		c.latCount++
		c.mu.Unlock()
	}
}

// CountReader counts bytes read through r as inbound traffic of a device.
func (m *Metrics) CountReader(dev int64, r io.Reader) io.Reader {
	return &countReader{r, &m.all.bytesIn, &m.device(dev).bytesIn}
}

// CountWriter counts bytes written through w as outbound traffic of a device.
func (m *Metrics) CountWriter(dev int64, w io.Writer) io.Writer {
	return &countWriter{w, &m.all.bytesOut, &m.device(dev).bytesOut}
}

type countReader struct {
	r        io.Reader
	all, dev *atomic.Int64
}

func (c *countReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.all.Add(int64(n))
	c.dev.Add(int64(n))
	return n, err
}

type countWriter struct {
	w        io.Writer
	all, dev *atomic.Int64
}

func (c *countWriter) Write(p []byte) (int, error) {
	n, err := c.w.Write(p)
	c.all.Add(int64(n))
	c.dev.Add(int64(n))
	return n, err
}

// Run flushes the counters to the database every Interval until ctx ends.
func (m *Metrics) Run(ctx context.Context, store *db.Store) {
	for {
		now := time.Now()
		next := now.Truncate(Interval).Add(Interval)
		select {
		case <-ctx.Done():
			m.flush(context.Background(), store, now.Truncate(Interval))
			return
		case <-time.After(time.Until(next)):
		}
		m.flush(ctx, store, next.Add(-Interval))
	}
}

// take resets the counters and returns the interval's row. sampled reports
// whether latency was measured in this interval.
func (c *counters) take(minute time.Time) (row db.MinuteMetrics, sampled bool) {
	row = db.MinuteMetrics{
		TS:        minute,
		BytesIn:   c.bytesIn.Swap(0),
		BytesOut:  c.bytesOut.Swap(0),
		Uploads:   c.uploads.Swap(0),
		Downloads: c.downloads.Swap(0),
	}
	c.mu.Lock()
	if c.latCount > 0 {
		v := c.latSum / float64(c.latCount)
		c.lastLatency = &v
		sampled = true
	}
	row.AvgLatencyMS = c.lastLatency
	c.latSum, c.latCount = 0, 0
	c.mu.Unlock()
	return row, sampled
}

func (m *Metrics) flush(ctx context.Context, store *db.Store, minute time.Time) {
	row, _ := m.all.take(minute)
	row.Requests = m.requests.Swap(0)
	if t, err := store.Totals(ctx); err == nil {
		row.FilesTotal = t.Files
		row.StoredBytes = t.StoredCipher
		row.FilesPlainBytes, row.FilesStoredBytes = t.StoredPlain, t.FilesStored
	}
	if err := store.InsertMetrics(ctx, row); err != nil {
		slog.Error("metrics flush", "err", err)
	}

	// A device gets a row when it was connected (the server pings it every
	// 5 s) or moved data in this interval.
	m.mu.Lock()
	devs := make(map[int64]*counters, len(m.dev))
	for id, c := range m.dev {
		devs[id] = c
	}
	m.mu.Unlock()
	var rows []db.DeviceMinute
	var ids []int64
	for id, c := range devs {
		r, sampled := c.take(minute)
		if !sampled {
			if r.BytesIn+r.BytesOut+r.Uploads+r.Downloads == 0 {
				continue
			}
			r.AvgLatencyMS = nil
		}
		rows = append(rows, db.DeviceMinute{DeviceID: id, MinuteMetrics: r})
		ids = append(ids, id)
	}
	if len(rows) == 0 {
		return
	}
	files, err := store.DeviceFileCounts(ctx, ids)
	if err != nil {
		slog.Error("metrics flush: device files", "err", err)
	}
	for i := range rows {
		rows[i].FilesTotal = files[rows[i].DeviceID]
	}
	if err := store.InsertDeviceMetrics(ctx, rows); err != nil {
		slog.Error("metrics flush: devices", "err", err)
	}
}

// Live is a snapshot of counters not yet flushed, for the dashboard.
type Live struct {
	RecentUploads   int64    `json:"recent_uploads"` // finished in the last 60 seconds
	RecentDownloads int64    `json:"recent_downloads"`
	BytesIn         int64    `json:"bytes_in"`
	BytesOut        int64    `json:"bytes_out"`
	Uploads         int64    `json:"-"`
	Downloads       int64    `json:"-"`
	LatencyMS       *float64 `json:"latency_ms"`
}

// Live returns the unflushed counters of a device, or of the whole server
// when dev is 0.
func (m *Metrics) Live(dev int64) Live {
	c := &m.all
	if dev != 0 {
		c = m.device(dev)
	}
	c.mu.Lock()
	lat := c.lastLatency
	if c.latCount > 0 {
		v := c.latSum / float64(c.latCount)
		lat = &v
	}
	c.mu.Unlock()
	now := time.Now()
	return Live{
		RecentUploads: c.recentUp.count(now), RecentDownloads: c.recentDown.count(now),
		BytesIn: c.bytesIn.Load(), BytesOut: c.bytesOut.Load(),
		Uploads: c.uploads.Load(), Downloads: c.downloads.Load(), LatencyMS: lat,
	}
}
