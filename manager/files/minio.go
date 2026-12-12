// SPDX-License-Identifier: Apache-2.0

package files

import (
	"bytes"
	"context"
	"crypto/md5" // #nosec G501 -- for the Content-MD5 of S3, see partChecksum
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
)

const (
	// streamPartSize is the size of the parts in which an object is sent, and the memory
	// that one upload holds while it runs.
	streamPartSize = 8 << 20
	// maxStreamParts is the most parts of one object (the limit of S3), so an object has
	// 80 GiB at most.
	maxStreamParts = 10000
	// abortTimeout is how long the clean-up of a failed upload may take, after the
	// context of the upload itself is over.
	abortTimeout = 30 * time.Second
)

// MaxObjectSize is the most bytes of one object: more does not fit into the parts of an
// upload.
const MaxObjectSize int64 = streamPartSize * maxStreamParts

// S3Config says where the bucket is.
type S3Config struct {
	// Endpoint is the host and the port under which the manager reaches the object store
	// ("minio.minio.svc:9000"), and UseSSL whether it does so over TLS.
	Endpoint string
	UseSSL   bool
	// PublicEndpoint is the host under which the charge stations and the browsers of the
	// operators reach the object store, and PublicUseSSL whether they do so over TLS: the
	// pre-signed URLs are made for it. The manager itself never connects to it.
	PublicEndpoint string
	PublicUseSSL   bool
	// Region is the region that the requests are signed for.
	Region string
	Bucket string
	// PathStyle puts the bucket into the path of a URL (https://host/bucket/key), as
	// MinIO expects it; otherwise it is the first label of the host.
	PathStyle bool
}

// Credentials are the access key of the object store.
type Credentials struct {
	AccessKeyID     Secret
	SecretAccessKey Secret
}

var (
	// ErrBucketNotFound is returned by CheckBucket when the object store has no bucket of
	// the name.
	ErrBucketNotFound = errors.New("bucket does not exist")
	// ErrObjectStoreUnreachable is returned by CheckBucket when the object store did not
	// answer: nothing is known about the bucket then.
	ErrObjectStoreUnreachable = errors.New("object store cannot be reached")
)

// MinioObjectStore keeps the objects in one bucket of an S3 object store, with the client
// of the MinIO project. It never creates, lists or deletes a bucket.
//
// An object is written once: the object store must honour the header If-None-Match: * on
// a PUT of an object and on the request that completes a multipart upload, as MinIO and
// AWS S3 do. It must also return the metadata of an object: Put marks what it writes, to
// know its own object when a write ends with an error (see wrote).
type MinioObjectStore struct {
	// data talks to the object store
	data minio.Core
	// public only signs URLs for the public endpoint: it makes no request
	public   *minio.Client
	bucket   string
	endpoint string
	// what must never show in an error
	secrets []string
}

// NewMinioObjectStore returns the object store of the bucket that cfg names. It makes no
// request: CheckBucket asks the object store whether the bucket is there.
func NewMinioObjectStore(cfg S3Config, creds Credentials) (*MinioObjectStore, error) {
	switch {
	case cfg.Endpoint == "":
		return nil, errors.New("object store: no endpoint")
	case cfg.PublicEndpoint == "":
		return nil, errors.New("object store: no public endpoint")
	case cfg.Bucket == "":
		return nil, errors.New("object store: no bucket")
	case cfg.Region == "":
		// without a region the client would ask the object store for it, also to sign a URL
		return nil, errors.New("object store: no region")
	case len(creds.AccessKeyID) == 0 || len(creds.SecretAccessKey) == 0:
		return nil, errors.New("object store: no access key")
	}
	lookup := minio.BucketLookupDNS
	if cfg.PathStyle {
		lookup = minio.BucketLookupPath
	}
	m := &MinioObjectStore{
		bucket:   cfg.Bucket,
		endpoint: cfg.Endpoint,
		secrets:  []string{string(creds.SecretAccessKey), string(creds.AccessKeyID)},
	}
	newClient := func(endpoint string, secure bool) (*minio.Client, error) {
		return minio.New(endpoint, &minio.Options{
			Creds:        credentials.NewStaticV4(string(creds.AccessKeyID), string(creds.SecretAccessKey), ""),
			Secure:       secure,
			Region:       cfg.Region,
			BucketLookup: lookup,
		})
	}
	data, err := newClient(cfg.Endpoint, cfg.UseSSL)
	if err != nil {
		return nil, fmt.Errorf("object store: endpoint: %s", m.clean(err))
	}
	m.data = minio.Core{Client: data}
	if m.public, err = newClient(cfg.PublicEndpoint, cfg.PublicUseSSL); err != nil {
		return nil, fmt.Errorf("object store: public endpoint: %s", m.clean(err))
	}
	return m, nil
}

// CheckBucket asks the object store whether the bucket exists. A bucket that does not
// exist is ErrBucketNotFound: buckets, their policies and their quotas are set up by
// whoever runs the object store, never by the manager. An object store that does not
// answer, or that answers that it cannot serve now (a status from 500 on, which is also
// what a proxy answers when the object store behind it is down), is
// ErrObjectStoreUnreachable. One that refuses the request, as it does to an access key
// that it does not know, is an error that is neither.
func (m *MinioObjectStore) CheckBucket(ctx context.Context) error {
	exists, err := m.data.BucketExists(ctx, m.bucket)
	switch {
	case err == nil && exists:
		return nil
	case err == nil:
		return fmt.Errorf("object store: %w: %q at %s (the manager never creates a bucket)", ErrBucketNotFound, m.bucket, m.endpoint)
	}
	return m.checkFailure(err)
}

// checkFailure is the error of a question about the bucket that the object store did not
// answer with what was asked for: ErrObjectStoreUnreachable when it did not answer or
// cannot serve now, and an error that is neither that nor ErrBucketNotFound when it
// refused the request.
func (m *MinioObjectStore) checkFailure(err error) error {
	response := minio.ToErrorResponse(err)
	switch {
	case response.StatusCode == 0:
		// no answer of the object store: the network, the name, TLS, a timeout
		return fmt.Errorf("object store: %w: checking the bucket %q at %s: %s", ErrObjectStoreUnreachable, m.bucket, m.endpoint, m.clean(err))
	case response.StatusCode >= http.StatusInternalServerError:
		return fmt.Errorf("object store: %w: checking the bucket %q at %s: the answer was %d %s", ErrObjectStoreUnreachable, m.bucket, m.endpoint, response.StatusCode, response.Code)
	default:
		return fmt.Errorf("object store: checking the bucket %q at %s: the object store answered %d %s", m.bucket, m.endpoint, response.StatusCode, response.Code)
	}
}

// clean returns the text of an error without the access key, should the object store or
// the client ever repeat it.
func (m *MinioObjectStore) clean(err error) string {
	text := err.Error()
	for _, secret := range m.secrets {
		if secret != "" {
			text = strings.ReplaceAll(text, secret, redacted)
		}
	}
	return text
}

// failure maps what the object store answered to the errors of ObjectStore. The error that
// it returns wraps the cause, unless the text of the cause holds the access key.
func (m *MinioObjectStore) failure(doing, key string, err error) error {
	response := minio.ToErrorResponse(err)
	switch {
	case response.Code == "NoSuchKey" || response.Code == "NoSuchObject":
		return fmt.Errorf("%s %s: %w", doing, key, ErrObjectNotFound)
	case response.Code == "PreconditionFailed" || response.StatusCode == http.StatusPreconditionFailed:
		return fmt.Errorf("%s %s: %w", doing, key, ErrObjectExists)
	case response.Code == "InvalidRange" || response.StatusCode == http.StatusRequestedRangeNotSatisfiable:
		return fmt.Errorf("%s %s: %w", doing, key, ErrInvalidRange)
	}
	if text := m.clean(err); text != err.Error() {
		return fmt.Errorf("%s %s: %s", doing, key, text)
	}
	return fmt.Errorf("%s %s: %w", doing, key, err)
}

// writeMetadata is the name of the metadata of an object (the header X-Amz-Meta-Write)
// that holds the mark of the call of Put that wrote it: a random value without meaning,
// which whoever reads the object sees too.
const writeMetadata = "Write"

// confirmTimeout is how long it may take to ask the object store whether a write arrived,
// after the context of the write itself is over.
const confirmTimeout = 10 * time.Second

// marked returns the options of an object that carries the mark of its writer. With
// retainUntil the object is written with an object lock: the retention mode GOVERNANCE
// until that time. Nothing in this package ever sends another mode, and nothing shortens
// or lifts a retention.
func marked(contentType, mark string, retainUntil *time.Time) minio.PutObjectOptions {
	opts := minio.PutObjectOptions{ContentType: contentType, UserMetadata: map[string]string{writeMetadata: mark}}
	if retainUntil != nil {
		opts.Mode = minio.Governance
		opts.RetainUntilDate = retainUntil.UTC()
		// an object store asks for the MD5 of what a request with an object lock carries
		opts.SendContentMd5 = true
	}
	return opts
}

// partChecksum returns the options of one part of an upload. A part of an object that is
// written with an object lock carries its MD5, which the object store asks for.
func partChecksum(part []byte, retained bool) minio.PutObjectPartOptions {
	if !retained {
		return minio.PutObjectPartOptions{}
	}
	// #nosec G401 -- Content-MD5 is the checksum of the transfer that S3 asks for with an object lock; it protects nothing
	sum := md5.Sum(part)
	return minio.PutObjectPartOptions{Md5Base64: base64.StdEncoding.EncodeToString(sum[:])}
}

// onlyIfNew returns the options of a write that must not replace an object.
func onlyIfNew(opts minio.PutObjectOptions) minio.PutObjectOptions {
	opts.DisableMultipart = true
	// If-None-Match: *
	opts.SetMatchETagExcept("*")
	return opts
}

// wrote says whether the object of the key is the one that the call of Put with this mark
// wrote. The error of a write does not say that: the answer to a write that arrived can
// get lost, and the client sends a request again on its own when the connection broke or
// the object store could not serve, so that the object store refuses the second request
// because of the object of the first. The mark tells the object of this call from the
// object of another writer, which is what a refused write otherwise means.
func (m *MinioObjectStore) wrote(ctx context.Context, key, mark string) (minio.ObjectInfo, bool) {
	// the context of the write may be over: that is often why it failed
	confirmCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), confirmTimeout)
	defer cancel()
	object, err := m.data.StatObject(confirmCtx, m.bucket, key, minio.StatObjectOptions{})
	if err != nil {
		return minio.ObjectInfo{}, false
	}
	return object, object.UserMetadata[writeMetadata] == mark
}

// confirmed is what Put returns for an object that the object store has, although the
// write of it ended with an error.
func confirmed(key, contentType string, size int64, object minio.ObjectInfo) ObjectInfo {
	return uploadedInfo(key, contentType, size, minio.UploadInfo{ETag: object.ETag, LastModified: object.LastModified})
}

func uploadedInfo(key, contentType string, size int64, uploaded minio.UploadInfo) ObjectInfo {
	return ObjectInfo{
		Key:          key,
		Size:         size,
		ContentType:  contentType,
		ETag:         strings.Trim(uploaded.ETag, `"`),
		LastModified: uploaded.LastModified.UTC(),
	}
}

// Put sends the content in parts of streamPartSize while it reads it, and holds one part
// in memory. Content that fits into one part is sent with one request. The object appears
// when its last part has arrived, and only when the key has no object: the request that
// completes the upload carries that condition. An upload that fails is aborted, so that
// its parts do not stay in the bucket. Content that is not as long as it was announced is
// found before the object appears.
//
// The client sends a request again when the connection broke or the object store could not
// serve. A write that ends with an error may therefore have arrived all the same: Put then
// asks the object store whether the object of the key carries the mark of this call, and
// returns it as written when it does (see wrote).
func (m *MinioObjectStore) Put(ctx context.Context, key string, r io.Reader, size int64, contentType string) (ObjectInfo, error) {
	return m.put(ctx, key, r, size, contentType, nil)
}

// put is Put, and with retainUntil the write of an object with an object lock (see
// marked): the single request, or the request that starts the upload in parts, carries the
// retention, so that the object has it from the moment it appears. Everything else is the
// same: the object is written once, a write whose answer got lost is known by its mark,
// and an upload that fails is aborted, which removes its parts and never an object.
func (m *MinioObjectStore) put(ctx context.Context, key string, r io.Reader, size int64, contentType string, retainUntil *time.Time) (info ObjectInfo, err error) {
	if key == "" {
		return ObjectInfo{}, errors.New("put object: no key")
	}
	if size < -1 {
		return ObjectInfo{}, fmt.Errorf("put object %s: invalid size %d", key, size)
	}
	mismatch := func(came string) error {
		return fmt.Errorf("put object %s: %d bytes were announced and %s came", key, size, came)
	}
	bufSize := int64(streamPartSize)
	if size >= 0 && size < bufSize {
		// one byte more than was announced shows content that is longer
		bufSize = size + 1
	}
	buf := make([]byte, bufSize)
	n, readErr := io.ReadFull(r, buf)
	if errors.Is(readErr, io.EOF) || errors.Is(readErr, io.ErrUnexpectedEOF) {
		// all of it is here
		if size >= 0 && int64(n) != size {
			return ObjectInfo{}, mismatch(strconv.Itoa(n))
		}
		return m.putOnce(ctx, key, buf[:n], contentType, rand.Text(), retainUntil)
	}
	if readErr != nil {
		return ObjectInfo{}, fmt.Errorf("put object %s: %w", key, readErr)
	}
	if size >= 0 && size < streamPartSize {
		return ObjectInfo{}, mismatch("more")
	}

	mark := rand.Text()
	uploadId, err := m.data.NewMultipartUpload(ctx, m.bucket, key, marked(contentType, mark, retainUntil))
	if err != nil {
		return ObjectInfo{}, m.failure("put object", key, err)
	}
	defer func() {
		if err != nil {
			// the context of the upload may be over: that is often why it failed
			abortCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), abortTimeout)
			defer cancel()
			_ = m.data.AbortMultipartUpload(abortCtx, m.bucket, key, uploadId)
		}
	}()

	var parts []minio.CompletePart
	var total int64
	for last := false; ; {
		number := len(parts) + 1
		if number > maxStreamParts {
			return ObjectInfo{}, fmt.Errorf("put object %s: %w: more than %d parts", key, ErrFileTooLarge, maxStreamParts)
		}
		part, partErr := m.data.PutObjectPart(ctx, m.bucket, key, uploadId, number, bytes.NewReader(buf[:n]), int64(n), partChecksum(buf[:n], retainUntil != nil))
		if partErr != nil {
			return ObjectInfo{}, m.failure("put object", key, partErr)
		}
		parts = append(parts, minio.CompletePart{PartNumber: number, ETag: part.ETag})
		total += int64(n)
		if size >= 0 && total > size {
			return ObjectInfo{}, mismatch("more")
		}
		if last {
			break
		}

		n, readErr = io.ReadFull(r, buf)
		switch {
		case errors.Is(readErr, io.EOF):
			// the part before was the last one
			n, last = 0, true
		case errors.Is(readErr, io.ErrUnexpectedEOF):
			last = true
		case readErr != nil:
			return ObjectInfo{}, fmt.Errorf("put object %s: %w", key, readErr)
		}
		if n == 0 {
			break
		}
	}
	if size >= 0 && total != size {
		return ObjectInfo{}, mismatch(strconv.FormatInt(total, 10))
	}

	var onlyNew minio.PutObjectOptions
	onlyNew.SetMatchETagExcept("*")
	uploaded, err := m.data.CompleteMultipartUpload(ctx, m.bucket, key, uploadId, parts, onlyNew)
	if err != nil {
		if object, ours := m.wrote(ctx, key, mark); ours {
			return confirmed(key, contentType, total, object), nil
		}
		return ObjectInfo{}, m.failure("put object", key, err)
	}
	return uploadedInfo(key, contentType, total, uploaded), nil
}

// putOnce sends an object with one request, which the object store refuses when the key
// has an object.
func (m *MinioObjectStore) putOnce(ctx context.Context, key string, content []byte, contentType, mark string, retainUntil *time.Time) (ObjectInfo, error) {
	size := int64(len(content))
	// the client can read the content again, so what it sends again is the whole content
	uploaded, err := m.data.Client.PutObject(ctx, m.bucket, key, bytes.NewReader(content), size, onlyIfNew(marked(contentType, mark, retainUntil)))
	if err != nil {
		if object, ours := m.wrote(ctx, key, mark); ours {
			return confirmed(key, contentType, size, object), nil
		}
		return ObjectInfo{}, m.failure("put object", key, err)
	}
	return uploadedInfo(key, contentType, size, uploaded), nil
}

func (m *MinioObjectStore) objectInfo(key string, object minio.ObjectInfo) ObjectInfo {
	return ObjectInfo{
		Key:          key,
		Size:         object.Size,
		ContentType:  object.ContentType,
		ETag:         strings.Trim(object.ETag, `"`),
		LastModified: object.LastModified.UTC(),
	}
}

func (m *MinioObjectStore) Get(ctx context.Context, key string, rangeStart, rangeEnd int64) (io.ReadCloser, ObjectInfo, error) {
	if err := checkRange(rangeStart, rangeEnd); err != nil {
		return nil, ObjectInfo{}, fmt.Errorf("get object %s: %w", key, err)
	}
	var opts minio.GetObjectOptions
	switch {
	case rangeStart >= 0 && rangeEnd >= 0:
		opts.Set("Range", fmt.Sprintf("bytes=%d-%d", rangeStart, rangeEnd))
	case rangeStart >= 0:
		opts.Set("Range", fmt.Sprintf("bytes=%d-", rangeStart))
	}
	body, object, header, err := m.data.GetObject(ctx, m.bucket, key, opts)
	if err != nil {
		return nil, ObjectInfo{}, m.failure("get object", key, err)
	}
	info := m.objectInfo(key, object)
	// the answer to a range has the length of the range; the size of the object is at the
	// end of Content-Range ("bytes 0-99/1234")
	if contentRange := header.Get("Content-Range"); contentRange != "" {
		_, total, found := strings.Cut(contentRange, "/")
		size, parseErr := strconv.ParseInt(total, 10, 64)
		if !found || parseErr != nil {
			_ = body.Close()
			return nil, ObjectInfo{}, fmt.Errorf("get object %s: the object store did not say how large the object is", key)
		}
		info.Size = size
	}
	if rangeStart >= info.Size && rangeStart >= 0 {
		// an object store that answers a range after the end with nothing
		_ = body.Close()
		return nil, ObjectInfo{}, fmt.Errorf("get object %s: %w", key, ErrInvalidRange)
	}
	return body, info, nil
}

func (m *MinioObjectStore) Stat(ctx context.Context, key string) (ObjectInfo, error) {
	object, err := m.data.StatObject(ctx, m.bucket, key, minio.StatObjectOptions{})
	if err != nil {
		return ObjectInfo{}, m.failure("stat object", key, err)
	}
	return m.objectInfo(key, object), nil
}

func (m *MinioObjectStore) Delete(ctx context.Context, key string) error {
	// the object store answers the same for an object that is not there
	if err := m.data.RemoveObject(ctx, m.bucket, key, minio.RemoveObjectOptions{}); err != nil {
		if errors.Is(m.failure("delete object", key, err), ErrObjectNotFound) {
			return nil
		}
		return m.failure("delete object", key, err)
	}
	return nil
}

func checkLifetime(ttl time.Duration) error {
	if ttl < time.Second || ttl > MaxURLLifetime {
		return fmt.Errorf("%w: %s", ErrInvalidLifetime, ttl)
	}
	return nil
}

// PresignGet signs a URL for the public endpoint. It makes no request.
func (m *MinioObjectStore) PresignGet(ctx context.Context, key string, ttl time.Duration) (string, error) {
	if err := checkLifetime(ttl); err != nil {
		return "", fmt.Errorf("pre-sign download of %s: %w", key, err)
	}
	u, err := m.public.PresignedGetObject(ctx, m.bucket, key, ttl, nil)
	if err != nil {
		return "", fmt.Errorf("pre-sign download of %s: %s", key, m.clean(err))
	}
	return u.String(), nil
}

// PresignPut signs a URL for the public endpoint. It makes no request. The signature
// covers the header If-None-Match: *, with which the object store refuses a PUT that
// would replace an object: the URL writes the object once.
func (m *MinioObjectStore) PresignPut(ctx context.Context, key string, ttl time.Duration) (string, map[string]string, error) {
	if err := checkLifetime(ttl); err != nil {
		return "", nil, fmt.Errorf("pre-sign upload of %s: %w", key, err)
	}
	u, err := m.public.PresignHeader(ctx, http.MethodPut, m.bucket, key, ttl, nil, http.Header{"If-None-Match": []string{"*"}})
	if err != nil {
		return "", nil, fmt.Errorf("pre-sign upload of %s: %s", key, m.clean(err))
	}
	return u.String(), map[string]string{"If-None-Match": "*"}, nil
}
