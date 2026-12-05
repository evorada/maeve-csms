// SPDX-License-Identifier: Apache-2.0

package pki

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"fmt"
	"math/big"
	"strconv"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"golang.org/x/exp/slog"
	"k8s.io/utils/clock"

	"github.com/thoughtworks/maeve-csms/manager/events"
	"github.com/thoughtworks/maeve-csms/manager/jobs"
	"github.com/thoughtworks/maeve-csms/manager/store"
)

// The CA of a tenant is an intermediate that the active platform issuing CA signed, with
// a key of its own in the key manager. A tenant has one that signs the new certificates
// of its charge stations (the signing intermediate), and keeps the older ones as trust
// anchors until they expire: each is a generation, 1, 2, ... of the org.

var (
	// ErrNoIssuingCA says that no platform issuing CA is active: the CA of a tenant
	// cannot be created or renewed until one is imported and activated.
	ErrNoIssuingCA = errors.New("no active platform issuing CA")
	// ErrIssuingCAExpiring says that the certificate of the active platform issuing CA
	// ends too soon: the CA of a tenant that it signed now would end before a
	// certificate that this CA signs for a charge station. The platform needs a new
	// issuing CA.
	ErrIssuingCAExpiring = errors.New("the active platform issuing CA expires too soon")
	// ErrCAValidityTooShort says that the CAs of the tenants are configured to be valid
	// for no longer than the certificates that they sign for the charge stations
	// (CAConfig.IntermediateValidity, CAConfig.LeafValidity): no CA can be created
	// until the configuration is changed.
	ErrCAValidityTooShort = errors.New("the validity of a tenant CA is not longer than the validity of the certificates that it signs")
)

// Why an org got a new signing intermediate, as the log and the event say it. Rotate
// takes any short text.
const (
	// RotationCreated is the first intermediate of an org.
	RotationCreated = "created"
	// RotationExpiring replaces an intermediate that expires soon, or has expired.
	RotationExpiring = "expiring"
	// RotationIssuingCAChanged replaces an intermediate that an issuing CA signed that
	// is not the active one any more.
	RotationIssuingCAChanged = "issuing_ca_changed"
	// RotationRevoked replaces an intermediate that was revoked.
	RotationRevoked = "revoked"
	// RotationManual is a rotation that an operator asked for without saying why.
	RotationManual = "manual"
)

const (
	// DefaultLeafValidity is how long the certificate of a charge station is taken to be
	// valid when CAConfig.LeafValidity is not set: a year.
	DefaultLeafValidity = 8760 * time.Hour
	// DefaultMaxRotationsPerRun is how many tenant CAs a run of RotateDue, and a
	// revocation of an issuing CA, creates at most when CAConfig.MaxRotationsPerRun is
	// not set. What is left is done by the next run.
	DefaultMaxRotationsPerRun = 500

	// RotateJobName is the job that renews the CAs of the tenants.
	RotateJobName = "pki-rotate"
	// RotateJobInterval is the pause between two runs of the job. It is short for a job
	// that has something to do on few days of a year: a job first runs one interval
	// after its instance started, and a daily one would not run at all where the
	// instances are replaced more often than that. A run that finds nothing to renew
	// reads one row for each tenant CA.
	RotateJobInterval = time.Hour

	// caBackdate is how far before the time of its creation the validity of the
	// certificate of a tenant CA starts, for the clocks that are behind.
	caBackdate = 5 * time.Minute
	// serialNumberBits is the length of the random serial number of a certificate: 159
	// bits are a positive number of 20 octets at most.
	serialNumberBits = 159
	// maxRotationReasonLength is the most characters of the reason of a rotation.
	maxRotationReasonLength = 255
)

// allSigningIntermediates is a time after the end of every certificate: the signing
// intermediates that end before it are all of them.
var allSigningIntermediates = time.Date(10000, time.January, 1, 0, 0, 0, 0, time.UTC)

// CAConfig is how the CAs of the tenants are created.
type CAConfig struct {
	// TenantKeyPrefix is what the names of the keys of the tenant CAs start with.
	TenantKeyPrefix string
	// IntermediateValidity is how long the certificate of a tenant CA is valid. It ends
	// with the certificate of the issuing CA that signs it at the latest.
	IntermediateValidity time.Duration
	// RotateBefore is how long before the end of its certificate a tenant CA gets its
	// next one.
	RotateBefore time.Duration
	// LeafValidity is the longest validity of a certificate that a tenant CA signs for
	// a charge station: a tenant CA is not created when its certificate would not
	// outlive a certificate that it signs on its first day. DefaultLeafValidity when it
	// is zero.
	LeafValidity time.Duration
	// CAOrganization is the organization (O) in the subject of the tenant CAs. The
	// subject has none when it is empty.
	CAOrganization string
	// DefaultOrgId is the org that needs no tenant record to get a CA: the org of a
	// manager that runs for one tenant. Empty when every org must be a tenant.
	DefaultOrgId string
	// MaxRotationsPerRun bounds the tenant CAs that one run of RotateDue, and one
	// revocation of an issuing CA, creates. DefaultMaxRotationsPerRun when it is zero.
	MaxRotationsPerRun int
}

func (c CAConfig) leafValidity() time.Duration {
	if c.LeafValidity > 0 {
		return c.LeafValidity
	}
	return DefaultLeafValidity
}

func (c CAConfig) maxRotationsPerRun() int {
	if c.MaxRotationsPerRun > 0 {
		return c.MaxRotationsPerRun
	}
	return DefaultMaxRotationsPerRun
}

// TenantSource says which orgs are tenants (store.TenantStore).
type TenantSource interface {
	// GetTenant returns nil, nil for an org that is no tenant.
	GetTenant(ctx context.Context, orgId string) (*store.Tenant, error)
}

// TenantCAProvisioner creates, renews and revokes the CAs of the tenants. The state of a
// tenant is not looked at: a suspended tenant keeps its CA and gets the next one like
// every other, so that its charge stations keep working.
//
// Everything that changes the CA of an org runs under the lock of that org
// (store.TrustStore.WithTenantCALock) and reads the state again once it holds the lock:
// of the callers of an org, on every instance of the manager, one creates a generation
// and the others find it.
type TenantCAProvisioner struct {
	Trust   store.TrustStore
	Tenants TenantSource
	Keys    KeyManager
	// Tx runs the storing of a new intermediate and its event as one transaction. It
	// may be nil: the two are then stored one after the other.
	Tx store.Transactor
	// Events gets a pki.intermediate_rotated event for every new signing intermediate.
	// It may be nil.
	Events events.Emitter
	// Clock is nil for the real clock.
	Clock  clock.PassiveClock
	Config CAConfig
}

func (p *TenantCAProvisioner) now() time.Time {
	if p.Clock != nil {
		return p.Clock.Now()
	}
	return time.Now()
}

// canonicalOrg returns the org id in the form in which the stores keep it.
func canonicalOrg(orgId string) (string, error) {
	id, err := uuid.Parse(orgId)
	if err != nil {
		return "", fmt.Errorf("org id %q is not a UUID", orgId)
	}
	return id.String(), nil
}

// SignerMatchesCertificate reports whether the key of the signer is the key of the
// certificate: whoever signs in the name of a CA checks it first, because a key reference
// that names another key would make certificates that nobody can verify.
func SignerMatchesCertificate(signer crypto.Signer, cert *x509.Certificate) bool {
	public, ok := signer.Public().(interface{ Equal(crypto.PublicKey) bool })
	return ok && public.Equal(cert.PublicKey)
}

// EnsureTenantIntermediate returns the signing intermediate of the org, and creates it
// when the org has none: the first generation, or the next one after a revocation or
// when the certificate of the signing one has ended. It is safe to call from several
// instances at once, and again after a failure: one generation is created.
//
// The errors: ErrNoIssuingCA when the platform has no active issuing CA,
// ErrIssuingCAExpiring when that CA ends too soon, ErrCAValidityTooShort when the
// configured validity of a tenant CA leaves no room for a certificate of a charge
// station, an error wrapping store.ErrNotFound when the org is not a tenant, and what
// the key manager refuses (ErrKeyBackendUnavailable and the others of this package).
// Nothing is stored then.
func (p *TenantCAProvisioner) EnsureTenantIntermediate(ctx context.Context, orgId string) (*store.TrustAnchor, error) {
	orgId, err := canonicalOrg(orgId)
	if err != nil {
		return nil, fmt.Errorf("tenant CA: %w", err)
	}
	anchor, _, err := p.ensure(ctx, orgId)
	return anchor, err
}

// ensure is EnsureTenantIntermediate for a canonical org id; created says whether it
// made a new generation.
func (p *TenantCAProvisioner) ensure(ctx context.Context, orgId string) (anchor *store.TrustAnchor, created bool, err error) {
	// most callers find the intermediate: no lock for them
	current, err := p.Trust.GetSigningIntermediate(ctx, orgId)
	if err != nil {
		return nil, false, fmt.Errorf("tenant CA of org %s: %w", orgId, err)
	}
	if current != nil && !ExpiredAt(current, p.now()) {
		return current, false, nil
	}

	err = p.Trust.WithTenantCALock(ctx, orgId, func(ctx context.Context) error {
		anchor, created, err = p.ensureLocked(ctx, orgId)
		return err
	})
	if err != nil {
		return nil, false, fmt.Errorf("tenant CA of org %s: %w", orgId, err)
	}
	return anchor, created, nil
}

// ensureLocked returns the signing intermediate of the org and creates it when there is
// none that is still valid. The caller holds the lock of the org.
func (p *TenantCAProvisioner) ensureLocked(ctx context.Context, orgId string) (*store.TrustAnchor, bool, error) {
	current, err := p.Trust.GetSigningIntermediate(ctx, orgId)
	if err != nil {
		return nil, false, err
	}
	reason := ""
	switch {
	case current == nil:
		// RotationCreated or RotationRevoked: newGeneration knows which
	case ExpiredAt(current, p.now()):
		reason = RotationExpiring
	default:
		// another caller created it in the meantime
		return current, false, nil
	}
	anchor, err := p.newGeneration(ctx, orgId, reason)
	if err != nil {
		return nil, false, err
	}
	return anchor, true, nil
}

// Rotate gives the org the next generation of its CA and makes it the signing one. The
// intermediate that was signing stays a trust anchor until it expires, so the
// certificates that it signed keep working. reason says why, in the log and in the
// event; RotationManual when it is empty.
//
// A rotation replaces the signing intermediate that it finds when it is called: when
// another caller replaced that one in the meantime, the intermediate of that caller is
// returned and no second generation is created. The errors are those of
// EnsureTenantIntermediate.
func (p *TenantCAProvisioner) Rotate(ctx context.Context, orgId, reason string) (*store.TrustAnchor, error) {
	orgId, err := canonicalOrg(orgId)
	if err != nil {
		return nil, fmt.Errorf("rotate tenant CA: %w", err)
	}
	if reason == "" {
		reason = RotationManual
	}
	if !utf8.ValidString(reason) || utf8.RuneCountInString(reason) > maxRotationReasonLength {
		return nil, fmt.Errorf("rotate tenant CA of org %s: the reason must be a text of %d characters at most", orgId, maxRotationReasonLength)
	}
	seen, err := p.Trust.GetSigningIntermediate(ctx, orgId)
	if err != nil {
		return nil, fmt.Errorf("rotate tenant CA of org %s: %w", orgId, err)
	}
	anchor, _, err := p.replace(ctx, orgId, seen, reason)
	if err != nil {
		return nil, fmt.Errorf("rotate tenant CA of org %s: %w", orgId, err)
	}
	return anchor, nil
}

// replace creates the next generation of the CA of the org in place of the signing
// intermediate that the caller saw (nil for none), unless the org has another signing
// intermediate by the time the lock is held: that one is returned then, and created is
// false.
func (p *TenantCAProvisioner) replace(ctx context.Context, orgId string, seen *store.TrustAnchor, reason string) (anchor *store.TrustAnchor, created bool, err error) {
	err = p.Trust.WithTenantCALock(ctx, orgId, func(ctx context.Context) error {
		current, err := p.Trust.GetSigningIntermediate(ctx, orgId)
		if err != nil {
			return err
		}
		if current != nil && (seen == nil || current.Id != seen.Id) {
			anchor = current
			return nil
		}
		anchor, err = p.newGeneration(ctx, orgId, reason)
		created = err == nil
		return err
	})
	return anchor, created, err
}

// tenantName returns what names the org in the subject of its CA: the slug of the
// tenant. The org of a manager that runs for one tenant (Config.DefaultOrgId) needs no
// tenant record and has no name then; every other org that is not a tenant is an error
// wrapping store.ErrNotFound.
func (p *TenantCAProvisioner) tenantName(ctx context.Context, orgId string) (string, error) {
	tenant, err := p.Tenants.GetTenant(ctx, orgId)
	if err != nil {
		return "", fmt.Errorf("tenant %s: %w", orgId, err)
	}
	if tenant != nil {
		return tenant.Slug, nil
	}
	if p.Config.DefaultOrgId != "" {
		if defaultOrgId, err := canonicalOrg(p.Config.DefaultOrgId); err == nil && defaultOrgId == orgId {
			return "", nil
		}
	}
	return "", fmt.Errorf("org %s is not a tenant: %w", orgId, store.ErrNotFound)
}

// caValidity returns the validity of the certificate of a tenant CA that the issuing CA
// signs now: it ends after IntermediateValidity, and with the certificate of the issuing
// CA at the latest.
func (p *TenantCAProvisioner) caValidity(now time.Time, issuing *x509.Certificate) (notBefore, notAfter time.Time) {
	notBefore = now.Add(-caBackdate)
	if notBefore.Before(issuing.NotBefore) {
		notBefore = issuing.NotBefore
	}
	notAfter = now.Add(p.Config.IntermediateValidity)
	if notAfter.After(issuing.NotAfter) {
		notAfter = issuing.NotAfter
	}
	// a certificate says its validity in seconds
	return notBefore.UTC().Truncate(time.Second), notAfter.UTC().Truncate(time.Second)
}

// keyName returns the name of the key of a generation of the CA of an org: every
// generation has a key of its own, and a name is never the name of another one.
func (p *TenantCAProvisioner) keyName(orgId string, generation int) string {
	return p.Config.TenantKeyPrefix + store.OrgPathLabel(orgId) + "-g" + strconv.Itoa(generation)
}

// NewSerialNumber returns the serial number of a new certificate: a random positive
// number of 159 bits at most, which fits the 20 bytes that a serial number may have.
func NewSerialNumber() (*big.Int, error) {
	limit := new(big.Int).Lsh(big.NewInt(1), serialNumberBits)
	for {
		serial, err := rand.Int(rand.Reader, limit)
		if err != nil {
			return nil, fmt.Errorf("serial number: %w", err)
		}
		if serial.Sign() > 0 {
			return serial, nil
		}
	}
}

// newGeneration creates the next generation of the CA of the org under the active
// issuing CA and makes it the signing one. The caller holds the lock of the org. reason
// may be empty: it is RotationCreated for the first generation and RotationRevoked for
// one that follows others then.
//
// It is safe to run again after a failure. Until the intermediate is stored the org has
// no intermediate of the new generation, so the next attempt takes the same generation
// and with it the same name of the key, and the key manager returns the key that exists.
// The intermediate is stored and made the signing one in one step
// (store.TrustStore.AddSigningIntermediate): there is nothing in between to repair.
func (p *TenantCAProvisioner) newGeneration(ctx context.Context, orgId, reason string) (*store.TrustAnchor, error) {
	now := p.now()
	issuing, err := p.Trust.GetActivePlatformIssuingCA(ctx)
	if err != nil {
		return nil, fmt.Errorf("the active issuing CA: %w", err)
	}
	if issuing == nil {
		return nil, ErrNoIssuingCA
	}
	issuingCert, err := ParseCertificatePEM(issuing.CertificatePem)
	if err != nil {
		return nil, fmt.Errorf("the certificate of issuing CA %s: %w", issuing.Id, err)
	}
	// before a key is created
	leafValidity := p.Config.leafValidity()
	if p.Config.IntermediateValidity <= leafValidity {
		return nil, fmt.Errorf("%w: a tenant CA is valid for %s and a certificate that it signs for %s",
			ErrCAValidityTooShort, p.Config.IntermediateValidity, leafValidity)
	}
	notBefore, notAfter := p.caValidity(now, issuingCert)
	if !notAfter.After(now.Add(leafValidity)) {
		return nil, fmt.Errorf("%w: issuing CA %s ends at %s, before a certificate that a tenant CA signs now for %s",
			ErrIssuingCAExpiring, issuing.Id, issuingCert.NotAfter.UTC().Format(time.RFC3339), leafValidity)
	}
	name, err := p.tenantName(ctx, orgId)
	if err != nil {
		return nil, err
	}

	anchors, err := p.Trust.ListTrustAnchors(ctx, orgId)
	if err != nil {
		return nil, err
	}
	// the revoked ones count: a generation is never taken twice
	generation := 1
	for _, anchor := range anchors {
		if anchor.Kind == store.TrustAnchorPlatformIntermediate && anchor.Generation >= generation {
			generation = anchor.Generation + 1
		}
	}
	if reason == "" {
		reason = RotationCreated
		if generation > 1 {
			reason = RotationRevoked
		}
	}

	keyName := p.keyName(orgId, generation)
	if err := ValidateKeyName(keyName); err != nil {
		return nil, fmt.Errorf("the name of the key of generation %d, which starts with the tenant key prefix: %w", generation, err)
	}
	keyRef, err := p.Keys.CreateSigningKey(ctx, keyName)
	if err != nil {
		return nil, fmt.Errorf("the key of generation %d: %w", generation, err)
	}
	signer, err := p.Keys.Signer(ctx, keyRef)
	if err != nil {
		return nil, fmt.Errorf("the key of generation %d: %w", generation, err)
	}
	issuingSigner, err := p.Keys.Signer(ctx, issuing.KeyRef)
	if err != nil {
		return nil, fmt.Errorf("the key of issuing CA %s: %w", issuing.Id, err)
	}
	if !SignerMatchesCertificate(issuingSigner, issuingCert) {
		return nil, fmt.Errorf("%w: the key reference of issuing CA %s does not name the key of its certificate", ErrKeyUnusable, issuing.Id)
	}

	serial, err := NewSerialNumber()
	if err != nil {
		return nil, err
	}
	subject := pkix.Name{
		CommonName:         "Station CA G" + strconv.Itoa(generation),
		OrganizationalUnit: []string{orgId},
	}
	if name != "" {
		subject.CommonName = "Station CA " + name + " G" + strconv.Itoa(generation)
	}
	if p.Config.CAOrganization != "" {
		subject.Organization = []string{p.Config.CAOrganization}
	}
	der, err := x509.CreateCertificate(rand.Reader, &x509.Certificate{
		SerialNumber:          serial,
		Subject:               subject,
		NotBefore:             notBefore,
		NotAfter:              notAfter,
		BasicConstraintsValid: true,
		IsCA:                  true,
		// it signs the certificates of charge stations, and no CA
		MaxPathLen:     0,
		MaxPathLenZero: true,
		KeyUsage:       x509.KeyUsageCertSign | x509.KeyUsageCRLSign | x509.KeyUsageDigitalSignature,
		ExtKeyUsage:    []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth, x509.ExtKeyUsageServerAuth},
	}, issuingCert, signer.Public(), issuingSigner)
	if err != nil {
		return nil, fmt.Errorf("sign the certificate of generation %d: %w", generation, err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		return nil, fmt.Errorf("the certificate of generation %d: %w", generation, err)
	}

	id, err := uuid.NewV7()
	if err != nil {
		return nil, fmt.Errorf("the id of generation %d: %w", generation, err)
	}
	anchor := &store.TrustAnchor{
		Id:             id.String(),
		OrgId:          orgId,
		Kind:           store.TrustAnchorPlatformIntermediate,
		Label:          "G" + strconv.Itoa(generation),
		CertificatePem: store.EncodeCertificatePEM(cert),
		KeyRef:         &keyRef,
		IssuingCAId:    &issuing.Id,
		ChainPem:       issuing.CertificatePem,
		Generation:     generation,
	}
	if err := p.addSigningIntermediate(ctx, anchor, cert, reason); err != nil {
		return nil, fmt.Errorf("store generation %d: %w", generation, err)
	}
	slog.Info("tenant CA: the org has a new signing intermediate",
		"org_id", orgId, "generation", generation, "fingerprint_sha256", anchor.FingerprintSHA256,
		"issuing_ca_fingerprint_sha256", issuing.FingerprintSHA256, "not_after", anchor.NotAfter, "reason", reason)
	return anchor, nil
}

// addSigningIntermediate stores a new intermediate as the signing one of its org, with
// its event. With a transactor both are stored or none: the event first, because the
// outbox is part of a transaction in every storage engine and the trust store is not in
// all of them. Without one the intermediate is stored first: an event that fails then
// leaves the org with its new intermediate, and the caller with an error.
func (p *TenantCAProvisioner) addSigningIntermediate(ctx context.Context, anchor *store.TrustAnchor, cert *x509.Certificate, reason string) error {
	if p.Events == nil {
		return p.Trust.AddSigningIntermediate(ctx, anchor)
	}
	event := events.Event{
		Type:         events.TypePkiIntermediateRotated,
		OrgId:        anchor.OrgId,
		ResourceType: events.ResourceTrustAnchor,
		ResourceId:   anchor.Id,
		Data: events.PkiIntermediateRotatedData{
			OrgId:             anchor.OrgId,
			AnchorId:          anchor.Id,
			Generation:        anchor.Generation,
			FingerprintSHA256: FingerprintSHA256(cert),
			NotAfter:          cert.NotAfter.UTC(),
			Reason:            reason,
		},
	}
	if p.Tx == nil {
		if err := p.Trust.AddSigningIntermediate(ctx, anchor); err != nil {
			return err
		}
		return p.Events.Emit(ctx, event)
	}
	return p.Tx.RunInTx(ctx, func(ctx context.Context) error {
		if err := p.Events.Emit(ctx, event); err != nil {
			return err
		}
		return p.Trust.AddSigningIntermediate(ctx, anchor)
	})
}

// IntermediateRevocation is what RevokeIntermediate did.
type IntermediateRevocation struct {
	// Revoked is false when the intermediate was revoked before.
	Revoked bool
	// Replacement is the signing intermediate that was created because the org had none
	// left; nil when the org kept its signing intermediate.
	Replacement *store.TrustAnchor
}

// RevokeIntermediate revokes an intermediate of the CA of an org: it is no trust anchor
// any more, so the certificates that it signed are refused. When the org is left without
// a signing intermediate, the next generation is created.
//
// The revocation is recorded first. When the next generation cannot be created then
// (ErrNoIssuingCA, for one), the error says so and Revoked is true: the rotation job
// creates it later. An error wrapping store.ErrNotFound when the org has no such anchor,
// store.ErrInvalidState for an anchor that the org uploaded: the org deletes that one.
func (p *TenantCAProvisioner) RevokeIntermediate(ctx context.Context, orgId, anchorId, reason string) (IntermediateRevocation, error) {
	var result IntermediateRevocation
	orgId, err := canonicalOrg(orgId)
	if err != nil {
		return result, fmt.Errorf("revoke tenant CA: %w", err)
	}
	what := fmt.Sprintf("revoke intermediate %s of org %s", anchorId, orgId)
	anchor, err := p.Trust.GetTrustAnchor(ctx, orgId, anchorId)
	if err != nil {
		return result, fmt.Errorf("%s: %w", what, err)
	}
	if anchor == nil {
		return result, fmt.Errorf("%s: %w", what, store.ErrNotFound)
	}
	if anchor.Kind != store.TrustAnchorPlatformIntermediate {
		return result, fmt.Errorf("%s: the anchor was uploaded by the org: %w", what, store.ErrInvalidState)
	}

	err = p.Trust.WithTenantCALock(ctx, orgId, func(ctx context.Context) error {
		revoked, err := p.Trust.RevokeTrustAnchor(ctx, orgId, anchor.Id, reason, p.now())
		if err != nil {
			return err
		}
		result.Revoked = revoked
		if revoked {
			slog.Info("tenant CA: an intermediate is revoked", "org_id", orgId, "anchor_id", anchor.Id,
				"generation", anchor.Generation, "fingerprint_sha256", anchor.FingerprintSHA256, "reason", reason)
		}
		replacement, created, err := p.ensureLocked(ctx, orgId)
		if err != nil {
			if result.Revoked {
				return fmt.Errorf("the intermediate is revoked, the next generation is not created yet: %w", err)
			}
			return fmt.Errorf("the next generation is not created yet: %w", err)
		}
		if created {
			result.Replacement = replacement
		}
		return nil
	})
	if err != nil {
		return result, fmt.Errorf("%s: %w", what, err)
	}
	return result, nil
}

// IssuingCAImpact is what a revocation of an issuing CA would touch.
type IssuingCAImpact struct {
	// Intermediates counts the intermediates that the CA signed and that are not
	// revoked, Orgs the orgs that have at least one of them, and SigningOrgs the orgs
	// whose signing intermediate is one of them.
	Intermediates int
	Orgs          int
	SigningOrgs   int
}

// ImpactOfIssuingCA counts what RevokeIssuingCA would revoke for the issuing CA. It
// changes nothing. An error wrapping store.ErrNotFound when there is no such issuing CA.
func (p *TenantCAProvisioner) ImpactOfIssuingCA(ctx context.Context, issuingCAId string) (IssuingCAImpact, error) {
	var impact IssuingCAImpact
	ca, err := p.Trust.GetPlatformIssuingCA(ctx, issuingCAId)
	if err != nil {
		return impact, fmt.Errorf("issuing CA %s: %w", issuingCAId, err)
	}
	if ca == nil {
		return impact, fmt.Errorf("issuing CA %s: %w", issuingCAId, store.ErrNotFound)
	}
	orgs := map[string]struct{}{}
	err = p.eachIntermediateOf(ctx, ca.Id, func(anchor *store.TrustAnchor) error {
		if anchor.RevokedAt != nil {
			return nil
		}
		impact.Intermediates++
		orgs[anchor.OrgId] = struct{}{}
		if anchor.Signing {
			impact.SigningOrgs++
		}
		return nil
	})
	impact.Orgs = len(orgs)
	if err != nil {
		return impact, fmt.Errorf("issuing CA %s: %w", ca.Id, err)
	}
	return impact, nil
}

// eachIntermediateOf calls fn for every intermediate that the issuing CA signed, of every
// org, also the revoked ones.
func (p *TenantCAProvisioner) eachIntermediateOf(ctx context.Context, issuingCAId string, fn func(anchor *store.TrustAnchor) error) error {
	cursor := ""
	for {
		anchors, next, err := p.Trust.ListTrustAnchorsByIssuingCA(ctx, issuingCAId, store.PageRequest{Limit: store.MaxPageLimit, Cursor: cursor})
		if err != nil {
			return err
		}
		for _, anchor := range anchors {
			if err := fn(anchor); err != nil {
				return err
			}
		}
		if next == "" {
			return nil
		}
		cursor = next
	}
}

// IssuingCARevocation is what RevokeIssuingCA did.
type IssuingCARevocation struct {
	// Revoked is false when the issuing CA was revoked before.
	Revoked bool
	// IntermediatesRevoked counts the intermediates that were revoked now, and Orgs the
	// orgs that have an intermediate that the CA signed.
	IntermediatesRevoked int
	Orgs                 int
	// Reprovisioned counts the orgs that got a new signing intermediate under the
	// active issuing CA, and Pending the orgs that have none yet: the rotation job
	// creates theirs.
	Reprovisioned int
	Pending       int
}

// RevokeIssuingCA revokes a platform issuing CA and every intermediate that it signed,
// and gives the orgs that are left without a signing intermediate a new one under the
// active issuing CA.
//
// The revocations are recorded first, all of them. Then the orgs get their new
// intermediates one by one; an org for which that fails is logged and counted in Pending,
// and so are the orgs beyond Config.MaxRotationsPerRun: the rotation job (RotateDue)
// creates theirs. When no issuing CA is active after the revocation the error is
// ErrNoIssuingCA, and every org that needs a new intermediate is pending: the platform
// imports and activates an issuing CA, and the job does the rest.
//
// It is safe to run again: what is revoked stays as it is, and the rest is done. An error
// wrapping store.ErrNotFound when there is no such issuing CA.
func (p *TenantCAProvisioner) RevokeIssuingCA(ctx context.Context, issuingCAId string) (IssuingCARevocation, error) {
	var result IssuingCARevocation
	what := "revoke issuing CA " + issuingCAId
	ca, err := p.Trust.GetPlatformIssuingCA(ctx, issuingCAId)
	if err != nil {
		return result, fmt.Errorf("%s: %w", what, err)
	}
	if ca == nil {
		return result, fmt.Errorf("%s: %w", what, store.ErrNotFound)
	}
	now := p.now()
	if result.Revoked, err = p.Trust.RevokePlatformIssuingCA(ctx, ca.Id, now); err != nil {
		return result, fmt.Errorf("%s: %w", what, err)
	}
	if result.Revoked {
		slog.Warn("station PKI: a platform issuing CA is revoked", "issuing_ca_id", ca.Id, "fingerprint_sha256", ca.FingerprintSHA256)
	}

	// No intermediate is added under a revoked issuing CA, so the list is complete. The
	// lock of the org is not needed to revoke: a revocation is one step, and whoever
	// creates the next generation of the org reads the state under the lock.
	var orgIds []string
	seen := map[string]struct{}{}
	err = p.eachIntermediateOf(ctx, ca.Id, func(anchor *store.TrustAnchor) error {
		if _, found := seen[anchor.OrgId]; !found {
			seen[anchor.OrgId] = struct{}{}
			orgIds = append(orgIds, anchor.OrgId)
		}
		if anchor.RevokedAt != nil {
			return nil
		}
		revoked, err := p.Trust.RevokeTrustAnchor(ctx, anchor.OrgId, anchor.Id, "issuing CA revoked", now)
		if err != nil {
			return fmt.Errorf("intermediate %s of org %s: %w", anchor.Id, anchor.OrgId, err)
		}
		if revoked {
			result.IntermediatesRevoked++
		}
		return nil
	})
	result.Orgs = len(orgIds)
	if err != nil {
		return result, fmt.Errorf("%s: %w", what, err)
	}

	active, err := p.Trust.GetActivePlatformIssuingCA(ctx)
	if err != nil {
		return result, fmt.Errorf("%s: the active issuing CA: %w", what, err)
	}
	// blocked says that no intermediate can be created now, for any org
	blocked := active == nil
	budget := p.Config.maxRotationsPerRun()
	withSigning := 0
	for _, orgId := range orgIds {
		if err := ctx.Err(); err != nil {
			return result, fmt.Errorf("%s: %w", what, err)
		}
		if blocked || budget == 0 {
			// an org that kept a signing intermediate of another issuing CA needs nothing
			if anchor, err := p.Trust.GetSigningIntermediate(ctx, orgId); err == nil && anchor != nil {
				withSigning++
			}
			continue
		}
		_, created, err := p.ensure(ctx, orgId)
		if err != nil {
			slog.Warn("station PKI: the org has no new intermediate yet, the rotation job tries again", "org_id", orgId, "err", err)
			blocked = rotationBlocked(err)
			continue
		}
		withSigning++
		if created {
			result.Reprovisioned++
			budget--
		}
	}
	result.Pending = result.Orgs - withSigning
	if active == nil {
		return result, fmt.Errorf("%s: the revocations are recorded, the orgs get their new intermediates when an issuing CA is active: %w", what, ErrNoIssuingCA)
	}
	if result.Pending > 0 {
		slog.Warn("station PKI: orgs are left without a signing intermediate, the rotation job creates theirs", "orgs", result.Pending)
	}
	return result, nil
}

// rotationBlocked reports whether what stopped the creation of the CA of one org stops
// that of every org: there is no point in trying the next one now.
func rotationBlocked(err error) bool {
	return errors.Is(err, ErrNoIssuingCA) || errors.Is(err, ErrIssuingCAExpiring) ||
		errors.Is(err, ErrCAValidityTooShort) || errors.Is(err, ErrKeyBackendUnavailable) ||
		errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}

// keyCreator is what a key manager that may be without a key backend says about it
// (MultiKeyManager).
type keyCreator interface {
	CanCreateSigningKeys() bool
}

// activeIssuingCA returns the active issuing CA when the provisioner can create the CA
// of a tenant, and says why not otherwise.
func (p *TenantCAProvisioner) activeIssuingCA(ctx context.Context) (active *store.PlatformIssuingCA, why string, err error) {
	if keys, ok := p.Keys.(keyCreator); ok && !keys.CanCreateSigningKeys() {
		return nil, "no key backend that creates signing keys is configured", nil
	}
	active, err = p.Trust.GetActivePlatformIssuingCA(ctx)
	switch {
	case errors.Is(err, store.ErrNotImplemented):
		return nil, "the storage engine keeps no station PKI", nil
	case err != nil:
		return nil, "", fmt.Errorf("the active issuing CA: %w", err)
	case active == nil:
		return nil, "no platform issuing CA is active", nil
	}
	return active, "", nil
}

// RotateDue gives every org whose CA is due the next generation, and returns how many
// were created:
//   - the orgs whose signing intermediate was revoked and not replaced;
//   - the signing intermediates that expire within Config.RotateBefore, when a new one
//     would be valid for longer;
//   - the signing intermediates that an issuing CA signed that is not the active one.
//
// The intermediates that were signing stay trust anchors until they expire.
//
// A manager that does not run a station PKI (no key backend that creates keys, a storage
// engine without a station PKI, or no active issuing CA) has nothing to do: that is said
// once, at debug level, and is no error. One org that fails is logged and does not stop the
// others; what stops every org (no issuing CA, an issuing CA that ends too soon, no key
// backend) ends the run. A run creates Config.MaxRotationsPerRun generations at most.
// Whatever is left is an error of the run, and is done by the next run.
func (p *TenantCAProvisioner) RotateDue(ctx context.Context) (int, error) {
	active, why, err := p.activeIssuingCA(ctx)
	if err != nil {
		return 0, fmt.Errorf("pki rotate: %w", err)
	}
	if active == nil {
		slog.Debug("pki rotate: nothing to do", "reason", why)
		return 0, nil
	}
	activeCert, err := ParseCertificatePEM(active.CertificatePem)
	if err != nil {
		return 0, fmt.Errorf("pki rotate: the certificate of issuing CA %s: %w", active.Id, err)
	}

	run := &rotationRun{p: p, ctx: ctx, budget: p.Config.maxRotationsPerRun()}
	if err := run.orgsWithoutSigningIntermediate(); err != nil {
		return run.created, fmt.Errorf("pki rotate: %w", err)
	}
	if err := run.signingIntermediates(active, activeCert); err != nil {
		return run.created, fmt.Errorf("pki rotate: %w", err)
	}

	if run.capped > 0 {
		slog.Warn("pki rotate: tenant CAs expire soon and cannot be renewed for longer: they end with the active platform issuing CA, which needs a successor",
			"tenant_cas", run.capped, "issuing_ca_id", active.Id, "issuing_ca_not_after", active.NotAfter)
	}
	if run.created > 0 || run.failed > 0 {
		slog.Info("pki rotate: run done", "created", run.created, "failed", run.failed, "more_due", run.exhausted)
	}
	switch {
	case run.failed > 0:
		return run.created, fmt.Errorf("pki rotate: %d tenant CAs were not renewed, the next run tries again", run.failed)
	case run.exhausted:
		slog.Info("pki rotate: more tenant CAs are due than one run renews, the next run goes on", "per_run", p.Config.maxRotationsPerRun())
	}
	return run.created, nil
}

// rotationRun is one run of RotateDue.
type rotationRun struct {
	p   *TenantCAProvisioner
	ctx context.Context
	// budget is how many generations the run may still create.
	budget int
	// created and failed count the orgs that got a new generation and those for which
	// it failed; capped counts the intermediates that expire soon and would not live
	// longer with a new certificate.
	created, failed, capped int
	// exhausted says that the run stopped because its budget was used up.
	exhausted bool
}

// done takes the result of the creation of the CA of one org. It returns an error when
// the run must end: the budget is used up, or what failed fails for every org.
func (r *rotationRun) done(orgId string, created bool, err error) error {
	if err != nil {
		if rotationBlocked(err) {
			return err
		}
		r.failed++
		slog.Warn("pki rotate: the tenant CA is not renewed, the next run tries again", "org_id", orgId, "err", err)
		return nil
	}
	if created {
		r.created++
		r.budget--
	}
	return nil
}

// spent reports whether the run may not create another generation, and remembers it.
func (r *rotationRun) spent() bool {
	if r.budget > 0 {
		return false
	}
	r.exhausted = true
	return true
}

// orgsWithoutSigningIntermediate gives the orgs that have intermediates and none that
// signs their next generation.
func (r *rotationRun) orgsWithoutSigningIntermediate() error {
	cursor := ""
	for {
		orgIds, next, err := r.p.Trust.ListOrgsWithoutSigningIntermediate(r.ctx, store.PageRequest{Limit: store.MaxPageLimit, Cursor: cursor})
		if err != nil {
			return err
		}
		for _, orgId := range orgIds {
			if err := r.ctx.Err(); err != nil {
				return err
			}
			if r.spent() {
				return nil
			}
			_, created, err := r.p.ensure(r.ctx, orgId)
			if err := r.done(orgId, created, err); err != nil {
				return err
			}
		}
		if next == "" {
			return nil
		}
		cursor = next
	}
}

// signingIntermediates gives the orgs whose signing intermediate expires soon, or was
// signed by an issuing CA that is not the active one, their next generation. The list is
// read in the order of the end of the certificates: a new intermediate ends later than
// the one that it replaces and is met again further on, where it is not due.
func (r *rotationRun) signingIntermediates(active *store.PlatformIssuingCA, activeCert *x509.Certificate) error {
	cursor := ""
	for {
		anchors, next, err := r.p.Trust.ListSigningIntermediatesExpiringBefore(r.ctx, allSigningIntermediates, store.PageRequest{Limit: store.MaxPageLimit, Cursor: cursor})
		if err != nil {
			return err
		}
		for _, anchor := range anchors {
			if err := r.ctx.Err(); err != nil {
				return err
			}
			now := r.p.now()
			reason := ""
			switch {
			case anchor.IssuingCAId == nil || *anchor.IssuingCAId != active.Id:
				reason = RotationIssuingCAChanged
			case anchor.NotAfter.Before(now.Add(r.p.Config.RotateBefore)):
				// A new certificate ends with the one of the issuing CA at the latest.
				// When that is no later than the end of this one, a rotation gains
				// nothing, and the next run would rotate again.
				if _, notAfter := r.p.caValidity(now, activeCert); !notAfter.After(anchor.NotAfter) {
					r.capped++
					continue
				}
				reason = RotationExpiring
			default:
				continue
			}
			if r.spent() {
				return nil
			}
			_, created, err := r.p.replace(r.ctx, anchor.OrgId, anchor, reason)
			if err != nil {
				err = fmt.Errorf("tenant CA of org %s: %w", anchor.OrgId, err)
			}
			if err := r.done(anchor.OrgId, created, err); err != nil {
				return err
			}
		}
		if next == "" {
			return nil
		}
		cursor = next
	}
}

// Job returns the job that runs RotateDue every RotateJobInterval.
func (p *TenantCAProvisioner) Job() jobs.Job {
	return jobs.Job{Name: RotateJobName, Interval: RotateJobInterval, Run: func(ctx context.Context) error {
		_, err := p.RotateDue(ctx)
		return err
	}}
}
