// SPDX-License-Identifier: Apache-2.0

package files

import (
	"bytes"
	"context"
	"crypto/md5" // #nosec G501 -- the ETag of an object, as S3 makes it; not a protection
	"encoding/hex"
	"fmt"
	"io"
	"sync"
	"time"
)

type memoryObject struct {
	content      []byte
	contentType  string
	etag         string
	lastModified time.Time
}

// MemoryObjectStore keeps the objects in memory. It is for development and tests: the
// objects are gone when the process ends, and it cannot pre-sign URLs, so every transfer
// goes through the endpoints of the manager.
type MemoryObjectStore struct {
	mu      sync.Mutex
	objects map[string]*memoryObject
	// now is the clock of the store; nil is the real clock
	now func() time.Time
}

// NewMemoryObjectStore returns an empty object store.
func NewMemoryObjectStore() *MemoryObjectStore {
	return &MemoryObjectStore{objects: make(map[string]*memoryObject)}
}

func (m *MemoryObjectStore) info(key string, object *memoryObject) ObjectInfo {
	return ObjectInfo{
		Key:          key,
		Size:         int64(len(object.content)),
		ContentType:  object.contentType,
		ETag:         object.etag,
		LastModified: object.lastModified,
	}
}

func (m *MemoryObjectStore) Put(ctx context.Context, key string, r io.Reader, size int64, contentType string) (ObjectInfo, error) {
	if key == "" {
		return ObjectInfo{}, fmt.Errorf("put object: no key")
	}
	if size < -1 {
		return ObjectInfo{}, fmt.Errorf("put object %s: invalid size %d", key, size)
	}
	content, err := io.ReadAll(r)
	if err != nil {
		return ObjectInfo{}, fmt.Errorf("put object %s: %w", key, err)
	}
	if err := ctx.Err(); err != nil {
		return ObjectInfo{}, fmt.Errorf("put object %s: %w", key, err)
	}
	if size >= 0 && int64(len(content)) != size {
		return ObjectInfo{}, fmt.Errorf("put object %s: %d bytes were announced and %d came", key, size, len(content))
	}
	sum := md5.Sum(content) // #nosec G401 -- the ETag of an object, as S3 makes it; not a protection
	now := time.Now()
	if m.now != nil {
		now = m.now()
	}
	object := &memoryObject{
		content:      content,
		contentType:  contentType,
		etag:         hex.EncodeToString(sum[:]),
		lastModified: now.UTC().Truncate(time.Second),
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	if _, found := m.objects[key]; found {
		return ObjectInfo{}, fmt.Errorf("put object %s: %w", key, ErrObjectExists)
	}
	m.objects[key] = object
	return m.info(key, object), nil
}

func (m *MemoryObjectStore) Get(_ context.Context, key string, rangeStart, rangeEnd int64) (io.ReadCloser, ObjectInfo, error) {
	if err := checkRange(rangeStart, rangeEnd); err != nil {
		return nil, ObjectInfo{}, fmt.Errorf("get object %s: %w", key, err)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	object, found := m.objects[key]
	if !found {
		return nil, ObjectInfo{}, fmt.Errorf("get object %s: %w", key, ErrObjectNotFound)
	}
	content := object.content
	if rangeStart >= 0 {
		size := int64(len(content))
		if rangeStart >= size {
			return nil, ObjectInfo{}, fmt.Errorf("get object %s: %w", key, ErrInvalidRange)
		}
		end := size - 1
		if rangeEnd >= 0 && rangeEnd < end {
			end = rangeEnd
		}
		content = content[rangeStart : end+1]
	}
	// the content of an object never changes, so the reader can share it
	return io.NopCloser(bytes.NewReader(content)), m.info(key, object), nil
}

func (m *MemoryObjectStore) Stat(_ context.Context, key string) (ObjectInfo, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	object, found := m.objects[key]
	if !found {
		return ObjectInfo{}, fmt.Errorf("stat object %s: %w", key, ErrObjectNotFound)
	}
	return m.info(key, object), nil
}

func (m *MemoryObjectStore) Delete(_ context.Context, key string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.objects, key)
	return nil
}

func (m *MemoryObjectStore) PresignGet(context.Context, string, time.Duration) (string, error) {
	return "", ErrPresignNotSupported
}

func (m *MemoryObjectStore) PresignPut(context.Context, string, time.Duration) (string, map[string]string, error) {
	return "", nil, ErrPresignNotSupported
}

// Keys returns the keys of the objects, in no order. It is for tests.
func (m *MemoryObjectStore) Keys() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	keys := make([]string, 0, len(m.objects))
	for key := range m.objects {
		keys = append(keys, key)
	}
	return keys
}
