package web

import (
	"strings"
	"testing"
	"time"

	"github.com/vimarsh244/vidhikosh/internal/replica"
)

func TestWhyReadOnly(t *testing.T) {
	now := time.Now()
	follower := func(holder string, d time.Duration) replica.Status {
		return replica.Status{Role: replica.Follower, Owner: "me", Holder: replica.Lease{Owner: holder}, Since: now.Add(-d)}
	}
	for _, c := range []struct {
		name  string
		st    replica.Status
		admin bool
		want  string
	}{
		{"an update", follower("other", time.Minute), true, "being updated"},
		{"a slow takeover", follower("me", time.Hour), true, "being updated"},
		{"a second copy", follower("other", time.Hour), true, "another copy of the app, other,"},
		{"a second copy, to a reader", follower("other", time.Hour), false, "Changes are off for now"},
		{"no bucket in reach", replica.Status{Role: replica.Writer}, true, "storage cannot be reached"},
	} {
		if got := whyReadOnly(c.st, c.admin, now); !strings.Contains(got, c.want) {
			t.Errorf("%s: %q", c.name, got)
		}
	}
}

func TestBar(t *testing.T) {
	x := newSite(t)
	bar := func() string {
		_, body := x.get("/laws")
		_, body, _ = strings.Cut(body, `<nav id="bar"`)
		body, _, _ = strings.Cut(body, "</nav>")
		return body
	}
	for _, c := range []struct {
		role    string
		has, no []string
	}{
		{"viewer", []string{"/laws", "/hsn", "/compare", "/saved", "/sources", "/index", "/account"}, []string{"/inbox", "/admin", "/logout"}},
		{"editor", []string{"/inbox", "/account"}, []string{"/admin"}},
		{"admin", []string{"/inbox", "/admin", "/account"}, []string{"/logout"}},
	} {
		x.c = x.browser()
		x.user(c.role+"@firm.example", c.role)
		b := bar()
		for _, u := range c.has {
			if !strings.Contains(b, `"`+u+`"`) {
				t.Errorf("%s: no %s", c.role, u)
			}
		}
		for _, u := range c.no {
			if strings.Contains(b, `"`+u+`"`) {
				t.Errorf("%s: has %s", c.role, u)
			}
		}
	}
}
