package s3

import (
	"context"
	"errors"
	"fmt"
	"io"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/smithy-go"
	"github.com/x64c/pola/base/storages"
)

// Storage implements storages.Storage for AWS S3: one bucket, a path being
// the object's key. It supports every operation of the interface.
type Storage struct {
	client *s3.Client
	bucket string
}

// errorCode is the code S3 answered a failed call with, "" if err carries none.
func errorCode(err error) string {
	if apiErr, ok := errors.AsType[smithy.APIError](err); ok {
		return apiErr.ErrorCode()
	}
	return ""
}

// missing marks S3's answer that there is no object at the key as
// storages.ErrNotFound, keeping the cause in the chain; any other error passes
// through unchanged.
//
// S3 says it as NoSuchKey, except to a HEAD, whose reply has no body to carry
// a code: there it is a bare 404, read as NotFound. A bare 404 is also all a
// HEAD gets for a bucket that is not there, so the two cannot be told apart on
// that call.
func missing(err error) error {
	switch errorCode(err) {
	case "NoSuchKey", "NotFound":
		return fmt.Errorf("%w: %w", storages.ErrNotFound, err)
	}
	return err
}

// head asks S3 for what it has on record about the object.
func (s *Storage) head(ctx context.Context, path string) (*s3.HeadObjectOutput, error) {
	out, err := s.client.HeadObject(ctx, &s3.HeadObjectInput{
		Bucket: aws.String(s.bucket),
		Key:    aws.String(path),
	})
	if err != nil {
		return nil, missing(err)
	}
	return out, nil
}

func (s *Storage) Exists(ctx context.Context, path string) (bool, error) {
	if _, err := s.head(ctx, path); err != nil {
		if errors.Is(err, storages.ErrNotFound) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

func (s *Storage) Get(ctx context.Context, path string) (io.ReadCloser, error) {
	out, err := s.client.GetObject(ctx, &s3.GetObjectInput{
		Bucket: aws.String(s.bucket),
		Key:    aws.String(path),
	})
	if err != nil {
		return nil, missing(err)
	}
	return out.Body, nil
}

func (s *Storage) Put(ctx context.Context, path string, r io.Reader) error {
	_, err := s.client.PutObject(ctx, &s3.PutObjectInput{
		Bucket: aws.String(s.bucket),
		Key:    aws.String(path),
		Body:   r,
	})
	return err
}

func (s *Storage) Delete(ctx context.Context, path string) error {
	_, err := s.client.DeleteObject(ctx, &s3.DeleteObjectInput{
		Bucket: aws.String(s.bucket),
		Key:    aws.String(path),
	})
	return err
}

func (s *Storage) Size(ctx context.Context, path string) (int64, error) {
	out, err := s.head(ctx, path)
	if err != nil {
		return 0, err
	}
	if out.ContentLength == nil {
		return 0, fmt.Errorf("header Content-Length is nil for %q", path)
	}
	return *out.ContentLength, nil
}

// Copy copies an object within the same bucket.
func (s *Storage) Copy(ctx context.Context, src string, dst string) error {
	_, err := s.client.CopyObject(ctx, &s3.CopyObjectInput{
		Bucket:     aws.String(s.bucket),
		CopySource: aws.String(s.bucket + "/" + src),
		Key:        aws.String(dst),
	})
	return missing(err)
}

func (s *Storage) Move(ctx context.Context, src string, dst string) error {
	if err := s.Copy(ctx, src, dst); err != nil {
		return err
	}
	return s.Delete(ctx, src)
}

// StoredMeta is one HEAD of the object: the Content-Type and the length S3
// holds for it. S3 holds a Content-Type for every object — the one given when
// the object was written, or its own default when none was given.
func (s *Storage) StoredMeta(ctx context.Context, path string) (storages.StoredMeta, error) {
	out, err := s.head(ctx, path)
	if err != nil {
		return storages.StoredMeta{}, err
	}
	if out.ContentLength == nil {
		return storages.StoredMeta{}, fmt.Errorf("header Content-Length is nil for %q", path)
	}
	return storages.StoredMeta{
		ContentType: aws.ToString(out.ContentType),
		Size:        *out.ContentLength,
	}, nil
}

// LeadingBytes is one GET of the range holding the first n bytes.
func (s *Storage) LeadingBytes(ctx context.Context, path string, n int) ([]byte, error) {
	if n < 0 {
		return nil, fmt.Errorf("s3 storage: LeadingBytes: negative n (%d)", n)
	}
	if n == 0 {
		// No range holds zero bytes; what is left to answer is whether the
		// object is there.
		if _, err := s.head(ctx, path); err != nil {
			return nil, err
		}
		return []byte{}, nil
	}
	out, err := s.client.GetObject(ctx, &s3.GetObjectInput{
		Bucket: aws.String(s.bucket),
		Key:    aws.String(path),
		Range:  aws.String(fmt.Sprintf("bytes=0-%d", n-1)),
	})
	if err != nil {
		if errorCode(err) == "InvalidRange" {
			// The object is there and empty: a range starting at its first
			// byte cannot be satisfied only when it has no bytes.
			return []byte{}, nil
		}
		return nil, missing(err)
	}
	defer func() { _ = out.Body.Close() }()
	// Bounded on this side too: a reply longer than the range asked for must
	// not be read whole into memory.
	return io.ReadAll(io.LimitReader(out.Body, int64(n)))
}
