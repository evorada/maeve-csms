// SPDX-License-Identifier: Apache-2.0

package pki

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"

	"golang.org/x/exp/slog"
)

// vaultTransitKeyTypes are the types of Transit keys that the manager creates and signs
// with: ECDSA keys, whose signatures Vault returns in the form that a certificate holds.
var vaultTransitKeyTypes = []string{"ecdsa-p256", "ecdsa-p384", "ecdsa-p521"}

// vaultTransitHashes names the digests that a Transit key signs, as Vault names them.
var vaultTransitHashes = map[crypto.Hash]string{
	crypto.SHA256: "sha2-256",
	crypto.SHA384: "sha2-384",
	crypto.SHA512: "sha2-512",
}

// vaultKeyVersionPattern is the version of a Transit key in a reference: a number from 1.
var vaultKeyVersionPattern = regexp.MustCompile(`^[1-9][0-9]{0,8}$`)

// VaultTransitKeyManager keeps the signing keys in the Transit engine of Vault. A key
// never leaves Vault: the manager asks Vault to sign with it, and Vault records every
// signature in its audit log.
//
// A reference is "vault-transit://{mount}/{key}?version={n}". The version is part of it,
// because a CA certificate is bound to one public key: when the key is rotated in Vault,
// the signer of a reference still signs with the version that the reference names.
type VaultTransitKeyManager struct {
	client  *VaultClient
	mount   string
	keyType string

	mu sync.Mutex
	// publicKeys has the public keys of the key versions that were read. The public key
	// of a version never changes.
	publicKeys map[vaultTransitKey]*ecdsa.PublicKey
}

// vaultTransitKey is what a reference names: one version of a key of a Transit mount.
type vaultTransitKey struct {
	mount   string
	name    string
	version int
}

// NewVaultTransitKeyManager returns a key manager that creates its keys in the Transit
// engine that is mounted at mount (as in "transit"), of the type keyType: "ecdsa-p256",
// "ecdsa-p384" or "ecdsa-p521". It resolves the references of keys of every mount.
func NewVaultTransitKeyManager(client *VaultClient, mount, keyType string) (*VaultTransitKeyManager, error) {
	if client == nil {
		return nil, errors.New("vault transit: no client")
	}
	if !validVaultMount(mount) {
		return nil, errors.New("vault transit: the mount is not a mount path")
	}
	if !slices.Contains(vaultTransitKeyTypes, keyType) {
		return nil, fmt.Errorf("vault transit: the key type must be one of %s", strings.Join(vaultTransitKeyTypes, ", "))
	}
	return &VaultTransitKeyManager{
		client:     client,
		mount:      mount,
		keyType:    keyType,
		publicKeys: make(map[vaultTransitKey]*ecdsa.PublicKey),
	}, nil
}

// CreateSigningKey creates a Transit key of the name that cannot be exported and returns
// the reference of its latest version. When Vault has a key of the name it is left as it
// is, and its reference is returned if it is what a new key would be: of the type of the
// key manager, and not exportable. Any other key of the name is refused with
// ErrKeyUnusable.
func (m *VaultTransitKeyManager) CreateSigningKey(ctx context.Context, name string) (string, error) {
	if err := ValidateKeyName(name); err != nil {
		return "", err
	}
	ctx, cancel := m.client.bound(ctx)
	defer cancel()

	// Vault creates the key when it has none of the name, and changes nothing when it has
	// one: neither its type nor its versions
	_, err := m.client.write(ctx, "creating a key", m.mount+"/keys/"+name, map[string]any{
		"type":                   m.keyType,
		"exportable":             false,
		"allow_plaintext_backup": false,
	})
	if err != nil {
		return "", err
	}
	info, err := m.readKey(ctx, m.mount, name)
	if err != nil {
		return "", err
	}
	if info.keyType != m.keyType {
		slog.Warn("vault transit: a key of the name exists with another type", "mount", m.mount, "key", name, "type", info.keyType)
		return "", fmt.Errorf("%w: Vault has a key of the name with another type", ErrKeyUnusable)
	}
	if info.exportable || info.plaintextBackup {
		slog.Warn("vault transit: a key of the name exists and can be exported", "mount", m.mount, "key", name)
		return "", fmt.Errorf("%w: Vault has a key of the name that can be exported", ErrKeyUnusable)
	}
	key := vaultTransitKey{mount: m.mount, name: name, version: info.latestVersion}
	public, err := info.publicKey(key)
	if err != nil {
		return "", err
	}
	m.remember(key, public)
	return key.ref(), nil
}

// Signer returns a signer that has Vault sign with the key version that keyRef names. A
// reference without a version is refused. Public is the public key of that version, read
// from Vault once and kept; Sign asks Vault at every call, and checks the signature that
// Vault returns against that public key before it hands it on.
//
// Sign has no context: a signature takes the request timeout of the client at most, and
// the request is sent once.
func (m *VaultTransitKeyManager) Signer(ctx context.Context, keyRef string) (crypto.Signer, error) {
	key, err := parseVaultTransitKeyRef(keyRef)
	if err != nil {
		return nil, err
	}
	if public := m.remembered(key); public != nil {
		return &vaultTransitSigner{manager: m, key: key, public: public}, nil
	}
	ctx, cancel := m.client.bound(ctx)
	defer cancel()
	info, err := m.readKey(ctx, key.mount, key.name)
	if err != nil {
		return nil, err
	}
	public, err := info.publicKey(key)
	if err != nil {
		return nil, err
	}
	m.remember(key, public)
	return &vaultTransitSigner{manager: m, key: key, public: public}, nil
}

func (m *VaultTransitKeyManager) remembered(key vaultTransitKey) *ecdsa.PublicKey {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.publicKeys[key]
}

func (m *VaultTransitKeyManager) remember(key vaultTransitKey, public *ecdsa.PublicKey) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.publicKeys[key] = public
}

// forget drops the public key of a key version, so that it is read again: Vault signed
// with another key than the one that was read.
func (m *VaultTransitKeyManager) forget(key vaultTransitKey) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.publicKeys, key)
}

// ref returns the reference of the key version.
func (k vaultTransitKey) ref() string {
	return SchemeVaultTransit + "://" + k.mount + "/" + k.name + "?version=" + strconv.Itoa(k.version)
}

// parseVaultTransitKeyRef returns what a reference of the scheme vault-transit names. It
// must have exactly the form "vault-transit://{mount}/{key}?version={n}".
func parseVaultTransitKeyRef(keyRef string) (vaultTransitKey, error) {
	invalid := func(reason string) (vaultTransitKey, error) {
		return vaultTransitKey{}, fmt.Errorf("%w: %s, as in %s://{mount}/{key}?version={n}", ErrInvalidKeyRef, reason, SchemeVaultTransit)
	}
	rest, ok := strings.CutPrefix(keyRef, SchemeVaultTransit+"://")
	if !ok {
		return invalid("a key of Vault Transit is named with its scheme")
	}
	path, query, _ := strings.Cut(rest, "?")
	slash := strings.LastIndexByte(path, '/')
	if slash < 0 {
		return invalid("a key of Vault Transit is named by its mount and its name")
	}
	mount, name := path[:slash], path[slash+1:]
	if !validVaultMount(mount) || ValidateKeyName(name) != nil {
		return invalid("a key of Vault Transit is named by its mount and its name")
	}
	// the version is pinned: without it, a rotation of the key in Vault would change the
	// key that signs under a CA certificate
	version, ok := strings.CutPrefix(query, "version=")
	if !ok || !vaultKeyVersionPattern.MatchString(version) {
		return invalid("a key of Vault Transit is named with its version and nothing after it")
	}
	n, err := strconv.Atoi(version)
	if err != nil {
		return invalid("a key of Vault Transit is named with its version")
	}
	return vaultTransitKey{mount: mount, name: name, version: n}, nil
}

// vaultTransitKeyInfo is what Vault says about a Transit key.
type vaultTransitKeyInfo struct {
	keyType         string
	exportable      bool
	plaintextBackup bool
	latestVersion   int
	// publicKeyPems has the public key of every version that Vault still has, in PEM.
	publicKeyPems map[int]string
}

// readKey reads what Vault says about a Transit key. A key that Vault does not have is
// ErrKeyNotFound.
func (m *VaultTransitKeyManager) readKey(ctx context.Context, mount, name string) (*vaultTransitKeyInfo, error) {
	data, err := m.client.read(ctx, "reading a key", mount+"/keys/"+name)
	if err != nil {
		return nil, err
	}
	if data == nil {
		slog.Warn("vault transit: Vault has no key of the name", "mount", mount, "key", name)
		return nil, fmt.Errorf("%w: Vault has no key of the name", ErrKeyNotFound)
	}

	info := &vaultTransitKeyInfo{publicKeyPems: make(map[int]string)}
	info.keyType, _ = data["type"].(string)
	info.exportable, _ = data["exportable"].(bool)
	info.plaintextBackup, _ = data["allow_plaintext_backup"].(bool)
	info.latestVersion = vaultInt(data["latest_version"])
	versions, _ := data["keys"].(map[string]any)
	for version, value := range versions {
		n, err := strconv.Atoi(version)
		if err != nil {
			continue
		}
		// an asymmetric key has an object for each version; a symmetric key a timestamp
		if fields, ok := value.(map[string]any); ok {
			info.publicKeyPems[n], _ = fields["public_key"].(string)
		}
	}
	if info.keyType == "" || info.latestVersion < 1 {
		slog.Warn("vault transit: the answer of Vault does not describe a key", "mount", mount, "key", name)
		return nil, fmt.Errorf("%w: the answer of Vault does not describe a key", ErrKeyBackendUnavailable)
	}
	return info, nil
}

// vaultInt returns a number of an answer of Vault, 0 when it is none.
func vaultInt(value any) int {
	switch v := value.(type) {
	case json.Number:
		n, err := strconv.Atoi(v.String())
		if err == nil {
			return n
		}
	case float64:
		if v == float64(int(v)) {
			return int(v)
		}
	case int:
		return v
	}
	return 0
}

// publicKey returns the public key of a version of the key. A version that Vault does not
// have (any more) is ErrKeyNotFound, a key that is no ECDSA key ErrKeyUnusable.
func (i *vaultTransitKeyInfo) publicKey(key vaultTransitKey) (*ecdsa.PublicKey, error) {
	if !slices.Contains(vaultTransitKeyTypes, i.keyType) {
		slog.Warn("vault transit: a key of a type that the manager does not sign with", "mount", key.mount, "key", key.name, "type", i.keyType)
		return nil, fmt.Errorf("%w: the key in Vault is not of one of the types %s", ErrKeyUnusable, strings.Join(vaultTransitKeyTypes, ", "))
	}
	pemData, ok := i.publicKeyPems[key.version]
	if !ok {
		slog.Warn("vault transit: Vault does not have the version of the key", "mount", key.mount, "key", key.name, "version", key.version)
		return nil, fmt.Errorf("%w: Vault does not have the version of the key", ErrKeyNotFound)
	}
	block, _ := pem.Decode([]byte(pemData))
	if block == nil {
		return nil, fmt.Errorf("%w: Vault gave no public key for the key", ErrKeyUnusable)
	}
	parsed, err := x509.ParsePKIXPublicKey(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("%w: the public key that Vault gave cannot be read", ErrKeyUnusable)
	}
	public, ok := parsed.(*ecdsa.PublicKey)
	if !ok {
		return nil, fmt.Errorf("%w: the public key that Vault gave is no ECDSA key", ErrKeyUnusable)
	}
	return public, nil
}

// vaultTransitSigner signs with one version of a Transit key.
type vaultTransitSigner struct {
	manager *VaultTransitKeyManager
	key     vaultTransitKey
	public  *ecdsa.PublicKey
}

// Public returns the public key of the key version of the signer.
func (s *vaultTransitSigner) Public() crypto.PublicKey {
	return s.public
}

// Sign has Vault sign digest, which must be the SHA-256, SHA-384 or SHA-512 that opts
// names, with the key version of the signer, and returns the signature in ASN.1 DER. The
// random source is not used: Vault has its own.
func (s *vaultTransitSigner) Sign(_ io.Reader, digest []byte, opts crypto.SignerOpts) ([]byte, error) {
	if opts == nil {
		return nil, errors.New("vault transit: signing needs the hash of the digest")
	}
	algorithm, ok := vaultTransitHashes[opts.HashFunc()]
	if !ok || len(digest) != opts.HashFunc().Size() {
		return nil, errors.New("vault transit: only a SHA-256, SHA-384 or SHA-512 digest is signed")
	}
	client := s.manager.client
	ctx, cancel := client.bound(context.Background())
	defer cancel()

	data, err := client.write(ctx, "signing", s.key.mount+"/sign/"+s.key.name+"/"+algorithm, map[string]any{
		"input":                base64.StdEncoding.EncodeToString(digest),
		"prehashed":            true,
		"marshaling_algorithm": "asn1",
		"key_version":          s.key.version,
	})
	if err != nil {
		return nil, err
	}
	// "vault:v{version}:{signature in base64}"
	text, _ := data["signature"].(string)
	encoded, ok := strings.CutPrefix(text, "vault:v"+strconv.Itoa(s.key.version)+":")
	if !ok {
		return nil, s.mismatch("Vault did not sign with the version of the key")
	}
	signature, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil || !ecdsa.VerifyASN1(s.public, digest, signature) {
		return nil, s.mismatch("the signature of Vault is not one of the public key of the key version")
	}
	return signature, nil
}

// mismatch refuses a signature that is not of the key version of the signer: the key was
// replaced in Vault under its name, or the mount is another one. The public key is read
// again for the next signer.
func (s *vaultTransitSigner) mismatch(reason string) error {
	s.manager.forget(s.key)
	slog.Error("vault transit: "+reason, "mount", s.key.mount, "key", s.key.name, "version", s.key.version)
	return fmt.Errorf("%w: %s", ErrKeyUnusable, reason)
}
