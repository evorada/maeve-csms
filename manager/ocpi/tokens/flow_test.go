// SPDX-License-Identifier: Apache-2.0

package tokens_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	clone "github.com/huandu/go-clone/generic"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/utils/clock"

	"github.com/thoughtworks/maeve-csms/manager/config"
	"github.com/thoughtworks/maeve-csms/manager/handlers"
	"github.com/thoughtworks/maeve-csms/manager/money"
	"github.com/thoughtworks/maeve-csms/manager/ocpi/cpo"
	"github.com/thoughtworks/maeve-csms/manager/ocpi/internal/ocpitest"
	"github.com/thoughtworks/maeve-csms/manager/ocpi/peer"
	"github.com/thoughtworks/maeve-csms/manager/ocpi/v221"
	types "github.com/thoughtworks/maeve-csms/manager/ocpp/ocpp16"
	"github.com/thoughtworks/maeve-csms/manager/server"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/transport"
	"github.com/thoughtworks/maeve-csms/manager/transport/tap"
)

const (
	flowOrg     = "0193b2c4-0000-7000-8000-0000000000a1"
	flowStation = "acme01.CP001"
	flowUid     = "04C1D2E3F4A580"
	flowConn    = "00000000-0000-4000-8000-000000000001"
)

// manager is the whole manager as it is configured, with the tenant acme, its party
// DE*ACM, a station at a published location and a connection to a fake eMSP.
type manager struct {
	*config.Config
	emsp   *ocpitest.FakeEMSP
	server *httptest.Server
	router *handlers.Router
	sent   []*transport.Message // to the station
}

func newManager(t *testing.T) *manager {
	t.Helper()
	ctx := context.Background()
	t.Setenv("ENVIRONMENT", "dev")
	t.Setenv("OCPI_TOKEN_KEYS", "k1:"+base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{7}, peer.TokenKeySize)))
	cfg := clone.Clone(&config.DefaultConfig)
	cfg.Api.Auth.Mode = "dev"
	cfg.Transport.Type = "mqtt"
	cfg.Events.RelayEnabled = false
	cfg.Jobs.Runner = "local"
	cfg.Nats = nil
	cfg.ContractCertValidator.Ocsp.RootCertProvider.File.FileNames = []string{"../../config/testdata/root_ca.pem"}
	require.NoError(t, cfg.Load(strings.NewReader(`
[ocpi]
mode = "multi_party"
addr = ":9411"
public_url_template = "http://{slug}.ocpi.example.com"

[ocpi.peer]
allow_direct = true
allow_http = true

[ocpi.tokens]
active_key = "k1"
`)))
	settings, err := config.Configure(ctx, cfg)
	require.NoError(t, err)
	m := &manager{Config: settings, emsp: ocpitest.NewFakeEMSP()}
	t.Cleanup(m.emsp.Close)
	m.router = tap.UnwrapHandler(settings.Ocpp16Handler).(*handlers.Router)
	m.router.Emitter = transport.EmitterFunc(func(_ context.Context, _ transport.OcppVersion, _ string, msg *transport.Message) error {
		m.sent = append(m.sent, msg)
		return nil
	})
	s := settings.Storage
	m.server = httptest.NewServer(server.NewOcpiCpoHandler(cpo.NewServer(cpo.Deps{Tenants: s, Parties: s, Connections: s, Credentials: settings.OcpiConnections,
		Locations: settings.OcpiLocations, Assets: s, LocationIndex: s, Sessions: s, Cdrs: s, Tariffs: s, Tokens: s, Tx: s,
		Hubs: settings.OcpiHubs, Clock: clock.RealClock{}, Config: settings.OcpiCpo})))
	t.Cleanup(m.server.Close)

	tenant := &store.Tenant{OrgId: flowOrg, Path: store.OrgPathLabel(flowOrg), Slug: "acme", OrgKey: "acme01",
		Hostnames: []string{"acme.ocpi.example.com"},
		Parties:   []store.TenantParty{{Id: "party-a", Role: "CPO", CountryCode: "DE", PartyId: "ACM", Name: "Acme Charging"}}}
	require.NoError(t, s.PutTenant(ctx, tenant))
	require.NoError(t, cpo.SyncTenantParties(ctx, s, tenant))
	require.NoError(t, s.SetChargeStationAuth(ctx, flowStation, &store.ChargeStationAuth{SecurityProfile: store.TLSWithBasicAuth, OrgId: flowOrg}))
	published, group := m.tariff(t, "PUBLISHED", 5000), m.tariff(t, "GROUP", 1000)
	loc := &store.AssetLocation{OrgId: flowOrg, PartyRef: "party-a", OcpiId: "LOC1", Address: "Example Street 1", City: "Exampletown",
		Country: "DEU", Latitude: "52.52", Longitude: "13.405", TimeZone: "Europe/Berlin", Publish: true}
	require.NoError(t, s.CreateAssetLocation(ctx, loc))
	require.NoError(t, s.CreateAssetEvse(ctx, &store.AssetEvse{OrgId: flowOrg, LocationId: loc.Id, StationKey: flowStation, OcppEvseId: 1,
		Connectors: []*store.AssetConnector{{OcppConnectorId: 1, Standard: "IEC_62196_T2", Format: "SOCKET", PowerType: "AC_3_PHASE",
			MaxVoltage: 400, MaxAmperage: 32, TariffRef: &published.Id}}}))
	// a group of the tenant whose prefix is that of the card of the eMSP
	staff := &store.TokenGroup{OrgId: flowOrg, Name: "staff", PrefixMatch: true, OverrideTariffRef: &group.Id}
	require.NoError(t, s.CreateTokenGroup(ctx, staff))
	require.NoError(t, s.SetToken(ctx, &store.Token{OrgId: flowOrg, CountryCode: "DE", PartyId: "ACM", Type: "RFID", Uid: "04C1",
		ContractId: "DEACM0001", Issuer: "Acme", Valid: true, CacheMode: store.CacheModeAlways}))
	require.NoError(t, s.SetTokenGroup(ctx, flowOrg, "04C1", &staff.Id))

	token := "token-of-the-connection"
	m.emsp.Accept(token)
	sealed, err := settings.OcpiTokenSealer.Seal(token)
	require.NoError(t, err)
	require.NoError(t, s.CreateOcpiConnection(ctx, &store.OcpiConnection{
		Id: flowConn, OrgId: flowOrg, PartyRef: "party-a", Name: "peer", Kind: store.OcpiConnectionKindDirect,
		Purpose: store.OcpiConnectionPurposeRoaming, Status: store.OcpiConnectionStatusConnected,
		InitiatedBy: store.OcpiConnectionInitiatorUs, Version: "2.2.1",
		PeerVersionsUrl: m.emsp.VersionsURL(), PeerVersionUrl: m.emsp.VersionURL(),
		PeerRoles: []store.OcpiPeerRole{{Role: "EMSP", CountryCode: "NL", PartyId: "EMS"}},
		PeerEndpoints: []store.OcpiPeerEndpoint{
			{Identifier: "tokens", Role: "SENDER", Url: m.emsp.ModuleURL(v221.ModuleTokens)},
			{Identifier: "sessions", Role: "RECEIVER", Url: m.emsp.ModuleURL(v221.ModuleSessions)},
			{Identifier: "cdrs", Role: "RECEIVER", Url: m.emsp.ModuleURL(v221.ModuleCdrs)},
		},
		InboundTokenHash: peer.HashToken("token-of-the-peer"), OutboundToken: &sealed,
	}))
	return m
}

func (m *manager) tariff(t *testing.T, ocpiId string, price money.Amount) *store.Tariff {
	t.Helper()
	tariff := &store.Tariff{OrgId: flowOrg, PartyRef: "party-a", OcpiId: ocpiId, Name: ocpiId}
	require.NoError(t, m.Storage.CreateTariff(context.Background(), tariff, &store.TariffVersion{Currency: "EUR", CreatedBy: "user:alice",
		Elements: []store.TariffElement{{PriceComponents: []store.PriceComponent{{Type: store.PriceComponentEnergy, Price: price, StepSize: 1}}}}}))
	return tariff
}

// call sends a message of the station and decodes the answer.
func (m *manager) call(t *testing.T, action string, req, resp any) {
	t.Helper()
	payload, err := json.Marshal(req)
	require.NoError(t, err)
	m.sent = nil
	m.router.Handle(context.Background(), flowStation, &transport.Message{MessageType: transport.MessageTypeCall, Action: action,
		MessageId: action, RequestPayload: payload})
	require.Len(t, m.sent, 1)
	require.Equal(t, transport.MessageTypeCallResult, m.sent[0].MessageType, m.sent[0].ErrorDescription)
	require.NoError(t, json.Unmarshal(m.sent[0].ResponsePayload, resp))
}

// push does what the consumer of the events and the push worker do.
func (m *manager) push(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	_, err := m.Storage.RelayOutboxEvents(ctx, store.MaxOutboxEventListLimit, func(ctx context.Context, evs []*store.OutboxEvent) (int, error) {
		for i, ev := range evs {
			if err := m.OcpiPushEnqueuer.Handle(ctx, ev.Type, ev.OrgId, ev.Data); err != nil {
				return i, err
			}
		}
		return len(evs), nil
	})
	require.NoError(t, err)
	for item := m.OcpiPushWorker.Claim(ctx); item != nil; item = m.OcpiPushWorker.Claim(ctx) {
		m.OcpiPushWorker.Process(ctx, item)
	}
}

// A driver of an eMSP charges: the eMSP sends the token, the station presents it, and the
// session and the CDR go to that eMSP, at the published price.
func TestARoamingSession(t *testing.T) {
	for name, tc := range map[string]struct {
		whitelist  v221.WhitelistType
		authMethod v221.AuthMethod
		reference  *string
	}{
		"of a token on the whitelist":                {v221.WhitelistAllowed, v221.AuthMethodWhitelist, nil},
		"that the eMSP authorized when it was asked": {v221.WhitelistNever, v221.AuthMethodAuthRequest, new("REF-42")},
	} {
		t.Run(name, func(t *testing.T) {
			m := newManager(t)
			ctx := context.Background()
			token := v221.Token{CountryCode: "NL", PartyId: "EMS", Uid: flowUid, Type: v221.TokenTypeRFID, ContractId: "NL-EMS-C12345678-X",
				Issuer: "Example Mobility", Valid: true, Whitelist: tc.whitelist, LastUpdated: v221.DateTime{Time: time.Now().Add(-time.Hour)}}
			answer, err := ocpitest.Call(ctx, ocpitest.ClientTo(m.server), http.MethodPut,
				"http://acme.ocpi.example.com/DEACM/cpo/2.2.1/tokens/NL/EMS/"+flowUid, "token-of-the-peer", token,
				"OCPI-from-country-code", "NL", "OCPI-from-party-id", "EMS", "OCPI-to-country-code", "DE", "OCPI-to-party-id", "ACM")
			require.NoError(t, err)
			require.Equal(t, v221.StatusSuccess, answer.StatusCode, answer.StatusMessage)
			authorizePath := "/2.2.1/tokens/" + flowUid + "/authorize"
			m.emsp.Script(http.MethodPost, authorizePath, ocpitest.Scripted{Data: v221.AuthorizationInfo{
				Allowed: v221.AllowedTypeAllowed, Token: token, AuthorizationReference: tc.reference}})

			start := time.Now().Add(-time.Hour).UTC().Truncate(time.Second)
			var authorized types.AuthorizeResponseJson
			m.call(t, "Authorize", types.AuthorizeJson{IdTag: flowUid}, &authorized)
			require.Equal(t, types.AuthorizeResponseJsonIdTagInfoStatusAccepted, authorized.IdTagInfo.Status)
			var started types.StartTransactionResponseJson
			m.call(t, "StartTransaction", types.StartTransactionJson{ConnectorId: 1, IdTag: strings.ToLower(flowUid),
				Timestamp: start.Format(time.RFC3339)}, &started)
			require.Equal(t, types.StartTransactionResponseJsonIdTagInfoStatusAccepted, started.IdTagInfo.Status)
			m.push(t)

			calls := 0
			if tc.reference != nil {
				calls = 1
			}
			assert.Len(t, m.emsp.RequestsTo(http.MethodPost, authorizePath), calls, "Authorize and StartTransaction ask once")
			var session v221.Session
			sent := m.toEmsp(http.MethodPut, "/2.2.1/sessions/DE/ACM/")
			require.Len(t, sent, 1)
			require.NoError(t, json.Unmarshal(sent[0].Body, &session))
			assert.Equal(t, v221.SessionStatusActive, session.Status)
			assert.Equal(t, tc.authMethod, session.AuthMethod)
			assert.Equal(t, tc.reference, session.AuthorizationReference)
			assert.Equal(t, token.CdrToken(), session.CdrToken)
			assert.Equal(t, "LOC1", session.LocationId)
			assert.Equal(t, "EMS", sent[0].Header.Get("OCPI-to-party-id"))

			var stopped types.StopTransactionResponseJson
			m.call(t, "StopTransaction", types.StopTransactionJson{IdTag: new(flowUid), MeterStop: 10000, TransactionId: started.TransactionId,
				Timestamp: start.Add(time.Hour).Format(time.RFC3339)}, &stopped)
			require.NotNil(t, stopped.IdTagInfo)
			assert.Equal(t, types.StopTransactionResponseJsonIdTagInfoStatusAccepted, stopped.IdTagInfo.Status)
			m.push(t)

			assert.Len(t, m.emsp.RequestsTo(http.MethodPost, authorizePath), calls, "a stop asks nobody")
			sent = m.toEmsp("", "/2.2.1/sessions/DE/ACM/")
			require.Len(t, sent, 2)
			assert.Contains(t, string(sent[1].Body), `"status":"COMPLETED"`)
			var cdr v221.CDR
			sent = m.emsp.RequestsTo(http.MethodPost, "/2.2.1/cdrs")
			require.Len(t, sent, 1)
			require.NoError(t, json.Unmarshal(sent[0].Body, &cdr))
			assert.Equal(t, &session.Id, cdr.SessionId)
			assert.Equal(t, tc.authMethod, cdr.AuthMethod)
			assert.Equal(t, tc.reference, cdr.AuthorizationReference)
			assert.Equal(t, token.CdrToken(), cdr.CdrToken)
			assert.Equal(t, 10.0, cdr.TotalEnergy)
			require.Len(t, cdr.Tariffs, 1)
			assert.Equal(t, "PUBLISHED", cdr.Tariffs[0].Id, "not the tariff of the group whose prefix the card has")

			// the CDR of the tenant has the token of the eMSP and no group
			native, err := m.Storage.LookupCdrByOcpiId(ctx, cdr.Id)
			require.NoError(t, err)
			require.NotNil(t, native)
			assert.Equal(t, store.CdrToken{Uid: flowUid, Type: "RFID", ContractId: "NL-EMS-C12345678-X", CountryCode: "NL",
				PartyId: "EMS"}, native.Token)
		})
	}
}

// toEmsp are the requests with the method ("" is any) under the path.
func (m *manager) toEmsp(method, prefix string) []ocpitest.Request {
	var out []ocpitest.Request
	for _, r := range m.emsp.Requests() {
		if strings.HasPrefix(r.Path, prefix) && (method == "" || r.Method == method) {
			out = append(out, r)
		}
	}
	return out
}
