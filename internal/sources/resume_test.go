package sources

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/parquet-go/parquet-go"

	"github.com/vimarsh244/vidhikosh/internal/httpx"
)

// web stands in for every site.
type web func(r *http.Request) (int, string)

func (web) Handles(string) bool { return true }
func (f web) RoundTrip(r *http.Request) (*http.Response, error) {
	st, body := 404, ""
	if r.URL.Path != "/robots.txt" {
		st, body = f(r)
	}
	return &http.Response{StatusCode: st, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
}

func webEnv(t *testing.T, f web) *Env {
	t.Helper()
	c, err := httpx.New(httpx.Options{UserAgent: "x", Relay: f, Delay: time.Millisecond, Rest: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	return &Env{Client: c, Config: map[string]string{}, Now: func() time.Time { return time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC) }}
}

// The Acts are hundreds of small pages. A run that stops goes on from there,
// and one page that never works does not hold up the others.
func TestActsGoOnWhereTheyStopped(t *testing.T) {
	bad := "/sec3.html"
	asked := map[string]int{}
	site := func(r *http.Request) (int, string) {
		p := r.URL.Path
		asked[p]++
		switch {
		case strings.Contains(p, "chapterListByActId"), strings.Contains(p, "findChapterByRuleId"):
			return 200, `[{"id":1,"chapterNo":"I","chapterName":"One"}]`
		case strings.Contains(p, "findByChapterId"), strings.Contains(p, "findSectionByRuleId"):
			var s []string
			for i := 1; i <= 5; i++ {
				s = append(s, fmt.Sprintf(`{"id":%d,"sectionNo":"Section %d","sectionName":"S","isActive":"Y","contentFilePath":"sec%d.html"}`, 100+i, i, i))
			}
			return 200, "[" + strings.Join(s, ",") + "]"
		case strings.HasSuffix(p, bad):
			return 502, ""
		}
		return 200, "<html><body><p>Text of " + p + "</p></body></html>"
	}
	var got []string
	emit := func(a ActText, p Provision) error { got = append(got, a.Slug+" "+p.Number); return nil }
	ctx := context.Background()
	next, err := cbicActs{}.LoadProvisions(ctx, webEnv(t, site), "", emit)
	if err == nil || next != "cgst-act/103" || fmt.Sprint(got) != "[cgst-act 1 cgst-act 2]" {
		t.Fatalf("stopped at %q with %v, %v", next, err, got)
	}
	// Another Act fails at the same page, but gets past section 3 of this one.
	got = nil
	next, err = cbicActs{}.LoadProvisions(ctx, webEnv(t, site), next, emit)
	if err == nil || next != "igst-act/103" || fmt.Sprint(got) != "[cgst-act 4 cgst-act 5 igst-act 1 igst-act 2]" {
		t.Fatalf("stopped at %q with %v, %v", next, err, got)
	}
	bad = "none"
	got = nil
	if next, err = (cbicActs{}).LoadProvisions(ctx, webEnv(t, site), next, emit); err != nil || next != "" || got[0] != "igst-act 3" || got[len(got)-1] != "central-excise-act 5" {
		t.Fatalf("ended at %q with %v, %v", next, err, got)
	}
	// A section that no longer exists starts its Act again; so does nonsense.
	for from, want := range map[string]string{"igst-act/999": "igst-act 1", "gone/1": "cgst-act 1"} {
		got = nil
		if _, err := (cbicActs{}).LoadProvisions(ctx, webEnv(t, site), from, emit); err != nil || got[0] != want {
			t.Errorf("%s: %v, %v", from, err, got[0])
		}
	}
	// A person stopping the app is not a bad page.
	stopped, cancel := context.WithCancel(ctx)
	cancel()
	if next, err := (cbicActs{}).LoadProvisions(stopped, webEnv(t, site), "cgst-act/103", emit); !errors.Is(err, context.Canceled) || next != "cgst-act/103" {
		t.Errorf("%q %v", next, err)
	}
}

// A failure part way keeps both what this run read and what earlier runs did.
func TestCourtsKeepWhatWasRead(t *testing.T) {
	var file bytes.Buffer
	w := parquet.NewGenericWriter[hcRow](&file)
	w.Write([]hcRow{{Title: "TAXAP/9/2025 of A LIMITED Vs B LIMITED", Link: "x/w.pdf", CNR: "C"}})
	w.Close()
	key := func(y int, court string) string {
		return fmt.Sprintf("metadata/parquet/year=%d/court=%s/bench=b/metadata.parquet", y, court)
	}
	broken := key(2026, "2_2")
	read := map[string]int{}
	site := func(r *http.Request) (int, string) {
		if p := r.URL.Query().Get("prefix"); p != "" {
			var y int
			fmt.Sscanf(p, "metadata/parquet/year=%d/", &y)
			return 200, fmt.Sprintf(`<ListBucketResult><Contents><Key>%s</Key><ETag>e</ETag></Contents><Contents><Key>%s</Key><ETag>e</ETag></Contents></ListBucketResult>`, key(y, "1_1"), key(y, "2_2"))
		}
		k := strings.TrimPrefix(r.URL.Path, "/")
		read[k]++
		if k == broken {
			return 502, ""
		}
		return 200, file.String()
	}
	before, _ := json.Marshal(map[string]string{key(2025, "1_1"): "e", key(2025, "2_2"): "old"})
	emit := func(Item) error { return nil }
	h := openCourts{true}
	next, err := h.Discover(context.Background(), webEnv(t, site), string(before), emit)
	var c map[string]string
	json.Unmarshal([]byte(next), &c)
	if err == nil || c[key(2026, "1_1")] != "e" || c[key(2025, "1_1")] != "e" || c[broken] != "" || c[key(2025, "2_2")] != "old" {
		t.Fatalf("%v %v", err, c)
	}
	broken = ""
	clear(read)
	if next, err = h.Discover(context.Background(), webEnv(t, site), next, emit); err != nil {
		t.Fatal(err)
	}
	if len(read) != 2 || read[key(2026, "2_2")] != 1 || read[key(2025, "2_2")] != 1 {
		t.Errorf("read again: %v", read)
	}
}
