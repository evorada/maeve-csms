// SPDX-License-Identifier: Apache-2.0

// Package filestest holds what the tests of the object stores share: a fake S3 object
// store that keeps a record of every request that it gets.
package filestest

import (
	"bufio"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

// Request is one request that an S3 got.
type Request struct {
	Method string
	// Path is the path of the request: "/<bucket>/" for the bucket, "/<bucket>/<key>" for
	// an object.
	Path   string
	Query  url.Values
	Header http.Header
}

// IsObjectWrite reports whether the request makes an object: the PUT of an object in one
// request.
func (r Request) IsObjectWrite() bool {
	return r.Method == http.MethodPut && !r.Query.Has("uploadId") && !r.isBucket()
}

// IsUploadStart reports whether the request starts an upload in parts.
func (r Request) IsUploadStart() bool {
	return r.Method == http.MethodPost && r.Query.Has("uploads")
}

// IsUploadPart reports whether the request sends one part of an upload in parts.
func (r Request) IsUploadPart() bool {
	return r.Method == http.MethodPut && r.Query.Has("uploadId")
}

// IsUploadEnd reports whether the request completes an upload in parts.
func (r Request) IsUploadEnd() bool {
	return r.Method == http.MethodPost && r.Query.Has("uploadId")
}

// IsUploadAbort reports whether the request aborts an upload in parts: it drops parts
// that never were an object.
func (r Request) IsUploadAbort() bool {
	return r.Method == http.MethodDelete && r.Query.Has("uploadId")
}

// IsDelete reports whether the request removes an object, a version of one or a bucket.
func (r Request) IsDelete() bool {
	return (r.Method == http.MethodDelete && !r.Query.Has("uploadId")) ||
		(r.Method == http.MethodPost && r.Query.Has("delete"))
}

func (r Request) isBucket() bool {
	return strings.Count(strings.Trim(r.Path, "/"), "/") == 0
}

// Object is an object of an S3 as it was written.
type Object struct {
	Content     []byte
	ContentType string
	// Mark is the mark of the writer (the header X-Amz-Meta-Write).
	Mark string
	// LockMode and RetainUntil are the object lock that the object was written with
	// (X-Amz-Object-Lock-Mode, X-Amz-Object-Lock-Retain-Until-Date); empty without one.
	LockMode    string
	RetainUntil string
}

type upload struct {
	key    string
	header http.Header
	parts  map[int][]byte
}

// S3 is a fake S3 object store with one bucket, addressed with the bucket in the path. It
// answers what the client of the manager asks: whether the bucket exists, its object lock
// and its default encryption, the write of an object in one request (once, with
// If-None-Match: *), an upload in parts, and what it has of an object (HEAD). It keeps a
// record of every request, and it takes the removal of an object too, so that a test can
// show that none was sent.
//
// The fields say what the bucket is; set them before the requests come or with Set.
type S3 struct {
	// Bucket is the name of the bucket.
	Bucket string
	// Missing says that the bucket does not exist.
	Missing bool
	// ObjectLock says that the bucket has an object lock, DefaultRetentionMode is the
	// mode of its default retention ("" for none), and Encryption says that it has a
	// default encryption.
	ObjectLock           bool
	DefaultRetentionMode string
	Encryption           bool
	// RefuseSettings is the code with which the questions about the object lock and the
	// encryption are refused (403), when it is set.
	RefuseSettings string
	// RefuseParts is the code with which every part of an upload is refused (403), when
	// it is set.
	RefuseParts string
	// LoseAnswers is how many writes of an object are stored without an answer: the
	// connection is closed instead.
	LoseAnswers int

	mu       sync.Mutex
	objects  map[string]Object
	uploads  map[string]*upload
	requests []Request
	nextId   int

	server *httptest.Server
}

// ETag is the entity tag of every object of an S3, and LastModified when each was changed
// last.
const ETag = "0123456789abcdef0123456789abcdef"

var LastModified = time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)

// NewS3 starts a fake S3 with a bucket that is what a legal archive needs: an object
// lock, a default GOVERNANCE retention and a default encryption. It stops with the test.
func NewS3(t testing.TB, bucket string) *S3 {
	t.Helper()
	s := &S3{
		Bucket:               bucket,
		ObjectLock:           true,
		DefaultRetentionMode: "GOVERNANCE",
		Encryption:           true,
		objects:              map[string]Object{},
		uploads:              map[string]*upload{},
	}
	s.server = httptest.NewServer(s)
	t.Cleanup(s.server.Close)
	return s
}

// Endpoint returns the host and the port of the S3, which it serves over plain HTTP.
func (s *S3) Endpoint() string {
	return strings.TrimPrefix(s.server.URL, "http://")
}

// Close stops the S3 before the test ends: it does not answer any more.
func (s *S3) Close() {
	s.server.Close()
}

// Set changes what the bucket is while requests may come.
func (s *S3) Set(change func(s *S3)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	change(s)
}

// Requests returns the requests that the S3 got, in their order.
func (s *S3) Requests() []Request {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.requests)
}

// Forget drops the record of the requests.
func (s *S3) Forget() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.requests = nil
}

// Keys returns the keys of the objects, sorted.
func (s *S3) Keys() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	keys := make([]string, 0, len(s.objects))
	for key := range s.objects {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	return keys
}

// Object returns the object of the key.
func (s *S3) Object(key string) (Object, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	object, exists := s.objects[key]
	object.Content = slices.Clone(object.Content)
	return object, exists
}

// SentContent returns the content that a request carries. Over plain HTTP the client sends
// it in signed chunks ("8;chunk-signature=...", the bytes, an empty line, and a chunk of no
// bytes at the end).
func SentContent(r *http.Request) ([]byte, error) {
	if !strings.HasPrefix(r.Header.Get("X-Amz-Content-Sha256"), "STREAMING-") {
		return io.ReadAll(r.Body)
	}
	var content []byte
	body := bufio.NewReader(r.Body)
	for {
		line, err := body.ReadString('\n')
		if err != nil {
			return nil, fmt.Errorf("reading the head of a chunk: %w", err)
		}
		hexSize, _, _ := strings.Cut(strings.TrimSpace(line), ";")
		size, err := strconv.ParseInt(hexSize, 16, 64)
		if err != nil {
			return nil, fmt.Errorf("the size of a chunk: %w", err)
		}
		if size == 0 {
			_, _ = io.Copy(io.Discard, body)
			return content, nil
		}
		chunk := make([]byte, size)
		if _, err := io.ReadFull(body, chunk); err != nil {
			return nil, fmt.Errorf("reading a chunk: %w", err)
		}
		content = append(content, chunk...)
		if _, err := body.Discard(2); err != nil {
			return nil, fmt.Errorf("reading the end of a chunk: %w", err)
		}
	}
}

// DropConnection closes the connection of a request without an answer.
func DropConnection(w http.ResponseWriter) {
	conn, _, err := w.(http.Hijacker).Hijack()
	if err == nil {
		_ = conn.Close()
	}
}

// Error answers a request with an error of S3.
func Error(w http.ResponseWriter, r *http.Request, status int, code string) {
	w.Header().Set("X-Minio-Error-Code", code)
	w.Header().Set("Content-Type", "application/xml")
	w.WriteHeader(status)
	if r.Method != http.MethodHead {
		_, _ = w.Write([]byte(`<Error><Code>` + code + `</Code><Message>` + code + `</Message></Error>`))
	}
}

func xmlAnswer(w http.ResponseWriter, body string) {
	w.Header().Set("Content-Type", "application/xml")
	w.WriteHeader(http.StatusOK)
	// #nosec G705 -- the fake object store of the tests answers a test with XML, to no browser
	_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?>` + body))
}

func (s *S3) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	request := Request{Method: r.Method, Path: r.URL.Path, Query: r.URL.Query(), Header: r.Header.Clone()}
	s.requests = append(s.requests, request)

	bucketPath := "/" + s.Bucket + "/"
	if !strings.HasPrefix(r.URL.Path, bucketPath) && r.URL.Path != "/"+s.Bucket {
		Error(w, r, http.StatusNotFound, "NoSuchBucket")
		return
	}
	if s.Missing {
		Error(w, r, http.StatusNotFound, "NoSuchBucket")
		return
	}
	key := strings.TrimPrefix(r.URL.Path, bucketPath)
	if request.isBucket() {
		s.serveBucket(w, r, request)
		return
	}

	switch {
	case request.IsUploadStart():
		s.nextId++
		id := "upload-" + strconv.Itoa(s.nextId)
		s.uploads[id] = &upload{key: key, header: r.Header.Clone(), parts: map[int][]byte{}}
		xmlAnswer(w, `<InitiateMultipartUploadResult><Bucket>`+s.Bucket+`</Bucket><Key>`+key+`</Key><UploadId>`+id+`</UploadId></InitiateMultipartUploadResult>`)
	case request.IsUploadPart():
		content, err := SentContent(r)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		current := s.uploads[request.Query.Get("uploadId")]
		number, err := strconv.Atoi(request.Query.Get("partNumber"))
		if current == nil || err != nil {
			Error(w, r, http.StatusNotFound, "NoSuchUpload")
			return
		}
		if s.RefuseParts != "" {
			Error(w, r, http.StatusForbidden, s.RefuseParts)
			return
		}
		current.parts[number] = content
		w.Header().Set("ETag", `"`+ETag+`"`)
		w.WriteHeader(http.StatusOK)
	case request.IsUploadEnd():
		_, _ = io.Copy(io.Discard, r.Body)
		id := request.Query.Get("uploadId")
		current := s.uploads[id]
		if current == nil {
			Error(w, r, http.StatusNotFound, "NoSuchUpload")
			return
		}
		if _, exists := s.objects[key]; exists && r.Header.Get("If-None-Match") == "*" {
			Error(w, r, http.StatusPreconditionFailed, "PreconditionFailed")
			return
		}
		numbers := make([]int, 0, len(current.parts))
		for number := range current.parts {
			numbers = append(numbers, number)
		}
		slices.Sort(numbers)
		var content []byte
		for _, number := range numbers {
			content = append(content, current.parts[number]...)
		}
		s.objects[key] = written(content, current.header)
		delete(s.uploads, id)
		xmlAnswer(w, `<CompleteMultipartUploadResult><Bucket>`+s.Bucket+`</Bucket><Key>`+key+`</Key><ETag>"`+ETag+`"</ETag></CompleteMultipartUploadResult>`)
	case request.IsUploadAbort():
		delete(s.uploads, request.Query.Get("uploadId"))
		w.WriteHeader(http.StatusNoContent)
	case request.IsObjectWrite():
		content, err := SentContent(r)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if _, exists := s.objects[key]; exists && r.Header.Get("If-None-Match") == "*" {
			Error(w, r, http.StatusPreconditionFailed, "PreconditionFailed")
			return
		}
		s.objects[key] = written(content, r.Header)
		if s.LoseAnswers > 0 {
			s.LoseAnswers--
			DropConnection(w)
			return
		}
		w.Header().Set("ETag", `"`+ETag+`"`)
		w.WriteHeader(http.StatusOK)
	case r.Method == http.MethodHead:
		object, exists := s.objects[key]
		if !exists {
			Error(w, r, http.StatusNotFound, "NoSuchKey")
			return
		}
		w.Header().Set("Content-Length", strconv.Itoa(len(object.Content)))
		w.Header().Set("Content-Type", object.ContentType)
		w.Header().Set("ETag", `"`+ETag+`"`)
		w.Header().Set("Last-Modified", LastModified.Format(http.TimeFormat))
		if object.Mark != "" {
			w.Header().Set("X-Amz-Meta-Write", object.Mark)
		}
		w.WriteHeader(http.StatusOK)
	case request.IsDelete():
		// taken, so that a test sees what a client that deletes would have done
		delete(s.objects, key)
		w.WriteHeader(http.StatusNoContent)
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

func written(content []byte, header http.Header) Object {
	return Object{
		Content:     content,
		ContentType: header.Get("Content-Type"),
		Mark:        header.Get("X-Amz-Meta-Write"),
		LockMode:    header.Get("X-Amz-Object-Lock-Mode"),
		RetainUntil: header.Get("X-Amz-Object-Lock-Retain-Until-Date"),
	}
}

// serveBucket answers the questions about the bucket. The caller holds the lock.
func (s *S3) serveBucket(w http.ResponseWriter, r *http.Request, request Request) {
	if r.Method != http.MethodHead && r.Method != http.MethodGet {
		if request.IsDelete() {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	isSetting := request.Query.Has("object-lock") || request.Query.Has("encryption")
	if isSetting && s.RefuseSettings != "" {
		Error(w, r, http.StatusForbidden, s.RefuseSettings)
		return
	}
	switch {
	case request.Query.Has("object-lock"):
		if !s.ObjectLock {
			Error(w, r, http.StatusNotFound, "ObjectLockConfigurationNotFoundError")
			return
		}
		rule := ""
		if s.DefaultRetentionMode != "" {
			rule = `<Rule><DefaultRetention><Mode>` + s.DefaultRetentionMode + `</Mode><Days>1</Days></DefaultRetention></Rule>`
		}
		xmlAnswer(w, `<ObjectLockConfiguration><ObjectLockEnabled>Enabled</ObjectLockEnabled>`+rule+`</ObjectLockConfiguration>`)
	case request.Query.Has("encryption"):
		if !s.Encryption {
			Error(w, r, http.StatusNotFound, "ServerSideEncryptionConfigurationNotFoundError")
			return
		}
		xmlAnswer(w, `<ServerSideEncryptionConfiguration><Rule><ApplyServerSideEncryptionByDefault><SSEAlgorithm>AES256</SSEAlgorithm></ApplyServerSideEncryptionByDefault></Rule></ServerSideEncryptionConfiguration>`)
	default:
		// whether the bucket exists
		w.WriteHeader(http.StatusOK)
	}
}

// AssertOnlyRetainedWrites checks every request that the object store of a legal archive
// got: none removes an object or a version, none lifts or changes a retention or a setting
// of the bucket, and every request that makes an object (a write in one request, or the
// start of an upload in parts) carries the GOVERNANCE lock until retainUntil, which is the
// time as it is sent (RFC 3339 in UTC). It returns how many writes in one request and how
// many starts of an upload there were.
func AssertOnlyRetainedWrites(t testing.TB, bucket string, requests []Request, retainUntil string) (writes, starts int) {
	t.Helper()
	for _, request := range requests {
		what := request.Method + " " + request.Path + "?" + request.Query.Encode()
		assert.False(t, request.IsDelete(), "an object is removed: %s", what)
		assert.Empty(t, request.Header.Get("X-Amz-Bypass-Governance-Retention"), "a retention is lifted: %s", what)
		assert.False(t, request.Query.Has("retention"), "the retention of an object is changed: %s", what)
		assert.False(t, request.Query.Has("legal-hold"), what)
		assert.False(t, request.Query.Has("versionId"), "a version is addressed: %s", what)
		if request.Query.Has("object-lock") || request.Query.Has("encryption") || request.Path == "/"+bucket+"/" {
			assert.Contains(t, []string{http.MethodHead, http.MethodGet}, request.Method, "the bucket or a setting of it is changed: %s", what)
		}

		switch {
		case request.IsObjectWrite():
			writes++
		case request.IsUploadStart():
			starts++
		default:
			assert.Empty(t, request.Header.Get("X-Amz-Object-Lock-Mode"), what)
			continue
		}
		assert.Equal(t, "GOVERNANCE", request.Header.Get("X-Amz-Object-Lock-Mode"), what)
		assert.Equal(t, retainUntil, request.Header.Get("X-Amz-Object-Lock-Retain-Until-Date"), what)
		assert.NotEmpty(t, request.Header.Get("X-Amz-Meta-Write"), "the mark of the writer: %s", what)
	}
	return writes, starts
}
