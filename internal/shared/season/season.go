// Package season says when the logos wear a Christmas hat.
package season

import "time"

// Christmas reports whether t falls from 10 to 31 December, in t's own
// time zone (each computer goes by its local time).
func Christmas(t time.Time) bool {
	return t.Month() == time.December && t.Day() >= 10
}
