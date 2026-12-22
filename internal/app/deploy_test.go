package app

import (
	"bufio"
	"bytes"
	"context"
	"crypto/md5"
	"encoding/hex"
	"encoding/xml"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/vimarsh244/vidhikosh/internal/config"
)

// bucket is as much of S3 as the app uses.
type bucket struct {
	mu sync.Mutex
	m  map[string]object
}

type object struct {
	b  []byte
	at time.Time
}

func (o object) tag() string { h := md5.Sum(o.b); return `"` + hex.EncodeToString(h[:]) + `"` }

func (b *bucket) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	b.mu.Lock()
	defer b.mu.Unlock()
	_, key, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/"), "/")
	q := r.URL.Query()
	fail := func(code int, name string) {
		w.WriteHeader(code)
		io.WriteString(w, `<Error><Code>`+name+`</Code></Error>`)
	}
	o, ok := b.m[key]
	switch {
	case r.Method == "GET" && key == "":
		type entry struct {
			Key, ETag, LastModified string
			Size                    int
		}
		var out struct {
			XMLName     xml.Name `xml:"ListBucketResult"`
			IsTruncated bool
			Contents    []entry
		}
		for k, o := range b.m {
			if strings.HasPrefix(k, q.Get("prefix")) && k > q.Get("start-after") {
				out.Contents = append(out.Contents, entry{k, o.tag(), o.at.UTC().Format(time.RFC3339Nano), len(o.b)})
			}
		}
		sort.Slice(out.Contents, func(i, j int) bool { return out.Contents[i].Key < out.Contents[j].Key })
		xml.NewEncoder(w).Encode(out)
	case r.Method == "GET" || r.Method == "HEAD":
		if !ok {
			fail(404, "NoSuchKey")
			return
		}
		w.Header().Set("ETag", o.tag())
		http.ServeContent(w, r, "", o.at, bytes.NewReader(o.b))
	case r.Method == "PUT":
		if m := r.Header.Get("If-Match"); (m != "" && (!ok || m != o.tag())) || (r.Header.Get("If-None-Match") == "*" && ok) {
			fail(412, "PreconditionFailed")
			return
		}
		body, err := io.ReadAll(r.Body)
		if err == nil && strings.Contains(r.Header.Get("Content-Encoding")+r.Header.Get("X-Amz-Content-Sha256"), "STREAMING") || strings.Contains(r.Header.Get("Content-Encoding"), "aws-chunked") {
			body, err = chunks(body)
		}
		if err != nil {
			fail(400, "BadRequest")
			return
		}
		o = object{body, time.Now()}
		b.m[key] = o
		w.Header().Set("ETag", o.tag())
	case r.Method == "DELETE":
		delete(b.m, key)
		w.WriteHeader(204)
	case r.Method == "POST" && q.Has("delete"):
		var in struct {
			Object []struct{ Key string }
		}
		xml.NewDecoder(r.Body).Decode(&in)
		for _, x := range in.Object {
			delete(b.m, x.Key)
		}
		io.WriteString(w, `<DeleteResult></DeleteResult>`)
	default:
		fail(501, "NotImplemented")
	}
}

func chunks(in []byte) ([]byte, error) {
	var out []byte
	r := bufio.NewReader(bytes.NewReader(in))
	for {
		l, err := r.ReadString('\n')
		if err != nil {
			return nil, err
		}
		size, _, _ := strings.Cut(strings.TrimSpace(l), ";")
		n, err := strconv.ParseInt(size, 16, 64)
		if err != nil || n == 0 {
			return out, err
		}
		p := make([]byte, n+2)
		if _, err := io.ReadFull(r, p); err != nil {
			return nil, err
		}
		out = append(out, p[:n]...)
	}
}

// A deploy ends one container and starts another. The new one has the cache
// volume but an empty memory folder; on another machine it has neither.
func TestDeploysKeepEverything(t *testing.T) {
	ctx := context.Background()
	srv := httptest.NewServer(&bucket{m: map[string]object{}})
	defer srv.Close()
	cache := t.TempDir()
	var log bytes.Buffer
	var mu sync.Mutex
	start := func() *App {
		t.Helper()
		mu.Lock()
		log.Reset()
		mu.Unlock()
		cfg := config.Config{BaseURL: "http://localhost", SecretKey: strings.Repeat("k", 40), CacheDir: cache, DBDir: t.TempDir(), StorageDriver: "s3", FetchUserAgent: "test",
			S3: config.S3{Endpoint: srv.URL, Region: "us-east-1", Bucket: "b", AccessKey: "a", SecretKey: "s", PathStyle: true}}
		a, err := New(cfg, "test", slog.New(slog.NewTextHandler(locked{&mu, &log}, nil)))
		if err != nil {
			t.Fatal(err)
		}
		if err := a.Start(ctx); err != nil {
			t.Fatal(err)
		}
		for end := time.Now().Add(60 * time.Second); !a.DB.Writable(); time.Sleep(20 * time.Millisecond) {
			if time.Now().After(end) {
				t.Fatal("never became the writer\n", log.String())
			}
		}
		return a
	}
	said := func(s string) bool { mu.Lock(); defer mu.Unlock(); return strings.Contains(log.String(), s) }
	put := func(a *App, k string) {
		t.Helper()
		if err := a.DB.ExecUrgent(ctx, `INSERT INTO settings(key,value,updated_at) VALUES(?,'x',0)`, k); err != nil {
			t.Fatal(err)
		}
	}
	has := func(a *App, want int) {
		t.Helper()
		var n int
		if err := a.DB.Read().QueryRow(`SELECT count(*) FROM settings WHERE key LIKE 'deploy-%'`).Scan(&n); err != nil || n != want {
			t.Fatalf("%d of %d rows kept, %v\n%s", n, want, err, log.String())
		}
	}
	stop := func(a *App) {
		t.Helper()
		if err := a.Stop(ctx); err != nil {
			t.Fatal(err, log.String())
		}
	}

	a := start()
	put(a, "deploy-1")
	if !strings.HasPrefix(a.DB.Path(), a.Cfg.DBDir) {
		t.Errorf("the live database is at %s, not in %s", a.DB.Path(), a.Cfg.DBDir)
	}
	stop(a)
	if _, err := os.Stat(filepath.Join(cache, "search", "kept")); err != nil {
		t.Error("the search index is not marked as whole:", err)
	}

	a = start()
	has(a, 1)
	if said("restored from the bucket") {
		t.Error("the copy on the volume was not used\n", log.String())
	}
	put(a, "deploy-2")
	stop(a)

	cache = t.TempDir()
	a = start()
	has(a, 2)
	if !said("restored from the bucket") {
		t.Error("where did it come from?\n", log.String())
	}
	put(a, "deploy-3")
	stop(a)

	a = start()
	has(a, 3)
	stop(a)
}

type locked struct {
	mu *sync.Mutex
	w  io.Writer
}

func (l locked) Write(p []byte) (int, error) { l.mu.Lock(); defer l.mu.Unlock(); return l.w.Write(p) }
