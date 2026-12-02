package library

import (
	"testing"
	"time"
)

func TestDueRules(t *testing.T) {
	seen := map[string]bool{}
	for _, r := range dueRules {
		if seen[r.key] || r.day < 1 || r.day > 31 || r.title == "" {
			t.Errorf("%+v", r)
		}
		seen[r.key] = true
	}
	for _, c := range []struct {
		f    func(int, time.Month) string
		y    int
		m    time.Month
		want string
	}{
		{prevMonth, 2027, time.January, "December 2026"},
		{prevQuarter, 2027, time.January, "October to December 2026"},
		{prevQuarter, 2026, time.July, "April to June 2026"},
		{prevQuarter, 2026, time.August, "April to June 2026"},
		{prevQuarter, 2026, time.February, "October to December 2025"},
		{prevFY, 2026, time.December, "FY 2025-26"},
		{prevFY, 2026, time.June, "FY 2025-26"},
		{prevFY, 2027, time.March, "FY 2025-26"},
		{thisFY, 2026, time.June, "FY 2026-27"},
		{thisFY, 2027, time.March, "FY 2026-27"},
		{thisFY, 2099, time.June, "FY 2099-00"},
	} {
		if got := c.f(c.y, c.m); got != c.want {
			t.Errorf("%d-%d: %q, want %q", c.y, c.m, got, c.want)
		}
	}
}
