// SPDX-License-Identifier: Apache-2.0

package files

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// Secret is a value that must not be shown: a signing key, an access key. However it is
// printed, logged or written as JSON, it shows as "[redacted]". Convert it with []byte or
// string where the value itself is needed.
type Secret []byte

const redacted = "[redacted]"

// String returns "[redacted]".
func (Secret) String() string { return redacted }

// GoString returns "[redacted]", for %#v.
func (Secret) GoString() string { return redacted }

// Format writes "[redacted]" for every verb, so that no verb (%s, %x, %d, %v, ...) shows
// the bytes.
func (Secret) Format(f fmt.State, _ rune) { _, _ = io.WriteString(f, redacted) }

// MarshalText returns "[redacted]", for the encoders of text and of JSON.
func (Secret) MarshalText() ([]byte, error) { return []byte(redacted), nil }

// MarshalJSON returns the JSON string "[redacted]".
func (Secret) MarshalJSON() ([]byte, error) { return []byte(`"` + redacted + `"`), nil }

// KVReader reads a secret of a key/value engine (version 2) of HashiCorp Vault:
// *pki.VaultClient does. It returns the keys of the current version of the secret with
// their values, and nil without an error when there is no such secret.
type KVReader interface {
	ReadKVv2(ctx context.Context, mount, path string) (map[string]any, error)
}

// The schemes of a secret reference.
const (
	secretSchemeFile  = "file:"
	secretSchemeEnv   = "env:"
	secretSchemeVault = "vault-kv://" // #nosec G101 -- the scheme of a reference, not a credential
)

// maxSecretFileSize is the most bytes of a file that holds a secret.
const maxSecretFileSize = 64 << 10

var (
	// ErrSecretReference is returned for a secret reference that cannot be read as one.
	ErrSecretReference = errors.New("invalid secret reference")
	// ErrNoVault is returned for a vault-kv:// reference when no Vault is configured.
	ErrNoVault = errors.New("no Vault is configured")

	envNamePattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	// the segments of the path of a secret in Vault, and the name of its key
	vaultPathPattern = regexp.MustCompile(`^[A-Za-z0-9_]([A-Za-z0-9_.-]*[A-Za-z0-9_])?(/[A-Za-z0-9_]([A-Za-z0-9_.-]*[A-Za-z0-9_])?)+$`)
	vaultKeyPattern  = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]*$`)
)

// IsVaultSecretReference reports whether ref is a reference to a secret in Vault, which
// ResolveSecret can only read with a KVReader.
func IsVaultSecretReference(ref string) bool {
	return strings.HasPrefix(ref, secretSchemeVault)
}

// ResolveSecret reads the secret that a reference names:
//
//   - "file:/path": the content of the file, which a Vault Agent or the Vault Secrets
//     Operator renders. The path is absolute. One line break at the end is not part of the
//     secret, because rendered files end with one.
//   - "env:NAME": the value of the environment variable.
//   - "vault-kv://<mount>/<path>#<key>": the key of the secret at path in the key/value
//     engine (version 2) that is mounted at mount, read through vault. Without a vault
//     the error wraps ErrNoVault.
//
// A secret that is empty is an error. No error and no log line carries the value of a
// secret: an error names the reference, which says where the secret is, and for a
// reference of no known scheme not even that, because a secret that was written where a
// reference belongs would look like one.
func ResolveSecret(ctx context.Context, ref string, vault KVReader) (Secret, error) {
	switch {
	case strings.HasPrefix(ref, secretSchemeVault):
		return resolveVaultSecret(ctx, ref, vault)
	case strings.HasPrefix(ref, secretSchemeFile):
		return resolveFileSecret(ref)
	case strings.HasPrefix(ref, secretSchemeEnv):
		name, err := secretEnvName(ref)
		if err != nil {
			return nil, err
		}
		value := os.Getenv(name)
		if value == "" {
			return nil, fmt.Errorf("secret %s: the environment variable is not set or empty", ref)
		}
		return Secret(value), nil
	default:
		return nil, fmt.Errorf(`%w: it must start with "file:", "env:" or "vault-kv://"`, ErrSecretReference)
	}
}

// CheckSecretReference reports whether ref has the form of a secret reference, without
// reading the secret: nil for a reference that ResolveSecret can read as one, and
// otherwise the error that ResolveSecret returns for it, which wraps ErrSecretReference.
// What it accepts can only fail to resolve because of what the reference names: a file,
// an environment variable, Vault.
func CheckSecretReference(ref string) error {
	var err error
	switch {
	case strings.HasPrefix(ref, secretSchemeVault):
		_, _, _, err = vaultSecretLocation(ref)
	case strings.HasPrefix(ref, secretSchemeFile):
		_, err = secretFilePath(ref)
	case strings.HasPrefix(ref, secretSchemeEnv):
		_, err = secretEnvName(ref)
	default:
		err = fmt.Errorf(`%w: it must start with "file:", "env:" or "vault-kv://"`, ErrSecretReference)
	}
	return err
}

// secretEnvName returns the name of the environment variable of an env: reference.
func secretEnvName(ref string) (string, error) {
	name := strings.TrimPrefix(ref, secretSchemeEnv)
	if !envNamePattern.MatchString(name) {
		return "", fmt.Errorf("%w: %q does not name an environment variable", ErrSecretReference, secretSchemeEnv)
	}
	return name, nil
}

// secretFilePath returns the path of the file of a file: reference.
func secretFilePath(ref string) (string, error) {
	path := strings.TrimPrefix(ref, secretSchemeFile)
	// file:///path is the same file as file:/path
	path = strings.TrimPrefix(path, "//")
	if !filepath.IsAbs(path) || strings.ContainsRune(path, 0) {
		return "", fmt.Errorf("%w: %q needs an absolute path", ErrSecretReference, secretSchemeFile)
	}
	return filepath.Clean(path), nil
}

// vaultSecretLocation returns the mount, the path and the key of a vault-kv:// reference.
func vaultSecretLocation(ref string) (mount, path, key string, err error) {
	location, key, found := strings.Cut(strings.TrimPrefix(ref, secretSchemeVault), "#")
	if !found || !vaultPathPattern.MatchString(location) || !vaultKeyPattern.MatchString(key) {
		return "", "", "", fmt.Errorf("%w: a reference to Vault has the form vault-kv://<mount>/<path>#<key>", ErrSecretReference)
	}
	mount, path, _ = strings.Cut(location, "/")
	return mount, path, key, nil
}

func resolveFileSecret(ref string) (Secret, error) {
	path, err := secretFilePath(ref)
	if err != nil {
		return nil, err
	}

	file, err := os.Open(path) // #nosec G304 -- the path comes from the configuration of the operator
	if err != nil {
		// the error of the system names the path and why, never the content
		return nil, fmt.Errorf("secret file:%s: %w", path, err)
	}
	defer func() { _ = file.Close() }()
	content, err := io.ReadAll(io.LimitReader(file, maxSecretFileSize+1))
	if err != nil {
		return nil, fmt.Errorf("secret file:%s: cannot be read", path)
	}
	if len(content) > maxSecretFileSize {
		return nil, fmt.Errorf("secret file:%s: larger than %d bytes", path, maxSecretFileSize)
	}
	// the line break that ends a rendered file
	if n := len(content); n > 0 && content[n-1] == '\n' {
		content = content[:n-1]
		if n := len(content); n > 0 && content[n-1] == '\r' {
			content = content[:n-1]
		}
	}
	if len(content) == 0 {
		return nil, fmt.Errorf("secret file:%s: the file is empty", path)
	}
	return Secret(content), nil
}

func resolveVaultSecret(ctx context.Context, ref string, vault KVReader) (Secret, error) {
	mount, path, key, err := vaultSecretLocation(ref)
	if err != nil {
		return nil, err
	}
	if vault == nil {
		return nil, fmt.Errorf("secret %s: %w", ref, ErrNoVault)
	}
	data, err := vault.ReadKVv2(ctx, mount, path)
	if err != nil {
		return nil, fmt.Errorf("secret %s: %w", ref, err)
	}
	if data == nil {
		return nil, fmt.Errorf("secret %s: there is no such secret in Vault", ref)
	}
	value, ok := data[key].(string)
	switch {
	case data[key] == nil:
		return nil, fmt.Errorf("secret %s: the secret has no such key", ref)
	case !ok:
		return nil, fmt.Errorf("secret %s: the value of the key is not a string", ref)
	case value == "":
		return nil, fmt.Errorf("secret %s: the value of the key is empty", ref)
	}
	return Secret(value), nil
}
