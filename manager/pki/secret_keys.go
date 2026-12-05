// SPDX-License-Identifier: Apache-2.0

package pki

import (
	"context"
	"crypto"
	"fmt"
	"regexp"
	"strings"

	"golang.org/x/exp/slog"
)

// SecretSource reads the text of a secret of a secret manager by its name. The key
// resolver of the scheme gcp-secret is given one where the manager is put together, so
// that this package does not depend on the client of a secret manager.
type SecretSource func(ctx context.Context, name string) (string, error)

// SecretKeyResolver resolves the references of keys that are kept as secrets of Google
// Secret Manager: "gcp-secret://projects/{project}/secrets/{secret}/versions/{version}",
// where the secret is a private key in PEM. It only resolves: such a key is created and
// stored by whoever runs the secret manager, so no key of a new CA can be created with
// it.
type SecretKeyResolver struct {
	// Source reads the secret that a reference names, by the name after the scheme.
	Source SecretSource
}

// secretVersionPattern is the name of one version of a secret. The version is a number:
// an alias such as "latest" can be moved to another key, and a CA certificate is bound to
// one key.
var secretVersionPattern = regexp.MustCompile(`^projects/[A-Za-z0-9_-]+/secrets/[A-Za-z0-9_-]+/versions/[0-9]+$`)

// Signer returns the signer of the private key in the version of the secret that keyRef
// names. The secret is read at every call and never kept.
func (r *SecretKeyResolver) Signer(ctx context.Context, keyRef string) (crypto.Signer, error) {
	name, ok := strings.CutPrefix(keyRef, SchemeGCPSecret+"://")
	if !ok || !secretVersionPattern.MatchString(name) {
		return nil, fmt.Errorf("%w: a key in a secret is named as %s://projects/{project}/secrets/{secret}/versions/{number}",
			ErrInvalidKeyRef, SchemeGCPSecret)
	}
	if r.Source == nil {
		return nil, fmt.Errorf("%w: no secret manager is configured", ErrKeyBackendUnavailable)
	}
	pemData, err := r.Source(ctx, name)
	if err != nil {
		// the error of the source names the secret: it is for the log
		slog.Warn("pki: reading the secret of a key failed", "secret", name, "err", err)
		return nil, fmt.Errorf("%w: the secret of the key cannot be read", ErrKeyBackendUnavailable)
	}
	signer, err := signerOf(pemData)
	if err != nil {
		slog.Warn("pki: the secret of a key holds no private key that can sign", "secret", name)
		return nil, err
	}
	return signer, nil
}
