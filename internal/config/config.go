// Package config reads the few settings that must exist before the database
// is open. Everything else lives in the settings table and is edited in admin.
package config

import (
	"fmt"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// S3 describes one S3-compatible bucket.
type S3 struct {
	Endpoint  string
	Region    string
	Bucket    string
	AccessKey string
	SecretKey string
	PathStyle bool
	Prefix    string
}

// Configured reports whether a bucket was named.
func (s S3) Configured() bool { return s.Bucket != "" }

// Config is the start-up configuration.
type Config struct {
	BaseURL        string
	ListenAddr     string
	Mode           string // app | agent
	SecretKey      string
	TrustedProxies []netip.Prefix
	CacheDir       string
	DBDir          string // see LiveDir

	StorageDriver string // s3 | local
	S3            S3
	Mirror        S3

	AdminUsername     string
	AdminPassword     string
	AdminPasswordHash string

	OCRWorkers     int
	FetchUserAgent string
	NoticesEnabled bool

	AgentURL   string
	AgentToken string
}

// DefaultUserAgent identifies the fetcher honestly to the sites it reads.
const DefaultUserAgent = "Vidhikosh/0.1 (self-hosted document library)"

// Load reads the environment.
func Load() (Config, error) {
	c := Config{
		BaseURL:           strings.TrimRight(env("BASE_URL", "http://localhost:8080"), "/"),
		ListenAddr:        env("LISTEN_ADDR", ":8080"),
		Mode:              env("MODE", "app"),
		SecretKey:         os.Getenv("SECRET_KEY"),
		CacheDir:          env("CACHE_DIR", "./cache"),
		StorageDriver:     env("STORAGE_DRIVER", ""),
		S3:                s3env("S3_"),
		Mirror:            s3env("MIRROR_S3_"),
		AdminUsername:     os.Getenv("ADMIN_USERNAME"),
		AdminPassword:     os.Getenv("ADMIN_PASSWORD"),
		AdminPasswordHash: os.Getenv("ADMIN_PASSWORD_HASH"),
		FetchUserAgent:    env("FETCH_USER_AGENT", DefaultUserAgent),
		AgentURL:          strings.TrimRight(os.Getenv("AGENT_URL"), "/"),
		AgentToken:        os.Getenv("AGENT_TOKEN"),
	}
	var err error
	if c.OCRWorkers, err = strconv.Atoi(env("OCR_WORKERS", "2")); err != nil || c.OCRWorkers < 0 {
		return c, fmt.Errorf("OCR_WORKERS must be a whole number of 0 or more")
	}
	if c.NoticesEnabled, err = boolEnv("NOTICES_ENABLED", false); err != nil {
		return c, err
	}
	for _, p := range strings.Split(os.Getenv("TRUSTED_PROXIES"), ",") {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		if !strings.Contains(p, "/") {
			a, err := netip.ParseAddr(p)
			if err != nil {
				return c, fmt.Errorf("TRUSTED_PROXIES: %q is not an address", p)
			}
			c.TrustedProxies = append(c.TrustedProxies, netip.PrefixFrom(a, a.BitLen()))
			continue
		}
		pre, err := netip.ParsePrefix(p)
		if err != nil {
			return c, fmt.Errorf("TRUSTED_PROXIES: %q is not a network", p)
		}
		c.TrustedProxies = append(c.TrustedProxies, pre)
	}
	if c.CacheDir, err = filepath.Abs(c.CacheDir); err != nil {
		return c, err
	}
	if c.StorageDriver == "" {
		c.StorageDriver = "local"
		if c.S3.Configured() {
			c.StorageDriver = "s3"
		}
	}
	// DB_DIR may be in memory, so without a bucket it would lose everything.
	if d := os.Getenv("DB_DIR"); d != "" && c.StorageDriver == "s3" {
		if c.DBDir, err = filepath.Abs(d); err != nil {
			return c, err
		}
	}
	return c, c.validate()
}

func (c Config) validate() error {
	u, err := url.Parse(c.BaseURL)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return fmt.Errorf("BASE_URL must be a full http or https address")
	}
	switch c.Mode {
	case "agent":
		if c.AgentURL == "" || c.AgentToken == "" {
			return fmt.Errorf("agent mode needs AGENT_URL and AGENT_TOKEN")
		}
		return nil
	case "app":
	default:
		return fmt.Errorf("MODE must be app or agent")
	}
	if len(c.SecretKey) < 32 {
		return fmt.Errorf("SECRET_KEY must be at least 32 characters (try: openssl rand -hex 32)")
	}
	switch c.StorageDriver {
	case "local":
	case "s3":
		if !c.S3.Configured() || c.S3.AccessKey == "" || c.S3.SecretKey == "" {
			return fmt.Errorf("STORAGE_DRIVER=s3 needs S3_BUCKET, S3_ACCESS_KEY and S3_SECRET_KEY")
		}
	default:
		return fmt.Errorf("STORAGE_DRIVER must be s3 or local")
	}
	if c.AdminUsername != "" && c.AdminPassword == "" && c.AdminPasswordHash == "" {
		return fmt.Errorf("ADMIN_USERNAME is set without ADMIN_PASSWORD or ADMIN_PASSWORD_HASH")
	}
	return nil
}

// LiveDir is where the live databases are: DB_DIR, or the cache.
func (c Config) LiveDir() string {
	if c.DBDir != "" {
		return c.DBDir
	}
	return c.CacheDir
}

// Secure reports whether the public address is HTTPS.
func (c Config) Secure() bool { return strings.HasPrefix(c.BaseURL, "https://") }

func s3env(p string) S3 {
	ps, _ := boolEnv(p+"PATH_STYLE", true)
	return S3{
		Endpoint:  strings.TrimRight(os.Getenv(p+"ENDPOINT"), "/"),
		Region:    env(p+"REGION", "auto"),
		Bucket:    os.Getenv(p + "BUCKET"),
		AccessKey: os.Getenv(p + "ACCESS_KEY"),
		SecretKey: os.Getenv(p + "SECRET_KEY"),
		PathStyle: ps,
		Prefix:    strings.Trim(os.Getenv(p+"PREFIX"), "/"),
	}
}

func env(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

func boolEnv(k string, def bool) (bool, error) {
	v := os.Getenv(k)
	if v == "" {
		return def, nil
	}
	b, err := strconv.ParseBool(v)
	if err != nil {
		return def, fmt.Errorf("%s must be true or false", k)
	}
	return b, nil
}
