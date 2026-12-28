// Package agent lets a second machine fetch for the app, for sites that answer
// one network and not another. The agent calls out to the app, so it needs no
// open port. The app still applies robots.txt, delays and size limits.
package agent

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/vimarsh244/vidhikosh/internal/secret"
)

// Task is one request the app wants made.
type Task struct {
	ID     string      `json:"id"`
	Method string      `json:"method"`
	URL    string      `json:"url"`
	Header http.Header `json:"header"`
	Body   []byte      `json:"body,omitempty"`
}

// Result is what came back.
type Result struct {
	Status int         `json:"status"`
	Header http.Header `json:"header"`
	Body   []byte      `json:"body,omitempty"`
	Error  string      `json:"error,omitempty"`
}

const (
	maxBody  = 80 << 20 // its JSON form stays under the app's request limit
	waitTask = 25 * time.Second
	alive    = 90 * time.Second
)

// absent means no agent is connected. That says nothing about the site, so it
// is not given up on, only asked again a little later.
type absent struct{}

func (absent) Error() string          { return "no agent is connected" }
func (absent) RetryIn() time.Duration { return 10 * time.Minute }

// Relay is the app's side.
type Relay struct {
	// Get reads a setting.
	Get func(string) string

	mu    sync.Mutex
	queue chan *pending
	open  map[string]*pending
	seen  time.Time
}

type pending struct {
	t    Task
	done chan Result
}

// NewRelay builds the app's side.
func NewRelay(get func(string) string) *Relay {
	return &Relay{Get: get, queue: make(chan *pending, 64), open: map[string]*pending{}}
}

// Handles reports whether a host should be fetched through the agent.
func (r *Relay) Handles(host string) bool {
	if r.Get("agent.enabled") != "true" || r.Get("agent.token") == "" {
		return false
	}
	for _, h := range strings.FieldsFunc(r.Get("agent.hosts"), func(c rune) bool { return c == ',' || c == ' ' || c == '\n' }) {
		if host == h || strings.HasSuffix(host, "."+h) {
			return true
		}
	}
	return false
}

// Seen is when an agent last called.
func (r *Relay) Seen() time.Time { r.mu.Lock(); defer r.mu.Unlock(); return r.seen }

// RoundTrip hands a request to the agent and waits for the answer.
func (r *Relay) RoundTrip(req *http.Request) (*http.Response, error) {
	if s := r.Seen(); time.Since(s) > alive {
		return nil, absent{}
	}
	t := Task{ID: secret.Token(16), Method: req.Method, URL: req.URL.String(), Header: req.Header.Clone()}
	if req.Body != nil {
		b, err := io.ReadAll(io.LimitReader(req.Body, 4<<20))
		req.Body.Close()
		if err != nil {
			return nil, err
		}
		t.Body = b
	}
	p := &pending{t, make(chan Result, 1)}
	r.mu.Lock()
	r.open[t.ID] = p
	r.mu.Unlock()
	defer func() {
		r.mu.Lock()
		delete(r.open, t.ID)
		r.mu.Unlock()
	}()
	ctx, cancel := context.WithTimeout(req.Context(), 3*time.Minute)
	defer cancel()
	select {
	case r.queue <- p:
	case <-ctx.Done():
		return nil, errors.New("the agent is busy")
	}
	select {
	case x := <-p.done:
		if x.Error != "" {
			return nil, errors.New("agent: " + x.Error)
		}
		return &http.Response{StatusCode: x.Status, Status: http.StatusText(x.Status), Header: x.Header, Body: io.NopCloser(bytes.NewReader(x.Body)), ContentLength: int64(len(x.Body)), Request: req, Proto: "HTTP/1.1", ProtoMajor: 1, ProtoMinor: 1}, nil
	case <-ctx.Done():
		return nil, errors.New("the agent did not answer")
	}
}

func (r *Relay) allowed(q *http.Request) bool {
	want := r.Get("agent.token")
	got, ok := strings.CutPrefix(q.Header.Get("Authorization"), "Bearer ")
	return ok && want != "" && r.Get("agent.enabled") == "true" && subtle.ConstantTimeCompare([]byte(secret.Hash(got)), []byte(secret.Hash(want))) == 1
}

// Next gives the agent a task, or nothing after a while.
func (r *Relay) Next(w http.ResponseWriter, q *http.Request) {
	if !r.allowed(q) {
		http.Error(w, "unknown agent", http.StatusUnauthorized)
		return
	}
	r.mu.Lock()
	r.seen = time.Now()
	r.mu.Unlock()
	after := time.NewTimer(waitTask)
	defer after.Stop()
	for {
		select {
		case p := <-r.queue:
			r.mu.Lock()
			_, live := r.open[p.t.ID]
			r.mu.Unlock()
			if !live {
				continue // the app gave up on it
			}
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(p.t)
			return
		case <-after.C:
			w.WriteHeader(http.StatusNoContent)
			return
		case <-q.Context().Done():
			return
		}
	}
}

// Done takes the agent's answer.
func (r *Relay) Done(w http.ResponseWriter, q *http.Request) {
	if !r.allowed(q) {
		http.Error(w, "unknown agent", http.StatusUnauthorized)
		return
	}
	r.mu.Lock()
	p := r.open[q.PathValue("id")]
	r.seen = time.Now()
	r.mu.Unlock()
	if p == nil {
		http.Error(w, "no such task", http.StatusNotFound)
		return
	}
	var x Result
	if err := json.NewDecoder(io.LimitReader(q.Body, maxBody*3/2)).Decode(&x); err != nil {
		x = Result{Error: "unreadable answer"}
	}
	if x.Error == "" && (x.Status < 100 || x.Status > 599) {
		x = Result{Error: "bad status"}
	}
	select {
	case p.done <- x:
	default:
	}
	w.WriteHeader(http.StatusNoContent)
}

// Agent is the other machine's side.
type Agent struct {
	App   string // the app's address
	Token string
	Fetch http.RoundTripper // refuses private addresses and verifies TLS
	Log   *slog.Logger
	Work  int
}

// Run works until ctx ends.
func (a *Agent) Run(ctx context.Context) error {
	u, err := url.Parse(a.App)
	if err != nil || (u.Scheme != "https" && u.Hostname() != "localhost" && u.Hostname() != "127.0.0.1") {
		return errors.New("AGENT_URL must start with https://")
	}
	hc := &http.Client{Timeout: 5 * time.Minute}
	var wg sync.WaitGroup
	for range max(1, a.Work) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			wait := time.Second
			for ctx.Err() == nil {
				if err := a.one(ctx, hc); err != nil {
					if ctx.Err() == nil {
						a.Log.Warn("cannot reach the app", "err", err)
					}
					select {
					case <-ctx.Done():
					case <-time.After(wait):
					}
					wait = min(wait*2, time.Minute)
					continue
				}
				wait = time.Second
			}
		}()
	}
	wg.Wait()
	return nil
}

func (a *Agent) call(ctx context.Context, hc *http.Client, method, path string, body []byte) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, a.App+path, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+a.Token)
	req.Header.Set("Content-Type", "application/json")
	return hc.Do(req)
}

func (a *Agent) one(ctx context.Context, hc *http.Client) error {
	res, err := a.call(ctx, hc, "POST", "/api/agent/next", nil)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	switch res.StatusCode {
	case http.StatusNoContent:
		return nil
	case http.StatusOK:
	default:
		return fmt.Errorf("the app answered %s", res.Status)
	}
	var t Task
	if err := json.NewDecoder(io.LimitReader(res.Body, 8<<20)).Decode(&t); err != nil {
		return err
	}
	b, _ := json.Marshal(a.do(ctx, t))
	r2, err := a.call(ctx, hc, "POST", "/api/agent/done/"+url.PathEscape(t.ID), b)
	if err != nil {
		return err
	}
	r2.Body.Close()
	return nil
}

func (a *Agent) do(ctx context.Context, t Task) Result {
	u, err := url.Parse(t.URL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || (t.Method != "GET" && t.Method != "POST" && t.Method != "HEAD") {
		return Result{Error: "refused"}
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, t.Method, t.URL, bytes.NewReader(t.Body))
	if err != nil {
		return Result{Error: err.Error()}
	}
	req.Header = t.Header
	a.Log.Info("fetching", "url", t.URL)
	res, err := a.Fetch.RoundTrip(req)
	if err != nil {
		return Result{Error: err.Error()}
	}
	defer res.Body.Close()
	b, err := io.ReadAll(io.LimitReader(res.Body, maxBody+1))
	if err != nil {
		return Result{Error: err.Error()}
	}
	if len(b) > maxBody {
		return Result{Error: "too large"}
	}
	// The body is already unpacked.
	h := res.Header.Clone()
	h.Del("Content-Encoding")
	h.Del("Content-Length")
	return Result{Status: res.StatusCode, Header: h, Body: b}
}
