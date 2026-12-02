package oauth

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

type cimdEntry struct {
	c     Client
	err   error
	until time.Time
}

type cimdCache struct {
	mu sync.Mutex
	m  map[string]cimdEntry
}

// cimd loads a client from its metadata document.
func (s *Server) cimd(ctx context.Context, id string) (Client, error) {
	if err := validCIMD(id); err != nil {
		return Client{}, err
	}
	s.cache.mu.Lock()
	if s.cache.m == nil || len(s.cache.m) > 1000 {
		s.cache.m = map[string]cimdEntry{}
	}
	e, ok := s.cache.m[id]
	s.cache.mu.Unlock()
	if ok && time.Now().Before(e.until) {
		return e.c, e.err
	}
	if !s.Auth.Allow("cimd", 60, time.Minute) {
		return Client{}, errors.New("too many apps at once; try again shortly")
	}
	c, life, err := s.fetchCIMD(ctx, id)
	if err != nil {
		// Never remember a failure for long, and never keep an old success.
		life = 15 * time.Second
	}
	s.cache.mu.Lock()
	s.cache.m[id] = cimdEntry{c, err, time.Now().Add(life)}
	s.cache.mu.Unlock()
	return c, err
}

func (s *Server) fetchCIMD(ctx context.Context, id string) (Client, time.Duration, error) {
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "GET", id, nil)
	if err != nil {
		return Client{}, 0, err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "Vidhikosh")
	res, err := s.HTTP.Do(req)
	if err != nil {
		return Client{}, 0, errors.New("the app's details could not be read")
	}
	defer res.Body.Close()
	if res.StatusCode != 200 {
		return Client{}, 0, fmt.Errorf("the app's details answered %d", res.StatusCode)
	}
	ct, _, _ := mime.ParseMediaType(res.Header.Get("Content-Type"))
	if ct != "application/json" && !strings.HasSuffix(ct, "+json") {
		return Client{}, 0, errors.New("the app's details are not JSON")
	}
	b, err := io.ReadAll(io.LimitReader(res.Body, 64<<10+1))
	if err != nil || len(b) > 64<<10 {
		return Client{}, 0, errors.New("the app's details are too large")
	}
	var m struct {
		ID        string          `json:"client_id"`
		Name      string          `json:"client_name"`
		URI       string          `json:"client_uri"`
		Redirects []string        `json:"redirect_uris"`
		Method    string          `json:"token_endpoint_auth_method"`
		Secret    json.RawMessage `json:"client_secret"`
	}
	if err := json.Unmarshal(b, &m); err != nil {
		return Client{}, 0, errors.New("the app's details are not readable")
	}
	if m.ID != id {
		return Client{}, 0, errors.New("the app's details name a different app")
	}
	if len(m.Secret) > 0 || (m.Method != "" && m.Method != "none") {
		// Only public clients: a document anyone can read cannot hold a secret.
		if m.Method != "private_key_jwt" || len(m.Secret) > 0 {
			return Client{}, 0, errors.New("the app's details ask for a shared secret")
		}
		return Client{}, 0, errors.New("the app signs its requests, which is not supported; it needs PKCE only")
	}
	if len(m.Redirects) == 0 || len(m.Redirects) > 50 {
		return Client{}, 0, errors.New("the app's details list no return address")
	}
	idURL, _ := url.Parse(id)
	var keep []string
	for _, r := range m.Redirects {
		if validRedirect(r) == nil {
			keep = append(keep, r)
		}
	}
	if len(keep) == 0 {
		return Client{}, 0, errors.New("the app's return addresses are not allowed")
	}
	c := Client{ID: id, Name: cleanName(m.Name), Kind: "cimd", Redirects: keep, URI: m.URI}
	if c.Name == "" {
		c.Name = idURL.Host
	}
	life := 10 * time.Minute
	for _, d := range strings.Split(res.Header.Get("Cache-Control"), ",") {
		d = strings.TrimSpace(strings.ToLower(d))
		if v, ok := strings.CutPrefix(d, "max-age="); ok {
			if n, err := strconv.Atoi(v); err == nil {
				life = min(max(time.Duration(n)*time.Second, time.Minute), 24*time.Hour)
			}
		}
		if d == "no-store" || d == "no-cache" {
			life = time.Minute
		}
	}
	return c, life, nil
}
