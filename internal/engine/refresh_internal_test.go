package engine

import (
	"testing"
	"time"
)

func TestFailedRefreshIsRetriedTheSameDay(t *testing.T) {
	day := func(d int) time.Time { return time.Date(2026, 10, d, 0, 0, 0, 0, time.UTC) }
	at := func(d, h, m int) time.Time { return time.Date(2026, 10, d, h, m, 0, 0, time.UTC) }
	r := refreshSchedule{done: day(3)}
	due := func(now time.Time, want bool) {
		t.Helper()
		if got := r.due(now, day(now.Day()), 5); got != want {
			t.Errorf("due at %v = %v, want %v", now, got, want)
		}
	}
	due(at(3, 23, 0), false) // done today
	due(at(4, 4, 59), false) // too early
	due(at(4, 5, 0), true)
	r.ran(at(4, 5, 0), day(4), false)
	due(at(4, 5, 1), false) // not every minute
	due(at(4, 6, 0), true)
	r.ran(at(4, 6, 0), day(4), true)
	due(at(4, 12, 0), false)
	due(at(5, 5, 0), true)
}
