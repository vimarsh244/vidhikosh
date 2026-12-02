package httpx

import (
	"bufio"
	"context"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

type robotRule struct {
	allow bool
	path  string
}

type robots struct {
	rules   []robotRule
	delay   time.Duration
	deny    bool // unreachable: RFC 9309 says assume everything is disallowed
	fetched time.Time
}

// parseRobots reads the group that names us, or else the "*" group.
func parseRobots(body, product string) robots {
	product = strings.ToLower(product)
	type group struct {
		rules []robotRule
		delay time.Duration
	}
	var star, mine group
	var sawMine, inAgents bool
	var cur []*group
	sc := bufio.NewScanner(strings.NewReader(body))
	sc.Buffer(make([]byte, 64<<10), 512<<10)
	for sc.Scan() {
		line, _, _ := strings.Cut(sc.Text(), "#")
		k, v, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		k, v = strings.ToLower(strings.TrimSpace(k)), strings.TrimSpace(v)
		switch k {
		case "user-agent":
			if !inAgents {
				cur = nil
			}
			inAgents = true
			switch a := strings.ToLower(v); {
			case a == "*":
				cur = append(cur, &star)
			case a != "" && strings.HasPrefix(product, a):
				cur = append(cur, &mine)
				sawMine = true
			}
		case "allow", "disallow":
			inAgents = false
			if v == "" {
				continue
			}
			for _, g := range cur {
				g.rules = append(g.rules, robotRule{k == "allow", v})
			}
		case "crawl-delay":
			inAgents = false
			if d, err := time.ParseDuration(v + "s"); err == nil {
				for _, g := range cur {
					g.delay = d
				}
			}
		default:
			inAgents = false
		}
	}
	g := star
	if sawMine {
		g = mine
	}
	if g.delay > time.Minute {
		g.delay = time.Minute
	}
	return robots{rules: g.rules, delay: g.delay}
}

// allowed applies the longest matching rule; allow wins a tie.
func (r robots) allowed(path string) bool {
	if r.deny {
		return false
	}
	best, ok := -1, true
	for _, x := range r.rules {
		if !robotMatch(x.path, path) {
			continue
		}
		if n := len(x.path); n > best || (n == best && x.allow) {
			best, ok = n, x.allow
		}
	}
	return ok
}

func robotMatch(pat, path string) bool {
	end := strings.HasSuffix(pat, "$")
	pat = strings.TrimSuffix(pat, "$")
	parts := strings.Split(pat, "*")
	if !strings.HasPrefix(path, parts[0]) {
		return false
	}
	pos := len(parts[0])
	for i, p := range parts[1:] {
		if end && i == len(parts)-2 {
			return len(path)-pos >= len(p) && strings.HasSuffix(path[pos:], p)
		}
		j := strings.Index(path[pos:], p)
		if j < 0 {
			return false
		}
		pos += j + len(p)
	}
	return !end || pos == len(path)
}

// robotsFor returns cached rules for a host, refreshed daily.
func (c *Client) robotsFor(ctx context.Context, u *url.URL) robots {
	key := u.Scheme + "://" + u.Host
	c.mu.Lock()
	r, ok := c.robots[key]
	c.mu.Unlock()
	life := 24 * time.Hour
	if r.deny {
		life = 5 * time.Minute
	}
	if ok && time.Since(r.fetched) < life {
		return r
	}
	r = robots{}
	req, err := http.NewRequestWithContext(ctx, "GET", key+"/robots.txt", nil)
	if err != nil {
		return robots{deny: true}
	}
	req.Header.Set("User-Agent", c.ua)
	res, err := c.raw(u.Hostname()).RoundTrip(req)
	switch {
	case err != nil:
		if ctx.Err() != nil {
			return robots{deny: true}
		}
		r.deny = true
	default:
		b, _ := io.ReadAll(io.LimitReader(res.Body, 500<<10))
		res.Body.Close()
		switch {
		case res.StatusCode >= 500:
			r.deny = true
		case res.StatusCode == 200 && !strings.Contains(strings.ToLower(res.Header.Get("Content-Type")), "html"):
			r = parseRobots(string(b), "vidhikosh")
		}
	}
	r.fetched = time.Now()
	c.mu.Lock()
	c.robots[key] = r
	c.mu.Unlock()
	return r
}
