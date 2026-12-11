// SPDX-License-Identifier: Apache-2.0

package pki

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path"
	"path/filepath"

	"golang.org/x/exp/slog"

	"github.com/thoughtworks/maeve-csms/manager/store"
)

const (
	// the extension of the key files that a FileKeyManager creates
	fileKeyExtension = ".pem"
	// the largest key file that is read
	maxKeyFileSize = 64 << 10
)

// FileKeyManager keeps signing keys as PEM files, for development and tests only: who can
// read the files has the keys. A reference is "file://" and the absolute path of the
// file.
type FileKeyManager struct {
	// Dir is the directory of the keys that CreateSigningKey creates. It is created,
	// for the user of the manager only, with the first key.
	Dir string
}

// CreateSigningKey creates an ECDSA P-256 key in the file {Dir}/{name}.pem (PKCS #8 in
// PEM, readable and writable by the user of the manager only) and returns its reference.
// When the file exists it is the key of the name: its reference is returned and the file
// is never written again, also when several callers create the name at the same time.
func (m *FileKeyManager) CreateSigningKey(ctx context.Context, name string) (string, error) {
	if err := ValidateKeyName(name); err != nil {
		return "", err
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if m.Dir == "" {
		return "", fmt.Errorf("%w: the key files have no directory", ErrKeyBackendUnavailable)
	}
	dir, err := filepath.Abs(m.Dir)
	if err != nil {
		return "", fmt.Errorf("%w: the directory of the key files has no absolute path", ErrKeyBackendUnavailable)
	}
	keyFile := filepath.Join(dir, name+fileKeyExtension)
	keyRef := (&url.URL{Scheme: SchemeFile, Path: filepath.ToSlash(keyFile)}).String()
	// before a key is made: a key whose reference cannot be stored is of no use
	if err := store.ValidateKeyRef(keyRef); err != nil {
		return "", fmt.Errorf("%w: the path of the key file: %s", ErrInvalidKeyRef, trustReason(err))
	}

	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", keyFileError("creating the directory of the key files", dir, err)
	}
	_, err = readKeyFile(keyFile)
	if err == nil {
		return keyRef, nil
	}
	if !errors.Is(err, ErrKeyNotFound) {
		return "", err
	}

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return "", fmt.Errorf("generating a key: %w", err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return "", fmt.Errorf("encoding a key: %w", err)
	}
	// the key is written to a file of its own and then given its name with a link, which
	// fails when the name exists: a key file is complete when it appears, and the first
	// of several callers decides the key of a name
	temp, err := os.CreateTemp(dir, ".new-key-*")
	if err != nil {
		return "", keyFileError("creating a key file", dir, err)
	}
	defer func() {
		_ = os.Remove(temp.Name())
	}()
	_, err = temp.Write(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))
	if closeErr := temp.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return "", keyFileError("writing a key file", dir, err)
	}
	if err := os.Link(temp.Name(), keyFile); err != nil {
		if !errors.Is(err, fs.ErrExist) {
			return "", keyFileError("naming a key file", keyFile, err)
		}
		if _, err := readKeyFile(keyFile); err != nil {
			return "", err
		}
	}
	return keyRef, nil
}

// Signer returns the signer of the key in the file that keyRef names: an ECDSA, RSA or
// Ed25519 key in PEM. The file can be anywhere, not only in Dir.
func (m *FileKeyManager) Signer(ctx context.Context, keyRef string) (crypto.Signer, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	keyFile, err := fileOfKeyRef(keyRef)
	if err != nil {
		return nil, err
	}
	return readKeyFile(keyFile)
}

// fileOfKeyRef returns the file that a reference of the scheme file names: an absolute
// path in its shortest form.
func fileOfKeyRef(keyRef string) (string, error) {
	u, err := url.Parse(keyRef)
	if err != nil || u.Scheme != SchemeFile || u.Host != "" || u.User != nil || u.Opaque != "" ||
		u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return "", fmt.Errorf("%w: a key file is named as file:// and its absolute path", ErrInvalidKeyRef)
	}
	if !path.IsAbs(u.Path) || path.Clean(u.Path) != u.Path || u.Path == "/" {
		return "", fmt.Errorf("%w: a key file is named by its absolute path, without . and .. in it", ErrInvalidKeyRef)
	}
	return filepath.FromSlash(u.Path), nil
}

// readKeyFile returns the signer of the key in a PEM file. A file that is not there is
// ErrKeyNotFound.
func readKeyFile(keyFile string) (crypto.Signer, error) {
	info, err := os.Lstat(keyFile)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("%w: there is no such key file", ErrKeyNotFound)
	}
	if err != nil {
		return nil, keyFileError("looking for a key file", keyFile, err)
	}
	if !info.Mode().IsRegular() || info.Size() > maxKeyFileSize {
		slog.Warn("pki: a key file is not used: it is no regular file, or too large", "file", keyFile)
		return nil, fmt.Errorf("%w: the key file is no regular file of %d bytes at most", ErrKeyUnusable, maxKeyFileSize)
	}
	//#nosec G304 - the file is named by a key reference of the trust store or by the configuration of the manager
	pemData, err := os.ReadFile(keyFile)
	if err != nil {
		return nil, keyFileError("reading a key file", keyFile, err)
	}
	signer, err := signerOf(string(pemData))
	if err != nil {
		slog.Warn("pki: a key file holds no private key that can sign", "file", keyFile)
		return nil, err
	}
	return signer, nil
}

// keyFileError logs what went wrong with a key file or the directory of the key files,
// with its path, and returns the error for the caller, which has the cause without the
// path.
func keyFileError(doing, file string, err error) error {
	slog.Warn("pki: "+doing+" failed", "file", file, "err", err)
	var pathErr *fs.PathError
	var linkErr *os.LinkError
	switch {
	case errors.As(err, &pathErr):
		err = pathErr.Err
	case errors.As(err, &linkErr):
		err = linkErr.Err
	}
	return fmt.Errorf("%w: %s: %w", ErrKeyBackendUnavailable, doing, err)
}
