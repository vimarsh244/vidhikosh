package runner

import (
	"testing"
	"time"
)

func TestRetrySoonAfterFailure(t *testing.T) {
	week := 7 * 24 * time.Hour
	for _, c := range []struct {
		r    Row
		want time.Duration
	}{
		{Row{Every: week}, week},
		{Row{Every: week, LastError: "timeout"}, 30 * time.Minute},
		{Row{Every: 10 * time.Minute, LastError: "timeout"}, 10 * time.Minute},
		{Row{Every: week, LastError: "refused", Alarm: "refused"}, week},
	} {
		if got := c.r.due(); got != c.want {
			t.Errorf("%+v: %s, want %s", c.r, got, c.want)
		}
	}
}
