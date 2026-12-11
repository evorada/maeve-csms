// SPDX-License-Identifier: Apache-2.0

package server_test

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/thoughtworks/maeve-csms/gateway/registry"
	"github.com/thoughtworks/maeve-csms/gateway/server"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"nhooyr.io/websocket"
)

// The identities of the routers that the router listener of the tests allows.
const (
	routerURI = "spiffe://example.org/ocpp-router"
	routerDNS = "router.internal.example.com"
	routerCN  = "OCPP Router"
)

// routerClientCert returns a client certificate that the CA signed, with the common name,
// URI SANs and DNS SANs.
func routerClientCert(t *testing.T, ca *server.CertAuthority, cn string, uris, dnsNames []string) *tls.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 120))
	require.NoError(t, err)
	template := &x509.Certificate{
		SerialNumber: serial,
		Subject:      pkix.Name{CommonName: cn},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
		DNSNames:     dnsNames,
	}
	for _, uri := range uris {
		u, err := url.Parse(uri)
		require.NoError(t, err)
		template.URIs = append(template.URIs, u)
	}
	der, err := x509.CreateCertificate(rand.Reader, template, ca.Cert, &key.PublicKey, ca.Key)
	require.NoError(t, err)
	return &tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}

// routerGateway serves the router listener: TLS that requires a client certificate of the
// router CA, and a handler in router mode, with a transport that hands the sessions to the
// test.
type routerGateway struct {
	reg       *trustRegistry
	transport *fakeTransport
	spans     *tracetest.InMemoryExporter
	srv       *httptest.Server
	routerCA  *server.CertAuthority
	// router is a certificate of an allowed router
	router *tls.Certificate
	signer *assertionSigner
	clock  *testClock
}

// newRouterGateway starts a router listener whose verifier is the one given, or one that
// accepts the assertions of g.signer (nil).
func newRouterGateway(t *testing.T, verifier *server.AssertionVerifier, opts ...server.WebsocketOpt) *routerGateway {
	t.Helper()
	tracer, spans := server.GetTracer()
	g := &routerGateway{
		reg:       newTrustRegistry(),
		transport: &fakeTransport{opened: make(chan *fakeSession, 64)},
		spans:     spans,
		routerCA:  server.NewRootCA(t, server.CertSpec{CommonName: "Router CA"}),
		signer:    newAssertionSigner(t, "key-1"),
		clock:     &testClock{now: time.Now()},
	}
	g.router = routerClientCert(t, g.routerCA, "router-7", []string{routerURI}, nil)
	if verifier == nil {
		verifier = newTestVerifier(t, g.clock, g.signer)
	}
	opts = append([]server.WebsocketOpt{
		server.WithTransport(g.transport),
		server.WithDeviceRegistry(g.reg),
		server.WithOtelTracer(tracer),
		server.WithRouterMode(verifier, []string{routerURI, routerDNS, routerCN}),
	}, opts...)
	g.srv = serveGateway(t, server.RouterTLSConfig(server.CertPoolOf(g.routerCA.Cert)), opts...)
	return g
}

// assertion returns a valid assertion for CP001 of a.example with security profile 2 and
// basic auth, after the changes.
func (g *routerGateway) assertion(t *testing.T, changes ...func(map[string]any)) string {
	t.Helper()
	claims := assertionClaims(t, g.clock.Now())
	for _, change := range changes {
		change(claims)
	}
	return g.signer.Sign(t, claims)
}

// claim sets a claim.
func claim(name string, value any) func(map[string]any) {
	return func(claims map[string]any) { claims[name] = value }
}

// presented makes the claims those of a station with security profile 3 that presented
// the certificate (with the chain after it).
func presented(cert *tls.Certificate) func(map[string]any) {
	return func(claims map[string]any) {
		chain := make([]string, 0, len(cert.Certificate))
		for _, der := range cert.Certificate {
			chain = append(chain, base64.StdEncoding.EncodeToString(der))
		}
		claims["ocpp_sp"] = 3
		claims["auth"] = "cert"
		claims["x5c"] = chain
	}
}

// basicAuth returns the Authorization header of basic auth.
func basicAuth(username, password string) string {
	return "Basic " + base64.StdEncoding.EncodeToString([]byte(username+":"+password))
}

// routerRequest is how the router connects in a case.
type routerRequest struct {
	// cert is the client certificate of the router; nil for none
	cert *tls.Certificate
	// assertions are the values of the assertion header (none, one, or more)
	assertions []string
	// authorization is the forwarded Authorization header; "" for none
	authorization string
	// stationId is the id in the path; CP001 when empty
	stationId string
	// host is the host of the URL; the router's own name when empty
	host string
	// header are more headers
	header http.Header
	// whileOpen is called with the session while the station is connected
	whileOpen func(*fakeSession)
}

// dial connects to the router listener as a router that forwards a charge station.
func (g *routerGateway) dial(t *testing.T, req routerRequest) answer {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	g.spans.Reset()
	rootCAs := x509.NewCertPool()
	rootCAs.AddCert(g.srv.Certificate())
	tlsConfig := &tls.Config{RootCAs: rootCAs, ServerName: "example.com"}
	if req.cert != nil {
		tlsConfig.Certificates = []tls.Certificate{*req.cert}
	}
	addr := g.srv.Listener.Addr().String()
	transport := &http.Transport{
		TLSClientConfig: tlsConfig,
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			var dialer net.Dialer
			return dialer.DialContext(ctx, network, addr)
		},
	}
	defer transport.CloseIdleConnections()

	header := http.Header{}
	for name, values := range req.header {
		header[name] = values
	}
	for _, assertion := range req.assertions {
		header.Add(server.HeaderStationAssertion, assertion)
	}
	if req.authorization != "" {
		header.Set("Authorization", req.authorization)
	}
	stationId := req.stationId
	if stationId == "" {
		stationId = "CP001"
	}
	host := req.host
	if host == "" {
		host = "gateway.example.com"
	}

	conn, resp, err := websocket.Dial(ctx, fmt.Sprintf("wss://%s/ws/%s", host, stationId), &websocket.DialOptions{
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
			if req.whileOpen != nil {
				req.whileOpen(session)
			}
			return answer{status: resp.StatusCode, stationKey: session.stationKey}
		case <-ctx.Done():
			t.Fatal("no session was opened for an admitted station")
		}
	}
	return answer{status: resp.StatusCode, reason: refusalReason(t, g.spans, resp.StatusCode)}
}

// refusalReason returns the auth.failure_reason of the span of the request that was
// answered with the status. The span of a request ends when its handler returns, which
// can be after the client has its answer.
func refusalReason(t *testing.T, spans *tracetest.InMemoryExporter, status int) string {
	t.Helper()
	reason := ""
	require.Eventually(t, func() bool {
		for _, span := range spans.GetSpans() {
			answered := false
			reason = ""
			for _, attr := range span.Attributes {
				switch attr.Key {
				case "http.status_code":
					answered = int(attr.Value.AsInt64()) == status
				case "auth.failure_reason":
					reason = attr.Value.AsString()
				}
			}
			if span.Name == "GET /ws/{id}" && answered {
				return true
			}
		}
		return false
	}, 10*time.Second, time.Millisecond, "no span of the refused request")
	return reason
}

func (g *routerGateway) noSession(t *testing.T) {
	t.Helper()
	select {
	case s := <-g.transport.opened:
		t.Fatalf("a session was opened for %s", s.stationKey)
	default:
	}
}

// A charge station with security profile 3 behind the router is checked against the
// trust of its tenant exactly like a direct connection: the certificate that the router
// asserts must chain to an anchor of the tenant of the asserted host, have the station id
// as its common name and not be revoked.
func TestRouterAdmitsSP3StationsWithTheTrustOfTheirTenant(t *testing.T) {
	pki := newStationPKI(t)
	g := newRouterGateway(t, nil,
		// nothing of this helps a charge station of a tenant
		server.WithFallbackTrustRoots(server.CertPoolOf(pki.root.Cert, pki.issuing.Cert, pki.tenantA.Cert, pki.tenantB.Cert)))
	g.reg.Add("a.example", sp3Station("org-a", "aaaa"))
	g.reg.Add("b.example", sp3Station("org-b", "bbbb"))
	g.reg.Trust["org-a"] = registry.NewTenantTrust("org-a", []*x509.Certificate{pki.tenantA.Cert},
		[]registry.RevokedCertificate{{IssuerFingerprint: registry.CertificateFingerprint(pki.tenantA.Cert), SerialNumber: "beef"}})
	g.reg.Trust["org-b"] = registry.NewTenantTrust("org-b", []*x509.Certificate{pki.tenantB.Cert}, nil)

	chainOfA := []*x509.Certificate{pki.tenantA.Cert, pki.issuing.Cert, pki.root.Cert}
	chainOfB := []*x509.Certificate{pki.tenantB.Cert, pki.issuing.Cert, pki.root.Cert}
	ofA := issue(t, pki.tenantA, server.CertSpec{CommonName: "CP001"}, chainOfA...)
	ofB := issue(t, pki.tenantB, server.CertSpec{CommonName: "CP001"}, chainOfB...)
	now := time.Now()

	cases := []struct {
		name    string
		changes []func(map[string]any)
		want    answer
	}{
		{"tenant A: its certificate", []func(map[string]any){presented(ofA)},
			answer{status: http.StatusSwitchingProtocols, stationKey: "aaaa.CP001"}},
		{"tenant A: its certificate without the chain",
			[]func(map[string]any){presented(issue(t, pki.tenantA, server.CertSpec{CommonName: "CP001"}))},
			answer{status: http.StatusSwitchingProtocols, stationKey: "aaaa.CP001"}},
		{"tenant A: the certificate of the station of tenant B", []func(map[string]any){presented(ofB)},
			answer{status: http.StatusUnauthorized, reason: "untrusted_chain"}},
		{"tenant A: a certificate of tenant B with the CA of tenant A asserted after it",
			[]func(map[string]any){presented(issue(t, pki.tenantB, server.CertSpec{CommonName: "CP001"}, append([]*x509.Certificate{pki.tenantA.Cert}, chainOfB...)...))},
			answer{status: http.StatusUnauthorized, reason: "untrusted_chain"}},
		{"tenant A: a certificate of the CA above the tenants",
			[]func(map[string]any){presented(issue(t, pki.issuing, server.CertSpec{CommonName: "CP001"}, pki.issuing.Cert, pki.root.Cert))},
			answer{status: http.StatusUnauthorized, reason: "untrusted_chain"}},
		{"tenant A: the anchor itself as the certificate",
			[]func(map[string]any){presented(&tls.Certificate{Certificate: [][]byte{pki.tenantA.Cert.Raw}})},
			answer{status: http.StatusUnauthorized, reason: "untrusted_chain"}},
		{"tenant B: its certificate", []func(map[string]any){claim("host", "b.example"), presented(ofB)},
			answer{status: http.StatusSwitchingProtocols, stationKey: "bbbb.CP001"}},
		{"tenant B: the certificate of the station of tenant A", []func(map[string]any){claim("host", "b.example"), presented(ofA)},
			answer{status: http.StatusUnauthorized, reason: "untrusted_chain"}},
		{"a revoked certificate",
			[]func(map[string]any){presented(issue(t, pki.tenantA, server.CertSpec{CommonName: "CP001", SerialNumber: big.NewInt(0xBEEF)}, chainOfA...))},
			answer{status: http.StatusUnauthorized, reason: "revoked"}},
		{"the certificate of another station",
			[]func(map[string]any){presented(issue(t, pki.tenantA, server.CertSpec{CommonName: "CP002"}, chainOfA...))},
			answer{status: http.StatusUnauthorized, reason: "bad_common_name"}},
		{"an expired certificate",
			[]func(map[string]any){presented(issue(t, pki.tenantA, server.CertSpec{CommonName: "CP001", NotBefore: now.Add(-time.Hour), NotAfter: now.Add(-time.Minute)}, chainOfA...))},
			answer{status: http.StatusUnauthorized, reason: "untrusted_chain"}},
		{"the certificate with security profile 2 asserted", []func(map[string]any){presented(ofA), claim("ocpp_sp", 2)},
			answer{status: http.StatusUnauthorized, reason: "asserted security profile is not 3"}},
		{"basic auth with the right password", nil,
			answer{status: http.StatusUnauthorized, reason: "asserted security profile is not 3"}},
		{"basic auth over TLS with the right password", []func(map[string]any){claim("ocpp_sp", 3)},
			answer{status: http.StatusUnauthorized, reason: "asserted auth is not cert"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := g.dial(t, routerRequest{
				cert:          g.router,
				assertions:    []string{g.assertion(t, tc.changes...)},
				authorization: basicAuth("CP001", "password"),
			})
			assert.Equal(t, tc.want, got)
			g.noSession(t)
		})
	}

	t.Run("the trust of the tenant cannot be looked up", func(t *testing.T) {
		g.reg.mu.Lock()
		g.reg.trustErr = errors.New("manager down")
		g.reg.mu.Unlock()
		defer func() {
			g.reg.mu.Lock()
			g.reg.trustErr = nil
			g.reg.mu.Unlock()
		}()
		got := g.dial(t, routerRequest{cert: g.router, assertions: []string{g.assertion(t, presented(ofA))}})
		assert.Equal(t, http.StatusInternalServerError, got.status)
		g.noSession(t)
	})
}

// Only a router with a client certificate of the router CA and an allowed identity is
// served: the URI SAN, a DNS SAN or the common name, exactly.
func TestRouterIdentityIsChecked(t *testing.T) {
	g := newRouterGateway(t, nil)
	g.reg.Add("a.example", sp2Station())
	otherCA := server.NewRootCA(t, server.CertSpec{CommonName: "Other CA"})

	cases := []struct {
		name string
		cert *tls.Certificate
		want answer
	}{
		{"URI SAN", routerClientCert(t, g.routerCA, "router-7", []string{routerURI}, nil), admitted("aaaa.CP001")},
		{"DNS SAN", routerClientCert(t, g.routerCA, "router-7", nil, []string{"other.example.com", routerDNS}), admitted("aaaa.CP001")},
		{"common name", routerClientCert(t, g.routerCA, routerCN, nil, nil), admitted("aaaa.CP001")},
		{"common name next to other SANs", routerClientCert(t, g.routerCA, routerCN, []string{"spiffe://example.org/other"}, []string{"x.example.com"}), admitted("aaaa.CP001")},
		{"another URI SAN", routerClientCert(t, g.routerCA, "router-7", []string{"spiffe://example.org/ocpp-router/x"}, nil),
			answer{status: http.StatusForbidden, reason: "identity_not_allowed"}},
		{"the DNS SAN in upper case", routerClientCert(t, g.routerCA, "router-7", nil, []string{strings.ToUpper(routerDNS)}),
			answer{status: http.StatusForbidden, reason: "identity_not_allowed"}},
		{"the common name in lower case", routerClientCert(t, g.routerCA, strings.ToLower(routerCN), nil, nil),
			answer{status: http.StatusForbidden, reason: "identity_not_allowed"}},
		{"the identity of an allowed router from another CA", routerClientCert(t, otherCA, "router-7", []string{routerURI}, nil), answer{}},
		{"no client certificate", nil, answer{}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := g.dial(t, routerRequest{cert: tc.cert, assertions: []string{g.assertion(t)}, authorization: basicAuth("CP001", "password")})
			assert.Equal(t, tc.want, got)
			if tc.want.status != http.StatusSwitchingProtocols {
				g.noSession(t)
			}
		})
	}

	// the handler alone refuses a connection without TLS: it never trusts a router that
	// the TLS handshake did not verify
	t.Run("router mode without TLS", func(t *testing.T) {
		plain := startGateway(t,
			server.WithTransport(g.transport),
			server.WithDeviceRegistry(g.reg),
			server.WithRouterMode(newTestVerifier(t, g.clock, g.signer), []string{routerURI}))
		header := http.Header{server.HeaderStationAssertion: {g.assertion(t)}}
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_, resp, err := dialStation(ctx, t, plain, "a.example", "CP001", "CP001", "password", header)
		require.Error(t, err)
		require.NotNil(t, resp)
		assert.Equal(t, http.StatusForbidden, resp.StatusCode)
		g.noSession(t)
	})
}

// admitted is the answer for a station that was admitted with the station key.
func admitted(stationKey string) answer {
	return answer{status: http.StatusSwitchingProtocols, stationKey: stationKey}
}

// sp2Station is the charge station CP001 of the tenant aaaa with security profile 2 and
// the password "password".
func sp2Station() *registry.ChargeStation {
	cs := tenantStation("aaaa", "CP001")
	cs.OrgId = "org-a"
	cs.SecurityProfile = registry.TLSWithBasicAuth
	return cs
}

// Without a valid station assertion of an allowed router the station is not admitted.
func TestRouterNeedsAValidStationAssertion(t *testing.T) {
	g := newRouterGateway(t, nil)
	g.reg.Add("a.example", sp2Station())
	stranger := newAssertionSigner(t, "key-1")
	password := basicAuth("CP001", "password")

	cases := []struct {
		name       string
		assertions func(t *testing.T) []string
		stationId  string
		want       answer
	}{
		{"valid", func(t *testing.T) []string { return []string{g.assertion(t)} }, "", admitted("aaaa.CP001")},
		{"no assertion", func(*testing.T) []string { return nil }, "", answer{status: http.StatusUnauthorized, reason: "assertion_missing"}},
		{"an empty assertion", func(*testing.T) []string { return []string{""} }, "", answer{status: http.StatusUnauthorized, reason: "assertion_missing"}},
		{"two assertions", func(t *testing.T) []string { return []string{g.assertion(t), g.assertion(t)} }, "",
			answer{status: http.StatusUnauthorized, reason: "assertion_invalid"}},
		{"not a JWS", func(*testing.T) []string { return []string{"router-says-ok"} }, "", answer{status: http.StatusUnauthorized, reason: "assertion_invalid"}},
		{"signed by an unknown key", func(t *testing.T) []string {
			return []string{stranger.Sign(t, assertionClaims(t, g.clock.Now()))}
		}, "", answer{status: http.StatusUnauthorized, reason: "assertion_invalid"}},
		{"of an unknown issuer", func(t *testing.T) []string { return []string{g.assertion(t, claim("iss", "router-9"))} }, "",
			answer{status: http.StatusUnauthorized, reason: "assertion_invalid"}},
		{"for another audience", func(t *testing.T) []string { return []string{g.assertion(t, claim("aud", "maeve"))} }, "",
			answer{status: http.StatusUnauthorized, reason: "assertion_invalid"}},
		{"expired", func(t *testing.T) []string {
			return []string{g.assertion(t, claim("iat", g.clock.Now().Add(-time.Minute).Unix()), claim("exp", g.clock.Now().Add(-10*time.Second).Unix()))}
		}, "", answer{status: http.StatusUnauthorized, reason: "assertion_invalid"}},
		{"for another station", func(t *testing.T) []string { return []string{g.assertion(t, claim("sub", "CP002"))} }, "",
			answer{status: http.StatusUnauthorized, reason: "assertion_subject_mismatch"}},
		{"for the station id in another case", func(t *testing.T) []string { return []string{g.assertion(t, claim("sub", "cp001"))} }, "",
			answer{status: http.StatusUnauthorized, reason: "assertion_subject_mismatch"}},
		{"for the station key", func(t *testing.T) []string { return []string{g.assertion(t, claim("sub", "aaaa.CP001"))} }, "",
			answer{status: http.StatusUnauthorized, reason: "assertion_subject_mismatch"}},
		{"for CP001 on the path of CP002", func(t *testing.T) []string { return []string{g.assertion(t)} }, "CP002",
			answer{status: http.StatusUnauthorized, reason: "assertion_subject_mismatch"}},
		{"of an unknown host", func(t *testing.T) []string { return []string{g.assertion(t, claim("host", "c.example"))} }, "",
			answer{status: http.StatusNotFound}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := g.dial(t, routerRequest{cert: g.router, assertions: tc.assertions(t), stationId: tc.stationId, authorization: password})
			assert.Equal(t, tc.want, got)
			if tc.want.status != http.StatusSwitchingProtocols {
				g.noSession(t)
			}
		})
	}

	t.Run("an assertion is accepted once", func(t *testing.T) {
		assertion := g.assertion(t)
		assert.Equal(t, admitted("aaaa.CP001"), g.dial(t, routerRequest{cert: g.router, assertions: []string{assertion}, authorization: password}))
		assert.Equal(t, answer{status: http.StatusUnauthorized, reason: "assertion_replayed"},
			g.dial(t, routerRequest{cert: g.router, assertions: []string{assertion}, authorization: password}))
		g.noSession(t)
	})
}

// While the keys of the routers cannot be loaded, and while the replay cache is full, the
// router gets 503 and can try again later.
func TestRouterIsAskedToTryAgainLater(t *testing.T) {
	t.Run("no keys", func(t *testing.T) {
		verifier, err := server.NewAssertionVerifier(server.AssertionVerifierConfig{Keys: failingKeys{}, Issuers: []string{"router-1"}})
		require.NoError(t, err)
		g := newRouterGateway(t, verifier)
		g.reg.Add("a.example", sp2Station())
		got := g.dial(t, routerRequest{cert: g.router, assertions: []string{g.assertion(t)}, authorization: basicAuth("CP001", "password")})
		assert.Equal(t, answer{status: http.StatusServiceUnavailable, reason: "router_keys_unavailable"}, got)
		g.noSession(t)
	})

	t.Run("a full replay cache", func(t *testing.T) {
		clock := &testClock{now: time.Now()}
		signer := newAssertionSigner(t, "key-1")
		keys, err := server.ParseAssertionKeys(keySet(t, signer.JWK()))
		require.NoError(t, err)
		verifier, err := server.NewAssertionVerifier(server.AssertionVerifierConfig{Keys: keys, Issuers: []string{"router-1"}, ReplayCacheSize: 1, Now: clock.Now})
		require.NoError(t, err)
		g := newRouterGateway(t, verifier)
		g.signer, g.clock = signer, clock
		g.reg.Add("a.example", sp2Station())

		password := basicAuth("CP001", "password")
		assert.Equal(t, admitted("aaaa.CP001"), g.dial(t, routerRequest{cert: g.router, assertions: []string{g.assertion(t)}, authorization: password}))
		assert.Equal(t, answer{status: http.StatusServiceUnavailable, reason: "assertion_replay_cache_full"},
			g.dial(t, routerRequest{cert: g.router, assertions: []string{g.assertion(t)}, authorization: password}))
		g.noSession(t)
	})
}

// Stations with a password: the router forwards the Authorization header, which the
// gateway checks, and the asserted transport must fit the security profile.
func TestRouterChecksStationsWithAPassword(t *testing.T) {
	g := newRouterGateway(t, nil)
	g.reg.Add("a.example", sp2Station())
	g.reg.Add("b.example", tenantStation("bbbb", "CP001"))
	pki := newStationPKI(t)
	cert := issue(t, pki.tenantA, server.CertSpec{CommonName: "CP001"})

	cases := []struct {
		name          string
		changes       []func(map[string]any)
		authorization string
		want          answer
	}{
		{"SP2: TLS to the router (ocpp_sp 2) and the password", nil, basicAuth("CP001", "password"), admitted("aaaa.CP001")},
		{"SP2: ocpp_sp 3 and the password", []func(map[string]any){claim("ocpp_sp", 3)}, basicAuth("CP001", "password"), admitted("aaaa.CP001")},
		{"SP2: no TLS to the router (ocpp_sp 1)", []func(map[string]any){claim("ocpp_sp", 1)}, basicAuth("CP001", "password"),
			answer{status: http.StatusUnauthorized, reason: "asserted transport has no tls"}},
		{"SP2: a wrong password", nil, basicAuth("CP001", "wrong"), answer{status: http.StatusUnauthorized, reason: "invalid password"}},
		{"SP2: the username of another station", nil, basicAuth("CP002", "password"), answer{status: http.StatusUnauthorized, reason: "invalid username"}},
		{"SP2: no Authorization header", nil, "", answer{status: http.StatusUnauthorized, reason: "no basic auth"}},
		{"SP2: a client certificate asserted", []func(map[string]any){presented(cert), claim("ocpp_sp", 2)}, basicAuth("CP001", "password"),
			answer{status: http.StatusUnauthorized, reason: "asserted auth is not basic"}},
		{"SP1: ocpp_sp 1 and the password", []func(map[string]any){claim("host", "b.example"), claim("ocpp_sp", 1)}, basicAuth("CP001", "password"), admitted("bbbb.CP001")},
		{"SP1: ocpp_sp 2 and the password", []func(map[string]any){claim("host", "b.example")}, basicAuth("CP001", "password"), admitted("bbbb.CP001")},
		{"SP1: a wrong password", []func(map[string]any){claim("host", "b.example"), claim("ocpp_sp", 1)}, basicAuth("CP001", "wrong"),
			answer{status: http.StatusUnauthorized, reason: "invalid password"}},
		{"SP1: a client certificate asserted", []func(map[string]any){claim("host", "b.example"), presented(cert)}, basicAuth("CP001", "password"),
			answer{status: http.StatusUnauthorized, reason: "asserted auth is not basic"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := g.dial(t, routerRequest{cert: g.router, assertions: []string{g.assertion(t, tc.changes...)}, authorization: tc.authorization})
			assert.Equal(t, tc.want, got)
			if tc.want.status != http.StatusSwitchingProtocols {
				g.noSession(t)
			}
		})
	}
}

// A station that onboards through the router is admitted with the onboarding password and
// recorded with the asserted transport; a connection without a password and a client
// certificate do not onboard a station through the router.
func TestRouterOnboarding(t *testing.T) {
	g := newRouterGateway(t, nil)
	g.reg.Add("a.example", unregisteredStation("CP001", true, onboardingPasswordHash))
	pki := newStationPKI(t)

	cases := []struct {
		name          string
		changes       []func(map[string]any)
		authorization string
		want          answer
		recorded      *registry.OnboardingConnection
	}{
		{"onboarding password over TLS", nil, basicAuth("anyone", "onboarding"), admitted("aaaa.CP001"),
			&registry.OnboardingConnection{Host: "a.example", ClientId: "CP001", Transport: "wss", Credential: "onboarding_password"}},
		{"onboarding password without TLS", []func(map[string]any){claim("ocpp_sp", 1)}, basicAuth("anyone", "onboarding"), admitted("aaaa.CP001"),
			&registry.OnboardingConnection{Host: "a.example", ClientId: "CP001", Transport: "ws", Credential: "onboarding_password"}},
		{"no password without TLS (open SP1 of the tenant)", []func(map[string]any){claim("ocpp_sp", 1)}, "",
			answer{status: http.StatusUnauthorized, reason: "no basic auth"}, nil},
		{"a wrong password", nil, basicAuth("anyone", "wrong"), answer{status: http.StatusUnauthorized, reason: "invalid password"}, nil},
		{"a client certificate", []func(map[string]any){presented(issue(t, pki.tenantA, server.CertSpec{CommonName: "CP001"}))}, basicAuth("anyone", "onboarding"),
			answer{status: http.StatusUnauthorized, reason: "asserted auth is not basic"}, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			before := len(g.reg.OnboardingConnections())
			got := g.dial(t, routerRequest{cert: g.router, assertions: []string{g.assertion(t, tc.changes...)}, authorization: tc.authorization})
			assert.Equal(t, tc.want, got)
			recorded := g.reg.OnboardingConnections()[before:]
			if tc.recorded == nil {
				assert.Empty(t, recorded)
				g.noSession(t)
			} else {
				assert.Equal(t, []registry.OnboardingConnection{*tc.recorded}, recorded)
			}
		})
	}
}

// The router listener takes the tenant from the asserted host, the certificate from the
// assertion, and the address from the connection: neither the Host header nor a proxy
// header is read, also when the handler was given trusted proxies.
func TestRouterListenerIgnoresTheHostAndTheProxyHeaders(t *testing.T) {
	pki := newStationPKI(t)
	g := newRouterGateway(t, nil,
		server.WithTrustedProxies([]netip.Prefix{netip.MustParsePrefix("0.0.0.0/0"), netip.MustParsePrefix("::/0")}))
	g.reg.Add("a.example", sp3Station("org-a", "aaaa"))
	g.reg.Add("b.example", sp3Station("org-b", "bbbb"))
	g.reg.Trust["org-a"] = registry.NewTenantTrust("org-a", []*x509.Certificate{pki.tenantA.Cert}, nil)
	g.reg.Trust["org-b"] = registry.NewTenantTrust("org-b", []*x509.Certificate{pki.tenantB.Cert}, nil)
	ofA := issue(t, pki.tenantA, server.CertSpec{CommonName: "CP001"})
	ofB := issue(t, pki.tenantB, server.CertSpec{CommonName: "CP001"})

	proxyHeaders := http.Header{
		"X-Forwarded-Proto":            {"https"},
		"X-Forwarded-For":              {"203.0.113.9"},
		"X-Client-Cert":                {server.HeaderValueOf(ofB.Leaf)},
		"X-Client-Cert-Present":        {"true"},
		"X-Client-Cert-Chain-Verified": {"true"},
	}

	t.Run("the asserted host and certificate count", func(t *testing.T) {
		var remoteAddr string
		got := g.dial(t, routerRequest{
			cert:       g.router,
			assertions: []string{g.assertion(t, presented(ofA))},
			host:       "b.example",
			header:     proxyHeaders,
			whileOpen: func(session *fakeSession) {
				select {
				case ev := <-session.events:
					remoteAddr = ev.RemoteAddr
				case <-time.After(10 * time.Second):
					t.Error("no connected event")
				}
			},
		})
		assert.Equal(t, admitted("aaaa.CP001"), got)
		host, _, err := net.SplitHostPort(remoteAddr)
		require.NoError(t, err)
		assert.Equal(t, "127.0.0.1", host, "the address of the router, not X-Forwarded-For")
	})

	t.Run("a certificate in the proxy headers does not admit a station", func(t *testing.T) {
		got := g.dial(t, routerRequest{
			cert:       g.router,
			assertions: []string{g.assertion(t, claim("host", "b.example"), claim("ocpp_sp", 3))},
			header:     proxyHeaders,
		})
		assert.Equal(t, answer{status: http.StatusUnauthorized, reason: "asserted auth is not cert"}, got)
		g.noSession(t)
	})
}

// The listeners that charge stations connect to never read the assertion header: it
// neither replaces TLS nor a client certificate, nor the Host header.
func TestStationListenersIgnoreTheStationAssertion(t *testing.T) {
	pki := newStationPKI(t)
	signer := newAssertionSigner(t, "key-1")
	claims := func(changes ...func(map[string]any)) http.Header {
		c := assertionClaims(t, time.Now())
		for _, change := range changes {
			change(c)
		}
		return http.Header{server.HeaderStationAssertion: {signer.Sign(t, c)}}
	}
	ofA := issue(t, pki.tenantA, server.CertSpec{CommonName: "CP001"})

	g := newCertGateway(t)
	g.reg.Add("a.example", sp2Station())
	g.reg.Add("b.example", sp3Station("org-b", "bbbb"))
	g.reg.Trust["org-b"] = registry.NewTenantTrust("org-b", []*x509.Certificate{pki.tenantA.Cert}, nil)

	t.Run("no TLS for a station with security profile 2", func(t *testing.T) {
		header := claims(claim("ocpp_sp", 3))
		header.Set("Authorization", basicAuth("CP001", "password"))
		assert.Equal(t, answer{status: http.StatusUnauthorized, reason: "no tls for secured transport"}, g.dialPlain(t, "a.example", header))
		g.noSession(t)
	})

	t.Run("no client certificate for a station with security profile 3", func(t *testing.T) {
		header := claims(claim("host", "b.example"), presented(ofA))
		assert.Equal(t, answer{status: http.StatusUnauthorized, reason: "no_client_certificate"}, g.dialTLS(t, "b.example", nil, header))
		g.noSession(t)
	})

	t.Run("the Host header names the tenant", func(t *testing.T) {
		header := claims(claim("host", "b.example"), presented(ofA))
		header.Set("Authorization", basicAuth("CP001", "password"))
		// a.example: the station with security profile 2, admitted with its password
		assert.Equal(t, admitted("aaaa.CP001"), g.dialTLS(t, "a.example", nil, header))
	})

	for _, span := range g.spans.GetSpans() {
		for _, attr := range span.Attributes {
			assert.NotEqual(t, "proxy.router", string(attr.Key))
		}
	}
}

// The span of an admitted station names the router, the issuer and the id of the
// assertion; the log of a refusal names the reason and never has the assertion, the
// password or the certificate.
func TestRouterSpanAndLog(t *testing.T) {
	pki := newStationPKI(t)
	g := newRouterGateway(t, nil)
	g.reg.Add("a.example", sp2Station())
	g.reg.Add("b.example", sp3Station("org-b", "bbbb"))
	g.reg.Trust["org-b"] = registry.NewTenantTrust("org-b", []*x509.Certificate{pki.tenantB.Cert}, nil)

	t.Run("span", func(t *testing.T) {
		jti := newJti(t)
		require.Equal(t, admitted("aaaa.CP001"), g.dial(t, routerRequest{
			cert:          g.router,
			assertions:    []string{g.assertion(t, claim("jti", jti))},
			authorization: basicAuth("CP001", "password"),
		}))
		// the span of an admitted station ends when it is connected, before it has the
		// name of its route
		var attrs map[string]any
		require.Eventually(t, func() bool {
			for _, span := range g.spans.GetSpans() {
				attrs = map[string]any{}
				for _, attr := range span.Attributes {
					attrs[string(attr.Key)] = attr.Value.AsInterface()
				}
				if attrs["router.jti"] == jti {
					return true
				}
			}
			return false
		}, 10*time.Second, time.Millisecond)
		assert.Equal(t, true, attrs["proxy.router"])
		assert.Equal(t, routerURI, attrs["router.identity"])
		assert.Equal(t, "router-1", attrs["router.iss"])
		assert.Equal(t, int64(2), attrs["router.ocpp_sp"])
		assert.Equal(t, "basic", attrs["router.auth"])
		assert.Equal(t, "a.example", attrs["net.host.name"])
		assert.NotContains(t, attrs, "auth.failure_reason")
	})

	ofA := issue(t, pki.tenantA, server.CertSpec{CommonName: "CP001"}, pki.tenantA.Cert)
	cases := []struct {
		name          string
		assertion     func(t *testing.T) string
		authorization string
		reason        string
	}{
		{"a wrong password", func(t *testing.T) string { return g.assertion(t) }, basicAuth("CP001", "s3cret-wrong"), "invalid password"},
		{"a bad signature", func(t *testing.T) string {
			return newAssertionSigner(t, "key-1").Sign(t, assertionClaims(t, g.clock.Now()))
		}, basicAuth("CP001", "s3cret-wrong"), "assertion_invalid"},
		{"another station", func(t *testing.T) string { return g.assertion(t, claim("sub", "CP009")) }, basicAuth("CP001", "s3cret-wrong"), "assertion_subject_mismatch"},
		{"an untrusted certificate", func(t *testing.T) string { return g.assertion(t, claim("host", "b.example"), presented(ofA)) },
			basicAuth("CP001", "s3cret-wrong"), "untrusted_chain"},
	}
	for _, tc := range cases {
		t.Run("log: "+tc.name, func(t *testing.T) {
			logged := captureLog(t)
			assertion := tc.assertion(t)
			got := g.dial(t, routerRequest{cert: g.router, assertions: []string{assertion}, authorization: tc.authorization})
			require.Equal(t, http.StatusUnauthorized, got.status)
			assert.Equal(t, tc.reason, got.reason)

			all := logged.String()
			assert.NotEmpty(t, all)
			for _, part := range strings.Split(assertion, ".") {
				assert.NotContains(t, all, part[:32], "a part of the assertion is in the log")
			}
			assert.NotContains(t, all, strings.TrimPrefix(tc.authorization, "Basic "))
			assert.NotContains(t, all, "s3cret-wrong")
			assert.NotContains(t, all, "CERTIFICATE")
			for _, der := range ofA.Certificate {
				assert.NotContains(t, all, base64.StdEncoding.EncodeToString(der)[:48])
				assert.NotContains(t, strings.ToLower(all), hex.EncodeToString(der)[:48])
			}
		})
	}
}

// The station that a router connects uses the topics of its station key, as a station that
// connects directly does.
func TestRouterStationUsesTheTopicsOfItsStationKey(t *testing.T) {
	pki := newStationPKI(t)
	subscribed := make(chan brokerEvent, 16)
	_, addr := startBroker(t, &brokerHook{subscribed: subscribed})

	reg := registry.NewMockRegistry()
	reg.Add("a.example", sp3Station("org-a", "aaaa"))
	reg.Trust["org-a"] = registry.NewTenantTrust("org-a", []*x509.Certificate{pki.tenantA.Cert}, nil)
	g := &routerGateway{
		routerCA: server.NewRootCA(t, server.CertSpec{CommonName: "Router CA"}),
		signer:   newAssertionSigner(t, "key-1"),
		clock:    &testClock{now: time.Now()},
	}
	g.router = routerClientCert(t, g.routerCA, "router-7", []string{routerURI}, nil)
	srv := serveGateway(t, server.RouterTLSConfig(server.CertPoolOf(g.routerCA.Cert)),
		server.WithMqttBrokerUrl(addr),
		server.WithMqttTopicPrefix("cs"),
		server.WithDeviceRegistry(reg),
		server.WithRouterMode(newTestVerifier(t, g.clock, g.signer), []string{routerURI}))

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	rootCAs := x509.NewCertPool()
	rootCAs.AddCert(srv.Certificate())
	transport := &http.Transport{
		TLSClientConfig: &tls.Config{RootCAs: rootCAs, ServerName: "example.com", Certificates: []tls.Certificate{*g.router}},
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			var dialer net.Dialer
			return dialer.DialContext(ctx, network, srv.Listener.Addr().String())
		},
	}
	defer transport.CloseIdleConnections()
	conn, _, err := websocket.Dial(ctx, "wss://gateway.example.com/ws/CP001", &websocket.DialOptions{
		HTTPClient:   &http.Client{Transport: transport},
		Subprotocols: []string{"ocpp2.0.1"},
		HTTPHeader: http.Header{server.HeaderStationAssertion: {
			g.assertion(t, presented(issue(t, pki.tenantA, server.CertSpec{CommonName: "CP001"}, pki.tenantA.Cert))),
		}},
	})
	require.NoError(t, err)
	defer func() {
		_ = conn.Close(websocket.StatusNormalClosure, "OK")
	}()

	select {
	case subscription := <-subscribed:
		assert.Equal(t, brokerEvent{clientId: "aaaa.CP001", topic: "cs/out/ocpp2.0.1/aaaa.CP001"}, subscription)
	case <-ctx.Done():
		t.Fatal("the gateway did not subscribe to the topic of the station")
	}
}

func TestRouterModeNeedsAVerifierAndRouterNames(t *testing.T) {
	clock := newTestClock()
	verifier := newTestVerifier(t, clock, newAssertionSigner(t, "key-1"))
	reg := registry.NewMockRegistry()
	assert.Panics(t, func() {
		server.NewWebsocketHandler(server.WithDeviceRegistry(reg), server.WithTransport(&fakeTransport{}), server.WithRouterMode(nil, []string{routerURI}))
	})
	assert.Panics(t, func() {
		server.NewWebsocketHandler(server.WithDeviceRegistry(reg), server.WithTransport(&fakeTransport{}), server.WithRouterMode(verifier, []string{""}))
	})
}

func TestRouterTLSConfig(t *testing.T) {
	pool := x509.NewCertPool()
	cert := tls.Certificate{Certificate: [][]byte{{1}}}
	config := server.RouterTLSConfig(pool, cert)
	assert.Equal(t, tls.RequireAndVerifyClientCert, config.ClientAuth)
	assert.Same(t, pool, config.ClientCAs)
	assert.Equal(t, uint16(tls.VersionTLS12), config.MinVersion)
	assert.Equal(t, []tls.Certificate{cert}, config.Certificates)
}
