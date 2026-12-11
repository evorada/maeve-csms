package server_test

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/thoughtworks/maeve-csms/gateway/registry"
	"github.com/thoughtworks/maeve-csms/gateway/server"
)

func TestTraceMatchedRequest(t *testing.T) {
	tracer, traceExporter := server.GetTracer()

	r := chi.NewRouter()
	r.Use(server.TraceRequest(tracer))
	r.HandleFunc("/id/{id}", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})

	req := httptest.NewRequest(http.MethodGet, "/id/1234", nil)
	rr := httptest.NewRecorder()
	r.ServeHTTP(rr, req)

	server.AssertSpan(t, &traceExporter.GetSpans()[0], "GET /id/{id}", map[string]any{
		"http.scheme": "ws",
		"http.method": "GET",
		"http.url":    "/id/1234",
		"http.route":  "/id/{id}",
	})
}

func TestTraceUnmatchedRequest(t *testing.T) {
	tracer, traceExporter := server.GetTracer()

	r := chi.NewRouter()
	r.Use(server.TraceRequest(tracer))
	r.HandleFunc("/something", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})

	req := httptest.NewRequest(http.MethodGet, "/other", nil)
	rr := httptest.NewRecorder()
	r.ServeHTTP(rr, req)

	server.AssertSpan(t, &traceExporter.GetSpans()[0], "GET /other", map[string]any{
		"http.scheme":      "ws",
		"http.method":      "GET",
		"http.url":         "/other",
		"http.status_code": http.StatusNotFound,
	})
}

// trustedProxies holds the address that a request of httptest.NewRequest comes from
// (192.0.2.1).
var trustedProxies = []netip.Prefix{netip.MustParsePrefix("192.0.2.0/24")}

func TestTLSOffloadWithNoClientCert(t *testing.T) {
	r := chi.NewRouter()
	r.Use(server.TLSOffload(registry.NewMockRegistry(), trustedProxies))
	r.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.TLS != nil {
			w.WriteHeader(http.StatusOK)
		} else {
			w.WriteHeader(http.StatusUnauthorized)
		}
	})

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("X-Forwarded-Proto", "https")

	rr := httptest.NewRecorder()
	r.ServeHTTP(rr, req)
	assert.Equal(t, http.StatusOK, rr.Result().StatusCode)

}

func TestTLSOffloadWithValidClientCertificate(t *testing.T) {
	r := chi.NewRouter()
	reg := registry.NewMockRegistry()
	reg.Certificates["certificate-hash"] = &x509.Certificate{}
	r.Use(server.TLSOffload(reg, trustedProxies))
	r.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.TLS != nil && r.TLS.PeerCertificates != nil && len(r.TLS.PeerCertificates) > 0 {
			w.WriteHeader(http.StatusOK)
		} else {
			w.WriteHeader(http.StatusUnauthorized)
		}
	})

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("X-Forwarded-Proto", "https")
	req.Header.Set("X-Client-Cert-Present", "true")
	req.Header.Set("X-Client-Cert-Chain-Verified", "true")
	req.Header.Set("X-Client-Cert-Hash", "certificate-hash")

	rr := httptest.NewRecorder()
	r.ServeHTTP(rr, req)
	assert.Equal(t, http.StatusOK, rr.Result().StatusCode)
}

func TestTLSOffloadWithInvalidClientCertificate(t *testing.T) {
	r := chi.NewRouter()
	reg := registry.NewMockRegistry()
	reg.Certificates["certificate-hash"] = &x509.Certificate{}
	r.Use(server.TLSOffload(reg, trustedProxies))
	r.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.TLS != nil && r.TLS.PeerCertificates != nil && len(r.TLS.PeerCertificates) > 0 {
			w.WriteHeader(http.StatusOK)
		} else {
			w.WriteHeader(http.StatusUnauthorized)
		}
	})

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("X-Forwarded-Proto", "https")
	req.Header.Set("X-Client-Cert-Present", "true")
	req.Header.Set("X-Client-Cert-Chain-Verified", "false")
	req.Header.Set("X-Client-Cert-Hash", "certificate-hash")

	rr := httptest.NewRecorder()
	r.ServeHTTP(rr, req)
	assert.Equal(t, http.StatusUnauthorized, rr.Result().StatusCode)
}

func TestTLSOffloadWithUnknownClientCertificate(t *testing.T) {
	r := chi.NewRouter()
	reg := registry.NewMockRegistry()
	r.Use(server.TLSOffload(reg, trustedProxies))
	r.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.TLS != nil && r.TLS.PeerCertificates != nil && len(r.TLS.PeerCertificates) > 0 {
			w.WriteHeader(http.StatusOK)
		} else {
			w.WriteHeader(http.StatusUnauthorized)
		}
	})

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("X-Forwarded-Proto", "https")
	req.Header.Set("X-Client-Cert-Present", "true")
	req.Header.Set("X-Client-Cert-Chain-Verified", "true")
	req.Header.Set("X-Client-Cert-Hash", "certificate-hash")

	rr := httptest.NewRecorder()
	r.ServeHTTP(rr, req)
	assert.Equal(t, http.StatusUnauthorized, rr.Result().StatusCode)
}

type errorRegistry struct{}

func (e errorRegistry) LookupChargeStation(context.Context, string, string) (*registry.ChargeStation, error) {
	return nil, fmt.Errorf("expected error")
}

func (e errorRegistry) LookupCertificate(context.Context, string) (*x509.Certificate, error) {
	return nil, fmt.Errorf("expected error")
}

func (e errorRegistry) LookupTrust(context.Context, string) (*registry.TenantTrust, error) {
	return nil, fmt.Errorf("expected error")
}

func (e errorRegistry) RecordOnboardingConnection(context.Context, string, string, string, string) error {
	return fmt.Errorf("expected error")
}

func TestTLSOffloadWithClientCertificateRetrievalError(t *testing.T) {
	r := chi.NewRouter()
	reg := errorRegistry{}
	r.Use(server.TLSOffload(reg, trustedProxies))
	r.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.TLS != nil && r.TLS.PeerCertificates != nil && len(r.TLS.PeerCertificates) > 0 {
			w.WriteHeader(http.StatusOK)
		} else {
			w.WriteHeader(http.StatusUnauthorized)
		}
	})

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("X-Forwarded-Proto", "https")
	req.Header.Set("X-Client-Cert-Present", "true")
	req.Header.Set("X-Client-Cert-Chain-Verified", "true")
	req.Header.Set("X-Client-Cert-Hash", "certificate-hash")

	rr := httptest.NewRecorder()
	r.ServeHTTP(rr, req)
	assert.Equal(t, http.StatusUnauthorized, rr.Result().StatusCode)
}

// countingRegistry counts the certificate lookups of a mock registry.
type countingRegistry struct {
	*registry.MockRegistry
	certificateLookups atomic.Int64
}

func (c *countingRegistry) LookupCertificate(ctx context.Context, certHash string) (*x509.Certificate, error) {
	c.certificateLookups.Add(1)
	return c.MockRegistry.LookupCertificate(ctx, certHash)
}

// offload passes the request through TLSOffload with the trusted networks and returns the
// request as the handler behind it sees it.
func offload(t *testing.T, reg registry.DeviceRegistry, trusted []netip.Prefix, req *http.Request) *http.Request {
	t.Helper()
	var seen *http.Request
	r := chi.NewRouter()
	r.Use(server.TLSOffload(reg, trusted))
	r.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		seen = r
		w.WriteHeader(http.StatusOK)
	})
	rr := httptest.NewRecorder()
	r.ServeHTTP(rr, req)
	require.Equal(t, http.StatusOK, rr.Result().StatusCode)
	require.NotNil(t, seen)
	return seen
}

// Whoever reaches the gateway from an address that is not a trusted proxy cannot claim a
// TLS connection or a client certificate: the headers are removed, whatever they say.
func TestTLSOffloadRemovesTheHeadersOfAnUntrustedAddress(t *testing.T) {
	ca := server.NewRootCA(t, server.CertSpec{CommonName: "CA"})
	leaf, _ := ca.NewLeaf(t, server.CertSpec{CommonName: "CP001"})

	cases := []struct {
		name       string
		remoteAddr string
		trusted    []netip.Prefix
	}{
		{"an address outside the trusted networks", "198.51.100.7:4711", trustedProxies},
		{"the address next to the trusted network", "192.0.3.1:4711", trustedProxies},
		{"no trusted networks", "192.0.2.1:4711", nil},
		{"an IPv6 address outside the trusted networks", "[2001:db8::1]:4711", []netip.Prefix{netip.MustParsePrefix("2001:db8:1::/48")}},
		{"an address that cannot be read", "somewhere", trustedProxies},
		{"an address without a port", "192.0.2.1", trustedProxies},
		{"no address", "", trustedProxies},
		{"a network that is not valid", "192.0.2.1:4711", []netip.Prefix{{}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			reg := &countingRegistry{MockRegistry: registry.NewMockRegistry()}
			reg.Certificates["certificate-hash"] = leaf

			req := httptest.NewRequest(http.MethodGet, "/", nil)
			req.RemoteAddr = tc.remoteAddr
			req.Header.Set("X-Forwarded-Proto", "https")
			req.Header.Set("X-Forwarded-For", "203.0.113.7")
			req.Header.Set("X-Client-Cert", server.HeaderValueOf(leaf))
			req.Header.Set("X-Client-Cert-Chain", server.HeaderValueOf(ca.Cert))
			req.Header.Set("X-Client-Cert-Present", "true")
			req.Header.Set("X-Client-Cert-Chain-Verified", "true")
			req.Header.Set("X-Client-Cert-Hash", "certificate-hash")
			req.Header.Set("X-Client-Cert-Error", "none")
			req.Header.Set("X-Client-Cert-Anything-Else", "x")
			// as a client can write it that does not go through net/http
			req.Header["x-client-cert"] = []string{server.HeaderValueOf(leaf)}
			req.Header["X-CLIENT-CERT-HASH"] = []string{"certificate-hash"}
			req.Header.Set("Authorization", "Basic abc")

			seen := offload(t, reg, tc.trusted, req)

			assert.Nil(t, seen.TLS, "the request did not arrive with TLS")
			for name := range seen.Header {
				lower := strings.ToLower(name)
				assert.False(t, strings.HasPrefix(lower, "x-client-cert"), "header %s is still there", name)
				assert.NotEqual(t, "x-forwarded-proto", lower)
				assert.NotEqual(t, "x-forwarded-for", lower)
			}
			assert.Equal(t, "Basic abc", seen.Header.Get("Authorization"), "the other headers stay")
			assert.Zero(t, reg.certificateLookups.Load(), "no certificate is looked up for an untrusted address")
		})
	}
}

func TestTLSOffloadMarksTheSpan(t *testing.T) {
	for name, tc := range map[string]struct {
		remoteAddr string
		want       map[string]any
	}{
		"untrusted": {
			remoteAddr: "198.51.100.7:4711",
			want: map[string]any{
				"http.scheme": "ws", "http.method": "GET", "http.url": "/ws/CP001", "http.route": "/ws/{id}",
				"proxy.trusted": false,
			},
		},
		"trusted": {
			remoteAddr: "192.0.2.1:4711",
			want: map[string]any{
				"http.scheme": "ws", "http.method": "GET", "http.url": "/ws/CP001", "http.route": "/ws/{id}",
				"proxy.trusted": true, "http.proto": "https", "cert.present": false,
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			tracer, traceExporter := server.GetTracer()
			r := chi.NewRouter()
			r.Use(server.TraceRequest(tracer))
			r.Use(server.TLSOffload(registry.NewMockRegistry(), trustedProxies))
			r.HandleFunc("/ws/{id}", func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusOK)
			})

			req := httptest.NewRequest(http.MethodGet, "/ws/CP001", nil)
			req.RemoteAddr = tc.remoteAddr
			req.Header.Set("X-Forwarded-Proto", "https")
			r.ServeHTTP(httptest.NewRecorder(), req)

			spans := traceExporter.GetSpans()
			require.Len(t, spans, 1)
			server.AssertSpan(t, &spans[0], "GET /ws/{id}", tc.want)
		})
	}
}

// Only the address of the connection decides whether a proxy is trusted, in every form
// in which the same address can arrive.
func TestTLSOffloadTrustsTheAddressOfTheConnection(t *testing.T) {
	cases := []struct {
		name       string
		remoteAddr string
		trusted    []netip.Prefix
	}{
		{"an IPv4 address", "192.0.2.1:4711", trustedProxies},
		{"the last address of the network", "192.0.2.255:4711", trustedProxies},
		{"an IPv4 address that arrives as an IPv6 one", "[::ffff:192.0.2.1]:4711", trustedProxies},
		{"an IPv4 network that is written as an IPv6 one", "192.0.2.1:4711", []netip.Prefix{netip.MustParsePrefix("::ffff:192.0.2.0/120")}},
		{"a network with the bits of a host", "192.0.2.1:4711", []netip.Prefix{netip.MustParsePrefix("192.0.2.77/24")}},
		{"a single address", "192.0.2.1:4711", []netip.Prefix{netip.MustParsePrefix("192.0.2.1/32")}},
		{"an IPv6 address", "[2001:db8::1]:4711", []netip.Prefix{netip.MustParsePrefix("2001:db8::/32")}},
		{"an IPv6 address with a zone", "[fe80::1%eth0]:4711", []netip.Prefix{netip.MustParsePrefix("fe80::/10")}},
		{"one of several networks", "192.0.2.1:4711", []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8"), netip.MustParsePrefix("192.0.2.0/24")}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/", nil)
			req.RemoteAddr = tc.remoteAddr
			req.Header.Set("X-Forwarded-Proto", "https")
			req.Header.Set("X-Forwarded-For", "203.0.113.7")

			seen := offload(t, registry.NewMockRegistry(), tc.trusted, req)
			assert.NotNil(t, seen.TLS)
			assert.Equal(t, "203.0.113.7", seen.Header.Get("X-Forwarded-For"), "the headers of a trusted proxy stay")
		})
	}
}

// What a header says about the address of the client never makes a proxy trusted.
func TestTLSOffloadIgnoresTheAddressOfAHeader(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.RemoteAddr = "198.51.100.7:4711"
	req.Header.Set("X-Forwarded-For", "192.0.2.1")
	req.Header.Set("X-Real-Ip", "192.0.2.1")
	req.Header.Set("Forwarded", "for=192.0.2.1;proto=https")
	req.Header.Set("X-Forwarded-Proto", "https")

	seen := offload(t, registry.NewMockRegistry(), trustedProxies, req)
	assert.Nil(t, seen.TLS)
}

func TestTLSOffloadForwardedProto(t *testing.T) {
	for name, tc := range map[string]struct {
		values  []string
		wantTLS bool
	}{
		"https":                       {[]string{"https"}, true},
		"http":                        {[]string{"http"}, false},
		"none":                        {nil, false},
		"empty":                       {[]string{""}, false},
		"upper case":                  {[]string{"HTTPS"}, false},
		"a list":                      {[]string{"https, http"}, false},
		"wss":                         {[]string{"wss"}, false},
		"given twice":                 {[]string{"https", "https"}, false},
		"a client wrote one before":   {[]string{"https", "http"}, false},
		"a client wrote one after it": {[]string{"http", "https"}, false},
	} {
		t.Run(name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/", nil)
			for _, value := range tc.values {
				req.Header.Add("X-Forwarded-Proto", value)
			}
			seen := offload(t, registry.NewMockRegistry(), trustedProxies, req)
			assert.Equal(t, tc.wantTLS, seen.TLS != nil)
		})
	}
}

// A trusted proxy passes the certificate of the charge station on, and what the station
// sent after it. The gateway takes them as presented: it does not read what the proxy
// says about the chain, and looks nothing up.
func TestTLSOffloadWithPassedOnCertificate(t *testing.T) {
	root := server.NewRootCA(t, server.CertSpec{CommonName: "Root"})
	ca := root.NewCA(t, server.CertSpec{CommonName: "CA"})
	leaf, _ := ca.NewLeaf(t, server.CertSpec{CommonName: "CP001"})

	// PEM as nginx encodes it ($ssl_client_escaped_cert): everything but letters and digits
	everythingEscaped := func(certs ...*x509.Certificate) string {
		return strings.ReplaceAll(url.QueryEscape(server.PEMOf(certs...)), "+", "%20")
	}
	// PEM as a load balancer encodes it that leaves "+", "=" and "/" as they are
	base64Unescaped := func(certs ...*x509.Certificate) string {
		return strings.NewReplacer("\n", "%0A", " ", "%20").Replace(server.PEMOf(certs...))
	}
	require.Contains(t, base64Unescaped(root.Cert, ca.Cert, leaf), "+", "the encoding with a + is not tested")

	cases := []struct {
		name   string
		header http.Header
		want   []*x509.Certificate
	}{
		{
			name:   "the certificate alone",
			header: http.Header{"X-Client-Cert": {server.HeaderValueOf(leaf)}},
			want:   []*x509.Certificate{leaf},
		},
		{
			name: "the certificate and its chain",
			header: http.Header{
				"X-Client-Cert":       {server.HeaderValueOf(leaf)},
				"X-Client-Cert-Chain": {server.HeaderValueOf(ca.Cert, root.Cert)},
			},
			want: []*x509.Certificate{leaf, ca.Cert, root.Cert},
		},
		{
			name: "a chain that starts with the certificate again",
			header: http.Header{
				"X-Client-Cert":       {server.HeaderValueOf(leaf)},
				"X-Client-Cert-Chain": {server.HeaderValueOf(leaf, ca.Cert)},
			},
			want: []*x509.Certificate{leaf, ca.Cert},
		},
		{
			name: "an empty chain",
			header: http.Header{
				"X-Client-Cert":       {server.HeaderValueOf(leaf)},
				"X-Client-Cert-Chain": {""},
			},
			want: []*x509.Certificate{leaf},
		},
		{
			name: "with everything escaped",
			header: http.Header{
				"X-Client-Cert":       {everythingEscaped(leaf)},
				"X-Client-Cert-Chain": {everythingEscaped(ca.Cert, root.Cert)},
			},
			want: []*x509.Certificate{leaf, ca.Cert, root.Cert},
		},
		{
			name: "with the base64 text left as it is",
			header: http.Header{
				"X-Client-Cert":       {base64Unescaped(leaf)},
				"X-Client-Cert-Chain": {base64Unescaped(ca.Cert, root.Cert)},
			},
			want: []*x509.Certificate{leaf, ca.Cert, root.Cert},
		},
		{
			name: "what the proxy says about the chain is not read",
			header: http.Header{
				"X-Client-Cert":                {server.HeaderValueOf(leaf)},
				"X-Client-Cert-Present":        {"false"},
				"X-Client-Cert-Chain-Verified": {"false"},
				"X-Client-Cert-Error":          {"unable to verify"},
				"X-Client-Cert-Hash":           {"another-hash"},
			},
			want: []*x509.Certificate{leaf},
		},
		{
			// the charge station sent no certificate, and the older headers do not bring
			// one in
			name: "an empty value",
			header: http.Header{
				"X-Client-Cert":                {""},
				"X-Client-Cert-Chain":          {server.HeaderValueOf(ca.Cert)},
				"X-Client-Cert-Present":        {"true"},
				"X-Client-Cert-Chain-Verified": {"true"},
				"X-Client-Cert-Hash":           {"certificate-hash"},
			},
			want: nil,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			reg := &countingRegistry{MockRegistry: registry.NewMockRegistry()}
			reg.Certificates["certificate-hash"] = leaf

			req := httptest.NewRequest(http.MethodGet, "/", nil)
			req.Header = tc.header
			req.Header.Set("X-Forwarded-Proto", "https")

			seen := offload(t, reg, trustedProxies, req)
			require.NotNil(t, seen.TLS)
			require.Len(t, seen.TLS.PeerCertificates, len(tc.want))
			for i, want := range tc.want {
				assert.True(t, want.Equal(seen.TLS.PeerCertificates[i]), "certificate %d", i)
			}
			assert.Empty(t, seen.TLS.VerifiedChains, "the gateway verifies the chain, not the proxy")
			assert.Zero(t, reg.certificateLookups.Load())
		})
	}

	t.Run("without https there is no certificate", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.Header.Set("X-Forwarded-Proto", "http")
		req.Header.Set("X-Client-Cert", server.HeaderValueOf(leaf))
		assert.Nil(t, offload(t, registry.NewMockRegistry(), trustedProxies, req).TLS)
	})
}

// Headers that cannot be read leave the request without a client certificate. Nothing in
// them makes the gateway fail.
func TestTLSOffloadWithUnreadableCertificateHeaders(t *testing.T) {
	ca := server.NewRootCA(t, server.CertSpec{CommonName: "CA"})
	leaf, leafKey := ca.NewLeaf(t, server.CertSpec{CommonName: "CP001"})
	other, _ := ca.NewLeaf(t, server.CertSpec{CommonName: "CP002"})
	good := server.HeaderValueOf(leaf)

	keyDER, err := x509.MarshalECPrivateKey(leafKey)
	require.NoError(t, err)
	block := func(typ string, der []byte) string {
		return string(pem.EncodeToMemory(&pem.Block{Type: typ, Bytes: der}))
	}
	var nine []*x509.Certificate
	for i := 0; i < 9; i++ {
		cert, _ := ca.NewLeaf(t, server.CertSpec{CommonName: fmt.Sprintf("extra-%d", i)})
		nine = append(nine, cert)
	}
	truncated := leaf.Raw[:len(leaf.Raw)/2]

	cases := []struct {
		name   string
		header http.Header
	}{
		{"not a certificate", http.Header{"X-Client-Cert": {"hello"}}},
		{"not URL-encoded", http.Header{"X-Client-Cert": {"%zz" + good}}},
		{"a percent sign at the end", http.Header{"X-Client-Cert": {good + "%"}}},
		{"PEM that is not URL-encoded", http.Header{"X-Client-Cert": {strings.ReplaceAll(server.PEMOf(leaf), "\n", " ")}}},
		{"a space as a plus sign", http.Header{"X-Client-Cert": {url.QueryEscape(server.PEMOf(leaf))}}},
		{"base64 without the PEM lines", http.Header{"X-Client-Cert": {url.PathEscape(strings.Join(strings.Split(server.PEMOf(leaf), "\n")[1:3], ""))}}},
		{"the DER encoding", http.Header{"X-Client-Cert": {url.PathEscape(string(leaf.Raw))}}},
		{"a private key", http.Header{"X-Client-Cert": {url.PathEscape(block("EC PRIVATE KEY", keyDER))}}},
		{"a certificate request block", http.Header{"X-Client-Cert": {url.PathEscape(block("CERTIFICATE REQUEST", leaf.Raw))}}},
		{"a certificate block with half a certificate", http.Header{"X-Client-Cert": {url.PathEscape(block("CERTIFICATE", truncated))}}},
		{"an empty certificate block", http.Header{"X-Client-Cert": {url.PathEscape(block("CERTIFICATE", nil))}}},
		{"a certificate block with something else", http.Header{"X-Client-Cert": {url.PathEscape(block("CERTIFICATE", []byte("hello")))}}},
		{"two certificates", http.Header{"X-Client-Cert": {server.HeaderValueOf(leaf, other)}}},
		{"a certificate and a private key", http.Header{"X-Client-Cert": {url.PathEscape(server.PEMOf(leaf) + block("EC PRIVATE KEY", keyDER))}}},
		{"text after the certificate", http.Header{"X-Client-Cert": {url.PathEscape(server.PEMOf(leaf) + "and more")}}},
		{"text before the certificate", http.Header{"X-Client-Cert": {url.PathEscape("more and\n" + server.PEMOf(leaf))}}},
		{"a block that cannot be read before the certificate", http.Header{"X-Client-Cert": {url.PathEscape("-----BEGIN CERTIFICATE-----\n!\n" + server.PEMOf(leaf))}}},
		{"a certificate block with PEM headers", http.Header{"X-Client-Cert": {url.PathEscape(string(pem.EncodeToMemory(&pem.Block{
			Type: "CERTIFICATE", Headers: map[string]string{"Proc-Type": "4,ENCRYPTED"}, Bytes: leaf.Raw})))}}},
		{"text between the certificates of a chain", http.Header{"X-Client-Cert": {good}, "X-Client-Cert-Chain": {url.PathEscape(server.PEMOf(ca.Cert) + "and\n" + server.PEMOf(other))}}},
		{"half a second certificate", http.Header{"X-Client-Cert": {url.PathEscape(server.PEMOf(leaf) + "-----BEGIN CERTIFICATE-----\nMIIB")}}},
		{"longer than a certificate may be", http.Header{"X-Client-Cert": {good + strings.Repeat("%0A", 64<<10)}}},
		{"given twice", http.Header{"X-Client-Cert": {good, good}}},
		{"given twice, once empty", http.Header{"X-Client-Cert": {"", good}}},
		{"a client wrote one before the proxy", http.Header{"X-Client-Cert": {server.HeaderValueOf(other), good}}},
		{"a chain that is not a certificate", http.Header{"X-Client-Cert": {good}, "X-Client-Cert-Chain": {"hello"}}},
		{"a chain with a private key", http.Header{"X-Client-Cert": {good}, "X-Client-Cert-Chain": {url.PathEscape(server.PEMOf(ca.Cert) + block("EC PRIVATE KEY", keyDER))}}},
		{"a chain with half a certificate", http.Header{"X-Client-Cert": {good}, "X-Client-Cert-Chain": {url.PathEscape(server.PEMOf(ca.Cert) + block("CERTIFICATE", truncated))}}},
		{"a chain of nine certificates", http.Header{"X-Client-Cert": {good}, "X-Client-Cert-Chain": {server.HeaderValueOf(nine...)}}},
		{"a chain that is given twice", http.Header{"X-Client-Cert": {good}, "X-Client-Cert-Chain": {server.HeaderValueOf(ca.Cert), server.HeaderValueOf(ca.Cert)}}},
		{"a chain that is not URL-encoded", http.Header{"X-Client-Cert": {good}, "X-Client-Cert-Chain": {"%"}}},
		{"a chain without a certificate before it", http.Header{"X-Client-Cert": {""}, "X-Client-Cert-Chain": {server.HeaderValueOf(leaf, ca.Cert)}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			reg := &countingRegistry{MockRegistry: registry.NewMockRegistry()}
			reg.Certificates["certificate-hash"] = leaf

			req := httptest.NewRequest(http.MethodGet, "/", nil)
			req.Header = tc.header
			req.Header.Set("X-Forwarded-Proto", "https")
			// the older headers do not bring a certificate in when X-Client-Cert is there
			req.Header.Set("X-Client-Cert-Present", "true")
			req.Header.Set("X-Client-Cert-Chain-Verified", "true")
			req.Header.Set("X-Client-Cert-Hash", "certificate-hash")

			var seen *http.Request
			require.NotPanics(t, func() { seen = offload(t, reg, trustedProxies, req) })
			require.NotNil(t, seen.TLS, "the charge station did connect with TLS")
			assert.Empty(t, seen.TLS.PeerCertificates)
			assert.Zero(t, reg.certificateLookups.Load())
		})
	}

	t.Run("a chain of eight certificates is read", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.Header.Set("X-Forwarded-Proto", "https")
		req.Header.Set("X-Client-Cert", good)
		req.Header.Set("X-Client-Cert-Chain", server.HeaderValueOf(nine[:8]...))
		assert.Len(t, offload(t, registry.NewMockRegistry(), trustedProxies, req).TLS.PeerCertificates, 9)
	})
}

// The older headers, without X-Client-Cert: the certificate is looked up by its hash.
func TestTLSOffloadWithLookedUpCertificate(t *testing.T) {
	ca := server.NewRootCA(t, server.CertSpec{CommonName: "CA"})
	leaf, _ := ca.NewLeaf(t, server.CertSpec{CommonName: "CP001"})

	for name, tc := range map[string]struct {
		header      http.Header
		wantLookups int64
		want        bool
	}{
		"present and verified": {
			header:      http.Header{"X-Client-Cert-Present": {"true"}, "X-Client-Cert-Chain-Verified": {"true"}, "X-Client-Cert-Hash": {"certificate-hash"}},
			wantLookups: 1,
			want:        true,
		},
		"not present": {
			header: http.Header{"X-Client-Cert-Present": {"false"}, "X-Client-Cert-Chain-Verified": {"true"}, "X-Client-Cert-Hash": {"certificate-hash"}},
		},
		"not verified by the proxy": {
			header: http.Header{"X-Client-Cert-Present": {"true"}, "X-Client-Cert-Chain-Verified": {"false"}, "X-Client-Cert-Hash": {"certificate-hash"}},
		},
		"no hash": {
			header: http.Header{"X-Client-Cert-Present": {"true"}, "X-Client-Cert-Chain-Verified": {"true"}},
		},
		"an empty hash": {
			header: http.Header{"X-Client-Cert-Present": {"true"}, "X-Client-Cert-Chain-Verified": {"true"}, "X-Client-Cert-Hash": {""}},
		},
		"a hash that is given twice": {
			header: http.Header{"X-Client-Cert-Present": {"true"}, "X-Client-Cert-Chain-Verified": {"true"}, "X-Client-Cert-Hash": {"certificate-hash", "certificate-hash"}},
		},
		"present that is given twice": {
			header: http.Header{"X-Client-Cert-Present": {"true", "true"}, "X-Client-Cert-Chain-Verified": {"true"}, "X-Client-Cert-Hash": {"certificate-hash"}},
		},
		"verified that is given twice": {
			header: http.Header{"X-Client-Cert-Present": {"true"}, "X-Client-Cert-Chain-Verified": {"true", "true"}, "X-Client-Cert-Hash": {"certificate-hash"}},
		},
		"a hash that the manager does not know": {
			header:      http.Header{"X-Client-Cert-Present": {"true"}, "X-Client-Cert-Chain-Verified": {"true"}, "X-Client-Cert-Hash": {"another-hash"}},
			wantLookups: 1,
		},
	} {
		t.Run(name, func(t *testing.T) {
			reg := &countingRegistry{MockRegistry: registry.NewMockRegistry()}
			reg.Certificates["certificate-hash"] = leaf

			req := httptest.NewRequest(http.MethodGet, "/", nil)
			req.Header = tc.header
			req.Header.Set("X-Forwarded-Proto", "https")

			seen := offload(t, reg, trustedProxies, req)
			require.NotNil(t, seen.TLS)
			if tc.want {
				require.Len(t, seen.TLS.PeerCertificates, 1)
				assert.True(t, leaf.Equal(seen.TLS.PeerCertificates[0]))
			} else {
				assert.Empty(t, seen.TLS.PeerCertificates)
			}
			assert.Empty(t, seen.TLS.VerifiedChains)
			assert.Equal(t, tc.wantLookups, reg.certificateLookups.Load())
		})
	}
}

// What TLSOffload leaves in the request is what a charge station presented, as for a TLS
// connection of the gateway itself.
func TestTLSOffloadStateLooksLikeARequestedCertificate(t *testing.T) {
	ca := server.NewRootCA(t, server.CertSpec{CommonName: "CA"})
	leaf, _ := ca.NewLeaf(t, server.CertSpec{CommonName: "CP001"})

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("X-Forwarded-Proto", "https")
	req.Header.Set("X-Client-Cert", server.HeaderValueOf(leaf))

	seen := offload(t, registry.NewMockRegistry(), trustedProxies, req)
	assert.Equal(t, &tls.ConnectionState{HandshakeComplete: true, PeerCertificates: seen.TLS.PeerCertificates}, seen.TLS)
}
