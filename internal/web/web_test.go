package web

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"mime/multipart"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/vimarsh244/vidhikosh/internal/app"
	"github.com/vimarsh244/vidhikosh/internal/auth"
	"github.com/vimarsh244/vidhikosh/internal/config"
	"github.com/vimarsh244/vidhikosh/internal/library"
	"github.com/vimarsh244/vidhikosh/internal/notices"
	"github.com/vimarsh244/vidhikosh/internal/replica"
	"github.com/vimarsh244/vidhikosh/internal/secret"
)

type site struct {
	t   *testing.T
	a   *app.App
	s   *Server
	srv *httptest.Server
	c   *http.Client
}

func newSite(t *testing.T) *site {
	t.Helper()
	var h http.Handler
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { h.ServeHTTP(w, r) }))
	t.Cleanup(srv.Close)
	cfg := config.Config{BaseURL: srv.URL, SecretKey: strings.Repeat("k", 40), CacheDir: t.TempDir(), StorageDriver: "local", OCRWorkers: 1, FetchUserAgent: "test", AdminUsername: "admin", AdminPassword: "break-glass-password"}
	a, err := app.New(cfg, "test", slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	s, hh, err := build(a)
	if err != nil {
		t.Fatal(err)
	}
	h = hh
	if err := a.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { a.Stop(context.Background()) })
	x := &site{t: t, a: a, s: s, srv: srv}
	x.c = x.browser()
	return x
}

// browser keeps cookies and does not follow redirects by itself.
func (x *site) browser() *http.Client {
	j, _ := cookiejar.New(nil)
	return &http.Client{Jar: j, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

func (x *site) get(u string) (*http.Response, string) {
	x.t.Helper()
	if strings.HasPrefix(u, "/") {
		u = x.srv.URL + u
	}
	r, err := x.c.Get(u)
	if err != nil {
		x.t.Fatal(err)
	}
	defer r.Body.Close()
	b, _ := io.ReadAll(r.Body)
	return r, string(b)
}

func (x *site) post(u string, v url.Values) (*http.Response, string) {
	x.t.Helper()
	if strings.HasPrefix(u, "/") {
		u = x.srv.URL + u
	}
	r, err := x.c.PostForm(u, v)
	if err != nil {
		x.t.Fatal(err)
	}
	defer r.Body.Close()
	b, _ := io.ReadAll(r.Body)
	return r, string(b)
}

// user makes an account and signs the browser in.
func (x *site) user(email, role string) int64 {
	x.t.Helper()
	ctx := context.Background()
	if err := x.a.DB.Exec(ctx, `INSERT INTO users(email,name,role,feed_token,created_at) VALUES(?,?,?,?,1)`, email, email, role, secret.Token(8)); err != nil {
		x.t.Fatal(err)
	}
	var id int64
	x.a.DB.Read().QueryRow(`SELECT id FROM users WHERE email=?`, email).Scan(&id)
	w := httptest.NewRecorder()
	if err := x.s.Auth.Login(ctx, w, httptest.NewRequest("GET", "/", nil), id); err != nil {
		x.t.Fatal(err)
	}
	u, _ := url.Parse(x.srv.URL)
	x.c.Jar.SetCookies(u, w.Result().Cookies())
	return id
}

// mailcow is a stand-in sign-in provider.
type mailcow struct {
	srv     *httptest.Server
	email   string
	active  any
	codes   map[string]string
	lastURL *url.URL
}

func newMailcow(t *testing.T) *mailcow {
	m := &mailcow{email: "asha@firm.example", active: 1, codes: map[string]string{}}
	mux := http.NewServeMux()
	mux.HandleFunc("/oauth/authorize", func(w http.ResponseWriter, r *http.Request) {
		m.lastURL = r.URL
		q := r.URL.Query()
		if q.Get("scope") != "profile" {
			http.Error(w, "bad scope", 400)
			return
		}
		m.codes["code1"] = q.Get("redirect_uri")
		http.Redirect(w, r, q.Get("redirect_uri")+"?code=code1&state="+url.QueryEscape(q.Get("state")), 302)
	})
	mux.HandleFunc("/oauth/token", func(w http.ResponseWriter, r *http.Request) {
		r.ParseForm()
		if r.Form.Get("code") != "code1" {
			http.Error(w, "bad", 400)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"access_token":"at","token_type":"Bearer"}`)
	})
	mux.HandleFunc("/oauth/profile", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer at" {
			http.Error(w, "no", 401)
			return
		}
		json.NewEncoder(w).Encode(map[string]any{"email": m.email, "username": m.email, "full_name": "Asha", "active": m.active})
	})
	m.srv = httptest.NewServer(mux)
	t.Cleanup(m.srv.Close)
	return m
}

func (x *site) provider(m *mailcow, domains string) int64 {
	x.t.Helper()
	id, err := x.s.Auth.SaveProvider(context.Background(), auth.Provider{Type: "mailcow", Name: "Mail", ClientID: "cid", Config: map[string]string{"host": "mail.example.com", "base": m.srv.URL}, Domains: domains, Role: "editor", Enabled: true}, "shh")
	if err != nil {
		x.t.Fatal(err)
	}
	return id
}

// signIn walks the provider flow and returns where it ended.
func (x *site) signIn(id int64) string {
	x.t.Helper()
	r, _ := x.get(fmt.Sprintf("/auth/%d/start?next=/laws", id))
	r, _ = x.get(r.Header.Get("Location")) // provider
	r, _ = x.get(r.Header.Get("Location")) // callback
	return r.Header.Get("Location")
}

func TestMailcowSignIn(t *testing.T) {
	x := newSite(t)
	m := newMailcow(t)
	id := x.provider(m, "firm.example")
	if to := x.signIn(id); to != "/laws" {
		t.Fatalf("went to %q", to)
	}
	_, body := x.get("/account")
	if !strings.Contains(body, "asha@firm.example") {
		t.Fatal("not signed in")
	}
	var role string
	x.a.DB.Read().QueryRow(`SELECT role FROM users WHERE email='asha@firm.example'`).Scan(&role)
	if role != "editor" {
		t.Fatalf("role %q", role)
	}
	// An inactive mailbox and an outside domain are refused.
	x.c = x.browser()
	m.active = 0
	if to := x.signIn(id); to != "/login" {
		t.Fatalf("inactive mailbox got to %q", to)
	}
	m.active, m.email = 1, "eve@evil.example"
	if to := x.signIn(id); to != "/login" {
		t.Fatalf("stranger got to %q", to)
	}
	// Disabling the account ends its sessions' power at once.
	m.email = "asha@firm.example"
	x.signIn(id)
	x.a.DB.Exec(context.Background(), `UPDATE users SET disabled=1`)
	if r, _ := x.get("/account"); r.StatusCode != 303 {
		t.Fatalf("disabled account got %d", r.StatusCode)
	}
}

func TestSignInState(t *testing.T) {
	x := newSite(t)
	m := newMailcow(t)
	id := x.provider(m, "firm.example")
	r, _ := x.get(fmt.Sprintf("/auth/%d/start", id))
	to, _ := url.Parse(r.Header.Get("Location"))
	if to.Query().Get("state") == "" || to.Query().Get("code_challenge") == "" {
		t.Fatal("no state or PKCE")
	}
	// Someone else's callback: wrong state, and no flow cookie at all.
	if r, _ := x.get(fmt.Sprintf("/auth/%d/callback?code=code1&state=forged", id)); r.Header.Get("Location") != "/login" {
		t.Fatal("forged state accepted")
	}
	x.c = x.browser()
	if r, _ := x.get(fmt.Sprintf("/auth/%d/callback?code=code1&state=%s", id, to.Query().Get("state"))); r.Header.Get("Location") != "/login" {
		t.Fatal("callback without a flow accepted")
	}
	// Open redirects.
	for _, n := range []string{"//evil.example", "https://evil.example", "/\\evil.example"} {
		if auth.SafeNext(n) != "/" {
			t.Fatalf("%q allowed", n)
		}
	}
}

func TestSameEmailDoesNotTakeOverAccount(t *testing.T) {
	x := newSite(t)
	a, b := newMailcow(t), newMailcow(t)
	ida, idb := x.provider(a, "firm.example"), x.provider(b, "firm.example")
	x.signIn(ida)
	x.c = x.browser()
	if to := x.signIn(idb); to != "/login" {
		t.Fatalf("second provider with the same email got to %q", to)
	}
}

func TestBreakGlassAndRoles(t *testing.T) {
	x := newSite(t)
	if r, _ := x.get("/"); r.StatusCode != 303 {
		t.Fatalf("home without sign-in: %d", r.StatusCode)
	}
	for _, p := range []string{"/search?q=x", "/d/1", "/files/abc", "/api/suggest?q=a", "/sources", "/admin"} {
		if r, _ := x.get(p); r.StatusCode == 200 {
			t.Fatalf("%s open to strangers", p)
		}
	}
	if r, _ := x.post("/login", url.Values{"username": {"admin"}, "password": {"wrong"}}); strings.HasPrefix(r.Header.Get("Location"), "/admin") {
		t.Fatal("wrong password accepted")
	}
	if r, _ := x.post("/login", url.Values{"username": {"admin"}, "password": {"break-glass-password"}}); r.Header.Get("Location") != "/admin" {
		t.Fatal("right password refused")
	}
	if r, _ := x.get("/admin/system"); r.StatusCode != 200 {
		t.Fatalf("admin %d", r.StatusCode)
	}
	if err := x.a.DB.Exec(context.Background(), `INSERT INTO source_checks(key,name,url,ok,status,bytes,ms,detail,checked_at) VALUES('k','A site','https://a.example',1,200,2048,5,'works',1)`); err != nil {
		t.Fatal(err)
	}
	if r, b := x.get("/admin/check"); r.StatusCode != 200 || !strings.Contains(b, "2 KB") {
		t.Fatalf("source check %d", r.StatusCode)
	}
	x.c = x.browser()
	x.user("reader@x.example", "reader")
	for _, p := range []string{"/admin", "/admin/users", "/inbox", "/metrics"} {
		if r, _ := x.get(p); r.StatusCode != 403 {
			t.Fatalf("reader got %d on %s", r.StatusCode, p)
		}
	}
	// Cross-site posts are refused even with the cookie.
	req, _ := http.NewRequest("POST", x.srv.URL+"/account/feed", strings.NewReader(""))
	req.Header.Set("Origin", "https://evil.example")
	req.Header.Set("Sec-Fetch-Site", "cross-site")
	r, err := x.c.Do(req)
	if err != nil || r.StatusCode != 403 {
		t.Fatalf("cross-site post: %v %v", r.StatusCode, err)
	}
	// Guessing is limited.
	x.c = x.browser()
	last := ""
	for range 12 {
		x.post("/login", url.Values{"username": {"admin"}, "password": {"guess"}})
	}
	r2, _ := x.post("/login", url.Values{"username": {"admin"}, "password": {"break-glass-password"}})
	if last = r2.Header.Get("Location"); strings.HasPrefix(last, "/admin") {
		t.Fatal("no limit on guesses")
	}
}

// OAuth.

const callback = "https://client.example/cb"

func (x *site) registerClient(v map[string]any) (int, map[string]any) {
	x.t.Helper()
	b, _ := json.Marshal(v)
	r, err := http.Post(x.srv.URL+"/oauth/register", "application/json", strings.NewReader(string(b)))
	if err != nil {
		x.t.Fatal(err)
	}
	defer r.Body.Close()
	var out map[string]any
	json.NewDecoder(r.Body).Decode(&out)
	return r.StatusCode, out
}

func authURL(id, verifier string, kv ...string) string {
	q := url.Values{"response_type": {"code"}, "client_id": {id}, "redirect_uri": {callback}, "state": {"st"}, "code_challenge": {auth.S256(verifier)}, "code_challenge_method": {"S256"}}
	for i := 0; i+1 < len(kv); i += 2 {
		q.Set(kv[i], kv[i+1])
	}
	return "/oauth/authorize?" + q.Encode()
}

var reRequest = regexp.MustCompile(`name="request" value="([^"]+)"`)

// approve opens the consent page and presses Connect.
func (x *site) approve(u string, extra url.Values) url.Values {
	x.t.Helper()
	r, body := x.get(u)
	m := reRequest.FindStringSubmatch(body)
	if m == nil {
		x.t.Fatalf("no consent page: %d %s %s", r.StatusCode, r.Header.Get("Location"), body)
	}
	if csp := r.Header.Get("Content-Security-Policy"); !strings.Contains(csp, "form-action 'self' https://client.example;") && !strings.HasSuffix(csp, "form-action 'self' https://client.example") {
		x.t.Fatalf("consent page cannot return to the app: %s", csp)
	}
	v := url.Values{"request": {m[1]}, "decision": {"allow"}}
	for k, e := range extra {
		v[k] = e
	}
	r, _ = x.post("/oauth/authorize", v)
	to, err := url.Parse(r.Header.Get("Location"))
	if err != nil || !strings.HasPrefix(to.String(), callback) {
		x.t.Fatalf("returned to %q", r.Header.Get("Location"))
	}
	return to.Query()
}

func (x *site) token(v url.Values) (int, map[string]any) {
	x.t.Helper()
	r, err := http.PostForm(x.srv.URL+"/oauth/token", v)
	if err != nil {
		x.t.Fatal(err)
	}
	defer r.Body.Close()
	var out map[string]any
	json.NewDecoder(r.Body).Decode(&out)
	return r.StatusCode, out
}

func TestOAuthFlow(t *testing.T) {
	x := newSite(t)
	code, c := x.registerClient(map[string]any{"client_name": "Tester", "redirect_uris": []string{callback}, "token_endpoint_auth_method": "none"})
	if code != 201 {
		t.Fatalf("register %d %v", code, c)
	}
	id := c["client_id"].(string)
	ver := strings.Repeat("v", 50)
	// Signing in is needed first, and leads back.
	r, _ := x.get(authURL(id, ver))
	if !strings.HasPrefix(r.Header.Get("Location"), "/login?next=") {
		t.Fatalf("not sent to sign in: %s", r.Header.Get("Location"))
	}
	uid := x.user("asha@firm.example", "reader")
	q := x.approve(authURL(id, ver, "resource", x.srv.URL+"/mcp"), nil)
	if q.Get("state") != "st" || q.Get("iss") != x.srv.URL || q.Get("code") == "" {
		t.Fatalf("answer %v", q)
	}
	ex := url.Values{"grant_type": {"authorization_code"}, "code": {q.Get("code")}, "code_verifier": {ver}, "client_id": {id}, "redirect_uri": {callback}, "resource": {x.srv.URL + "/mcp"}}
	st, tok := x.token(ex)
	if st != 200 || tok["scope"] != "library:read" {
		t.Fatalf("token %d %v", st, tok)
	}
	g, err := x.s.OAuth.Verify(context.Background(), tok["access_token"].(string))
	if err != nil || g.User.ID != uid {
		t.Fatalf("verify %v", err)
	}
	// The refresh token is not an access token.
	if _, err := x.s.OAuth.Verify(context.Background(), tok["refresh_token"].(string)); err == nil {
		t.Fatal("refresh token used as access token")
	}
	// Rotation.
	st, t2 := x.token(url.Values{"grant_type": {"refresh_token"}, "refresh_token": {tok["refresh_token"].(string)}, "client_id": {id}})
	if st != 200 || t2["refresh_token"] == tok["refresh_token"] {
		t.Fatalf("refresh %d", st)
	}
	// Wider scope on refresh is refused.
	if st, e := x.token(url.Values{"grant_type": {"refresh_token"}, "refresh_token": {t2["refresh_token"].(string)}, "client_id": {id}, "scope": {"notes:read"}}); st != 400 || e["error"] != "invalid_scope" {
		t.Fatalf("scope widened: %d %v", st, e)
	}
	// Reuse of an old refresh token, after the retry window, ends everything.
	x.a.DB.Exec(context.Background(), `UPDATE oauth_tokens SET used_at=used_at-100 WHERE used_at IS NOT NULL`)
	if st, _ := x.token(url.Values{"grant_type": {"refresh_token"}, "refresh_token": {tok["refresh_token"].(string)}, "client_id": {id}}); st != 400 {
		t.Fatal("old refresh token accepted")
	}
	if _, err := x.s.OAuth.Verify(context.Background(), t2["access_token"].(string)); err == nil {
		t.Fatal("stolen family still works")
	}
	// A code used twice ends what it made.
	q = x.approve(authURL(id, ver), nil)
	ex.Set("code", q.Get("code"))
	st, t3 := x.token(ex)
	if st != 200 {
		t.Fatalf("second exchange %d %v", st, t3)
	}
	if st, _ := x.token(ex); st != 400 {
		t.Fatal("code reused")
	}
	if _, err := x.s.OAuth.Verify(context.Background(), t3["access_token"].(string)); err == nil {
		t.Fatal("token from a reused code still works")
	}
	// Disconnecting.
	q = x.approve(authURL(id, ver), nil)
	ex.Set("code", q.Get("code"))
	_, t4 := x.token(ex)
	if r, _ := x.post("/oauth/revoke", url.Values{"token": {t4["refresh_token"].(string)}, "client_id": {id}}); r.StatusCode != 200 {
		t.Fatal("revoke failed")
	}
	if _, err := x.s.OAuth.Verify(context.Background(), t4["access_token"].(string)); err == nil {
		t.Fatal("revoked token works")
	}
}

func TestOAuthAttacks(t *testing.T) {
	x := newSite(t)
	_, c := x.registerClient(map[string]any{"client_name": "A", "redirect_uris": []string{callback}, "token_endpoint_auth_method": "none"})
	id := c["client_id"].(string)
	_, other := x.registerClient(map[string]any{"client_name": "B", "redirect_uris": []string{callback}, "token_endpoint_auth_method": "none"})
	x.user("asha@firm.example", "reader")
	ver := strings.Repeat("v", 50)

	// A wrong return address is never redirected to.
	for _, ru := range []string{"https://evil.example/cb", callback + "/x", callback + "?a=b", "https://client.example.evil.example/cb", "https://user@client.example/cb", callback + "#f", "HTTPS://client.example/cb"} {
		if r, _ := x.get(authURL(id, ver, "redirect_uri", ru)); r.StatusCode != 400 {
			t.Fatalf("%s: %d to %s", ru, r.StatusCode, r.Header.Get("Location"))
		}
	}
	if r, _ := x.get(authURL("nobody", ver)); r.StatusCode != 400 {
		t.Fatal("unknown client accepted")
	}
	// Errors that go back to the app carry the issuer.
	for _, kv := range [][]string{{"code_challenge_method", "plain"}, {"code_challenge", "short"}, {"response_type", "token"}, {"resource", "https://other.example/mcp"}} {
		r, _ := x.get(authURL(id, ver, kv...))
		to, _ := url.Parse(r.Header.Get("Location"))
		if to == nil || to.Query().Get("error") == "" || to.Query().Get("iss") != x.srv.URL || to.Query().Get("state") != "st" {
			t.Fatalf("%v: %s", kv, r.Header.Get("Location"))
		}
	}
	exchange := func(mod func(url.Values)) int {
		q := x.approve(authURL(id, ver), nil)
		v := url.Values{"grant_type": {"authorization_code"}, "code": {q.Get("code")}, "code_verifier": {ver}, "client_id": {id}, "redirect_uri": {callback}}
		mod(v)
		st, _ := x.token(v)
		return st
	}
	if st := exchange(func(v url.Values) {}); st != 200 {
		t.Fatalf("control case: %d", st)
	}
	for name, mod := range map[string]func(url.Values){
		"wrong verifier": func(v url.Values) { v.Set("code_verifier", strings.Repeat("x", 50)) },
		"no verifier":    func(v url.Values) { v.Del("code_verifier") },
		"other client":   func(v url.Values) { v.Set("client_id", other["client_id"].(string)) },
		"other redirect": func(v url.Values) { v.Set("redirect_uri", "https://evil.example/cb") },
		"other resource": func(v url.Values) { v.Set("resource", "https://other.example/mcp") },
	} {
		if st := exchange(mod); st != 400 {
			t.Fatalf("%s: %d", name, st)
		}
	}
	// A consent form made for one person cannot be pressed by another.
	_, body := x.get(authURL(id, ver))
	req := reRequest.FindStringSubmatch(body)[1]
	x.c = x.browser()
	x.user("eve@evil.example", "reader")
	if r, _ := x.post("/oauth/authorize", url.Values{"request": {req}, "decision": {"allow"}}); r.StatusCode != 400 {
		t.Fatalf("someone else's consent: %d", r.StatusCode)
	}
	// Bad registrations.
	for _, ru := range []string{"javascript:alert(1)", "http://evil.example/cb", "data:text/html,x", "https://a.example/#x", "/relative", "file:///etc/passwd", "evil:cb"} {
		if st, _ := x.registerClient(map[string]any{"client_name": "x", "redirect_uris": []string{ru}}); st != 400 {
			t.Fatalf("%s registered", ru)
		}
	}
	// A confidential client needs its secret.
	_, conf := x.registerClient(map[string]any{"client_name": "C", "redirect_uris": []string{callback}, "token_endpoint_auth_method": "client_secret_post"})
	if st, e := x.token(url.Values{"grant_type": {"authorization_code"}, "client_id": {conf["client_id"].(string)}, "client_secret": {"wrong"}}); st != 401 || e["error"] != "invalid_client" {
		t.Fatalf("wrong secret: %d %v", st, e)
	}
}

func TestLoopbackPort(t *testing.T) {
	x := newSite(t)
	_, c := x.registerClient(map[string]any{"client_name": "CLI", "redirect_uris": []string{"http://127.0.0.1:1234/cb"}, "token_endpoint_auth_method": "none"})
	x.user("asha@firm.example", "reader")
	if r, _ := x.get(authURL(c["client_id"].(string), strings.Repeat("v", 50), "redirect_uri", "http://127.0.0.1:60001/cb")); r.StatusCode != 200 {
		t.Fatalf("another loopback port refused: %d", r.StatusCode)
	}
	if r, _ := x.get(authURL(c["client_id"].(string), strings.Repeat("v", 50), "redirect_uri", "http://127.0.0.1:60001/other")); r.StatusCode != 400 {
		t.Fatal("another loopback path accepted")
	}
}

func TestClientMetadataDocument(t *testing.T) {
	x := newSite(t)
	x.user("asha@firm.example", "reader")
	id := "https://app.example/client.json"
	doc := map[string]any{"client_id": id, "client_name": "App", "redirect_uris": []string{callback}, "token_endpoint_auth_method": "none"}
	var fetched int
	x.s.OAuth.HTTP = &http.Client{Transport: rt(func(r *http.Request) (*http.Response, error) {
		fetched++
		b, _ := json.Marshal(doc)
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}, "Cache-Control": {"max-age=600"}}, Body: io.NopCloser(strings.NewReader(string(b))), Request: r}, nil
	})}
	ver := strings.Repeat("v", 50)
	q := x.approve(authURL(id, ver), nil)
	st, tok := x.token(url.Values{"grant_type": {"authorization_code"}, "code": {q.Get("code")}, "code_verifier": {ver}, "client_id": {id}})
	if st != 200 {
		t.Fatalf("%d %v", st, tok)
	}
	if fetched != 1 {
		t.Fatalf("document fetched %d times", fetched)
	}
	// Turned off by an administrator.
	x.a.DB.Exec(context.Background(), `UPDATE oauth_clients SET disabled=1`)
	if _, err := x.s.OAuth.Verify(context.Background(), tok["access_token"].(string)); err == nil {
		t.Fatal("disabled app still works")
	}
	if r, _ := x.get(authURL(id, ver)); r.StatusCode != 400 {
		t.Fatal("disabled app can ask again")
	}
	// A document that names another client.
	doc["client_id"] = "https://app.example/other.json"
	if r, _ := x.get(authURL("https://app.example/spoof.json", ver)); r.StatusCode != 400 {
		t.Fatal("spoofed document accepted")
	}
	// Addresses that must never be fetched.
	fetched = 0
	for _, bad := range []string{"http://app.example/c.json", "https://127.0.0.1/c.json", "https://localhost/c.json", "https://app.example/", "https://app.example/../c.json", "https://u:p@app.example/c.json", "https://app.example:8443/c.json", "https://intranet/c.json", "https://[::1]/c.json"} {
		if r, _ := x.get(authURL(bad, ver)); r.StatusCode != 400 {
			t.Fatalf("%s accepted", bad)
		}
	}
	if fetched != 0 {
		t.Fatalf("%d forbidden addresses were fetched", fetched)
	}
}

type rt func(*http.Request) (*http.Response, error)

func (f rt) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestMetadataServerRefusesPrivateAddresses(t *testing.T) {
	x := newSite(t)
	// A public-looking name that resolves to this machine.
	r, err := x.s.OAuth.HTTP.Get("http://localhost" + x.srv.URL[strings.LastIndex(x.srv.URL, ":"):] + "/healthz")
	if err == nil {
		r.Body.Close()
		t.Fatal("the metadata client reached a private address")
	}
}

// MCP.

func (x *site) addDocument(title, body string) int64 {
	x.t.Helper()
	ctx := context.Background()
	id, err := x.a.Lib.AddUpload(ctx, library.Upload{Title: title, Kind: "circular", Law: "gst", IssuedOn: "2026-11-20", OfficialURL: "https://example.gov.in/c.html", Mime: "text/html", Body: []byte("<!doctype html><html><body><p>" + body + "</p></body></html>")})
	if err != nil {
		x.t.Fatal(err)
	}
	for end := time.Now().Add(20 * time.Second); time.Now().Before(end); time.Sleep(100 * time.Millisecond) {
		var n int
		x.a.DB.Read().QueryRow(`SELECT count(*) FROM jobs WHERE state IN ('queued','running')`).Scan(&n)
		if n == 0 && x.a.Index.Status(ctx).Docs > 0 && x.a.Index.Status(ctx).Pages > 0 {
			return id
		}
	}
	x.t.Fatal("the document was not processed")
	return 0
}

// Every filter, order and page link must keep the search it was made from.
func TestSearchLinks(t *testing.T) {
	x := newSite(t)
	x.user("asha@firm.example", "reader")
	x.addDocument("Clarification on refund", "This circular clarifies the refund of input tax credit.")
	_, body := x.get("/search?q=refund&sort=newest")
	for _, want := range []string{`<input type="hidden" name="q" value="refund">`, `<select name="law"`, `<option value="gst" >GST (1)</option>`, `<option value="newest" selected>`} {
		if !strings.Contains(body, want) {
			t.Errorf("the filters lack %s", want)
		}
	}
	if _, body = x.get("/search?law=gst&q=refund"); !strings.Contains(body, "Clarification on refund") || !strings.Contains(body, `<option value="gst" selected>`) {
		t.Error("the filtered search lost the document or the filter")
	}
}

// Save and notes answer the page's script with one part, and a plain form with
// the document it came from.
func TestParts(t *testing.T) {
	x := newSite(t)
	x.user("asha@firm.example", "reader")
	id := x.addDocument("Clarification on refund", "This circular clarifies the refund of input tax credit.")
	post := func(path, form string, part bool) (int, string, string) {
		r, _ := http.NewRequest("POST", x.srv.URL+path, strings.NewReader(form))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		if part {
			r.Header.Set("X-Part", "1")
		}
		res, err := x.c.Do(r)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		b, _ := io.ReadAll(res.Body)
		if to := res.Header.Get("Location"); to != "" {
			_, page := x.get(to)
			return res.StatusCode, page, to
		}
		return res.StatusCode, string(b), path
	}
	doc := fmt.Sprintf("/d/%d", id)
	if code, body, _ := post(doc+"/bookmark", "", true); code != 200 || strings.Contains(body, "<html") || !strings.Contains(body, ">Saved<") {
		t.Errorf("saving gave %d %q", code, body)
	}
	if _, body, at := post(doc+"/bookmark", "", false); !strings.HasPrefix(at, doc) || !strings.Contains(body, "<html") || !strings.Contains(body, ">Save<") {
		t.Errorf("a plain save ended at %s", at)
	}
	if code, body, _ := post(doc+"/notes", "body=Check+the+rate&page=1", true); code != 200 || strings.Contains(body, "<html") || !strings.Contains(body, "Check the rate") {
		t.Errorf("a note gave %d %q", code, body)
	}
	if _, body, at := post(doc+"/notes", "body=Second+note", false); !strings.HasPrefix(at, doc) || !strings.Contains(body, "Second note") || !strings.Contains(body, "Check the rate") {
		t.Errorf("a plain note ended at %s", at)
	}
}

type bearer struct{ tok string }

func (b bearer) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+b.tok)
	return http.DefaultTransport.RoundTrip(r)
}

func TestMCP(t *testing.T) {
	x := newSite(t)
	uid := x.user("asha@firm.example", "reader")
	doc := x.addDocument("Clarification on refund of unutilised input tax credit", "This circular clarifies the refund of unutilised input tax credit under section 54 of the Central Goods and Services Tax Act, 2017 for exporters of widgets.")
	ctx := context.Background()
	x.a.DB.Exec(ctx, `INSERT INTO notes(user_id,document_id,page,quote,body,created_at,updated_at) VALUES(?,?,1,'quoted','my private thought',1,1)`, uid, doc)
	x.a.DB.Exec(ctx, `INSERT INTO users(email,name,role,created_at) VALUES('other@x.example','o','reader',1)`)
	x.a.DB.Exec(ctx, `INSERT INTO notes(user_id,document_id,page,quote,body,created_at,updated_at) VALUES(?,?,1,'q','not yours',1,1)`, uid+1, doc)
	mk := func(scope string) string {
		tok := "vkp_" + secret.Token(20)
		x.a.DB.Exec(ctx, `INSERT INTO api_tokens(user_id,name,token_hash,scope,created_at) VALUES(?,?,?,?,1)`, uid, "t", secret.Hash(tok), scope)
		return tok
	}
	connect := func(tok string) (*mcp.ClientSession, error) {
		c := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil)
		return c.Connect(ctx, &mcp.StreamableClientTransport{Endpoint: x.srv.URL + "/mcp", HTTPClient: &http.Client{Transport: bearer{tok}}, MaxRetries: -1}, nil)
	}
	if _, err := connect("vka_made-up"); err == nil {
		t.Fatal("a made-up token connected")
	}
	ses, err := connect(mk("library:read"))
	if err != nil {
		t.Fatal(err)
	}
	defer ses.Close()
	tools, err := ses.ListTools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	names := map[string]bool{}
	for _, tl := range tools.Tools {
		names[tl.Name] = true
		if tl.Annotations == nil || !tl.Annotations.ReadOnlyHint || tl.OutputSchema == nil {
			t.Errorf("%s: no read-only hint or output schema", tl.Name)
		}
	}
	for _, n := range []string{"search", "fetch", "search_documents", "get_pages", "find_by_reference", "related_documents", "list_changes", "due_dates", "hsn_lookup", "list_sources"} {
		if !names[n] {
			t.Errorf("no tool %s", n)
		}
	}
	call := func(s *mcp.ClientSession, name string, args map[string]any) (map[string]any, bool) {
		t.Helper()
		r, err := s.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		b, _ := json.Marshal(r.StructuredContent)
		var m map[string]any
		json.Unmarshal(b, &m)
		return m, r.IsError
	}
	m, _ := call(ses, "search", map[string]any{"query": "refund input tax credit widgets"})
	res := m["results"].([]any)
	if len(res) != 1 || res[0].(map[string]any)["id"] != fmt.Sprint(doc) {
		t.Fatalf("search: %v", m)
	}
	m, _ = call(ses, "fetch", map[string]any{"id": fmt.Sprint(doc)})
	if !strings.Contains(m["text"].(string), "widgets") || m["metadata"].(map[string]any)["official_url"] != "https://example.gov.in/c.html" {
		t.Fatalf("fetch: %v", m)
	}
	m, _ = call(ses, "get_pages", map[string]any{"id": fmt.Sprint(doc), "pages": "1"})
	if p := m["pages"].([]any); len(p) != 1 || p[0].(map[string]any)["page"] != 1.0 {
		t.Fatalf("pages: %v", m)
	}
	m, _ = call(ses, "search_documents", map[string]any{"query": "refund", "law": "gst", "section": "54", "from": "2026-01-01"})
	if len(m["results"].([]any)) != 1 {
		t.Fatalf("search_documents: %v", m)
	}
	m, _ = call(ses, "search_documents", map[string]any{"query": "refund", "law": "customs"})
	if len(m["results"].([]any)) != 0 {
		t.Fatalf("law filter ignored: %v", m)
	}
	for name, args := range map[string]map[string]any{"related_documents": {"id": fmt.Sprint(doc)}, "list_changes": {"since": "2026-11-01"}, "due_dates": {}, "hsn_lookup": {"query": "cotton"}, "list_sources": {}, "find_by_reference": {"reference": "section 54"}} {
		if _, bad := call(ses, name, args); bad {
			t.Errorf("%s failed", name)
		}
	}
	for name, args := range map[string]map[string]any{"fetch": {"id": "99999"}, "get_pages": {"id": "x"}, "list_changes": {"since": "yesterday"}} {
		if _, bad := call(ses, name, args); !bad {
			t.Errorf("%s accepted %v", name, args)
		}
	}
	// Notes need their own scope, and are only one's own.
	if _, err := ses.CallTool(ctx, &mcp.CallToolParams{Name: "my_notes"}); err == nil {
		t.Fatal("notes were read without the scope")
	}
	s2, err := connect(mk("library:read notes:read"))
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()
	m, _ = call(s2, "my_notes", nil)
	b, _ := json.Marshal(m)
	if !strings.Contains(string(b), "my private thought") || strings.Contains(string(b), "not yours") {
		t.Fatalf("notes: %s", b)
	}
	// A hidden document cannot be read.
	x.a.Lib.SetHidden(ctx, doc, true)
	if _, bad := call(ses, "fetch", map[string]any{"id": fmt.Sprint(doc)}); !bad {
		t.Fatal("hidden document was read")
	}
}

func TestNoticesNeedSecondFactor(t *testing.T) {
	x := newSite(t)
	x.user("asha@firm.example", "reader")
	if r, _ := x.get("/notices"); r.StatusCode != 404 {
		t.Fatalf("module is off but answers %d", r.StatusCode)
	}
	// Turn it on, as NOTICES_ENABLED would.
	cfg := x.a.Cfg
	n, err := notices.New(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)), func() replica.SyncSettings { return replica.SyncSettings{Interval: time.Minute} }, func(error) {}, func(ctx context.Context) { <-ctx.Done() })
	if err != nil {
		t.Fatal(err)
	}
	if err := n.Replica.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	x.a.Notices = n
	if err := x.a.Settings.Set(context.Background(), map[string]string{"notices.enabled": "true"}); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"/notices", "/notices/clients", "/notices/n/1", "/notices/f/1"} {
		if r, _ := x.get(p); r.StatusCode != 303 || !strings.HasPrefix(r.Header.Get("Location"), "/notices/verify") {
			t.Fatalf("%s: %d %s", p, r.StatusCode, r.Header.Get("Location"))
		}
	}
	_, body := x.get("/notices/verify?next=/notices/clients")
	key := regexp.MustCompile(`<p class="mono key">((?:<span>[A-Z2-7]{4}</span>){8})</p>`).FindStringSubmatch(body)
	if key == nil || !strings.Contains(body, `src="data:image/png;base64,`) {
		t.Fatal("no key or QR code to set up")
	}
	if r, _ := x.post("/notices/verify", url.Values{"code": {"123456"}}); r.StatusCode != 303 || !strings.Contains(r.Header.Get("Location"), "verify") {
		t.Fatal("wrong code let in")
	}
	r, body := x.post("/notices/verify", url.Values{"code": {notices.CodeNow(regexp.MustCompile(`</?span>`).ReplaceAllString(key[1], ""))}, "next": {"/notices/clients"}})
	if r.StatusCode != 200 || !strings.Contains(body, "Recovery codes") {
		t.Fatalf("right code: %d", r.StatusCode)
	}
	r, _ = x.post("/notices/clients/0", url.Values{"name": {"Zephyr Ltd"}, "gstin": {"24AABCU9603R1ZX"}})
	to := r.Header.Get("Location")
	if _, body = x.get(to); !strings.Contains(body, "Zephyr Ltd") || !strings.Contains(body, "no consent recorded") {
		t.Fatalf("client page: %s", to)
	}
	// Upload a notice through the form.
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	mw.WriteField("title", "Scrutiny")
	mw.Close()
	if r, err = x.c.Post(x.srv.URL+to+"/add", mw.FormDataContentType(), &buf); err != nil || r.StatusCode != 303 {
		t.Fatalf("%v %v", r, err)
	}
	npage := r.Header.Get("Location")
	if _, body = x.get(npage); !strings.Contains(body, "Scrutiny") {
		t.Fatal("notice page")
	}
	x.post(npage, url.Values{"title": {"Scrutiny"}, "kind": {"asmt-10"}, "law": {"gst"}, "sections": {"61, 16(2)@cgst-act"}, "due": {"2026-12-30"}, "status": {"open"}})
	if _, body = x.get(npage); !strings.Contains(body, `href="/acts/cgst-act/61"`) || !strings.Contains(body, `href="/acts/cgst-act/16"`) {
		t.Fatal("no links to the law")
	}
	// Another signed-in person, with their own second step, sees none of it.
	first := x.c
	x.c = x.browser()
	x.user("ravi@firm.example", "admin")
	_, body = x.get("/notices/verify")
	key = regexp.MustCompile(`<p class="mono key">((?:<span>[A-Z2-7]{4}</span>){8})</p>`).FindStringSubmatch(body)
	x.post("/notices/verify", url.Values{"code": {notices.CodeNow(regexp.MustCompile(`</?span>`).ReplaceAllString(key[1], ""))}})
	for _, p := range []string{to, npage} {
		if r, body := x.get(p); r.StatusCode != 404 || strings.Contains(body, "Zephyr") {
			t.Fatalf("%s: %d for someone without access", p, r.StatusCode)
		}
	}
	// Public mode turns the module off.
	x.c = first
	x.a.Settings.Set(context.Background(), map[string]string{"site.public": "true"})
	if r, _ := x.get("/notices"); r.StatusCode != 404 {
		t.Fatal("notices on a public instance")
	}
}
