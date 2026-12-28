package httpx

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// site answers robots.txt and gives everything else to f.
func site(t *testing.T, f func(n int32, w http.ResponseWriter, r *http.Request)) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var n atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/robots.txt" {
			http.NotFound(w, r)
			return
		}
		f(n.Add(1), w, r)
	}))
	t.Cleanup(srv.Close)
	return srv, &n
}

func quick(t *testing.T, timeout, rest time.Duration) *Client {
	t.Helper()
	c, err := New(Options{UserAgent: "x", AllowPrivate: true, Delay: 5 * time.Millisecond, Timeout: timeout, Rest: rest})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func drop(w http.ResponseWriter) {
	c, _, _ := w.(http.Hijacker).Hijack()
	c.Close()
}

// A connection cut twice and a busy answer are asked for again.
func TestAsksAgain(t *testing.T) {
	srv, n := site(t, func(n int32, w http.ResponseWriter, _ *http.Request) {
		switch n {
		case 1:
			drop(w)
		case 2:
			w.WriteHeader(503)
		default:
			io.WriteString(w, "ok")
		}
	})
	r, err := quick(t, 20*time.Second, time.Minute).Session().Get(context.Background(), srv.URL)
	if err != nil || string(r.Body) != "ok" || n.Load() != 3 {
		t.Fatalf("%v after %d requests", err, n.Load())
	}
}

// A refusal, a missing page and a form are not asked for twice.
func TestAsksOnce(t *testing.T) {
	srv, n := site(t, func(_ int32, w http.ResponseWriter, r *http.Request) {
		if r.Method == "POST" {
			w.WriteHeader(503)
			return
		}
		w.WriteHeader(403)
	})
	s := quick(t, 20*time.Second, time.Minute).Session()
	var st StatusError
	if _, err := s.Get(context.Background(), srv.URL); !errors.As(err, &st) || st.Status != 403 || n.Load() != 1 {
		t.Fatalf("%v after %d requests", err, n.Load())
	}
	if _, err := s.PostForm(context.Background(), srv.URL, nil); !errors.As(err, &st) || st.Status != 503 || n.Load() != 2 {
		t.Fatalf("%v after %d requests", err, n.Load())
	}
}

// After a run of failures nothing is sent for a while; then one request finds
// out, and either ends the rest or makes the next one longer.
func TestRests(t *testing.T) {
	var up atomic.Bool
	srv, n := site(t, func(_ int32, w http.ResponseWriter, _ *http.Request) {
		if !up.Load() {
			w.WriteHeader(502)
		}
	})
	rest := 3 * time.Second
	c := quick(t, 20*time.Second, rest)
	ctx := context.Background()
	get := func(ctx context.Context) error { _, err := c.Session().Get(ctx, srv.URL); return err }
	var r *Resting
	if err := get(ctx); err == nil || errors.As(err, &r) {
		t.Fatalf("the first failure should say what happened: %v", err)
	}
	if err := get(ctx); err == nil || errors.As(err, &r) || n.Load() != restAfter {
		t.Fatalf("%v after %d requests", err, n.Load())
	}
	start := time.Now()
	for range 100 {
		if err := get(ctx); !errors.As(err, &r) {
			t.Fatal("not resting:", err)
		}
	}
	if n.Load() != restAfter || time.Since(start) > rest/2 {
		t.Fatalf("%d requests in %s while resting", n.Load(), time.Since(start))
	}
	time.Sleep(time.Until(r.Until))
	if err := get(ctx); err == nil || errors.As(err, &r) || n.Load() != restAfter+1 {
		t.Fatalf("after the rest: %v, %d requests", err, n.Load())
	}
	if err := get(ctx); !errors.As(err, &r) || time.Until(r.Until) < rest*3/2 {
		t.Fatalf("the second rest is not longer: %v", err)
	}
	// A person's request goes through, and its success ends the rest.
	up.Store(true)
	if err := get(Insist(ctx)); err != nil {
		t.Fatal(err)
	}
	if err := get(ctx); err != nil {
		t.Fatal("still resting after an answer:", err)
	}
}

// One bad page among good ones never makes the site rest.
func TestOneBadPage(t *testing.T) {
	srv, _ := site(t, func(_ int32, w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/bad" {
			w.WriteHeader(502)
		}
	})
	s := quick(t, 20*time.Second, time.Hour).Session()
	for range 3 {
		var r *Resting
		if _, err := s.Get(context.Background(), srv.URL+"/bad"); err == nil || errors.As(err, &r) {
			t.Fatal(err)
		}
		if _, err := s.Get(context.Background(), srv.URL+"/good"); err != nil {
			t.Fatal(err)
		}
	}
}

func TestRetryAfter(t *testing.T) {
	srv, n := site(t, func(_ int32, w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Retry-After", "600")
		w.WriteHeader(429)
	})
	s := quick(t, 20*time.Second, time.Millisecond).Session()
	if _, err := s.Get(context.Background(), srv.URL); err == nil || n.Load() != 1 {
		t.Fatalf("%v after %d requests", err, n.Load())
	}
	var r *Resting
	if _, err := s.Get(context.Background(), srv.URL); !errors.As(err, &r) || r.RetryIn() < 9*time.Minute {
		t.Fatal(err)
	}
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for v, want := range map[string]time.Duration{"": 0, "x": 0, "-5": 0, "30": 30 * time.Second, "99999999999": askedMost, "Thu, 01 Jan 2026 00:02:00 GMT": 2 * time.Minute, "Wed, 31 Dec 2025 00:00:00 GMT": 0} {
		if got := retryAfter(http.Header{"Retry-After": {v}}, now); got != want {
			t.Errorf("%q: %s, want %s", v, got, want)
		}
	}
}

// Rules that cannot be read mean nothing may be fetched, and are not asked for
// again with every page.
func TestRobotsUnreadable(t *testing.T) {
	var robots, pages atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/robots.txt" {
			pages.Add(1)
			return
		}
		robots.Add(1)
		w.WriteHeader(500)
	}))
	defer srv.Close()
	s := quick(t, 20*time.Second, time.Minute).Session()
	for range 5 {
		var r *Resting
		if _, err := s.Get(context.Background(), srv.URL); !errors.As(err, &r) || !strings.Contains(err.Error(), "robots.txt") {
			t.Fatal(err)
		}
	}
	if robots.Load() != 1 || pages.Load() != 0 {
		t.Errorf("asked for robots.txt %d times and %d pages", robots.Load(), pages.Load())
	}
}

// A slow site that keeps sending is read to the end; a silent one is not.
func TestSilence(t *testing.T) {
	srv, _ := site(t, func(_ int32, w http.ResponseWriter, r *http.Request) {
		f := w.(http.Flusher)
		for range 6 {
			io.WriteString(w, "x")
			f.Flush()
			time.Sleep(300 * time.Millisecond)
		}
		if r.URL.Path == "/hang" {
			<-r.Context().Done()
		}
	})
	s := quick(t, 1500*time.Millisecond, time.Minute).Session()
	if r, err := s.Get(context.Background(), srv.URL+"/slow"); err != nil || len(r.Body) != 6 {
		t.Fatal("a slow page was cut off:", err)
	}
	var slow errSlow
	if _, err := s.Get(context.Background(), srv.URL+"/hang"); !errors.As(err, &slow) {
		t.Fatal(err)
	}
}

// Waiting behind others is not the site's fault, and neither is being stopped.
func TestWaitingIsNotFailing(t *testing.T) {
	srv, n := site(t, func(int32, http.ResponseWriter, *http.Request) { time.Sleep(300 * time.Millisecond) })
	c := quick(t, 1500*time.Millisecond, time.Minute)
	done := make(chan error)
	for range 8 {
		go func() { _, err := c.Session().Get(context.Background(), srv.URL); done <- err }()
	}
	for range 8 {
		if err := <-done; err != nil {
			t.Error(err)
		}
	}
	for range restAfter + 1 {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
		if _, err := c.Session().Get(ctx, srv.URL); !errors.Is(err, context.DeadlineExceeded) {
			t.Error(err)
		}
		cancel()
	}
	if _, err := c.Session().Get(context.Background(), srv.URL); err != nil {
		t.Error(err, n.Load())
	}
}
