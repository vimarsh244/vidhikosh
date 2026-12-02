// Package oauth is the authorization server for MCP clients: authorization
// code with PKCE, resource indicators, issuer identification, and three ways
// to register a client. Tokens are opaque and only their digests are stored.
package oauth

import (
	"context"
	"crypto/subtle"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"path"
	"sort"
	"strings"
	"time"

	"github.com/vimarsh244/vidhikosh/internal/auth"
	"github.com/vimarsh244/vidhikosh/internal/db"
	"github.com/vimarsh244/vidhikosh/internal/httpx"
	"github.com/vimarsh244/vidhikosh/internal/secret"
	"github.com/vimarsh244/vidhikosh/internal/settings"
)

// Scopes a client may ask for.
var Scopes = map[string]string{
	"library:read": "Search and read the document library",
	"notes:read":   "Read your own notes, highlights and saved documents",
}

const (
	codeLife    = time.Minute
	accessLife  = time.Hour
	refreshLife = 60 * 24 * time.Hour
	// A client that never saw our reply may repeat a refresh this soon.
	refreshGrace = 30 * time.Second
)

// Server is the authorization server.
type Server struct {
	DB       *db.DB
	Auth     *auth.Auth
	Settings *settings.Settings
	Issuer   string // BASE_URL
	Box      *secret.Box
	// User returns who is signed in.
	User func(*http.Request) *auth.User
	// Consent shows the approval page.
	Consent func(w http.ResponseWriter, r *http.Request, c ConsentPage)
	// Problem shows an error that must not be sent to the client.
	Problem func(w http.ResponseWriter, r *http.Request, msg string)
	// HTTP fetches client metadata documents. Tests replace it.
	HTTP *http.Client

	cache cimdCache
}

// ConsentPage is what the person approves.
type ConsentPage struct {
	Client    string
	ClientURI template.URL
	Host      string // where the code goes
	Local     bool   // an app on this computer
	Verified  bool   // the client's identity is its own web address
	Scopes    []string
	Request   string
	Email     string
	FormHost  string
}

// Resource is the MCP endpoint, the only audience tokens are issued for.
func (s *Server) Resource() string { return s.Issuer + "/mcp" }

// MetadataURL is the protected resource metadata address.
func (s *Server) MetadataURL() string { return s.Issuer + "/.well-known/oauth-protected-resource/mcp" }

// Routes adds the endpoints.
func (s *Server) Routes(m *http.ServeMux) {
	s.HTTP = cimdClient(s.HTTP)
	for _, p := range []string{"/.well-known/oauth-protected-resource", "/.well-known/oauth-protected-resource/mcp"} {
		m.HandleFunc("GET "+p, s.cors(s.protectedResource))
		m.HandleFunc("OPTIONS "+p, s.cors(nil))
	}
	for _, p := range []string{"/.well-known/oauth-authorization-server", "/.well-known/oauth-authorization-server/mcp"} {
		m.HandleFunc("GET "+p, s.cors(s.metadata))
		m.HandleFunc("OPTIONS "+p, s.cors(nil))
	}
	m.HandleFunc("GET /oauth/authorize", s.authorize)
	m.HandleFunc("POST /oauth/authorize", s.decide)
	m.HandleFunc("POST /oauth/token", s.cors(s.token))
	m.HandleFunc("OPTIONS /oauth/token", s.cors(nil))
	m.HandleFunc("POST /oauth/register", s.cors(s.register))
	m.HandleFunc("OPTIONS /oauth/register", s.cors(nil))
	m.HandleFunc("POST /oauth/revoke", s.cors(s.revoke))
	m.HandleFunc("OPTIONS /oauth/revoke", s.cors(nil))
}

// cors lets browser-based clients use endpoints that never look at cookies.
func (s *Server) cors(f http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Access-Control-Allow-Origin", "*")
		h.Set("Access-Control-Allow-Headers", "Authorization, Content-Type, MCP-Protocol-Version")
		h.Set("Access-Control-Allow-Methods", "GET, POST, OPTIONS")
		h.Set("Access-Control-Expose-Headers", "WWW-Authenticate")
		if f == nil {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if !s.Settings.Bool("mcp.enabled") {
			http.Error(w, "the MCP server is turned off", http.StatusNotFound)
			return
		}
		f(w, r)
	}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Pragma", "no-cache")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

func scopeNames() []string {
	out := make([]string, 0, len(Scopes))
	for k := range Scopes {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func (s *Server) protectedResource(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, 200, map[string]any{
		"resource": s.Resource(), "authorization_servers": []string{s.Issuer}, "bearer_methods_supported": []string{"header"},
		// The least a client needs; notes are asked for separately.
		"scopes_supported": []string{"library:read"}, "resource_name": s.Settings.Get("site.name"),
	})
}

func (s *Server) metadata(w http.ResponseWriter, r *http.Request) {
	m := map[string]any{
		"issuer":                                         s.Issuer,
		"authorization_endpoint":                         s.Issuer + "/oauth/authorize",
		"token_endpoint":                                 s.Issuer + "/oauth/token",
		"revocation_endpoint":                            s.Issuer + "/oauth/revoke",
		"response_types_supported":                       []string{"code"},
		"response_modes_supported":                       []string{"query"},
		"grant_types_supported":                          []string{"authorization_code", "refresh_token"},
		"code_challenge_methods_supported":               []string{"S256"},
		"token_endpoint_auth_methods_supported":          []string{"none", "client_secret_post", "client_secret_basic"},
		"revocation_endpoint_auth_methods_supported":     []string{"none", "client_secret_post", "client_secret_basic"},
		"scopes_supported":                               append(scopeNames(), "offline_access"),
		"authorization_response_iss_parameter_supported": true,
		"client_id_metadata_document_supported":          s.Settings.Bool("mcp.cimd"),
		"resource_indicators_supported":                  true,
	}
	if s.Settings.Bool("mcp.dcr") {
		m["registration_endpoint"] = s.Issuer + "/oauth/register"
	}
	writeJSON(w, 200, m)
}

// Client is a registered application.
type Client struct {
	ID, Name, Kind string
	SecretHash     string
	Redirects      []string
	URI            string
	Disabled       bool
}

var errNoClient = errors.New("this app is not registered here")

func (s *Server) client(ctx context.Context, id string) (Client, error) {
	var c Client
	var uris, meta string
	err := s.DB.Read().QueryRowContext(ctx, `SELECT id,name,kind,secret_hash,redirect_uris,metadata,disabled FROM oauth_clients WHERE id=?`, id).Scan(&c.ID, &c.Name, &c.Kind, &c.SecretHash, &uris, &meta, &c.Disabled)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return c, err
	}
	if err == nil {
		json.Unmarshal([]byte(uris), &c.Redirects)
		var m struct {
			URI string `json:"client_uri"`
		}
		json.Unmarshal([]byte(meta), &m)
		c.URI = m.URI
		if c.Disabled {
			return c, errors.New("this app has been turned off by an administrator")
		}
		if c.Kind != "cimd" {
			return c, nil
		}
	}
	if !strings.HasPrefix(id, "https://") {
		return c, errNoClient
	}
	if !s.Settings.Bool("mcp.cimd") {
		return c, errors.New("apps identified by a web address are turned off here")
	}
	return s.cimd(ctx, id)
}

// redirectOK matches exactly, except that a loopback address may use any port
// (RFC 8252), because desktop apps pick one each time.
func redirectOK(registered []string, got string) bool {
	u, err := url.Parse(got)
	if err != nil || u.Fragment != "" || strings.Contains(got, "#") || u.User != nil || u.Scheme == "" {
		return false
	}
	for _, r := range registered {
		if r == got {
			return true
		}
		x, err := url.Parse(r)
		if err != nil {
			continue
		}
		if u.Scheme == "http" && x.Scheme == "http" && loopback(u.Hostname()) && u.Hostname() == x.Hostname() && u.Path == x.Path && u.RawQuery == x.RawQuery {
			return true
		}
	}
	return false
}

func loopback(h string) bool {
	return h == "localhost" || h == "127.0.0.1" || h == "::1"
}

// validRedirect is the rule for registering an address.
func validRedirect(s string) error {
	u, err := url.Parse(s)
	if err != nil || u.Scheme == "" || strings.Contains(s, "#") || u.User != nil {
		return fmt.Errorf("%q is not a valid redirect address", s)
	}
	switch u.Scheme {
	case "https":
		if u.Host == "" {
			return fmt.Errorf("%q has no host", s)
		}
	case "http":
		if !loopback(u.Hostname()) {
			return errors.New("plain http is only allowed for this computer")
		}
	case "javascript", "data", "file", "blob", "vbscript", "about", "ws", "wss", "ftp":
		return fmt.Errorf("%s addresses are not allowed", u.Scheme)
	default:
		// Apps may use their own scheme, which must look like a domain.
		if !strings.Contains(u.Scheme, ".") && u.Scheme != "cursor" && u.Scheme != "vscode" && u.Scheme != "vscode-insiders" && u.Scheme != "claude" {
			return fmt.Errorf("the scheme %q is not allowed", u.Scheme)
		}
	}
	return nil
}

// request is an authorization request, sealed into the consent form.
type request struct {
	Client    string   `json:"c"`
	Redirect  string   `json:"r"`
	State     string   `json:"s"`
	Challenge string   `json:"h"`
	Scope     []string `json:"o"`
	Resource  string   `json:"u"`
	User      int64    `json:"i"`
	At        int64    `json:"t"`
}

func (s *Server) back(w http.ResponseWriter, r *http.Request, redirect, state string, kv ...string) {
	u, err := url.Parse(redirect)
	if err != nil {
		s.Problem(w, r, "The app's return address is not valid.")
		return
	}
	q := u.Query()
	for i := 0; i+1 < len(kv); i += 2 {
		q.Set(kv[i], kv[i+1])
	}
	if state != "" {
		q.Set("state", state)
	}
	q.Set("iss", s.Issuer)
	u.RawQuery = q.Encode()
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	http.Redirect(w, r, u.String(), http.StatusSeeOther)
}

func (s *Server) authorize(w http.ResponseWriter, r *http.Request) {
	if !s.Settings.Bool("mcp.enabled") {
		s.Problem(w, r, "Connecting apps is turned off here.")
		return
	}
	q := r.URL.Query()
	for k, v := range q {
		if len(v) > 1 && k != "resource" {
			s.Problem(w, r, "The app sent "+k+" twice.")
			return
		}
	}
	c, err := s.client(r.Context(), q.Get("client_id"))
	if err != nil {
		s.Problem(w, r, "The app could not be identified: "+err.Error()+".")
		return
	}
	redirect := q.Get("redirect_uri")
	if redirect == "" && len(c.Redirects) == 1 {
		redirect = c.Redirects[0]
	}
	if !redirectOK(c.Redirects, redirect) {
		s.Problem(w, r, "The app asked to return to an address it has not registered.")
		return
	}
	state := q.Get("state")
	fail := func(code, msg string) {
		s.back(w, r, redirect, state, "error", code, "error_description", msg)
	}
	if q.Get("response_type") != "code" {
		fail("unsupported_response_type", "only code is supported")
		return
	}
	ch := q.Get("code_challenge")
	if len(ch) != 43 || q.Get("code_challenge_method") != "S256" {
		fail("invalid_request", "PKCE with S256 is required")
		return
	}
	res := s.Resource()
	for _, x := range q["resource"] {
		if !s.sameResource(x) {
			fail("invalid_target", "this server only issues tokens for "+res)
			return
		}
	}
	scope := grantScopes(q.Get("scope"))
	u := s.User(r)
	if u == nil {
		if q.Get("prompt") == "none" {
			fail("login_required", "sign in first")
			return
		}
		http.Redirect(w, r, "/login?next="+url.QueryEscape(r.URL.RequestURI()), http.StatusSeeOther)
		return
	}
	if u.ID == 0 {
		s.Problem(w, r, "The environment admin cannot connect apps. Sign in with a personal account.")
		return
	}
	rq := request{Client: c.ID, Redirect: redirect, State: state, Challenge: ch, Scope: scope, Resource: res, User: u.ID, At: time.Now().Unix()}
	b, _ := json.Marshal(rq)
	ru, _ := url.Parse(redirect)
	p := ConsentPage{Client: c.Name, Host: ru.Host, Local: loopback(ru.Hostname()), Verified: c.Kind == "cimd", Request: s.Box.Seal(string(b), "consent"), Email: u.Email, Scopes: scope}
	if p.Host == "" {
		p.Host = ru.Scheme + " app"
	}
	if c.Kind == "cimd" {
		if x, err := url.Parse(c.ID); err == nil {
			p.ClientURI, p.Client = template.URL(c.ID), c.Name+" ("+x.Host+")"
		}
	}
	p.FormHost = ru.Scheme + "://" + ru.Host
	s.Consent(w, r, p)
}

// sameResource accepts the canonical address, with or without a trailing
// slash, and the bare site address some clients send.
func (s *Server) sameResource(x string) bool {
	u, err := url.Parse(x)
	if err != nil || u.Fragment != "" {
		return false
	}
	norm := strings.ToLower(u.Scheme) + "://" + strings.ToLower(u.Host) + strings.TrimSuffix(u.Path, "/")
	return norm == s.Resource() || norm == s.Issuer
}

// grantScopes keeps the scopes we know. Reading the library is always part of
// a grant, since nothing works without it.
func grantScopes(asked string) []string {
	out := []string{"library:read"}
	for _, x := range strings.Fields(asked) {
		if x == "notes:read" {
			out = append(out, x)
			break
		}
	}
	return out
}

func (s *Server) decide(w http.ResponseWriter, r *http.Request) {
	u := s.User(r)
	raw, err := s.Box.Open(r.FormValue("request"), "consent")
	var rq request
	if err != nil || json.Unmarshal([]byte(raw), &rq) != nil || u == nil || u.ID == 0 || u.ID != rq.User || time.Now().Unix()-rq.At > 900 {
		s.Problem(w, r, "This request has expired. Start again from the app.")
		return
	}
	// The app may have been turned off, or changed its addresses, meanwhile.
	c, err := s.client(r.Context(), rq.Client)
	if err != nil || !redirectOK(c.Redirects, rq.Redirect) {
		s.Problem(w, r, "The app is no longer allowed here.")
		return
	}
	if r.FormValue("decision") != "allow" {
		s.back(w, r, rq.Redirect, rq.State, "error", "access_denied", "error_description", "the request was refused")
		return
	}
	var scope []string
	for _, x := range rq.Scope {
		if x == "library:read" || r.FormValue("scope."+x) != "" {
			scope = append(scope, x)
		}
	}
	code := "vkc_" + secret.Token(32)
	now := time.Now()
	err = s.DB.WriteUrgent(r.Context(), func(tx *sql.Tx) error {
		ctx := r.Context()
		if c.Kind == "cimd" {
			uris, _ := json.Marshal(c.Redirects)
			if _, err := tx.ExecContext(ctx, `INSERT INTO oauth_clients(id,name,kind,redirect_uris,created_at) VALUES(?,?,'cimd',?,?) ON CONFLICT(id) DO UPDATE SET name=excluded.name, redirect_uris=excluded.redirect_uris`, c.ID, c.Name, string(uris), now.Unix()); err != nil {
				return err
			}
		}
		res, err := tx.ExecContext(ctx, `INSERT INTO oauth_grants(client_id,user_id,scope,resource,created_at) VALUES(?,?,?,?,?)`, c.ID, u.ID, strings.Join(scope, " "), rq.Resource, now.Unix())
		if err != nil {
			return err
		}
		gid, _ := res.LastInsertId()
		_, err = tx.ExecContext(ctx, `INSERT INTO oauth_codes(code_hash,grant_id,redirect_uri,challenge,expires_at) VALUES(?,?,?,?,?)`, secret.Hash(code), gid, rq.Redirect, rq.Challenge, now.Add(codeLife).Unix())
		return err
	})
	if err != nil {
		s.back(w, r, rq.Redirect, rq.State, "error", "temporarily_unavailable", "error_description", "try again in a few seconds")
		return
	}
	s.Auth.Audit(r.Context(), u, s.Auth.IP(r), "app connected", c.Name+" ("+strings.Join(scope, " ")+")")
	s.back(w, r, rq.Redirect, rq.State, "code", code)
}

type oauthError struct {
	code, msg string
	status    int
}

func (e oauthError) Error() string { return e.code + ": " + e.msg }

func (s *Server) tokenError(w http.ResponseWriter, err error) {
	var e oauthError
	if !errors.As(err, &e) {
		e = oauthError{"temporarily_unavailable", "try again in a few seconds", 503}
		if !errors.Is(err, db.ErrReadOnly) {
			e = oauthError{"server_error", "something went wrong", 500}
		}
	}
	if e.status == 0 {
		e.status = 400
	}
	if e.status == 401 {
		w.Header().Set("WWW-Authenticate", `Basic realm="oauth"`)
	}
	writeJSON(w, e.status, map[string]string{"error": e.code, "error_description": e.msg})
}

// clientAuth identifies the client of a token request.
func (s *Server) clientAuth(r *http.Request) (Client, error) {
	id, sec := r.PostFormValue("client_id"), r.PostFormValue("client_secret")
	if u, p, ok := r.BasicAuth(); ok {
		du, e1 := url.QueryUnescape(u)
		dp, e2 := url.QueryUnescape(p)
		if e1 != nil || e2 != nil || (id != "" && id != du) {
			return Client{}, oauthError{"invalid_client", "two different clients named", 401}
		}
		id, sec = du, dp
	}
	if id == "" {
		return Client{}, oauthError{"invalid_client", "no client named", 401}
	}
	c, err := s.client(r.Context(), id)
	if err != nil {
		return c, oauthError{"invalid_client", err.Error(), 401}
	}
	if c.SecretHash != "" && subtle.ConstantTimeCompare([]byte(secret.Hash(sec)), []byte(c.SecretHash)) != 1 {
		return c, oauthError{"invalid_client", "wrong client secret", 401}
	}
	return c, nil
}

func (s *Server) token(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
	if !s.Auth.Allow("token:"+s.Auth.IP(r), 120, time.Minute) {
		s.tokenError(w, oauthError{"slow_down", "too many requests", 429})
		return
	}
	if ct, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type")); ct != "application/x-www-form-urlencoded" {
		s.tokenError(w, oauthError{"invalid_request", "send a form", 400})
		return
	}
	if err := r.ParseForm(); err != nil {
		s.tokenError(w, oauthError{"invalid_request", "unreadable form", 400})
		return
	}
	c, err := s.clientAuth(r)
	if err != nil {
		s.tokenError(w, err)
		return
	}
	for _, x := range r.PostForm["resource"] {
		if !s.sameResource(x) {
			s.tokenError(w, oauthError{"invalid_target", "this server only issues tokens for " + s.Resource(), 400})
			return
		}
	}
	var out map[string]any
	switch r.PostFormValue("grant_type") {
	case "authorization_code":
		out, err = s.exchange(r, c)
	case "refresh_token":
		out, err = s.refresh(r, c)
	default:
		err = oauthError{"unsupported_grant_type", "use authorization_code or refresh_token", 400}
	}
	if err != nil {
		s.tokenError(w, err)
		return
	}
	writeJSON(w, 200, out)
}

type grant struct {
	id, user      int64
	client, scope string
	resource      string
	revoked       bool
	userOff       bool
}

func loadGrant(ctx context.Context, tx *sql.Tx, id int64) (grant, error) {
	g := grant{id: id}
	err := tx.QueryRowContext(ctx, `SELECT g.client_id,g.user_id,g.scope,g.resource,g.revoked_at IS NOT NULL,u.disabled FROM oauth_grants g JOIN users u ON u.id=g.user_id WHERE g.id=?`, id).Scan(&g.client, &g.user, &g.scope, &g.resource, &g.revoked, &g.userOff)
	return g, err
}

func (s *Server) exchange(r *http.Request, c Client) (map[string]any, error) {
	ctx := r.Context()
	bad := oauthError{"invalid_grant", "the code is not valid", 400}
	h := secret.Hash(r.PostFormValue("code"))
	verifier := r.PostFormValue("code_verifier")
	var out map[string]any
	var fail error
	err := s.DB.WriteUrgent(ctx, func(tx *sql.Tx) error {
		var gid, exp int64
		var redirect, challenge string
		var used sql.NullInt64
		err := tx.QueryRowContext(ctx, `SELECT grant_id,redirect_uri,challenge,expires_at,used_at FROM oauth_codes WHERE code_hash=?`, h).Scan(&gid, &redirect, &challenge, &exp, &used)
		if errors.Is(err, sql.ErrNoRows) {
			fail = bad
			return nil
		}
		if err != nil {
			return err
		}
		g, err := loadGrant(ctx, tx, gid)
		if err != nil {
			return err
		}
		if used.Valid {
			// A code used twice may have been stolen: end what it made.
			fail = bad
			_, err := tx.ExecContext(ctx, `UPDATE oauth_grants SET revoked_at=? WHERE id=? AND revoked_at IS NULL`, time.Now().Unix(), gid)
			return err
		}
		ru := r.PostFormValue("redirect_uri")
		if g.client != c.ID || g.revoked || g.userOff || time.Now().Unix() > exp || (ru != "" && ru != redirect) ||
			len(verifier) < 43 || len(verifier) > 128 || subtle.ConstantTimeCompare([]byte(auth.S256(verifier)), []byte(challenge)) != 1 {
			fail = bad
			// Any wrong attempt burns the code.
			_, err := tx.ExecContext(ctx, `UPDATE oauth_codes SET used_at=? WHERE code_hash=?`, time.Now().Unix(), h)
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE oauth_codes SET used_at=? WHERE code_hash=?`, time.Now().Unix(), h); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE oauth_clients SET last_used=? WHERE id=?`, time.Now().Unix(), c.ID); err != nil {
			return err
		}
		out, err = issue(ctx, tx, g)
		return err
	})
	if err == nil {
		err = fail
	}
	return out, err
}

func (s *Server) refresh(r *http.Request, c Client) (map[string]any, error) {
	ctx := r.Context()
	bad := oauthError{"invalid_grant", "the refresh token is not valid; connect again", 400}
	h := secret.Hash(r.PostFormValue("refresh_token"))
	var out map[string]any
	var fail error
	err := s.DB.WriteUrgent(ctx, func(tx *sql.Tx) error {
		var gid, exp int64
		var used sql.NullInt64
		err := tx.QueryRowContext(ctx, `SELECT grant_id,expires_at,used_at FROM oauth_tokens WHERE token_hash=? AND kind='refresh'`, h).Scan(&gid, &exp, &used)
		if errors.Is(err, sql.ErrNoRows) {
			fail = bad
			return nil
		}
		if err != nil {
			return err
		}
		g, err := loadGrant(ctx, tx, gid)
		if err != nil {
			return err
		}
		now := time.Now()
		if g.client != c.ID || g.revoked || g.userOff || now.Unix() > exp {
			fail = bad
			return nil
		}
		if used.Valid && now.Sub(time.Unix(used.Int64, 0)) > refreshGrace {
			// An old token used again may have been stolen.
			fail = bad
			_, err := tx.ExecContext(ctx, `UPDATE oauth_grants SET revoked_at=? WHERE id=?`, now.Unix(), gid)
			return err
		}
		if !used.Valid {
			if _, err := tx.ExecContext(ctx, `UPDATE oauth_tokens SET used_at=? WHERE token_hash=?`, now.Unix(), h); err != nil {
				return err
			}
		}
		// A narrower scope may be asked for, never a wider one.
		if want := r.PostFormValue("scope"); want != "" {
			have := strings.Fields(g.scope)
			for _, x := range strings.Fields(want) {
				if x == "offline_access" {
					continue
				}
				ok := false
				for _, y := range have {
					ok = ok || x == y
				}
				if !ok {
					fail = oauthError{"invalid_scope", "that was not granted", 400}
					return fail
				}
			}
		}
		out, err = issue(ctx, tx, g)
		return err
	})
	if fail != nil {
		return nil, fail
	}
	return out, err
}

func issue(ctx context.Context, tx *sql.Tx, g grant) (map[string]any, error) {
	now := time.Now()
	at, rt := "vka_"+secret.Token(32), "vkr_"+secret.Token(32)
	for _, t := range []struct {
		tok, kind string
		life      time.Duration
	}{{at, "access", accessLife}, {rt, "refresh", refreshLife}} {
		if _, err := tx.ExecContext(ctx, `INSERT INTO oauth_tokens(token_hash,kind,grant_id,expires_at) VALUES(?,?,?,?)`, secret.Hash(t.tok), t.kind, g.id, now.Add(t.life).Unix()); err != nil {
			return nil, err
		}
	}
	// Access tokens that have long expired are of no further use.
	if _, err := tx.ExecContext(ctx, `DELETE FROM oauth_tokens WHERE grant_id=? AND kind='access' AND expires_at<?`, g.id, now.Add(-time.Hour).Unix()); err != nil {
		return nil, err
	}
	return map[string]any{"access_token": at, "token_type": "Bearer", "expires_in": int(accessLife.Seconds()), "refresh_token": rt, "scope": g.scope}, nil
}

func (s *Server) revoke(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
	if err := r.ParseForm(); err != nil {
		s.tokenError(w, oauthError{"invalid_request", "unreadable form", 400})
		return
	}
	c, err := s.clientAuth(r)
	if err != nil {
		s.tokenError(w, err)
		return
	}
	err = s.DB.ExecUrgent(r.Context(), `UPDATE oauth_grants SET revoked_at=? WHERE client_id=? AND revoked_at IS NULL AND id IN (SELECT grant_id FROM oauth_tokens WHERE token_hash=?)`, time.Now().Unix(), c.ID, secret.Hash(r.PostFormValue("token")))
	if err != nil {
		s.tokenError(w, err)
		return
	}
	w.WriteHeader(200)
}

func (s *Server) register(w http.ResponseWriter, r *http.Request) {
	if !s.Settings.Bool("mcp.dcr") {
		writeJSON(w, 403, map[string]string{"error": "access_denied", "error_description": "registration is turned off"})
		return
	}
	if !s.Auth.Allow("dcr:"+s.Auth.IP(r), 20, time.Hour) {
		s.tokenError(w, oauthError{"slow_down", "too many registrations", 429})
		return
	}
	var in struct {
		Name      string   `json:"client_name"`
		URI       string   `json:"client_uri"`
		Redirects []string `json:"redirect_uris"`
		Method    string   `json:"token_endpoint_auth_method"`
		Grants    []string `json:"grant_types"`
		Responses []string `json:"response_types"`
		Scope     string   `json:"scope"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&in); err != nil {
		writeJSON(w, 400, map[string]string{"error": "invalid_client_metadata", "error_description": "unreadable JSON"})
		return
	}
	if len(in.Redirects) == 0 || len(in.Redirects) > 10 {
		writeJSON(w, 400, map[string]string{"error": "invalid_redirect_uri", "error_description": "between 1 and 10 redirect addresses are needed"})
		return
	}
	for _, u := range in.Redirects {
		if err := validRedirect(u); err != nil {
			writeJSON(w, 400, map[string]string{"error": "invalid_redirect_uri", "error_description": err.Error()})
			return
		}
	}
	if in.Method == "" {
		in.Method = "client_secret_basic"
	}
	if in.Method != "none" && in.Method != "client_secret_basic" && in.Method != "client_secret_post" {
		writeJSON(w, 400, map[string]string{"error": "invalid_client_metadata", "error_description": "unsupported token_endpoint_auth_method"})
		return
	}
	var n int
	s.DB.Read().QueryRowContext(r.Context(), `SELECT count(*) FROM oauth_clients WHERE kind='dcr'`).Scan(&n)
	if n > 2000 {
		s.tokenError(w, oauthError{"temporarily_unavailable", "too many registered apps", 503})
		return
	}
	name := cleanName(in.Name)
	if name == "" {
		name = "Unnamed app"
	}
	id, sec, err := s.Create(r.Context(), "dcr", name, in.Redirects, in.Method == "none", in.URI)
	if err != nil {
		s.tokenError(w, err)
		return
	}
	out := map[string]any{"client_id": id, "client_id_issued_at": time.Now().Unix(), "client_name": name, "redirect_uris": in.Redirects, "token_endpoint_auth_method": in.Method,
		"grant_types": []string{"authorization_code", "refresh_token"}, "response_types": []string{"code"}, "scope": strings.Join(grantScopes(in.Scope), " ")}
	if sec != "" {
		out["client_secret"], out["client_secret_expires_at"] = sec, 0
	}
	writeJSON(w, 201, out)
}

// Create registers a client and returns its ID and, unless public, its secret.
func (s *Server) Create(ctx context.Context, kind, name string, redirects []string, public bool, uri string) (id, sec string, err error) {
	if name = cleanName(name); name == "" {
		return "", "", errors.New("a name is needed")
	}
	if len(redirects) == 0 {
		return "", "", errors.New("a redirect address is needed")
	}
	for _, u := range redirects {
		if err := validRedirect(u); err != nil {
			return "", "", err
		}
	}
	id = "vk-" + secret.Token(16)
	hash := ""
	if !public {
		sec = secret.Token(32)
		hash = secret.Hash(sec)
	}
	b, _ := json.Marshal(redirects)
	meta, _ := json.Marshal(map[string]string{"client_uri": uri})
	err = s.DB.ExecUrgent(ctx, `INSERT INTO oauth_clients(id,name,kind,secret_hash,redirect_uris,metadata,created_at) VALUES(?,?,?,?,?,?,?)`, id, name, kind, hash, string(b), string(meta), time.Now().Unix())
	return id, sec, err
}

func cleanName(s string) string {
	s = strings.Join(strings.FieldsFunc(s, func(r rune) bool { return r < 32 || r == 127 }), " ")
	s = strings.TrimSpace(s)
	if r := []rune(s); len(r) > 80 {
		s = string(r[:80])
	}
	return s
}

// Grant is what a valid bearer token allows.
type Grant struct {
	User   *auth.User
	Scopes []string
	Expiry time.Time
	Client string
	// id and table identify the row for usage counts.
	id    int64
	table string
}

// Has reports whether a scope was granted.
func (g Grant) Has(scope string) bool {
	for _, x := range g.Scopes {
		if x == scope {
			return true
		}
	}
	return false
}

// ErrToken means the token is missing, expired, revoked or for another server.
var ErrToken = errors.New("invalid token")

// Verify checks a bearer token.
func (s *Server) Verify(ctx context.Context, tok string) (Grant, error) {
	var g Grant
	h := secret.Hash(tok)
	if strings.HasPrefix(tok, "vkp_") {
		if !s.Settings.Bool("mcp.tokens") {
			return g, ErrToken
		}
		var uid int64
		var scope string
		if err := s.DB.Read().QueryRowContext(ctx, `SELECT id,user_id,scope,name FROM api_tokens WHERE token_hash=?`, h).Scan(&g.id, &uid, &scope, &g.Client); err != nil {
			return g, ErrToken
		}
		u, err := s.Auth.ByID(ctx, uid)
		if err != nil {
			return g, ErrToken
		}
		g.User, g.Scopes, g.Expiry, g.table = u, strings.Fields(scope), time.Now().Add(time.Hour), "api_tokens"
		return g, nil
	}
	var uid, exp int64
	var scope, res string
	var off bool
	err := s.DB.Read().QueryRowContext(ctx, `SELECT g.id,g.user_id,g.scope,g.resource,t.expires_at,c.name,c.disabled FROM oauth_tokens t JOIN oauth_grants g ON g.id=t.grant_id JOIN oauth_clients c ON c.id=g.client_id
		WHERE t.token_hash=? AND t.kind='access' AND g.revoked_at IS NULL`, h).Scan(&g.id, &uid, &scope, &res, &exp, &g.Client, &off)
	if err != nil || off || time.Now().Unix() > exp || !s.sameResource(res) {
		return g, ErrToken
	}
	u, err := s.Auth.ByID(ctx, uid)
	if err != nil {
		return g, ErrToken
	}
	g.User, g.Scopes, g.Expiry, g.table = u, strings.Fields(scope), time.Unix(exp, 0), "oauth_grants"
	return g, nil
}

// Used counts a call, for the usage shown in admin.
func (s *Server) Used(ctx context.Context, g Grant) {
	if s.DB.Writable() && (g.table == "api_tokens" || g.table == "oauth_grants") {
		s.DB.Exec(ctx, `UPDATE `+g.table+` SET calls=calls+1, last_used=? WHERE id=?`, time.Now().Unix(), g.id)
	}
}

// cimdClient refuses redirects and private addresses.
func cimdClient(c *http.Client) *http.Client {
	if c != nil {
		return c
	}
	return &http.Client{Timeout: 8 * time.Second, Transport: &http.Transport{DialContext: httpx.SafeDialer().DialContext, TLSHandshakeTimeout: 5 * time.Second, ResponseHeaderTimeout: 5 * time.Second, DisableKeepAlives: true, Proxy: nil},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

// validCIMD is the rule for a client ID that is a web address.
func validCIMD(id string) error {
	u, err := url.Parse(id)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.Fragment != "" || strings.Contains(id, "#") {
		return errors.New("the app's address is not valid")
	}
	if u.Path == "" || u.Path == "/" || path.Clean(u.Path) != strings.TrimSuffix(u.Path, "/") {
		return errors.New("the app's address needs a path without dots")
	}
	if len(id) > 500 {
		return errors.New("the app's address is too long")
	}
	if ip := net.ParseIP(u.Hostname()); ip != nil || loopback(u.Hostname()) || !strings.Contains(u.Hostname(), ".") {
		return errors.New("the app's address must be a public domain")
	}
	if p := u.Port(); p != "" && p != "443" {
		return errors.New("the app's address must use the standard port")
	}
	return nil
}
