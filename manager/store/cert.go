// SPDX-License-Identifier: Apache-2.0

package store

import "context"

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
