// SPDX-License-Identifier: Apache-2.0

package files_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thoughtworks/maeve-csms/manager/files"
)

// test values of an access key, which no error may show
const (
	s3AccessKeyID     = "test-access-key-id"
	s3SecretAccessKey = "test-secret-access-key-that-must-not-leak"
)

func s3Credentials() files.Credentials {
	return files.Credentials{AccessKeyID: files.Secret(s3AccessKeyID), SecretAccessKey: files.Secret(s3SecretAccessKey)}
}

func s3Config(endpoint string) files.S3Config {
	return files.S3Config{
		Endpoint:       endpoint,
		PublicEndpoint: "files-s3.example.com",
		PublicUseSSL:   true,
		Region:         "us-east-1",
		Bucket:         "maeve-files",
		PathStyle:      true,
	}
}

func TestNewMinioObjectStore(t *testing.T) {
	_, err := files.NewMinioObjectStore(s3Config("minio.example.com:9000"), s3Credentials())
	require.NoError(t, err, "no request is made: the object store need not be there")

	for name, change := range map[string]func(cfg *files.S3Config, creds *files.Credentials){
		"no endpoint":               func(cfg *files.S3Config, _ *files.Credentials) { cfg.Endpoint = "" },
		"an endpoint with a scheme": func(cfg *files.S3Config, _ *files.Credentials) { cfg.Endpoint = "https://minio.example.com" },
		"an endpoint with a path":   func(cfg *files.S3Config, _ *files.Credentials) { cfg.Endpoint = "minio.example.com/files" },
		"no public endpoint":        func(cfg *files.S3Config, _ *files.Credentials) { cfg.PublicEndpoint = "" },
		"a public endpoint with a scheme": func(cfg *files.S3Config, _ *files.Credentials) {
			cfg.PublicEndpoint = "https://files-s3.example.com"
		},
		"no bucket":            func(cfg *files.S3Config, _ *files.Credentials) { cfg.Bucket = "" },
		"no region":            func(cfg *files.S3Config, _ *files.Credentials) { cfg.Region = "" },
		"no access key id":     func(_ *files.S3Config, creds *files.Credentials) { creds.AccessKeyID = nil },
		"no secret access key": func(_ *files.S3Config, creds *files.Credentials) { creds.SecretAccessKey = nil },
	} {
		cfg, creds := s3Config("minio.example.com:9000"), s3Credentials()
		change(&cfg, &creds)
		objects, err := files.NewMinioObjectStore(cfg, creds)
		require.Error(t, err, name)
		assert.Nil(t, objects, name)
		assert.NotContains(t, err.Error(), s3SecretAccessKey, name)
	}
}

func TestMinioObjectStoreSignsForThePublicEndpoint(t *testing.T) {
	ctx := context.Background()
	const key = "0193b2d6-0000-7000-8000-00000000000a/firmware/2026/03/0193b2d6-0000-7000-8000-0000000000f1/fw.bin"
	// nothing listens at the endpoint: signing makes no request
	objects, err := files.NewMinioObjectStore(s3Config("127.0.0.1:1"), s3Credentials())
	require.NoError(t, err)

	t.Run("a download", func(t *testing.T) {
		raw, err := objects.PresignGet(ctx, key, 15*time.Minute)
		require.NoError(t, err)
		signed, err := url.Parse(raw)
		require.NoError(t, err)
		assert.Equal(t, "https", signed.Scheme)
		assert.Equal(t, "files-s3.example.com", signed.Host)
		assert.Equal(t, "/maeve-files/"+key, signed.Path, "the bucket is in the path")
		assert.Equal(t, "900", signed.Query().Get("X-Amz-Expires"))
		assert.Equal(t, "host", signed.Query().Get("X-Amz-SignedHeaders"))
		assert.NotEmpty(t, signed.Query().Get("X-Amz-Signature"))
		assert.True(t, strings.HasPrefix(signed.Query().Get("X-Amz-Credential"), s3AccessKeyID+"/"))
		assert.NotContains(t, raw, s3SecretAccessKey)
	})

	t.Run("an upload, which the signature lets write once", func(t *testing.T) {
		raw, headers, err := objects.PresignPut(ctx, key, time.Hour)
		require.NoError(t, err)
		signed, err := url.Parse(raw)
		require.NoError(t, err)
		assert.Equal(t, "files-s3.example.com", signed.Host)
		assert.Equal(t, "/maeve-files/"+key, signed.Path)
		assert.Equal(t, "3600", signed.Query().Get("X-Amz-Expires"))
		assert.Equal(t, map[string]string{"If-None-Match": "*"}, headers)
		assert.Equal(t, "host;if-none-match", signed.Query().Get("X-Amz-SignedHeaders"), "a request without the header has no valid signature")
		assert.NotContains(t, raw, s3SecretAccessKey)
	})

	t.Run("a lifetime that is none", func(t *testing.T) {
		for _, ttl := range []time.Duration{0, -time.Minute, 500 * time.Millisecond, files.MaxURLLifetime + time.Second} {
			_, err := objects.PresignGet(ctx, key, ttl)
			require.ErrorIs(t, err, files.ErrInvalidLifetime)
			_, _, err = objects.PresignPut(ctx, key, ttl)
			require.ErrorIs(t, err, files.ErrInvalidLifetime)
		}
		_, err := objects.PresignGet(ctx, key, files.MaxURLLifetime)
		require.NoError(t, err)
	})

	t.Run("with the bucket in the name of the host, over plain HTTP", func(t *testing.T) {
		cfg := s3Config("127.0.0.1:1")
		cfg.PathStyle, cfg.PublicUseSSL, cfg.PublicEndpoint = false, false, "s3.example.com:9000"
		virtual, err := files.NewMinioObjectStore(cfg, s3Credentials())
		require.NoError(t, err)
		raw, err := virtual.PresignGet(ctx, key, time.Minute)
		require.NoError(t, err)
		signed, err := url.Parse(raw)
		require.NoError(t, err)
		assert.Equal(t, "http", signed.Scheme)
		assert.Equal(t, "maeve-files.s3.example.com:9000", signed.Host)
		assert.Equal(t, "/"+key, signed.Path)
	})
}

// fakeBucket answers the request with which the client asks whether a bucket exists.
type fakeBucket struct {
	mu       sync.Mutex
	status   int
	code     string
	requests []string
}

func (f *fakeBucket) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.requests = append(f.requests, r.Method+" "+r.URL.Path)
	if f.code != "" {
		w.Header().Set("X-Minio-Error-Code", f.code)
		w.Header().Set("Content-Type", "application/xml")
	}
	w.WriteHeader(f.status)
	if f.code != "" && r.Method != http.MethodHead {
		_, _ = w.Write([]byte(`<Error><Code>` + f.code + `</Code><Message>` + f.code + ` for ` + s3SecretAccessKey + `</Message></Error>`))
	}
}

func TestMinioObjectStoreCheckBucket(t *testing.T) {
	ctx := context.Background()
	fake := &fakeBucket{status: http.StatusOK}
	server := httptest.NewServer(fake)
	t.Cleanup(server.Close)
	objects, err := files.NewMinioObjectStore(s3Config(strings.TrimPrefix(server.URL, "http://")), s3Credentials())
	require.NoError(t, err)

	t.Run("a bucket that is there", func(t *testing.T) {
		require.NoError(t, objects.CheckBucket(ctx))
		fake.mu.Lock()
		defer fake.mu.Unlock()
		assert.Equal(t, []string{"HEAD /maeve-files/"}, fake.requests, "the bucket is asked for, and nothing is created")
	})

	t.Run("a bucket that is not there", func(t *testing.T) {
		fake.mu.Lock()
		fake.status, fake.code, fake.requests = http.StatusNotFound, "NoSuchBucket", nil
		fake.mu.Unlock()
		err := objects.CheckBucket(ctx)
		require.ErrorIs(t, err, files.ErrBucketNotFound)
		assert.NotErrorIs(t, err, files.ErrObjectStoreUnreachable)
		assert.ErrorContains(t, err, `"maeve-files"`, "the error names the bucket")
		assert.ErrorContains(t, err, "never creates")
		fake.mu.Lock()
		defer fake.mu.Unlock()
		for _, request := range fake.requests {
			assert.True(t, strings.HasPrefix(request, "HEAD ") || strings.HasPrefix(request, "GET "), "nothing is written: %s", request)
		}
	})

	t.Run("an access key that the object store refuses", func(t *testing.T) {
		for _, code := range []string{"AccessDenied", "InvalidAccessKeyId", "SignatureDoesNotMatch"} {
			fake.mu.Lock()
			fake.status, fake.code = http.StatusForbidden, code
			fake.mu.Unlock()
			err := objects.CheckBucket(ctx)
			require.Error(t, err)
			assert.NotErrorIs(t, err, files.ErrBucketNotFound)
			assert.NotErrorIs(t, err, files.ErrObjectStoreUnreachable, "an answer is not silence")
			assert.ErrorContains(t, err, "403")
			assert.NotContains(t, err.Error(), s3SecretAccessKey)
		}
	})

	t.Run("an object store that cannot serve now is not there, like one that does not answer", func(t *testing.T) {
		for _, status := range []int{http.StatusInternalServerError, http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout} {
			fake.mu.Lock()
			fake.status, fake.code = status, ""
			fake.mu.Unlock()
			// the client tries again for as long as it is given
			bounded, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
			err := objects.CheckBucket(bounded)
			cancel()
			require.ErrorIs(t, err, files.ErrObjectStoreUnreachable, "status %d", status)
			assert.NotErrorIs(t, err, files.ErrBucketNotFound)
			assert.NotContains(t, err.Error(), s3SecretAccessKey)
		}
	})

	t.Run("an object store that does not answer", func(t *testing.T) {
		gone, err := files.NewMinioObjectStore(s3Config("127.0.0.1:1"), s3Credentials())
		require.NoError(t, err)
		bounded, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		err = gone.CheckBucket(bounded)
		require.ErrorIs(t, err, files.ErrObjectStoreUnreachable)
		assert.NotErrorIs(t, err, files.ErrBucketNotFound)
		assert.NotContains(t, err.Error(), s3SecretAccessKey)

		// and one that is too slow
		slow := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() }))
		t.Cleanup(slow.Close)
		waiting, err := files.NewMinioObjectStore(s3Config(strings.TrimPrefix(slow.URL, "http://")), s3Credentials())
		require.NoError(t, err)
		short, cancelShort := context.WithTimeout(ctx, 200*time.Millisecond)
		defer cancelShort()
		started := time.Now()
		require.ErrorIs(t, waiting.CheckBucket(short), files.ErrObjectStoreUnreachable)
		assert.Less(t, time.Since(started), 5*time.Second)
	})
}
