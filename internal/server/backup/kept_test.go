package backup

import (
	"slices"
	"testing"
	"time"
)

// TestKept keeps the newest snapshots and the newest of each day.
func TestKept(t *testing.T) {
	s := &S3{DayOf: func(t time.Time) string { return t.Format(time.DateOnly) }}
	b := &bucket{objects: map[string]object{}}
	for _, n := range []string{
		"20261201-090000",                    // an older day
		"20261205-090000", "20261205-120000", // its newest goes
		"20261206-090000", "20261206-120000", // newest kept for its day
		"20261207-080000", "20261207-090000", "20261207-100000", "20261207-110000", // today
	} {
		b.objects["snapshots/"+n+"/"+dbFile] = object{}
		b.objects["snapshots/"+n+"/"+listFile] = object{}
	}
	for _, c := range []struct {
		keep int
		want []string
	}{
		{1, []string{"20261207-110000"}},
		{2, []string{"20261207-110000", "20261207-100000", "20261206-120000"}},
		{3, []string{"20261207-110000", "20261207-100000", "20261207-090000", "20261206-120000", "20261205-120000"}},
		{7, []string{"20261207-110000", "20261207-100000", "20261207-090000", "20261207-080000", "20261206-120000",
			"20261206-090000", "20261205-120000", "20261201-090000"}},
	} {
		if got := s.kept(b, c.keep); !slices.Equal(got, c.want) {
			t.Errorf("keep %d: %v, want %v", c.keep, got, c.want)
		}
	}
}
