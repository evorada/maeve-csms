package server

import (
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"

	semconv "go.opentelemetry.io/otel/semconv/v1.17.0"

	"github.com/thoughtworks/maeve-csms/gateway/registry"
	"golang.org/x/exp/slog"
)

func TraceRequest(tracer trace.Tracer) func(http.Handler) http.Handler {
	return func(h http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			newCtx, span := tracer.Start(r.Context(),
				fmt.Sprintf("%s %s", r.Method, r.URL.String()), trace.WithSpanKind(trace.SpanKindServer),
				trace.WithAttributes(
					semconv.HTTPScheme(getScheme(r)),
					semconv.HTTPMethod(r.Method),
					semconv.HTTPURL(r.URL.String())))
			defer span.End()

			h.ServeHTTP(w, r.WithContext(newCtx))

			routePattern := chi.RouteContext(r.Context()).RoutePattern()
			if routePattern != "" {
				span.SetName(fmt.Sprintf("%s %s", r.Method, routePattern))
				span.SetAttributes(semconv.HTTPRoute(chi.RouteContext(r.Context()).RoutePattern()))
			} else {
				span.SetStatus(codes.Error, "not found")
				span.SetAttributes(semconv.HTTPStatusCode(http.StatusNotFound))
			}
		})
	}
}

// maxOffloadedChainCertificates is the most certificates that a proxy may pass on after
// the certificate of the charge station (X-Client-Cert-Chain).
const maxOffloadedChainCertificates = 8

// maxClientCertHeaderBytes is the longest URL-encoded certificate that is read from a
// header; X-Client-Cert-Chain may be that long for each of its certificates.
const maxClientCertHeaderBytes = 64 << 10

// The headers of a proxy that terminates TLS for the gateway.
const (
	headerForwardedProto          = "X-Forwarded-Proto"
	headerForwardedFor            = "X-Forwarded-For"
	headerClientCert              = "X-Client-Cert"
	headerClientCertChain         = "X-Client-Cert-Chain"
	headerClientCertPresent       = "X-Client-Cert-Present"
	headerClientCertChainVerified = "X-Client-Cert-Chain-Verified"
	headerClientCertHash          = "X-Client-Cert-Hash"
	headerClientCertError         = "X-Client-Cert-Error"
)

// TLSOffload takes the TLS state of the charge station from the headers of a proxy that
// terminates TLS in front of the gateway, when the connection comes from one of the
// trusted networks. From any other address the headers are removed (also
// X-Forwarded-For) and the request goes on as it arrived: whoever can reach the gateway
// directly must not be able to claim a TLS connection or a client certificate.
//
// From a trusted proxy, X-Forwarded-Proto: https says that the charge station connected
// with TLS. Its client certificate is then read in one of two ways:
//
//   - X-Client-Cert has the certificate as URL-encoded PEM, and X-Client-Cert-Chain,
//     when it is there, the certificates that the charge station sent after it (at most
//     maxOffloadedChainCertificates). The proxy does not need to verify the chain, and
//     X-Client-Cert-Chain-Verified is not read: the websocket handler verifies the chain
//     against the trust of the org of the station.
//   - Without X-Client-Cert, the older headers: when X-Client-Cert-Present and
//     X-Client-Cert-Chain-Verified are true, the certificate is looked up in the manager
//     by X-Client-Cert-Hash. The websocket handler verifies it like any other one.
//
// A header that cannot be read (also one that is given more than once: a proxy that adds
// its header to the one that a client sent has not removed what the client wrote) leaves
// the request without a client certificate.
func TLSOffload(registry registry.DeviceRegistry, trusted []netip.Prefix) func(http.Handler) http.Handler {
	trusted = normalizeNetworks(trusted)
	return func(h http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			span := trace.SpanFromContext(r.Context())

			if !fromTrustedProxy(r, trusted) {
				span.SetAttributes(attribute.Bool("proxy.trusted", false))
				removeProxyHeaders(r.Header)
				h.ServeHTTP(w, r)
				return
			}
			span.SetAttributes(attribute.Bool("proxy.trusted", true))

			forwardedProtoHeader, _ := singleHeader(r.Header, headerForwardedProto)
			span.SetAttributes(attribute.String("http.proto", forwardedProtoHeader))

			if forwardedProtoHeader == "https" {
				r.TLS = &tls.ConnectionState{
					HandshakeComplete: true,
				}
				if _, passedOn := r.Header[headerClientCert]; passedOn {
					r.TLS.PeerCertificates = passedOnCertificates(r, span)
				} else {
					r.TLS.PeerCertificates = lookedUpCertificates(r, registry, span)
				}
			}

			h.ServeHTTP(w, r)
		})
	}
}

// passedOnCertificates returns the client certificate of the charge station and the
// certificates after it that a trusted proxy passed on in X-Client-Cert and
// X-Client-Cert-Chain; none when the charge station sent no certificate, or when a
// header cannot be read.
func passedOnCertificates(r *http.Request, span trace.Span) []*x509.Certificate {
	certificates, err := certificatesOfHeaders(r.Header)
	span.SetAttributes(attribute.Bool("cert.present", len(certificates) > 0))
	if err != nil {
		span.SetAttributes(attribute.String("cert.error", err.Error()))
		slog.Warn("client certificate headers of the proxy cannot be read", "remoteAddr", r.RemoteAddr, "err", err)
		return nil
	}
	return certificates
}

// certificatesOfHeaders reads X-Client-Cert (one certificate; an empty value means that
// the charge station sent none) and X-Client-Cert-Chain. A certificate of the chain that
// is the certificate of the charge station again is left out.
func certificatesOfHeaders(header http.Header) ([]*x509.Certificate, error) {
	leafValue, ok := singleHeader(header, headerClientCert)
	if !ok {
		return nil, fmt.Errorf("%s is given more than once", headerClientCert)
	}
	chainValue, ok := singleHeader(header, headerClientCertChain)
	if !ok {
		return nil, fmt.Errorf("%s is given more than once", headerClientCertChain)
	}
	if leafValue == "" {
		return nil, nil
	}

	leaves, err := certificatesOfHeader(leafValue, 1)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", headerClientCert, err)
	}
	if len(leaves) != 1 {
		return nil, fmt.Errorf("%s: no certificate", headerClientCert)
	}
	chain, err := certificatesOfHeader(chainValue, maxOffloadedChainCertificates)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", headerClientCertChain, err)
	}

	certificates := leaves
	for _, cert := range chain {
		if !cert.Equal(leaves[0]) {
			certificates = append(certificates, cert)
		}
	}
	return certificates, nil
}

// pemBegin is how a PEM block starts.
var pemBegin = []byte("-----BEGIN ")

// certificatesOfHeader reads the certificates of the value of a header: URL-encoded PEM
// blocks of the type CERTIFICATE and nothing else, at most limit of them.
func certificatesOfHeader(value string, limit int) ([]*x509.Certificate, error) {
	if len(value) > limit*maxClientCertHeaderBytes {
		return nil, fmt.Errorf("longer than %d bytes", limit*maxClientCertHeaderBytes)
	}
	// not as a query: a "+" of the base64 text that a proxy left as it is stays a "+"
	text, err := url.PathUnescape(value)
	if err != nil {
		return nil, errors.New("not URL-encoded")
	}

	var certificates []*x509.Certificate
	rest := bytes.TrimSpace([]byte(text))
	for len(rest) > 0 {
		// pem.Decode skips what it cannot read and goes on with the next block: a block
		// must start here, and be the one that is read
		if !bytes.HasPrefix(rest, pemBegin) {
			return nil, errors.New("text that is not a PEM certificate")
		}
		following := bytes.Count(rest, pemBegin) - 1
		var block *pem.Block
		block, rest = pem.Decode(rest)
		if block == nil || bytes.Count(rest, pemBegin) != following {
			return nil, errors.New("a PEM block that cannot be read")
		}
		if block.Type != "CERTIFICATE" || len(block.Headers) != 0 {
			return nil, errors.New("a PEM block that is not a certificate")
		}
		if len(certificates) == limit {
			return nil, fmt.Errorf("more than %d certificates", limit)
		}
		cert, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			return nil, errors.New("a certificate that cannot be parsed")
		}
		certificates = append(certificates, cert)
		rest = bytes.TrimSpace(rest)
	}
	return certificates, nil
}

// lookedUpCertificates returns the client certificate that a trusted proxy names by its
// hash in the older headers, looked up in the manager; none when the proxy does not say
// that the charge station sent a certificate whose chain it verified, or when the
// certificate is not found.
func lookedUpCertificates(r *http.Request, registry registry.DeviceRegistry, span trace.Span) []*x509.Certificate {
	clientCertPresentHeader, _ := singleHeader(r.Header, headerClientCertPresent)
	clientCertPresent, err := strconv.ParseBool(clientCertPresentHeader)
	span.SetAttributes(attribute.Bool("cert.present", clientCertPresent))
	if err != nil || !clientCertPresent {
		return nil
	}

	clientCertChainValidHeader, _ := singleHeader(r.Header, headerClientCertChainVerified)
	clientCertChainValid, err := strconv.ParseBool(clientCertChainValidHeader)
	span.SetAttributes(attribute.Bool("cert.valid", clientCertChainValid))
	if err != nil || !clientCertChainValid {
		clientCertErrHeader, _ := singleHeader(r.Header, headerClientCertError)
		span.SetAttributes(attribute.String("cert.valid.error", clientCertErrHeader))
		return nil
	}

	clientCertHashHeader, ok := singleHeader(r.Header, headerClientCertHash)
	span.SetAttributes(attribute.String("cert.hash", clientCertHashHeader))
	if !ok || clientCertHashHeader == "" {
		span.SetAttributes(attribute.String("cert.lookup.error", "NoHash"))
		return nil
	}
	certificate, err := registry.LookupCertificate(r.Context(), clientCertHashHeader)
	if err != nil {
		span.SetAttributes(attribute.String("cert.lookup.error", err.Error()))
		slog.Error("lookup certificate", "clientCertHashHeader", clientCertHashHeader, "err", err)
		return nil
	}
	if certificate == nil {
		span.SetAttributes(attribute.String("cert.lookup.error", "NotFound"))
		slog.Warn("certificate not found", "clientCertHashHeader", clientCertHashHeader)
		return nil
	}
	return []*x509.Certificate{certificate}
}

// singleHeader returns the value of a header that is given at most once ("" when it is
// not given). ok is false, and the value "", when it is given more than once.
func singleHeader(header http.Header, name string) (value string, ok bool) {
	values := header.Values(name)
	switch len(values) {
	case 0:
		return "", true
	case 1:
		return values[0], true
	}
	return "", false
}

// removeProxyHeaders removes the headers that only a trusted proxy may set:
// X-Forwarded-Proto, X-Forwarded-For and every header that starts with X-Client-Cert.
func removeProxyHeaders(header http.Header) {
	for name := range header {
		canonical := http.CanonicalHeaderKey(name)
		if canonical == headerForwardedProto || canonical == headerForwardedFor || strings.HasPrefix(canonical, headerClientCert) {
			delete(header, name)
		}
	}
}

// fromTrustedProxy reports whether the request comes from one of the trusted networks.
// Only the address of the connection counts: a header can be written by whoever
// connects.
func fromTrustedProxy(r *http.Request, trusted []netip.Prefix) bool {
	if len(trusted) == 0 {
		return false
	}
	addrPort, err := netip.ParseAddrPort(r.RemoteAddr)
	if err != nil {
		return false
	}
	// an IPv4 address that arrives as an IPv6 one is the IPv4 address; a zone names the
	// interface on this host and is not part of a network
	addr := addrPort.Addr().Unmap().WithZone("")
	for _, network := range trusted {
		if network.Contains(addr) {
			return true
		}
	}
	return false
}

// normalizeNetworks returns the networks in the form in which fromTrustedProxy compares
// them: without the bits of a host, and an IPv4 network that is written as an IPv6 one as
// the IPv4 network. A network that is not valid is left out.
func normalizeNetworks(networks []netip.Prefix) []netip.Prefix {
	normalized := make([]netip.Prefix, 0, len(networks))
	for _, network := range networks {
		if !network.IsValid() {
			continue
		}
		if addr := network.Addr(); addr.Is4In6() && network.Bits() >= 96 {
			network = netip.PrefixFrom(addr.Unmap(), network.Bits()-96)
		}
		normalized = append(normalized, network.Masked())
	}
	return normalized
}
