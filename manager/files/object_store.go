// SPDX-License-Identifier: Apache-2.0

package files

import (
	"context"
	"errors"
	"io"
	"time"
)

var (
	// ErrObjectNotFound is returned when there is no object with the key.
	ErrObjectNotFound = errors.New("object not found")
	// ErrObjectExists is returned by Put when the key has an object already: an object
	// is written once.
	ErrObjectExists = errors.New("object exists")
	// ErrPresignNotSupported is returned by a backend that cannot pre-sign URLs.
	ErrPresignNotSupported = errors.New("backend cannot pre-sign URLs")
	// ErrInvalidRange is returned by Get for a range that the object does not have.
	ErrInvalidRange = errors.New("invalid range")
)

// ObjectInfo is what an object store says about an object.
type ObjectInfo struct {
	Key          string
	Size         int64
	ContentType  string
	ETag         string
	LastModified time.Time
}

// ObjectStore keeps the content of the files under their object keys. It knows nothing
// about orgs: the keys that the Service gives it start with the id of the owner.
type ObjectStore interface {
	// Put stores what r gives as a new object. It never replaces an object: a key that
	// has one already is ErrObjectExists, also when two callers write the same key at
	// the same time (one of them wins). size is the number of bytes that r gives, or -1
	// when it is not known: the content is then sent in parts while it is read. When
	// Put fails nothing is stored under the key by this call.
	Put(ctx context.Context, key string, r io.Reader, size int64, contentType string) (ObjectInfo, error)
	// Get returns the content of an object from the byte rangeStart to the byte rangeEnd,
	// both counted from 0 and included, and what is known about the whole object.
	// rangeEnd -1 reads to the end, and -1, -1 the whole object. The caller closes the
	// reader. No such object is ErrObjectNotFound; a range that starts after the end of
	// the object, or that is not a range, ErrInvalidRange.
	Get(ctx context.Context, key string, rangeStart, rangeEnd int64) (io.ReadCloser, ObjectInfo, error)
	// Stat returns what is known about an object, or ErrObjectNotFound.
	Stat(ctx context.Context, key string) (ObjectInfo, error)
	// Delete deletes an object. Deleting an object that does not exist is not an error.
	Delete(ctx context.Context, key string) error
	// PresignGet returns a URL with which the object can be read until the lifetime is
	// over, by anybody who has the URL and without any other credential.
	PresignGet(ctx context.Context, key string, ttl time.Duration) (string, error)
	// PresignPut returns a URL with which the object can be written once with a PUT
	// until the lifetime is over, and the headers that the request must carry: the
	// signature covers them. The URL cannot replace an object that exists.
	PresignPut(ctx context.Context, key string, ttl time.Duration) (string, map[string]string, error)
}

// checkRange reports whether rangeStart and rangeEnd are a range that Get accepts.
func checkRange(rangeStart, rangeEnd int64) error {
	switch {
	case rangeStart == -1 && rangeEnd == -1:
		return nil
	case rangeStart < 0, rangeEnd < -1, rangeEnd != -1 && rangeEnd < rangeStart:
		return ErrInvalidRange
	}
	return nil
}
