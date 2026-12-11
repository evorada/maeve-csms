// SPDX-License-Identifier: Apache-2.0

package server

import (
	"crypto/x509"
	"time"

	"github.com/thoughtworks/maeve-csms/gateway/registry"
	"golang.org/x/exp/slices"
)

// certFailure says why the client certificate of a charge station is not accepted. It is
// the auth.failure_reason of the connection.
type certFailure string

const (
	// certAccepted: the certificate is accepted.
	certAccepted certFailure = ""
	// certNoClientCertificate: the charge station presented no certificate.
	certNoClientCertificate certFailure = "no_client_certificate"
	// certNoTrustAnchors: there is nothing that a certificate of the charge station could
	// chain to: its org has no trust anchors and, in single-tenant mode, the gateway has no
	// trusted certificates either.
	certNoTrustAnchors certFailure = "no_trust_anchors"
	// certUntrustedChain: the certificate does not chain to a trust anchor of the org of
	// the charge station, is not valid at this time, or is not for client authentication.
	certUntrustedChain certFailure = "untrusted_chain"
	// certRevoked: the certificate is revoked.
	certRevoked certFailure = "revoked"
	// certBadCommonName: the common name of the certificate is not the station id.
	certBadCommonName certFailure = "bad_common_name"
	// certBadOrganization: the organisation of the certificate is not an accepted one.
	certBadOrganization certFailure = "bad_organization"
)

// chainVerified reports whether a certificate with this outcome chains to a trust anchor:
// its subject is then what a trusted CA signed.
func (f certFailure) chainVerified() bool {
	switch f {
	case certNoClientCertificate, certNoTrustAnchors, certUntrustedChain:
		return false
	}
	return true
}

// verifyStationCertificate checks the client certificate of a charge station with
// security profile 3. peer is what the charge station presented: its certificate, and
// after it the certificates that help to build a chain. trust is the trust of the org of
// the station (nil: the manager keeps none). fallbackRoots and fallbackOrgNames are the
// trusted certificates (--tls-trust-cert) and the organisation names (--org-name) of the
// gateway, for a charge station whose org has none of its own.
//
// The certificate is accepted (certAccepted) when all of this holds at the time now:
//
//  1. It chains to a trust anchor of the org of the station. The anchors are the only
//     roots: what the station presents after its certificate only helps to build the
//     chain, and never becomes a root, also when it is the CA above the anchors, which
//     the other orgs share. A certificate of another org therefore never verifies. Only
//     in single-tenant mode, where there are no other orgs, the trusted certificates of
//     the gateway are the roots of an org without anchors.
//  2. It is not a trust anchor itself, is valid, and is for client authentication.
//  3. It is not revoked: in none of its chains is the pair of the certificate that signed
//     it and its serial number among the revoked certificates of the org.
//  4. Its common name is the station id that the station connected with (never the station
//     key with the org key in front), byte for byte.
//  5. Its organisation is accepted: one of the names of the tenant, which may be empty to
//     have no check; without a list of a tenant, one of the names of the gateway.
//
// Otherwise it returns why not, and for certUntrustedChain the error of the chain
// verification.
func verifyStationCertificate(peer []*x509.Certificate, cs *registry.ChargeStation, trust *registry.TenantTrust,
	fallbackRoots *x509.CertPool, fallbackOrgNames []string, now time.Time) (certFailure, error) {
	if len(peer) == 0 || peer[0] == nil {
		return certNoClientCertificate, nil
	}
	leaf := peer[0]

	// Never verify without roots of our own: the chain verification would use the CAs
	// that the operating system trusts.
	var roots *x509.CertPool
	switch {
	case trust.HasAnchors():
		roots = trust.Roots()
	case singleTenant(cs) && fallbackRoots != nil && !fallbackRoots.Equal(x509.NewCertPool()):
		roots = fallbackRoots
	default:
		return certNoTrustAnchors, nil
	}

	intermediates := x509.NewCertPool()
	for _, cert := range peer[1:] {
		if cert != nil {
			intermediates.AddCert(cert)
		}
	}
	chains, err := leaf.Verify(x509.VerifyOptions{
		Roots:         roots,
		Intermediates: intermediates,
		CurrentTime:   now,
		KeyUsages:     []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	})
	if err != nil {
		return certUntrustedChain, err
	}
	if len(chains) == 0 {
		return certUntrustedChain, nil
	}
	for _, chain := range chains {
		// a chain of the certificate alone: it is a trust anchor itself, and a CA
		// certificate is not the certificate of a charge station
		if len(chain) < 2 {
			return certUntrustedChain, nil
		}
	}

	// Two CA certificates with one key give two chains, and a certificate is revoked under
	// the one that signed it when it was issued: every chain is looked at.
	serialNumber := registry.CertificateSerialNumber(leaf)
	for _, chain := range chains {
		if trust.IsRevoked(registry.CertificateFingerprint(chain[1]), serialNumber) {
			return certRevoked, nil
		}
	}

	if leaf.Subject.CommonName != cs.ClientId {
		return certBadCommonName, nil
	}

	if !organizationAccepted(leaf, cs, fallbackOrgNames) {
		return certBadOrganization, nil
	}
	return certAccepted, nil
}

// singleTenant reports whether the charge station is one of a manager in single-tenant
// mode: such a manager names no org key for the host.
func singleTenant(cs *registry.ChargeStation) bool {
	return cs.OrgKey == ""
}

// organizationChecked reports whether the organisation of the certificate of the charge
// station is checked: not for a tenant whose list of names is empty. Only a list of a
// tenant can be empty on purpose.
func organizationChecked(cs *registry.ChargeStation) bool {
	return !cs.HasTenantOrgNames || len(cs.AcceptedCertOrgNames) != 0
}

// organizationAccepted reports whether the organisation of the certificate is accepted
// for the charge station. The list of the tenant takes the place of the list of the
// gateway (fallbackOrgNames), which only applies to a charge station whose tenant has no
// list of its own.
func organizationAccepted(leaf *x509.Certificate, cs *registry.ChargeStation, fallbackOrgNames []string) bool {
	if !organizationChecked(cs) {
		return true
	}
	orgNames := fallbackOrgNames
	if cs.HasTenantOrgNames {
		orgNames = cs.AcceptedCertOrgNames
	}
	for _, org := range leaf.Subject.Organization {
		if slices.Contains(orgNames, org) {
			return true
		}
	}
	return false
}
