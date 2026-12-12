// SPDX-License-Identifier: Apache-2.0

package config

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thoughtworks/maeve-csms/manager/files"
	"github.com/thoughtworks/maeve-csms/manager/files/filestest"
)

// test values of secrets, which no log line and no error may show
const (
	internalArchiveAccessKeyID     = "legal-archive-internal-test-access-key-id"
	internalArchiveSecretAccessKey = "legal-archive-internal-test-secret-access-key"
)

// legalArchiveConfig returns a [legal_archive] section that is enabled with its bucket at
// the endpoint, over plain HTTP.
func legalArchiveConfig(t *testing.T, endpoint string) LegalArchiveConfig {
	t.Helper()
	cfg := DefaultConfig.LegalArchive
	cfg.Enabled = true
	cfg.S3.Endpoint, cfg.S3.UseSSL = endpoint, false
	cfg.S3.Bucket = "maeve-legal-archive"
	cfg.S3.AccessKeyID, cfg.S3.SecretAccessKey = secretFile(t, internalArchiveAccessKeyID), secretFile(t, internalArchiveSecretAccessKey)
	return cfg
}

func requireNoArchiveSecrets(t *testing.T, text string) {
	t.Helper()
	for _, secret := range []string{internalArchiveAccessKeyID, internalArchiveSecretAccessKey} {
		assert.NotContains(t, text, secret)
	}
}

// What the manager says about the legal archive when it starts: how the bucket is, in
// words that tell an operator what to do, and never the access key.
func TestLegalArchiveSaysHowItsBucketIs(t *testing.T) {
	ctx := context.Background()
	for name, tc := range map[string]struct {
		change func(*filestest.S3)
		level  string
		want   []string
	}{
		"a bucket that is what a legal archive needs": {func(*filestest.S3) {}, "level=INFO",
			[]string{"the legal archive is on", "bucket=maeve-legal-archive", "prefix=cpms/", "default_retention=87600h"}},
		"a bucket without an object lock": {func(s *filestest.S3) { s.ObjectLock = false }, "level=ERROR",
			[]string{"the bucket of the legal archive is not what a legal archive needs", "archive_bucket_not_compliant", "has no object lock"}},
		"a bucket with a default COMPLIANCE retention": {func(s *filestest.S3) { s.DefaultRetentionMode = "COMPLIANCE" }, "level=ERROR",
			[]string{"archive_bucket_not_compliant", "whose mode is not GOVERNANCE"}},
		"a bucket without a default encryption": {func(s *filestest.S3) { s.Encryption = false }, "level=ERROR",
			[]string{"archive_bucket_not_compliant", "has no default encryption"}},
		"a bucket that does not exist": {func(s *filestest.S3) { s.Missing = true }, "level=ERROR",
			[]string{"archive_bucket_not_compliant", "does not exist"}},
		"an access key that may not ask": {func(s *filestest.S3) { s.RefuseSettings = "AccessDenied" }, "level=ERROR",
			[]string{"did not say how its bucket is set up"}},
	} {
		t.Run(name, func(t *testing.T) {
			out := logged(t)
			s3 := filestest.NewS3(t, "maeve-legal-archive")
			s3.Set(tc.change)
			cfg := legalArchiveConfig(t, s3.Endpoint())
			_, err := parseLegalArchiveConfig(&cfg, &DefaultConfig.Files.S3, nil)
			require.NoError(t, err)

			provider, err := getLegalArchive(ctx, &cfg, "postgres", nil)
			require.NoError(t, err)
			require.NotNil(t, provider)
			assert.True(t, provider.Ready(), "the store is there whatever the bucket is: the bucket is asked again for each archive")

			text := out.String()
			assert.Contains(t, text, tc.level)
			for _, want := range tc.want {
				assert.Contains(t, text, want)
			}
			if tc.level == "level=INFO" {
				assert.NotContains(t, text, "level=ERROR")
			}
			requireNoArchiveSecrets(t, text)
			for _, request := range s3.Requests() {
				assert.Contains(t, []string{http.MethodGet, http.MethodHead}, request.Method, request.Path)
			}
		})
	}
}

// An object store that does not answer when the manager starts does not keep the manager,
// and with it the charge stations, from starting: the store of the archive is there, and
// an archive fails until the object store is back.
func TestLegalArchiveStartsWithoutItsObjectStore(t *testing.T) {
	previous := legalArchiveBucketCheckTimeout
	legalArchiveBucketCheckTimeout = 500 * time.Millisecond
	t.Cleanup(func() { legalArchiveBucketCheckTimeout = previous })

	unavailable := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	t.Cleanup(unavailable.Close)

	for name, endpoint := range map[string]string{
		"nothing listens there":                 "127.0.0.1:1",
		"a proxy without its object store, 503": strings.TrimPrefix(unavailable.URL, "http://"),
	} {
		t.Run(name, func(t *testing.T) {
			out := logged(t)
			cfg := legalArchiveConfig(t, endpoint)
			started := time.Now()
			provider, err := getLegalArchive(context.Background(), &cfg, "postgres", nil)
			require.NoError(t, err)
			require.NotNil(t, provider)
			assert.Less(t, time.Since(started), 10*time.Second, "the question is bounded")
			archive, err := provider.Store()
			require.NoError(t, err)
			assert.IsType(t, &files.MinioArchiveStore{}, archive)

			text := out.String()
			assert.Contains(t, text, "level=ERROR")
			assert.Contains(t, text, "the object store of the legal archive cannot be reached")
			assert.NotContains(t, text, "the legal archive is on")
			requireNoArchiveSecrets(t, text)
		})
	}
}

// An access key that cannot be read is loud, does not stop the manager and is never
// shown: not what was read of it either.
func TestLegalArchiveWithoutItsAccessKeyIsLoudAndTriesAgain(t *testing.T) {
	ctx := context.Background()
	out := logged(t)
	s3 := filestest.NewS3(t, "maeve-legal-archive")
	cfg := legalArchiveConfig(t, s3.Endpoint())
	missing := filepath.Join(t.TempDir(), "none")
	cfg.S3.SecretAccessKey = "file:" + missing

	provider, err := getLegalArchive(ctx, &cfg, "postgres", nil)
	require.NoError(t, err)
	require.NotNil(t, provider)
	assert.False(t, provider.Ready())
	_, err = provider.Store()
	require.ErrorIs(t, err, files.ErrArchiveNotReady)
	assert.ErrorContains(t, err, "legal_archive.s3.secret_access_key: secret file:"+missing)
	requireNoArchiveSecrets(t, err.Error())

	text := out.String()
	assert.Contains(t, text, "level=ERROR")
	assert.Contains(t, text, "the legal archive is not ready")
	assert.Contains(t, text, "legal_archive.s3.secret_access_key")
	requireNoArchiveSecrets(t, text)
	assert.Empty(t, s3.Requests())

	t.Run("off, nothing is read and nothing is said", func(t *testing.T) {
		out := logged(t)
		cfg.Enabled = false
		provider, err := getLegalArchive(ctx, &cfg, "postgres", nil)
		require.NoError(t, err)
		assert.Nil(t, provider)
		assert.Empty(t, out.String())
	})

	t.Run("with the firestore storage there is none", func(t *testing.T) {
		out := logged(t)
		cfg := legalArchiveConfig(t, s3.Endpoint())
		provider, err := getLegalArchive(ctx, &cfg, "firestore", nil)
		require.NoError(t, err)
		assert.Nil(t, provider)
		assert.Contains(t, out.String(), "level=WARN")
		assert.Contains(t, out.String(), "the legal archive is off although legal_archive.enabled is set")
		assert.Empty(t, s3.Requests())
	})
}
