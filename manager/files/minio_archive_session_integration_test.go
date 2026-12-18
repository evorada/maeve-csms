// SPDX-License-Identifier: Apache-2.0

//go:build integration

package files

import (
	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
)

// NewMinioArchiveStoreOf returns the archive store of the bucket with the credentials
// that a test made itself: the temporary key of a session with a policy of its own, which
// the manager never has. For the tests that show what the key of the writer of a legal
// archive can do and what it cannot.
func NewMinioArchiveStoreOf(cfg ArchiveS3Config, creds *credentials.Credentials) (*MinioArchiveStore, error) {
	client, err := minio.New(cfg.Endpoint, &minio.Options{
		Creds:        creds,
		Secure:       cfg.UseSSL,
		Region:       cfg.Region,
		BucketLookup: minio.BucketLookupPath,
	})
	if err != nil {
		return nil, err
	}
	return &MinioArchiveStore{objects: &MinioObjectStore{
		data: minio.Core{Client: client}, public: client, bucket: cfg.Bucket, endpoint: cfg.Endpoint,
	}}, nil
}
