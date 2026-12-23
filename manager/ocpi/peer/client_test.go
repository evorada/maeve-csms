// SPDX-License-Identifier: Apache-2.0

package peer_test

import (
	"context"
	"encoding/base64"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"

	"github.com/thoughtworks/maeve-csms/manager/ocpi/peer"
	"github.com/thoughtworks/maeve-csms/manager/ocpi/v221"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/testutil"
)

const okEnvelope = `{"data":[],"status_code":1000,"timestamp":"2026-12-01T09:00:00Z"}`

// recordingPeer is a peer that keeps the requests it got and answers with body.
type recordingPeer struct {
	mu       sync.Mutex
	requests []*http.Request
	status   int
	body     string
}

func (p *recordingPeer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	p.mu.Lock()
	p.requests = append(p.requests, r.Clone(context.Background()))
	p.mu.Unlock()
	status := p.status
	if status == 0 {
		status = http.StatusOK
	}
	w.WriteHeader(status)
	_, _ = w.Write([]byte(p.body))
}

func (p *recordingPeer) last(t *testing.T) *http.Request {
	t.Helper()
	p.mu.Lock()
	defer p.mu.Unlock()
	require.NotEmpty(t, p.requests)
	return p.requests[len(p.requests)-1]
}

func newTestSealer(t *testing.T) *peer.TokenSealer {
	t.Helper()
	sealer, err := peer.NewTokenSealer(map[string][]byte{"k1": testKey(1)}, "k1")
	require.NoError(t, err)
	return sealer
}

func newTestClient(t *testing.T, cfg peer.ClientConfig) *peer.Client {
	t.Helper()
	if cfg.Timeout == 0 {
		cfg.Timeout = 5 * time.Second
	}
	if cfg.MaxResponseBytes == 0 {
		cfg.MaxResponseBytes = 1 << 20
	}
	client, err := peer.NewClient(cfg, newTestSealer(t))
	require.NoError(t, err)
	return client
}

// connectionWithToken is a connection whose outbound token is sealed by newTestSealer.
func connectionWithToken(t *testing.T, token string) *store.OcpiConnection {
	t.Helper()
	sealed, err := newTestSealer(t).Seal(token)
	require.NoError(t, err)
	return &store.OcpiConnection{Id: "0193b2c4-0000-7000-8000-00000000c001", OutboundToken: &sealed}
}

var ourParty = &store.OcpiTenantParty{Id: "party-a", CountryCode: "DE", PartyId: "ACM"}

func TestClientSendsTheTokenAndTheIdsOfOcpi(t *testing.T) {
	target := &recordingPeer{body: okEnvelope}
	server := httptest.NewServer(target)
	defer server.Close()
	client := newTestClient(t, peer.ClientConfig{AllowHTTP: true})

	ctx := peer.WithCorrelationID(context.Background(), "correlation-1")
	resp, err := client.Do(ctx, peer.Request{
		Connection: connectionWithToken(t, "token-b"), From: ourParty, ToCountryCode: "NL", ToPartyId: "EMS",
		Module: v221.ModuleLocations, Method: http.MethodPut, URL: server.URL + "/ocpi/2.2.1/locations/DE/ACM/LOC1",
		Body: map[string]string{"id": "LOC1"},
	})
	require.NoError(t, err)
	assert.Equal(t, http.StatusOK, resp.HTTPStatus)
	require.NotNil(t, resp.Envelope)
	assert.Equal(t, 1000, resp.Envelope.StatusCode)
	assert.Equal(t, peer.Success, peer.Classify(resp, err))

	got := target.last(t)
	assert.Equal(t, "Token "+base64.StdEncoding.EncodeToString([]byte("token-b")), got.Header.Get("Authorization"))
	assert.NotEmpty(t, got.Header.Get("X-Request-ID"))
	assert.Equal(t, "correlation-1", got.Header.Get("X-Correlation-ID"))
	assert.Equal(t, "application/json", got.Header.Get("Content-Type"))
	assert.Equal(t, "DE", got.Header.Get("OCPI-from-country-code"))
	assert.Equal(t, "ACM", got.Header.Get("OCPI-from-party-id"))
	assert.Equal(t, "NL", got.Header.Get("OCPI-to-country-code"))
	assert.Equal(t, "EMS", got.Header.Get("OCPI-to-party-id"))

	// without an inbound request, a new correlation id; a given token wins over the sealed one
	_, err = client.Do(context.Background(), peer.Request{
		Connection: connectionWithToken(t, "token-b"), Token: "token-a", From: ourParty,
		Module: v221.ModuleCredentials, Method: http.MethodGet, URL: server.URL + "/ocpi/2.2.1/credentials",
	})
	require.NoError(t, err)
	got = target.last(t)
	assert.Equal(t, peer.EncodeAuthorization("token-a"), got.Header.Get("Authorization"))
	assert.NotEmpty(t, got.Header.Get("X-Correlation-ID"))
	assert.NotEqual(t, "correlation-1", got.Header.Get("X-Correlation-ID"))
	assert.Empty(t, got.Header.Get("Content-Type"), "no body")
}

func TestRoutingHeadersOnlyForFunctionalModules(t *testing.T) {
	target := &recordingPeer{body: okEnvelope}
	server := httptest.NewServer(target)
	defer server.Close()
	client := newTestClient(t, peer.ClientConfig{AllowHTTP: true})

	for module, routed := range map[v221.ModuleID]bool{
		v221.ModuleLocations: true, v221.ModuleSessions: true, v221.ModuleCommands: true,
		v221.ModuleCredentials: false, v221.ModuleVersions: false, v221.ModuleHubClientInfo: false,
	} {
		_, err := client.Do(context.Background(), peer.Request{
			Token: "token", From: ourParty, ToCountryCode: "NL", ToPartyId: "EMS",
			Module: module, Method: http.MethodGet, URL: server.URL + "/ocpi/" + string(module),
		})
		require.NoError(t, err)
		got := target.last(t)
		for _, header := range []string{"OCPI-from-country-code", "OCPI-from-party-id", "OCPI-to-country-code", "OCPI-to-party-id"} {
			assert.Equal(t, routed, got.Header.Get(header) != "", "%s %s", module, header)
		}
	}
}

// The response_url of a command can hold a secret of the eMSP, and the URL of a real-time
// authorization has the uid of a card: they must not reach the traces.
func TestAURLWithASecretHasNoSpan(t *testing.T) {
	before := otel.GetTracerProvider()
	t.Cleanup(func() { otel.SetTracerProvider(before) })
	_, exporter := testutil.GetTracer()
	server := httptest.NewServer(&recordingPeer{body: okEnvelope})
	t.Cleanup(server.Close)
	client := newTestClient(t, peer.ClientConfig{AllowHTTP: true})

	for module, spans := range map[v221.ModuleID]int{v221.ModuleCommands: 0, v221.ModuleTokens: 0, v221.ModuleSessions: 1} {
		exporter.Reset()
		resp, err := client.Do(context.Background(), peer.Request{Token: "token", Module: module, Method: http.MethodPost, URL: server.URL + "/callback/secret"})
		require.NoError(t, err)
		assert.Equal(t, http.StatusOK, resp.HTTPStatus)
		assert.Len(t, exporter.GetSpans(), spans, module)
	}
}

func TestClientCallsOnlyHttpsWithoutCredentials(t *testing.T) {
	client := newTestClient(t, peer.ClientConfig{})
	for _, bad := range []string{
		"http://emsp.example.com/ocpi/versions",
		"https://user:secret@emsp.example.com/ocpi/versions",
		"https://emsp.example.com/ocpi/versions#part",
		"/ocpi/versions",
		"ftp://emsp.example.com/versions",
		"https:///versions",
	} {
		_, err := client.CheckURL(bad)
		assert.ErrorIs(t, err, peer.ErrInvalidPeerURL, bad)
		resp, err := client.Do(context.Background(), peer.Request{Token: "token", Module: v221.ModuleVersions, Method: http.MethodGet, URL: bad})
		assert.ErrorIs(t, err, peer.ErrInvalidPeerURL, bad)
		assert.Equal(t, peer.ClientError, peer.Classify(resp, err))
	}
	u, err := client.CheckURL("https://emsp.example.com/ocpi/versions")
	require.NoError(t, err)
	assert.Equal(t, "emsp.example.com", u.Host)

	_, err = newTestClient(t, peer.ClientConfig{AllowHTTP: true}).CheckURL("http://emsp.example.com/ocpi/versions")
	assert.NoError(t, err, "allow_http")
}

func TestRequestsGoThroughTheEgressProxy(t *testing.T) {
	var mu sync.Mutex
	var lines []string
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		lines = append(lines, r.Method+" "+r.RequestURI)
		mu.Unlock()
		_, _ = w.Write([]byte(okEnvelope))
	}))
	defer proxy.Close()
	client := newTestClient(t, peer.ClientConfig{EgressProxyURL: proxy.URL, AllowHTTP: true})

	// the host does not exist: only the proxy can answer
	resp, err := client.Do(context.Background(), peer.Request{
		Token: "token", Module: v221.ModuleVersions, Method: http.MethodGet, URL: "http://emsp.invalid/ocpi/versions",
	})
	require.NoError(t, err)
	assert.Equal(t, peer.Success, peer.Classify(resp, err))
	mu.Lock()
	defer mu.Unlock()
	assert.Equal(t, []string{"GET http://emsp.invalid/ocpi/versions"}, lines, "the absolute form of a request to a proxy")
}

func TestAnswersThatAreTooLargeOrNotOcpi(t *testing.T) {
	target := &recordingPeer{body: `{"data":"` + strings.Repeat("x", 200) + `","status_code":1000}`}
	server := httptest.NewServer(target)
	defer server.Close()
	client := newTestClient(t, peer.ClientConfig{AllowHTTP: true, MaxResponseBytes: 100})
	request := peer.Request{Token: "token", Module: v221.ModuleVersions, Method: http.MethodGet, URL: server.URL + "/ocpi/versions"}

	resp, err := client.Do(context.Background(), request)
	var protocolError *peer.ProtocolError
	require.ErrorAs(t, err, &protocolError)
	assert.Equal(t, http.StatusOK, protocolError.HTTPStatus)
	assert.Nil(t, resp)
	assert.Equal(t, peer.Retryable, peer.Classify(resp, err))

	target.body = "<html>maintenance</html>"
	resp, err = client.Do(context.Background(), request)
	require.NoError(t, err)
	assert.Nil(t, resp.Envelope)
	assert.Equal(t, peer.Retryable, peer.Classify(resp, err), "a 2xx answer without an envelope")
}

func TestATimeoutIsATransportError(t *testing.T) {
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	defer server.Close()
	defer close(release)
	client := newTestClient(t, peer.ClientConfig{AllowHTTP: true, Timeout: 50 * time.Millisecond})

	resp, err := client.Do(context.Background(), peer.Request{Token: "token", Module: v221.ModuleVersions, Method: http.MethodGet, URL: server.URL + "/ocpi/versions"})
	var transportError *peer.TransportError
	require.ErrorAs(t, err, &transportError)
	assert.NotContains(t, err.Error(), "/ocpi/versions", "a URL can name the token of a driver")
	assert.Nil(t, resp)
	assert.Equal(t, peer.Retryable, peer.Classify(resp, err))
}

func TestARedirectIsNotFollowed(t *testing.T) {
	elsewhere := &recordingPeer{body: okEnvelope}
	other := httptest.NewServer(elsewhere)
	defer other.Close()
	server := httptest.NewServer(http.RedirectHandler(other.URL+"/ocpi/versions", http.StatusFound))
	defer server.Close()
	client := newTestClient(t, peer.ClientConfig{AllowHTTP: true})

	resp, err := client.Do(context.Background(), peer.Request{Token: "token", Module: v221.ModuleVersions, Method: http.MethodGet, URL: server.URL + "/ocpi/versions"})
	require.NoError(t, err)
	assert.Equal(t, http.StatusFound, resp.HTTPStatus)
	assert.Empty(t, elsewhere.requests, "the target of the redirect is never called")
	assert.Equal(t, peer.ClientError, peer.Classify(resp, err))
}

func TestClassify(t *testing.T) {
	envelope := func(code int) *v221.RawResponse { return &v221.RawResponse{StatusCode: code} }
	for name, tc := range map[string]struct {
		resp *peer.Response
		err  error
		want peer.Outcome
	}{
		"200 and 1000":            {&peer.Response{HTTPStatus: 200, Envelope: envelope(1000)}, nil, peer.Success},
		"201 and 1000":            {&peer.Response{HTTPStatus: 201, Envelope: envelope(1000)}, nil, peer.Success},
		"404":                     {&peer.Response{HTTPStatus: 404}, nil, peer.Unknown},
		"200 and 2003":            {&peer.Response{HTTPStatus: 200, Envelope: envelope(2003)}, nil, peer.Unknown},
		"404 and 2004":            {&peer.Response{HTTPStatus: 404, Envelope: envelope(2004)}, nil, peer.Unknown},
		"401":                     {&peer.Response{HTTPStatus: 401, Envelope: envelope(2000)}, nil, peer.Unauthorized},
		"403":                     {&peer.Response{HTTPStatus: 403}, nil, peer.Unauthorized},
		"400 and 2001":            {&peer.Response{HTTPStatus: 400, Envelope: envelope(2001)}, nil, peer.ClientError},
		"200 and 2000":            {&peer.Response{HTTPStatus: 200, Envelope: envelope(2000)}, nil, peer.ClientError},
		"405 without an envelope": {&peer.Response{HTTPStatus: 405}, nil, peer.ClientError},
		"500":                     {&peer.Response{HTTPStatus: 500}, nil, peer.Retryable},
		"503 and 3000":            {&peer.Response{HTTPStatus: 503, Envelope: envelope(3000)}, nil, peer.Retryable},
		"200 and 3001":            {&peer.Response{HTTPStatus: 200, Envelope: envelope(3001)}, nil, peer.Retryable},
		"502 and 4001":            {&peer.Response{HTTPStatus: 502, Envelope: envelope(4001)}, nil, peer.Retryable},
		"200 and 4002":            {&peer.Response{HTTPStatus: 200, Envelope: envelope(4002)}, nil, peer.Retryable},
		"404 and 4001":            {&peer.Response{HTTPStatus: 404, Envelope: envelope(4001)}, nil, peer.Retryable},
		"400 and 4003":            {&peer.Response{HTTPStatus: 400, Envelope: envelope(4003)}, nil, peer.Retryable},
		"200 without an envelope": {&peer.Response{HTTPStatus: 200}, nil, peer.Retryable},
		"a transport error":       {nil, &peer.TransportError{Err: errors.New("refused")}, peer.Retryable},
		"an invalid url":          {nil, peer.ErrInvalidPeerURL, peer.ClientError},
	} {
		assert.Equal(t, tc.want, peer.Classify(tc.resp, tc.err), name)
	}
}
