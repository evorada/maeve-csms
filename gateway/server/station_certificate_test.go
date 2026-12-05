// SPDX-License-Identifier: Apache-2.0

package server_test

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/thoughtworks/maeve-csms/gateway/registry"
	"github.com/thoughtworks/maeve-csms/gateway/server"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"golang.org/x/exp/slog"
	"nhooyr.io/websocket"
)

// trustRegistry is a mock registry that records the trust lookups and can fail them.
type trustRegistry struct {
	*registry.MockRegistry
	mu       sync.Mutex
	lookups  []string
	trustErr error
}

func newTrustRegistry() *trustRegistry {
	return &trustRegistry{MockRegistry: registry.NewMockRegistry()}
}

func (r *trustRegistry) LookupTrust(ctx context.Context, orgId string) (*registry.TenantTrust, error) {
	r.mu.Lock()
	r.lookups = append(r.lookups, orgId)
	err := r.trustErr
	r.mu.Unlock()
	if err != nil {
		return nil, err
	}
	return r.MockRegistry.LookupTrust(ctx, orgId)
}

func (r *trustRegistry) trustLookups() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string{}, r.lookups...)
}

// stationPKI is the PKI of a platform with the tenants A and B: a root and an issuing CA
// that the tenants share, a CA for each tenant below them, and a CA of its own that
// tenant A uploaded.
type stationPKI struct {
	root, issuing, tenantA, tenantB, uploaded *server.CertAuthority
}

func newStationPKI(t *testing.T) *stationPKI {
	t.Helper()
	root := server.NewRootCA(t, server.CertSpec{CommonName: "Platform Root CA"})
	issuing := root.NewCA(t, server.CertSpec{CommonName: "Platform Issuing CA"})
	return &stationPKI{
		root:     root,
		issuing:  issuing,
		tenantA:  issuing.NewCA(t, server.CertSpec{CommonName: "Tenant A CA"}),
		tenantB:  issuing.NewCA(t, server.CertSpec{CommonName: "Tenant B CA"}),
		uploaded: server.NewRootCA(t, server.CertSpec{CommonName: "Uploaded CA"}),
	}
}

// issue returns a certificate of the CA as a charge station presents it: with its key and
// the chain after it.
func issue(t *testing.T, ca *server.CertAuthority, spec server.CertSpec, chain ...*x509.Certificate) *tls.Certificate {
	t.Helper()
	leaf, key := ca.NewLeaf(t, spec)
	cert := server.TLSCertificate(leaf, key, chain...)
	cert.Leaf = leaf
	return &cert
}

// sp3Station is the charge station CP001 of the tenant with the org key, with security
// profile 3 and no check of the organisation of its certificate.
func sp3Station(orgId, orgKey string) *registry.ChargeStation {
	return &registry.ChargeStation{
		ClientId:          "CP001",
		StationKey:        orgKey + ".CP001",
		OrgId:             orgId,
		OrgKey:            orgKey,
		SecurityProfile:   registry.TLSWithClientSideCertificates,
		HasTenantOrgNames: true,
	}
}

// certGateway serves the gateway with TLS as the gateway serves it (secure) and without
// (plain), with a transport that hands the sessions to the test.
type certGateway struct {
	reg       *trustRegistry
	transport *fakeTransport
	spans     *tracetest.InMemoryExporter
	secure    *httptest.Server
	plain     *httptest.Server
}

func newCertGateway(t *testing.T, opts ...server.WebsocketOpt) *certGateway {
	t.Helper()
	tracer, spans := server.GetTracer()
	g := &certGateway{
		reg:       newTrustRegistry(),
		transport: &fakeTransport{opened: make(chan *fakeSession, 64)},
		spans:     spans,
	}
	opts = append([]server.WebsocketOpt{
		server.WithTransport(g.transport),
		server.WithDeviceRegistry(g.reg),
		server.WithOtelTracer(tracer),
	}, opts...)
	g.secure = startGatewayTLS(t, opts...)
	g.plain = startGateway(t, opts...)
	return g
}

// answer is how the gateway answered a charge station.
type answer struct {
	// status is the HTTP status; 0 when the gateway did not answer.
	status int
	// reason is the auth.failure_reason of the request; "" when it has none.
	reason string
	// stationKey is the station key of the session that the gateway opened; "" when it
	// opened none.
	stationKey string
}

// dialTLS connects the charge station CP001 to host over TLS with the certificate (nil:
// without one).
func (g *certGateway) dialTLS(t *testing.T, host string, cert *tls.Certificate, header http.Header) answer {
	t.Helper()
	rootCAs := x509.NewCertPool()
	rootCAs.AddCert(g.secure.Certificate())
	tlsConfig := &tls.Config{RootCAs: rootCAs, ServerName: "example.com"}
	if cert != nil {
		tlsConfig.Certificates = []tls.Certificate{*cert}
	}
	return g.dial(t, g.secure, "wss", host, tlsConfig, header)
}

// dialPlain connects the charge station CP001 to host without TLS, as a proxy that
// terminates TLS does, with the headers.
func (g *certGateway) dialPlain(t *testing.T, host string, header http.Header) answer {
	t.Helper()
	return g.dial(t, g.plain, "ws", host, nil, header)
}

func (g *certGateway) dial(t *testing.T, srv *httptest.Server, scheme, host string, tlsConfig *tls.Config, header http.Header) answer {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	g.spans.Reset()
	addr := srv.Listener.Addr().String()
	transport := &http.Transport{
		TLSClientConfig: tlsConfig,
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			var dialer net.Dialer
			return dialer.DialContext(ctx, network, addr)
		},
	}
	defer transport.CloseIdleConnections()

	conn, resp, err := websocket.Dial(ctx, fmt.Sprintf("%s://%s/ws/CP001", scheme, host), &websocket.DialOptions{
		HTTPClient:   &http.Client{Transport: transport},
		Subprotocols: []string{"ocpp2.0.1"},
		HTTPHeader:   header,
	})
	if resp == nil {
		require.Error(t, err)
		return answer{}
	}
	if err == nil {
		defer func() {
			_ = conn.Close(websocket.StatusNormalClosure, "OK")
		}()
		select {
		case session := <-g.transport.opened:
			return answer{status: resp.StatusCode, stationKey: session.stationKey}
		case <-ctx.Done():
			t.Fatal("no session was opened for an admitted station")
		}
	}

	// The span of a request ends when its handler returns, which can be after the charge
	// station has its answer. The span of a station that was admitted before ends when
	// its socket has closed, which can be now: it has no status of a refusal.
	a := answer{status: resp.StatusCode}
	require.Eventually(t, func() bool {
		for _, span := range g.spans.GetSpans() {
			refused := false
			reason := ""
			for _, attr := range span.Attributes {
				switch attr.Key {
				case "http.status_code":
					refused = int(attr.Value.AsInt64()) == resp.StatusCode
				case "auth.failure_reason":
					reason = attr.Value.AsString()
				}
			}
			if span.Name == "GET /ws/{id}" && refused {
				a.reason = reason
				return true
			}
		}
		return false
	}, 10*time.Second, time.Millisecond, "no span of the refused request")
	return a
}

func (g *certGateway) noSession(t *testing.T) {
	t.Helper()
	select {
	case s := <-g.transport.opened:
		t.Fatalf("a session was opened for %s", s.stationKey)
	default:
	}
}

// The certificate of a charge station is accepted for the tenant whose anchors it chains
// to, and for no other tenant, although every tenant chains to the same CA of the
// platform and the charge stations of two tenants can have the same id.
func TestStationCertificateIsCheckedAgainstTheTrustOfItsTenant(t *testing.T) {
	pki := newStationPKI(t)
	g := newCertGateway(t,
		// nothing of this helps a charge station of a tenant
		server.WithFallbackTrustRoots(server.CertPoolOf(pki.root.Cert, pki.issuing.Cert, pki.tenantA.Cert, pki.tenantB.Cert)),
		server.WithOrgName("Thoughtworks"))
	g.reg.Add("a.example", sp3Station("org-a", "aaaa"))
	g.reg.Add("b.example", sp3Station("org-b", "bbbb"))

	revokedSerial := big.NewInt(0xBEEF)
	g.reg.Trust["org-a"] = registry.NewTenantTrust("org-a",
		[]*x509.Certificate{pki.tenantA.Cert, pki.uploaded.Cert},
		[]registry.RevokedCertificate{{
			IssuerFingerprint: registry.CertificateFingerprint(pki.tenantA.Cert),
			SerialNumber:      "beef",
		}})
	g.reg.Trust["org-b"] = registry.NewTenantTrust("org-b", []*x509.Certificate{pki.tenantB.Cert}, nil)

	chainOfA := []*x509.Certificate{pki.tenantA.Cert, pki.issuing.Cert, pki.root.Cert}
	chainOfB := []*x509.Certificate{pki.tenantB.Cert, pki.issuing.Cert, pki.root.Cert}
	now := time.Now()

	ofA := issue(t, pki.tenantA, server.CertSpec{CommonName: "CP001"}, chainOfA...)
	ofB := issue(t, pki.tenantB, server.CertSpec{CommonName: "CP001"}, chainOfB...)

	cases := []struct {
		name string
		host string
		cert *tls.Certificate
		want answer
	}{
		{"tenant A: its certificate", "a.example", ofA, answer{status: http.StatusSwitchingProtocols, stationKey: "aaaa.CP001"}},
		{"tenant A: its certificate without the chain", "a.example", issue(t, pki.tenantA, server.CertSpec{CommonName: "CP001"}),
			answer{status: http.StatusSwitchingProtocols, stationKey: "aaaa.CP001"}},
		{"tenant A: a certificate of the CA that it uploaded", "a.example", issue(t, pki.uploaded, server.CertSpec{CommonName: "CP001"}),
			answer{status: http.StatusSwitchingProtocols, stationKey: "aaaa.CP001"}},
		{"tenant A: the certificate of the station of tenant B", "a.example", ofB,
			answer{status: http.StatusUnauthorized, reason: "untrusted_chain"}},
		{"tenant A: a certificate of tenant B with the CA of tenant A presented", "a.example",
			issue(t, pki.tenantB, server.CertSpec{CommonName: "CP001"}, append([]*x509.Certificate{pki.tenantA.Cert}, chainOfB...)...),
			answer{status: http.StatusUnauthorized, reason: "untrusted_chain"}},
		{"tenant A: a certificate of the CA above the tenants", "a.example",
			issue(t, pki.issuing, server.CertSpec{CommonName: "CP001"}, pki.issuing.Cert, pki.root.Cert),
			answer{status: http.StatusUnauthorized, reason: "untrusted_chain"}},
		{"tenant B: its certificate", "b.example", ofB, answer{status: http.StatusSwitchingProtocols, stationKey: "bbbb.CP001"}},
		{"tenant B: the certificate of the station of tenant A", "b.example", ofA,
			answer{status: http.StatusUnauthorized, reason: "untrusted_chain"}},
		{"tenant B: a certificate of the CA that tenant A uploaded", "b.example",
			issue(t, pki.uploaded, server.CertSpec{CommonName: "CP001"}, pki.uploaded.Cert),
			answer{status: http.StatusUnauthorized, reason: "untrusted_chain"}},
		{"a revoked certificate", "a.example",
			issue(t, pki.tenantA, server.CertSpec{CommonName: "CP001", SerialNumber: revokedSerial}, chainOfA...),
			answer{status: http.StatusUnauthorized, reason: "revoked"}},
		{"the same serial number under another CA of the tenant", "a.example",
			issue(t, pki.uploaded, server.CertSpec{CommonName: "CP001", SerialNumber: revokedSerial}),
			answer{status: http.StatusSwitchingProtocols, stationKey: "aaaa.CP001"}},
		{"the certificate of another station of the tenant", "a.example",
			issue(t, pki.tenantA, server.CertSpec{CommonName: "CP002"}, chainOfA...),
			answer{status: http.StatusUnauthorized, reason: "bad_common_name"}},
		{"the station key as the common name", "a.example",
			issue(t, pki.tenantA, server.CertSpec{CommonName: "aaaa.CP001"}, chainOfA...),
			answer{status: http.StatusUnauthorized, reason: "bad_common_name"}},
		{"the station id in another case", "a.example",
			issue(t, pki.tenantA, server.CertSpec{CommonName: "cp001"}, chainOfA...),
			answer{status: http.StatusUnauthorized, reason: "bad_common_name"}},
		{"an expired certificate", "a.example",
			issue(t, pki.tenantA, server.CertSpec{CommonName: "CP001", NotBefore: now.Add(-time.Hour), NotAfter: now.Add(-time.Minute)}, chainOfA...),
			answer{status: http.StatusUnauthorized, reason: "untrusted_chain"}},
		{"a certificate for server authentication", "a.example",
			issue(t, pki.tenantA, server.CertSpec{CommonName: "CP001", ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}, chainOfA...),
			answer{status: http.StatusUnauthorized, reason: "untrusted_chain"}},
		{"no certificate", "a.example", nil, answer{status: http.StatusUnauthorized, reason: "no_client_certificate"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, g.dialTLS(t, tc.host, tc.cert, nil))
			g.noSession(t)
		})
	}
}

// A tenant without trust anchors accepts no certificate: the trusted certificates of the
// gateway (--tls-trust-cert) are for single-tenant mode only.
func TestTenantWithoutTrustAnchorsAcceptsNoCertificate(t *testing.T) {
	ca := server.NewRootCA(t, server.CertSpec{CommonName: "CA"})
	g := newCertGateway(t,
		server.WithFallbackTrustRoots(server.CertPoolOf(ca.Cert)),
		server.WithOrgName("Thoughtworks"))
	g.reg.Add("a.example", sp3Station("org-a", "aaaa"))
	g.reg.Add("b.example", sp3Station("org-b", "bbbb"))
	g.reg.Trust["org-b"] = registry.NewTenantTrust("org-b", nil, nil)
	g.reg.Add("single.example", &registry.ChargeStation{
		ClientId:        "CP001",
		OrgId:           "org-default",
		SecurityProfile: registry.TLSWithClientSideCertificates,
	})
	cert := issue(t, ca, server.CertSpec{CommonName: "CP001", Organization: []string{"Thoughtworks"}}, ca.Cert)

	// the manager keeps no trust for the org, or the org has no anchors
	assert.Equal(t, answer{status: http.StatusUnauthorized, reason: "no_trust_anchors"}, g.dialTLS(t, "a.example", cert, nil))
	assert.Equal(t, answer{status: http.StatusUnauthorized, reason: "no_trust_anchors"}, g.dialTLS(t, "b.example", cert, nil))
	g.noSession(t)

	// a manager in single-tenant mode names no org key: the same certificate chains to
	// the trusted certificates of the gateway
	assert.Equal(t, answer{status: http.StatusSwitchingProtocols, stationKey: "CP001"}, g.dialTLS(t, "single.example", cert, nil))
	assert.Equal(t, []string{"org-a", "org-b", "org-default"}, g.reg.trustLookups())
}

// A single-tenant gateway without trusted certificates accepts no certificate: it never
// verifies against the CAs that the operating system trusts.
func TestSingleTenantGatewayWithoutTrustedCertificatesAcceptsNoCertificate(t *testing.T) {
	ca := server.NewRootCA(t, server.CertSpec{CommonName: "CA"})
	g := newCertGateway(t, server.WithOrgName("Thoughtworks"))
	g.reg.Add("single.example", &registry.ChargeStation{ClientId: "CP001", SecurityProfile: registry.TLSWithClientSideCertificates})
	cert := issue(t, ca, server.CertSpec{CommonName: "CP001", Organization: []string{"Thoughtworks"}}, ca.Cert)

	assert.Equal(t, answer{status: http.StatusUnauthorized, reason: "no_trust_anchors"}, g.dialTLS(t, "single.example", cert, nil))
	g.noSession(t)
}

// Without the trust of the org the gateway does not know what to check a certificate
// against: the charge station is not admitted, and is told to come back.
func TestFailedTrustLookupIsAnInternalServerError(t *testing.T) {
	pki := newStationPKI(t)
	g := newCertGateway(t, server.WithFallbackTrustRoots(server.CertPoolOf(pki.tenantA.Cert)))
	g.reg.Add("a.example", sp3Station("org-a", "aaaa"))
	g.reg.Trust["org-a"] = registry.NewTenantTrust("org-a", []*x509.Certificate{pki.tenantA.Cert}, nil)
	cert := issue(t, pki.tenantA, server.CertSpec{CommonName: "CP001"})

	require.Equal(t, answer{status: http.StatusSwitchingProtocols, stationKey: "aaaa.CP001"}, g.dialTLS(t, "a.example", cert, nil))

	g.reg.mu.Lock()
	g.reg.trustErr = errors.New("the manager does not answer")
	g.reg.mu.Unlock()

	assert.Equal(t, answer{status: http.StatusInternalServerError}, g.dialTLS(t, "a.example", cert, nil))
	g.noSession(t)

	// a single-tenant station is not let in with the trusted certificates of the gateway
	// either: the org can have anchors and revoked certificates that are not known now
	g.reg.Add("single.example", &registry.ChargeStation{ClientId: "CP001", OrgId: "org-default", SecurityProfile: registry.TLSWithClientSideCertificates})
	assert.Equal(t, answer{status: http.StatusInternalServerError}, g.dialTLS(t, "single.example", cert, nil))
	g.noSession(t)

	// without a certificate there is nothing to look the trust up for
	lookups := len(g.reg.trustLookups())
	assert.Equal(t, answer{status: http.StatusUnauthorized, reason: "no_client_certificate"}, g.dialTLS(t, "a.example", nil, nil))
	assert.Len(t, g.reg.trustLookups(), lookups)
}

// The TLS handshake asks for a client certificate and does not verify its chain. A charge
// station that authenticates with a password is admitted as before, whatever certificate
// it presents, and its certificate is not looked at.
func TestClientCertificateIsOnlyCheckedForSecurityProfile3(t *testing.T) {
	pki := newStationPKI(t)
	stranger := server.NewRootCA(t, server.CertSpec{CommonName: "Some CA"})
	g := newCertGateway(t)

	sp2 := tenantStation("aaaa", "CP001")
	sp2.OrgId = "org-a"
	sp2.SecurityProfile = registry.TLSWithBasicAuth
	g.reg.Add("a.example", sp2)
	g.reg.Trust["org-a"] = registry.NewTenantTrust("org-a", []*x509.Certificate{pki.tenantA.Cert}, nil)
	g.reg.Add("new.example", unregisteredStation("CP001", false, onboardingPasswordHash))

	basicAuth := func(password string) http.Header {
		req := &http.Request{Header: http.Header{}}
		req.SetBasicAuth("CP001", password)
		return req.Header
	}
	now := time.Now()

	for name, cert := range map[string]*tls.Certificate{
		"no certificate":                    nil,
		"a certificate of an unknown CA":    issue(t, stranger, server.CertSpec{CommonName: "CP001"}, stranger.Cert),
		"a certificate without its chain":   issue(t, stranger, server.CertSpec{CommonName: "CP001"}),
		"a certificate of another tenant":   issue(t, pki.tenantB, server.CertSpec{CommonName: "CP001"}, pki.tenantB.Cert),
		"an expired certificate":            issue(t, pki.tenantA, server.CertSpec{CommonName: "CP001", NotBefore: now.Add(-time.Hour), NotAfter: now.Add(-time.Minute)}),
		"a certificate of another station":  issue(t, pki.tenantA, server.CertSpec{CommonName: "CP002"}),
		"a certificate without a usage":     issue(t, pki.tenantA, server.CertSpec{CommonName: "CP001", ExtKeyUsage: []x509.ExtKeyUsage{}}),
		"the certificate of a CA":           {Certificate: [][]byte{stranger.Cert.Raw}, PrivateKey: stranger.Key},
		"a certificate with a longer chain": issue(t, pki.tenantA, server.CertSpec{CommonName: "CP001"}, pki.tenantA.Cert, pki.issuing.Cert, pki.root.Cert),
	} {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, answer{status: http.StatusSwitchingProtocols, stationKey: "aaaa.CP001"},
				g.dialTLS(t, "a.example", cert, basicAuth("password")))
			// the certificate does not take the place of the password
			assert.Equal(t, http.StatusUnauthorized, g.dialTLS(t, "a.example", cert, basicAuth("wrong")).status)
			assert.Equal(t, http.StatusUnauthorized, g.dialTLS(t, "a.example", cert, nil).status)
			// and it does not onboard a charge station that is not registered
			assert.Equal(t, http.StatusUnauthorized, g.dialTLS(t, "new.example", cert, nil).status)
			assert.Equal(t, answer{status: http.StatusSwitchingProtocols, stationKey: "aaaa.CP001"},
				g.dialTLS(t, "new.example", cert, basicAuth("onboarding")))
			g.noSession(t)
		})
	}
	assert.Empty(t, g.reg.trustLookups(), "the trust is only looked up for security profile 3")
}

// The handshake still proves that the charge station has the key of the certificate that
// it presents: a certificate alone, which is not a secret, admits nobody.
func TestHandshakeProvesTheKeyOfTheCertificate(t *testing.T) {
	pki := newStationPKI(t)
	g := newCertGateway(t)
	g.reg.Add("a.example", sp3Station("org-a", "aaaa"))
	g.reg.Trust["org-a"] = registry.NewTenantTrust("org-a", []*x509.Certificate{pki.tenantA.Cert}, nil)

	cert := issue(t, pki.tenantA, server.CertSpec{CommonName: "CP001"}, pki.tenantA.Cert)
	require.Equal(t, answer{status: http.StatusSwitchingProtocols, stationKey: "aaaa.CP001"}, g.dialTLS(t, "a.example", cert, nil))

	// the certificate of the station with the key of somebody else
	_, otherKey := pki.tenantA.NewLeaf(t, server.CertSpec{CommonName: "CP002"})
	stolen := &tls.Certificate{Certificate: cert.Certificate, PrivateKey: otherKey}

	for name, maxVersion := range map[string]uint16{"TLS 1.2": tls.VersionTLS12, "TLS 1.3": tls.VersionTLS13} {
		t.Run(name, func(t *testing.T) {
			lookups := len(g.reg.trustLookups())

			rootCAs := x509.NewCertPool()
			rootCAs.AddCert(g.secure.Certificate())
			a := g.dial(t, g.secure, "wss", "a.example", &tls.Config{
				RootCAs:      rootCAs,
				ServerName:   "example.com",
				Certificates: []tls.Certificate{*stolen},
				MaxVersion:   maxVersion,
			}, nil)

			assert.Equal(t, answer{}, a, "the handshake fails, and the gateway answers no request")
			assert.Len(t, g.reg.trustLookups(), lookups)
			g.noSession(t)
		})
	}
}

// loopback holds the address that the tests connect from.
var loopback = []netip.Prefix{netip.MustParsePrefix("127.0.0.0/8"), netip.MustParsePrefix("::1/128")}

// Behind a trusted proxy that terminates TLS, the certificate that the proxy passes on is
// checked like the certificate of a TLS connection: against the trust of the tenant of
// the station, whatever the proxy says about its chain.
func TestPassedOnCertificateIsCheckedAgainstTheTrustOfItsTenant(t *testing.T) {
	pki := newStationPKI(t)
	g := newCertGateway(t, server.WithTrustedProxies(loopback))
	g.reg.Add("a.example", sp3Station("org-a", "aaaa"))
	g.reg.Add("b.example", sp3Station("org-b", "bbbb"))
	// tenant A uploaded a root CA, and issues its certificates with a CA below it
	subCA := pki.uploaded.NewCA(t, server.CertSpec{CommonName: "Uploaded Sub CA"})
	g.reg.Trust["org-a"] = registry.NewTenantTrust("org-a", []*x509.Certificate{pki.tenantA.Cert, pki.uploaded.Cert}, nil)
	g.reg.Trust["org-b"] = registry.NewTenantTrust("org-b", []*x509.Certificate{pki.tenantB.Cert}, nil)

	ofA, _ := pki.tenantA.NewLeaf(t, server.CertSpec{CommonName: "CP001"})
	ofB, _ := pki.tenantB.NewLeaf(t, server.CertSpec{CommonName: "CP001"})
	ofSubCA, _ := subCA.NewLeaf(t, server.CertSpec{CommonName: "CP001"})
	otherStation, _ := pki.tenantA.NewLeaf(t, server.CertSpec{CommonName: "CP002"})
	g.reg.Certificates["hash-of-a"] = ofA
	g.reg.Certificates["hash-of-b"] = ofB
	g.reg.Certificates["hash-of-sub-ca"] = ofSubCA

	passedOn := func(leaf *x509.Certificate, chain ...*x509.Certificate) http.Header {
		header := http.Header{}
		header.Set("X-Forwarded-Proto", "https")
		header.Set("X-Client-Cert", server.HeaderValueOf(leaf))
		if len(chain) > 0 {
			header.Set("X-Client-Cert-Chain", server.HeaderValueOf(chain...))
		}
		return header
	}
	verifiedByTheProxy := func(header http.Header) http.Header {
		header.Set("X-Client-Cert-Present", "true")
		header.Set("X-Client-Cert-Chain-Verified", "true")
		return header
	}
	byHash := func(hash string) http.Header {
		header := verifiedByTheProxy(http.Header{})
		header.Set("X-Forwarded-Proto", "https")
		header.Set("X-Client-Cert-Hash", hash)
		return header
	}
	admittedA := answer{status: http.StatusSwitchingProtocols, stationKey: "aaaa.CP001"}
	untrusted := answer{status: http.StatusUnauthorized, reason: "untrusted_chain"}

	cases := []struct {
		name   string
		host   string
		header http.Header
		want   answer
	}{
		{"the certificate of the tenant", "a.example", passedOn(ofA), admittedA},
		{"the certificate of the tenant with its chain", "a.example", passedOn(ofA, pki.tenantA.Cert, pki.issuing.Cert, pki.root.Cert), admittedA},
		{"a certificate below the CA that the tenant uploaded, with its chain", "a.example", passedOn(ofSubCA, subCA.Cert), admittedA},
		{"a certificate below the CA that the tenant uploaded, without its chain", "a.example", passedOn(ofSubCA), untrusted},
		{"the certificate of another tenant", "a.example", passedOn(ofB, pki.tenantB.Cert, pki.issuing.Cert, pki.root.Cert), untrusted},
		{"the certificate of another tenant that the proxy verified", "a.example",
			verifiedByTheProxy(passedOn(ofB, pki.tenantB.Cert, pki.issuing.Cert, pki.root.Cert)), untrusted},
		{"the certificate of tenant A for tenant B", "b.example", passedOn(ofA, pki.tenantA.Cert), untrusted},
		{"the certificate of another station", "a.example", passedOn(otherStation), answer{status: http.StatusUnauthorized, reason: "bad_common_name"}},
		{"a certificate that cannot be read", "a.example", http.Header{"X-Forwarded-Proto": {"https"}, "X-Client-Cert": {"hello"}},
			answer{status: http.StatusUnauthorized, reason: "no_client_certificate"}},
		{"no certificate", "a.example", http.Header{"X-Forwarded-Proto": {"https"}},
			answer{status: http.StatusUnauthorized, reason: "no_client_certificate"}},
		{"no TLS between the station and the proxy", "a.example", func() http.Header {
			header := passedOn(ofA)
			header.Set("X-Forwarded-Proto", "http")
			return header
		}(), answer{status: http.StatusUnauthorized, reason: "no tls for secured transport"}},

		// the older headers: the certificate is looked up by its hash and then checked in
		// the same way; the CA that issued it must be an anchor, as there is no chain
		{"by hash: the certificate of the tenant", "a.example", byHash("hash-of-a"), admittedA},
		{"by hash: the certificate of another tenant", "a.example", byHash("hash-of-b"), untrusted},
		{"by hash: the certificate of tenant A for tenant B", "b.example", byHash("hash-of-a"), untrusted},
		{"by hash: a certificate below the CA that the tenant uploaded", "a.example", byHash("hash-of-sub-ca"), untrusted},
		{"by hash: a certificate that the manager does not know", "a.example", byHash("another-hash"),
			answer{status: http.StatusUnauthorized, reason: "no_client_certificate"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, g.dialPlain(t, tc.host, tc.header))
			g.noSession(t)
		})
	}
}

// A client that reaches the gateway from an address that is not a trusted proxy cannot
// claim a TLS connection or a certificate with headers.
func TestHeadersOfAnUntrustedAddressAdmitNoStation(t *testing.T) {
	pki := newStationPKI(t)
	ofA, _ := pki.tenantA.NewLeaf(t, server.CertSpec{CommonName: "CP001"})

	for name, opts := range map[string][]server.WebsocketOpt{
		"a gateway that trusts no proxy":      nil,
		"a gateway that trusts other proxies": {server.WithTrustedProxies([]netip.Prefix{netip.MustParsePrefix("10.0.0.0/8")})},
	} {
		t.Run(name, func(t *testing.T) {
			g := newCertGateway(t, opts...)
			g.reg.Add("a.example", sp3Station("org-a", "aaaa"))
			g.reg.Trust["org-a"] = registry.NewTenantTrust("org-a", []*x509.Certificate{pki.tenantA.Cert}, nil)
			g.reg.Certificates["hash-of-a"] = ofA

			header := http.Header{}
			header.Set("X-Forwarded-Proto", "https")
			header.Set("X-Forwarded-For", "10.1.2.3")
			header.Set("X-Client-Cert", server.HeaderValueOf(ofA))
			header.Set("X-Client-Cert-Chain", server.HeaderValueOf(pki.tenantA.Cert))
			header.Set("X-Client-Cert-Present", "true")
			header.Set("X-Client-Cert-Chain-Verified", "true")
			header.Set("X-Client-Cert-Hash", "hash-of-a")

			assert.Equal(t, answer{status: http.StatusUnauthorized, reason: "no tls for secured transport"},
				g.dialPlain(t, "a.example", header))
			assert.Empty(t, g.reg.trustLookups())
			g.noSession(t)
		})
	}
}

// logBuffer takes the log lines of the handlers of several requests.
type logBuffer struct {
	sync.Mutex
	lines bytes.Buffer
}

func (b *logBuffer) Write(p []byte) (int, error) {
	b.Lock()
	defer b.Unlock()
	return b.lines.Write(p)
}

func (b *logBuffer) String() string {
	b.Lock()
	defer b.Unlock()
	return b.lines.String()
}

// captureLog sends the log of the gateway to a buffer, as JSON lines, until the test ends.
func captureLog(t *testing.T) *logBuffer {
	t.Helper()
	logger, output, flags := slog.Default(), log.Writer(), log.Flags()
	t.Cleanup(func() {
		slog.SetDefault(logger)
		// slog.SetDefault has sent the standard log to the buffer too
		log.SetOutput(output)
		log.SetFlags(flags)
	})
	buf := &logBuffer{}
	slog.SetDefault(slog.New(slog.NewJSONHandler(buf, nil)))
	return buf
}

// A certificate that is not accepted is logged with the reason, the org and the station
// key, and with nothing of the certificate: whoever connects chooses what is in it.
func TestRefusedCertificateIsLoggedWithItsReasonAndWithoutTheCertificate(t *testing.T) {
	pki := newStationPKI(t)
	g := newCertGateway(t)
	g.reg.Add("a.example", sp3Station("org-a", "aaaa"))
	g.reg.Trust["org-a"] = registry.NewTenantTrust("org-a", []*x509.Certificate{pki.tenantA.Cert},
		[]registry.RevokedCertificate{{
			IssuerFingerprint: registry.CertificateFingerprint(pki.tenantA.Cert),
			SerialNumber:      "beef",
		}})

	chainOfA := []*x509.Certificate{pki.tenantA.Cert, pki.issuing.Cert, pki.root.Cert}
	chainOfB := []*x509.Certificate{pki.tenantB.Cert, pki.issuing.Cert, pki.root.Cert}

	cases := []struct {
		name   string
		cert   *tls.Certificate
		reason string
		// withError: the line also has the error of the chain verification
		withError bool
	}{
		{"a certificate of another tenant", issue(t, pki.tenantB, server.CertSpec{CommonName: "CP001"}, chainOfB...), "untrusted_chain", true},
		{"a revoked certificate", issue(t, pki.tenantA, server.CertSpec{CommonName: "CP001", SerialNumber: big.NewInt(0xBEEF)}, chainOfA...), "revoked", false},
		{"the certificate of another station", issue(t, pki.tenantA, server.CertSpec{CommonName: "CP002"}, chainOfA...), "bad_common_name", false},
		{"no certificate", nil, "no_client_certificate", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			logged := captureLog(t)

			require.Equal(t, answer{status: http.StatusUnauthorized, reason: tc.reason}, g.dialTLS(t, "a.example", tc.cert, nil))
			g.noSession(t)

			var refusals []map[string]any
			for _, line := range strings.Split(strings.TrimSpace(logged.String()), "\n") {
				var record map[string]any
				require.NoError(t, json.Unmarshal([]byte(line), &record), line)
				if record["msg"] == "client certificate of a charge station not accepted" {
					refusals = append(refusals, record)
				}
			}
			require.Len(t, refusals, 1)
			refusal := refusals[0]

			assert.Equal(t, "WARN", refusal["level"])
			assert.Equal(t, tc.reason, refusal["reason"])
			assert.Equal(t, "org-a", refusal["org"])
			assert.Equal(t, "aaaa.CP001", refusal["stationKey"])

			// and nothing else
			want := []string{"time", "level", "msg", "reason", "org", "stationKey"}
			if tc.withError {
				want = append(want, "err")
				text, ok := refusal["err"].(string)
				require.True(t, ok)
				assert.NotEmpty(t, text)
				assert.LessOrEqual(t, len(text), 256)
			}
			var got []string
			for key := range refusal {
				got = append(got, key)
			}
			assert.ElementsMatch(t, want, got)

			// no line of the request has the certificate or one of its chain, in any of
			// the forms that a certificate is written in
			all := logged.String()
			assert.NotContains(t, all, "CERTIFICATE")
			if tc.cert != nil {
				for _, der := range tc.cert.Certificate {
					assert.NotContains(t, all, base64.StdEncoding.EncodeToString(der)[:48])
					assert.NotContains(t, all, base64.RawURLEncoding.EncodeToString(der)[:48])
					assert.NotContains(t, strings.ToLower(all), hex.EncodeToString(der)[:48])
				}
			}
		})
	}
}
