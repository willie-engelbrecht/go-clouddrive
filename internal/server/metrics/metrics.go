// Package metrics counts server traffic in memory and stores a row per
// minute in MySQL for the admin dashboard.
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

type Metrics struct {
	bytesIn, bytesOut    atomic.Int64
	requests             atomic.Int64
	uploads, downloads   atomic.Int64
	ActiveUp, ActiveDown atomic.Int64

	mu          sync.Mutex
	latSum      float64
	latCount    int
	lastLatency *float64
}

func New() *Metrics { return &Metrics{} }

func (m *Metrics) Request()       { m.requests.Add(1) }
func (m *Metrics) UploadDone()    { m.uploads.Add(1) }
func (m *Metrics) DownloadDone()  { m.downloads.Add(1) }
func (m *Metrics) AddIn(n int64)  { m.bytesIn.Add(n) }
func (m *Metrics) AddOut(n int64) { m.bytesOut.Add(n) }

// Latency records one round-trip time measurement to a client.
func (m *Metrics) Latency(d time.Duration) {
	m.mu.Lock()
	m.latSum += float64(d.Microseconds()) / 1000
	m.latCount++
	m.mu.Unlock()
}

// CountReader counts bytes read through r as inbound traffic.
func (m *Metrics) CountReader(r io.Reader) io.Reader { return &countReader{r, m} }

// CountWriter counts bytes written through w as outbound traffic.
func (m *Metrics) CountWriter(w io.Writer) io.Writer { return &countWriter{w, m} }

type countReader struct {
	r io.Reader
	m *Metrics
}

func (c *countReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.m.bytesIn.Add(int64(n))
	return n, err
}

type countWriter struct {
	w io.Writer
	m *Metrics
}

func (c *countWriter) Write(p []byte) (int, error) {
	n, err := c.w.Write(p)
	c.m.bytesOut.Add(int64(n))
	return n, err
}

// Run flushes the counters to the database once a minute until ctx ends.
func (m *Metrics) Run(ctx context.Context, store *db.Store) {
	for {
		now := time.Now()
		next := now.Truncate(time.Minute).Add(time.Minute)
		select {
		case <-ctx.Done():
			m.flush(context.Background(), store, now.Truncate(time.Minute))
			return
		case <-time.After(time.Until(next)):
		}
		m.flush(ctx, store, next.Add(-time.Minute))
	}
}

func (m *Metrics) flush(ctx context.Context, store *db.Store, minute time.Time) {
	row := db.MinuteMetrics{
		TS:        minute,
		BytesIn:   m.bytesIn.Swap(0),
		BytesOut:  m.bytesOut.Swap(0),
		Requests:  m.requests.Swap(0),
		Uploads:   m.uploads.Swap(0),
		Downloads: m.downloads.Swap(0),
	}
	m.mu.Lock()
	if m.latCount > 0 {
		v := m.latSum / float64(m.latCount)
		m.lastLatency = &v
	}
	row.AvgLatencyMS = m.lastLatency
	m.latSum, m.latCount = 0, 0
	m.mu.Unlock()

	if t, err := store.Totals(ctx); err == nil {
		row.FilesTotal = t.Files
		row.StoredBytes = t.StoredCipher
	}
	if err := store.InsertMetrics(ctx, row); err != nil {
		slog.Error("metrics flush", "err", err)
	}
}

// Live is a snapshot of counters not yet flushed, for the dashboard.
type Live struct {
	ActiveUploads   int64    `json:"active_uploads"`
	ActiveDownloads int64    `json:"active_downloads"`
	BytesIn         int64    `json:"bytes_in"`
	BytesOut        int64    `json:"bytes_out"`
	LatencyMS       *float64 `json:"latency_ms"`
}

func (m *Metrics) Live() Live {
	m.mu.Lock()
	lat := m.lastLatency
	if m.latCount > 0 {
		v := m.latSum / float64(m.latCount)
		lat = &v
	}
	m.mu.Unlock()
	return Live{
		ActiveUploads: m.ActiveUp.Load(), ActiveDownloads: m.ActiveDown.Load(),
		BytesIn: m.bytesIn.Load(), BytesOut: m.bytesOut.Load(), LatencyMS: lat,
	}
}
