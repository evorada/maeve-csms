// SPDX-License-Identifier: Apache-2.0

package registry

import (
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"strings"
)

// CertificateFingerprint returns the fingerprint of a certificate in the form in which
// the manager names the issuer of a revoked certificate: the SHA-256 of the DER encoding
// in lowercase hex (64 digits).
func CertificateFingerprint(cert *x509.Certificate) string {
	sum := sha256.Sum256(cert.Raw)
	return hex.EncodeToString(sum[:])
}

// CertificateSerialNumber returns the serial number of a certificate in the form in which
// the manager names a revoked certificate: lowercase hex without leading zeros. It is ""
// for a certificate without a serial number.
func CertificateSerialNumber(cert *x509.Certificate) string {
	if cert.SerialNumber == nil {
		return ""
	}
	return cert.SerialNumber.Text(16)
}

// RevokedCertificate names a revoked certificate: the certificate with the serial number
// that was signed by the certificate with the fingerprint. The serial number alone does
// not name it: two CAs of an org may have issued the same serial number.
type RevokedCertificate struct {
	// IssuerFingerprint is the fingerprint of the certificate that signed the revoked one,
	// in the form of CertificateFingerprint.
	IssuerFingerprint string
	// SerialNumber is the serial number of the revoked certificate, in the form of
	// CertificateSerialNumber.
	SerialNumber string
}

// TenantTrust is what the client certificate of a charge station of an org is checked
// against: the trust anchors of the org and its revoked certificates.
//
// A TenantTrust cannot be changed once it is made, and all its methods may be called from
// several goroutines: the cache hands the one that it keeps to every connection. A nil
// *TenantTrust is the trust of an org that has no anchors and no revoked certificates.
type TenantTrust struct {
	orgId string
	// roots holds the anchors that can be used; anchored says that the org has anchors,
	// also when none of them can be used.
	roots    *x509.CertPool
	anchored bool
	revoked  map[RevokedCertificate]struct{}
}

// NewTenantTrust returns the trust of an org with the CA certificates as its trust
// anchors and the revoked certificates. The anchors are the only certificates that a chain
// may end at: a certificate above them must not be among them.
func NewTenantTrust(orgId string, anchors []*x509.Certificate, revoked []RevokedCertificate) *TenantTrust {
	return newTenantTrust(orgId, len(anchors) > 0, anchors, revoked)
}

// newTenantTrust is NewTenantTrust for an org that has anchors (anchored), of which only
// some, or none, can be used.
func newTenantTrust(orgId string, anchored bool, anchors []*x509.Certificate, revoked []RevokedCertificate) *TenantTrust {
	t := &TenantTrust{
		orgId:    orgId,
		roots:    x509.NewCertPool(),
		anchored: anchored,
		revoked:  make(map[RevokedCertificate]struct{}, len(revoked)),
	}
	for _, anchor := range anchors {
		if anchor != nil {
			t.roots.AddCert(anchor)
		}
	}
	for _, cert := range revoked {
		t.revoked[revokedKey(cert.IssuerFingerprint, cert.SerialNumber)] = struct{}{}
	}
	return t
}

// revokedKey is the form in which a revoked certificate is kept and looked up: hex digits
// in lower case.
func revokedKey(issuerFingerprint, serialNumber string) RevokedCertificate {
	return RevokedCertificate{
		IssuerFingerprint: strings.ToLower(issuerFingerprint),
		SerialNumber:      strings.ToLower(serialNumber),
	}
}

// OrgId returns the org of the trust; "" for a nil trust.
func (t *TenantTrust) OrgId() string {
	if t == nil {
		return ""
	}
	return t.orgId
}

// HasAnchors reports whether the org has trust anchors of its own. It is also true when
// the org has anchors of which none can be used: such an org trusts nothing, and nothing
// else takes the place of its anchors.
func (t *TenantTrust) HasAnchors() bool {
	return t != nil && t.anchored
}

// Roots returns the trust anchors of the org as the roots of a chain verification. It is
// a copy: a caller cannot change the trust.
func (t *TenantTrust) Roots() *x509.CertPool {
	if t == nil {
		return x509.NewCertPool()
	}
	return t.roots.Clone()
}

// IsRevoked reports whether the certificate with the serial number that was signed by the
// certificate with the fingerprint is revoked. Both are in the forms of
// CertificateSerialNumber and CertificateFingerprint.
func (t *TenantTrust) IsRevoked(issuerFingerprint, serialNumber string) bool {
	if t == nil {
		return false
	}
	_, revoked := t.revoked[revokedKey(issuerFingerprint, serialNumber)]
	return revoked
}
