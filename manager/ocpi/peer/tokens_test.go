// SPDX-License-Identifier: Apache-2.0

package peer_test

import (
	"crypto/sha256"
	"encoding/base64"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thoughtworks/maeve-csms/manager/ocpi/peer"
)

func TestNewTokenIsRandomAndFitsOcpi(t *testing.T) {
	a, err := peer.NewToken()
	require.NoError(t, err)
	b, err := peer.NewToken()
	require.NoError(t, err)
	assert.Len(t, a, 43)
	assert.NotEqual(t, a, b)
	decoded, err := base64.RawURLEncoding.DecodeString(a)
	require.NoError(t, err)
	assert.Len(t, decoded, 32)
}

func TestHashToken(t *testing.T) {
	sum := sha256.Sum256([]byte("a-token"))
	assert.Equal(t, sum[:], peer.HashToken("a-token"))
}

func TestTokenCandidates(t *testing.T) {
	encoded := base64.StdEncoding.EncodeToString([]byte("token-c"))
	for header, want := range map[string][]string{
		"Token " + encoded:  {"token-c", encoded},
		"token " + encoded:  {"token-c", encoded},
		"TOKEN  " + encoded: {"token-c", encoded},
		"Token raw-token-c": {"raw-token-c"},
		"Token " + base64.StdEncoding.EncodeToString([]byte{0x01, 0xff}): {base64.StdEncoding.EncodeToString([]byte{0x01, 0xff})},
		"Token abcd":        {"abcd"}, // valid base64 of bytes that are not printable
		"Token ":            nil,
		"Token":             nil,
		"Bearer " + encoded: nil,
		"":                  nil,
	} {
		assert.Equal(t, want, peer.TokenCandidates(header), header)
	}
}

func TestEncodeAuthorization(t *testing.T) {
	assert.Equal(t, "Token "+base64.StdEncoding.EncodeToString([]byte("token-b")), peer.EncodeAuthorization("token-b"))
	assert.Equal(t, []string{"token-b", base64.StdEncoding.EncodeToString([]byte("token-b"))},
		peer.TokenCandidates(peer.EncodeAuthorization("token-b")), "what the client sends, the server reads")
}
