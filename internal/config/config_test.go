package config

import (
	"strings"
	"testing"
)

// DB_DIR may be in memory. Without a bucket the disk has the only copy.
func TestDatabaseStaysOnDiskWithoutABucket(t *testing.T) {
	t.Setenv("SECRET_KEY", strings.Repeat("k", 40))
	t.Setenv("CACHE_DIR", "/somewhere/cache")
	t.Setenv("DB_DIR", "/live")
	for _, k := range []string{"MODE", "BASE_URL", "STORAGE_DRIVER", "S3_BUCKET", "ADMIN_USERNAME", "TRUSTED_PROXIES", "OCR_WORKERS", "NOTICES_ENABLED"} {
		t.Setenv(k, "")
	}
	for _, driver := range []string{"", "local"} {
		t.Setenv("STORAGE_DRIVER", driver)
		c, err := Load()
		if err != nil {
			t.Fatal(err)
		}
		if c.LiveDir() != "/somewhere/cache" {
			t.Errorf("with driver %q the database would be in %s", c.StorageDriver, c.LiveDir())
		}
	}
	for k, v := range map[string]string{"STORAGE_DRIVER": "s3", "S3_BUCKET": "b", "S3_ACCESS_KEY": "a", "S3_SECRET_KEY": "s"} {
		t.Setenv(k, v)
	}
	if c, err := Load(); err != nil || c.LiveDir() != "/live" {
		t.Error(c.LiveDir(), err)
	}
	t.Setenv("DB_DIR", "")
	if c, err := Load(); err != nil || c.LiveDir() != "/somewhere/cache" {
		t.Error(c.LiveDir(), err)
	}
}
