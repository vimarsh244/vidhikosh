// Package httpx is the only way this app talks to government sites: honest
// user agent, one request at a time per host with a delay between them, longer
// gaps and then a rest for a host in trouble, robots.txt respected, TLS always
// verified, private addresses refused.
package httpx

import (
	"bytes"
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/netip"
	"net/url"
	"strings"
	"sync"
	"syscall"
	"time"
)

// StatusError is an unexpected HTTP status.
type StatusError struct {
	Status int
	URL    string
}

func (e StatusError) Error() string { return fmt.Sprintf("HTTP %d from %s", e.Status, e.URL) }

// ErrRobots means the site's robots.txt asks us not to fetch this address.
var ErrRobots = errors.New("robots.txt asks not to fetch this address")

// ErrTooLarge means the body passed the size limit.
var ErrTooLarge = errors.New("file is larger than the allowed size")

var (
	errPrivate  = errors.New("refusing to connect to private address")
	errRedirect = errors.New("refusing the redirect")
)

// Response is a fully read reply.
type Response struct {
	Status int
	Header http.Header
	Body   []byte
	URL    *url.URL // after redirects
}

// Relay performs a request on another machine.
type Relay interface {
	http.RoundTripper
	Handles(host string) bool
}

// Options configure a Client.
type Options struct {
	UserAgent    string
	AllowPrivate bool // tests only
	Delay        time.Duration
	// Timeout is the longest silence from a site: before its answer, or between
	// two parts of it. Waiting for a turn does not count.
	Timeout time.Duration
	// Rest is how long a site is first left alone.
	Rest  time.Duration
	Relay Relay
}

type host struct {
	sem   chan struct{}
	next  time.Time
	delay time.Duration

	fails int           // failures in a row
	asked time.Duration // how long the site told us to wait
	rests int           // rests in a row
	rest  time.Time     // left alone until then
	why   string
}

// Client is shared by every source.
type Client struct {
	ua    string
	o     Options
	trust *trust

	mu     sync.Mutex
	hosts  map[string]*host
	robots map[string]robots
	direct *http.Transport
}

// New builds a client.
func New(o Options) (*Client, error) {
	if o.Delay == 0 {
		o.Delay = 1500 * time.Millisecond
	}
	if o.Timeout == 0 {
		o.Timeout = 2 * time.Minute
	}
	if o.Rest == 0 {
		o.Rest = time.Minute
	}
	t, err := newTrust()
	if err != nil {
		return nil, err
	}
	c := &Client{ua: o.UserAgent, o: o, trust: t, hosts: map[string]*host{}, robots: map[string]robots{}}
	c.direct = c.newTransport()
	return c, nil
}

func (c *Client) newTransport() *http.Transport {
	return &http.Transport{
		DialContext:           c.dial,
		TLSClientConfig:       c.trust.config(),
		TLSHandshakeTimeout:   30 * time.Second,
		ResponseHeaderTimeout: 60 * time.Second,
		IdleConnTimeout:       60 * time.Second,
		MaxIdleConnsPerHost:   1,
		ForceAttemptHTTP2:     true,
	}
}

// PublicAddr reports whether a is a normal internet address.
func PublicAddr(a netip.Addr) bool {
	a = a.Unmap()
	return a.IsValid() && a.IsGlobalUnicast() && !a.IsPrivate() && !a.IsLoopback() && !a.IsLinkLocalUnicast() &&
		!netip.MustParsePrefix("100.64.0.0/10").Contains(a) && !netip.MustParsePrefix("192.0.0.0/24").Contains(a) &&
		!netip.MustParsePrefix("198.18.0.0/15").Contains(a) && !netip.MustParsePrefix("64:ff9b::/96").Contains(a) &&
		!netip.MustParsePrefix("2002::/16").Contains(a)
}

// SafeDialer refuses private and special addresses after name resolution, so
// a hostile name cannot reach the inside of the network.
func SafeDialer() *net.Dialer {
	return &net.Dialer{Timeout: 20 * time.Second, KeepAlive: 30 * time.Second,
		Control: func(_, address string, _ syscall.RawConn) error {
			ap, err := netip.ParseAddrPort(address)
			if err != nil {
				return err
			}
			if !PublicAddr(ap.Addr()) {
				return fmt.Errorf("%w %s", errPrivate, ap.Addr())
			}
			return nil
		}}
}

func (c *Client) dial(ctx context.Context, network, addr string) (net.Conn, error) {
	if c.o.AllowPrivate {
		return (&net.Dialer{Timeout: 20 * time.Second}).DialContext(ctx, network, addr)
	}
	return SafeDialer().DialContext(ctx, network, addr)
}

func (c *Client) raw(h string) http.RoundTripper {
	if c.o.Relay != nil && c.o.Relay.Handles(h) {
		return c.o.Relay
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.direct
}

// Direct makes single requests with the same network rules but without
// delays and robots.txt, which the app applies before it asks the agent.
func (c *Client) Direct() http.RoundTripper { return directly{c} }

type directly struct{ c *Client }

func (d directly) RoundTrip(r *http.Request) (*http.Response, error) { return d.c.send(r) }

// SetDelay sets the gap between requests to a host.
func (c *Client) SetDelay(h string, d time.Duration) {
	x := c.hostFor(h)
	c.mu.Lock()
	x.delay = d
	c.mu.Unlock()
}

func (c *Client) hostFor(h string) *host {
	c.mu.Lock()
	defer c.mu.Unlock()
	x := c.hosts[h]
	if x == nil {
		x = &host{sem: make(chan struct{}, 1), delay: c.o.Delay}
		c.hosts[h] = x
	}
	return x
}

// RoundTrip is one polite request.
func (c *Client) RoundTrip(req *http.Request) (*http.Response, error) {
	ctx := req.Context()
	name := req.URL.Hostname()
	h := c.hostFor(name)
	if err := c.resting(ctx, name, h); err != nil {
		return nil, err
	}
	select {
	case h.sem <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	// The site may have been given up on while this request waited its turn.
	if err := c.resting(ctx, name, h); err != nil {
		<-h.sem
		return nil, err
	}
	release := func() {
		c.mu.Lock()
		h.next = time.Now().Add(h.gap())
		c.mu.Unlock()
		<-h.sem
	}
	c.mu.Lock()
	wait := time.Until(h.next)
	c.mu.Unlock()
	if wait > 0 {
		t := time.NewTimer(wait)
		defer t.Stop()
		select {
		case <-t.C:
		case <-ctx.Done():
			<-h.sem // nothing was sent, so the next in line waits no longer
			return nil, ctx.Err()
		}
	}
	rb, err := c.robotsFor(ctx, req.URL)
	if err != nil {
		if ctx.Err() == nil {
			// RFC 9309: a site whose rules cannot be read allows nothing.
			c.failed(h, fmt.Sprintf("cannot read its robots.txt (%v)", err), 0, true)
			err = &Resting{Host: name, Until: h.rest, Why: h.why}
		}
		release()
		return nil, err
	}
	if rb.delay > 0 {
		c.mu.Lock()
		if h.delay < rb.delay {
			h.delay = rb.delay
		}
		c.mu.Unlock()
	}
	if !rb.allowed(req.URL.RequestURI()) {
		release()
		return nil, fmt.Errorf("%w: %s", ErrRobots, req.URL)
	}
	sctx, cancel := context.WithCancelCause(ctx)
	silence := time.AfterFunc(c.o.Timeout, func() { cancel(errSlow{c.o.Timeout}) })
	x := &exchange{silence: silence, most: c.o.Timeout, why: func(err error) error {
		var slow errSlow
		if errors.As(context.Cause(sctx), &slow) {
			return slow
		}
		return err
	}}
	x.end = func(err error) {
		silence.Stop()
		cancel(nil)
		var w waiter
		switch {
		case err == nil:
			c.worked(h)
		case ctx.Err() == nil && !errors.As(err, &w):
			c.failed(h, err.Error(), x.asked, false)
		}
		release()
	}
	req = req.WithContext(sctx)
	req.Header.Set("User-Agent", c.ua)
	res, err := c.send(req)
	if err != nil {
		err = x.why(err)
		x.end(err)
		return nil, err
	}
	if busy(res.StatusCode) {
		x.err, x.asked = StatusError{res.StatusCode, req.URL.String()}, retryAfter(res.Header, time.Now())
	}
	x.ReadCloser = res.Body
	res.Body = x
	return res, nil
}

// send makes one request, learning a missing intermediate certificate if that
// is what stands in the way.
func (c *Client) send(req *http.Request) (*http.Response, error) {
	name, ctx := req.URL.Hostname(), req.Context()
	res, err := c.raw(name).RoundTrip(req)
	var ua x509.UnknownAuthorityError
	if !errors.As(err, &ua) || ua.Cert == nil || c.trust.learn(ctx, ua.Cert, c.fetchIssuer) != nil {
		return res, err
	}
	c.mu.Lock()
	c.direct.CloseIdleConnections()
	c.direct = c.newTransport()
	c.mu.Unlock()
	if req.GetBody != nil {
		req.Body, _ = req.GetBody()
	}
	return c.raw(name).RoundTrip(req)
}

// exchange is the body of an answer. The host's turn lasts until it is closed.
type exchange struct {
	io.ReadCloser
	silence *time.Timer
	most    time.Duration
	why     func(error) error // names the real reason for a cancelled read
	end     func(error)
	once    sync.Once
	err     error
	asked   time.Duration
}

func (x *exchange) Read(b []byte) (int, error) {
	n, err := x.ReadCloser.Read(b)
	if n > 0 {
		x.silence.Reset(x.most)
	}
	if err != nil && err != io.EOF {
		err = x.why(err)
		x.err = err
	}
	return n, err
}

func (x *exchange) Close() error {
	err := x.ReadCloser.Close()
	x.once.Do(func() { x.end(x.err) })
	return err
}

// Session is a sequence of requests sharing cookies.
type Session struct {
	c  *Client
	hc *http.Client
	// Limit is the largest body accepted.
	Limit int64
}

// Session starts with an empty cookie jar.
func (c *Client) Session() *Session {
	jar, _ := cookiejar.New(nil)
	return &Session{c: c, Limit: 100 << 20, hc: &http.Client{Transport: c, Jar: jar,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 8 {
				return fmt.Errorf("%w: there are too many", errRedirect)
			}
			if via[len(via)-1].URL.Scheme == "https" && req.URL.Scheme != "https" {
				return fmt.Errorf("%w from https to http", errRedirect)
			}
			return nil
		}}}
}

// Do sends a request. Any status is returned; only transport problems are
// errors. A page that fails in a way that may pass is asked for again, each
// time after a longer gap.
func (s *Session) Do(ctx context.Context, method, u string, body []byte, hdr http.Header) (*Response, error) {
	res, err := s.do(ctx, method, u, body, hdr)
	for n := 1; n < tries && method == "GET" && ctx.Err() == nil && (passing(err) || err == nil && busy(res.Status)); n++ {
		r, e := s.do(ctx, method, u, body, hdr)
		var rest *Resting
		if errors.As(e, &rest) {
			break // given up on for now: say what went wrong, not that
		}
		res, err = r, e
	}
	return res, err
}

func (s *Session) do(ctx context.Context, method, u string, body []byte, hdr http.Header) (*Response, error) {
	var rd io.Reader
	if body != nil {
		rd = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, u, rd)
	if err != nil {
		return nil, err
	}
	for k, v := range hdr {
		req.Header[k] = v
	}
	if req.Header.Get("Accept") == "" {
		req.Header.Set("Accept", "*/*")
	}
	res, err := s.hc.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	b, err := io.ReadAll(io.LimitReader(res.Body, s.Limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(b)) > s.Limit {
		return nil, ErrTooLarge
	}
	return &Response{Status: res.StatusCode, Header: res.Header, Body: b, URL: res.Request.URL}, nil
}

// Get fetches u and requires status 200.
func (s *Session) Get(ctx context.Context, u string) (*Response, error) {
	return ok200(s.Do(ctx, "GET", u, nil, nil))
}

// PostForm sends a form back to the page it came from and requires status 200.
func (s *Session) PostForm(ctx context.Context, u string, f url.Values) (*Response, error) {
	return ok200(s.Do(ctx, "POST", u, []byte(f.Encode()), http.Header{"Content-Type": {"application/x-www-form-urlencoded"}, "Referer": {u}}))
}

// PostJSON sends JSON and requires status 200.
func (s *Session) PostJSON(ctx context.Context, u string, body []byte) (*Response, error) {
	return ok200(s.Do(ctx, "POST", u, body, http.Header{"Content-Type": {"application/json"}, "Accept": {"application/json"}}))
}

func ok200(r *Response, err error) (*Response, error) {
	if err != nil {
		return nil, err
	}
	if r.Status != 200 {
		return r, StatusError{r.Status, r.URL.String()}
	}
	return r, nil
}

// LooksBlocked spots an access refusal or CAPTCHA page sent with status 200.
func LooksBlocked(b []byte) bool {
	if len(b) > 64<<10 {
		return false
	}
	s := strings.ToLower(string(b))
	for _, m := range []string{"request rejected", "unauthorised access", "access denied", "g-recaptcha", "cf-challenge", "support id:", "verify you are human"} {
		if strings.Contains(s, m) {
			return true
		}
	}
	return false
}
