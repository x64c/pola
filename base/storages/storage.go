package storages

import (
	"context"
	"errors"
	"io"
)

// ErrNotFound is returned when there is no object at the path asked for.
var ErrNotFound = errors.New("storages: object not found")

// ErrNotSupported is returned by an operation the storage cannot perform.
// It says so about the storage, whatever the path: asking again gets the
// same answer.
var ErrNotSupported = errors.New("storages: operation not supported")

// StoredMeta is what a storage has on record about an object, besides its
// content.
type StoredMeta struct {
	// ContentType is the type label stored with the object, exactly as it was
	// stored. Nothing here has looked at the content: the label is whatever
	// the object was given when it was written. Empty if the object has none.
	ContentType string
	// Size is the length of the content in bytes.
	Size int64
}

// Storage is one place objects are kept, each under a path.
//
// Every storage has every method. An implementation that cannot perform one
// returns ErrNotSupported from it, so a caller makes the same call on any
// storage and reads the outcome from the error:
//
//   - ErrNotSupported: this storage cannot do it;
//   - ErrNotFound: it can, and there is no object at the path;
//   - any other error: it tried and failed.
//
// Test with errors.Is: an implementation may wrap either one around the cause.
type Storage interface {
	Exists(ctx context.Context, path string) (bool, error)
	// Get opens the object's content. ErrNotFound if there is none at path.
	Get(ctx context.Context, path string) (io.ReadCloser, error)
	Put(ctx context.Context, path string, r io.Reader) error
	Delete(ctx context.Context, path string) error
	// Size is the length of the object's content in bytes. ErrNotFound if
	// there is none at path.
	Size(ctx context.Context, path string) (int64, error)
	// Copy writes the object at src to dst as well. ErrNotFound if there is
	// none at src.
	Copy(ctx context.Context, src string, dst string) error
	// Move takes the object at src to dst. ErrNotFound if there is none at src.
	Move(ctx context.Context, src string, dst string) error

	// StoredMeta reports what the storage has on record about the object,
	// without reading its content.
	//
	// ErrNotSupported from a storage that keeps no such record with its
	// objects (for example, a plain directory of files keeps no type label).
	// ErrNotFound if there is no object at path.
	StoredMeta(ctx context.Context, path string) (StoredMeta, error)

	// LeadingBytes reads up to n bytes from the start of the object, without
	// fetching the rest of it. Fewer than n come back when the object is
	// shorter, and none from an empty object; neither is an error. The bytes
	// are held in memory, so n is meant to be small. A negative n is an error.
	//
	// ErrNotSupported from a storage that cannot read just a part of an
	// object. ErrNotFound if there is no object at path.
	LeadingBytes(ctx context.Context, path string, n int) ([]byte, error)
}
