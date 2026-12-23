// SPDX-License-Identifier: Apache-2.0

package cpo

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	clockTest "k8s.io/utils/clock/testing"

	"github.com/thoughtworks/maeve-csms/manager/ocpi/connections"
	"github.com/thoughtworks/maeve-csms/manager/ocpi/peer"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/store/inmemory"
)

const (
	testOrg      = "0193b2c4-0000-7000-8000-000000000001"
	testOtherOrg = "0193b2c4-0000-7000-8000-000000000002"
	testHost     = "acme.ocpi.example.com"
	testTemplate = "https://{slug}.ocpi.example.com"

	// the tokens that the peers call us with
	tokenA         = "connected-token-of-party-a"
	tokenB         = "connected-token-of-party-b"
	tokenPending   = "token-a-of-a-pending-connection"
	tokenExpired   = "token-a-that-expired"
	tokenSuspended = "token-of-a-suspended-connection"
	tokenHub       = "token-of-a-hub-connection"
	tokenOtherOrg  = "token-of-a-party-of-another-org"
)

var testNow = time.Date(2026, 12, 22, 9, 0, 0, 0, time.UTC)

// fromHub are the headers of a request of the hub itself.
var fromHub = []string{peer.HeaderFromCountryCode, "DE", peer.HeaderFromPartyId, "HUB"}

// fixture is a tenant "acme" with the active parties DE*ACM and DE*BCM, the draft party
// DE*DRF and the retired party DE*RET, and connections of DE*ACM and DE*BCM.
type fixture struct {
	store  *inmemory.Store
	server *Server
	svc    *connections.Service
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	ctx := context.Background()
	clk := clockTest.NewFakePassiveClock(testNow)
	s := inmemory.NewStore(clk)

	tenant := &store.Tenant{
		OrgId: testOrg, Path: store.OrgPathLabel(testOrg), Slug: "acme", OrgKey: "acme01",
		Hostnames: []string{testHost},
		Parties: []store.TenantParty{
			{Id: "party-a", Role: "CPO", CountryCode: "DE", PartyId: "ACM", Name: "Acme Charging",
				Website: "https://acme.example.com", LogoUrl: "https://acme.example.com/logo.png"},
			{Id: "party-b", Role: "CPO", CountryCode: "DE", PartyId: "BCM"},
			{Id: "party-d", Role: "CPO", CountryCode: "DE", PartyId: "DRF", Status: "draft"},
			{Id: "party-r", Role: "CPO", CountryCode: "DE", PartyId: "RET", Status: "retired"},
		},
	}
	require.NoError(t, s.PutTenant(ctx, tenant))
	require.NoError(t, SyncTenantParties(ctx, s, tenant))
	other := &store.Tenant{
		OrgId: testOtherOrg, Path: store.OrgPathLabel(testOtherOrg), Slug: "other", OrgKey: "other1",
		Hostnames: []string{"other.ocpi.example.com"},
		Parties:   []store.TenantParty{{Id: "party-o", Role: "CPO", CountryCode: "DE", PartyId: "OTH"}},
	}
	require.NoError(t, s.PutTenant(ctx, other))
	require.NoError(t, SyncTenantParties(ctx, s, other))

	emsp := []store.OcpiPeerRole{{Role: "EMSP", CountryCode: "NL", PartyId: "EMS"}, {Role: "EMSP", CountryCode: "NL", PartyId: "EM2"}}
	for i, c := range []struct {
		org, party, token string
		kind              store.OcpiConnectionKind
		status            store.OcpiConnectionStatus
		createdAt         time.Time
		roles             []store.OcpiPeerRole
	}{
		{testOrg, "party-a", tokenA, store.OcpiConnectionKindDirect, store.OcpiConnectionStatusConnected, testNow, emsp},
		{testOrg, "party-b", tokenB, store.OcpiConnectionKindDirect, store.OcpiConnectionStatusConnected, testNow, emsp},
		{testOrg, "party-a", tokenPending, store.OcpiConnectionKindDirect, store.OcpiConnectionStatusPending, testNow.Add(-time.Hour), nil},
		{testOrg, "party-a", tokenExpired, store.OcpiConnectionKindDirect, store.OcpiConnectionStatusPending, testNow.Add(-31 * 24 * time.Hour), nil},
		{testOrg, "party-a", tokenSuspended, store.OcpiConnectionKindDirect, store.OcpiConnectionStatusSuspended, testNow, emsp},
		{testOrg, "party-a", tokenHub, store.OcpiConnectionKindHub, store.OcpiConnectionStatusConnected, testNow,
			[]store.OcpiPeerRole{{Role: "HUB", CountryCode: "DE", PartyId: "HUB"}}},
		{testOtherOrg, "party-o", tokenOtherOrg, store.OcpiConnectionKindDirect, store.OcpiConnectionStatusConnected, testNow, emsp},
	} {
		require.NoError(t, s.CreateOcpiConnection(ctx, &store.OcpiConnection{
			Id:    "00000000-0000-4000-8000-00000000000" + string(rune('1'+i)),
			OrgId: c.org, PartyRef: c.party, Name: c.token, Kind: c.kind,
			Purpose: store.OcpiConnectionPurposeRoaming, Status: c.status, InitiatedBy: store.OcpiConnectionInitiatorUs,
			PeerRoles: c.roles, InboundTokenHash: peer.HashToken(c.token), CreatedAt: c.createdAt, UpdatedAt: c.createdAt,
		}))
	}

	sealer, err := peer.NewTokenSealer(map[string][]byte{"k1": bytes.Repeat([]byte{7}, peer.TokenKeySize)}, "k1")
	require.NoError(t, err)
	client, err := peer.NewClient(peer.ClientConfig{AllowHTTP: true, Timeout: 5 * time.Second, MaxResponseBytes: 1 << 20}, sealer)
	require.NoError(t, err)
	svc := &connections.Service{
		Tenants: s, Parties: s, Connections: s, Pushes: s, Tokens: s, Tx: s, Peer: client, Sealer: sealer, Clock: clk,
		Config: connections.Config{PublicURLTemplate: testTemplate},
	}
	t.Cleanup(svc.Wait)
	server := NewServer(Deps{
		Tenants: s, Parties: s, Connections: s, Credentials: svc, Clock: clk,
		Config: Config{PublicURLTemplate: testTemplate, MaxRequestBytes: 64, DefaultLimit: 10, MaxLimit: 20, TokenALifetime: 720 * time.Hour},
	})
	return &fixture{store: s, server: server, svc: svc}
}

// call makes a request to the server; token "" sends no Authorization header, a token is
// sent base64-encoded as OCPI 2.2.1 says.
func (f *fixture) call(t *testing.T, method, url, token string, body io.Reader, headers ...string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, url, body)
	if token != "" {
		req.Header.Set("Authorization", "Token "+base64.StdEncoding.EncodeToString([]byte(token)))
	}
	for i := 0; i+1 < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}
	rec := httptest.NewRecorder()
	f.server.Handler().ServeHTTP(rec, req)
	return rec
}

type envelope struct {
	Data          json.RawMessage `json:"data"`
	StatusCode    int             `json:"status_code"`
	StatusMessage string          `json:"status_message"`
	Timestamp     string          `json:"timestamp"`
}

func decodeEnvelope(t *testing.T, rec *httptest.ResponseRecorder) envelope {
	t.Helper()
	require.Equal(t, "application/json", rec.Header().Get("Content-Type"), "an OCPI answer: %s", rec.Body.String())
	var env envelope
	require.NoError(t, json.NewDecoder(strings.NewReader(rec.Body.String())).Decode(&env))
	return env
}

// isPlainNotFound reports an answer of http.NotFound: no OCPI envelope.
func isPlainNotFound(rec *httptest.ResponseRecorder) bool {
	return rec.Code == http.StatusNotFound && !strings.HasPrefix(rec.Header().Get("Content-Type"), "application/json")
}
