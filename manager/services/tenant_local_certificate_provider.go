// SPDX-License-Identifier: Apache-2.0

package services

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/asn1"
	"encoding/pem"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"golang.org/x/exp/slog"
	"k8s.io/utils/clock"

	"github.com/thoughtworks/maeve-csms/manager/events"
	"github.com/thoughtworks/maeve-csms/manager/pki"
	"github.com/thoughtworks/maeve-csms/manager/store"
)

// What the tenant_local provider refuses a certificate request with. The errors that it
// returns wrap one of these, or one of the CA of the org (pki.ErrNoIssuingCA and the
// others of EnsureTenantIntermediate) and of the key management (pki.ErrKeyUnusable,
// pki.ErrKeyBackendUnavailable and the others of package pki).
var (
	// ErrCertificateTypeNotSupported: the provider signs certificates of this type for
	// no charge station.
	ErrCertificateTypeNotSupported = errors.New("certificate type not supported by the provider")
	// ErrInvalidCSR: the certificate request cannot be read, or its signature does not
	// verify with its own key.
	ErrInvalidCSR = errors.New("invalid certificate signing request")
	// ErrUnsupportedCSRKey: the key of the certificate request is not ECDSA on P-256 or
	// P-384, or RSA of at least 2048 bits.
	ErrUnsupportedCSRKey = errors.New("CSR key type not allowed")
	// ErrCommonNameMismatch: the certificate request does not have exactly one common
	// name, or it is not the id of the charge station that asks.
	ErrCommonNameMismatch = errors.New("CSR common name does not match station id")
	// ErrOrganizationRejected: no organization of the certificate request is one that
	// the tenant accepts.
	ErrOrganizationRejected = errors.New("CSR organization not accepted by tenant")
)

const (
	// DefaultTenantLocalValidity is how long a certificate that the tenant_local provider
	// signs is valid when the provider is not told: a year.
	DefaultTenantLocalValidity = 8760 * time.Hour
	// minRSAKeyBits is the shortest RSA key of a charge station that is signed.
	minRSAKeyBits = 2048
	// leafBackdate is how far before the time that it is signed the validity of a
	// certificate starts, for the clocks of charge stations that are behind.
	leafBackdate = 5 * time.Minute
)

// oidCommonName is the attribute type of a common name in a distinguished name.
var oidCommonName = asn1.ObjectIdentifier{2, 5, 4, 3}

// StationIdentity says which org owns a charge station and which id the station presents
// (*tenancy.Resolver).
type StationIdentity interface {
	OrgIdForStation(ctx context.Context, stationKey string) (string, error)
	StationIdFromKey(stationKey string) string
}

// CertOrgNames says which organization names the tenant of an org accepts in the client
// certificate of a charge station (*tenancy.ConfigProvider). An empty list means no
// check; known is false when the tenant has no list.
type CertOrgNames interface {
	AcceptedCertOrgNames(ctx context.Context, orgId string) (names []string, known bool, err error)
}

// TenantCAs gives the CA of an org that signs the certificates of its charge stations,
// and creates it when the org has none (*pki.TenantCAProvisioner).
type TenantCAs interface {
	EnsureTenantIntermediate(ctx context.Context, orgId string) (*store.TrustAnchor, error)
}

// TenantLocalChargeStationCertificateProvider signs the certificates of the charge
// stations (CSO) with the CA of the org that owns the station: the signing intermediate
// of the org in the station PKI, which is created when the org has none. Every certificate
// is recorded in the register of the issued certificates before it is handed out, so
// that it can be revoked; the gateway then refuses it.
//
// What a certificate request must be to be signed:
//
//   - one PEM block "CERTIFICATE REQUEST" whose signature verifies with its own key, an
//     ECDSA key on P-256 or P-384 or an RSA key of at least 2048 bits;
//   - exactly one common name, which is the id that the charge station presents, byte
//     for byte: never the station key with the org key in front;
//   - an organization that the tenant of the org accepts (AcceptedCertOrgNames; an empty
//     list of a tenant means no check), or one of FallbackOrgNames when the tenant has no
//     list, as the gateway checks it when the station connects.
//
// The certificate gets the subject of the request, rebuilt from its attributes with the
// one common name, and its public key; nothing else of the request: no extension, no
// alternative name, no key usage. It is never a CA. Its key usage is digital signature
// (and key encipherment for an RSA key), its extended key usages TLS client and server
// authentication. It is valid from a few minutes ago for Validity, and never longer
// than the CA that signs it.
//
// The status of a tenant is never looked at: a charge station of a suspended or cancelled
// tenant gets its certificate, so that it keeps connecting.
type TenantLocalChargeStationCertificateProvider struct {
	// Trust keeps the register of the issued certificates.
	Trust store.TrustStore
	// Certs is the certificate table that the gateway looks a certificate up in by its
	// hash, when a proxy in front of it terminates TLS and passes on the hash only.
	Certs store.CertificateStore
	// Tx records a certificate, its event and its entry in Certs in one transaction. It
	// may be nil: they are stored one after the other then.
	Tx store.Transactor
	// Events gets a pki.certificate_issued event for every certificate. It may be nil.
	Events events.Emitter
	// Stations says which org owns the charge station that asks, and which id it
	// presents.
	Stations StationIdentity
	// OrgNames says which organizations the tenant of the org accepts.
	OrgNames CertOrgNames
	// FallbackOrgNames are the organizations that are accepted for a charge station whose
	// tenant has no list of its own: the names that the gateway accepts then. None is
	// accepted when it is empty.
	FallbackOrgNames []string
	// CAs gives the CA of the org, and creates it when the org has none.
	CAs TenantCAs
	// Keys turns the key reference of the CA into its signer.
	Keys pki.KeyResolver
	// Validity is how long a certificate is valid: DefaultTenantLocalValidity when it is
	// zero.
	Validity time.Duration
	// Clock is nil for the real clock.
	Clock clock.PassiveClock
}

func (p *TenantLocalChargeStationCertificateProvider) now() time.Time {
	if p.Clock != nil {
		return p.Clock.Now()
	}
	return time.Now()
}

func (p *TenantLocalChargeStationCertificateProvider) validity() time.Duration {
	if p.Validity > 0 {
		return p.Validity
	}
	return DefaultTenantLocalValidity
}

// ProvideCertificate signs the certificate request of the charge station with the station
// key csId, and returns the certificate with the CAs above it, in PEM: the certificate,
// the CA of the org that signed it and the issuing CA of the platform that signed that
// one. The root is never in it: the charge station is given it in another way.
//
// Nothing is handed out unless the certificate is recorded. The error says why not; it
// never holds the request, a key reference or the text of a certificate.
func (p *TenantLocalChargeStationCertificateProvider) ProvideCertificate(ctx context.Context, typ CertificateType, pemEncodedCSR string, csId string) (string, error) {
	if typ != CertificateTypeCSO {
		return "", fmt.Errorf("tenant_local signs charging station certificates only, not those of type %d: %w", typ, ErrCertificateTypeNotSupported)
	}

	csr, err := parseCSR(pemEncodedCSR)
	if err != nil {
		return "", err
	}

	orgId, err := p.Stations.OrgIdForStation(ctx, csId)
	if err != nil {
		return "", fmt.Errorf("the org of charge station %s: %w", csId, err)
	}
	stationId := p.Stations.StationIdFromKey(csId)
	if err := checkCommonName(csr, stationId); err != nil {
		return "", err
	}
	if err := p.checkOrganization(ctx, orgId, csr); err != nil {
		return "", err
	}

	anchor, err := p.CAs.EnsureTenantIntermediate(ctx, orgId)
	if err != nil {
		return "", fmt.Errorf("the CA of org %s: %w", orgId, err)
	}
	ca, chain, err := caCertificates(anchor)
	if err != nil {
		return "", fmt.Errorf("the CA of org %s: %w", orgId, err)
	}
	if anchor.KeyRef == nil {
		return "", fmt.Errorf("the CA of org %s has no key: %w", orgId, pki.ErrKeyUnusable)
	}
	signer, err := p.Keys.Signer(ctx, *anchor.KeyRef)
	if err != nil {
		return "", fmt.Errorf("the key of the CA of org %s: %w", orgId, err)
	}
	if !pki.SignerMatchesCertificate(signer, ca) {
		return "", fmt.Errorf("%w: the key reference of the CA of org %s does not name the key of its certificate", pki.ErrKeyUnusable, orgId)
	}

	template, err := p.template(csr, stationId, ca)
	if err != nil {
		return "", fmt.Errorf("the certificate of charge station %s: %w", csId, err)
	}
	der, err := x509.CreateCertificate(rand.Reader, template, ca, csr.PublicKey, signer)
	if err != nil {
		return "", fmt.Errorf("sign the certificate of charge station %s: %w", csId, err)
	}
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		return "", fmt.Errorf("the certificate of charge station %s: %w", csId, err)
	}
	leafPem := store.EncodeCertificatePEM(leaf)

	issued := &store.IssuedCertificate{
		OrgId:                   orgId,
		SerialNumber:            pki.SerialHex(leaf),
		IssuerFingerprintSHA256: pki.FingerprintSHA256(ca),
		StationKey:              csId,
		FingerprintSHA256:       pki.FingerprintSHA256(leaf),
		NotBefore:               leaf.NotBefore,
		NotAfter:                leaf.NotAfter,
	}
	if err := p.record(ctx, issued, stationId, leafPem); err != nil {
		return "", fmt.Errorf("record the certificate of charge station %s: %w", csId, err)
	}
	slog.Info("station certificate issued", "org_id", orgId, "station_key", csId,
		"serial_number", issued.SerialNumber, "issuer_fingerprint_sha256", issued.IssuerFingerprintSHA256,
		"ca_generation", anchor.Generation, "not_after", issued.NotAfter)

	var out strings.Builder
	out.WriteString(leafPem)
	out.WriteString(store.EncodeCertificatePEM(ca))
	for _, cert := range chain {
		out.WriteString(store.EncodeCertificatePEM(cert))
	}
	return out.String(), nil
}

// parseCSR reads the certificate request: exactly one PEM block of the type CERTIFICATE
// REQUEST with nothing but white space after it, whose signature verifies with its own
// key, which must be one that is allowed (ErrUnsupportedCSRKey).
func parseCSR(pemEncodedCSR string) (*x509.CertificateRequest, error) {
	block, rest := pem.Decode([]byte(pemEncodedCSR))
	switch {
	case block == nil:
		return nil, fmt.Errorf("%w: no PEM block", ErrInvalidCSR)
	case block.Type != "CERTIFICATE REQUEST":
		return nil, fmt.Errorf("%w: a PEM block of the type %q", ErrInvalidCSR, block.Type)
	case len(block.Headers) != 0:
		return nil, fmt.Errorf("%w: a PEM block with headers", ErrInvalidCSR)
	case len(bytes.TrimSpace(rest)) != 0:
		return nil, fmt.Errorf("%w: more than one PEM block, or text after it", ErrInvalidCSR)
	}
	csr, err := x509.ParseCertificateRequest(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidCSR, err)
	}
	if err := checkCSRKey(csr.PublicKey); err != nil {
		return nil, err
	}
	if err := csr.CheckSignature(); err != nil {
		return nil, fmt.Errorf("%w: the signature does not verify: %v", ErrInvalidCSR, err)
	}
	return csr, nil
}

// checkCSRKey refuses a key that is not ECDSA on P-256 or P-384, or RSA of at least
// minRSAKeyBits.
func checkCSRKey(public any) error {
	switch key := public.(type) {
	case *ecdsa.PublicKey:
		if key.Curve == elliptic.P256() || key.Curve == elliptic.P384() {
			return nil
		}
		return fmt.Errorf("%w: an ECDSA key on %s", ErrUnsupportedCSRKey, key.Curve.Params().Name)
	case *rsa.PublicKey:
		if key.N.BitLen() >= minRSAKeyBits {
			return nil
		}
		return fmt.Errorf("%w: an RSA key of %d bits", ErrUnsupportedCSRKey, key.N.BitLen())
	default:
		return fmt.Errorf("%w: a key of the type %T", ErrUnsupportedCSRKey, public)
	}
}

// checkCommonName checks that the subject of the request has exactly one common name, and
// that it is the id that the charge station presents.
func checkCommonName(csr *x509.CertificateRequest, stationId string) error {
	commonNames := 0
	for _, attribute := range csr.Subject.Names {
		if attribute.Type.Equal(oidCommonName) {
			commonNames++
		}
	}
	if commonNames != 1 {
		return fmt.Errorf("%w: the request has %d common names", ErrCommonNameMismatch, commonNames)
	}
	if csr.Subject.CommonName != stationId {
		return fmt.Errorf("%w: the request names %q, the charge station is %q", ErrCommonNameMismatch, csr.Subject.CommonName, stationId)
	}
	return nil
}

// checkOrganization checks the organization of the request against the names that the
// tenant of the org accepts, as the gateway checks the certificate when the charge station
// connects: an empty list of the tenant means no check, and without a list of the tenant
// the names of FallbackOrgNames apply.
func (p *TenantLocalChargeStationCertificateProvider) checkOrganization(ctx context.Context, orgId string, csr *x509.CertificateRequest) error {
	accepted := p.FallbackOrgNames
	if p.OrgNames != nil {
		names, known, err := p.OrgNames.AcceptedCertOrgNames(ctx, orgId)
		if err != nil {
			return fmt.Errorf("the accepted organization names of org %s: %w", orgId, err)
		}
		if known {
			if len(names) == 0 {
				return nil
			}
			accepted = names
		}
	}
	for _, organization := range csr.Subject.Organization {
		if slices.Contains(accepted, organization) {
			return nil
		}
	}
	return fmt.Errorf("%w: the request names %q", ErrOrganizationRejected, csr.Subject.Organization)
}

// caCertificates returns the certificate of the CA of the anchor and the certificates
// above it that a charge station is given with its certificate: those of the chain of
// the anchor (the issuing CA), without a root.
func caCertificates(anchor *store.TrustAnchor) (*x509.Certificate, []*x509.Certificate, error) {
	ca, err := pki.ParseCertificatePEM(anchor.CertificatePem)
	if err != nil {
		return nil, nil, err
	}
	if anchor.ChainPem == "" {
		return ca, nil, nil
	}
	chain, err := pki.ParseCertificateChainPEM(anchor.ChainPem)
	if err != nil {
		return nil, nil, err
	}
	above := make([]*x509.Certificate, 0, len(chain))
	for _, cert := range chain {
		if bytes.Equal(cert.RawSubject, cert.RawIssuer) && cert.CheckSignatureFrom(cert) == nil {
			// a root: the charge station is never given one in a chain
			continue
		}
		above = append(above, cert)
	}
	return ca, above, nil
}

// template returns the certificate that is signed for the request: its subject, with the
// common name that was checked, and nothing else of the request but its key.
func (p *TenantLocalChargeStationCertificateProvider) template(csr *x509.CertificateRequest, stationId string, ca *x509.Certificate) (*x509.Certificate, error) {
	serial, err := pki.NewSerialNumber()
	if err != nil {
		return nil, err
	}
	now := p.now()
	notBefore := now.Add(-leafBackdate)
	if notBefore.Before(ca.NotBefore) {
		notBefore = ca.NotBefore
	}
	notAfter := now.Add(p.validity())
	if notAfter.After(ca.NotAfter) {
		notAfter = ca.NotAfter
	}
	// a certificate says its validity in seconds
	notBefore, notAfter = notBefore.UTC().Truncate(time.Second), notAfter.UTC().Truncate(time.Second)
	if !notAfter.After(now) {
		return nil, fmt.Errorf("the CA ends at %s: %w", ca.NotAfter.UTC().Format(time.RFC3339), store.ErrInvalidState)
	}

	keyUsage := x509.KeyUsageDigitalSignature
	if _, ok := csr.PublicKey.(*rsa.PublicKey); ok {
		keyUsage |= x509.KeyUsageKeyEncipherment
	}
	subject := csr.Subject
	return &x509.Certificate{
		SerialNumber: serial,
		// the attributes of the subject that pkix.Name knows, with the one common name;
		// no attribute that it does not know
		Subject: pkix.Name{
			Country:            subject.Country,
			Organization:       subject.Organization,
			OrganizationalUnit: subject.OrganizationalUnit,
			Locality:           subject.Locality,
			Province:           subject.Province,
			StreetAddress:      subject.StreetAddress,
			PostalCode:         subject.PostalCode,
			SerialNumber:       subject.SerialNumber,
			CommonName:         stationId,
		},
		NotBefore:             notBefore,
		NotAfter:              notAfter,
		BasicConstraintsValid: true,
		IsCA:                  false,
		KeyUsage:              keyUsage,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth, x509.ExtKeyUsageServerAuth},
	}, nil
}

// record stores the certificate in the register of the issued certificates, with its
// event, and in the certificate table. With a transactor all of it is stored or none:
// the event first, because the outbox is part of a transaction in every storage engine
// and the trust store is not in all of them.
func (p *TenantLocalChargeStationCertificateProvider) record(ctx context.Context, issued *store.IssuedCertificate, stationId, leafPem string) error {
	save := func(ctx context.Context) error {
		if p.Events != nil {
			if err := p.Events.Emit(ctx, events.Event{
				Type:         events.TypePkiCertificateIssued,
				OrgId:        issued.OrgId,
				StationKey:   issued.StationKey,
				ResourceType: events.ResourceStationCertificate,
				ResourceId:   issued.SerialNumber,
				Data: events.PkiCertificateIssuedData{
					OrgId:                   issued.OrgId,
					StationKey:              issued.StationKey,
					StationId:               stationId,
					SerialNumber:            issued.SerialNumber,
					IssuerFingerprintSHA256: issued.IssuerFingerprintSHA256,
					FingerprintSHA256:       issued.FingerprintSHA256,
					NotBefore:               issued.NotBefore.UTC(),
					NotAfter:                issued.NotAfter.UTC(),
				},
			}); err != nil {
				return err
			}
		}
		if err := p.Trust.RecordIssuedCertificate(ctx, issued); err != nil {
			return err
		}
		if p.Certs != nil {
			return p.Certs.SetCertificate(ctx, issued.OrgId, leafPem)
		}
		return nil
	}
	if p.Tx == nil {
		return save(ctx)
	}
	return p.Tx.RunInTx(ctx, save)
}
