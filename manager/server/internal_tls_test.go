// SPDX-License-Identifier: Apache-2.0

package server_test

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/thoughtworks/maeve-csms/manager/config"
	"github.com/thoughtworks/maeve-csms/manager/controlplane"
	"github.com/thoughtworks/maeve-csms/manager/pki/pkitest"
	"github.com/thoughtworks/maeve-csms/manager/server"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/store/inmemory"
	"github.com/thoughtworks/maeve-csms/manager/tenancy"
	"github.com/thoughtworks/maeve-csms/manager/testutil"
	"go.opentelemetry.io/otel/attribute"
	tracesdk "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"golang.org/x/exp/slog"
	"k8s.io/utils/clock"
	clocktesting "k8s.io/utils/clock/testing"
)

// gatewayIdentity is the identity of the gateway in the tests: the URI SAN of its client
// certificate.
const gatewayIdentity = "spiffe://example.org/maeve-gateway"

// forbiddenBody is the answer of the internal API to a caller that is not the gateway.
const forbiddenBody = `{"status":"Forbidden","error":"client certificate required"}`

// internalPKI holds the CAs of the tests of the internal listener with TLS and the
// directory of its files: one CA signs the server certificates of the listener, one the
// client certificates of the gateway, and the listener does not trust the third.
type internalPKI struct {
	dir      string
	serverCA *pkitest.Certificate
	clientCA *pkitest.Certificate
	otherCA  *pkitest.Certificate
}

func newInternalPKI(t *testing.T) *internalPKI {
	t.Helper()
	p := &internalPKI{
		dir:      t.TempDir(),
		serverCA: pkitest.NewRoot(t, "Internal Server CA"),
		clientCA: pkitest.NewRoot(t, "Internal Client CA"),
		otherCA:  pkitest.NewRoot(t, "Other CA"),
	}
	writeTestFile(t, p.clientCAFile(), p.clientCA.Pem)
	return p
}

func (p *internalPKI) certFile() string     { return filepath.Join(p.dir, "manager-internal.pem") }
func (p *internalPKI) keyFile() string      { return filepath.Join(p.dir, "manager-internal.key") }
func (p *internalPKI) clientCAFile() string { return filepath.Join(p.dir, "internal-ca.pem") }

// settings returns the settings of the listener with the files of p and the names.
func (p *internalPKI) settings(names ...string) config.InternalTLSSettings {
	return config.InternalTLSSettings{
		CertFile:           p.certFile(),
		KeyFile:            p.keyFile(),
		ClientCAFiles:      []string{p.clientCAFile()},
		GatewayClientNames: names,
	}
}

// newServerCertificate returns a server certificate of the listener for 127.0.0.1.
func (p *internalPKI) newServerCertificate(t *testing.T) *pkitest.Certificate {
	t.Helper()
	return p.serverCA.NewLeaf(t, "manager", pkitest.Template(func(c *x509.Certificate) {
		c.IPAddresses = []net.IP{net.IPv4(127, 0, 0, 1)}
		c.DNSNames = []string{"manager", "localhost"}
	}))
}

// writeServerCertificate writes the certificate and its key to the files of the listener.
func (p *internalPKI) writeServerCertificate(t *testing.T, cert *pkitest.Certificate) {
	t.Helper()
	writeTestFile(t, p.certFile(), cert.Pem)
	writeTestFile(t, p.keyFile(), keyPEM(t, cert.Key))
}

// serverRoots returns the pool that the clients verify the listener with.
func (p *internalPKI) serverRoots() *x509.CertPool {
	roots := x509.NewCertPool()
	roots.AddCert(p.serverCA.Cert)
	return roots
}

// newClientCertificate returns a client certificate that ca signed, with the common
// name, the URI SANs and the DNS SANs.
func newClientCertificate(t *testing.T, ca *pkitest.Certificate, commonName string, uris, dnsNames []string) *pkitest.Certificate {
	t.Helper()
	return ca.NewLeaf(t, commonName, pkitest.Template(func(c *x509.Certificate) {
		c.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}
		c.DNSNames = dnsNames
		c.URIs = nil
		for _, uri := range uris {
			parsed, err := url.Parse(uri)
			require.NoError(t, err)
			c.URIs = append(c.URIs, parsed)
		}
	}))
}

func keyPEM(t *testing.T, key *ecdsa.PrivateKey) string {
	t.Helper()
	der, err := x509.MarshalPKCS8PrivateKey(key)
	require.NoError(t, err)
	return string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))
}

func writeTestFile(t *testing.T, name, content string) {
	t.Helper()
	require.NoError(t, os.WriteFile(name, []byte(content), 0o600))
}

// tlsClient returns a client that verifies the listener with roots and always presents
// cert, also when the listener does not name its CA (nil presents no certificate). It
// opens a connection, and so makes a TLS handshake, for every request.
func tlsClient(roots *x509.CertPool, cert *pkitest.Certificate) *http.Client {
	tlsConfig := &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}
	if cert != nil {
		tlsConfig.GetClientCertificate = func(*tls.CertificateRequestInfo) (*tls.Certificate, error) {
			return &tls.Certificate{Certificate: [][]byte{cert.Cert.Raw}, PrivateKey: cert.Key, Leaf: cert.Cert}, nil
		}
	}
	return &http.Client{
		Timeout:   10 * time.Second,
		Transport: &http.Transport{TLSClientConfig: tlsConfig, DisableKeepAlives: true},
	}
}

// startInternalListener starts a listener on a free port of 127.0.0.1 that serves the
// handler with the TLS config, and returns its base URL.
func startInternalListener(t *testing.T, tlsConfig *tls.Config, handler http.Handler) string {
	t.Helper()
	srv := server.New("internal", "127.0.0.1:0", tlsConfig, handler)
	errCh := make(chan error, 1)
	srv.Start(errCh)
	select {
	case err := <-errCh:
		require.NoError(t, err)
	default:
	}
	require.NotEmpty(t, srv.Addr())
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Stop(ctx)
	})
	return "https://" + srv.Addr()
}

// newInternalTLSHandler returns the handler of the internal listener of a multi-tenant
// manager with the tenant A, its charge station CP001 and internal TLS, and the platform
// that mints the tokens of the control plane.
func newInternalTLSHandler(t *testing.T, settings config.InternalTLSSettings) (http.Handler, *testutil.Platform) {
	t.Helper()
	engine := inmemory.NewStore(clock.RealClock{})
	require.NoError(t, engine.PutTenant(context.Background(), &store.Tenant{
		OrgId: orgA, Path: store.OrgPathLabel(orgA), Slug: "tenant-aaaa", OrgKey: "aaaa", Hostnames: []string{"a.example.com"},
	}))
	require.NoError(t, engine.SetChargeStationAuth(context.Background(), "aaaa.CP001", &store.ChargeStationAuth{
		SecurityProfile:      store.TLSWithBasicAuth,
		Base64SHA256Password: "c2VjcmV0",
		OrgId:                orgA,
	}))

	platform, verifier := newPlatformVerifier(t)
	resolver := &tenancy.Resolver{Mode: tenancy.ModeMulti, Tenants: engine, Stations: engine, DefaultOrgId: store.LegacyOrgId}
	handler := server.NewInternalHandler(server.InternalDeps{
		Resolver: resolver,
		Engine:   engine,
		Verifier: verifier,
		Scoper:   scoperOf(resolver),
		Settings: config.ApiSettings{InternalTLS: &settings},
	})
	return handler, platform
}

const stationAuthOfCP001 = "/_internal/v1/station-auth?host=a.example.com&stationId=CP001"

func TestInternalApiAnswersOnlyTheGatewayOverTLS(t *testing.T) {
	p := newInternalPKI(t)
	p.writeServerCertificate(t, p.newServerCertificate(t))
	settings := p.settings(gatewayIdentity, "gateway.internal.example", "maeve-gateway")
	tlsConfig, err := server.NewInternalTLSConfig(settings)
	require.NoError(t, err)
	handler, _ := newInternalTLSHandler(t, settings)
	base := startInternalListener(t, tlsConfig, handler)

	gateway := newClientCertificate(t, p.clientCA, "gateway", []string{gatewayIdentity}, nil)

	t.Run("the gateway with its URI SAN", func(t *testing.T) {
		resp, err := tlsClient(p.serverRoots(), gateway).Get(base + stationAuthOfCP001)
		require.NoError(t, err)
		defer func() { _ = resp.Body.Close() }()
		assert.Equal(t, http.StatusOK, resp.StatusCode)
		assert.JSONEq(t, `{
			"orgId": "`+orgA+`",
			"orgKey": "aaaa",
			"stationKey": "aaaa.CP001",
			"tenantStatus": "active",
			"securityProfile": 1,
			"base64SHA256Password": "c2VjcmV0",
			"invalidUsernameAllowed": false,
			"acceptedCertOrgNames": []
		}`, readBody(t, resp))
		assert.Equal(t, uint16(tls.VersionTLS13), resp.TLS.Version)
	})

	t.Run("the gateway with its DNS SAN or its common name", func(t *testing.T) {
		for _, cert := range []*pkitest.Certificate{
			newClientCertificate(t, p.clientCA, "gateway", nil, []string{"gateway.internal.example"}),
			newClientCertificate(t, p.clientCA, "maeve-gateway", nil, nil),
		} {
			resp, err := tlsClient(p.serverRoots(), cert).Get(base + stationAuthOfCP001)
			require.NoError(t, err)
			_ = resp.Body.Close()
			assert.Equal(t, http.StatusOK, resp.StatusCode, cert.Cert.Subject.CommonName)
		}
	})

	t.Run("no client certificate", func(t *testing.T) {
		for _, target := range []string{stationAuthOfCP001, "/_internal/v1/certificates/unknown",
			"/_internal/v1/tenants/" + orgA + "/trust", "/_internal/v1/no-such-path", "/_internal/v1"} {
			resp, err := tlsClient(p.serverRoots(), nil).Get(base + target)
			require.NoError(t, err)
			assert.Equal(t, http.StatusForbidden, resp.StatusCode, target)
			assert.Equal(t, "application/json", resp.Header.Get("Content-Type"), target)
			assert.JSONEq(t, forbiddenBody, readBody(t, resp), target)
		}
	})

	t.Run("a certificate that the listener does not trust", func(t *testing.T) {
		// the identity is the one of the gateway, the CA is not
		cert := newClientCertificate(t, p.otherCA, "gateway", []string{gatewayIdentity}, nil)
		resp, err := tlsClient(p.serverRoots(), cert).Get(base + stationAuthOfCP001)
		// the handshake verifies a certificate that is given, and fails; if it ever let
		// the certificate through, the request would have no verified chain
		if err == nil {
			defer func() { _ = resp.Body.Close() }()
			assert.NotEqual(t, http.StatusOK, resp.StatusCode)
			return
		}
		assert.ErrorContains(t, err, "certificate")
	})

	t.Run("a trusted certificate with another identity", func(t *testing.T) {
		for _, cert := range []*pkitest.Certificate{
			newClientCertificate(t, p.clientCA, "gateway", []string{"spiffe://example.org/other"}, []string{"other.example"}),
			// exact: not in another case, not a longer name
			newClientCertificate(t, p.clientCA, "Maeve-Gateway", []string{"spiffe://example.org/Maeve-Gateway"}, nil),
			newClientCertificate(t, p.clientCA, "maeve-gateway-2", []string{gatewayIdentity + "-2"}, []string{"x.gateway.internal.example"}),
		} {
			resp, err := tlsClient(p.serverRoots(), cert).Get(base + stationAuthOfCP001)
			require.NoError(t, err)
			assert.Equal(t, http.StatusForbidden, resp.StatusCode, cert.Cert.Subject.CommonName)
			assert.JSONEq(t, forbiddenBody, readBody(t, resp))
		}
	})

	t.Run("the server certificate is checked by the client", func(t *testing.T) {
		roots := x509.NewCertPool()
		roots.AddCert(p.otherCA.Cert)
		resp, err := tlsClient(roots, gateway).Get(base + stationAuthOfCP001)
		if err == nil {
			_ = resp.Body.Close()
		}
		require.Error(t, err)
	})
}

func TestInternalListenerWithTLSServesProbesAndThePlatformWithoutAClientCertificate(t *testing.T) {
	p := newInternalPKI(t)
	p.writeServerCertificate(t, p.newServerCertificate(t))
	settings := p.settings(gatewayIdentity)
	tlsConfig, err := server.NewInternalTLSConfig(settings)
	require.NoError(t, err)
	handler, platform := newInternalTLSHandler(t, settings)
	base := startInternalListener(t, tlsConfig, handler)
	client := tlsClient(p.serverRoots(), nil)

	for target, want := range map[string]int{
		"/health":           http.StatusOK,
		"/metrics":          http.StatusOK,
		"/api/openapi.json": http.StatusOK,
	} {
		resp, err := client.Get(base + target)
		require.NoError(t, err, target)
		_ = resp.Body.Close()
		assert.Equal(t, want, resp.StatusCode, target)
	}

	manifest := func(token string) int {
		req, err := http.NewRequest(http.MethodGet, base+controlplane.BasePath+"/manifest", nil)
		require.NoError(t, err)
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		resp, err := client.Do(req)
		require.NoError(t, err)
		_ = resp.Body.Close()
		return resp.StatusCode
	}
	// the control plane is authenticated by the token, never by a client certificate
	assert.Equal(t, http.StatusOK, manifest(serviceToken(platform, "svc:provisioner", tenancy.PermTenantManage)))
	assert.Equal(t, http.StatusUnauthorized, manifest(""))

	// a client certificate of the gateway does not open the control plane
	gateway := newClientCertificate(t, p.clientCA, "gateway", []string{gatewayIdentity}, nil)
	resp, err := tlsClient(p.serverRoots(), gateway).Get(base + controlplane.BasePath + "/manifest")
	require.NoError(t, err)
	_ = resp.Body.Close()
	assert.Equal(t, http.StatusUnauthorized, resp.StatusCode)
}

func TestInternalListenerServesARenewedCertificate(t *testing.T) {
	var logged bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logged, nil)))
	defer slog.SetDefault(previous)

	p := newInternalPKI(t)
	first := p.newServerCertificate(t)
	p.writeServerCertificate(t, first)
	fakeClock := clocktesting.NewFakePassiveClock(time.Now())
	tlsConfig, err := server.NewInternalTLSConfigWithClock(p.settings(gatewayIdentity), fakeClock, time.Minute)
	require.NoError(t, err)
	base := startInternalListener(t, tlsConfig, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	client := tlsClient(p.serverRoots(), nil)
	served := func() *big.Int {
		t.Helper()
		resp, err := client.Get(base + "/health")
		require.NoError(t, err)
		_ = resp.Body.Close()
		require.NotEmpty(t, resp.TLS.PeerCertificates)
		return resp.TLS.PeerCertificates[0].SerialNumber
	}
	advance := func(d time.Duration) { fakeClock.SetTime(fakeClock.Now().Add(d)) }

	assert.Equal(t, first.Cert.SerialNumber, served())

	second := p.newServerCertificate(t)
	p.writeServerCertificate(t, second)
	// the files are read at most once a minute
	advance(59 * time.Second)
	assert.Equal(t, first.Cert.SerialNumber, served())
	advance(time.Second)
	assert.Equal(t, second.Cert.SerialNumber, served())
	assert.Contains(t, logged.String(), "serving the renewed certificate of the internal listener")

	// a renewal that is half written: the certificate is new, the key is the old one
	third := p.newServerCertificate(t)
	writeTestFile(t, p.certFile(), third.Pem)
	advance(time.Minute)
	assert.Equal(t, second.Cert.SerialNumber, served())
	assert.Contains(t, logged.String(), "the certificate of the internal listener changed but cannot be used")
	// and done at the next check
	writeTestFile(t, p.keyFile(), keyPEM(t, third.Key))
	advance(time.Minute)
	assert.Equal(t, third.Cert.SerialNumber, served())

	// files that cannot be read or are not PEM never leave the listener without a
	// certificate
	writeTestFile(t, p.certFile(), "-----BEGIN CERTIFICATE-----\nnot base64\n")
	advance(time.Minute)
	assert.Equal(t, third.Cert.SerialNumber, served())
	require.NoError(t, os.Remove(p.certFile()))
	require.NoError(t, os.Remove(p.keyFile()))
	advance(time.Minute)
	assert.Equal(t, third.Cert.SerialNumber, served())
	assert.Contains(t, logged.String(), "reading the certificate of the internal listener again failed")

	// the log names the files, never what they hold
	assert.NotContains(t, logged.String(), "PRIVATE KEY")
	assert.NotContains(t, logged.String(), "BEGIN CERTIFICATE")
}

func TestNewInternalTLSConfig(t *testing.T) {
	p := newInternalPKI(t)
	p.writeServerCertificate(t, p.newServerCertificate(t))

	t.Run("verifies a client certificate when one is given, from TLS 1.2", func(t *testing.T) {
		tlsConfig, err := server.NewInternalTLSConfig(p.settings(gatewayIdentity))
		require.NoError(t, err)
		assert.Equal(t, uint16(tls.VersionTLS12), tlsConfig.MinVersion)
		assert.Equal(t, tls.VerifyClientCertIfGiven, tlsConfig.ClientAuth)
		require.NotNil(t, tlsConfig.ClientCAs)
		assert.True(t, tlsConfig.ClientCAs.Equal(func() *x509.CertPool {
			pool := x509.NewCertPool()
			pool.AddCert(p.clientCA.Cert)
			return pool
		}()))
		require.NotNil(t, tlsConfig.GetCertificate)
		assert.Empty(t, tlsConfig.Certificates)
	})

	other := p.newServerCertificate(t)
	otherKey := filepath.Join(p.dir, "other.key")
	writeTestFile(t, otherKey, keyPEM(t, other.Key))
	notPEM := filepath.Join(p.dir, "not-pem.txt")
	writeTestFile(t, notPEM, "not a certificate")
	missing := filepath.Join(p.dir, "missing.pem")

	for name, test := range map[string]struct {
		change  func(s *config.InternalTLSSettings)
		wantErr string
	}{
		"a certificate file that does not exist":       {func(s *config.InternalTLSSettings) { s.CertFile = missing }, "cert_file and key_file: reading the certificate"},
		"a key file that does not exist":               {func(s *config.InternalTLSSettings) { s.KeyFile = missing }, "cert_file and key_file: reading the key"},
		"a certificate file without a certificate":     {func(s *config.InternalTLSSettings) { s.CertFile = notPEM }, "cert_file and key_file"},
		"a key that is not the one of the certificate": {func(s *config.InternalTLSSettings) { s.KeyFile = otherKey }, "private key does not match public key"},
		"a client CA file that does not exist":         {func(s *config.InternalTLSSettings) { s.ClientCAFiles = append(s.ClientCAFiles, missing) }, "client_ca_files: reading " + missing},
		"a client CA file without a certificate":       {func(s *config.InternalTLSSettings) { s.ClientCAFiles = []string{notPEM} }, "client_ca_files: " + notPEM + " holds no PEM certificate"},
		"no client CA file":                            {func(s *config.InternalTLSSettings) { s.ClientCAFiles = nil }, "client_ca_files"},
	} {
		t.Run(name, func(t *testing.T) {
			settings := p.settings(gatewayIdentity)
			test.change(&settings)
			tlsConfig, err := server.NewInternalTLSConfig(settings)
			require.Error(t, err)
			assert.ErrorContains(t, err, "[api.internal_tls]")
			assert.ErrorContains(t, err, test.wantErr)
			assert.Nil(t, tlsConfig)
		})
	}
}

func TestRequireClientIdentity(t *testing.T) {
	ca := pkitest.NewRoot(t, "Internal Client CA")
	certificate := func(commonName string, uris, dnsNames []string) *x509.Certificate {
		return newClientCertificate(t, ca, commonName, uris, dnsNames).Cert
	}
	verified := func(cert *x509.Certificate) *tls.ConnectionState {
		return &tls.ConnectionState{
			PeerCertificates: []*x509.Certificate{cert},
			VerifiedChains:   [][]*x509.Certificate{{cert, ca.Cert}},
		}
	}
	allowed := []string{gatewayIdentity, "gateway.internal.example", "maeve-gateway"}

	for name, test := range map[string]struct {
		state        *tls.ConnectionState
		wantIdentity string
		wantReason   string
	}{
		"a request without TLS": {nil, "", "no_tls"},
		"no client certificate": {&tls.ConnectionState{}, "", "no_client_certificate"},
		"a chain that was not verified": {&tls.ConnectionState{
			PeerCertificates: []*x509.Certificate{certificate("maeve-gateway", []string{gatewayIdentity}, nil)},
		}, "", "unverified_client_certificate"},
		"the URI SAN":     {verified(certificate("gateway", []string{"spiffe://example.org/other", gatewayIdentity}, nil)), gatewayIdentity, ""},
		"the DNS SAN":     {verified(certificate("gateway", nil, []string{"gateway.internal.example"})), "gateway.internal.example", ""},
		"the common name": {verified(certificate("maeve-gateway", nil, nil)), "maeve-gateway", ""},
		"a URI SAN before a DNS SAN and the common name": {
			verified(certificate("maeve-gateway", []string{gatewayIdentity}, []string{"gateway.internal.example"})), gatewayIdentity, "",
		},
		"a DNS SAN before the common name": {
			verified(certificate("maeve-gateway", []string{"spiffe://example.org/other"}, []string{"gateway.internal.example"})), "gateway.internal.example", "",
		},
		"another identity": {
			verified(certificate("other", []string{"spiffe://example.org/other"}, []string{"other.example"})), "", "identity_not_allowed",
		},
		"an identity in another case": {
			verified(certificate("Maeve-Gateway", []string{"spiffe://Example.org/Maeve-Gateway"}, []string{"Gateway.Internal.Example"})), "", "identity_not_allowed",
		},
		"a certificate without any identity": {verified(certificate("", nil, nil)), "", "identity_not_allowed"},
	} {
		t.Run(name, func(t *testing.T) {
			recorder := tracetest.NewSpanRecorder()
			ctx, span := tracesdk.NewTracerProvider(tracesdk.WithSpanProcessor(recorder)).Tracer("test").Start(context.Background(), "request")
			req := httptest.NewRequest(http.MethodGet, "/_internal/v1/station-auth", nil).WithContext(ctx)
			req.TLS = test.state

			called := false
			handler := server.RequireClientIdentity(append(allowed, ""))(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				called = true
				w.WriteHeader(http.StatusOK)
			}))
			rr := httptest.NewRecorder()
			handler.ServeHTTP(rr, req)
			span.End()

			require.Len(t, recorder.Ended(), 1)
			attrs := map[attribute.Key]string{}
			for _, kv := range recorder.Ended()[0].Attributes() {
				attrs[kv.Key] = kv.Value.AsString()
			}
			if test.wantIdentity != "" {
				assert.True(t, called)
				assert.Equal(t, http.StatusOK, rr.Code)
				assert.Equal(t, map[attribute.Key]string{"client.identity": test.wantIdentity}, attrs)
				return
			}
			assert.False(t, called)
			assert.Equal(t, http.StatusForbidden, rr.Code)
			assert.Equal(t, "application/json", rr.Header().Get("Content-Type"))
			assert.Equal(t, "no-store", rr.Header().Get("Cache-Control"))
			assert.JSONEq(t, forbiddenBody, rr.Body.String())
			assert.Equal(t, map[attribute.Key]string{"auth.failure_reason": test.wantReason}, attrs)
		})
	}
}

func TestInternalHandlerWithInternalTLSOnlyGuardsTheInternalApi(t *testing.T) {
	var logged bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logged, nil)))
	defer slog.SetDefault(previous)

	ca := pkitest.NewRoot(t, "Internal Client CA")
	handler, _ := newInternalTLSHandler(t, config.InternalTLSSettings{GatewayClientNames: []string{gatewayIdentity}})

	// without a verified client certificate only the internal API is closed
	for target, want := range map[string]int{
		stationAuthOfCP001:                  http.StatusForbidden,
		"/_internal/v1/unknown":             http.StatusForbidden,
		"/health":                           http.StatusOK,
		"/metrics":                          http.StatusOK,
		"/api/openapi.json":                 http.StatusOK,
		"/no-such-path":                     http.StatusNotFound,
		controlplane.BasePath + "/manifest": http.StatusUnauthorized,
	} {
		rr := get(handler, target, "")
		assert.Equal(t, want, rr.Code, target)
	}

	// the identity that let a request through is logged with it, nothing else of the
	// certificate; a refused one is logged with what the certificate says it is
	allowedCert := newClientCertificate(t, ca, "gateway", []string{gatewayIdentity}, []string{"gateway.internal.example"})
	otherCert := newClientCertificate(t, ca, "gateway", []string{"spiffe://example.org/other"}, nil)
	for _, cert := range []*x509.Certificate{allowedCert.Cert, otherCert.Cert} {
		req := httptest.NewRequest(http.MethodGet, stationAuthOfCP001, nil)
		req.TLS = &tls.ConnectionState{PeerCertificates: []*x509.Certificate{cert}, VerifiedChains: [][]*x509.Certificate{{cert, ca.Cert}}}
		handler.ServeHTTP(httptest.NewRecorder(), req)
	}
	assert.Contains(t, logged.String(), `"client_identity":"`+gatewayIdentity+`"`)
	assert.Contains(t, logged.String(), `"msg":"internal API request refused"`)
	assert.Contains(t, logged.String(), `"reason":"identity_not_allowed"`)
	assert.Contains(t, logged.String(), `"client_identity":"spiffe://example.org/other"`)
	assert.NotContains(t, logged.String(), "gateway.internal.example")
	assert.NotContains(t, logged.String(), "BEGIN CERTIFICATE")
}

func readBody(t *testing.T, resp *http.Response) string {
	t.Helper()
	defer func() { _ = resp.Body.Close() }()
	var body bytes.Buffer
	_, err := body.ReadFrom(resp.Body)
	require.NoError(t, err)
	return body.String()
}
