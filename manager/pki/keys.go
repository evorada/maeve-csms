// SPDX-License-Identifier: Apache-2.0

package pki

import (
	"context"
	"crypto"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/thoughtworks/maeve-csms/manager/store"
)

// The schemes of the key references that the key managers of this package resolve. They
// are the schemes that the trust store accepts (store.KeyRefSchemes).
const (
	// SchemeVaultTransit is a key of the Transit engine of Vault that never leaves it:
	// "vault-transit://{mount}/{key}?version={n}".
	SchemeVaultTransit = "vault-transit"
	// SchemeFile is a key in a PEM file, for development and tests:
	// "file://{absolute path}".
	SchemeFile = "file"
	// SchemeGCPSecret is a key in a version of a secret of Google Secret Manager:
	// "gcp-secret://projects/{project}/secrets/{secret}/versions/{version}".
	SchemeGCPSecret = "gcp-secret"
)

// What the key managers refuse a call with. None of these errors, and no error that wraps
// one of them, repeats a key reference, the name of a key or where it is kept: that is in
// the log of the manager only, so that an error can be shown to a caller.
var (
	// ErrUnsupportedKeyRef says that no key manager resolves the scheme of a key
	// reference.
	ErrUnsupportedKeyRef = errors.New("unsupported key reference scheme")
	// ErrInvalidKeyRef says that a key reference does not have the form of its scheme.
	ErrInvalidKeyRef = errors.New("invalid key reference")
	// ErrInvalidKeyName says that a name cannot be the name of a signing key.
	ErrInvalidKeyName = errors.New("invalid key name")
	// ErrKeyNotFound says that the key of a reference, or its version, does not exist.
	ErrKeyNotFound = errors.New("key not found")
	// ErrKeyUnusable says that a key exists and cannot be the key of a CA: it is of a
	// kind that the key manager does not sign with, it can be exported, or what was
	// signed with it does not match its public key.
	ErrKeyUnusable = errors.New("key not usable")
	// ErrKeyBackendUnavailable says that the place where the keys are kept cannot be
	// used now: none is configured, it cannot be reached, it did not answer in time, or
	// it refused the manager.
	ErrKeyBackendUnavailable = errors.New("key backend not available")
)

// KeyResolver turns a key reference into a signer. Implementations never log key
// material, and their errors never repeat the reference.
type KeyResolver interface {
	// Signer returns the signer of the key that keyRef names. Its Public is the public
	// key of exactly that key (and version), whatever happened to the key since.
	Signer(ctx context.Context, keyRef string) (crypto.Signer, error)
}

// KeyManager can also create the signing keys of new CAs.
type KeyManager interface {
	KeyResolver
	// CreateSigningKey creates a signing key of the name and returns its reference. It is
	// idempotent per name: when a key of the name exists, the reference of that key is
	// returned and the key is left as it is. The name must pass ValidateKeyName.
	CreateSigningKey(ctx context.Context, name string) (keyRef string, err error)
}

// MaxKeyNameLength is the most characters of the name of a signing key.
const MaxKeyNameLength = 128

// keyNamePattern is what Vault accepts as the name of a Transit key, which is also a
// plain file name: letters, digits and '_', with '-' and '.' between them.
var keyNamePattern = regexp.MustCompile(`^[A-Za-z0-9_]([A-Za-z0-9_.-]*[A-Za-z0-9_])?$`)

// ValidateKeyName checks that name can be the name of a signing key in every key manager:
// 1 to MaxKeyNameLength of the characters a-z, A-Z, 0-9, '_', '-' and '.', the first and
// the last of them a letter, a digit or '_'. So a name is never a path. The error wraps
// ErrInvalidKeyName.
func ValidateKeyName(name string) error {
	if len(name) > MaxKeyNameLength || !keyNamePattern.MatchString(name) {
		return fmt.Errorf("%w: a name has 1 to %d of the characters a-z, A-Z, 0-9, '_', '-' and '.', and starts and ends with a letter, a digit or '_'",
			ErrInvalidKeyName, MaxKeyNameLength)
	}
	return nil
}

// MultiKeyManager dispatches a key reference to the key resolver of its scheme, and
// creates keys with one key manager.
type MultiKeyManager struct {
	// Create creates the keys of new CAs. It is nil when no key backend that can create
	// keys is configured: CreateSigningKey then fails with ErrKeyBackendUnavailable.
	Create KeyManager
	// Resolvers are the key resolvers by the scheme of the references that they resolve.
	Resolvers map[string]KeyResolver
}

// Signer returns the signer of the key that keyRef names, from the resolver of its
// scheme. A reference that the trust store would not keep (store.ValidateKeyRef) is
// refused with ErrInvalidKeyRef, a scheme that is not a scheme of key references with
// ErrUnsupportedKeyRef, and a scheme that has no resolver here with
// ErrKeyBackendUnavailable.
func (m *MultiKeyManager) Signer(ctx context.Context, keyRef string) (crypto.Signer, error) {
	scheme, _, hasScheme := strings.Cut(keyRef, "://")
	if err := store.ValidateKeyRef(keyRef); err != nil {
		if hasScheme && schemePattern.MatchString(scheme) && !slices.Contains(store.KeyRefSchemes(), scheme) {
			return nil, ErrUnsupportedKeyRef
		}
		return nil, fmt.Errorf("%w: %s", ErrInvalidKeyRef, trustReason(err))
	}
	resolver := m.Resolvers[scheme]
	if resolver == nil {
		return nil, fmt.Errorf("%w: no key backend is configured for the scheme of the key reference", ErrKeyBackendUnavailable)
	}
	return resolver.Signer(ctx, keyRef)
}

// CreateSigningKey creates a signing key of the name with the key manager in Create and
// returns its reference, which the trust store keeps (store.ValidateKeyRef). The name is
// checked before anything is asked of the key manager.
func (m *MultiKeyManager) CreateSigningKey(ctx context.Context, name string) (string, error) {
	if err := ValidateKeyName(name); err != nil {
		return "", err
	}
	if m.Create == nil {
		return "", fmt.Errorf("%w: no key backend is configured that creates signing keys", ErrKeyBackendUnavailable)
	}
	keyRef, err := m.Create.CreateSigningKey(ctx, name)
	if err != nil {
		return "", err
	}
	if err := store.ValidateKeyRef(keyRef); err != nil {
		return "", fmt.Errorf("%w: the reference of the new key: %s", ErrInvalidKeyRef, trustReason(err))
	}
	return keyRef, nil
}

// CanCreateSigningKeys reports whether a key backend that creates keys is configured:
// CreateSigningKey fails with ErrKeyBackendUnavailable without one. What needs new keys
// (the CAs of the tenants) asks first, and does nothing where there is none.
func (m *MultiKeyManager) CanCreateSigningKeys() bool {
	return m != nil && m.Create != nil
}

// schemePattern is the scheme of a URI.
var schemePattern = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9+.-]*$`)

// trustReason returns why the trust store refuses a key reference, which never repeats
// the reference.
func trustReason(err error) string {
	var trustErr *store.TrustError
	if errors.As(err, &trustErr) {
		return "it " + trustErr.Reason
	}
	return "it is not a key reference"
}

// ParsePrivateKeyPEM returns the first private key of pemData: a PEM block of the type
// PRIVATE KEY (PKCS #8), RSA PRIVATE KEY (PKCS #1) or EC PRIVATE KEY (SEC 1). Blocks of
// other types before it are skipped.
func ParsePrivateKeyPEM(pemData string) (crypto.PrivateKey, error) {
	block, rest := pem.Decode([]byte(pemData))
	for block != nil {
		switch block.Type {
		case "PRIVATE KEY":
			key, err := x509.ParsePKCS8PrivateKey(block.Bytes)
			if err != nil {
				return nil, fmt.Errorf("cannot parse private key: %v", err)
			}
			return key, nil
		case "RSA PRIVATE KEY":
			key, err := x509.ParsePKCS1PrivateKey(block.Bytes)
			if err != nil {
				return nil, fmt.Errorf("cannot parse rsa private key: %v", err)
			}
			return key, nil
		case "EC PRIVATE KEY":
			key, err := x509.ParseECPrivateKey(block.Bytes)
			if err != nil {
				return nil, fmt.Errorf("cannot parse ec private key: %v", err)
			}
			return key, nil
		}
		block, rest = pem.Decode(rest)
	}
	return nil, errors.New("no private key")
}

// signerOf returns the private key of pemData as a signer.
func signerOf(pemData string) (crypto.Signer, error) {
	key, err := ParsePrivateKeyPEM(pemData)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrKeyUnusable, err)
	}
	signer, ok := key.(crypto.Signer)
	if !ok {
		return nil, fmt.Errorf("%w: the private key cannot sign", ErrKeyUnusable)
	}
	return signer, nil
}
