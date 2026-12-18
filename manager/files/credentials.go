// SPDX-License-Identifier: Apache-2.0

package files

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"fmt"
	"time"

	"github.com/thoughtworks/maeve-csms/manager/store"
)

const (
	// credentialUsernameAlphabet and credentialPasswordAlphabet are the characters of the
	// user name and of the password of a file credential: none of them needs escaping in
	// a URL, and a charge station can type every one of them into an FTP login.
	credentialUsernameAlphabet = "abcdefghijklmnopqrstuvwxyz0123456789"
	credentialPasswordAlphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789"
	// credentialUsernameLength is the number of random characters of a user name, after
	// the letter that says what it is for (57 bits).
	credentialUsernameLength = 11
	// credentialPasswordLength is the number of characters of a password (95 bits).
	credentialPasswordLength = 16
)

// randomText returns n characters of the alphabet from the random source of the system.
// Every character of the alphabet is as likely as any other: a random byte that would
// favour the first characters is thrown away and drawn again.
func randomText(alphabet string, n int) (string, error) {
	if len(alphabet) < 2 || len(alphabet) > 256 {
		return "", fmt.Errorf("random text: an alphabet of %d characters", len(alphabet))
	}
	// the bytes from limit on would wrap around to the first characters once more
	limit := 256 - 256%len(alphabet)
	text := make([]byte, 0, n)
	buf := make([]byte, n+n/2+8)
	for len(text) < n {
		if _, err := rand.Read(buf); err != nil {
			return "", fmt.Errorf("random text: %w", err)
		}
		for _, b := range buf {
			if int(b) < limit && len(text) < n {
				text = append(text, alphabet[int(b)%len(alphabet)])
			}
		}
	}
	return string(text), nil
}

// newCredentialUsername returns a new user name for the purpose: "u" for an upload and "d"
// for a download, and 11 random characters.
func newCredentialUsername(purpose store.FileCredentialPurpose) (string, error) {
	letter := "d"
	if purpose == store.FileCredentialUpload {
		letter = "u"
	}
	random, err := randomText(credentialUsernameAlphabet, credentialUsernameLength)
	if err != nil {
		return "", err
	}
	return letter + random, nil
}

// HashCredentialPassword returns what the store keeps of the password of a file
// credential: its SHA-256 in lowercase hex. The password is 16 random characters, so a
// fast hash is enough: there is nothing to guess.
func HashCredentialPassword(password string) string {
	sum := sha256.Sum256([]byte(password))
	return hex.EncodeToString(sum[:])
}

// CheckCredentialPassword reports whether the password is the one of the credential, and
// the credential can still be used at now: it has its hash (it was not used and not
// revoked) and has not expired. The hashes are compared in constant time, and a
// credential that cannot be used takes as long to refuse as a wrong password.
//
// This is the one place that compares a password with a stored hash. A login that it
// accepts must then take the credential out of use with
// store.FileStore.MarkFileCredentialUsed, and go on only when that succeeds: of two logins
// with the same credential the store lets one through.
func CheckCredentialPassword(c *store.FileCredential, password string, now time.Time) bool {
	presented := HashCredentialPassword(password)
	// a hash that no password has, for the credentials that have none
	stored := "0000000000000000000000000000000000000000000000000000000000000000"
	usable := c != nil && c.SecretHash != nil && c.UsedAt == nil && now.Before(c.ExpiresAt)
	if c != nil && c.SecretHash != nil {
		stored = *c.SecretHash
	}
	same := subtle.ConstantTimeCompare([]byte(presented), []byte(stored)) == 1
	return same && usable
}
