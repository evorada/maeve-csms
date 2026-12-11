// SPDX-License-Identifier: Apache-2.0

package files

import (
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thoughtworks/maeve-csms/manager/store"
)

func TestRandomText(t *testing.T) {
	t.Run("every character of the alphabet is as likely as any other", func(t *testing.T) {
		for _, alphabet := range []string{credentialUsernameAlphabet, credentialPasswordAlphabet, "ab", "abc"} {
			const perCharacter = 20000
			text, err := randomText(alphabet, perCharacter*len(alphabet))
			require.NoError(t, err)
			require.Len(t, text, perCharacter*len(alphabet))
			counts := map[rune]int{}
			for _, r := range text {
				counts[r]++
			}
			require.Len(t, counts, len(alphabet), "only characters of the alphabet, and all of them")
			for _, r := range alphabet {
				// with a modulo of a byte the first 4 of the 36 characters would come 8 in
				// 256 times and the others 7: 22500 times against 19690. Six standard
				// deviations of a fair draw are 850.
				assert.InDelta(t, perCharacter, counts[r], 850, "%q of %q", r, alphabet)
			}
		}
	})

	t.Run("the length that was asked for", func(t *testing.T) {
		for _, n := range []int{0, 1, 11, 16, 1000} {
			text, err := randomText(credentialPasswordAlphabet, n)
			require.NoError(t, err)
			assert.Len(t, text, n)
		}
	})

	t.Run("an alphabet that is none", func(t *testing.T) {
		for _, alphabet := range []string{"", "a", strings.Repeat("a", 257)} {
			_, err := randomText(alphabet, 8)
			require.Error(t, err)
		}
	})
}

func TestCredentialUsernamesAndPasswords(t *testing.T) {
	upload := regexp.MustCompile(`^u[a-z0-9]{11}$`)
	download := regexp.MustCompile(`^d[a-z0-9]{11}$`)
	password := regexp.MustCompile(`^[A-Za-z0-9]{16}$`)
	seen := map[string]bool{}
	for i := 0; i < 2000; i++ {
		u, err := newCredentialUsername(store.FileCredentialUpload)
		require.NoError(t, err)
		d, err := newCredentialUsername(store.FileCredentialDownload)
		require.NoError(t, err)
		p, err := randomText(credentialPasswordAlphabet, credentialPasswordLength)
		require.NoError(t, err)
		require.Regexp(t, upload, u)
		require.Regexp(t, download, d)
		require.Regexp(t, password, p)
		for _, text := range []string{u, d, p} {
			require.False(t, seen[text], "drawn twice: %s", text)
			seen[text] = true
		}
		require.LessOrEqual(t, len(u), store.MaxFileCredentialUsernameLength)
	}
}

func TestHashCredentialPassword(t *testing.T) {
	// the SHA-256 of "abc"
	assert.Equal(t, "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad", HashCredentialPassword("abc"))
	assert.NotEqual(t, HashCredentialPassword("abc"), HashCredentialPassword("abd"))
	assert.Len(t, HashCredentialPassword(""), 64)
}

func TestCheckCredentialPassword(t *testing.T) {
	now := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	const password = "Abcdefgh12345678"
	hash := HashCredentialPassword(password)
	credential := func(change func(c *store.FileCredential)) *store.FileCredential {
		c := &store.FileCredential{SecretHash: &hash, ExpiresAt: now.Add(time.Minute)}
		if change != nil {
			change(c)
		}
		return c
	}

	assert.True(t, CheckCredentialPassword(credential(nil), password, now))
	assert.True(t, CheckCredentialPassword(credential(nil), password, now.Add(time.Minute-time.Nanosecond)))

	for name, tc := range map[string]struct {
		credential *store.FileCredential
		password   string
		at         time.Time
	}{
		"a wrong password":           {credential(nil), "Abcdefgh12345679", now},
		"the password in lower case": {credential(nil), strings.ToLower(password), now},
		"no password":                {credential(nil), "", now},
		"the hash as the password":   {credential(nil), hash, now},
		"a prefix of the password":   {credential(nil), password[:15], now},
		"no credential":              {nil, password, now},
		"expired just now":           {credential(nil), password, now.Add(time.Minute)},
		"expired long ago":           {credential(nil), password, now.AddDate(1, 0, 0)},
		"used": {credential(func(c *store.FileCredential) {
			c.UsedAt = &now
		}), password, now},
		"revoked: without its hash": {credential(func(c *store.FileCredential) {
			c.SecretHash = nil
		}), password, now},
		"used, and its hash gone": {credential(func(c *store.FileCredential) {
			c.SecretHash, c.UsedAt = nil, &now
		}), password, now},
		"an empty hash": {credential(func(c *store.FileCredential) {
			empty := ""
			c.SecretHash = &empty
		}), "", now},
	} {
		assert.False(t, CheckCredentialPassword(tc.credential, tc.password, tc.at), name)
	}

	t.Run("no password opens a credential without a hash", func(t *testing.T) {
		revoked := credential(func(c *store.FileCredential) { c.SecretHash = nil })
		for _, candidate := range []string{"", "0", strings.Repeat("0", 64), password} {
			assert.False(t, CheckCredentialPassword(revoked, candidate, now))
		}
	})
}
