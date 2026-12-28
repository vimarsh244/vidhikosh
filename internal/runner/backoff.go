package runner

import (
	"errors"
	"fmt"
	"math/rand/v2"
	"net/http"
	"time"

	"github.com/vimarsh244/vidhikosh/internal/httpx"
	"github.com/vimarsh244/vidhikosh/internal/sources"
)

// How long a source waits after failing. Each failure in a row doubles it.
const (
	retryFirst = 10 * time.Minute
	retryMost  = 6 * time.Hour
	refuseMost = 24 * time.Hour
)

// runMost is how long one run may take before others get their turn.
var runMost = 45 * time.Minute

// next is when a source should run again.
func (x Row) next() time.Time {
	if x.Failures > 0 {
		return x.RetryAt
	}
	return x.LastRun.Add(x.Every)
}

func (x Row) due() bool { return !time.Now().Before(x.next()) }

// wait is how long to leave a source that has failed n times in a row. One
// that was merely down is tried again soon. One that refused, or changed its
// pages, needs a person more than it needs another request.
func wait(n int, refused bool, every time.Duration) time.Duration {
	first, most := retryFirst, retryMost
	if refused {
		first, most = every, max(every, refuseMost)
	}
	return min(first<<min(max(n, 1)-1, 10), most)
}

// refusal says why a person should look at a failed source, or nothing if it
// may well work next time.
func refusal(err error) string {
	var drift sources.ErrDrift
	var st httpx.StatusError
	switch {
	case errors.As(err, &drift), errors.Is(err, sources.ErrNeedsPerson), errors.Is(err, httpx.ErrRobots):
		return err.Error()
	case errors.As(err, &st) && (st.Status == http.StatusUnauthorized || st.Status == http.StatusForbidden || st.Status == http.StatusUnavailableForLegalReasons):
		return fmt.Sprintf("the site refused this server (HTTP %d)", st.Status)
	}
	return ""
}

// after works out a source's failures in a row and its next try, once a run
// has ended. moved means the run got somewhere, so the next one goes on from
// there and the count starts again.
func after(row Row, err error, moved bool, now time.Time) (failures int, retry time.Time) {
	if err == nil {
		return 0, time.Unix(0, 0)
	}
	failures = row.Failures + 1
	if moved {
		failures = 1
	}
	d := wait(failures, refusal(err) != "", row.Every)
	d += rand.N(d/10 + 1)
	var rest *httpx.Resting
	var w interface{ RetryIn() time.Duration }
	switch {
	case errors.As(err, &rest):
		d = max(d, rest.RetryIn())
	case errors.As(err, &w):
		d = w.RetryIn() // our own trouble, not the site's
	}
	return failures, now.Add(d)
}
