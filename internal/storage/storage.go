// Package storage is the durable object store: an S3-compatible bucket, or a
// local directory when no bucket is configured.
package storage

import (
	"context"
	"errors"
	"io"
	"time"
)

// ErrNotFound means the object does not exist.
var ErrNotFound = errors.New("object not found")

// ErrPrecondition means a conditional write lost.
var ErrPrecondition = errors.New("object changed or already exists")

// ErrNoConditionalWrites means the provider rejected conditional writes.
var ErrNoConditionalWrites = errors.New("the bucket does not support conditional writes")

// Object describes a stored object.
type Object struct {
	Key      string
	Size     int64
	ETag     string
	Modified time.Time
}

// Cond makes a write conditional. The zero value writes unconditionally.
type Cond struct {
	IfAbsent bool   // only if the object does not exist
	IfMatch  string // only if the current ETag equals this
}

// Store is the interface every backend implements.
type Store interface {
	// Put stores body and returns the new ETag.
	Put(ctx context.Context, key string, body []byte, contentType string, c Cond) (string, error)
	// PutFile streams a local file.
	PutFile(ctx context.Context, key, path, contentType string) error
	Get(ctx context.Context, key string) (io.ReadCloser, Object, error)
	Head(ctx context.Context, key string) (Object, error)
	// List calls fn for every object under prefix, in key order.
	List(ctx context.Context, prefix string, fn func(Object) error) error
	Delete(ctx context.Context, key string) error
	// Name describes the backend for admin.
	Name() string
}

// ReadAll fetches an object fully, refusing more than limit bytes.
func ReadAll(ctx context.Context, s Store, key string, limit int64) ([]byte, Object, error) {
	r, o, err := s.Get(ctx, key)
	if err != nil {
		return nil, o, err
	}
	defer r.Close()
	b, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return nil, o, err
	}
	if int64(len(b)) > limit {
		return nil, o, errors.New("object is larger than the allowed size")
	}
	return b, o, nil
}
