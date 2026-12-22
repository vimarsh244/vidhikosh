// Package auth is accounts, sessions and sign-in providers.
package auth

import (
	"context"
	"crypto/subtle"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/bcrypt"

	"github.com/vimarsh244/vidhikosh/internal/config"
	"github.com/vimarsh244/vidhikosh/internal/db"
	"github.com/vimarsh244/vidhikosh/internal/secret"
	"github.com/vimarsh244/vidhikosh/internal/settings"
)

// User is who is making a request. ID 0 is the break-glass admin.
type User struct {
	ID         int64
	Email      string
	Name       string
	Role       string
	BreakGlass bool
	Prefs      map[string]string
	FeedToken  string
}

// IsAdmin reports full control.
func (u *User) IsAdmin() bool { return u != nil && u.Role == "admin" }

// CanEdit reports whether metadata and uploads are allowed.
func (u *User) CanEdit() bool { return u != nil && (u.Role == "admin" || u.Role == "editor") }

// Label is how the user is shown.
func (u *User) Label() string {
	if u.Name != "" {
		return u.Name
	}
	return u.Email
}

// Roles in ascending order of power.
var Roles = []string{"reader", "editor", "admin"}

func validRole(r string) bool { return r == "reader" || r == "editor" || r == "admin" }

// Auth is the account service.
type Auth struct {
	DB       *db.DB
	Cfg      config.Config
	Settings *settings.Settings
	Box      *secret.Box
	Client   *http.Client // for provider requests
	limit    limiter
}

// New builds the service.
func New(d *db.DB, cfg config.Config, s *settings.Settings, c *http.Client) *Auth {
	return &Auth{DB: d, Cfg: cfg, Settings: s, Box: secret.New(cfg.SecretKey, "auth"), Client: c, limit: limiter{m: map[string]*bucket{}}}
}

const cookieName = "vk_session"

func (a *Auth) cookie(v string, maxAge int) *http.Cookie {
	name := cookieName
	if a.Cfg.Secure() {
		name = "__Host-" + cookieName
	}
	return &http.Cookie{Name: name, Value: v, Path: "/", HttpOnly: true, Secure: a.Cfg.Secure(), SameSite: http.SameSiteLaxMode, MaxAge: maxAge}
}

// IP is the client's address, honouring only trusted proxies.
func (a *Auth) IP(r *http.Request) string {
	h, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		h = r.RemoteAddr
	}
	ip, err := netip.ParseAddr(h)
	if err != nil {
		return h
	}
	trusted := func(x netip.Addr) bool {
		for _, p := range a.Cfg.TrustedProxies {
			if p.Contains(x.Unmap()) {
				return true
			}
		}
		return false
	}
	if !trusted(ip) {
		return ip.Unmap().String()
	}
	parts := strings.Split(r.Header.Get("X-Forwarded-For"), ",")
	for i := len(parts) - 1; i >= 0; i-- {
		x, err := netip.ParseAddr(strings.TrimSpace(parts[i]))
		if err != nil {
			break
		}
		ip = x
		if !trusted(x) {
			break
		}
	}
	return ip.Unmap().String()
}

// Login starts a session. userID 0 is the break-glass admin.
func (a *Auth) Login(ctx context.Context, w http.ResponseWriter, r *http.Request, userID int64) error {
	tok := secret.Token(32)
	days := a.Settings.Int("login.sessiondays")
	if userID == 0 {
		days = 1
	}
	now := time.Now()
	var uid any
	if userID != 0 {
		uid = userID
	}
	err := a.DB.WriteUrgent(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO sessions(token_hash,user_id,created_at,expires_at,last_seen,ip,agent) VALUES(?,?,?,?,?,?,?)`,
			secret.Hash(tok), uid, now.Unix(), now.AddDate(0, 0, days).Unix(), now.Unix(), a.IP(r), trunc(r.UserAgent(), 200)); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `UPDATE users SET last_seen=? WHERE id=?`, now.Unix(), userID)
		return err
	})
	if err != nil {
		return err
	}
	http.SetCookie(w, a.cookie(tok, days*86400))
	return nil
}

func trunc(s string, n int) string {
	if len(s) > n {
		return s[:n]
	}
	return s
}

// Logout ends the current session.
func (a *Auth) Logout(ctx context.Context, w http.ResponseWriter, r *http.Request) {
	if t := a.sessionToken(r); t != "" {
		a.DB.ExecUrgent(ctx, `DELETE FROM sessions WHERE token_hash=?`, secret.Hash(t))
	}
	http.SetCookie(w, a.cookie("", -1))
}

func (a *Auth) sessionToken(r *http.Request) string {
	c, err := r.Cookie(a.cookie("", 0).Name)
	if err != nil {
		return ""
	}
	return c.Value
}

// SessionID identifies this browser's session without revealing its token.
func (a *Auth) SessionID(r *http.Request) string { return secret.Hash(a.sessionToken(r))[:24] }

// User returns who is signed in, or nil.
func (a *Auth) User(ctx context.Context, r *http.Request) *User {
	t := a.sessionToken(r)
	if t == "" {
		return nil
	}
	h := secret.Hash(t)
	var uid sql.NullInt64
	var exp, seen int64
	err := a.DB.Read().QueryRowContext(ctx, `SELECT user_id, expires_at, last_seen FROM sessions WHERE token_hash=?`, h).Scan(&uid, &exp, &seen)
	if err != nil || time.Now().Unix() > exp {
		return nil
	}
	if time.Now().Unix()-seen > 3600 && a.DB.Writable() {
		// The page does not wait for this.
		go func() {
			ctx, c := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
			defer c()
			a.DB.Exec(ctx, `UPDATE sessions SET last_seen=? WHERE token_hash=?`, time.Now().Unix(), h)
		}()
	}
	if !uid.Valid {
		if a.Cfg.AdminUsername == "" {
			return nil
		}
		return &User{Name: a.Cfg.AdminUsername, Role: "admin", BreakGlass: true, Prefs: map[string]string{}}
	}
	u, err := a.ByID(ctx, uid.Int64)
	if err != nil {
		return nil
	}
	return u
}

// ErrDisabled means the account is turned off.
var ErrDisabled = errors.New("this account is disabled")

// ByID loads an enabled user.
func (a *Auth) ByID(ctx context.Context, id int64) (*User, error) {
	var u User
	var off bool
	var prefs string
	err := a.DB.Read().QueryRowContext(ctx, `SELECT id,email,name,role,disabled,prefs,feed_token FROM users WHERE id=?`, id).Scan(&u.ID, &u.Email, &u.Name, &u.Role, &off, &prefs, &u.FeedToken)
	if err != nil {
		return nil, err
	}
	if off {
		return nil, ErrDisabled
	}
	json.Unmarshal([]byte(prefs), &u.Prefs)
	if u.Prefs == nil {
		u.Prefs = map[string]string{}
	}
	return &u, nil
}

// CheckBreakGlass verifies the environment admin.
func (a *Auth) CheckBreakGlass(user, pass string) bool {
	if a.Cfg.AdminUsername == "" {
		return false
	}
	okU := subtle.ConstantTimeCompare([]byte(secret.Hash(user)), []byte(secret.Hash(a.Cfg.AdminUsername))) == 1
	okP := false
	if a.Cfg.AdminPasswordHash != "" {
		okP = bcrypt.CompareHashAndPassword([]byte(a.Cfg.AdminPasswordHash), []byte(pass)) == nil
	} else if a.Cfg.AdminPassword != "" {
		okP = subtle.ConstantTimeCompare([]byte(secret.Hash(pass)), []byte(secret.Hash(a.Cfg.AdminPassword))) == 1
	}
	return okU && okP
}

// Allow rate-limits an action for a key, for example sign-in by address.
func (a *Auth) Allow(key string, burst int, per time.Duration) bool {
	return a.limit.allow(key, burst, per)
}

type bucket struct {
	n    float64
	last time.Time
}

type limiter struct {
	mu sync.Mutex
	m  map[string]*bucket
}

func (l *limiter) allow(key string, burst int, per time.Duration) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now()
	if len(l.m) > 20000 {
		clear(l.m)
	}
	b := l.m[key]
	if b == nil {
		b = &bucket{n: float64(burst), last: now}
		l.m[key] = b
	}
	b.n = min(float64(burst), b.n+now.Sub(b.last).Seconds()/per.Seconds()*float64(burst))
	b.last = now
	if b.n < 1 {
		return false
	}
	b.n--
	return true
}

// Audit records an administrative action. Someone is waiting for the page, so
// it goes before background work.
func (a *Auth) Audit(ctx context.Context, u *User, ip, action, detail string) {
	who := "anonymous"
	if u != nil {
		who = u.Label()
		if u.BreakGlass {
			who += " (environment admin)"
		}
	}
	a.DB.ExecUrgent(ctx, `INSERT INTO audit_log(at,actor,action,detail,ip) VALUES(?,?,?,?,?)`, time.Now().Unix(), who, action, trunc(detail, 2000), ip)
}

// Profile is what a provider says about a person.
type Profile struct {
	Subject, Email, Name string
	EmailVerified        bool
}

// ErrNotInvited means sign-in worked but the person has no account here.
var ErrNotInvited = errors.New("you are not invited yet; ask an administrator")

// Accept finds or makes the account for a provider's profile.
//
// Accounts are keyed by provider and subject. The same email from a second
// provider never attaches to an existing account by itself: an administrator
// or the signed-in person has to link them.
func (a *Auth) Accept(ctx context.Context, p Provider, f Profile) (int64, error) {
	if f.Subject == "" {
		return 0, errors.New("the provider did not say who you are")
	}
	email := strings.ToLower(strings.TrimSpace(f.Email))
	var id int64
	err := a.DB.Read().QueryRowContext(ctx, `SELECT user_id FROM identities WHERE provider=? AND subject=?`, p.ID, f.Subject).Scan(&id)
	if err == nil {
		if _, err := a.ByID(ctx, id); err != nil {
			return 0, err
		}
		return id, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return 0, err
	}
	if email == "" || !f.EmailVerified {
		return 0, errors.New("the provider did not confirm your email address")
	}
	_, domain, _ := strings.Cut(email, "@")
	if p.Domains != "" && !inList(p.Domains, domain) {
		return 0, ErrNotInvited
	}
	role := ""
	var inviteID int64
	var invRole string
	err = a.DB.Read().QueryRowContext(ctx, `SELECT id, role FROM invites WHERE email=? AND accepted_at IS NULL AND expires_at>?`, email, time.Now().Unix()).Scan(&inviteID, &invRole)
	switch {
	case err == nil:
		role = invRole
	case !errors.Is(err, sql.ErrNoRows):
		return 0, err
	case p.Domains != "" && inList(p.Domains, domain):
		role = p.Role
	case inList(a.Settings.Get("login.domains"), domain):
		role = "reader"
	case a.Settings.Bool("login.signup"):
		role = "reader"
	default:
		return 0, ErrNotInvited
	}
	if !validRole(role) {
		role = "reader"
	}
	var exists int
	if err := a.DB.Read().QueryRowContext(ctx, `SELECT count(*) FROM users WHERE email=?`, email).Scan(&exists); err != nil {
		return 0, err
	}
	if exists > 0 {
		return 0, fmt.Errorf("an account for %s already exists with another sign-in; sign in that way and link this one in Settings, or ask an administrator", email)
	}
	err = a.DB.WriteUrgent(ctx, func(tx *sql.Tx) error {
		now := time.Now().Unix()
		res, err := tx.ExecContext(ctx, `INSERT INTO users(email,name,role,feed_token,created_at) VALUES(?,?,?,?,?)`, email, trunc(f.Name, 120), role, secret.Token(18), now)
		if err != nil {
			return err
		}
		id, _ = res.LastInsertId()
		if _, err := tx.ExecContext(ctx, `INSERT INTO identities(provider,subject,user_id,email,created_at) VALUES(?,?,?,?,?)`, p.ID, f.Subject, id, email, now); err != nil {
			return err
		}
		if inviteID != 0 {
			_, err = tx.ExecContext(ctx, `UPDATE invites SET accepted_at=? WHERE id=?`, now, inviteID)
		}
		return err
	})
	return id, err
}

// Link attaches another provider to an account, at the owner's request.
func (a *Auth) Link(ctx context.Context, userID int64, p Provider, f Profile) error {
	var other int64
	err := a.DB.Read().QueryRowContext(ctx, `SELECT user_id FROM identities WHERE provider=? AND subject=?`, p.ID, f.Subject).Scan(&other)
	if err == nil {
		if other == userID {
			return nil
		}
		return errors.New("that sign-in already belongs to another account")
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	return a.DB.ExecUrgent(ctx, `INSERT INTO identities(provider,subject,user_id,email,created_at) VALUES(?,?,?,?,?)`, p.ID, f.Subject, userID, f.Email, time.Now().Unix())
}

func inList(list, v string) bool {
	if v == "" {
		return false
	}
	for _, x := range strings.FieldsFunc(list, func(r rune) bool { return r == ',' || r == ' ' || r == '\n' }) {
		if strings.EqualFold(strings.TrimPrefix(strings.TrimSpace(x), "@"), v) {
			return true
		}
	}
	return false
}
