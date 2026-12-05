// SPDX-License-Identifier: Apache-2.0

package store

import (
	"context"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"math"
	"net/url"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/google/uuid"
)

// The station PKI that the manager runs has three levels: an offline root, the platform
// issuing CAs that the root signs, and for each tenant the intermediates that an issuing
// CA signs. The certificate of a charge station is signed by the intermediate of its
// tenant. The trust store holds the public part of all of it and, of the keys, references
// only: a key is held by a key manager outside the database, and is never stored, logged
// or returned here.
//
// Trust is per tenant: the trust anchors of an org are its own intermediates and the CA
// certificates that it uploaded. The issuing CAs and the root are shared by all tenants
// and are never trust anchors.

// TrustAnchorKind says where a trust anchor comes from.
type TrustAnchorKind string

const (
	// TrustAnchorPlatformIntermediate is the CA of a tenant that the platform runs: an
	// intermediate that a platform issuing CA signed, with the reference of its key.
	TrustAnchorPlatformIntermediate TrustAnchorKind = "platform_intermediate"
	// TrustAnchorUploaded is a CA certificate that the tenant uploaded: the public part
	// only.
	TrustAnchorUploaded TrustAnchorKind = "uploaded"
)

// The limits of what the trust store can hold, which the Storable functions check.
const (
	// MaxCertificatePemLength is the most bytes of the PEM text of one certificate.
	MaxCertificatePemLength = 16384
	// MaxCertificateChainPemLength is the most bytes of the PEM text of a chain.
	MaxCertificateChainPemLength = 4 * MaxCertificatePemLength
	// MaxTrustAnchorLabelLength is the most characters of the label of a trust anchor.
	MaxTrustAnchorLabelLength = 128
	// MaxKeyRefLength is the most bytes of a key reference.
	MaxKeyRefLength = 512
	// MaxRevocationReasonLength is the most characters of the reason of a revocation, and
	// of the name of who revoked.
	MaxRevocationReasonLength = 255
	// MaxCertificateSerialNumberLength is the most hex digits of a serial number: 20
	// octets, the most that a certificate may have.
	MaxCertificateSerialNumberLength = 40
	// the station key of an issued certificate is as long as a station key at most
	maxIssuedCertificateStationKeyLength = 80
)

// keyRefSchemes are the kinds of key reference that a key manager resolves: a key of the
// Vault Transit engine, a key file (development and tests) and a secret of Google Secret
// Manager.
var keyRefSchemes = []string{"vault-transit", "file", "gcp-secret"}

// KeyRefSchemes returns the schemes that a key reference can have.
func KeyRefSchemes() []string {
	return slices.Clone(keyRefSchemes)
}

// PlatformIssuingCA is a CA of level 2 of the station PKI: the offline root signed it,
// and it signs the intermediates of the tenants. It is shared by all tenants and is never
// a trust anchor.
type PlatformIssuingCA struct {
	// Id is a UUID. AddPlatformIssuingCA generates it (UUIDv7) when it is empty.
	Id string
	// CertificatePem is the certificate as one PEM block. The store keeps it in its
	// canonical form: the block alone, without text around it.
	CertificatePem string
	// RootCertificatePem is the certificate of the offline root that signed
	// CertificatePem (public), kept in its canonical form too.
	RootCertificatePem string
	// FingerprintSHA256, Subject, NotBefore and NotAfter are what CertificatePem says:
	// the store sets them, whatever is given. See CertificateFingerprint.
	FingerprintSHA256 string
	Subject           string
	NotBefore         time.Time
	NotAfter          time.Time
	// KeyRef names the key of the CA where a key manager holds it, for example
	// "vault-transit://transit/station-issuing-g1?version=1". It is never the key.
	KeyRef string
	// Active says that this is the issuing CA that signs the new intermediates. At most
	// one is active, and never a revoked one. SetActivePlatformIssuingCA sets it.
	Active bool
	// RevokedAt is when the CA was revoked; nil when it is not.
	RevokedAt *time.Time
	// CreatedAt is when the CA was added: the time of the store when it is zero.
	CreatedAt time.Time
}

// TrustAnchor is a CA certificate that the certificates of the charge stations of an org
// may chain to: an intermediate that the platform runs for the org, or a CA certificate
// that the org uploaded.
type TrustAnchor struct {
	// Id is a UUID. AddTrustAnchor generates it (UUIDv7) when it is empty.
	Id    string
	OrgId string
	Kind  TrustAnchorKind
	Label string
	// CertificatePem is the certificate as one PEM block, kept in its canonical form.
	CertificatePem string
	// FingerprintSHA256, Subject, NotBefore and NotAfter are what CertificatePem says:
	// the store sets them, whatever is given. See CertificateFingerprint.
	FingerprintSHA256 string
	Subject           string
	NotBefore         time.Time
	NotAfter          time.Time

	// The rest is for a platform intermediate only; an uploaded anchor has none of it.

	// KeyRef names the key of the intermediate where a key manager holds it. It is never
	// the key.
	KeyRef *string
	// IssuingCAId is the platform issuing CA that signed the intermediate.
	IssuingCAId *string
	// ChainPem is what follows the intermediate in the chain that a charge station is
	// given: the certificate of the issuing CA. It may be empty.
	ChainPem string
	// Generation counts the intermediates of the org: 1, 2, ... An org has one
	// intermediate of a generation.
	Generation int
	// Signing says that this is the intermediate that signs the new certificates of the
	// org. At most one of an org is, and never a revoked one. SetSigningIntermediate
	// sets it.
	Signing bool

	// RevokedAt is when the anchor was revoked; nil when it is not. A revoked anchor is
	// no longer to be trusted.
	RevokedAt        *time.Time
	RevocationReason *string
	// CreatedAt is when the anchor was added: the time of the store when it is zero.
	CreatedAt time.Time
}

// IssuedCertificate is the entry of a charge station certificate in the register of the
// certificates that the manager issued. The certificate itself is not kept.
type IssuedCertificate struct {
	OrgId string
	// SerialNumber is the serial number of the certificate, see CertificateSerialNumber.
	// An org has one certificate of a serial number.
	SerialNumber string
	// IssuerFingerprintSHA256 is the fingerprint of the certificate that signed this
	// one: a platform intermediate of the org.
	IssuerFingerprintSHA256 string
	StationKey              string
	FingerprintSHA256       string
	NotBefore               time.Time
	NotAfter                time.Time
	// RevokedAt is when the certificate was revoked; nil when it is not.
	RevokedAt        *time.Time
	RevocationReason *string
	// RevokedBy names who revoked the certificate: the subject of the caller (and whom
	// it acted for), or "system:..." for the manager itself.
	RevokedBy *string
	// CreatedAt is when the certificate was issued: the time of the store when it is
	// zero.
	CreatedAt time.Time
}

// TrustError is what the trust store refuses a record or an argument with: the field, as
// the JSON form of the record names it ("certificatePem", "keyRef"), and the reason. The
// reason never repeats a key reference or the text of a certificate.
type TrustError struct {
	Field  string
	Reason string
}

func (e *TrustError) Error() string {
	return e.Field + " " + e.Reason
}

func trustError(field, format string, args ...any) error {
	return &TrustError{Field: field, Reason: fmt.Sprintf(format, args...)}
}

// TrustTimestamp is a time as the trust store keeps it: UTC, to the microsecond (the
// precision of PostgreSQL).
func TrustTimestamp(t time.Time) time.Time {
	return MessageLogTimestamp(t)
}

// CertificateFingerprint returns the fingerprint of a certificate as the trust store
// keeps and compares it: the SHA-256 of its DER encoding in lowercase hex.
func CertificateFingerprint(cert *x509.Certificate) string {
	sum := sha256.Sum256(cert.Raw)
	return hex.EncodeToString(sum[:])
}

// CertificateSerialNumber returns the serial number of a certificate as the trust store
// keeps and compares it: in lowercase hex without leading zeros.
func CertificateSerialNumber(cert *x509.Certificate) string {
	if cert.SerialNumber == nil {
		return ""
	}
	return cert.SerialNumber.Text(16)
}

func isLowerHex(s string) bool {
	for i := 0; i < len(s); i++ {
		if c := s[i]; (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// IsCertificateFingerprint reports whether s has the form of a fingerprint: 64 lowercase
// hex digits.
func IsCertificateFingerprint(s string) bool {
	return len(s) == sha256.Size*2 && isLowerHex(s)
}

// IsCertificateSerialNumber reports whether s has the form of a serial number: 1 to 40
// lowercase hex digits, the first of them not 0. A serial number is a positive number of
// 20 octets at most.
func IsCertificateSerialNumber(s string) bool {
	return len(s) >= 1 && len(s) <= MaxCertificateSerialNumberLength && s[0] != '0' && isLowerHex(s)
}

const certificatePemType = "CERTIFICATE"

// EncodeCertificatePEM returns the certificate as one PEM block: the canonical form in
// which the trust store keeps a certificate.
func EncodeCertificatePEM(cert *x509.Certificate) string {
	return string(pem.EncodeToMemory(&pem.Block{Type: certificatePemType, Bytes: cert.Raw}))
}

// ParseCertificateChainPEM returns the certificates of pemData in their order: one or
// more PEM blocks of the type CERTIFICATE, with nothing but white space after the last of
// them. A block of another type, such as a key, is an error.
func ParseCertificateChainPEM(pemData string) ([]*x509.Certificate, error) {
	var certs []*x509.Certificate
	rest := []byte(pemData)
	for {
		block, remaining := pem.Decode(rest)
		if block == nil {
			break
		}
		if block.Type != certificatePemType {
			return nil, fmt.Errorf("holds a PEM block that is no certificate")
		}
		cert, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			return nil, fmt.Errorf("holds a certificate that cannot be read: %w", err)
		}
		certs = append(certs, cert)
		rest = remaining
	}
	if len(certs) == 0 {
		return nil, errors.New("holds no PEM certificate")
	}
	if len(strings.TrimSpace(string(rest))) > 0 {
		return nil, errors.New("holds something that is no PEM certificate after its certificates")
	}
	return certs, nil
}

// ParseCertificatePEM returns the certificate of pemData: exactly one PEM block of the
// type CERTIFICATE, with nothing but white space after it.
func ParseCertificatePEM(pemData string) (*x509.Certificate, error) {
	certs, err := ParseCertificateChainPEM(pemData)
	if err != nil {
		return nil, err
	}
	if len(certs) != 1 {
		return nil, fmt.Errorf("holds %d certificates instead of one", len(certs))
	}
	return certs[0], nil
}

// CheckCACertificate checks that a certificate is one of a CA that may sign certificates:
// its basic constraints say CA and its key usage says certificate signing.
func CheckCACertificate(cert *x509.Certificate) error {
	if !cert.BasicConstraintsValid || !cert.IsCA {
		return errors.New("is not the certificate of a CA")
	}
	if cert.KeyUsage&x509.KeyUsageCertSign == 0 {
		return errors.New("is the certificate of a CA whose key usage does not allow signing certificates")
	}
	return nil
}

// caCertificate reads the one CA certificate of a field of a record.
func caCertificate(field, pemData string) (*x509.Certificate, error) {
	if pemData == "" {
		return nil, trustError(field, "is required")
	}
	if len(pemData) > MaxCertificatePemLength {
		return nil, trustError(field, "must have %d bytes at most", MaxCertificatePemLength)
	}
	cert, err := ParseCertificatePEM(pemData)
	if err != nil {
		return nil, trustError(field, "%v", err)
	}
	if err := CheckCACertificate(cert); err != nil {
		return nil, trustError(field, "%v", err)
	}
	if cert.NotAfter.Before(cert.NotBefore) {
		return nil, trustError(field, "is a certificate whose validity ends before it starts")
	}
	return cert, nil
}

// certificateSubject returns the subject of a certificate as a text that a store can
// keep: what is no valid UTF-8, and every control character, is replaced.
func certificateSubject(cert *x509.Certificate) string {
	subject := strings.ToValidUTF8(cert.Subject.String(), string(utf8.RuneError))
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return utf8.RuneError
		}
		return r
	}, subject)
}

// ValidateKeyRef checks that ref is a key reference: a URI of one of the KeyRefSchemes,
// such as "vault-transit://transit/station-issuing-g1?version=1", without white space and
// without credentials. Anything else is refused, so that what is no reference to a key
// (the key itself, for one) is never stored. The reason of a refusal is a *TrustError for
// the field "keyRef", which does not repeat the reference.
func ValidateKeyRef(ref string) error {
	const field = "keyRef"
	if ref == "" {
		return trustError(field, "is required")
	}
	if len(ref) > MaxKeyRefLength {
		return trustError(field, "must have %d bytes at most", MaxKeyRefLength)
	}
	for i := 0; i < len(ref); i++ {
		if ref[i] <= ' ' || ref[i] > '~' {
			return trustError(field, "must be a URI without white space")
		}
	}
	u, err := url.Parse(ref)
	if err != nil {
		return trustError(field, "must be a URI")
	}
	if !slices.Contains(keyRefSchemes, u.Scheme) || !strings.HasPrefix(ref, u.Scheme+"://") {
		return trustError(field, "must be a URI of one of the schemes %s, as in %s://...",
			strings.Join(keyRefSchemes, ", "), keyRefSchemes[0])
	}
	if u.User != nil {
		return trustError(field, "must not hold credentials")
	}
	if u.Host == "" && strings.Trim(u.Path, "/") == "" {
		return trustError(field, "must name a key")
	}
	return nil
}

// checkTrustText checks a free text of a record: valid UTF-8 without a zero character, of
// maxLength characters at most.
func checkTrustText(field, text string, maxLength int) error {
	if !utf8.ValidString(text) || strings.IndexByte(text, 0) >= 0 {
		return trustError(field, "must be text")
	}
	if utf8.RuneCountInString(text) > maxLength {
		return trustError(field, "must have %d characters at most", maxLength)
	}
	return nil
}

// canonicalTrustId returns the canonical form of the id of a record, and "" for "": the
// store generates the id then.
func canonicalTrustId(field, id string) (string, error) {
	if id == "" {
		return "", nil
	}
	parsed, err := uuid.Parse(id)
	if err != nil {
		return "", trustError(field, "must be a UUID")
	}
	return parsed.String(), nil
}

func requiredTrustId(field, id string) (string, error) {
	if id == "" {
		return "", trustError(field, "is required")
	}
	return canonicalTrustId(field, id)
}

// storableCreatedAt is the time at which a record was created as a store keeps it; the
// zero time stays: the store takes its own time then.
func storableCreatedAt(t time.Time) time.Time {
	if t.IsZero() {
		return time.Time{}
	}
	return TrustTimestamp(t)
}

// StorablePlatformIssuingCA checks an issuing CA that is to be added and returns it as a
// store keeps it: a copy with the ids and the certificates in their canonical form, the
// fingerprint, the subject and the validity that the certificate says, and the times in
// UTC to the microsecond. Id and CreatedAt stay empty when they are: the store sets them.
//
// Both certificates must be the certificates of a CA, and the root must have signed the
// certificate. The key reference must pass ValidateKeyRef. A new issuing CA is neither
// active nor revoked. The reason of a refusal is a *TrustError.
func StorablePlatformIssuingCA(ca *PlatformIssuingCA) (*PlatformIssuingCA, error) {
	if ca == nil {
		return nil, trustError("issuingCa", "is required")
	}
	c := *ca
	var err error
	if c.Id, err = canonicalTrustId("id", ca.Id); err != nil {
		return nil, err
	}
	cert, err := caCertificate("certificatePem", ca.CertificatePem)
	if err != nil {
		return nil, err
	}
	root, err := caCertificate("rootCertificatePem", ca.RootCertificatePem)
	if err != nil {
		return nil, err
	}
	if err := cert.CheckSignatureFrom(root); err != nil {
		return nil, trustError("rootCertificatePem", "is not the certificate that signed the certificate of the issuing CA")
	}
	if err := ValidateKeyRef(ca.KeyRef); err != nil {
		return nil, err
	}
	if ca.Active {
		return nil, trustError("active", "must be false for a new issuing CA: SetActivePlatformIssuingCA activates it")
	}
	if ca.RevokedAt != nil {
		return nil, trustError("revokedAt", "must be empty for a new issuing CA")
	}

	c.CertificatePem = EncodeCertificatePEM(cert)
	c.RootCertificatePem = EncodeCertificatePEM(root)
	c.FingerprintSHA256 = CertificateFingerprint(cert)
	c.Subject = certificateSubject(cert)
	c.NotBefore = TrustTimestamp(cert.NotBefore)
	c.NotAfter = TrustTimestamp(cert.NotAfter)
	c.CreatedAt = storableCreatedAt(ca.CreatedAt)
	return &c, nil
}

// StorableTrustAnchor checks a trust anchor that is to be added and returns it as a store
// keeps it: a copy with the ids and the certificates in their canonical form, the
// fingerprint, the subject and the validity that the certificate says, and the times in
// UTC to the microsecond. Id and CreatedAt stay empty when they are: the store sets them.
//
// The certificate must be the certificate of a CA. A platform intermediate needs a key
// reference that passes ValidateKeyRef, its issuing CA and a generation from 1; an
// uploaded anchor has none of them and no chain. A new anchor is neither signing nor
// revoked. The reason of a refusal is a *TrustError.
//
// Whether the issuing CA signed an intermediate is checked by CheckTrustAnchorIssuer,
// which needs the issuing CA.
func StorableTrustAnchor(anchor *TrustAnchor) (*TrustAnchor, error) {
	if anchor == nil {
		return nil, trustError("anchor", "is required")
	}
	c := *anchor
	var err error
	if c.Id, err = canonicalTrustId("id", anchor.Id); err != nil {
		return nil, err
	}
	if c.OrgId, err = requiredTrustId("orgId", anchor.OrgId); err != nil {
		return nil, err
	}
	if anchor.Kind != TrustAnchorPlatformIntermediate && anchor.Kind != TrustAnchorUploaded {
		return nil, trustError("kind", "must be %s or %s", TrustAnchorPlatformIntermediate, TrustAnchorUploaded)
	}
	if err := checkTrustText("label", anchor.Label, MaxTrustAnchorLabelLength); err != nil {
		return nil, err
	}
	cert, err := caCertificate("certificatePem", anchor.CertificatePem)
	if err != nil {
		return nil, err
	}

	c.KeyRef, c.IssuingCAId, c.ChainPem = nil, nil, ""
	if anchor.Kind == TrustAnchorUploaded {
		switch {
		case anchor.KeyRef != nil:
			return nil, trustError("keyRef", "must be empty for an uploaded anchor: only its certificate is kept")
		case anchor.IssuingCAId != nil:
			return nil, trustError("issuingCaId", "must be empty for an uploaded anchor")
		case anchor.ChainPem != "":
			return nil, trustError("chainPem", "must be empty for an uploaded anchor")
		case anchor.Generation != 0:
			return nil, trustError("generation", "must be 0 for an uploaded anchor")
		}
	} else {
		if anchor.KeyRef == nil {
			return nil, trustError("keyRef", "is required for a platform intermediate")
		}
		if err := ValidateKeyRef(*anchor.KeyRef); err != nil {
			return nil, err
		}
		keyRef := *anchor.KeyRef
		c.KeyRef = &keyRef

		if anchor.IssuingCAId == nil {
			return nil, trustError("issuingCaId", "is required for a platform intermediate")
		}
		issuingCAId, err := requiredTrustId("issuingCaId", *anchor.IssuingCAId)
		if err != nil {
			return nil, err
		}
		c.IssuingCAId = &issuingCAId

		if anchor.Generation < 1 || anchor.Generation > math.MaxInt32 {
			return nil, trustError("generation", "must be 1 or more for a platform intermediate")
		}
		if anchor.ChainPem != "" {
			if len(anchor.ChainPem) > MaxCertificateChainPemLength {
				return nil, trustError("chainPem", "must have %d bytes at most", MaxCertificateChainPemLength)
			}
			chain, err := ParseCertificateChainPEM(anchor.ChainPem)
			if err != nil {
				return nil, trustError("chainPem", "%v", err)
			}
			for _, link := range chain {
				c.ChainPem += EncodeCertificatePEM(link)
			}
		}
	}
	if anchor.Signing {
		return nil, trustError("signing", "must be false for a new anchor: SetSigningIntermediate makes it the signing one")
	}
	if anchor.RevokedAt != nil {
		return nil, trustError("revokedAt", "must be empty for a new anchor")
	}
	if anchor.RevocationReason != nil {
		return nil, trustError("revocationReason", "must be empty for a new anchor")
	}

	c.CertificatePem = EncodeCertificatePEM(cert)
	c.FingerprintSHA256 = CertificateFingerprint(cert)
	c.Subject = certificateSubject(cert)
	c.NotBefore = TrustTimestamp(cert.NotBefore)
	c.NotAfter = TrustTimestamp(cert.NotAfter)
	c.CreatedAt = storableCreatedAt(anchor.CreatedAt)
	return &c, nil
}

// StorableSigningIntermediate checks an intermediate that is to be added as the signing
// one of its org (AddSigningIntermediate) and returns it as a store keeps it: what
// StorableTrustAnchor returns, for a platform intermediate only. The reason of a refusal
// is a *TrustError.
func StorableSigningIntermediate(anchor *TrustAnchor) (*TrustAnchor, error) {
	stored, err := StorableTrustAnchor(anchor)
	if err != nil {
		return nil, err
	}
	if stored.Kind != TrustAnchorPlatformIntermediate {
		return nil, trustError("kind", "must be %s: an uploaded anchor signs nothing", TrustAnchorPlatformIntermediate)
	}
	return stored, nil
}

// EncodeOrgCursor returns the cursor of the page of ListOrgsWithoutSigningIntermediate
// that follows the org.
func EncodeOrgCursor(orgId string) string {
	return EncodeCursor(orgId)
}

// DecodeOrgCursor returns the id of the org after which a page of
// ListOrgsWithoutSigningIntermediate starts; first is true for "", the first page. The
// first page is told apart because the nil UUID is the id of an org. A cursor that
// EncodeOrgCursor did not make is an error wrapping ErrInvalidCursor.
func DecodeOrgCursor(cursor string) (orgId string, first bool, err error) {
	if cursor == "" {
		return "", true, nil
	}
	orgId, err = DecodeCursor(cursor)
	return orgId, false, err
}

// CheckTrustAnchorIssuer checks a platform intermediate against the issuing CA that it
// names, both as a store keeps them: the issuing CA must not be revoked (ErrInvalidState)
// and must have signed the certificate of the intermediate (a *TrustError for the field
// "issuingCaId"). A store calls it with the issuing CA that it holds before it adds the
// intermediate.
func CheckTrustAnchorIssuer(anchor *TrustAnchor, issuing *PlatformIssuingCA) error {
	if issuing.RevokedAt != nil {
		return fmt.Errorf("issuing CA %s is revoked: %w", issuing.Id, ErrInvalidState)
	}
	cert, err := ParseCertificatePEM(anchor.CertificatePem)
	if err != nil {
		return trustError("certificatePem", "%v", err)
	}
	parent, err := ParseCertificatePEM(issuing.CertificatePem)
	if err != nil {
		return fmt.Errorf("the certificate of issuing CA %s: %w", issuing.Id, err)
	}
	if err := cert.CheckSignatureFrom(parent); err != nil {
		return trustError("issuingCaId", "is not the issuing CA that signed the certificate")
	}
	return nil
}

// CheckCertificateIssuer checks the anchor that the entry of an issued certificate names
// as its issuer, as a store holds it; issuer is nil when the org has no anchor with the
// fingerprint. A certificate is issued by a platform intermediate of the org that is not
// revoked: ErrNotFound for no anchor, ErrInvalidState for an uploaded anchor and for a
// revoked one. A store calls it before it records the certificate.
func CheckCertificateIssuer(issuer *TrustAnchor) error {
	switch {
	case issuer == nil:
		return fmt.Errorf("the org has no anchor with the fingerprint of the issuer: %w", ErrNotFound)
	case issuer.Kind != TrustAnchorPlatformIntermediate:
		return fmt.Errorf("the issuer, anchor %s, is no platform intermediate: %w", issuer.Id, ErrInvalidState)
	case issuer.RevokedAt != nil:
		return fmt.Errorf("the issuer, anchor %s, is revoked: %w", issuer.Id, ErrInvalidState)
	}
	return nil
}

// IsCertificateStationKey reports whether s can be the station key of an issued
// certificate: a text of 1 to 80 characters.
func IsCertificateStationKey(s string) bool {
	return validPresenceKey(s, maxIssuedCertificateStationKeyLength)
}

// StorableIssuedCertificate checks the entry of an issued certificate that is to be
// recorded and returns it as a store keeps it: a copy with the org id in its canonical
// form and the times in UTC to the microsecond. CreatedAt stays zero when it is: the
// store sets it.
//
// The serial number and the two fingerprints must have their form
// (IsCertificateSerialNumber, IsCertificateFingerprint), the station key 1 to 80
// characters, and the validity must not end before it starts. A new entry is not revoked.
// The reason of a refusal is a *TrustError.
func StorableIssuedCertificate(cert *IssuedCertificate) (*IssuedCertificate, error) {
	if cert == nil {
		return nil, trustError("certificate", "is required")
	}
	c := *cert
	var err error
	if c.OrgId, err = requiredTrustId("orgId", cert.OrgId); err != nil {
		return nil, err
	}
	switch {
	case !IsCertificateSerialNumber(cert.SerialNumber):
		return nil, trustError("serialNumber", "must be 1 to %d lowercase hex digits without a leading zero", MaxCertificateSerialNumberLength)
	case !IsCertificateFingerprint(cert.IssuerFingerprintSHA256):
		return nil, trustError("issuerFingerprintSha256", "must be the SHA-256 of a certificate as 64 lowercase hex digits")
	case !IsCertificateFingerprint(cert.FingerprintSHA256):
		return nil, trustError("fingerprintSha256", "must be the SHA-256 of the certificate as 64 lowercase hex digits")
	case !IsCertificateStationKey(cert.StationKey):
		return nil, trustError("stationKey", "must have 1 to %d characters", maxIssuedCertificateStationKeyLength)
	case cert.NotBefore.IsZero():
		return nil, trustError("notBefore", "is required")
	case cert.NotAfter.IsZero():
		return nil, trustError("notAfter", "is required")
	case cert.NotAfter.Before(cert.NotBefore):
		return nil, trustError("notAfter", "must not be before notBefore")
	case cert.RevokedAt != nil:
		return nil, trustError("revokedAt", "must be empty for a new certificate")
	case cert.RevocationReason != nil:
		return nil, trustError("revocationReason", "must be empty for a new certificate")
	case cert.RevokedBy != nil:
		return nil, trustError("revokedBy", "must be empty for a new certificate")
	}
	c.NotBefore = TrustTimestamp(cert.NotBefore)
	c.NotAfter = TrustTimestamp(cert.NotAfter)
	c.CreatedAt = storableCreatedAt(cert.CreatedAt)
	return &c, nil
}

// CheckRevocation checks what a revocation is given: the time, which is required, the
// reason and who revokes, each a text of MaxRevocationReasonLength characters at most
// that may be empty. The reason of a refusal is a *TrustError for the field "revokedAt",
// "revocationReason" or "revokedBy".
func CheckRevocation(reason, revokedBy string, at time.Time) error {
	if at.IsZero() {
		return trustError("revokedAt", "is required")
	}
	if err := checkTrustText("revocationReason", reason, MaxRevocationReasonLength); err != nil {
		return err
	}
	return checkTrustText("revokedBy", revokedBy, MaxRevocationReasonLength)
}

// EncodeIssuedCertificateCursor returns the cursor of the page of ListIssuedCertificates
// that follows the certificate with the time and the serial number.
func EncodeIssuedCertificateCursor(createdAt time.Time, serialNumber string) string {
	return base64.RawURLEncoding.EncodeToString([]byte(createdAt.UTC().Format(time.RFC3339Nano) + "|" + serialNumber))
}

// DecodeIssuedCertificateCursor returns the time and the serial number of the certificate
// after which a page of ListIssuedCertificates starts; first is true for "", the first
// page. A cursor that EncodeIssuedCertificateCursor did not make is an error wrapping
// ErrInvalidCursor.
func DecodeIssuedCertificateCursor(cursor string) (createdAt time.Time, serialNumber string, first bool, err error) {
	if cursor == "" {
		return time.Time{}, "", true, nil
	}
	raw, err := base64.RawURLEncoding.DecodeString(cursor)
	if err != nil {
		return time.Time{}, "", false, fmt.Errorf("%w: %v", ErrInvalidCursor, err)
	}
	at, serialNumber, found := strings.Cut(string(raw), "|")
	if !found {
		return time.Time{}, "", false, fmt.Errorf("%w: not a time and a serial number", ErrInvalidCursor)
	}
	createdAt, err = time.Parse(time.RFC3339Nano, at)
	if err != nil {
		return time.Time{}, "", false, fmt.Errorf("%w: %v", ErrInvalidCursor, err)
	}
	if !IsCertificateSerialNumber(serialNumber) {
		return time.Time{}, "", false, fmt.Errorf("%w: not a serial number", ErrInvalidCursor)
	}
	return createdAt.UTC(), serialNumber, false, nil
}

// EncodeTrustAnchorExpiryCursor returns the cursor of the page of
// ListSigningIntermediatesExpiringBefore that follows the anchor with the end of validity
// and the id.
func EncodeTrustAnchorExpiryCursor(notAfter time.Time, id string) string {
	// a time and a UUID, as the cursor of a list of CDRs
	return EncodeCdrCursor(notAfter, id)
}

// DecodeTrustAnchorExpiryCursor returns the end of validity and the id of the anchor after
// which a page of ListSigningIntermediatesExpiringBefore starts; first is true for "", the
// first page. A cursor that EncodeTrustAnchorExpiryCursor did not make is an error
// wrapping ErrInvalidCursor.
func DecodeTrustAnchorExpiryCursor(cursor string) (notAfter time.Time, id string, first bool, err error) {
	return DecodeCdrCursor(cursor)
}

// TrustStore holds the station PKI: the platform issuing CAs, the trust anchors of the
// tenants and the register of the charge station certificates that the manager issued.
//
// The anchors and the issued certificates of a tenant are read and written with their
// org: a record of another org is not found, and never returned. The three lists that
// take no org (ListTrustAnchorsByIssuingCA, ListSigningIntermediatesExpiringBefore,
// ListOrgsWithoutSigningIntermediate) are for the platform itself, which rotates and
// revokes the intermediates of every org; what they return names its org.
//
// No key is stored: an issuing CA and an intermediate carry the reference of their key
// (ValidateKeyRef). What a record says about its certificate (fingerprint, subject,
// validity) is read from the certificate by the store.
//
// Lookups return nil, nil when there is no such record; an id that is not a UUID and a
// serial number that has not the form of one name no record. An org id that is not a UUID
// is an error. A record that the Storable function of its kind refuses is not stored: the
// error is a *TrustError that names the field. A call that is refused writes nothing.
// Times are kept in UTC to the microsecond.
//
// The PostgreSQL store reads all of it from the primary also when a read replica is
// configured: a revocation and a new intermediate are seen by the next read.
type TrustStore interface {
	// AddPlatformIssuingCA stores the issuing CA (StorablePlatformIssuingCA) and writes
	// what is stored back into ca. It is not active. ErrAlreadyExists when the id is
	// taken or the certificate is an issuing CA already.
	AddPlatformIssuingCA(ctx context.Context, ca *PlatformIssuingCA) error
	// ListPlatformIssuingCAs returns every issuing CA, also the revoked ones, in the
	// order in which they were added (then by id).
	ListPlatformIssuingCAs(ctx context.Context) ([]*PlatformIssuingCA, error)
	GetPlatformIssuingCA(ctx context.Context, id string) (*PlatformIssuingCA, error)
	// GetActivePlatformIssuingCA returns the issuing CA that signs the new intermediates;
	// nil, nil when none is active.
	GetActivePlatformIssuingCA(ctx context.Context) (*PlatformIssuingCA, error)
	// SetActivePlatformIssuingCA makes the issuing CA the active one; the one that was
	// active is not any more, in the same step. ErrNotFound when there is no such issuing
	// CA, ErrInvalidState when it is revoked; the active one stays as it was then.
	SetActivePlatformIssuingCA(ctx context.Context, id string) error
	// RevokePlatformIssuingCA records that the issuing CA was revoked at the time, and
	// that it is not active any more. It returns false, and changes nothing, when it was
	// revoked already; ErrNotFound when there is no such issuing CA. It does not touch
	// the intermediates that the CA signed (ListTrustAnchorsByIssuingCA); no new one can
	// be added under it.
	RevokePlatformIssuingCA(ctx context.Context, id string, at time.Time) (bool, error)

	// AddTrustAnchor stores the anchor (StorableTrustAnchor) and writes what is stored
	// back into anchor. It is not signing. ErrAlreadyExists when the id is taken, when
	// the org has the certificate as an anchor already, and for an intermediate also when
	// the org has an intermediate of the generation, or when the certificate or the key
	// reference is the one of an intermediate of any org. For an intermediate the issuing
	// CA must exist (ErrNotFound), must not be revoked (ErrInvalidState) and must have
	// signed the certificate (CheckTrustAnchorIssuer). The same certificate can be
	// uploaded by several orgs.
	AddTrustAnchor(ctx context.Context, anchor *TrustAnchor) error
	// AddSigningIntermediate stores a platform intermediate (StorableSigningIntermediate)
	// as AddTrustAnchor does and makes it the one that signs the new certificates of its
	// org, in one step: the one that was signing is not any more. Either all of it
	// happens or nothing is stored, so an org is never left with a new intermediate that
	// does not sign beside an old one that does. It writes what is stored back into
	// anchor, which is signing. The errors are those of AddTrustAnchor; an uploaded
	// anchor is refused with a *TrustError.
	AddSigningIntermediate(ctx context.Context, anchor *TrustAnchor) error
	GetTrustAnchor(ctx context.Context, orgId, id string) (*TrustAnchor, error)
	// ListTrustAnchors returns every anchor of the org, also the revoked and the expired
	// ones, in the order in which they were added (then by id).
	ListTrustAnchors(ctx context.Context, orgId string) ([]*TrustAnchor, error)
	// DeleteTrustAnchor deletes an anchor that the org uploaded. ErrNotFound when the org
	// has no such anchor. A platform intermediate is ErrInvalidState: it is revoked, not
	// deleted, so that its generation is not used again and the certificates that it
	// issued keep their issuer.
	DeleteTrustAnchor(ctx context.Context, orgId, id string) error
	// SetSigningIntermediate makes the intermediate the one that signs the new
	// certificates of the org; the one that was signing is not any more, in the same
	// step. ErrNotFound when the org has no such anchor, ErrInvalidState when the anchor
	// was uploaded or is revoked; the signing one stays as it was then.
	SetSigningIntermediate(ctx context.Context, orgId, id string) error
	// GetSigningIntermediate returns the intermediate that signs the new certificates of
	// the org; nil, nil when the org has none.
	GetSigningIntermediate(ctx context.Context, orgId string) (*TrustAnchor, error)
	// RevokeTrustAnchor records that the anchor was revoked at the time, for the reason,
	// and that it is not signing any more. It returns false, and changes nothing, when
	// it was revoked already; ErrNotFound when the org has no such anchor. The reason
	// and the time must pass CheckRevocation.
	RevokeTrustAnchor(ctx context.Context, orgId, id, reason string, at time.Time) (bool, error)
	// ListTrustAnchorsByIssuingCA returns a page of the intermediates of every org that
	// the issuing CA signed, also the revoked ones, ordered by id, and the cursor of the
	// next page ("" after the last page).
	ListTrustAnchorsByIssuingCA(ctx context.Context, issuingCAId string, page PageRequest) ([]*TrustAnchor, string, error)
	// ListSigningIntermediatesExpiringBefore returns a page of the signing intermediates
	// of every org whose validity ends before the time, the one that ends first first
	// (then by id), and the cursor of the next page ("" after the last page).
	ListSigningIntermediatesExpiringBefore(ctx context.Context, before time.Time, page PageRequest) ([]*TrustAnchor, string, error)
	// ListOrgsWithoutSigningIntermediate returns a page of the ids of the orgs that have
	// platform intermediates and none that signs (the signing one was revoked and has
	// not been replaced), ordered by org id, and the cursor of the next page ("" after
	// the last page). An org that never had an intermediate is not listed.
	ListOrgsWithoutSigningIntermediate(ctx context.Context, page PageRequest) ([]string, string, error)
	// WithTenantCALock runs fn while it holds the lock of the CA of the org: of the
	// callers of an org, on every instance of the manager, one runs at a time; the
	// callers of different orgs do not wait for each other. It is for the code that
	// creates or rotates the intermediate of an org. It returns what fn returns.
	//
	// A caller waits until the lock is free or ctx ends, and then returns the error of
	// ctx without running fn. The lock is given back when fn returns or panics. A call
	// inside fn, with the ctx of fn, for the same org runs under the lock that is held;
	// one for another org is refused with ErrInvalidState, so that two callers cannot
	// wait for each other.
	//
	// The lock is taken outside a transaction, and a transaction that the work needs is
	// run in fn: inside a RunInTx the call is refused with ErrInvalidState, because the
	// lock would be given back before the transaction is committed.
	//
	// The lock orders the callers and nothing else: the store calls of fn are made as
	// always, and what keeps the records right is their own rules (one signing
	// intermediate and one intermediate of a generation per org).
	WithTenantCALock(ctx context.Context, orgId string, fn func(ctx context.Context) error) error

	// RecordIssuedCertificate stores the entry of a certificate that was issued
	// (StorableIssuedCertificate) and writes what is stored back into cert. The issuer
	// must be a platform intermediate of the org (ErrNotFound when the org has no anchor
	// with the fingerprint; ErrInvalidState when the anchor was uploaded or is revoked).
	// ErrAlreadyExists when the org has a certificate of the serial number.
	RecordIssuedCertificate(ctx context.Context, cert *IssuedCertificate) error
	GetIssuedCertificate(ctx context.Context, orgId, serialNumber string) (*IssuedCertificate, error)
	// ListIssuedCertificates returns a page of the certificates of the org, or of one of
	// its charge stations when stationKey is not empty, the newest first (then by serial
	// number, the last first), and the cursor of the next page ("" after the last page).
	ListIssuedCertificates(ctx context.Context, orgId, stationKey string, page PageRequest) ([]*IssuedCertificate, string, error)
	// RevokeIssuedCertificate records that the certificate was revoked at the time, for
	// the reason, by revokedBy. It returns false, and changes nothing, when it was
	// revoked already; ErrNotFound when the org has no such certificate. The reason, who
	// revokes and the time must pass CheckRevocation.
	RevokeIssuedCertificate(ctx context.Context, orgId, serialNumber, reason, revokedBy string, at time.Time) (bool, error)
	// ListRevokedCertificates returns the revoked certificates of the org that are still
	// valid at now (a certificate is valid up to and including its NotAfter), ordered by
	// serial number.
	ListRevokedCertificates(ctx context.Context, orgId string, now time.Time) ([]*IssuedCertificate, error)
}
