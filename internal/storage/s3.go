package storage

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/feature/s3/manager"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/smithy-go"

	"github.com/vimarsh244/vidhikosh/internal/config"
)

// S3 is an S3-compatible bucket.
type S3 struct {
	c      *s3.Client
	bucket string
	prefix string
	name   string
}

// NewS3 connects to a bucket. No request is made until first use.
func NewS3(cfg config.S3) *S3 {
	region := cfg.Region
	if region == "" {
		region = "auto"
	}
	o := s3.Options{
		Region:       region,
		Credentials:  credentials.NewStaticCredentialsProvider(cfg.AccessKey, cfg.SecretKey, ""),
		UsePathStyle: cfg.PathStyle,
		// R2, B2 and MinIO do not all accept the SDK's newer default checksums.
		RequestChecksumCalculation: aws.RequestChecksumCalculationWhenRequired,
		ResponseChecksumValidation: aws.ResponseChecksumValidationWhenRequired,
	}
	if cfg.Endpoint != "" {
		o.BaseEndpoint = aws.String(cfg.Endpoint)
	}
	p := cfg.Prefix
	if p != "" {
		p += "/"
	}
	host := strings.TrimPrefix(strings.TrimPrefix(cfg.Endpoint, "https://"), "http://")
	if host == "" {
		host = "AWS S3"
	}
	return &S3{c: s3.New(o), bucket: cfg.Bucket, prefix: p, name: fmt.Sprintf("%s on %s", cfg.Bucket, host)}
}

// Name implements Store.
func (s *S3) Name() string { return s.name }

// Put implements Store.
func (s *S3) Put(ctx context.Context, key string, body []byte, ct string, c Cond) (string, error) {
	in := &s3.PutObjectInput{Bucket: &s.bucket, Key: aws.String(s.prefix + key), Body: bytes.NewReader(body), ContentType: aws.String(ct)}
	if c.IfAbsent {
		in.IfNoneMatch = aws.String("*")
	}
	if c.IfMatch != "" {
		in.IfMatch = aws.String(c.IfMatch)
	}
	out, err := s.c.PutObject(ctx, in)
	if err != nil {
		return "", s.mapErr(err)
	}
	return aws.ToString(out.ETag), nil
}

// PutFile implements Store.
func (s *S3) PutFile(ctx context.Context, key, path, ct string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	up := manager.NewUploader(s.c)
	_, err = up.Upload(ctx, &s3.PutObjectInput{Bucket: &s.bucket, Key: aws.String(s.prefix + key), Body: f, ContentType: aws.String(ct)})
	return s.mapErr(err)
}

// Get implements Store.
func (s *S3) Get(ctx context.Context, key string) (io.ReadCloser, Object, error) {
	out, err := s.c.GetObject(ctx, &s3.GetObjectInput{Bucket: &s.bucket, Key: aws.String(s.prefix + key)})
	if err != nil {
		return nil, Object{}, s.mapErr(err)
	}
	return out.Body, Object{Key: key, Size: aws.ToInt64(out.ContentLength), ETag: aws.ToString(out.ETag), Modified: aws.ToTime(out.LastModified)}, nil
}

// Head implements Store.
func (s *S3) Head(ctx context.Context, key string) (Object, error) {
	out, err := s.c.HeadObject(ctx, &s3.HeadObjectInput{Bucket: &s.bucket, Key: aws.String(s.prefix + key)})
	if err != nil {
		return Object{}, s.mapErr(err)
	}
	return Object{Key: key, Size: aws.ToInt64(out.ContentLength), ETag: aws.ToString(out.ETag), Modified: aws.ToTime(out.LastModified)}, nil
}

// List implements Store.
func (s *S3) List(ctx context.Context, prefix string, fn func(Object) error) error {
	p := s3.NewListObjectsV2Paginator(s.c, &s3.ListObjectsV2Input{Bucket: &s.bucket, Prefix: aws.String(s.prefix + prefix)})
	for p.HasMorePages() {
		page, err := p.NextPage(ctx)
		if err != nil {
			return s.mapErr(err)
		}
		for _, o := range page.Contents {
			err := fn(Object{Key: strings.TrimPrefix(aws.ToString(o.Key), s.prefix), Size: aws.ToInt64(o.Size), ETag: aws.ToString(o.ETag), Modified: aws.ToTime(o.LastModified)})
			if err != nil {
				return err
			}
		}
	}
	return nil
}

// Delete implements Store.
func (s *S3) Delete(ctx context.Context, key string) error {
	_, err := s.c.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: &s.bucket, Key: aws.String(s.prefix + key)})
	if err = s.mapErr(err); errors.Is(err, ErrNotFound) {
		return nil
	}
	return err
}

func (s *S3) mapErr(err error) error {
	if err == nil {
		return nil
	}
	var re interface{ HTTPStatusCode() int }
	code := 0
	if errors.As(err, &re) {
		code = re.HTTPStatusCode()
	}
	var ae smithy.APIError
	name := ""
	if errors.As(err, &ae) {
		name = ae.ErrorCode()
	}
	switch {
	case name == "NoSuchBucket":
		return fmt.Errorf("bucket %q does not exist: %w", s.bucket, err)
	case code == http.StatusNotFound, name == "NoSuchKey", name == "NotFound":
		return ErrNotFound
	// 409 is returned when two conditional writes race.
	case code == http.StatusPreconditionFailed, code == http.StatusConflict:
		return ErrPrecondition
	case code == http.StatusNotImplemented:
		return fmt.Errorf("%w: %v", ErrNoConditionalWrites, err)
	}
	return err
}
