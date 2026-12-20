package backup

import (
	"database/sql"
	"testing"
	"time"

	"go-clouddrive/internal/server/db"
)

func TestDue(t *testing.T) {
	at := func(h, m int) time.Time { return time.Date(2026, 12, 20, h, m, 0, 0, time.Local) }
	ok := func(t time.Time) sql.NullTime { return sql.NullTime{Time: t, Valid: true} }
	var zero time.Time
	daily := func(last sql.NullTime) *db.S3Backup {
		return &db.S3Backup{Enabled: true, Schedule: "daily", DailyAt: 2*60 + 30, LastOK: last}
	}
	cont := func(last sql.NullTime) *db.S3Backup {
		return &db.S3Backup{Enabled: true, Schedule: "continuous", LastOK: last}
	}
	for _, c := range []struct {
		name                     string
		cfg                      *db.S3Backup
		now, changed, dirtySince time.Time
		want                     bool
	}{
		{"never backed up", daily(sql.NullTime{}), at(15, 0), zero, zero, true},
		{"off", &db.S3Backup{Schedule: "daily"}, at(15, 0), zero, zero, false},
		{"done today after the time", daily(ok(at(2, 31))), at(23, 59), zero, zero, false},
		{"before today's time, done yesterday", daily(ok(at(2, 31).AddDate(0, 0, -1))), at(2, 29), zero, zero, false},
		{"today's time passed", daily(ok(at(2, 31).AddDate(0, 0, -1))), at(2, 30), zero, zero, true},
		{"yesterday's run missed", daily(ok(at(2, 0).AddDate(0, 0, -2))), at(1, 0), zero, zero, true},
		{"continuous, no change", cont(ok(at(10, 0))), at(12, 0), zero, zero, false},
		{"continuous, change before the backup", cont(ok(at(10, 0))), at(12, 0), at(9, 59), at(9, 59), false},
		{"continuous, still changing", cont(ok(at(10, 0))), at(10, 3), at(10, 2).Add(30 * time.Second), at(10, 1), false},
		{"continuous, quiet for a minute", cont(ok(at(10, 0))), at(10, 3), at(10, 2), at(10, 1), true},
		{"continuous, changing for 5 minutes", cont(ok(at(10, 0))), at(10, 6), at(10, 6), at(10, 1), true},
	} {
		if got := Due(c.cfg, c.now, c.changed, c.dirtySince); got != c.want {
			t.Errorf("%s: due %v, want %v", c.name, got, c.want)
		}
	}
}
