package agent

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestRelay(t *testing.T) {
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		w.Header().Set("X-Seen", r.Header.Get("User-Agent"))
		io.WriteString(w, r.Method+" "+string(b))
	}))
	defer site.Close()
	set := map[string]string{"agent.enabled": "true", "agent.token": "tok", "agent.hosts": "a.example, gov.in"}
	r := NewRelay(func(k string) string { return set[k] })
	if !r.Handles("gov.in") || !r.Handles("x.gov.in") || r.Handles("evilgov.in") || r.Handles("b.example") {
		t.Fatal("hosts")
	}
	req, _ := http.NewRequest("GET", site.URL, nil)
	if _, err := r.RoundTrip(req); err == nil {
		t.Fatal("no agent, but it answered")
	}
	m := http.NewServeMux()
	m.HandleFunc("POST /api/agent/next", r.Next)
	m.HandleFunc("POST /api/agent/done/{id}", r.Done)
	app := httptest.NewServer(m)
	defer app.Close()
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	if res, _ := http.Post(app.URL+"/api/agent/next", "", nil); res.StatusCode != 401 {
		t.Fatal("a stranger got in")
	}
	bad := &Agent{App: app.URL, Token: "wrong", Fetch: http.DefaultTransport, Log: log}
	if err := bad.one(ctx, http.DefaultClient); err == nil {
		t.Fatal("wrong token accepted")
	}
	a := &Agent{App: app.URL, Token: "tok", Fetch: http.DefaultTransport, Log: log, Work: 2}
	go a.Run(ctx)
	for end := time.Now().Add(5 * time.Second); r.Seen().IsZero() && time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
	}
	req, _ = http.NewRequest("POST", site.URL, strings.NewReader("hello"))
	req.Header.Set("User-Agent", "ua")
	res, err := r.RoundTrip(req)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(res.Body)
	if string(b) != "POST hello" || res.Header.Get("X-Seen") != "ua" || res.StatusCode != 200 {
		t.Fatalf("%s %v", b, res.Header)
	}
	if x := a.do(ctx, Task{Method: "DELETE", URL: site.URL}); x.Error == "" {
		t.Fatal("DELETE was made")
	}
	if x := a.do(ctx, Task{Method: "GET", URL: "file:///etc/passwd"}); x.Error == "" {
		t.Fatal("a file was read")
	}
}
