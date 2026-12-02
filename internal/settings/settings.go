// Package settings holds everything that is changed in admin. Order of
// precedence: environment (VK_ + key in capitals), admin value, default.
package settings

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/vimarsh244/vidhikosh/internal/db"
	"github.com/vimarsh244/vidhikosh/internal/secret"
)

// Kind is how a setting is edited.
type Kind string

// Kinds.
const (
	Text     Kind = "text"
	Long     Kind = "long"
	Bool     Kind = "bool"
	Int      Kind = "int"
	Duration Kind = "duration"
	Choice   Kind = "choice"
	Secret   Kind = "secret"
)

// Def declares one setting.
type Def struct {
	Key, Group, Label, Help string
	Kind                    Kind
	Default                 string
	Choices                 []string
	Min, Max                time.Duration
	MinInt, MaxInt          int
}

// Defs is the full list, in display order.
var Defs = []Def{
	{Key: "site.name", Group: "general", Label: "Name", Kind: Text, Default: "Vidhikosh"},
	{Key: "site.public", Group: "general", Label: "Public read mode", Help: "Let people read and search without signing in.", Kind: Bool, Default: "false"},
	{Key: "site.timezone", Group: "general", Label: "Time zone", Kind: Text, Default: "Asia/Kolkata"},

	{Key: "sync.interval", Group: "storage", Label: "Database sync interval", Help: "How often app.db is copied to the bucket. A hard crash can lose up to this much.", Kind: Duration, Default: "1m", Min: time.Second, Max: 24 * time.Hour},
	{Key: "sync.urgent", Group: "storage", Label: "Sync soon after changes people cannot redo", Help: "Notes, settings, users and sign-in providers, within 5 seconds.", Kind: Bool, Default: "true"},
	{Key: "sync.search", Group: "storage", Label: "Search snapshot interval", Help: "0 means only when you press the button.", Kind: Duration, Default: "24h", Min: 0, Max: 7 * 24 * time.Hour},
	{Key: "sync.mirror", Group: "storage", Label: "Mirror bucket interval", Help: "0 means off. Needs MIRROR_S3_* in the environment.", Kind: Duration, Default: "24h", Min: 0, Max: 7 * 24 * time.Hour},
	{Key: "sync.parquet", Group: "storage", Label: "Parquet export interval", Help: "0 means off.", Kind: Duration, Default: "24h", Min: 0, Max: 7 * 24 * time.Hour},
	{Key: "sync.restoretest", Group: "storage", Label: "Restore test interval", Help: "Restores the replica to a scratch file and checks it. 0 means off.", Kind: Duration, Default: "720h", Min: 0, Max: 90 * 24 * time.Hour},

	{Key: "ocr.enabled", Group: "ocr", Label: "Server OCR", Kind: Bool, Default: "true"},
	{Key: "ocr.workers", Group: "ocr", Label: "Pages read at once", Help: "0 uses OCR_WORKERS from the environment.", Kind: Int, Default: "0", MaxInt: 32},
	{Key: "ocr.hours", Group: "ocr", Label: "Background hours", Help: "For example 22-06. Empty means all day. Pages someone is viewing are always read.", Kind: Text, Default: ""},
	{Key: "ocr.hindi", Group: "ocr", Label: "Read Hindi pages", Help: "Gazette Hindi text layers are wrong, so Hindi is read from the image at low priority.", Kind: Bool, Default: "true"},
	{Key: "ocr.minquality", Group: "ocr", Label: "Minimum text quality (0–100)", Help: "Pages scoring lower are read by OCR.", Kind: Int, Default: "55", MaxInt: 100},

	{Key: "fetch.ministries", Group: "fetch", Label: "Gazette ministries to download", Help: "One per line. A gazette is downloaded when its ministry or department contains any of these. Everything else keeps its details only.", Kind: Long, Default: "Finance\nCorporate Affairs\nLabour and Employment\nCommerce and Industry\nLaw and Justice\nReserve Bank of India\nSecurities and Exchange Board\nInsolvency and Bankruptcy Board\nChartered Accountants\nMicro, Small and Medium"},
	{Key: "fetch.maxmb", Group: "fetch", Label: "Largest file to download (MB)", Kind: Int, Default: "80", MinInt: 1, MaxInt: 500},
	{Key: "fetch.alarmdays", Group: "fetch", Label: "Warn when a source has nothing new for (days)", Kind: Int, Default: "14", MinInt: 1, MaxInt: 365},

	{Key: "search.history", Group: "search", Label: "Keep search history", Help: "Used for recent searches and the zero-result list.", Kind: Bool, Default: "true"},

	{Key: "login.signup", Group: "login", Label: "Open sign-up", Help: "Anyone who can sign in with a provider gets a reader account.", Kind: Bool, Default: "false"},
	{Key: "login.domains", Group: "login", Label: "Allowed email domains", Help: "Comma separated. People from these domains may sign in without an invite.", Kind: Text, Default: ""},
	{Key: "login.sessiondays", Group: "login", Label: "Session length (days)", Kind: Int, Default: "30", MinInt: 1, MaxInt: 365},

	{Key: "mcp.enabled", Group: "mcp", Label: "MCP server", Kind: Bool, Default: "true"},
	{Key: "mcp.dcr", Group: "mcp", Label: "Dynamic client registration", Help: "Open WebUI's OAuth 2.1 mode needs this.", Kind: Bool, Default: "true"},
	{Key: "mcp.cimd", Group: "mcp", Label: "Client ID metadata documents", Help: "Preferred by the MCP specification; used by Claude and ChatGPT.", Kind: Bool, Default: "true"},
	{Key: "mcp.tokens", Group: "mcp", Label: "Personal tokens", Kind: Bool, Default: "true"},

	{Key: "smtp.host", Group: "alerts", Label: "SMTP host", Kind: Text},
	{Key: "smtp.port", Group: "alerts", Label: "SMTP port", Kind: Int, Default: "587", MinInt: 1, MaxInt: 65535},
	{Key: "smtp.user", Group: "alerts", Label: "SMTP user", Kind: Text},
	{Key: "smtp.password", Group: "alerts", Label: "SMTP password", Kind: Secret},
	{Key: "smtp.from", Group: "alerts", Label: "From address", Kind: Text},
	{Key: "alerts.hour", Group: "alerts", Label: "Daily digest hour", Help: "0–23, in the site's time zone.", Kind: Int, Default: "8", MaxInt: 23},

	{Key: "imap.host", Group: "inbox", Label: "Mailbox for documents", Help: "An IMAP server with TLS. Attachments from editors go to the inbox for review.", Kind: Text},
	{Key: "imap.user", Group: "inbox", Label: "Mailbox user", Kind: Text},
	{Key: "imap.password", Group: "inbox", Label: "Mailbox password", Kind: Secret},
	{Key: "imap.folder", Group: "inbox", Label: "Folder", Kind: Text, Default: "INBOX"},

	{Key: "embed.enabled", Group: "embed", Label: "Embeddings and hybrid search", Kind: Bool, Default: "false"},
	{Key: "embed.url", Group: "embed", Label: "API address", Help: "OpenAI-compatible, for example https://api.openai.com/v1 or http://ollama:11434/v1.", Kind: Text},
	{Key: "embed.key", Group: "embed", Label: "API key", Kind: Secret},
	{Key: "embed.model", Group: "embed", Label: "Model", Kind: Text, Default: "text-embedding-3-small"},
	{Key: "embed.dims", Group: "embed", Label: "Dimensions", Kind: Int, Default: "512", MinInt: 32, MaxInt: 4096},
	{Key: "embed.price", Group: "embed", Label: "Price per million tokens (USD)", Help: "Only for the cost estimate.", Kind: Text, Default: "0.02"},

	{Key: "agent.enabled", Group: "agent", Label: "Remote fetcher", Help: "Lets an agent on another machine fetch for the hosts below.", Kind: Bool, Default: "false"},
	{Key: "agent.token", Group: "agent", Label: "Agent token", Kind: Secret},
	{Key: "agent.hosts", Group: "agent", Label: "Hosts to fetch through the agent", Help: "Comma separated.", Kind: Text},

	{Key: "notices.enabled", Group: "notices", Label: "Client notices", Help: "Also needs NOTICES_ENABLED=true, and public read mode off.", Kind: Bool, Default: "false"},
}

var byKey = func() map[string]Def {
	m := map[string]Def{}
	for _, d := range Defs {
		m[d.Key] = d
	}
	return m
}()

// Settings is the live view.
type Settings struct {
	db  *db.DB
	box *secret.Box

	mu   sync.RWMutex
	vals map[string]string
	bad  map[string]error
}

// New returns settings with defaults only, until Load.
func New(d *db.DB, master string) *Settings {
	return &Settings{db: d, box: secret.New(master, "settings"), vals: map[string]string{}}
}

// Load reads every value.
func (s *Settings) Load(ctx context.Context) error {
	rows, err := s.db.Read().QueryContext(ctx, `SELECT key, value, secret FROM settings`)
	if err != nil {
		return err
	}
	defer rows.Close()
	vals, bad := map[string]string{}, map[string]error{}
	for rows.Next() {
		var k, v string
		var sec bool
		if err := rows.Scan(&k, &v, &sec); err != nil {
			return err
		}
		if sec {
			p, err := s.box.Open(v, k)
			if err != nil {
				bad[k] = err
				continue
			}
			v = p
		}
		vals[k] = v
	}
	s.mu.Lock()
	s.vals, s.bad = vals, bad
	s.mu.Unlock()
	return rows.Err()
}

// EnvName is the environment variable that overrides key.
func EnvName(key string) string {
	return "VK_" + strings.ToUpper(strings.ReplaceAll(key, ".", "_"))
}

// FromEnv reports whether key is fixed by the environment.
func FromEnv(key string) bool { _, ok := os.LookupEnv(EnvName(key)); return ok }

// Get returns a value.
func (s *Settings) Get(key string) string {
	if v, ok := os.LookupEnv(EnvName(key)); ok {
		return v
	}
	s.mu.RLock()
	v, ok := s.vals[key]
	s.mu.RUnlock()
	if ok {
		return v
	}
	return byKey[key].Default
}

// Bool returns a yes/no value.
func (s *Settings) Bool(key string) bool { b, _ := strconv.ParseBool(s.Get(key)); return b }

// Int returns a number, or the default if unreadable.
func (s *Settings) Int(key string) int {
	n, err := strconv.Atoi(s.Get(key))
	if err != nil {
		n, _ = strconv.Atoi(byKey[key].Default)
	}
	return n
}

// Duration returns a duration, or the default if unreadable or out of range.
func (s *Settings) Duration(key string) time.Duration {
	d, err := time.ParseDuration(s.Get(key))
	def := byKey[key]
	if err != nil || d < def.Min || (def.Max > 0 && d > def.Max) {
		d, _ = time.ParseDuration(def.Default)
	}
	return d
}

// Location returns the site's time zone.
func (s *Settings) Location() *time.Location {
	l, err := time.LoadLocation(s.Get("site.timezone"))
	if err != nil {
		return time.FixedZone("IST", 5*3600+1800)
	}
	return l
}

// Undecryptable lists secrets that SECRET_KEY no longer opens.
func (s *Settings) Undecryptable() []string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var out []string
	for k := range s.bad {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// Check validates a value for key and returns it normalised.
func Check(key, v string) (string, error) {
	d, ok := byKey[key]
	if !ok {
		return "", fmt.Errorf("unknown setting %q", key)
	}
	v = strings.TrimSpace(v)
	switch d.Kind {
	case Bool:
		b, err := strconv.ParseBool(v)
		if err != nil {
			return "", fmt.Errorf("%s must be on or off", d.Label)
		}
		return strconv.FormatBool(b), nil
	case Int:
		n, err := strconv.Atoi(v)
		if err != nil || n < d.MinInt || (d.MaxInt > 0 && n > d.MaxInt) {
			return "", fmt.Errorf("%s must be a whole number from %d to %d", d.Label, d.MinInt, d.MaxInt)
		}
	case Duration:
		x, err := time.ParseDuration(v)
		if err != nil || x < d.Min || (d.Max > 0 && x > d.Max) {
			return "", fmt.Errorf("%s must be between %s and %s, for example 5m or 24h", d.Label, d.Min, d.Max)
		}
		return x.String(), nil
	case Choice:
		for _, c := range d.Choices {
			if c == v {
				return v, nil
			}
		}
		return "", fmt.Errorf("%s is not one of the choices", d.Label)
	}
	return v, nil
}

// Set stores values. An empty secret leaves the stored one unchanged.
func (s *Settings) Set(ctx context.Context, vals map[string]string) error {
	clean := map[string]string{}
	for k, v := range vals {
		if FromEnv(k) {
			continue
		}
		if byKey[k].Kind == Secret && v == "" {
			continue
		}
		c, err := Check(k, v)
		if err != nil {
			return err
		}
		clean[k] = c
	}
	err := s.db.WriteUrgent(ctx, func(tx *sql.Tx) error {
		for k, v := range clean {
			sec := byKey[k].Kind == Secret
			if sec {
				v = s.box.Seal(v, k)
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO settings(key,value,secret,updated_at) VALUES(?,?,?,?)
				ON CONFLICT(key) DO UPDATE SET value=excluded.value, secret=excluded.secret, updated_at=excluded.updated_at`,
				k, v, sec, time.Now().Unix()); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	return s.Load(ctx)
}

// Clear removes stored values so defaults apply again.
func (s *Settings) Clear(ctx context.Context, keys ...string) error {
	for _, k := range keys {
		if err := s.db.ExecUrgent(ctx, `DELETE FROM settings WHERE key=?`, k); err != nil {
			return err
		}
	}
	return s.Load(ctx)
}

// State reads a private marker value that is not an admin setting.
func (s *Settings) State(ctx context.Context, key string) string {
	var v string
	s.db.Read().QueryRowContext(ctx, `SELECT value FROM settings WHERE key=?`, "state."+key).Scan(&v)
	return v
}

// SetState stores a private marker value.
func (s *Settings) SetState(ctx context.Context, key, v string) error {
	return s.db.Exec(ctx, `INSERT INTO settings(key,value,secret,updated_at) VALUES(?,?,0,?)
		ON CONFLICT(key) DO UPDATE SET value=excluded.value, updated_at=excluded.updated_at`, "state."+key, v, time.Now().Unix())
}
