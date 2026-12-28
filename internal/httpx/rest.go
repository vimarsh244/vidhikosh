package httpx

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"math/rand/v2"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// How a site in trouble is treated. Each failure in a row doubles the gap
// before its next request. After restAfter of them it is left alone, first for
// Options.Rest, then for twice that each time it still does not answer.
const (
	tries     = 3 // times one page is asked for before its caller hears of it
	restAfter = 5
	restMost  = 60 // times Options.Rest
	gapMost   = time.Minute
	askedMost = 6 * time.Hour // the longest Retry-After believed
)

// Resting means a site is being left alone for a while. Nothing was sent.
type Resting struct {
	Host  string
	Until time.Time
	Why   string
}

func (e *Resting) Error() string {
	return fmt.Sprintf("%s is left alone for %s: %s", e.Host, e.RetryIn().Round(time.Second), e.Why)
}

// RetryIn is how long to wait before asking again.
func (e *Resting) RetryIn() time.Duration { return max(time.Until(e.Until), time.Second) }

// waiter is an error that knows when asking again makes sense. It says nothing
// about the site itself.
type waiter interface{ RetryIn() time.Duration }

type insisting struct{}

// Insist lets requests through to a site that is being left alone, because a
// person asked for them.
func Insist(ctx context.Context) context.Context { return context.WithValue(ctx, insisting{}, true) }

// errSlow means the site stopped sending.
type errSlow struct{ after time.Duration }

func (e errSlow) Error() string { return fmt.Sprintf("timeout: nothing came for %s", e.after) }

// busy is a status that says "not now" rather than "no".
func busy(status int) bool {
	switch status {
	case http.StatusTooManyRequests, http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return true
	}
	return false
}

// passing reports whether asking again at once may help.
func passing(err error) bool {
	var w waiter
	var cert *tls.CertificateVerificationError
	var dns *net.DNSError
	switch {
	case err == nil, errors.As(err, &w), errors.As(err, &cert), errors.Is(err, ErrRobots), errors.Is(err, ErrTooLarge), errors.Is(err, errRedirect), errors.Is(err, errPrivate):
		return false
	case errors.As(err, &dns) && dns.IsNotFound:
		return false
	}
	return true
}

// retryAfter reads the header a busy site may send.
func retryAfter(h http.Header, now time.Time) time.Duration {
	v := strings.TrimSpace(h.Get("Retry-After"))
	if n, err := strconv.Atoi(v); err == nil && n > 0 {
		return min(time.Duration(min(n, 1<<30))*time.Second, askedMost)
	}
	if t, err := http.ParseTime(v); err == nil && t.After(now) {
		return min(t.Sub(now), askedMost)
	}
	return 0
}

// resting returns an error while a site is being left alone.
func (c *Client) resting(ctx context.Context, name string, h *host) error {
	if ctx.Value(insisting{}) != nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if time.Now().Before(h.rest) {
		return &Resting{Host: name, Until: h.rest, Why: h.why}
	}
	return nil
}

// worked forgets a site's failures.
func (c *Client) worked(h *host) {
	c.mu.Lock()
	h.fails, h.rests, h.rest, h.asked = 0, 0, time.Time{}, 0
	c.mu.Unlock()
}

// failed counts a failure. asked is how long the site told us to wait, and
// whole means nothing can be fetched from it at all.
func (c *Client) failed(h *host, why string, asked time.Duration, whole bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	h.fails++
	h.asked = asked
	if !whole && h.fails < restAfter && asked <= gapMost {
		return
	}
	d := c.o.Rest * time.Duration(min(1<<min(h.rests, 10), restMost))
	// Sites that failed together should not all be asked again together.
	d += rand.N(d/10 + 1)
	h.rests++
	h.rest, h.why = time.Now().Add(max(d, asked)), why
}

// gap is how long to wait after a request. The caller holds the lock.
func (h *host) gap() time.Duration {
	d := h.delay << min(h.fails, 10)
	return max(h.delay, min(max(d, h.asked), gapMost))
}
