package storage

import (
	"context"
	"errors"
	"os"
	"testing"

	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/vimarsh244/vidhikosh/internal/config"
)

// TestS3 runs against a real server when TEST_S3_ENDPOINT is set.
func TestS3(t *testing.T) {
	ep := os.Getenv("TEST_S3_ENDPOINT")
	if ep == "" {
		t.Skip("TEST_S3_ENDPOINT not set")
	}
	b := os.Getenv("TEST_S3_BUCKET")
	s := NewS3(config.S3{Endpoint: ep, Region: "us-east-1", Bucket: b, AccessKey: os.Getenv("TEST_S3_ACCESS_KEY"), SecretKey: os.Getenv("TEST_S3_SECRET_KEY"), PathStyle: true, Prefix: "storetest"})
	ctx := context.Background()
	s.c.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: &b})
	conformance(t, s)
}

func TestLocal(t *testing.T) {
	s, err := NewLocal(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	conformance(t, s)
	for _, k := range []string{"../x", "/etc/passwd", "a/../../b", ""} {
		if _, err := s.Put(context.Background(), k, nil, "", Cond{}); err == nil {
			t.Errorf("accepted key %q", k)
		}
	}
}

func conformance(t *testing.T, s Store) {
	ctx := context.Background()
	s.Delete(ctx, "a/1")
	s.Delete(ctx, "a/2")
	if _, _, err := s.Get(ctx, "a/1"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing object: %v", err)
	}
	if _, err := s.Head(ctx, "a/1"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing head: %v", err)
	}
	e1, err := s.Put(ctx, "a/1", []byte("one"), "text/plain", Cond{IfAbsent: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Put(ctx, "a/1", []byte("no"), "text/plain", Cond{IfAbsent: true}); !errors.Is(err, ErrPrecondition) {
		t.Fatalf("IfAbsent: %v", err)
	}
	if _, err := s.Put(ctx, "a/1", []byte("no"), "text/plain", Cond{IfMatch: `"00000000000000000000000000000000"`}); !errors.Is(err, ErrPrecondition) {
		t.Fatalf("IfMatch: %v", err)
	}
	if _, err := s.Put(ctx, "a/1", []byte("two"), "text/plain", Cond{IfMatch: e1}); err != nil {
		t.Fatal(err)
	}
	b, o, err := ReadAll(ctx, s, "a/1", 100)
	if err != nil || string(b) != "two" || o.Size != 3 {
		t.Fatal(string(b), o, err)
	}
	if _, _, err := ReadAll(ctx, s, "a/1", 2); err == nil {
		t.Fatal("size limit ignored")
	}
	f := t.TempDir() + "/f"
	os.WriteFile(f, []byte("file"), 0o600)
	if err := s.PutFile(ctx, "a/2", f, "text/plain"); err != nil {
		t.Fatal(err)
	}
	var keys []string
	if err := s.List(ctx, "a/", func(o Object) error { keys = append(keys, o.Key); return nil }); err != nil || len(keys) != 2 || keys[0] != "a/1" {
		t.Fatal(keys, err)
	}
	for range 2 {
		if err := s.Delete(ctx, "a/1"); err != nil {
			t.Fatal(err)
		}
	}
}
