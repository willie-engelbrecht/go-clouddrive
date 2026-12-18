// Package stats collects the client's network performance data: transfer
// speeds, latency and total bandwidth.
package stats

import (
	"sync"
	"sync/atomic"
	"time"
)

// Sample is one point of a time series.
type Sample struct {
	T time.Time
	V float64
}

// Ring is a fixed-size time series.
type Ring struct {
	mu   sync.Mutex
	data []Sample
	max  int
}

func NewRing(max int) *Ring { return &Ring{max: max} }

func (r *Ring) Add(t time.Time, v float64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.data = append(r.data, Sample{t, v})
	if len(r.data) > r.max {
		r.data = append(r.data[:0], r.data[len(r.data)-r.max:]...)
	}
}

// Since returns the samples newer than t.
func (r *Ring) Since(t time.Time) []Sample {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]Sample, 0, len(r.data))
	for _, s := range r.data {
		if s.T.After(t) {
			out = append(out, s)
		}
	}
	return out
}

func (r *Ring) Last() (Sample, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.data) == 0 {
		return Sample{}, false
	}
	return r.data[len(r.data)-1], true
}

// Stats implements apiclient.Counter.
type Stats struct {
	up, down    atomic.Int64 // bytes since last sample
	TotalUp     atomic.Int64 // bytes since install (persisted by the caller)
	TotalDown   atomic.Int64
	SessionUp   atomic.Int64 // bytes since the client started
	SessionDown atomic.Int64
	FilesUp     atomic.Int64
	FilesDown   atomic.Int64
	UpRate      *Ring // bytes/s, one sample per second, 1 hour
	DownRate    *Ring
	Latency     *Ring // ms, one sample per ping (every 2 s): 1 hour
	started     time.Time
}

func New() *Stats {
	return &Stats{UpRate: NewRing(3600), DownRate: NewRing(3600), Latency: NewRing(1800), started: time.Now()}
}

func (s *Stats) AddUp(n int64) {
	s.up.Add(n)
	s.TotalUp.Add(n)
	s.SessionUp.Add(n)
}

func (s *Stats) AddDown(n int64) {
	s.down.Add(n)
	s.TotalDown.Add(n)
	s.SessionDown.Add(n)
}

func (s *Stats) Started() time.Time { return s.started }

// RunSampler records transfer rates once a second until stop is closed.
func (s *Stats) RunSampler(stop <-chan struct{}) {
	t := time.NewTicker(time.Second)
	defer t.Stop()
	last := time.Now()
	for {
		select {
		case <-stop:
			return
		case now := <-t.C:
			dt := now.Sub(last).Seconds()
			last = now
			s.UpRate.Add(now, float64(s.up.Swap(0))/dt)
			s.DownRate.Add(now, float64(s.down.Swap(0))/dt)
		}
	}
}
