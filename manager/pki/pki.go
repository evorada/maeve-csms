// SPDX-License-Identifier: Apache-2.0

// Package pki is the station PKI of the manager.
//
// This file has what the code around it needs of a certificate: reading it from PEM, its
// fingerprint and its serial number in the form in which the trust store
// (store.TrustStore) keeps and compares them, and the record of a CA certificate that a
// tenant uploads. All of that is pure: no key is read and nothing is stored.
//
// The keys of the CAs are behind a KeyManager (keys.go): what is stored of a key is its
// reference, and the key backend that the reference names signs with it.
// TenantCAProvisioner (ca.go) creates, renews and revokes the CAs of the tenants with
// them, and AutoProvisioner (auto.go) does the creating in the background for the
// requests that must not wait for it.
package pki

import (
	"bytes"
	"crypto/x509"
	"errors"
	"fmt"
	"time"

	"github.com/thoughtworks/maeve-csms/manager/store"
)

// ErrInvalidCertificate is what the functions of this package refuse the PEM text of a
// certificate with: no PEM certificate, more or less of them than expected, or one that
// cannot be read.
var ErrInvalidCertificate = errors.New("invalid certificate")

// ParseCertificatePEM returns the certificate of pemData: exactly one PEM block of the
// type CERTIFICATE, with nothing but white space after it. Anything else is an error
// wrapping ErrInvalidCertificate.
func ParseCertificatePEM(pemData string) (*x509.Certificate, error) {
	cert, err := store.ParseCertificatePEM(pemData)
	if err != nil {
		return nil, fmt.Errorf("%w: the text %v", ErrInvalidCertificate, err)
	}
	return cert, nil
}

// ParseCertificateChainPEM returns the certificates of pemData in their order: one or
// more PEM blocks of the type CERTIFICATE, with nothing but white space after the last of
// them. Anything else is an error wrapping ErrInvalidCertificate.
func ParseCertificateChainPEM(pemData string) ([]*x509.Certificate, error) {
	certs, err := store.ParseCertificateChainPEM(pemData)
	if err != nil {
		return nil, fmt.Errorf("%w: the text %v", ErrInvalidCertificate, err)
	}
	return certs, nil
}

// FingerprintSHA256 returns the fingerprint of the certificate: the SHA-256 of its DER
// encoding in lowercase hex, as the trust store keeps it.
func FingerprintSHA256(cert *x509.Certificate) string {
	return store.CertificateFingerprint(cert)
}

// SerialHex returns the serial number of the certificate in lowercase hex without leading
// zeros, as the register of issued certificates keeps it.
func SerialHex(cert *x509.Certificate) string {
	return store.CertificateSerialNumber(cert)
}

// NewUploadedTrustAnchor returns the record of a CA certificate that an org uploads as a
// trust anchor: the kind is uploaded, and the fingerprint, the subject and the validity
// are what the certificate says. id may be empty: the store generates it then.
//
// pemData must hold exactly one certificate, and it must be the certificate of a CA whose
// key usage allows signing certificates. The error says what is wrong with which field
// (a *store.TrustError); the store makes the same checks when the record is added.
func NewUploadedTrustAnchor(id, orgId, label, pemData string) (*store.TrustAnchor, error) {
	return store.StorableTrustAnchor(&store.TrustAnchor{
		Id:             id,
		OrgId:          orgId,
		Kind:           store.TrustAnchorUploaded,
		Label:          label,
		CertificatePem: pemData,
	})
}

// ExpiredAt reports whether the validity of the certificate of the anchor has ended at
// the time. A certificate is valid up to and including its NotAfter, as in the register
// of the issued certificates (store.TrustStore.ListRevokedCertificates).
func ExpiredAt(anchor *store.TrustAnchor, at time.Time) bool {
	return anchor.NotAfter.Before(at)
}

// TrustedAt reports whether the client certificates of the charge stations of the org of
// the anchor may chain to the anchor at the time: it is not revoked and not expired.
//
// An anchor whose validity has not started yet counts: whoever checks a chain checks the
// validity of every certificate of it at the time of the check, and would otherwise have
// to ask again when the validity starts.
func TrustedAt(anchor *store.TrustAnchor, at time.Time) bool {
	return anchor.RevokedAt == nil && !ExpiredAt(anchor, at)
}

// OfPlatformCA reports whether the certificate is part of the CA hierarchy of the platform
// itself, as the issuing CAs say it: it has the key of one of them or of the root of one
// of them, or one of these signed it. What an issuing CA signed is the intermediate of a
// tenant; what a root signed is an issuing CA.
//
// Such a certificate must not become the uploaded trust anchor of an org: an org that
// trusts the root or an issuing CA trusts the certificates of the charge stations of
// every other org, and one that trusts the intermediate of another org trusts those of
// that org.
func OfPlatformCA(cert *x509.Certificate, issuingCAs []*store.PlatformIssuingCA) (bool, error) {
	for _, ca := range issuingCAs {
		for _, pemData := range []string{ca.CertificatePem, ca.RootCertificatePem} {
			platform, err := ParseCertificatePEM(pemData)
			if err != nil {
				return false, fmt.Errorf("platform issuing CA %s: %w", ca.Id, err)
			}
			if bytes.Equal(cert.RawSubjectPublicKeyInfo, platform.RawSubjectPublicKeyInfo) || cert.CheckSignatureFrom(platform) == nil {
				return true, nil
			}
		}
	}
	return false, nil
}
