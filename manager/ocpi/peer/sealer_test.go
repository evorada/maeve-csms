// SPDX-License-Identifier: Apache-2.0

package peer_test

import (
	"bytes"
	"encoding/base64"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thoughtworks/maeve-csms/manager/ocpi/peer"
)

// testKey is a key of the size of a sealing key that the test can tell apart.
func testKey(b byte) []byte {
	return bytes.Repeat([]byte{b}, peer.TokenKeySize)
}

func TestParseKeys(t *testing.T) {
	k1 := base64.StdEncoding.EncodeToString(testKey(1))
	k2 := base64.StdEncoding.EncodeToString(testKey(2))
	keys, err := peer.ParseKeys(" k1:" + k1 + " , k2:" + k2 + ",")
	require.NoError(t, err)
	assert.Equal(t, map[string][]byte{"k1": testKey(1), "k2": testKey(2)}, keys)

	short := base64.StdEncoding.EncodeToString(testKey(1)[:16])
	for _, bad := range []string{"", ",", "k1", "k1:" + short, "k1:not base64", "k 1:" + k1, "k1:" + k1 + ",k1:" + k2} {
		_, err := peer.ParseKeys(bad)
		require.Error(t, err, bad)
		assert.NotContains(t, err.Error(), k1, "an error never shows a key")
		assert.NotContains(t, err.Error(), k2)
	}
}

func TestSealAndOpen(t *testing.T) {
	sealer, err := peer.NewTokenSealer(map[string][]byte{"k1": testKey(1)}, "k1")
	require.NoError(t, err)
	sealed, err := sealer.Seal("token-b")
	require.NoError(t, err)
	assert.Equal(t, "k1", sealed.KeyId)
	assert.NotContains(t, string(sealed.Ciphertext), "token-b")
	again, err := sealer.Seal("token-b")
	require.NoError(t, err)
	assert.NotEqual(t, sealed.Ciphertext, again.Ciphertext, "a random nonce")

	plain, err := sealer.Open(sealed)
	require.NoError(t, err)
	assert.Equal(t, "token-b", plain)
}

func TestRotationKeepsOpeningWhatOldKeysSealed(t *testing.T) {
	old, err := peer.NewTokenSealer(map[string][]byte{"k1": testKey(1)}, "k1")
	require.NoError(t, err)
	sealedWithK1, err := old.Seal("token-1")
	require.NoError(t, err)

	rotated, err := peer.NewTokenSealer(map[string][]byte{"k1": testKey(1), "k2": testKey(2)}, "k2")
	require.NoError(t, err)
	sealedWithK2, err := rotated.Seal("token-2")
	require.NoError(t, err)
	assert.Equal(t, "k2", sealedWithK2.KeyId)

	plain, err := rotated.Open(sealedWithK1)
	require.NoError(t, err)
	assert.Equal(t, "token-1", plain)
	plain, err = rotated.Open(sealedWithK2)
	require.NoError(t, err)
	assert.Equal(t, "token-2", plain)

	_, err = old.Open(sealedWithK2)
	assert.Error(t, err, "a key that the sealer does not have")
}

func TestATamperedTokenDoesNotOpen(t *testing.T) {
	sealer, err := peer.NewTokenSealer(map[string][]byte{"k1": testKey(1), "k2": testKey(2)}, "k1")
	require.NoError(t, err)
	sealed, err := sealer.Seal("token-b")
	require.NoError(t, err)

	tampered := sealed
	tampered.Ciphertext = bytes.Clone(sealed.Ciphertext)
	tampered.Ciphertext[len(tampered.Ciphertext)-1] ^= 1
	_, err = sealer.Open(tampered)
	assert.Error(t, err)

	otherKey := sealed
	otherKey.KeyId = "k2"
	_, err = sealer.Open(otherKey)
	assert.Error(t, err, "the key id is part of what is sealed")

	sealed.Ciphertext = sealed.Ciphertext[:5]
	_, err = sealer.Open(sealed)
	assert.Error(t, err)
}

func TestNewTokenSealerRefusesABadKeySet(t *testing.T) {
	_, err := peer.NewTokenSealer(map[string][]byte{"k1": testKey(1)}, "k2")
	assert.Error(t, err, "the active key is missing")
	_, err = peer.NewTokenSealer(map[string][]byte{"k1": testKey(1)[:16]}, "k1")
	assert.Error(t, err, "a key of 16 bytes")
}
