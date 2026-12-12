// SPDX-License-Identifier: Apache-2.0

package files

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"sync"
	"time"
)

// ArchiveRetentionMode is the retention mode of every object of a legal archive, and of
// the default retention that its bucket must have.
const ArchiveRetentionMode = "GOVERNANCE"

// ArchiveStore is what the manager holds of the object store of the legal archive: it can
// ask whether the bucket is what a legal archive needs, and it can write an object that is
// retained. That is all. There is no method that deletes an object or a version of one, no
// method that reads one, and none that changes, shortens or lifts a retention: what is in
// the archive is corrected or removed by whoever runs the object store, never by the
// manager.
//
// The archive is a bucket of its own. It does not go through Service: an object of the
// archive has no file record, no retention job and no URL.
type ArchiveStore interface {
	// CheckBucket asks the object store whether the bucket is what a legal archive needs:
	// it exists, object lock is enabled, its default retention has the mode
	// ArchiveRetentionMode, and it has a default encryption. A bucket that answers and is
	// not so is a BucketNotCompliantError (ErrBucketNotCompliant); an object store that
	// does not answer is ErrObjectStoreUnreachable, because nothing is known about the
	// bucket then; one that refuses the question is an error that is neither.
	CheckBucket(ctx context.Context) error
	// PutRetained writes the object of the key with the retention mode
	// ArchiveRetentionMode until retainUntil. It is ObjectStore.Put in everything else:
	// the object is written once (ErrObjectExists when the key has one), size is the
	// number of bytes of r or -1 when it is not known, and the content is sent while it is
	// read.
	PutRetained(ctx context.Context, key string, r io.Reader, size int64, contentType string, retainUntil time.Time) (ObjectInfo, error)
}

// ErrBucketNotCompliant is returned by ArchiveStore.CheckBucket for a bucket that answers
// and is not what a legal archive needs. The error is a BucketNotCompliantError.
var ErrBucketNotCompliant = errors.New("the bucket is not what a legal archive needs")

// What a bucket can lack to be the bucket of a legal archive, in fixed words.
const (
	BucketLacksExistence      = "does not exist"
	BucketLacksObjectLock     = "has no object lock"
	BucketLacksRetention      = "has no default retention"
	BucketLacksGovernanceMode = "has a default retention whose mode is not GOVERNANCE"
	BucketLacksEncryption     = "has no default encryption"
)

// BucketNotCompliantError says what the bucket of a legal archive lacks. Lacks is one of
// the BucketLacks constants: fixed words that hold nothing of what the object store said,
// so that they can be shown to the caller of the control plane.
type BucketNotCompliantError struct {
	Bucket string
	Lacks  string
}

func (e *BucketNotCompliantError) Error() string {
	return fmt.Sprintf("object store: %s: the bucket %q %s", ErrBucketNotCompliant, e.Bucket, e.Lacks)
}

// Is makes every BucketNotCompliantError an ErrBucketNotCompliant.
func (e *BucketNotCompliantError) Is(target error) bool {
	return target == ErrBucketNotCompliant
}

// ErrArchiveNotReady is returned by ArchiveProvider.Store while the store of the legal
// archive could not be made.
var ErrArchiveNotReady = errors.New("the store of the legal archive is not ready")

// ArchiveProvider hands out the store of the legal archive, as Provider hands out the file
// service: the store is there from the start when it could be made while the manager
// started, and otherwise Store answers ErrArchiveNotReady and Run tries again until it is
// made. Nothing about the legal archive keeps the manager from starting.
//
// Make one with NewArchiveProvider or NewDeferredArchiveProvider. It is safe for
// concurrent use.
type ArchiveProvider struct {
	deferred[ArchiveStore]
}

func newArchiveProvider() *ArchiveProvider {
	return &ArchiveProvider{deferred[ArchiveStore]{
		RetryPause: DefaultProviderRetryPause,
		RetryMax:   DefaultProviderRetryMax,
		what:       "store of the legal archive",
		notReady:   ErrArchiveNotReady,
	}}
}

// NewArchiveProvider returns the provider of a store of the legal archive that is made.
func NewArchiveProvider(store ArchiveStore) (*ArchiveProvider, error) {
	if store == nil {
		return nil, errors.New("files: no store of the legal archive")
	}
	p := newArchiveProvider()
	p.value, p.made = store, true
	return p, nil
}

// NewDeferredArchiveProvider returns the provider of a store of the legal archive that
// could not be made yet: cause says why, and build is what Run calls to try again. build
// must be safe to call more than once and must not put the value of a secret into its
// error, which is logged.
func NewDeferredArchiveProvider(build func(ctx context.Context) (ArchiveStore, error), cause error) (*ArchiveProvider, error) {
	switch {
	case build == nil:
		return nil, errors.New("files: nothing to make the store of the legal archive with")
	case cause == nil:
		return nil, errors.New("files: no reason why the store of the legal archive is not made")
	}
	p := newArchiveProvider()
	p.build = func(ctx context.Context) (ArchiveStore, bool, error) {
		store, err := build(ctx)
		return store, store != nil, err
	}
	p.cause = cause
	return p, nil
}

// Store returns the store of the legal archive. While it is not made the error wraps
// ErrArchiveNotReady and the reason of the last try, which names configuration keys and
// references and never the value of a secret.
func (p *ArchiveProvider) Store() (ArchiveStore, error) {
	return p.get()
}

// RetainedObject is an object of a MemoryArchiveStore.
type RetainedObject struct {
	Key         string
	Content     []byte
	ContentType string
	RetainUntil time.Time
}

// MemoryArchiveStore is an ArchiveStore that keeps its objects in memory, for tests. Like
// the object store of a legal archive it has no way to remove or to replace an object.
// What a test can do on top is read what was written, and say what the bucket answers to
// CheckBucket.
type MemoryArchiveStore struct {
	mu       sync.Mutex
	objects  map[string]RetainedObject
	checkErr error
	checks   int
}

// NewMemoryArchiveStore returns an empty archive store whose bucket is what a legal
// archive needs.
func NewMemoryArchiveStore() *MemoryArchiveStore {
	return &MemoryArchiveStore{objects: map[string]RetainedObject{}}
}

// SetCheckError makes CheckBucket answer with err from now on; nil for a bucket that is
// what a legal archive needs.
func (s *MemoryArchiveStore) SetCheckError(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.checkErr = err
}

// Checks returns how often CheckBucket was called.
func (s *MemoryArchiveStore) Checks() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.checks
}

func (s *MemoryArchiveStore) CheckBucket(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.checks++
	return s.checkErr
}

func (s *MemoryArchiveStore) PutRetained(ctx context.Context, key string, r io.Reader, size int64, contentType string, retainUntil time.Time) (ObjectInfo, error) {
	switch {
	case key == "":
		return ObjectInfo{}, errors.New("put retained object: no key")
	case size < -1:
		return ObjectInfo{}, fmt.Errorf("put retained object %s: invalid size %d", key, size)
	case retainUntil.IsZero():
		return ObjectInfo{}, fmt.Errorf("put retained object %s: no time until which it is retained", key)
	}
	content, err := io.ReadAll(r)
	if err != nil {
		return ObjectInfo{}, fmt.Errorf("put retained object %s: %w", key, err)
	}
	if err := ctx.Err(); err != nil {
		return ObjectInfo{}, fmt.Errorf("put retained object %s: %w", key, err)
	}
	if size >= 0 && int64(len(content)) != size {
		return ObjectInfo{}, fmt.Errorf("put retained object %s: %d bytes were announced and %d came", key, size, len(content))
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, exists := s.objects[key]; exists {
		return ObjectInfo{}, fmt.Errorf("put retained object %s: %w", key, ErrObjectExists)
	}
	s.objects[key] = RetainedObject{Key: key, Content: content, ContentType: contentType, RetainUntil: retainUntil.UTC()}
	return ObjectInfo{Key: key, Size: int64(len(content)), ContentType: contentType}, nil
}

// Keys returns the keys of the objects, sorted.
func (s *MemoryArchiveStore) Keys() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	keys := make([]string, 0, len(s.objects))
	for key := range s.objects {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	return keys
}

// Object returns a copy of the object of the key.
func (s *MemoryArchiveStore) Object(key string) (RetainedObject, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	object, exists := s.objects[key]
	object.Content = slices.Clone(object.Content)
	return object, exists
}
