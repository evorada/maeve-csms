// SPDX-License-Identifier: Apache-2.0

// Package pki has what the code around the station PKI needs of a certificate: reading it
// from PEM, its fingerprint and its serial number in the form in which the trust store
// (store.TrustStore) keeps and compares them, and the record of a CA certificate that a
// tenant uploads. All of it is pure: no key is read and nothing is stored here.
package pki

import (
	"crypto/x509"
	"errors"
	"fmt"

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
