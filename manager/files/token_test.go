// SPDX-License-Identifier: Apache-2.0

package files_test

import (
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thoughtworks/maeve-csms/manager/files"
)

const tokenFileId = "0193b2d0-0000-7000-8000-000000000001"

var (
	// keys of exactly the least length, which are test values
	tokenKey      = []byte("0123456789abcdef0123456789abcdef")
	otherTokenKey = []byte("fedcba9876543210fedcba9876543210")
	tokenNow      = time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
)

func TestTokenRoundTrip(t *testing.T) {
	for _, purpose := range []files.Purpose{files.PurposeUpload, files.PurposeDownload} {
		token, err := files.SignToken(tokenKey, tokenFileId, purpose, tokenNow.Add(time.Hour))
		require.NoError(t, err)

		assert.Less(t, len(token), 64, "fits into a URL of a charge station")
		assert.LessOrEqual(t, len(token), files.MaxTokenLength)
		assert.Regexp(t, regexp.MustCompile(`^[A-Za-z0-9_-]+\.[A-Za-z0-9_-]+$`), token, "nothing that a URL path escapes")

		fileId, err := files.VerifyToken(tokenKey, token, purpose, tokenNow)
		require.NoError(t, err)
		assert.Equal(t, tokenFileId, fileId)

		// valid to the second before its expiry
		_, err = files.VerifyToken(tokenKey, token, purpose, tokenNow.Add(time.Hour-time.Second))
		require.NoError(t, err)
	}

	t.Run("the id of the file comes back in its canonical form", func(t *testing.T) {
		token, err := files.SignToken(tokenKey, strings.ToUpper(tokenFileId), files.PurposeDownload, tokenNow.Add(time.Hour))
		require.NoError(t, err)
		fileId, err := files.VerifyToken(tokenKey, token, files.PurposeDownload, tokenNow)
		require.NoError(t, err)
		assert.Equal(t, tokenFileId, fileId)
	})

	t.Run("a longer key signs too", func(t *testing.T) {
		key := []byte(strings.Repeat("k", 64))
		token, err := files.SignToken(key, tokenFileId, files.PurposeUpload, tokenNow.Add(time.Hour))
		require.NoError(t, err)
		_, err = files.VerifyToken(key, token, files.PurposeUpload, tokenNow)
		require.NoError(t, err)
	})
}

func TestVerifyTokenRefuses(t *testing.T) {
	token, err := files.SignToken(tokenKey, tokenFileId, files.PurposeUpload, tokenNow.Add(time.Hour))
	require.NoError(t, err)

	t.Run("a token that was changed anywhere", func(t *testing.T) {
		for i := range token {
			for _, replacement := range []byte{'A', 'B', '.', '_'} {
				if token[i] == replacement {
					continue
				}
				changed := token[:i] + string(replacement) + token[i+1:]
				_, err := files.VerifyToken(tokenKey, changed, files.PurposeUpload, tokenNow)
				require.ErrorIs(t, err, files.ErrTokenInvalid, "position %d with %q", i, replacement)
			}
		}
	})

	t.Run("another purpose", func(t *testing.T) {
		_, err := files.VerifyToken(tokenKey, token, files.PurposeDownload, tokenNow)
		require.ErrorIs(t, err, files.ErrTokenInvalid)
		_, err = files.VerifyToken(tokenKey, token, files.Purpose('x'), tokenNow)
		require.ErrorIs(t, err, files.ErrTokenInvalid)
	})

	t.Run("another key", func(t *testing.T) {
		_, err := files.VerifyToken(otherTokenKey, token, files.PurposeUpload, tokenNow)
		require.ErrorIs(t, err, files.ErrTokenInvalid)
	})

	t.Run("expired", func(t *testing.T) {
		for _, now := range []time.Time{tokenNow.Add(time.Hour), tokenNow.Add(time.Hour + time.Second), tokenNow.AddDate(1, 0, 0)} {
			_, err := files.VerifyToken(tokenKey, token, files.PurposeUpload, now)
			require.ErrorIs(t, err, files.ErrTokenExpired, now)
			assert.NotErrorIs(t, err, files.ErrTokenInvalid)
		}
	})

	t.Run("an expired token says nothing to who asks for another purpose or without the key", func(t *testing.T) {
		later := tokenNow.Add(2 * time.Hour)
		_, err := files.VerifyToken(tokenKey, token, files.PurposeDownload, later)
		require.ErrorIs(t, err, files.ErrTokenInvalid)
		_, err = files.VerifyToken(otherTokenKey, token, files.PurposeUpload, later)
		require.ErrorIs(t, err, files.ErrTokenInvalid)
	})

	t.Run("what is no token", func(t *testing.T) {
		payload, mac, _ := strings.Cut(token, ".")
		for _, candidate := range []string{
			"", ".", "a.b", payload, payload + ".", "." + mac, mac + "." + payload,
			token + "A", token + "=", payload + "=." + mac, token + "." + mac, " " + token,
			strings.Repeat("A", 200), payload + "." + mac + mac,
		} {
			_, err := files.VerifyToken(tokenKey, candidate, files.PurposeUpload, tokenNow)
			require.ErrorIs(t, err, files.ErrTokenInvalid, "%q", candidate)
		}
	})

	t.Run("a key that is too short verifies nothing", func(t *testing.T) {
		short := tokenKey[:31]
		_, err := files.VerifyToken(short, token, files.PurposeUpload, tokenNow)
		require.ErrorIs(t, err, files.ErrTokenInvalid)
		_, err = files.VerifyToken(nil, token, files.PurposeUpload, tokenNow)
		require.ErrorIs(t, err, files.ErrTokenInvalid)
	})
}

func TestSignTokenRefuses(t *testing.T) {
	expires := tokenNow.Add(time.Hour)
	for name, sign := range map[string]func() (string, error){
		"a key of 31 bytes": func() (string, error) {
			return files.SignToken(tokenKey[:31], tokenFileId, files.PurposeUpload, expires)
		},
		"no key": func() (string, error) { return files.SignToken(nil, tokenFileId, files.PurposeUpload, expires) },
		"an id that is not a UUID": func() (string, error) {
			return files.SignToken(tokenKey, "../etc/passwd", files.PurposeUpload, expires)
		},
		"no purpose":      func() (string, error) { return files.SignToken(tokenKey, tokenFileId, 0, expires) },
		"another purpose": func() (string, error) { return files.SignToken(tokenKey, tokenFileId, 'x', expires) },
		"no expiry": func() (string, error) {
			return files.SignToken(tokenKey, tokenFileId, files.PurposeUpload, time.Time{})
		},
	} {
		t.Run(name, func(t *testing.T) {
			token, err := sign()
			require.Error(t, err)
			assert.Empty(t, token)
			assert.NotContains(t, err.Error(), string(tokenKey[:31]), "an error never shows the key")
		})
	}
}

func TestTokensOfDifferentFilesAndTimesDiffer(t *testing.T) {
	seen := map[string]bool{}
	for _, fileId := range []string{tokenFileId, "0193b2d0-0000-7000-8000-000000000002"} {
		for _, purpose := range []files.Purpose{files.PurposeUpload, files.PurposeDownload} {
			for _, expires := range []time.Time{tokenNow.Add(time.Hour), tokenNow.Add(time.Hour + time.Second)} {
				token, err := files.SignToken(tokenKey, fileId, purpose, expires)
				require.NoError(t, err)
				assert.False(t, seen[token])
				seen[token] = true
			}
		}
	}
}
