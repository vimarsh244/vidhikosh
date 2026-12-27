package web

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"
)

// ahead fetches a page the way a browser does while the pointer rests on a link.
func (x *site) ahead(u string) *http.Response {
	x.t.Helper()
	r, _ := http.NewRequest("GET", x.srv.URL+u, nil)
	r.Header.Set("Sec-Purpose", "prefetch")
	res, err := x.c.Do(r)
	if err != nil {
		x.t.Fatal(err)
	}
	io.Copy(io.Discard, res.Body)
	res.Body.Close()
	return res
}

func TestFetchedAhead(t *testing.T) {
	x := newSite(t)
	id := x.user("reader@example.com", "viewer")
	// A message waits for the page someone really opens.
	u, _ := url.Parse(x.srv.URL)
	x.c.Jar.SetCookies(u, []*http.Cookie{{Name: "vk_flash", Value: "Saved.", Path: "/"}})
	x.ahead("/laws")
	if _, body := x.get("/laws"); !strings.Contains(body, "Saved.") {
		t.Error("a page fetched ahead used up the message")
	}

	// The rules that say what to fetch ahead reach the browser.
	r, _ := x.get("/laws")
	rules := strings.Trim(r.Header.Get("Speculation-Rules"), `"`)
	if r, body := x.get(rules); r.StatusCode != 200 || r.Header.Get("Content-Type") != "application/speculationrules+json" || !json.Valid([]byte(body)) {
		t.Errorf("rules at %q: %d, %s", rules, r.StatusCode, r.Header.Get("Content-Type"))
	}

	// Only searches people make are remembered.
	x.ahead("/search?q=unasked")
	x.get("/search?q=asked")
	var got string
	for i := 0; i < 100 && got == ""; i++ {
		time.Sleep(20 * time.Millisecond)
		x.a.DB.Read().QueryRow(`SELECT coalesce(group_concat(query),'') FROM search_history WHERE user_id=?`, id).Scan(&got)
	}
	if got != "asked" {
		t.Errorf("remembered %q", got)
	}
}

func TestLately(t *testing.T) {
	var l lately[int]
	n := 0
	read := func() (int, error) { n++; return n, nil }
	a, _ := l.get("a", read)
	again, _ := l.get("a", read)
	b, _ := l.get("b", read)
	if a != 1 || again != 1 || b != 2 {
		t.Error(a, again, b)
	}
	l.m["a"] = dated[int]{time.Now().Add(-lateBy), 1}
	if v, _ := l.get("a", read); v != 3 {
		t.Error("an old answer was used:", v)
	}
	if _, err := l.get("c", func() (int, error) { return 0, errors.New("no") }); err == nil {
		t.Error("the error is lost")
	}
	if v, err := l.get("c", read); v != 4 || err != nil {
		t.Error("a failure was kept:", v, err)
	}
}
