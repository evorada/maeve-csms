// SPDX-License-Identifier: Apache-2.0

//go:build integration

package files_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/iotest"
	"time"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
	"github.com/minio/minio-go/v7/pkg/sse"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thoughtworks/maeve-csms/manager/files"
)

var archiveBucketCount atomic.Int64

// archiveBucketSpec says what a bucket of these tests is made with.
type archiveBucketSpec struct {
	lock bool
	// mode is the mode of the default retention; "" for none
	mode    minio.RetentionMode
	encrypt bool
}

// compliantArchiveBucket is a bucket as a legal archive needs it.
var compliantArchiveBucket = archiveBucketSpec{lock: true, mode: minio.Governance, encrypt: true}

// newArchiveBucket makes a bucket as whoever runs the object store would: the manager
// never makes or changes one. It returns the name of the bucket.
func newArchiveBucket(t *testing.T, spec archiveBucketSpec) string {
	t.Helper()
	ctx := context.Background()
	bucket := fmt.Sprintf("maeve-archive-test-%d-%d", time.Now().UnixNano(), archiveBucketCount.Add(1))
	require.NoError(t, minioAdmin.MakeBucket(ctx, bucket, minio.MakeBucketOptions{Region: "us-east-1", ObjectLocking: spec.lock}))
	if spec.mode != "" {
		days, unit := uint(1), minio.Days
		require.NoError(t, minioAdmin.SetObjectLockConfig(ctx, bucket, &spec.mode, &days, &unit))
	}
	if spec.encrypt {
		if err := minioAdmin.SetBucketEncryption(ctx, bucket, sse.NewConfigurationSSES3()); err != nil {
			if os.Getenv("TEST_S3_ENDPOINT") != "" {
				t.Skipf("the object store of TEST_S3_ENDPOINT cannot encrypt a bucket by default (it needs a key, e.g. MINIO_KMS_SECRET_KEY): %s", err)
			}
			require.NoError(t, err)
		}
	}
	return bucket
}

func newMinioArchiveStore(t *testing.T, bucket string) *files.MinioArchiveStore {
	t.Helper()
	archive, err := files.NewMinioArchiveStore(files.ArchiveS3Config{
		Endpoint: minioEndpoint, UseSSL: minioUseSSL, Region: "us-east-1", Bucket: bucket, PathStyle: true,
	}, minioCredentials())
	require.NoError(t, err)
	return archive
}

func TestMinioArchiveStoreChecksTheBucket(t *testing.T) {
	ctx := context.Background()

	t.Run("a bucket with an object lock, a default GOVERNANCE retention and a default encryption", func(t *testing.T) {
		require.NoError(t, newMinioArchiveStore(t, newArchiveBucket(t, compliantArchiveBucket)).CheckBucket(ctx))
	})

	for name, tc := range map[string]struct {
		spec  archiveBucketSpec
		lacks string
	}{
		"a bucket without an object lock":               {archiveBucketSpec{encrypt: true}, files.BucketLacksObjectLock},
		"a bucket with a default COMPLIANCE retention":  {archiveBucketSpec{lock: true, mode: minio.Compliance, encrypt: true}, files.BucketLacksGovernanceMode},
		"a bucket without a default encryption":         {archiveBucketSpec{lock: true, mode: minio.Governance}, files.BucketLacksEncryption},
		"a bucket with a lock and no default retention": {archiveBucketSpec{lock: true, encrypt: true}, files.BucketLacksRetention},
	} {
		t.Run(name, func(t *testing.T) {
			err := newMinioArchiveStore(t, newArchiveBucket(t, tc.spec)).CheckBucket(ctx)
			require.ErrorIs(t, err, files.ErrBucketNotCompliant)
			assert.NotErrorIs(t, err, files.ErrObjectStoreUnreachable)
			var notCompliant *files.BucketNotCompliantError
			require.ErrorAs(t, err, &notCompliant)
			assert.Equal(t, tc.lacks, notCompliant.Lacks)
		})
	}

	t.Run("a bucket that does not exist", func(t *testing.T) {
		err := newMinioArchiveStore(t, fmt.Sprintf("maeve-archive-none-%d", time.Now().UnixNano())).CheckBucket(ctx)
		var notCompliant *files.BucketNotCompliantError
		require.ErrorAs(t, err, &notCompliant)
		assert.Equal(t, files.BucketLacksExistence, notCompliant.Lacks)
		exists, err := minioAdmin.BucketExists(ctx, notCompliant.Bucket)
		require.NoError(t, err)
		assert.False(t, exists, "the manager never creates a bucket")
	})

	t.Run("an object store that does not answer is not a bucket that is not compliant", func(t *testing.T) {
		gone, err := files.NewMinioArchiveStore(files.ArchiveS3Config{
			Endpoint: "127.0.0.1:1", Region: "us-east-1", Bucket: "maeve-archive", PathStyle: true,
		}, minioCredentials())
		require.NoError(t, err)
		bounded, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		err = gone.CheckBucket(bounded)
		require.ErrorIs(t, err, files.ErrObjectStoreUnreachable)
		assert.NotErrorIs(t, err, files.ErrBucketNotCompliant)
	})
}

// retentionOf returns the object lock of the object as the object store has it.
func retentionOf(t *testing.T, bucket, key string) (minio.RetentionMode, time.Time) {
	t.Helper()
	mode, until, err := minioAdmin.GetObjectRetention(context.Background(), bucket, key, "")
	require.NoError(t, err)
	require.NotNil(t, mode)
	require.NotNil(t, until)
	return *mode, until.UTC()
}

func TestMinioArchiveStoreWritesRetainedObjects(t *testing.T) {
	ctx := context.Background()
	bucket := newArchiveBucket(t, compliantArchiveBucket)
	archive := newMinioArchiveStore(t, bucket)
	require.NoError(t, archive.CheckBucket(ctx))
	// longer than the default retention of the bucket, and in a time zone that is not UTC
	retainUntil := time.Now().Add(72 * time.Hour).In(time.FixedZone("CET", 3600))
	wantUntil := retainUntil.UTC().Truncate(time.Second)

	// stillThere reads the version of the object and compares it with what was written
	stillThere := func(t *testing.T, key, versionId string, content []byte) {
		t.Helper()
		object, err := minioAdmin.GetObject(ctx, bucket, key, minio.GetObjectOptions{VersionID: versionId})
		require.NoError(t, err)
		defer func() { _ = object.Close() }()
		hash := sha256.New()
		_, err = io.Copy(hash, object)
		require.NoError(t, err)
		want := sha256.Sum256(content)
		assert.Equal(t, hex.EncodeToString(want[:]), hex.EncodeToString(hash.Sum(nil)))
	}

	// refusesRemoval shows that the object store keeps the version against whoever asks
	// without the header that lifts a GOVERNANCE retention, which the manager never sends
	refusesRemoval := func(t *testing.T, key string, content []byte) {
		t.Helper()
		stat, err := minioAdmin.StatObject(ctx, bucket, key, minio.StatObjectOptions{})
		require.NoError(t, err)
		require.NotEmpty(t, stat.VersionID, "a bucket with an object lock keeps versions")

		err = minioAdmin.RemoveObject(ctx, bucket, key, minio.RemoveObjectOptions{VersionID: stat.VersionID})
		require.Error(t, err, "the version is retained")
		stillThere(t, key, stat.VersionID, content)

		// a delete that names no version only hides the object: the version stays
		require.NoError(t, minioAdmin.RemoveObject(ctx, bucket, key, minio.RemoveObjectOptions{}))
		stillThere(t, key, stat.VersionID, content)
		mode, until, err := minioAdmin.GetObjectRetention(ctx, bucket, key, stat.VersionID)
		require.NoError(t, err)
		assert.Equal(t, minio.Governance, *mode)
		assert.Equal(t, wantUntil, until.UTC())
	}

	t.Run("a small object", func(t *testing.T) {
		key := runPrefix(t) + "manifest.json"
		content := []byte(`{"product":"cpms"}`)
		info, err := archive.PutRetained(ctx, key, bytes.NewReader(content), int64(len(content)), "application/json", retainUntil)
		require.NoError(t, err)
		assert.EqualValues(t, len(content), info.Size)
		assert.NotEmpty(t, info.ETag)

		mode, until := retentionOf(t, bucket, key)
		assert.Equal(t, minio.Governance, mode, "the mode of the object, not the default of the bucket")
		assert.Equal(t, wantUntil, until, "until the time that was asked for, not the default of the bucket")

		t.Run("a second write of the key is refused", func(t *testing.T) {
			_, err := archive.PutRetained(ctx, key, bytes.NewReader([]byte(`{"product":"other"}`)), -1, "application/json", retainUntil)
			require.ErrorIs(t, err, files.ErrObjectExists)
			_, err = archive.PutRetained(ctx, key, bytes.NewReader(content), int64(len(content)), "application/json", retainUntil.Add(time.Hour))
			require.ErrorIs(t, err, files.ErrObjectExists, "not even with the same content")
			_, until := retentionOf(t, bucket, key)
			assert.Equal(t, wantUntil, until, "the retention of the object is as it was")
		})

		t.Run("its version cannot be removed", func(t *testing.T) {
			refusesRemoval(t, key, content)
		})
	})

	t.Run("a stream in parts", func(t *testing.T) {
		prefix := runPrefix(t)
		key := prefix + "cdrs.ndjson.gz"
		// two parts of 8 MiB and a rest
		content, _ := randomContent(t, 2*(8<<20)+4321)
		info, err := archive.PutRetained(ctx, key, iotest.HalfReader(bytes.NewReader(content)), -1, "application/gzip", retainUntil)
		require.NoError(t, err)
		assert.EqualValues(t, len(content), info.Size)

		mode, until := retentionOf(t, bucket, key)
		assert.Equal(t, minio.Governance, mode)
		assert.Equal(t, wantUntil, until)
		stat, err := minioAdmin.StatObject(ctx, bucket, key, minio.StatObjectOptions{})
		require.NoError(t, err)
		assert.EqualValues(t, len(content), stat.Size)
		assert.Equal(t, "application/gzip", stat.ContentType)
		stillThere(t, key, stat.VersionID, content)

		t.Run("a second write of the key is refused, and leaves no parts", func(t *testing.T) {
			_, err := archive.PutRetained(ctx, key, bytes.NewReader(content[:9<<20]), -1, "application/gzip", retainUntil)
			require.ErrorIs(t, err, files.ErrObjectExists)
			var left []string
			for upload := range minioAdmin.ListIncompleteUploads(ctx, bucket, prefix, true) {
				require.NoError(t, upload.Err)
				left = append(left, upload.Key)
			}
			assert.Empty(t, left)
		})

		t.Run("its version cannot be removed", func(t *testing.T) {
			refusesRemoval(t, key, content)
		})
	})

	t.Run("an object that would not be retained is not written", func(t *testing.T) {
		key := runPrefix(t) + "past.json"
		_, err := archive.PutRetained(ctx, key, bytes.NewReader([]byte("{}")), 2, "application/json", time.Now().Add(-time.Hour))
		require.Error(t, err, "a retention that is over is none")
		_, err = minioAdmin.StatObject(ctx, bucket, key, minio.StatObjectOptions{})
		require.Error(t, err)
	})

	t.Run("a bucket without an object lock takes no retained object", func(t *testing.T) {
		plain := newMinioArchiveStore(t, newArchiveBucket(t, archiveBucketSpec{encrypt: true}))
		key := runPrefix(t) + "manifest.json"
		_, err := plain.PutRetained(ctx, key, bytes.NewReader([]byte("{}")), 2, "application/json", retainUntil)
		require.Error(t, err, "the write asks for the lock, and the bucket has none")
	})
}

// writerPolicy is the policy of the access key that writes a legal archive, as
// docs/manager.md gives it for the bucket, with the actions of without left out.
func writerPolicy(bucket string, without ...string) string {
	onBucket := []string{"s3:ListBucket", "s3:GetBucketObjectLockConfiguration", "s3:GetEncryptionConfiguration"}
	onObjects := []string{"s3:PutObject", "s3:PutObjectRetention", "s3:GetObject", "s3:AbortMultipartUpload"}
	quoted := func(actions []string) string {
		var kept []string
		for _, action := range actions {
			if !slices.Contains(without, action) {
				kept = append(kept, `"`+action+`"`)
			}
		}
		return strings.Join(kept, ",")
	}
	return `{"Version":"2012-10-17","Statement":[` +
		`{"Effect":"Allow","Action":[` + quoted(onBucket) + `],"Resource":["arn:aws:s3:::` + bucket + `"]},` +
		`{"Effect":"Allow","Action":[` + quoted(onObjects) + `],"Resource":["arn:aws:s3:::` + bucket + `/*"]}]}`
}

// sessionWith returns the temporary key of a session of the object store that may do what
// the policy says and nothing else. The tests are skipped where the object store gives
// none (an object store of TEST_S3_ENDPOINT that is not MinIO).
func sessionWith(t *testing.T, policy string) *credentials.Credentials {
	t.Helper()
	scheme := "http://"
	if minioUseSSL {
		scheme = "https://"
	}
	session, err := credentials.NewSTSAssumeRole(scheme+minioEndpoint, credentials.STSAssumeRoleOptions{
		AccessKey: minioAccessKey, SecretKey: minioSecretKey, Policy: policy, Location: "us-east-1", DurationSeconds: 900,
	})
	require.NoError(t, err)
	if _, err := session.GetWithContext(nil); err != nil {
		if os.Getenv("TEST_S3_ENDPOINT") != "" {
			t.Skipf("the object store of TEST_S3_ENDPOINT gives no session with a policy: %s", err)
		}
		require.NoError(t, err)
	}
	return session
}

// The access key that docs/manager.md describes for the writer of a legal archive: it is
// enough for everything that the archive store does, and with it nothing of the archive
// can be removed and nothing of the bucket changed.
func TestMinioArchiveStoreWithTheKeyOfItsWriter(t *testing.T) {
	ctx := context.Background()
	bucket := newArchiveBucket(t, compliantArchiveBucket)
	cfg := files.ArchiveS3Config{Endpoint: minioEndpoint, UseSSL: minioUseSSL, Region: "us-east-1", Bucket: bucket, PathStyle: true}
	session := sessionWith(t, writerPolicy(bucket))
	archive, err := files.NewMinioArchiveStoreOf(cfg, session)
	require.NoError(t, err)
	retainUntil := time.Now().Add(72 * time.Hour).UTC().Truncate(time.Second)
	prefix := runPrefix(t)
	small, large := prefix+"manifest.json", prefix+"cdrs.ndjson.gz"
	content := []byte(`{"product":"cpms"}`)

	t.Run("it is enough to ask the bucket and to write retained objects", func(t *testing.T) {
		require.NoError(t, archive.CheckBucket(ctx))

		_, err := archive.PutRetained(ctx, small, bytes.NewReader(content), int64(len(content)), "application/json", retainUntil)
		require.NoError(t, err)
		// in parts: two of 8 MiB and a rest
		stream, _ := randomContent(t, 2*(8<<20)+99)
		info, err := archive.PutRetained(ctx, large, bytes.NewReader(stream), -1, "application/gzip", retainUntil)
		require.NoError(t, err)
		assert.EqualValues(t, len(stream), info.Size)
		for _, key := range []string{small, large} {
			mode, until := retentionOf(t, bucket, key)
			assert.Equal(t, minio.Governance, mode, key)
			assert.Equal(t, retainUntil, until, key)
		}

		// a second write is refused by the object store, and known for what it is
		_, err = archive.PutRetained(ctx, small, bytes.NewReader(content), int64(len(content)), "application/json", retainUntil)
		require.ErrorIs(t, err, files.ErrObjectExists)
	})

	t.Run("it removes nothing and changes nothing of the bucket", func(t *testing.T) {
		writer, err := minio.New(minioEndpoint, &minio.Options{Creds: session, Secure: minioUseSSL, Region: "us-east-1"})
		require.NoError(t, err)
		stat, err := minioAdmin.StatObject(ctx, bucket, small, minio.StatObjectOptions{})
		require.NoError(t, err)
		require.NotEmpty(t, stat.VersionID)
		days, unit, compliance := uint(1), minio.Days, minio.Compliance
		earlier := time.Now().Add(time.Hour).UTC()
		governance := minio.Governance

		for name, try := range map[string]func() error{
			"hide the object": func() error { return writer.RemoveObject(ctx, bucket, small, minio.RemoveObjectOptions{}) },
			"remove its version": func() error {
				return writer.RemoveObject(ctx, bucket, small, minio.RemoveObjectOptions{VersionID: stat.VersionID})
			},
			"remove its version past the retention": func() error {
				return writer.RemoveObject(ctx, bucket, small, minio.RemoveObjectOptions{VersionID: stat.VersionID, GovernanceBypass: true})
			},
			"shorten its retention": func() error {
				return writer.PutObjectRetention(ctx, bucket, small, minio.PutObjectRetentionOptions{Mode: &governance, RetainUntilDate: &earlier, VersionID: stat.VersionID})
			},
			"remove the bucket":            func() error { return writer.RemoveBucket(ctx, bucket) },
			"remove the encryption":        func() error { return writer.RemoveBucketEncryption(ctx, bucket) },
			"change the default retention": func() error { return writer.SetObjectLockConfig(ctx, bucket, &compliance, &days, &unit) },
			"stop keeping versions": func() error {
				return writer.SetBucketVersioning(ctx, bucket, minio.BucketVersioningConfiguration{Status: "Suspended"})
			},
		} {
			require.Error(t, try(), name)
		}

		// everything is as it was written
		require.NoError(t, archive.CheckBucket(ctx))
		object, err := minioAdmin.GetObject(ctx, bucket, small, minio.GetObjectOptions{VersionID: stat.VersionID})
		require.NoError(t, err)
		stored, err := io.ReadAll(object)
		require.NoError(t, err)
		require.NoError(t, object.Close())
		assert.Equal(t, content, stored)
		for _, key := range []string{small, large} {
			mode, until := retentionOf(t, bucket, key)
			assert.Equal(t, minio.Governance, mode, key)
			assert.Equal(t, retainUntil, until, key)
		}
	})

	// each action of the policy is one that the archive store needs
	for name, tc := range map[string]struct {
		without string
		check   bool
	}{
		"without the right to ask for the bucket":      {"s3:ListBucket", true},
		"without the right to ask for the object lock": {"s3:GetBucketObjectLockConfiguration", true},
		"without the right to ask for the encryption":  {"s3:GetEncryptionConfiguration", true},
		"without the right to write":                   {"s3:PutObject", false},
		"without the right to write a retention":       {"s3:PutObjectRetention", false},
	} {
		t.Run(name, func(t *testing.T) {
			lesser, err := files.NewMinioArchiveStoreOf(cfg, sessionWith(t, writerPolicy(bucket, tc.without)))
			require.NoError(t, err)
			key := runPrefix(t) + "manifest.json"
			if tc.check {
				err := lesser.CheckBucket(ctx)
				require.Error(t, err)
				assert.NotErrorIs(t, err, files.ErrBucketNotCompliant, "the bucket is right: the key may not ask")
				assert.NotErrorIs(t, err, files.ErrObjectStoreUnreachable)
				return
			}
			require.NoError(t, lesser.CheckBucket(ctx))
			_, err = lesser.PutRetained(ctx, key, bytes.NewReader(content), int64(len(content)), "application/json", retainUntil)
			require.Error(t, err)
			_, err = minioAdmin.StatObject(ctx, bucket, key, minio.StatObjectOptions{})
			require.Error(t, err, "nothing was written")
		})
	}
}
