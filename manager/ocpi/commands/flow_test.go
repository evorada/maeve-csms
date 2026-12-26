// SPDX-License-Identifier: Apache-2.0

package commands_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	clone "github.com/huandu/go-clone/generic"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/utils/clock"

	"github.com/thoughtworks/maeve-csms/manager/config"
	"github.com/thoughtworks/maeve-csms/manager/handlers"
	"github.com/thoughtworks/maeve-csms/manager/handlers/ocpp16"
	"github.com/thoughtworks/maeve-csms/manager/handlers/ocpp201"
	"github.com/thoughtworks/maeve-csms/manager/money"
	"github.com/thoughtworks/maeve-csms/manager/ocpi/cpo"
	"github.com/thoughtworks/maeve-csms/manager/ocpi/internal/ocpitest"
	"github.com/thoughtworks/maeve-csms/manager/ocpi/peer"
	"github.com/thoughtworks/maeve-csms/manager/ocpi/v221"
	"github.com/thoughtworks/maeve-csms/manager/server"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/transport"
	"github.com/thoughtworks/maeve-csms/manager/transport/tap"
)

const (
	flowOrg     = "0193b2c4-0000-7000-8000-0000000000a1"
	flowStation = "acme01.CP001"
	flowConn    = "00000000-0000-4000-8000-000000000001"
)

type object = map[string]any

// manager is the whole manager as it is configured, with the tenant acme, its party
// DE*ACM, a station of the OCPP version at a published location and a connection to a fake
// eMSP, which can be the ad hoc payment of the platform. more is added to the settings.
type manager struct {
	*config.Config
	emsp    *ocpitest.FakeEMSP
	server  *httptest.Server
	router  *handlers.Router
	evseUid string

	mu   sync.Mutex
	sent []*transport.Message // to the station
}

func newManager(t *testing.T, version transport.OcppVersion, payments bool, more string) *manager {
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
`+more)))
	settings, err := config.Configure(ctx, cfg)
	require.NoError(t, err)
	m := &manager{Config: settings, emsp: ocpitest.NewFakeEMSP()}
	t.Cleanup(m.emsp.Close)
	emitter := transport.EmitterFunc(func(_ context.Context, _ transport.OcppVersion, _ string, msg *transport.Message) error {
		m.mu.Lock()
		defer m.mu.Unlock()
		m.sent = append(m.sent, msg)
		return nil
	})
	handler := settings.Ocpp16Handler
	if version == transport.OcppVersion201 {
		handler = settings.Ocpp201Handler
	}
	m.router = tap.UnwrapHandler(handler).(*handlers.Router)
	m.router.Emitter = emitter
	settings.CommandDispatcher.Senders = map[transport.OcppVersion]handlers.RawCallMaker{
		transport.OcppVersion16: ocpp16.NewCallMaker(emitter), transport.OcppVersion201: ocpp201.NewCallMaker(emitter)}
	s := settings.Storage
	m.server = httptest.NewServer(server.NewOcpiCpoHandler(cpo.NewServer(cpo.Deps{Tenants: s, Parties: s, Connections: s, Credentials: settings.OcpiConnections,
		Locations: settings.OcpiLocations, Assets: s, LocationIndex: s, Sessions: s, Cdrs: s, Tariffs: s, Tokens: s, Tx: s,
		Commands: settings.OcpiCommands, Clock: clock.RealClock{}, Config: settings.OcpiCpo})))
	t.Cleanup(m.server.Close)

	tenant := &store.Tenant{OrgId: flowOrg, Path: store.OrgPathLabel(flowOrg), Slug: "acme", OrgKey: "acme01",
		Hostnames: []string{"acme.ocpi.example.com"},
		Parties:   []store.TenantParty{{Id: "party-a", Role: "CPO", CountryCode: "DE", PartyId: "ACM", Name: "Acme Charging"}}}
	require.NoError(t, s.PutTenant(ctx, tenant))
	require.NoError(t, cpo.SyncTenantParties(ctx, s, tenant))
	require.NoError(t, s.SetChargeStationAuth(ctx, flowStation, &store.ChargeStationAuth{SecurityProfile: store.TLSWithBasicAuth, OrgId: flowOrg}))
	require.NoError(t, s.SetChargeStationRuntimeDetails(ctx, flowStation, &store.ChargeStationRuntimeDetails{OcppVersion: strings.TrimPrefix(string(version), "ocpp")}))
	require.NoError(t, s.SetChargeStationStatus(ctx, flowStation, &store.ChargeStationStatus{Connected: true}))
	loc := &store.AssetLocation{OrgId: flowOrg, PartyRef: "party-a", OcpiId: "LOC1", Address: "Example Street 1", City: "Exampletown",
		Country: "DEU", Latitude: "52.52", Longitude: "13.405", TimeZone: "Europe/Berlin", Publish: true}
	require.NoError(t, s.CreateAssetLocation(ctx, loc))
	evse := &store.AssetEvse{OrgId: flowOrg, LocationId: loc.Id, StationKey: flowStation, OcppEvseId: 1,
		Connectors: []*store.AssetConnector{{OcppConnectorId: 1, Standard: "IEC_62196_T2", Format: "SOCKET", PowerType: "AC_3_PHASE",
			MaxVoltage: 400, MaxAmperage: 32, TariffRef: m.tariff(t, "PUBLISHED", 5000), AdhocTariffRef: m.tariff(t, "ADHOC", 7000)}}}
	require.NoError(t, s.CreateAssetEvse(ctx, evse))
	m.evseUid = evse.Id

	token := "token-of-the-connection"
	m.emsp.Accept(token)
	sealed, err := settings.OcpiTokenSealer.Seal(token)
	require.NoError(t, err)
	kind, purpose := store.OcpiConnectionKindDirect, store.OcpiConnectionPurposeRoaming
	if payments {
		kind, purpose = store.OcpiConnectionKindInternal, store.OcpiConnectionPurposeAdhoc
	}
	require.NoError(t, s.CreateOcpiConnection(ctx, &store.OcpiConnection{
		Id: flowConn, OrgId: flowOrg, PartyRef: "party-a", Name: "peer", Kind: kind,
		Purpose: purpose, Status: store.OcpiConnectionStatusConnected,
		InitiatedBy: store.OcpiConnectionInitiatorUs, Version: "2.2.1",
		PeerVersionsUrl: m.emsp.VersionsURL(), PeerVersionUrl: m.emsp.VersionURL(),
		PeerRoles: []store.OcpiPeerRole{{Role: "EMSP", CountryCode: "NL", PartyId: "EMS"}},
		PeerEndpoints: []store.OcpiPeerEndpoint{
			{Identifier: "commands", Role: "SENDER", Url: m.emsp.ModuleURL(v221.ModuleCommands)},
			{Identifier: "sessions", Role: "RECEIVER", Url: m.emsp.ModuleURL(v221.ModuleSessions)},
			{Identifier: "cdrs", Role: "RECEIVER", Url: m.emsp.ModuleURL(v221.ModuleCdrs)},
		},
		InboundTokenHash: peer.HashToken("token-of-the-peer"), OutboundToken: &sealed,
	}))
	return m
}

func (m *manager) tariff(t *testing.T, ocpiId string, price money.Amount) *string {
	t.Helper()
	tariff := &store.Tariff{OrgId: flowOrg, PartyRef: "party-a", OcpiId: ocpiId, Name: ocpiId}
	require.NoError(t, m.Storage.CreateTariff(context.Background(), tariff, &store.TariffVersion{Currency: "EUR", CreatedBy: "user:alice",
		Elements: []store.TariffElement{{PriceComponents: []store.PriceComponent{{Type: store.PriceComponentEnergy, Price: price, StepSize: 1}}}}}))
	return &tariff.Id
}

// post sends a command of the eMSP and returns the answer.
func (m *manager) post(t *testing.T, command v221.CommandType, body object) string {
	t.Helper()
	body["response_url"] = m.emsp.VersionURL() + "/commands/" + string(command) + "/42"
	answer, err := ocpitest.Call(context.Background(), ocpitest.ClientTo(m.server), http.MethodPost,
		"http://acme.ocpi.example.com/DEACM/cpo/2.2.1/commands/"+string(command), "token-of-the-peer", body,
		"OCPI-from-country-code", "NL", "OCPI-from-party-id", "EMS", "OCPI-to-country-code", "DE", "OCPI-to-party-id", "ACM")
	require.NoError(t, err)
	require.Equal(t, v221.StatusSuccess, answer.StatusCode, answer.StatusMessage)
	return string(answer.Data)
}

// command sends a command of the eMSP, which must be accepted, and returns the call that
// the station gets.
func (m *manager) command(t *testing.T, command v221.CommandType, body object) (*transport.Message, object) {
	t.Helper()
	require.Contains(t, m.post(t, command, body), `"result":"ACCEPTED"`)
	call := m.received(t)
	require.Equal(t, transport.MessageTypeCall, call.MessageType)
	var payload object
	require.NoError(t, json.Unmarshal(call.RequestPayload, &payload))
	return call, payload
}

// received is the next message to the station.
func (m *manager) received(t *testing.T) *transport.Message {
	t.Helper()
	var msg *transport.Message
	require.Eventually(t, func() bool {
		m.mu.Lock()
		defer m.mu.Unlock()
		if len(m.sent) == 0 {
			return false
		}
		msg, m.sent = m.sent[0], m.sent[1:]
		return true
	}, 5*time.Second, 5*time.Millisecond)
	return msg
}

// answer answers the call of a command.
func (m *manager) answer(call *transport.Message, status string) {
	m.router.Handle(context.Background(), flowStation, &transport.Message{MessageType: transport.MessageTypeCallResult, Action: call.Action,
		MessageId: call.MessageId, RequestPayload: call.RequestPayload, ResponsePayload: json.RawMessage(`{"status": "` + status + `"}`)})
}

// accept accepts the call of a command, and returns the result that the eMSP gets.
func (m *manager) accept(t *testing.T, command v221.CommandType, call *transport.Message) string {
	t.Helper()
	m.answer(call, "Accepted")
	m.push(t)
	results := m.toEmsp(http.MethodPost, "/2.2.1/commands/"+string(command)+"/42")
	require.Len(t, results, 1)
	assert.Equal(t, "EMS", results[0].Header.Get("OCPI-to-party-id"))
	return string(results[0].Body)
}

// call sends a message of the station and returns the answer.
func (m *manager) call(t *testing.T, action string, req object) object {
	t.Helper()
	payload, err := json.Marshal(req)
	require.NoError(t, err)
	m.router.Handle(context.Background(), flowStation, &transport.Message{MessageType: transport.MessageTypeCall, Action: action,
		MessageId: action, RequestPayload: payload})
	answer := m.received(t)
	require.Equal(t, transport.MessageTypeCallResult, answer.MessageType, answer.ErrorDescription)
	var body object
	require.NoError(t, json.Unmarshal(answer.ResponsePayload, &body))
	return body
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

// station is how a charge station of an OCPP version starts and stops what it is told to.
type station interface {
	start(t *testing.T, m *manager, call object, at time.Time)
	// stop stops the transaction that the call names.
	stop(t *testing.T, m *manager, call object, at time.Time)
}

type station16 struct{ idTag string }

func (s *station16) start(t *testing.T, m *manager, call object, at time.Time) {
	assert.Equal(t, 1.0, call["connectorId"])
	s.idTag = call["idTag"].(string)
	assert.LessOrEqual(t, len(s.idTag), 20)
	authorized := m.call(t, "Authorize", object{"idTag": s.idTag})
	require.Equal(t, "Accepted", authorized["idTagInfo"].(object)["status"])
	started := m.call(t, "StartTransaction", object{"connectorId": 1, "idTag": s.idTag, "meterStart": 0, "timestamp": at.Format(time.RFC3339)})
	require.Equal(t, "Accepted", started["idTagInfo"].(object)["status"])
}

func (s *station16) stop(t *testing.T, m *manager, call object, at time.Time) {
	stopped := m.call(t, "StopTransaction", object{"transactionId": call["transactionId"], "idTag": s.idTag, "meterStop": 10000,
		"timestamp": at.Format(time.RFC3339), "reason": "Remote"})
	require.Equal(t, "Accepted", stopped["idTagInfo"].(object)["status"])
}

type station201 struct{ tokenType string }

const transaction201 = "3f0e4a86-6f0b-4b0e-9d7e-3f1a5c0b7e11"

func (s station201) start(t *testing.T, m *manager, call object, at time.Time) {
	assert.Equal(t, 1.0, call["evseId"])
	assert.Equal(t, s.tokenType, call["idToken"].(object)["type"])
	require.NotZero(t, call["remoteStartId"])
	started := m.call(t, "TransactionEvent", object{"eventType": "Started", "seqNo": 0, "timestamp": at.Format(time.RFC3339), "triggerReason": "RemoteStart",
		"transactionInfo": object{"transactionId": transaction201, "remoteStartId": call["remoteStartId"]}, "idToken": call["idToken"],
		"evse": object{"id": 1, "connectorId": 1}, "meterValue": energy(at, "Transaction.Begin", 0)})
	require.Equal(t, "Accepted", started["idTokenInfo"].(object)["status"])
}

func (s station201) stop(t *testing.T, m *manager, call object, at time.Time) {
	assert.Equal(t, transaction201, call["transactionId"])
	m.call(t, "TransactionEvent", object{"eventType": "Ended", "seqNo": 1, "timestamp": at.Format(time.RFC3339), "triggerReason": "RemoteStop",
		"transactionInfo": object{"transactionId": transaction201, "stoppedReason": "Remote"}, "evse": object{"id": 1, "connectorId": 1},
		"meterValue": energy(at, "Transaction.End", 10000)})
}

func energy(at time.Time, readingContext string, wh int) []object {
	return []object{{"timestamp": at.Format(time.RFC3339), "sampledValue": []object{{"context": readingContext, "value": wh,
		"measurand": "Energy.Active.Import.Register"}}}}
}

// An app of an eMSP starts and stops a session: the eMSP gets the result of both commands,
// the session and the CDR.
func TestASessionOfAnApp(t *testing.T) {
	const longUid = "0b6d3c1e-8a51-4c8e-9a43-6f2f6f7f1c11"
	for name, tc := range map[string]struct {
		version       transport.OcppVersion
		station       station
		payments      bool // the eMSP is the ad hoc payment of the platform
		tokenType     v221.TokenType
		uid, tariffId string
	}{
		"OCPP 1.6, a card":                               {transport.OcppVersion16, &station16{}, false, v221.TokenTypeRFID, "04c1d2e3f4a580", "PUBLISHED"},
		"OCPP 1.6, a uid that is no idTag":               {transport.OcppVersion16, &station16{}, false, v221.TokenTypeAdHocUser, longUid, "PUBLISHED"},
		"OCPP 1.6, an ad hoc payment":                    {transport.OcppVersion16, &station16{}, true, v221.TokenTypeAdHocUser, longUid, "ADHOC"},
		"OCPP 2.0.1, a card":                             {transport.OcppVersion201, station201{"ISO14443"}, false, v221.TokenTypeRFID, "04c1d2e3f4a580", "PUBLISHED"},
		"OCPP 2.0.1, a driver without a card":            {transport.OcppVersion201, station201{"Central"}, false, v221.TokenTypeAppUser, longUid, "PUBLISHED"},
		"OCPP 2.0.1, an ad hoc payment, no ad hoc token": {transport.OcppVersion201, station201{"Central"}, true, v221.TokenTypeAppUser, longUid, "ADHOC"},
	} {
		t.Run(name, func(t *testing.T) {
			m := newManager(t, tc.version, tc.payments, "")
			at := time.Now().UTC().Truncate(time.Second)
			token := v221.Token{CountryCode: "NL", PartyId: "EMS", Uid: tc.uid, Type: tc.tokenType, ContractId: "NL-EMS-C12345678-X",
				Issuer: "Example Mobility", Valid: true, Whitelist: v221.WhitelistNever, LastUpdated: v221.DateTime{Time: at}}
			call, payload := m.command(t, v221.CommandTypeStartSession, object{"token": token, "location_id": "LOC1", "evse_uid": m.evseUid,
				"connector_id": "1", "authorization_reference": "REF-42"})
			assert.JSONEq(t, `{"result": "ACCEPTED"}`, m.accept(t, v221.CommandTypeStartSession, call))
			tc.station.start(t, m, payload, at)
			m.push(t)

			sent := m.toEmsp(http.MethodPut, "/2.2.1/sessions/DE/ACM/")
			require.Len(t, sent, 1)
			var session v221.Session
			require.NoError(t, json.Unmarshal(sent[0].Body, &session))
			assert.Equal(t, v221.SessionStatusActive, session.Status)
			assert.Equal(t, v221.AuthMethodCommand, session.AuthMethod)
			assert.Equal(t, "REF-42", *session.AuthorizationReference)
			assert.Equal(t, token.CdrToken(), session.CdrToken, "the uid of the token, not the alias")

			call, payload = m.command(t, v221.CommandTypeStopSession, object{"session_id": session.Id})
			assert.JSONEq(t, `{"result": "ACCEPTED"}`, m.accept(t, v221.CommandTypeStopSession, call))
			tc.station.stop(t, m, payload, at.Add(time.Hour))
			m.push(t)

			sent = m.toEmsp("", "/2.2.1/sessions/DE/ACM/"+session.Id)
			assert.Contains(t, string(sent[len(sent)-1].Body), `"status":"COMPLETED"`)
			sent = m.emsp.RequestsTo(http.MethodPost, "/2.2.1/cdrs")
			require.Len(t, sent, 1)
			var cdr v221.CDR
			require.NoError(t, json.Unmarshal(sent[0].Body, &cdr))
			assert.Equal(t, &session.Id, cdr.SessionId)
			assert.Equal(t, v221.AuthMethodCommand, cdr.AuthMethod)
			assert.Equal(t, "REF-42", *cdr.AuthorizationReference)
			assert.Equal(t, token.CdrToken(), cdr.CdrToken)
			assert.Equal(t, 10.0, cdr.TotalEnergy)
			require.Len(t, cdr.Tariffs, 1)
			assert.Equal(t, tc.tariffId, cdr.Tariffs[0].Id)
			assert.Empty(t, m.toEmsp(http.MethodPost, "/2.2.1/tokens/"), "the eMSP is not asked about its own command")
			left, err := m.Storage.ListOcpiPushes(context.Background(), flowConn, "", 0)
			require.NoError(t, err)
			assert.Empty(t, left, "nothing failed and nothing is left to send")
		})
	}
}

func TestAStationThatDoesNotAnswer(t *testing.T) {
	ctx := context.Background()
	m := newManager(t, transport.OcppVersion16, false, "\n[ocpi.commands]\nresult_timeout = \"1s\"\n")
	token := v221.Token{CountryCode: "NL", PartyId: "EMS", Uid: "04c1d2e3f4a580", Type: v221.TokenTypeRFID, ContractId: "NL-EMS-C12345678-X",
		Issuer: "Example Mobility", Valid: true, Whitelist: v221.WhitelistNever, LastUpdated: v221.DateTime{Time: time.Now()}}
	start := object{"token": token, "location_id": "LOC1", "evse_uid": m.evseUid, "connector_id": "1"}
	call, _ := m.command(t, v221.CommandTypeStartSession, start)
	// one that waits in the queue for the answer to the first
	require.Equal(t, `{"result":"ACCEPTED","timeout":1}`, m.post(t, v221.CommandTypeUnlockConnector,
		object{"location_id": "LOC1", "evse_uid": m.evseUid, "connector_id": "1"}))

	time.Sleep(1100 * time.Millisecond)
	require.NoError(t, m.CommandDispatcher.SweepJob().Run(ctx))
	m.push(t)
	for _, command := range []v221.CommandType{v221.CommandTypeStartSession, v221.CommandTypeUnlockConnector} {
		results := m.toEmsp(http.MethodPost, "/2.2.1/commands/"+string(command)+"/42")
		require.Len(t, results, 1, command)
		assert.JSONEq(t, `{"result": "TIMEOUT"}`, string(results[0].Body), command)
	}

	m.answer(call, "Accepted")
	require.NoError(t, m.CommandDispatcher.SweepJob().Run(ctx))
	m.push(t)
	assert.Len(t, m.toEmsp(http.MethodPost, "/2.2.1/commands/"), 2, "the eMSP gets one result for a command")
	started := m.call(t, "StartTransaction", object{"connectorId": 1, "idTag": token.Uid, "meterStart": 0, "timestamp": time.Now().UTC().Format(time.RFC3339)})
	assert.Equal(t, "Accepted", started["idTagInfo"].(object)["status"], "it started all the same")
}
