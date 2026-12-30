// SPDX-License-Identifier: Apache-2.0

package store

import (
	"context"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"fmt"
)

// CertificateStore keeps the client certificates that the gateway looks up by their hash
// when a proxy in front of it terminates TLS. A certificate belongs to an org; orgs that
// have the same certificate each have it on their own. Firestore is single-tenant: it
// ignores the orgs.
type CertificateStore interface {
	// SetCertificate stores a certificate of the org.
	SetCertificate(ctx context.Context, orgId, pemCertificate string) error
	// LookupCertificate returns the certificate with the hash whatever org it belongs to,
	// "" when there is none. It is only for the gateway: a caller of the API is answered
	// with LookupCertificateForOrgs.
	LookupCertificate(ctx context.Context, certificateHash string) (string, error)
	// LookupCertificateForOrgs returns the certificate with the hash when one of the orgs
	// has it, "" otherwise.
	LookupCertificateForOrgs(ctx context.Context, orgIds []string, certificateHash string) (string, error)
	// DeleteCertificate deletes the certificate with the hash of the orgs. What another
	// org has stays.
	DeleteCertificate(ctx context.Context, orgIds []string, certificateHash string) error
}

// CertificateHash returns the hash that a certificate is stored and looked up by: the
// base64url encoded (without padding) SHA-256 hash of the DER bytes. It is an error when
// the first PEM block is not a certificate.
func CertificateHash(pemCertificate string) (string, error) {
	block, _ := pem.Decode([]byte(pemCertificate))
	if block == nil {
		return "", fmt.Errorf("pem block not found")
	}
	if block.Type != "CERTIFICATE" {
		return "", fmt.Errorf("pem block does not contain certificate, but %s", block.Type)
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return "", err
	}

	hash := sha256.Sum256(cert.Raw)
	return base64.RawURLEncoding.EncodeToString(hash[:]), nil
}
