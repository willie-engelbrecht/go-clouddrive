package metrics

import (
	"testing"
	"time"
)

// TestWindow checks that the dashboard's transfer count covers exactly the
// last 60 seconds, also after the buckets were reused.
func TestWindow(t *testing.T) {
	var w window
	t0 := time.Unix(1_000_000, 0)
	for i := range 90 { // one event per second for 90 s, three in the last second
		w.add(t0.Add(time.Duration(i) * time.Second))
	}
	w.add(t0.Add(89 * time.Second))
	w.add(t0.Add(89*time.Second + 500*time.Millisecond))
	for _, c := range []struct {
		at   time.Duration
		want int64
	}{
		{89 * time.Second, 62},  // seconds 30..89, plus two more in second 89
		{120 * time.Second, 31}, // seconds 61..120: events in 61..89
		{148 * time.Second, 3},  // seconds 89..148: only second 89
		{149 * time.Second, 0},
	} {
		if got := w.count(t0.Add(c.at)); got != c.want {
			t.Errorf("at %v: %d, want %d", c.at, got, c.want)
		}
	}
	// Live reports the counts per device and for the whole server.
	m := New()
	m.UploadDone(7)
	m.UploadDone(7)
	m.DownloadDone(8)
	if l := m.Live(0); l.RecentUploads != 2 || l.RecentDownloads != 1 {
		t.Errorf("server: %+v", l)
	}
	if l := m.Live(7); l.RecentUploads != 2 || l.RecentDownloads != 0 {
		t.Errorf("device 7: %+v", l)
	}
}
