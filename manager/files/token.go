// SPDX-License-Identifier: Apache-2.0

package files

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
)

// Purpose says what a token allows: one upload into a file, or downloads of a file.
type Purpose byte

const (
	// PurposeUpload is the purpose of the token in an upload URL.
	PurposeUpload Purpose = 'u'
	// PurposeDownload is the purpose of the token in a download URL.
	PurposeDownload Purpose = 'd'
)

func (p Purpose) valid() bool {
	return p == PurposeUpload || p == PurposeDownload
}

const (
	// MinSigningKeyLength is the least number of bytes of the key that signs the tokens.
	MinSigningKeyLength = 32
	// tokenPayloadLength is the id of the file, the purpose and the time of the expiry.
	tokenPayloadLength = 16 + 1 + 8
	// tokenMacLength is how many bytes of the HMAC-SHA256 a token carries.
	tokenMacLength = 16
	// MaxTokenLength is the most characters of a token.
	MaxTokenLength = 63
)

var (
	// ErrTokenInvalid is returned for a token that the key did not sign, that is for
	// another purpose, or that is no token at all.
	ErrTokenInvalid = errors.New("invalid file token")
	// ErrTokenExpired is returned for a token that the key signed and that has expired.
	ErrTokenExpired = errors.New("file token expired")

	// tokenEncoding refuses what it would not have written itself, so that a token has
	// one spelling
	tokenEncoding = base64.RawURLEncoding.Strict()
)

func tokenMac(key, payload []byte) []byte {
	mac := hmac.New(sha256.New, key)
	mac.Write(payload)
	return mac.Sum(nil)[:tokenMacLength]
}

// SignToken returns the token that allows the purpose for the file until expires, to the
// second: base64url(id | purpose | expiry) + "." + base64url(the first 16 bytes of the
// HMAC-SHA256 of that). It has fewer than 64 characters and only characters that a URL
// path can carry. The token does not hold the key and says nothing but the id of the file.
func SignToken(key []byte, fileId string, p Purpose, expires time.Time) (string, error) {
	if len(key) < MinSigningKeyLength {
		return "", fmt.Errorf("sign file token: the signing key has fewer than %d bytes", MinSigningKeyLength)
	}
	id, err := uuid.Parse(fileId)
	if err != nil {
		return "", fmt.Errorf("sign file token: the file id is not a UUID")
	}
	if !p.valid() {
		return "", fmt.Errorf("sign file token: %q is not a purpose", byte(p))
	}
	seconds := expires.Unix()
	if seconds <= 0 {
		return "", errors.New("sign file token: no time of expiry")
	}

	payload := make([]byte, 0, tokenPayloadLength)
	payload = append(payload, id[:]...)
	payload = append(payload, byte(p))
	payload = binary.BigEndian.AppendUint64(payload, uint64(seconds))
	return tokenEncoding.EncodeToString(payload) + "." + tokenEncoding.EncodeToString(tokenMac(key, payload)), nil
}

// VerifyToken returns the id of the file that the token allows the purpose for. A token
// that the key did not sign, a token for another purpose and anything that is no token is
// ErrTokenInvalid; a token of the key and the purpose whose time has come is
// ErrTokenExpired. The signature is compared in constant time, before anything else of
// the token is looked at.
func VerifyToken(key []byte, token string, p Purpose, now time.Time) (string, error) {
	if len(key) < MinSigningKeyLength || len(token) > MaxTokenLength {
		return "", ErrTokenInvalid
	}
	encodedPayload, encodedMac, found := strings.Cut(token, ".")
	if !found {
		return "", ErrTokenInvalid
	}
	payload, err := tokenEncoding.DecodeString(encodedPayload)
	if err != nil || len(payload) != tokenPayloadLength {
		return "", ErrTokenInvalid
	}
	mac, err := tokenEncoding.DecodeString(encodedMac)
	if err != nil || len(mac) != tokenMacLength {
		return "", ErrTokenInvalid
	}
	if !hmac.Equal(mac, tokenMac(key, payload)) {
		return "", ErrTokenInvalid
	}

	if Purpose(payload[16]) != p || !p.valid() {
		return "", ErrTokenInvalid
	}
	expires := binary.BigEndian.Uint64(payload[17:])
	if seconds := now.Unix(); seconds < 0 || uint64(seconds) >= expires {
		return "", ErrTokenExpired
	}
	return uuid.UUID(payload[:16]).String(), nil
}
