// SPDX-License-Identifier: Apache-2.0

package files

import (
	"context"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/minio/minio-go/v7"
)

// ArchiveS3Config says where the bucket of the legal archive is. Nobody but the manager
// reaches it: there is no public endpoint, because no URL to an object of the archive is
// ever handed out.
type ArchiveS3Config struct {
	// Endpoint is the host and the port under which the manager reaches the object store,
	// and UseSSL whether it does so over TLS.
	Endpoint string
	UseSSL   bool
	// Region is the region that the requests are signed for.
	Region string
	Bucket string
	// PathStyle puts the bucket into the path of a URL, as MinIO expects it.
	PathStyle bool
}

// MinioArchiveStore is the ArchiveStore of one bucket of an S3 object store. It holds the
// client of the bucket and gives away two things of it: the question whether the bucket
// is what a legal archive needs, and the write of a retained object. It never creates a
// bucket or changes the settings of one, never deletes an object or a version, never
// sends the header that lifts a GOVERNANCE retention, and never changes the retention of
// an object that exists.
//
// The only request of it that removes anything aborts an upload in parts that failed:
// that drops parts that never were an object.
type MinioArchiveStore struct {
	objects *MinioObjectStore
}

var _ ArchiveStore = (*MinioArchiveStore)(nil)

// NewMinioArchiveStore returns the archive store of the bucket that cfg names. It makes no
// request: CheckBucket asks the object store about the bucket.
func NewMinioArchiveStore(cfg ArchiveS3Config, creds Credentials) (*MinioArchiveStore, error) {
	objects, err := NewMinioObjectStore(S3Config{
		Endpoint: cfg.Endpoint,
		UseSSL:   cfg.UseSSL,
		// no URL is signed for the archive: the client for it is made and never used
		PublicEndpoint: cfg.Endpoint,
		PublicUseSSL:   cfg.UseSSL,
		Region:         cfg.Region,
		Bucket:         cfg.Bucket,
		PathStyle:      cfg.PathStyle,
	}, creds)
	if err != nil {
		return nil, err
	}
	return &MinioArchiveStore{objects: objects}, nil
}

// The codes with which an object store answers that a bucket has no such setting.
const (
	codeNoSuchBucket       = "NoSuchBucket"
	codeNoObjectLock       = "ObjectLockConfigurationNotFoundError"
	codeNoBucketEncryption = "ServerSideEncryptionConfigurationNotFoundError"
)

func (a *MinioArchiveStore) lacks(what string) error {
	return &BucketNotCompliantError{Bucket: a.objects.bucket, Lacks: what}
}

// CheckBucket asks the object store for the bucket, for its object lock and for its
// default encryption, and changes nothing. See ArchiveStore.
func (a *MinioArchiveStore) CheckBucket(ctx context.Context) error {
	m := a.objects
	if err := m.CheckBucket(ctx); err != nil {
		if errors.Is(err, ErrBucketNotFound) {
			return a.lacks(BucketLacksExistence)
		}
		return err
	}

	enabled, mode, _, _, err := m.data.GetObjectLockConfig(ctx, m.bucket)
	if err != nil {
		switch minio.ToErrorResponse(err).Code {
		case codeNoObjectLock:
			return a.lacks(BucketLacksObjectLock)
		case codeNoSuchBucket:
			return a.lacks(BucketLacksExistence)
		}
		return m.checkFailure(err)
	}
	switch {
	case enabled != "Enabled":
		return a.lacks(BucketLacksObjectLock)
	case mode == nil:
		return a.lacks(BucketLacksRetention)
	case *mode != minio.Governance:
		return a.lacks(BucketLacksGovernanceMode)
	}

	encryption, err := m.data.GetBucketEncryption(ctx, m.bucket)
	if err != nil {
		switch minio.ToErrorResponse(err).Code {
		case codeNoBucketEncryption:
			return a.lacks(BucketLacksEncryption)
		case codeNoSuchBucket:
			return a.lacks(BucketLacksExistence)
		}
		return m.checkFailure(err)
	}
	if encryption == nil || len(encryption.Rules) == 0 {
		return a.lacks(BucketLacksEncryption)
	}
	for _, rule := range encryption.Rules {
		if rule.Apply.SSEAlgorithm == "" {
			return a.lacks(BucketLacksEncryption)
		}
	}
	return nil
}

// PutRetained writes the object once, with the retention mode GOVERNANCE until
// retainUntil. It is the Put of the object store of the files with an object lock on the
// request that makes the object (see MinioObjectStore.put): what holds for Put holds here,
// also that a write whose answer got lost is known by its mark and returned as written.
//
// retainUntil must be in the future, or the object store refuses the write. The object
// store keeps the time to the second.
func (a *MinioArchiveStore) PutRetained(ctx context.Context, key string, r io.Reader, size int64, contentType string, retainUntil time.Time) (ObjectInfo, error) {
	if retainUntil.IsZero() {
		return ObjectInfo{}, fmt.Errorf("put object %s: no time until which it is retained", key)
	}
	return a.objects.put(ctx, key, r, size, contentType, &retainUntil)
}
