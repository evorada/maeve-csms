// SPDX-License-Identifier: Apache-2.0

// Package peer is the side of the multi-party OCPI server that talks to the peers: the
// outbound client (through the egress proxy, with the OCPI 2.2.1 headers and limits), and
// the tokens: new ones, their hashes, how they are read from an Authorization header and
// how they are sealed for the store. No token and no key is ever logged.
package peer

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"strings"
)

// tokenScheme is the scheme of the Authorization header of OCPI.
const tokenScheme = "Token"

// NewToken returns a new token: 32 random bytes in base64url without padding (43
// characters, within the 64 that OCPI allows).
func NewToken() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("new ocpi token: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

// HashToken is what the store keeps of a token that a peer calls with: its SHA-256.
func HashToken(token string) []byte {
	sum := sha256.Sum256([]byte(token))
	return sum[:]
}

// TokenCandidates reads the token of an Authorization header "Token X" (the scheme in
// any case). OCPI 2.2 sends X = base64(token), older peers the token itself: the answer
// is the decoded X when X is base64 of printable ASCII, then X itself, without
// duplicates. Nil when the header has no token.
func TokenCandidates(authorization string) []string {
	scheme, value, found := strings.Cut(strings.TrimSpace(authorization), " ")
	value = strings.TrimSpace(value)
	if !found || !strings.EqualFold(scheme, tokenScheme) || value == "" {
		return nil
	}
	candidates := make([]string, 0, 2)
	if decoded, err := base64.StdEncoding.DecodeString(value); err == nil && printable(decoded) && string(decoded) != value {
		candidates = append(candidates, string(decoded))
	}
	return append(candidates, value)
}

// printable reports whether b is printable ASCII and not empty.
func printable(b []byte) bool {
	if len(b) == 0 {
		return false
	}
	for _, c := range b {
		if c < 0x20 || c > 0x7e {
			return false
		}
	}
	return true
}

// EncodeAuthorization is the Authorization header of OCPI 2.2.1 for the token:
// "Token " + base64(token).
func EncodeAuthorization(token string) string {
	return tokenScheme + " " + base64.StdEncoding.EncodeToString([]byte(token))
}
