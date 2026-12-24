package season

import (
	"testing"
	"time"
)

func TestChristmas(t *testing.T) {
	for _, c := range []struct {
		date string
		want bool
	}{
		{"2026-12-09", false}, {"2026-12-10", true}, {"2026-12-24", true},
		{"2026-12-31", true}, {"2027-01-01", false}, {"2026-06-15", false},
	} {
		d, _ := time.Parse(time.DateOnly, c.date)
		if got := Christmas(d.Add(23 * time.Hour)); got != c.want {
			t.Errorf("%s: %v, want %v", c.date, got, c.want)
		}
	}
}
