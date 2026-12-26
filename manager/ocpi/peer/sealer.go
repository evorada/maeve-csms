// SPDX-License-Identifier: Apache-2.0

package peer

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/thoughtworks/maeve-csms/manager/store"
)

// TokenKeySize is the size of a key that seals tokens: AES-256.
const TokenKeySize = 32

// tokenKeyId is the form of the id of a key: what the store keeps with a sealed token.
var tokenKeyId = regexp.MustCompile(`^[A-Za-z0-9_-]{1,32}$`)

// ParseKeys reads a key set "k1:<base64 of 32 bytes>,k2:...". An error never shows a key.
func ParseKeys(text string) (map[string][]byte, error) {
	keys := map[string][]byte{}
	for _, entry := range strings.Split(text, ",") {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		id, encoded, found := strings.Cut(entry, ":")
		id = strings.TrimSpace(id)
		switch {
		case !found:
			return nil, errors.New(`every entry of the key set is "<key id>:<base64 of 32 bytes>"`)
		case !tokenKeyId.MatchString(id):
			return nil, errors.New("a key id of the key set is not 1 to 32 letters, digits, '_' or '-'")
		case keys[id] != nil:
			return nil, fmt.Errorf("the key id %s is in the key set more than once", id)
		}
		key, err := base64.StdEncoding.DecodeString(strings.TrimSpace(encoded))
		if err != nil || len(key) != TokenKeySize {
			return nil, fmt.Errorf("the key %s is not base64 of %d bytes", id, TokenKeySize)
		}
		keys[id] = key
	}
	if len(keys) == 0 {
		return nil, errors.New("the key set has no key")
	}
	return keys, nil
}

// TokenSealer encrypts the tokens that the manager calls the peers with, for the store
// (AES-256-GCM, a random nonce, the key id as additional data). It opens what any of its
// keys sealed, and seals with the active key: a rotation adds a key and makes it the
// active one.
type TokenSealer struct {
	aeads  map[string]cipher.AEAD
	active string
}

// NewTokenSealer makes a sealer of the keys (each of TokenKeySize bytes) that seals with
// the key active.
func NewTokenSealer(keys map[string][]byte, active string) (*TokenSealer, error) {
	if _, found := keys[active]; !found {
		return nil, fmt.Errorf("the active key %q is not in the key set", active)
	}
	aeads := make(map[string]cipher.AEAD, len(keys))
	for id, key := range keys {
		if !tokenKeyId.MatchString(id) {
			return nil, errors.New("a key id is not 1 to 32 letters, digits, '_' or '-'")
		}
		if len(key) != TokenKeySize {
			return nil, fmt.Errorf("the key %s does not have %d bytes", id, TokenKeySize)
		}
		block, err := aes.NewCipher(key)
		if err != nil {
			return nil, fmt.Errorf("the key %s: %w", id, err)
		}
		aead, err := cipher.NewGCM(block)
		if err != nil {
			return nil, fmt.Errorf("the key %s: %w", id, err)
		}
		aeads[id] = aead
	}
	return &TokenSealer{aeads: aeads, active: active}, nil
}

// Seal encrypts the token with the active key.
func (s *TokenSealer) Seal(plain string) (store.SealedSecret, error) {
	aead := s.aeads[s.active]
	nonce := make([]byte, aead.NonceSize(), aead.NonceSize()+len(plain)+aead.Overhead())
	if _, err := rand.Read(nonce); err != nil {
		return store.SealedSecret{}, fmt.Errorf("seal a token: %w", err)
	}
	return store.SealedSecret{KeyId: s.active, Ciphertext: aead.Seal(nonce, nonce, []byte(plain), []byte(s.active))}, nil
}

// Open decrypts a sealed token. An error for a key that the sealer does not have and for
// a ciphertext that was changed.
func (s *TokenSealer) Open(sealed store.SealedSecret) (string, error) {
	aead, found := s.aeads[sealed.KeyId]
	if !found {
		return "", fmt.Errorf("open a token: the key %q is not in the key set", sealed.KeyId)
	}
	if len(sealed.Ciphertext) < aead.NonceSize() {
		return "", errors.New("open a token: the ciphertext is too short")
	}
	nonce, ciphertext := sealed.Ciphertext[:aead.NonceSize()], sealed.Ciphertext[aead.NonceSize():]
	plain, err := aead.Open(nil, nonce, ciphertext, []byte(sealed.KeyId))
	if err != nil {
		return "", errors.New("open a token: the ciphertext was changed or sealed with another key")
	}
	return string(plain), nil
}
