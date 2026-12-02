package auth

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"golang.org/x/oauth2"

	"github.com/vimarsh244/vidhikosh/internal/secret"
)

// Provider is one way to sign in, set up in admin.
type Provider struct {
	ID       int64
	Type     string // mailcow | google | microsoft | oidc | oauth2
	Name     string
	Icon     string
	ClientID string
	Config   map[string]string
	Domains  string
	Role     string
	Enabled  bool
	Position int
	sealed   string
}

// ProviderTypes lists what admin can add.
var ProviderTypes = []struct {
	Key, Name, Help string
	Fields          []Field
}{
	{"mailcow", "Mailcow", "Create the client in Mailcow under System > Configuration > Access > OAuth2 Apps, with the redirect address shown here.", []Field{{"host", "Mailcow host", "mail.example.com", true}}},
	{"microsoft", "Microsoft", "Register an app in Microsoft Entra. Use your tenant ID so that only your organisation can sign in.", []Field{{"tenant", "Tenant ID", "00000000-0000-0000-0000-000000000000", true}}},
	{"google", "Google", "Create an OAuth client in Google Cloud. Limit it with the allowed domains below.", nil},
	{"oidc", "OpenID Connect", "Any issuer that publishes a discovery document.", []Field{{"issuer", "Issuer", "https://login.example.com", true}}},
	{"oauth2", "OAuth 2", "For anything else. The profile must be JSON.", []Field{
		{"auth_url", "Authorize address", "https://", true}, {"token_url", "Token address", "https://", true}, {"profile_url", "Profile address", "https://", true},
		{"scope", "Scope", "profile", false}, {"field_id", "ID field", "id", false}, {"field_email", "Email field", "email", false}, {"field_name", "Name field", "name", false}}},
}

// Field is one provider setting.
type Field struct {
	Key, Label, Placeholder string
	Required                bool
}

// TypeName is for display.
func (p Provider) TypeName() string {
	for _, t := range ProviderTypes {
		if t.Key == p.Type {
			return t.Name
		}
	}
	return p.Type
}

// Providers lists sign-in providers in order.
func (a *Auth) Providers(ctx context.Context, onlyEnabled bool) ([]Provider, error) {
	q := `SELECT id,type,name,icon,client_id,client_secret,config,allowed_domains,default_role,enabled,position FROM login_providers`
	if onlyEnabled {
		q += ` WHERE enabled=1`
	}
	rows, err := a.DB.Read().QueryContext(ctx, q+` ORDER BY position, id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Provider
	for rows.Next() {
		p, err := scanProvider(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

func scanProvider(s interface{ Scan(...any) error }) (Provider, error) {
	var p Provider
	var cfg string
	err := s.Scan(&p.ID, &p.Type, &p.Name, &p.Icon, &p.ClientID, &p.sealed, &cfg, &p.Domains, &p.Role, &p.Enabled, &p.Position)
	json.Unmarshal([]byte(cfg), &p.Config)
	if p.Config == nil {
		p.Config = map[string]string{}
	}
	return p, err
}

// Provider loads one.
func (a *Auth) Provider(ctx context.Context, id int64) (Provider, error) {
	return scanProvider(a.DB.Read().QueryRowContext(ctx, `SELECT id,type,name,icon,client_id,client_secret,config,allowed_domains,default_role,enabled,position FROM login_providers WHERE id=?`, id))
}

// SaveProvider adds or changes a provider. An empty secret keeps the old one.
func (a *Auth) SaveProvider(ctx context.Context, p Provider, clientSecret string) (int64, error) {
	var def *struct {
		Key, Name, Help string
		Fields          []Field
	}
	for i := range ProviderTypes {
		if ProviderTypes[i].Key == p.Type {
			def = (*struct {
				Key, Name, Help string
				Fields          []Field
			})(&ProviderTypes[i])
		}
	}
	if def == nil {
		return 0, errors.New("choose a provider type")
	}
	if strings.TrimSpace(p.Name) == "" || strings.TrimSpace(p.ClientID) == "" {
		return 0, errors.New("a name and a client ID are needed")
	}
	for _, f := range def.Fields {
		if f.Required && strings.TrimSpace(p.Config[f.Key]) == "" {
			return 0, fmt.Errorf("%s is needed", f.Label)
		}
	}
	for _, k := range []string{"issuer", "auth_url", "token_url", "profile_url"} {
		if v := p.Config[k]; v != "" && !strings.HasPrefix(v, "https://") && !strings.HasPrefix(v, "http://localhost") && !strings.HasPrefix(v, "http://127.0.0.1") {
			return 0, errors.New("addresses must start with https://")
		}
	}
	if p.Type == "microsoft" {
		switch strings.ToLower(p.Config["tenant"]) {
		case "common", "organizations", "consumers":
			return 0, errors.New("use your own tenant ID; shared Microsoft tenants let anyone claim any email address")
		}
	}
	if !validRole(p.Role) {
		p.Role = "reader"
	}
	cfg, _ := json.Marshal(p.Config)
	if p.ID == 0 {
		if clientSecret == "" {
			return 0, errors.New("a client secret is needed")
		}
		err := a.DB.WriteUrgent(ctx, func(tx *sql.Tx) error {
			res, err := tx.ExecContext(ctx, `INSERT INTO login_providers(type,name,icon,client_id,client_secret,config,allowed_domains,default_role,enabled,position,created_at) VALUES(?,?,?,?,'',?,?,?,?,?,?)`,
				p.Type, p.Name, p.Icon, p.ClientID, string(cfg), p.Domains, p.Role, p.Enabled, p.Position, time.Now().Unix())
			if err != nil {
				return err
			}
			p.ID, _ = res.LastInsertId()
			_, err = tx.ExecContext(ctx, `UPDATE login_providers SET client_secret=? WHERE id=?`, a.Box.Seal(clientSecret, "provider/"+strconv.FormatInt(p.ID, 10)), p.ID)
			return err
		})
		return p.ID, err
	}
	return p.ID, a.DB.WriteUrgent(ctx, func(tx *sql.Tx) error {
		// Type cannot change: identities depend on it.
		if _, err := tx.ExecContext(ctx, `UPDATE login_providers SET name=?,icon=?,client_id=?,config=?,allowed_domains=?,default_role=?,enabled=?,position=? WHERE id=?`,
			p.Name, p.Icon, p.ClientID, string(cfg), p.Domains, p.Role, p.Enabled, p.Position, p.ID); err != nil {
			return err
		}
		if clientSecret == "" {
			return nil
		}
		_, err := tx.ExecContext(ctx, `UPDATE login_providers SET client_secret=? WHERE id=?`, a.Box.Seal(clientSecret, "provider/"+strconv.FormatInt(p.ID, 10)), p.ID)
		return err
	})
}

// DeleteProvider removes a provider and the sign-ins made with it.
func (a *Auth) DeleteProvider(ctx context.Context, id int64) error {
	return a.DB.ExecUrgent(ctx, `DELETE FROM login_providers WHERE id=?`, id)
}

// Callback is the redirect address for a provider.
func (a *Auth) Callback(id int64) string {
	return fmt.Sprintf("%s/auth/%d/callback", a.Cfg.BaseURL, id)
}

func (a *Auth) oauthConfig(ctx context.Context, p Provider) (*oauth2.Config, *oidc.Provider, error) {
	sec, err := a.Box.Open(p.sealed, "provider/"+strconv.FormatInt(p.ID, 10))
	if err != nil {
		return nil, nil, errors.New("this provider's secret cannot be read (SECRET_KEY changed?); enter it again in admin")
	}
	c := &oauth2.Config{ClientID: p.ClientID, ClientSecret: sec, RedirectURL: a.Callback(p.ID)}
	issuer := ""
	switch p.Type {
	case "mailcow":
		h := "https://" + strings.TrimSuffix(strings.TrimPrefix(strings.TrimPrefix(p.Config["host"], "https://"), "http://"), "/")
		if p.Config["base"] != "" { // tests
			h = p.Config["base"]
		}
		c.Endpoint = oauth2.Endpoint{AuthURL: h + "/oauth/authorize", TokenURL: h + "/oauth/token"}
		// Mailcow accepts exactly this scope.
		c.Scopes = []string{"profile"}
		return c, nil, nil
	case "oauth2":
		c.Endpoint = oauth2.Endpoint{AuthURL: p.Config["auth_url"], TokenURL: p.Config["token_url"]}
		if s := p.Config["scope"]; s != "" {
			c.Scopes = strings.Fields(s)
		}
		return c, nil, nil
	case "google":
		issuer = "https://accounts.google.com"
	case "microsoft":
		issuer = "https://login.microsoftonline.com/" + p.Config["tenant"] + "/v2.0"
	case "oidc":
		issuer = p.Config["issuer"]
	default:
		return nil, nil, errors.New("unknown provider type")
	}
	op, err := oidc.NewProvider(oidc.ClientContext(ctx, a.Client), issuer)
	if err != nil {
		return nil, nil, fmt.Errorf("cannot reach the sign-in provider: %w", err)
	}
	c.Endpoint = op.Endpoint()
	c.Scopes = []string{oidc.ScopeOpenID, "email", "profile"}
	return c, op, nil
}

// flow is kept in a sealed, short-lived cookie between start and callback.
type flow struct {
	Provider int64  `json:"p"`
	State    string `json:"s"`
	Verifier string `json:"v"`
	Nonce    string `json:"n"`
	Next     string `json:"x"`
	Link     int64  `json:"l,omitempty"`
	Test     bool   `json:"t,omitempty"`
	At       int64  `json:"a"`
}

const flowCookie = "vk_flow"

// Begin sends the browser to the provider.
func (a *Auth) Begin(w http.ResponseWriter, r *http.Request, p Provider, next string, link int64, test bool) error {
	c, op, err := a.oauthConfig(r.Context(), p)
	if err != nil {
		return err
	}
	f := flow{Provider: p.ID, State: secret.Token(24), Verifier: oauth2.GenerateVerifier(), Nonce: secret.Token(24), Next: next, Link: link, Test: test, At: time.Now().Unix()}
	b, _ := json.Marshal(f)
	http.SetCookie(w, &http.Cookie{Name: flowCookie, Value: a.Box.Seal(string(b), "flow"), Path: "/auth/", HttpOnly: true, Secure: a.Cfg.Secure(), SameSite: http.SameSiteLaxMode, MaxAge: 600})
	opts := []oauth2.AuthCodeOption{}
	if op != nil {
		opts = append(opts, oidc.Nonce(f.Nonce))
	}
	// Sent to every provider: one that does not know PKCE ignores it, and
	// state protects the exchange either way.
	opts = append(opts, oauth2.S256ChallengeOption(f.Verifier))
	http.Redirect(w, r, c.AuthCodeURL(f.State, opts...), http.StatusFound)
	return nil
}

// Result is a finished sign-in.
type Result struct {
	Profile  Profile
	Provider Provider
	Next     string
	Link     int64
	Test     bool
}

// Finish handles the provider's redirect back.
func (a *Auth) Finish(w http.ResponseWriter, r *http.Request, id int64) (Result, error) {
	var res Result
	ck, err := r.Cookie(flowCookie)
	if err != nil {
		return res, errors.New("this sign-in has expired; start again")
	}
	http.SetCookie(w, &http.Cookie{Name: flowCookie, Path: "/auth/", MaxAge: -1, HttpOnly: true, Secure: a.Cfg.Secure()})
	s, err := a.Box.Open(ck.Value, "flow")
	if err != nil {
		return res, errors.New("this sign-in has expired; start again")
	}
	var f flow
	if json.Unmarshal([]byte(s), &f) != nil || f.Provider != id || time.Now().Unix()-f.At > 600 {
		return res, errors.New("this sign-in has expired; start again")
	}
	q := r.URL.Query()
	if q.Get("state") != f.State {
		return res, errors.New("the sign-in reply does not match; start again")
	}
	if e := q.Get("error"); e != "" {
		return res, fmt.Errorf("the provider refused: %s", trunc(e, 120))
	}
	p, err := a.Provider(r.Context(), id)
	if err != nil {
		return res, errors.New("that sign-in provider no longer exists")
	}
	if !p.Enabled && !f.Test {
		return res, errors.New("that sign-in provider is turned off")
	}
	ctx := context.WithValue(r.Context(), oauth2.HTTPClient, a.Client)
	c, op, err := a.oauthConfig(ctx, p)
	if err != nil {
		return res, err
	}
	tok, err := c.Exchange(ctx, q.Get("code"), oauth2.VerifierOption(f.Verifier))
	if err != nil {
		return res, fmt.Errorf("the provider did not accept the sign-in: %w", err)
	}
	prof, err := a.profile(ctx, p, c, op, tok, f.Nonce)
	if err != nil {
		return res, err
	}
	return Result{Profile: prof, Provider: p, Next: f.Next, Link: f.Link, Test: f.Test}, nil
}

func (a *Auth) profile(ctx context.Context, p Provider, c *oauth2.Config, op *oidc.Provider, tok *oauth2.Token, nonce string) (Profile, error) {
	if op != nil {
		raw, _ := tok.Extra("id_token").(string)
		if raw == "" {
			return Profile{}, errors.New("the provider sent no identity token")
		}
		it, err := op.Verifier(&oidc.Config{ClientID: c.ClientID}).Verify(oidc.ClientContext(ctx, a.Client), raw)
		if err != nil {
			return Profile{}, fmt.Errorf("the identity token is not valid: %w", err)
		}
		if it.Nonce != nonce {
			return Profile{}, errors.New("the identity token is for another sign-in")
		}
		var cl struct {
			Email    string `json:"email"`
			Verified any    `json:"email_verified"`
			Name     string `json:"name"`
			UPN      string `json:"preferred_username"`
			HD       string `json:"hd"`
			EDOV     any    `json:"xms_edov"`
		}
		if err := it.Claims(&cl); err != nil {
			return Profile{}, err
		}
		f := Profile{Subject: it.Subject, Email: cl.Email, Name: cl.Name}
		switch p.Type {
		case "microsoft":
			// A single tenant vouches for its own people. The email claim can
			// be edited by a tenant admin, so the sign-in name is preferred.
			if strings.Contains(cl.UPN, "@") {
				f.Email = cl.UPN
			}
			f.EmailVerified = f.Email != ""
		default:
			f.EmailVerified = truthy(cl.Verified)
		}
		return f, nil
	}
	u := p.Config["profile_url"]
	if p.Type == "mailcow" {
		u = strings.TrimSuffix(c.Endpoint.TokenURL, "/oauth/token") + "/oauth/profile"
	}
	req, err := http.NewRequestWithContext(ctx, "GET", u, nil)
	if err != nil {
		return Profile{}, err
	}
	req.Header.Set("Authorization", "Bearer "+tok.AccessToken)
	req.Header.Set("Accept", "application/json")
	r, err := a.Client.Do(req)
	if err != nil {
		return Profile{}, fmt.Errorf("cannot read your profile: %w", err)
	}
	defer r.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if r.StatusCode != 200 {
		return Profile{}, fmt.Errorf("cannot read your profile: HTTP %d", r.StatusCode)
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		return Profile{}, errors.New("the provider's profile is not JSON")
	}
	str := func(k string) string {
		switch v := m[k].(type) {
		case string:
			return v
		case float64:
			return strconv.FormatFloat(v, 'f', -1, 64)
		}
		return ""
	}
	field := func(k, def string) string {
		if v := p.Config[k]; v != "" {
			return v
		}
		return def
	}
	if p.Type == "mailcow" {
		if v, ok := m["active"]; ok && !truthy(v) {
			return Profile{}, errors.New("this mailbox is not active")
		}
		email := str("email")
		if email == "" {
			email = str("username")
		}
		// The mail server vouches for its own mailboxes; the address is the ID.
		return Profile{Subject: strings.ToLower(email), Email: email, Name: str("full_name"), EmailVerified: strings.Contains(email, "@")}, nil
	}
	email := str(field("field_email", "email"))
	sub := str(field("field_id", "id"))
	if sub == "" {
		sub = email
	}
	ver := true
	if v, ok := m["email_verified"]; ok {
		ver = truthy(v)
	}
	return Profile{Subject: sub, Email: email, Name: str(field("field_name", "name")), EmailVerified: ver && email != ""}, nil
}

func truthy(v any) bool {
	switch x := v.(type) {
	case bool:
		return x
	case float64:
		return x == 1
	case string:
		return x == "1" || strings.EqualFold(x, "true") || strings.EqualFold(x, "yes")
	}
	return false
}

// SafeNext keeps redirects inside this site.
func SafeNext(s string) string {
	if !strings.HasPrefix(s, "/") || strings.HasPrefix(s, "//") || strings.ContainsAny(s, "\\\r\n\t") {
		return "/"
	}
	u, err := url.Parse(s)
	if err != nil || u.Host != "" || u.Scheme != "" {
		return "/"
	}
	return s
}

// S256 is the PKCE challenge of a verifier.
func S256(v string) string {
	h := sha256.Sum256([]byte(v))
	return base64.RawURLEncoding.EncodeToString(h[:])
}
