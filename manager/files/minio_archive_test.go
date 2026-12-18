// SPDX-License-Identifier: Apache-2.0

package files_test

import (
	"bytes"
	"context"
	"crypto/md5" // #nosec G501 -- the Content-MD5 that S3 asks for
	"encoding/base64"
	"errors"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thoughtworks/maeve-csms/manager/files"
	"github.com/thoughtworks/maeve-csms/manager/files/filestest"
)

const archiveBucket = "maeve-legal-archive"

// archiveRetainUntil is until when the objects of these tests are retained, in a time zone
// that is not UTC: the object store is told the instant in UTC.
var archiveRetainUntil = time.Date(2036, 12, 31, 1, 0, 0, 0, time.FixedZone("CET", 3600))

const archiveRetainUntilSent = "2036-12-31T00:00:00Z"

func newArchiveStore(t *testing.T, endpoint string) *files.MinioArchiveStore {
	t.Helper()
	archive, err := files.NewMinioArchiveStore(files.ArchiveS3Config{
		Endpoint: endpoint, Region: "us-east-1", Bucket: archiveBucket, PathStyle: true,
	}, s3Credentials())
	require.NoError(t, err)
	return archive
}

func TestNewMinioArchiveStore(t *testing.T) {
	_, err := files.NewMinioArchiveStore(files.ArchiveS3Config{
		Endpoint: "minio.example.com:9000", Region: "us-east-1", Bucket: archiveBucket,
	}, s3Credentials())
	require.NoError(t, err, "no request is made: the object store need not be there")

	for name, change := range map[string]func(cfg *files.ArchiveS3Config, creds *files.Credentials){
		"no endpoint":               func(cfg *files.ArchiveS3Config, _ *files.Credentials) { cfg.Endpoint = "" },
		"an endpoint with a scheme": func(cfg *files.ArchiveS3Config, _ *files.Credentials) { cfg.Endpoint = "https://minio.example.com" },
		"no bucket":                 func(cfg *files.ArchiveS3Config, _ *files.Credentials) { cfg.Bucket = "" },
		"no region":                 func(cfg *files.ArchiveS3Config, _ *files.Credentials) { cfg.Region = "" },
		"no secret access key":      func(_ *files.ArchiveS3Config, creds *files.Credentials) { creds.SecretAccessKey = nil },
	} {
		cfg := files.ArchiveS3Config{Endpoint: "minio.example.com:9000", Region: "us-east-1", Bucket: archiveBucket}
		creds := s3Credentials()
		change(&cfg, &creds)
		archive, err := files.NewMinioArchiveStore(cfg, creds)
		require.Error(t, err, name)
		assert.Nil(t, archive, name)
		assert.NotContains(t, err.Error(), s3SecretAccessKey, name)
	}
}

// What the manager holds of the legal archive can check the bucket and write a retained
// object, and nothing else: there is nothing to call that deletes or that touches a
// retention.
func TestTheArchiveStoreCanOnlyCheckAndWrite(t *testing.T) {
	iface := reflect.TypeOf((*files.ArchiveStore)(nil)).Elem()
	var names []string
	for i := 0; i < iface.NumMethod(); i++ {
		names = append(names, iface.Method(i).Name)
	}
	assert.Equal(t, []string{"CheckBucket", "PutRetained"}, names)

	for _, implementation := range []reflect.Type{
		reflect.TypeOf(&files.MinioArchiveStore{}),
		reflect.TypeOf(&files.MemoryArchiveStore{}),
	} {
		for i := 0; i < implementation.NumMethod(); i++ {
			name := strings.ToLower(implementation.Method(i).Name)
			for _, forbidden := range []string{"delete", "remove", "bypass", "retention", "legalhold", "presign", "get", "stat"} {
				assert.NotContains(t, name, forbidden, "%s has the method %s", implementation, implementation.Method(i).Name)
			}
		}
	}
	// the store of the bucket is not an object store of the file service, which can delete
	_, deletes := any(&files.MinioArchiveStore{}).(files.ObjectStore)
	assert.False(t, deletes)
}

func TestMinioArchiveStoreCheckBucket(t *testing.T) {
	ctx := context.Background()

	lacks := func(t *testing.T, err error, what string) {
		t.Helper()
		require.ErrorIs(t, err, files.ErrBucketNotCompliant)
		assert.NotErrorIs(t, err, files.ErrObjectStoreUnreachable)
		var notCompliant *files.BucketNotCompliantError
		require.ErrorAs(t, err, &notCompliant)
		assert.Equal(t, what, notCompliant.Lacks)
		assert.Equal(t, archiveBucket, notCompliant.Bucket)
		assert.ErrorContains(t, err, what)
		assert.NotContains(t, err.Error(), s3SecretAccessKey)
	}

	t.Run("a bucket with an object lock, a default GOVERNANCE retention and a default encryption", func(t *testing.T) {
		s3 := filestest.NewS3(t, archiveBucket)
		require.NoError(t, newArchiveStore(t, s3.Endpoint()).CheckBucket(ctx))

		requests := s3.Requests()
		require.Len(t, requests, 3)
		for _, request := range requests {
			assert.Contains(t, []string{http.MethodHead, http.MethodGet}, request.Method, "the check reads and changes nothing")
			assert.Equal(t, "/"+archiveBucket+"/", request.Path)
		}
		assert.True(t, requests[1].Query.Has("object-lock"))
		assert.True(t, requests[2].Query.Has("encryption"))
	})

	for name, tc := range map[string]struct {
		change func(s3 *filestest.S3)
		lacks  string
	}{
		"a bucket that does not exist":                    {func(s3 *filestest.S3) { s3.Missing = true }, files.BucketLacksExistence},
		"a bucket without an object lock":                 {func(s3 *filestest.S3) { s3.ObjectLock = false }, files.BucketLacksObjectLock},
		"a bucket without a default retention":            {func(s3 *filestest.S3) { s3.DefaultRetentionMode = "" }, files.BucketLacksRetention},
		"a bucket with a default COMPLIANCE retention":    {func(s3 *filestest.S3) { s3.DefaultRetentionMode = "COMPLIANCE" }, files.BucketLacksGovernanceMode},
		"a bucket with a default retention of no mode":    {func(s3 *filestest.S3) { s3.DefaultRetentionMode = "SOMETHING" }, files.BucketLacksGovernanceMode},
		"a bucket without a default encryption":           {func(s3 *filestest.S3) { s3.Encryption = false }, files.BucketLacksEncryption},
		"a bucket that lacks the lock and the encryption": {func(s3 *filestest.S3) { s3.ObjectLock, s3.Encryption = false, false }, files.BucketLacksObjectLock},
	} {
		t.Run(name, func(t *testing.T) {
			s3 := filestest.NewS3(t, archiveBucket)
			s3.Set(tc.change)
			archive := newArchiveStore(t, s3.Endpoint())

			lacks(t, archive.CheckBucket(ctx), tc.lacks)
			for _, request := range s3.Requests() {
				assert.Contains(t, []string{http.MethodHead, http.MethodGet}, request.Method, "nothing is written or set right")
			}
			assert.Empty(t, s3.Keys())
		})
	}

	t.Run("an object store that refuses the questions about the bucket", func(t *testing.T) {
		s3 := filestest.NewS3(t, archiveBucket)
		s3.Set(func(s3 *filestest.S3) { s3.RefuseSettings = "AccessDenied" })
		err := newArchiveStore(t, s3.Endpoint()).CheckBucket(ctx)
		require.Error(t, err, "what cannot be shown to be right is not taken for right")
		assert.NotErrorIs(t, err, files.ErrBucketNotCompliant, "nothing is known about the bucket")
		assert.NotErrorIs(t, err, files.ErrObjectStoreUnreachable, "an answer is not silence")
		assert.ErrorContains(t, err, "403")
		assert.NotContains(t, err.Error(), s3SecretAccessKey)
	})

	t.Run("an object store that does not answer", func(t *testing.T) {
		s3 := filestest.NewS3(t, archiveBucket)
		archive := newArchiveStore(t, s3.Endpoint())
		s3.Close()
		bounded, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		err := archive.CheckBucket(bounded)
		require.ErrorIs(t, err, files.ErrObjectStoreUnreachable)
		assert.NotErrorIs(t, err, files.ErrBucketNotCompliant, "nothing is known about the bucket")
		assert.NotContains(t, err.Error(), s3SecretAccessKey)
	})
}

// assertOnlyRetainedWrites checks every request that the object store of these tests got
// (filestest.AssertOnlyRetainedWrites).
func assertOnlyRetainedWrites(t *testing.T, requests []filestest.Request, retainUntil string) (writes, starts int) {
	t.Helper()
	return filestest.AssertOnlyRetainedWrites(t, archiveBucket, requests, retainUntil)
}

func TestMinioArchiveStorePutRetained(t *testing.T) {
	ctx := context.Background()
	const key = "cpms/0193b2d2-0000-7000-8000-00000000000a/job/1/manifest.json"

	t.Run("an object in one request is written once, locked", func(t *testing.T) {
		s3 := filestest.NewS3(t, archiveBucket)
		archive := newArchiveStore(t, s3.Endpoint())

		info, err := archive.PutRetained(ctx, key, strings.NewReader(`{"a":1}`), 7, "application/json", archiveRetainUntil)
		require.NoError(t, err)
		assert.Equal(t, files.ObjectInfo{Key: key, Size: 7, ContentType: "application/json", ETag: filestest.ETag}, info)

		stored, exists := s3.Object(key)
		require.True(t, exists)
		assert.Equal(t, `{"a":1}`, string(stored.Content))
		assert.Equal(t, "GOVERNANCE", stored.LockMode)
		assert.Equal(t, archiveRetainUntilSent, stored.RetainUntil)

		requests := s3.Requests()
		require.Len(t, requests, 1)
		writes, starts := assertOnlyRetainedWrites(t, requests, archiveRetainUntilSent)
		assert.Equal(t, 1, writes)
		assert.Zero(t, starts)
		assert.Equal(t, "*", requests[0].Header.Get("If-None-Match"), "the write does not replace an object")
		sum := md5.Sum([]byte(`{"a":1}`)) // #nosec G401 -- the Content-MD5 that S3 asks for
		assert.Equal(t, base64.StdEncoding.EncodeToString(sum[:]), requests[0].Header.Get("Content-Md5"),
			"an object store asks for the MD5 of a write with an object lock")

		// a second write of the key is refused, and the object stays
		_, err = archive.PutRetained(ctx, key, strings.NewReader(`{"b":2}`), 7, "application/json", archiveRetainUntil)
		require.ErrorIs(t, err, files.ErrObjectExists)
		stored, _ = s3.Object(key)
		assert.Equal(t, `{"a":1}`, string(stored.Content))
		assertOnlyRetainedWrites(t, s3.Requests(), archiveRetainUntilSent)
	})

	t.Run("a stream is sent in parts, and the upload is started with the lock", func(t *testing.T) {
		s3 := filestest.NewS3(t, archiveBucket)
		archive := newArchiveStore(t, s3.Endpoint())
		// one part of 8 MiB and a rest
		content := bytes.Repeat([]byte("0123456789abcdef"), (8<<20)/16+100)

		info, err := archive.PutRetained(ctx, key, iotest.HalfReader(bytes.NewReader(content)), -1, "application/gzip", archiveRetainUntil)
		require.NoError(t, err)
		assert.EqualValues(t, len(content), info.Size)

		stored, exists := s3.Object(key)
		require.True(t, exists)
		assert.True(t, bytes.Equal(content, stored.Content))
		assert.Equal(t, "GOVERNANCE", stored.LockMode)
		assert.Equal(t, archiveRetainUntilSent, stored.RetainUntil)
		assert.Equal(t, "application/gzip", stored.ContentType)

		requests := s3.Requests()
		writes, starts := assertOnlyRetainedWrites(t, requests, archiveRetainUntilSent)
		assert.Zero(t, writes)
		assert.Equal(t, 1, starts)
		parts, ended := 0, 0
		for _, request := range requests {
			switch {
			case request.IsUploadPart():
				parts++
				assert.NotEmpty(t, request.Header.Get("Content-Md5"), "each part carries its MD5")
			case request.IsUploadEnd():
				ended++
				assert.Equal(t, "*", request.Header.Get("If-None-Match"), "the object appears only when the key has none")
			}
		}
		assert.Equal(t, 2, parts)
		assert.Equal(t, 1, ended)

		// written once too
		_, err = archive.PutRetained(ctx, key, bytes.NewReader(content), -1, "application/gzip", archiveRetainUntil)
		require.ErrorIs(t, err, files.ErrObjectExists)
		assertOnlyRetainedWrites(t, s3.Requests(), archiveRetainUntilSent)
	})

	t.Run("an upload in parts that fails is aborted, and no object is removed for it", func(t *testing.T) {
		s3 := filestest.NewS3(t, archiveBucket)
		s3.Set(func(s3 *filestest.S3) { s3.RefuseParts = "AccessDenied" })
		archive := newArchiveStore(t, s3.Endpoint())

		_, err := archive.PutRetained(ctx, key, bytes.NewReader(make([]byte, (8<<20)+1)), -1, "application/gzip", archiveRetainUntil)
		require.Error(t, err)
		assert.NotContains(t, err.Error(), s3SecretAccessKey)
		assert.Empty(t, s3.Keys())

		requests := s3.Requests()
		assertOnlyRetainedWrites(t, requests, archiveRetainUntilSent)
		aborts := 0
		for _, request := range requests {
			if request.IsUploadAbort() {
				aborts++
			}
		}
		assert.Equal(t, 1, aborts, "the parts of the upload are dropped")
	})

	t.Run("a write whose answer got lost is the object of its writer", func(t *testing.T) {
		s3 := filestest.NewS3(t, archiveBucket)
		s3.Set(func(s3 *filestest.S3) { s3.LoseAnswers = 1 })
		archive := newArchiveStore(t, s3.Endpoint())

		info, err := archive.PutRetained(ctx, key, strings.NewReader("manifest"), 8, "application/json", archiveRetainUntil)
		require.NoError(t, err, "the object store refused the second request because of the object of the first")
		assert.EqualValues(t, 8, info.Size)
		stored, exists := s3.Object(key)
		require.True(t, exists)
		assert.Equal(t, "GOVERNANCE", stored.LockMode)
		assertOnlyRetainedWrites(t, s3.Requests(), archiveRetainUntilSent)
	})

	t.Run("what cannot be a retained object is refused before a request is made", func(t *testing.T) {
		s3 := filestest.NewS3(t, archiveBucket)
		archive := newArchiveStore(t, s3.Endpoint())
		_, err := archive.PutRetained(ctx, key, strings.NewReader("x"), 1, "", time.Time{})
		require.Error(t, err, "an object without a retention is not an object of the archive")
		_, err = archive.PutRetained(ctx, "", strings.NewReader("x"), 1, "", archiveRetainUntil)
		require.Error(t, err)
		_, err = archive.PutRetained(ctx, key, strings.NewReader("x"), 2, "", archiveRetainUntil)
		require.Error(t, err, "content that is shorter than announced")
		assert.Empty(t, s3.Requests())
	})
}

func TestMemoryArchiveStore(t *testing.T) {
	ctx := context.Background()
	archive := files.NewMemoryArchiveStore()
	require.NoError(t, archive.CheckBucket(ctx))

	info, err := archive.PutRetained(ctx, "a/manifest.json", strings.NewReader("one"), -1, "application/json", archiveRetainUntil)
	require.NoError(t, err)
	assert.Equal(t, files.ObjectInfo{Key: "a/manifest.json", Size: 3, ContentType: "application/json"}, info)
	object, exists := archive.Object("a/manifest.json")
	require.True(t, exists)
	assert.Equal(t, files.RetainedObject{Key: "a/manifest.json", Content: []byte("one"), ContentType: "application/json",
		RetainUntil: archiveRetainUntil.UTC()}, object)

	_, err = archive.PutRetained(ctx, "a/manifest.json", strings.NewReader("two"), 3, "", archiveRetainUntil)
	require.ErrorIs(t, err, files.ErrObjectExists, "an object is written once")
	_, err = archive.PutRetained(ctx, "b", strings.NewReader("two"), 4, "", archiveRetainUntil)
	require.Error(t, err)
	_, err = archive.PutRetained(ctx, "b", strings.NewReader("two"), 3, "", time.Time{})
	require.Error(t, err)
	_, err = archive.PutRetained(ctx, "b", iotest.ErrReader(errors.New("the source broke")), -1, "", archiveRetainUntil)
	require.ErrorContains(t, err, "the source broke")
	assert.Equal(t, []string{"a/manifest.json"}, archive.Keys())

	notCompliant := &files.BucketNotCompliantError{Bucket: "b", Lacks: files.BucketLacksEncryption}
	archive.SetCheckError(notCompliant)
	require.ErrorIs(t, archive.CheckBucket(ctx), files.ErrBucketNotCompliant)
	assert.Equal(t, 2, archive.Checks())

	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	require.ErrorIs(t, archive.CheckBucket(cancelled), context.Canceled)
	_, err = archive.PutRetained(cancelled, "c", strings.NewReader("x"), 1, "", archiveRetainUntil)
	require.ErrorIs(t, err, context.Canceled)
}
