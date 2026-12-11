// SPDX-License-Identifier: Apache-2.0

package server

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"net/http"

	"github.com/thoughtworks/maeve-csms/gateway/registry"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	semconv "go.opentelemetry.io/otel/semconv/v1.17.0"
	"go.opentelemetry.io/otel/trace"
	"golang.org/x/exp/slog"
)

// routerMode is the configuration of a websocket handler that serves OCPP routers, which
// forward the connections of charge stations, instead of charge stations.
type routerMode struct {
	verifier *AssertionVerifier
	// clientNames are the identities of the routers: URI SANs, DNS SANs or common names
	clientNames map[string]struct{}
}

// WithRouterMode makes the handler serve OCPP routers (the router listener): the
// connection must come from a router whose verified client certificate has one of the
// identities of clientNames (its URI SANs, then its DNS SANs, then its common name,
// compared exactly), else 403. The charge station is then the one that the router asserts
// in HeaderStationAssertion, which the verifier checks (else 401): its tenant is the
// asserted host, and it is admitted with its security profile against the asserted
// transport and credentials (see admitRouted). The Host header, the TLS state of the
// connection (that of the router) and the TLS offload headers (X-Client-Cert*,
// X-Forwarded-*) are not used: WithTrustedProxies has no effect on such a handler.
func WithRouterMode(verifier *AssertionVerifier, clientNames []string) WebsocketOpt {
	return func(handler *WebsocketHandler) {
		names := make(map[string]struct{}, len(clientNames))
		for _, name := range clientNames {
			if name != "" {
				names[name] = struct{}{}
			}
		}
		handler.router = &routerMode{verifier: verifier, clientNames: names}
	}
}

// The auth.failure_reason of a request of a router that is refused.
const (
	routerNoTLS                = "no_tls"
	routerNoClientCertificate  = "no_client_certificate"
	routerUnverifiedCert       = "unverified_client_certificate"
	routerIdentityNotAllowed   = "identity_not_allowed"
	assertionMissing           = "assertion_missing"
	assertionInvalid           = "assertion_invalid"
	assertionReplayed          = "assertion_replayed"
	assertionSubjectMismatch   = "assertion_subject_mismatch"
	assertionKeysUnavailable   = "router_keys_unavailable"
	assertionReplayCacheIsFull = "assertion_replay_cache_full"
)

// authenticateRouter checks that the request comes from an allowed router and returns the
// station assertion that the router sent. Otherwise the request is answered and false is
// returned: 403 for a connection that is not from an allowed router, 401 for an
// assertion that is missing or refused, 503 while the keys of the routers cannot be
// loaded or when the replay cache is full.
func (s *WebsocketHandler) authenticateRouter(w http.ResponseWriter, r *http.Request) (*StationAssertion, bool) {
	span := trace.SpanFromContext(r.Context())
	span.SetAttributes(attribute.Bool("proxy.router", true))

	identity, presented, reason := routerIdentity(r.TLS, s.router.clientNames)
	if identity == "" {
		logArgs := []any{"reason", reason, "remoteAddr", r.RemoteAddr}
		if presented != "" {
			logArgs = append(logArgs, "identity", presented)
		}
		slog.Warn("router connection refused", logArgs...)
		span.SetAttributes(attribute.String("auth.failure_reason", reason))
		span.SetStatus(codes.Error, "forbidden")
		span.SetAttributes(semconv.HTTPStatusCode(http.StatusForbidden))
		http.Error(w, http.StatusText(http.StatusForbidden), http.StatusForbidden)
		return nil, false
	}
	span.SetAttributes(attribute.String("router.identity", identity))

	raw, single := singleHeader(r.Header, HeaderStationAssertion)
	var assertion *StationAssertion
	var err error
	if single {
		assertion, err = s.router.verifier.Verify(r.Context(), raw)
	} else {
		err = invalidAssertion("the header is given more than once")
	}
	if err != nil {
		status, failure := http.StatusUnauthorized, assertionInvalid
		switch {
		case single && raw == "":
			failure = assertionMissing
		case errors.Is(err, ErrAssertionReplayed):
			failure = assertionReplayed
		case errors.Is(err, ErrAssertionKeysUnavailable):
			status, failure = http.StatusServiceUnavailable, assertionKeysUnavailable
		case errors.Is(err, ErrAssertionReplayCacheFull):
			status, failure = http.StatusServiceUnavailable, assertionReplayCacheIsFull
		}
		// the reason, never the assertion: the errors of the verifier name the check
		slog.Warn("station assertion of a router refused", "reason", failure, "err", err.Error(),
			"router", identity, "remoteAddr", r.RemoteAddr)
		span.SetAttributes(attribute.String("auth.failure_reason", failure))
		span.SetStatus(codes.Error, "station assertion refused")
		span.SetAttributes(semconv.HTTPStatusCode(status))
		http.Error(w, http.StatusText(status), status)
		return nil, false
	}

	span.SetAttributes(
		attribute.String("router.iss", assertion.Issuer),
		attribute.String("router.jti", assertion.Jti),
		attribute.Int("router.ocpp_sp", assertion.SecurityProfile),
		attribute.String("router.auth", assertion.Auth))
	return assertion, true
}

// routerIdentity returns the identity of the verified client certificate of the
// connection that is one of names. Otherwise identity is "", reason says why, and
// presented is the identity that the certificate claims (for the log).
func routerIdentity(state *tls.ConnectionState, names map[string]struct{}) (identity, presented, reason string) {
	if state == nil {
		return "", "", routerNoTLS
	}
	if len(state.PeerCertificates) == 0 {
		return "", "", routerNoClientCertificate
	}
	// every verified chain starts with the certificate of the client
	if len(state.VerifiedChains) == 0 || len(state.VerifiedChains[0]) == 0 {
		return "", presentedIdentity(state.PeerCertificates[0]), routerUnverifiedCert
	}
	leaf := state.VerifiedChains[0][0]
	if identity := allowedIdentity(leaf, names); identity != "" {
		return identity, "", ""
	}
	return "", presentedIdentity(leaf), routerIdentityNotAllowed
}

// allowedIdentity returns the first identity of the certificate that is one of names: its
// URI SANs, then its DNS SANs, then its common name, compared exactly. It returns "" when
// none is.
func allowedIdentity(cert *x509.Certificate, names map[string]struct{}) string {
	for _, uri := range cert.URIs {
		if _, ok := names[uri.String()]; ok {
			return uri.String()
		}
	}
	for _, dns := range cert.DNSNames {
		if _, ok := names[dns]; ok {
			return dns
		}
	}
	if cn := cert.Subject.CommonName; cn != "" {
		if _, ok := names[cn]; ok {
			return cn
		}
	}
	return ""
}

// presentedIdentity returns what a certificate says it is, for the log: its first URI SAN,
// its first DNS SAN or its common name.
func presentedIdentity(cert *x509.Certificate) string {
	switch {
	case len(cert.URIs) > 0:
		return cert.URIs[0].String()
	case len(cert.DNSNames) > 0:
		return cert.DNSNames[0]
	default:
		return cert.Subject.CommonName
	}
}

// admitRouted checks the credentials of a charge station that exists, as a router
// asserts them, against the security profile of the station. The transport is the one
// between the charge station and the router (ocpp_sp), never the connection of the
// router:
//
//   - security profile 1 (API 0): the station sent basic auth (auth "basic"), and the
//     forwarded Authorization header has its password;
//   - security profile 2 (API 1): as 1, over TLS (ocpp_sp 2 or 3);
//   - security profile 3 (API 2): ocpp_sp 3 and a client certificate (auth "cert"), whose
//     chain (x5c) is checked against the trust of the tenant exactly like the chain of a
//     direct connection (see admitWithCertificate).
//
// When they do not fit, the request is answered (401, or 500 when the trust of the tenant
// cannot be looked up) and false is returned.
func (s *WebsocketHandler) admitRouted(w http.ResponseWriter, r *http.Request, cs *registry.ChargeStation, assertion *StationAssertion) bool {
	span := trace.SpanFromContext(r.Context())
	span.SetAttributes(attribute.Int("ocpp.security_profile", int(cs.SecurityProfile)))

	failure := ""
	switch cs.SecurityProfile {
	case registry.UnsecuredTransportWithBasicAuth:
		if assertion.Auth != AssertionAuthBasic {
			failure = "asserted auth is not basic"
		}
	case registry.TLSWithBasicAuth:
		if assertion.SecurityProfile < 2 {
			failure = "asserted transport has no tls"
		} else if assertion.Auth != AssertionAuthBasic {
			failure = "asserted auth is not basic"
		}
	case registry.TLSWithClientSideCertificates:
		if assertion.SecurityProfile != 3 {
			failure = "asserted security profile is not 3"
		} else if assertion.Auth != AssertionAuthCert {
			failure = "asserted auth is not cert"
		} else {
			return s.admitWithCertificate(w, r, cs, assertion.Chain)
		}
	default:
		failure = "unknown security profile"
	}

	if failure != "" {
		span.SetAttributes(attribute.String("auth.failure_reason", failure))
		unauthorized(w, span)
		return false
	}
	// the Authorization header that the router forwarded; checkAuthorization sets the
	// reason when it does not fit
	if !checkAuthorization(r.Context(), r, cs) {
		unauthorized(w, span)
		return false
	}
	return true
}

// admitRoutedForOnboarding admits a charge station that a router asserts with the
// onboarding rules of its tenant. Only basic auth with the onboarding password of the
// tenant or the new password of the station admits it: a client certificate is not a
// credential for the onboarding, and a connection without a password (open SP1) is not
// offered through a router. The connection is recorded with the asserted transport.
func (s *WebsocketHandler) admitRoutedForOnboarding(w http.ResponseWriter, r *http.Request, clientId string, cs *registry.ChargeStation, assertion *StationAssertion) bool {
	if assertion.Auth != AssertionAuthBasic {
		span := trace.SpanFromContext(r.Context())
		span.SetAttributes(
			attribute.Bool("ocpp.onboarding", true),
			attribute.String("auth.failure_reason", "asserted auth is not basic"))
		unauthorized(w, span)
		return false
	}
	transport := registry.OnboardingTransportWss
	if assertion.SecurityProfile < 2 {
		transport = registry.OnboardingTransportWs
	}
	return s.admitForOnboarding(w, r, assertion.Host, clientId, cs, false, transport)
}

// unauthorized answers the request with 401.
func unauthorized(w http.ResponseWriter, span trace.Span) {
	span.SetStatus(codes.Error, "unauthorized")
	span.SetAttributes(semconv.HTTPStatusCode(http.StatusUnauthorized))
	http.Error(w, http.StatusText(http.StatusUnauthorized), http.StatusUnauthorized)
}
