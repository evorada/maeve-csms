// SPDX-License-Identifier: Apache-2.0

package commands

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	clocktest "k8s.io/utils/clock/testing"

	"github.com/thoughtworks/maeve-csms/manager/commands"
	"github.com/thoughtworks/maeve-csms/manager/ocpi/hubs"
	"github.com/thoughtworks/maeve-csms/manager/ocpi/peer"
	"github.com/thoughtworks/maeve-csms/manager/ocpi/push"
	"github.com/thoughtworks/maeve-csms/manager/ocpi/v221"
	"github.com/thoughtworks/maeve-csms/manager/ocpp/ocpp16"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/store/inmemory"
)

const (
	testOrg      = "0193b2c4-0000-7000-8000-0000000000a1"
	station16    = "acme01.CP16"
	station16b   = "acme01.CP16B"
	station201   = "acme01.CP201"
	testUid      = "04C1D2E3F4A580"
	testLongUid  = "0b6d3c1e-8a51-4c8e-9a43-6f2f6f7f1c11"
	responseUrl  = "https://emsp.example.com/ocpi/2.2.1/commands/42"
	sessionId    = "00000000-0000-4000-8000-0000000000f1"
	otherSession = "00000000-0000-4000-8000-0000000000f2"
)

var testNow = time.Date(2026, 12, 22, 9, 0, 0, 0, time.UTC)

// queue records the commands that it is given.
type queue struct {
	mu        sync.Mutex // of cancelled: two replicas sweep
	enqueued  []*store.Command
	cancelled []string
	err       error
	onEnqueue func(cmd *store.Command)
}

func (q *queue) Enqueue(_ context.Context, cmd *store.Command) (*store.Command, error) {
	if q.onEnqueue != nil {
		q.onEnqueue(cmd)
	}
	if q.err != nil {
		return nil, q.err
	}
	q.enqueued = append(q.enqueued, cmd)
	return cmd, nil
}

func (q *queue) Cancel(_ context.Context, id string) (*store.Command, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.cancelled = append(q.cancelled, id)
	return nil, nil
}

// fixture is the tenant acme with the CPO parties DE*ACM (party-a) and DE*ACB (party-b),
// OCPP 1.6 stations at LOC16 (the EVSEs 1 and 2) and LOC16B, a 2.0.1 station at LOC201
// (one EVSE with two connectors), and connections of party-a to two eMSPs, a hub and an
// internal platform.
type fixture struct {
	*Service
	store                       *inmemory.Store
	clock                       *clocktest.FakePassiveClock
	queue                       *queue
	parties                     map[string]*store.OcpiTenantParty
	direct, other, hub, private *store.OcpiConnection
	evse16, evse16two, evse16b  *store.AssetEvse
	evse201                     *store.AssetEvse
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	ctx := context.Background()
	clk := clocktest.NewFakePassiveClock(testNow)
	s := inmemory.NewStore(clk)
	client, err := peer.NewClient(peer.ClientConfig{Timeout: time.Second, MaxResponseBytes: 1 << 10}, nil)
	require.NoError(t, err)
	q := &queue{}
	f := &fixture{store: s, clock: clk, queue: q, parties: map[string]*store.OcpiTenantParty{}, Service: &Service{
		Store: s, Queue: q, Client: client, Hubs: &hubs.Parties{Connections: s, Clock: clk}, Clock: clk,
		Config: Config{ResultTimeout: time.Minute, AuthorizationTTL: 10 * time.Minute, ResponseTimeout: 30 * time.Second}}}

	tenant := &store.Tenant{OrgId: testOrg, Path: store.OrgPathLabel(testOrg), Slug: "acme", OrgKey: "acme01",
		Hostnames: []string{"acme.ocpi.example.com"},
		Parties:   []store.TenantParty{{Id: "party-a", Role: "CPO", CountryCode: "DE", PartyId: "ACM"}, {Id: "party-b", Role: "CPO", CountryCode: "DE", PartyId: "ACB"}}}
	require.NoError(t, s.PutTenant(ctx, tenant))
	var parties []*store.OcpiTenantParty
	for _, p := range tenant.Parties {
		party := &store.OcpiTenantParty{Id: p.Id, OrgId: testOrg, CountryCode: p.CountryCode, PartyId: p.PartyId, Status: store.OcpiTenantPartyStatusActive}
		parties, f.parties[p.Id] = append(parties, party), party
	}
	require.NoError(t, s.SyncOcpiTenantParties(ctx, testOrg, parties))

	n := 0
	connection := func(kind store.OcpiConnectionKind, purpose store.OcpiConnectionPurpose, roles ...store.OcpiPeerRole) *store.OcpiConnection {
		n++
		conn := &store.OcpiConnection{Id: fmt.Sprintf("00000000-0000-4000-8000-%012d", n), OrgId: testOrg, PartyRef: "party-a", Name: "peer",
			Kind: kind, Purpose: purpose, Status: store.OcpiConnectionStatusConnected, InitiatedBy: store.OcpiConnectionInitiatorUs,
			PeerVersionsUrl: "https://emsp.example.com/ocpi/versions", PeerRoles: roles,
			PeerEndpoints:    []store.OcpiPeerEndpoint{{Identifier: "sessions", Role: "RECEIVER", Url: "https://api.example.com:8443/sessions"}},
			InboundTokenHash: peer.HashToken(fmt.Sprintf("token-%d", n))}
		require.NoError(t, s.CreateOcpiConnection(ctx, conn))
		return conn
	}
	f.direct = connection(store.OcpiConnectionKindDirect, store.OcpiConnectionPurposeRoaming, store.OcpiPeerRole{Role: "EMSP", CountryCode: "NL", PartyId: "EMS"})
	f.other = connection(store.OcpiConnectionKindDirect, store.OcpiConnectionPurposeRoaming, store.OcpiPeerRole{Role: "EMSP", CountryCode: "NL", PartyId: "OTH"})
	f.hub = connection(store.OcpiConnectionKindHub, store.OcpiConnectionPurposeRoaming, store.OcpiPeerRole{Role: "HUB", CountryCode: "NL", PartyId: "HUB"})
	f.private = connection(store.OcpiConnectionKindInternal, store.OcpiConnectionPurposeAdhoc, store.OcpiPeerRole{Role: "EMSP", CountryCode: "NL", PartyId: "APP"})

	loc16 := f.location(t, "LOC16", true)
	f.station(t, station16, "1.6")
	f.evse16, f.evse16two = f.evse(t, loc16, station16, 1, 1), f.evse(t, loc16, station16, 2, 1)
	f.station(t, station16b, "1.6")
	f.evse16b = f.evse(t, f.location(t, "LOC16B", true), station16b, 1, 1)
	f.station(t, station201, "2.0.1")
	f.evse201 = f.evse(t, f.location(t, "LOC201", true), station201, 1, 2)
	return f
}

func (f *fixture) location(t *testing.T, ocpiId string, publish bool) *store.AssetLocation {
	t.Helper()
	loc := &store.AssetLocation{OrgId: testOrg, PartyRef: "party-a", OcpiId: ocpiId, Address: "Example Street 1", City: "Exampletown",
		Country: "DEU", Latitude: "52.52", Longitude: "13.405", TimeZone: "Europe/Berlin", Publish: publish}
	require.NoError(t, f.store.CreateAssetLocation(context.Background(), loc))
	return loc
}

// station adds a station that is connected and has booted.
func (f *fixture) station(t *testing.T, key, version string) {
	t.Helper()
	ctx := context.Background()
	require.NoError(t, f.store.SetChargeStationAuth(ctx, key, &store.ChargeStationAuth{SecurityProfile: store.TLSWithBasicAuth, OrgId: testOrg}))
	require.NoError(t, f.store.SetChargeStationRuntimeDetails(ctx, key, &store.ChargeStationRuntimeDetails{OcppVersion: version}))
	require.NoError(t, f.store.SetChargeStationStatus(ctx, key, &store.ChargeStationStatus{Connected: true}))
}

func (f *fixture) evse(t *testing.T, loc *store.AssetLocation, station string, id, connectors int) *store.AssetEvse {
	t.Helper()
	evse := &store.AssetEvse{OrgId: testOrg, LocationId: loc.Id, StationKey: station, OcppEvseId: id}
	for c := 1; c <= connectors; c++ {
		evse.Connectors = append(evse.Connectors, &store.AssetConnector{OcppConnectorId: c, OcpiId: fmt.Sprintf("C%d", c), Standard: "IEC_62196_T2",
			Format: "SOCKET", PowerType: "AC_3_PHASE", MaxVoltage: 400, MaxAmperage: 32})
	}
	require.NoError(t, f.store.CreateAssetEvse(context.Background(), evse))
	return evse
}

// session adds an OCPI session of the eMSP with its transaction on EVSE 1 of the station.
func (f *fixture) session(t *testing.T, id, station, transactionId string, conn *store.OcpiConnection, emsp, status string) {
	t.Helper()
	ctx := context.Background()
	require.NoError(t, f.store.CreateTransaction(ctx, station, transactionId, testUid, "ISO14443", nil, 0, false))
	require.NoError(t, f.store.UpdateTransactionDetails(ctx, station, transactionId, &store.TransactionDetails{EvseId: new(1)}))
	require.NoError(t, f.store.UpsertOcpiSession(ctx, &store.OcpiSessionRecord{Id: id, OrgId: testOrg, PartyRef: conn.PartyRef, ConnectionId: conn.Id,
		EmspCountryCode: "NL", EmspPartyId: emsp, StationKey: station, TransactionId: transactionId, Status: status, Data: []byte(`{}`), LastUpdated: testNow}))
}

// object is the body of a command; nil removes a field.
type object map[string]any

func (o object) with(change object) object {
	out := object{}
	for k, v := range o {
		out[k] = v
	}
	for k, v := range change {
		if out[k] = v; v == nil {
			delete(out, k)
		}
	}
	return out
}

func tokenOf(party, uid string, tokenType v221.TokenType) v221.Token {
	return v221.Token{CountryCode: "NL", PartyId: party, Uid: uid, Type: tokenType, ContractId: "NL-EMS-C12345678-X",
		Issuer: "Example Mobility", Valid: true, Whitelist: v221.WhitelistNever, LastUpdated: v221.DateTime{Time: testNow.Add(-time.Hour)}}
}

// do sends the command over the connection, from the party of its only role or from the
// one that is named.
func (f *fixture) do(t *testing.T, conn *store.OcpiConnection, command v221.CommandType, body object, from ...string) (*v221.CommandResponse, error) {
	t.Helper()
	raw, err := json.Marshal(body)
	require.NoError(t, err)
	party := conn.PeerRoles[0].PartyId
	if len(from) > 0 {
		party = from[0]
	}
	tenant, err := f.store.GetTenant(context.Background(), testOrg)
	require.NoError(t, err)
	return f.Handle(context.Background(), Request{Tenant: tenant, Party: f.parties[conn.PartyRef], Connection: conn,
		From: store.OcpiPartyCode{CountryCode: "NL", PartyId: party}, Command: command, Body: raw})
}

// accepted sends a command that must be accepted, and returns the command of the queue and
// the one of the store.
func (f *fixture) accepted(t *testing.T, conn *store.OcpiConnection, command v221.CommandType, body object, from ...string) (*store.Command, *store.OcpiCommand) {
	t.Helper()
	before := len(f.queue.enqueued)
	response, err := f.do(t, conn, command, body, from...)
	require.NoError(t, err)
	require.Equal(t, &v221.CommandResponse{Result: v221.CommandResponseAccepted, Timeout: 60}, response)
	require.Len(t, f.queue.enqueued, before+1)
	queued := f.queue.enqueued[before]
	stored, err := f.store.GetOcpiCommand(context.Background(), queued.Id)
	require.NoError(t, err)
	require.NotNil(t, stored)
	return queued, stored
}

// refused sends a command that must be refused, and nothing be queued or stored for it.
func (f *fixture) refused(t *testing.T, conn *store.OcpiConnection, command v221.CommandType, body object, from ...string) (*v221.CommandResponse, error) {
	t.Helper()
	before := len(f.queue.enqueued)
	response, err := f.do(t, conn, command, body, from...)
	assert.Len(t, f.queue.enqueued, before, "nothing is queued")
	overdue, listErr := f.store.ListOverdueOcpiCommands(context.Background(), testNow.Add(24*365*time.Hour), 1000)
	require.NoError(t, listErr)
	assert.Len(t, overdue, before, "nothing is stored")
	return response, err
}

func (f *fixture) startBody(evse *store.AssetEvse, locationId string) object {
	return object{"response_url": responseUrl, "token": tokenOf("EMS", testUid, v221.TokenTypeRFID), "location_id": locationId,
		"evse_uid": evse.Id, "connector_id": "C1", "authorization_reference": "REF-1"}
}

func (f *fixture) reserveBody(evse *store.AssetEvse, locationId, id string) object {
	return object{"response_url": responseUrl, "token": tokenOf("EMS", testUid, v221.TokenTypeRFID), "location_id": locationId,
		"evse_uid": evse.Id, "reservation_id": id, "expiry_date": testNow.Add(time.Hour).Format(time.RFC3339)}
}

func TestStartSession(t *testing.T) {
	ctx := context.Background()
	for name, tc := range map[string]struct {
		body     func(f *fixture) object
		action   string
		payload  string
		tokenUid string
		evse     func(f *fixture) *store.AssetEvse
	}{
		"OCPP 1.6": {
			body:   func(f *fixture) object { return f.startBody(f.evse16two, "LOC16") },
			action: "RemoteStartTransaction", payload: `{"connectorId": 2, "idTag": "` + testUid + `"}`, tokenUid: testUid,
			evse: func(f *fixture) *store.AssetEvse { return f.evse16two },
		},
		"OCPP 1.6, a uid that is too long for an idTag": {
			body: func(f *fixture) object {
				return f.startBody(f.evse16b, "LOC16B").with(object{"token": tokenOf("EMS", testLongUid, v221.TokenTypeAdHocUser), "evse_uid": nil, "connector_id": nil})
			},
			action: "RemoteStartTransaction", payload: `{"connectorId": 1, "idTag": "O64HBF3HAJQQXOW7IPCA"}`, tokenUid: "O64HBF3HAJQQXOW7IPCA",
			evse: func(f *fixture) *store.AssetEvse { return f.evse16b },
		},
		"OCPP 2.0.1, a card": {
			body: func(f *fixture) object {
				return f.startBody(f.evse201, "LOC201").with(object{"evse_uid": nil, "connector_id": nil})
			},
			action: "RequestStartTransaction", payload: `{"evseId": 1, "idToken": {"idToken": "` + testUid + `", "type": "ISO14443"}, "remoteStartId": 0}`,
			tokenUid: testUid, evse: func(f *fixture) *store.AssetEvse { return f.evse201 },
		},
		"OCPP 2.0.1, a driver of an app": {
			body: func(f *fixture) object {
				return f.startBody(f.evse201, "LOC201").with(object{"token": tokenOf("EMS", testLongUid, v221.TokenTypeAppUser)})
			},
			action: "RequestStartTransaction", payload: `{"evseId": 1, "idToken": {"idToken": "` + testLongUid + `", "type": "Central"}, "remoteStartId": 0}`,
			tokenUid: testLongUid, evse: func(f *fixture) *store.AssetEvse { return f.evse201 },
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			f.queue.onEnqueue = func(cmd *store.Command) {
				// the station can answer before Enqueue returns
				stored, err := f.store.GetOcpiCommand(ctx, cmd.Id)
				require.NoError(t, err)
				assert.NotNil(t, stored)
			}
			queued, stored := f.accepted(t, f.direct, v221.CommandTypeStartSession, tc.body(f))
			assert.Equal(t, tc.action, queued.Action)
			assert.JSONEq(t, tc.payload, string(queued.Payload))
			assert.Equal(t, testOrg, queued.OrgId)
			assert.Equal(t, tc.evse(f).StationKey, queued.StationKey)
			assert.Equal(t, "ocpi:"+f.direct.Id, *queued.Actor)
			assert.Equal(t, testNow.Add(30*time.Second), queued.ExpiresAt, "its answer comes before the deadline")

			assert.Equal(t, "START_SESSION", stored.Command)
			assert.Equal(t, responseUrl, stored.ResponseUrl)
			assert.Equal(t, testNow.Add(time.Minute), stored.DeadlineAt)
			assert.Equal(t, []string{"party-a", f.direct.Id, "NL", "EMS"}, []string{stored.PartyRef, stored.ConnectionId, stored.EmspCountryCode, stored.EmspPartyId})

			auth, err := f.store.FindOcpiAuthorization(ctx, testOrg, queued.StationKey, tc.tokenUid, testNow.Add(15*time.Minute-time.Second))
			require.NoError(t, err)
			require.NotNil(t, auth, "it authorizes for 15 minutes")
			assert.Equal(t, queued.Id, auth.Id)
			assert.Equal(t, store.OcpiAuthMethodCommand, auth.AuthMethod)
			assert.Equal(t, "REF-1", *auth.AuthorizationReference)
			assert.Equal(t, tc.evse(f).Id, *auth.EvseUid)
			assert.Equal(t, testNow.Add(15*time.Minute), auth.ExpiresAt)
			var token v221.Token
			require.NoError(t, json.Unmarshal(auth.Token, &token))
			sent := tc.body(f)["token"].(v221.Token)
			assert.Equal(t, sent.CdrToken(), token.CdrToken(), "the real uid")
		})
	}
}

func TestAnAuthorizationLastsLongerThanItsCommand(t *testing.T) {
	f := newFixture(t)
	f.Config.AuthorizationTTL = time.Hour
	queued, _ := f.accepted(t, f.direct, v221.CommandTypeStartSession, f.startBody(f.evse16, "LOC16").with(object{"authorization_reference": nil}))
	auth, err := f.store.GetOcpiAuthorization(context.Background(), queued.Id)
	require.NoError(t, err)
	assert.Equal(t, testNow.Add(time.Minute+time.Hour), auth.ExpiresAt)
	assert.NotEmpty(t, *auth.AuthorizationReference, "one of our own when the eMSP gave none")
}

func TestCommandsThatAreNotValid(t *testing.T) {
	f := newFixture(t)
	start := f.startBody(f.evse16, "LOC16")
	reserve := f.reserveBody(f.evse16, "LOC16", "R1")
	unlock := object{"response_url": responseUrl, "location_id": "LOC16", "evse_uid": f.evse16.Id, "connector_id": "C1"}
	long := "0123456789012345678901234567890123456"
	token := func(change object) object {
		raw, err := json.Marshal(start["token"])
		require.NoError(t, err)
		var fields object
		require.NoError(t, json.Unmarshal(raw, &fields))
		return object{"token": fields.with(change)}
	}
	for name, tc := range map[string]struct {
		command v221.CommandType
		body    object
	}{
		"an unknown command":                  {"SET_CHARGING_PROFILE", start},
		"no response_url":                     {v221.CommandTypeStartSession, start.with(object{"response_url": nil})},
		"a response_url on another host":      {v221.CommandTypeStartSession, start.with(object{"response_url": "https://evil.example.com/ocpi/2.2.1/commands/42"})},
		"a response_url on another port":      {v221.CommandTypeStartSession, start.with(object{"response_url": "https://emsp.example.com:8443/ocpi/2.2.1/commands/42"})},
		"a response_url with http":            {v221.CommandTypeStartSession, start.with(object{"response_url": "http://emsp.example.com/ocpi/2.2.1/commands/42"})},
		"a response_url with a user":          {v221.CommandTypeStartSession, start.with(object{"response_url": "https://emsp.example.com@evil.example.com/42"})},
		"a response_url that is too long":     {v221.CommandTypeStartSession, start.with(object{"response_url": responseUrl + fmt.Sprintf("%0230d", 1)})},
		"a stop with a foreign response_url":  {v221.CommandTypeStopSession, object{"response_url": "https://evil.example.com/42", "session_id": sessionId}},
		"no token":                            {v221.CommandTypeStartSession, start.with(object{"token": nil})},
		"a token that is no object":           {v221.CommandTypeStartSession, start.with(object{"token": "T"})},
		"a token without valid":               {v221.CommandTypeStartSession, start.with(token(object{"valid": nil}))},
		"a token with a uid that is too long": {v221.CommandTypeStartSession, start.with(token(object{"uid": long}))},
		"a token of another eMSP":             {v221.CommandTypeStartSession, start.with(token(object{"party_id": "OTH"}))},
		"no location_id":                      {v221.CommandTypeStartSession, start.with(object{"location_id": nil})},
		"a location_id that is too long":      {v221.CommandTypeStartSession, start.with(object{"location_id": long})},
		"a location_id with a NUL":            {v221.CommandTypeStartSession, start.with(object{"location_id": "LOC\x00"})},
		"an evse_uid that is too long":        {v221.CommandTypeStartSession, start.with(object{"evse_uid": long})},
		"a connector_id that is too long":     {v221.CommandTypeStartSession, start.with(object{"connector_id": long})},
		"a reference that is too long":        {v221.CommandTypeStartSession, start.with(object{"authorization_reference": long})},
		"no session_id":                       {v221.CommandTypeStopSession, object{"response_url": responseUrl}},
		"an unlock without an EVSE":           {v221.CommandTypeUnlockConnector, unlock.with(object{"evse_uid": nil})},
		"an unlock without a connector":       {v221.CommandTypeUnlockConnector, unlock.with(object{"connector_id": nil})},
		"no reservation_id":                   {v221.CommandTypeReserveNow, reserve.with(object{"reservation_id": nil})},
		"no expiry_date":                      {v221.CommandTypeReserveNow, reserve.with(object{"expiry_date": nil})},
		"an expiry_date that is no time":      {v221.CommandTypeReserveNow, reserve.with(object{"expiry_date": "tomorrow"})},
		"an expiry_date in the past":          {v221.CommandTypeReserveNow, reserve.with(object{"expiry_date": testNow.Format(time.RFC3339)})},
		"a cancellation of nothing":           {v221.CommandTypeCancelReservation, object{"response_url": responseUrl}},
		"a body that is null":                 {v221.CommandTypeStartSession, nil},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := f.refused(t, f.direct, tc.command, tc.body)
			var invalid *InvalidError
			require.ErrorAs(t, err, &invalid)
			assert.NotContains(t, invalid.Message, "/42", "not the path of the response_url")
			assert.NotContains(t, invalid.Message, testUid)
		})
	}
}

func TestTheResponseUrlCanBeAtAnEndpointOfThePeer(t *testing.T) {
	f := newFixture(t)
	for _, url := range []string{"https://EMSP.example.com:443/x?secret=1", "https://api.example.com:8443/commands"} {
		_, stored := f.accepted(t, f.direct, v221.CommandTypeStartSession, f.startBody(f.evse16, "LOC16").with(object{"response_url": url}))
		assert.Equal(t, url, stored.ResponseUrl)
	}
}

func TestCommandsForAPlaceThatTheEmspDoesNotSee(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	hidden := f.evse(t, f.location(t, "HIDDEN", false), station16, 3, 1)
	foreign := &store.AssetLocation{OrgId: testOrg, PartyRef: "party-b", OcpiId: "FOREIGN", Address: "a", City: "c", Country: "DEU",
		Latitude: "52.52", Longitude: "13.405", TimeZone: "Europe/Berlin", Publish: true}
	require.NoError(t, f.store.CreateAssetLocation(ctx, foreign))
	start := f.startBody(f.evse16, "LOC16")
	for name, change := range map[string]object{
		"an unknown location":               {"location_id": "NOWHERE"},
		"a location of another party":       {"location_id": "FOREIGN"},
		"a location that is not published":  {"location_id": "HIDDEN", "evse_uid": hidden.Id},
		"an EVSE of another location":       {"evse_uid": f.evse16b.Id},
		"an EVSE of a location not to see":  {"evse_uid": hidden.Id},
		"a connector that the EVSE has not": {"connector_id": "C2"},
	} {
		_, err := f.refused(t, f.direct, v221.CommandTypeStartSession, start.with(change))
		assert.ErrorIs(t, err, ErrUnknownLocation, name)
	}
	f.accepted(t, f.private, v221.CommandTypeStartSession, start.with(object{"location_id": "HIDDEN", "evse_uid": hidden.Id,
		"token": tokenOf("APP", testUid, v221.TokenTypeAdHocUser)}))
}

func TestCommandsThatTheStationCannotTake(t *testing.T) {
	ctx := context.Background()
	for name, tc := range map[string]struct {
		change  object
		prepare func(t *testing.T, f *fixture)
		message string
	}{
		"no evse_uid at a location with two EVSEs": {change: object{"evse_uid": nil, "connector_id": nil}, message: "evse_uid is required"},
		"offline": {message: "the charge station is offline", prepare: func(t *testing.T, f *fixture) {
			require.NoError(t, f.store.SetChargeStationStatus(ctx, station16, &store.ChargeStationStatus{}))
		}},
		"never booted": {message: "the charge station has not started yet", prepare: func(t *testing.T, f *fixture) {
			f.station(t, station16, "")
		}},
		"pending": {message: "the charge station is not in service", prepare: func(t *testing.T, f *fixture) {
			require.NoError(t, f.store.SetChargeStationState(ctx, station16, store.StationStatePending, nil))
		}},
		"decommissioned": {message: "the charge station is not in service", prepare: func(t *testing.T, f *fixture) {
			require.NoError(t, f.store.SetChargeStationState(ctx, station16, store.StationStateDecommissioned, nil))
		}},
		"an EVSE that was deleted": {message: "the EVSE is not in service", prepare: func(t *testing.T, f *fixture) {
			require.NoError(t, f.store.DeleteAssetEvse(ctx, f.evse16.Id))
		}},
		"an EVSE that is planned": {message: "the EVSE is not in service", prepare: func(t *testing.T, f *fixture) {
			planned := *f.evse16
			planned.Status = store.AssetEvseStatusPlanned
			require.NoError(t, f.store.UpdateAssetEvse(ctx, &planned))
		}},
		"a card that the tenant issued too": {message: "the token cannot be used at this location", prepare: func(t *testing.T, f *fixture) {
			require.NoError(t, f.store.SetToken(ctx, &store.Token{OrgId: testOrg, CountryCode: "DE", PartyId: "ACM", Type: "RFID", Uid: "04c1d2e3f4a580",
				ContractId: "DEACM0001", Issuer: "Acme", CacheMode: store.CacheModeAlways}))
		}},
	} {
		t.Run(name, func(t *testing.T) {
			for _, command := range []v221.CommandType{v221.CommandTypeStartSession, v221.CommandTypeReserveNow} {
				f := newFixture(t)
				if tc.prepare != nil {
					tc.prepare(t, f)
				}
				body := f.startBody(f.evse16, "LOC16")
				if command == v221.CommandTypeReserveNow {
					if tc.change != nil {
						continue // any EVSE of the station
					}
					body = f.reserveBody(f.evse16, "LOC16", "R1")
				}
				response, err := f.refused(t, f.direct, command, body.with(tc.change))
				require.NoError(t, err)
				assert.Equal(t, v221.CommandResponseRejected, response.Result)
				assert.Equal(t, []v221.DisplayText{{Language: "en", Text: tc.message}}, response.Message)
				auth, err := f.store.FindOcpiAuthorization(ctx, testOrg, station16, testUid, testNow)
				require.NoError(t, err)
				assert.Nil(t, auth)
			}
		})
	}
}

func TestTheStateOfTheTenantPlaysNoPart(t *testing.T) {
	for _, status := range []store.TenantStatus{store.TenantStatusSuspended, store.TenantStatusCancelled} {
		f := newFixture(t)
		tenant, err := f.store.GetTenant(context.Background(), testOrg)
		require.NoError(t, err)
		tenant.Status = status
		require.NoError(t, f.store.PutTenant(context.Background(), tenant))
		f.accepted(t, f.direct, v221.CommandTypeStartSession, f.startBody(f.evse16, "LOC16"))
		f.accepted(t, f.direct, v221.CommandTypeReserveNow, f.reserveBody(f.evse16, "LOC16", "R1"))
	}
}

func TestACommandThatTheQueueDoesNotTake(t *testing.T) {
	ctx := context.Background()
	for name, tc := range map[string]struct {
		err     error
		message string
	}{
		"an error of the queue":                      {errors.New("the database is gone"), "the charge station cannot take the command"},
		"a station that was decommissioned just now": {fmt.Errorf("no: %w", commands.ErrStationNotActive), "the charge station is not in service"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			f.queue.err = tc.err
			var id string
			f.queue.onEnqueue = func(cmd *store.Command) { id = cmd.Id }
			response, err := f.do(t, f.direct, v221.CommandTypeReserveNow, f.reserveBody(f.evse16, "LOC16", "R1"))
			require.NoError(t, err)
			assert.Equal(t, v221.CommandResponseRejected, response.Result)
			assert.Equal(t, tc.message, response.Message[0].Text)

			stored, err := f.store.GetOcpiCommand(ctx, id)
			require.NoError(t, err)
			assert.Equal(t, "REJECTED", *stored.Result, "the sweep leaves it alone")
			auth, err := f.store.FindOcpiAuthorization(ctx, testOrg, station16, testUid, testNow)
			require.NoError(t, err)
			assert.Nil(t, auth)
			assert.Equal(t, []string{id}, f.queue.cancelled)

			f.queue.err = nil
			response, err = f.do(t, f.direct, v221.CommandTypeCancelReservation, object{"response_url": responseUrl, "reservation_id": "R1"})
			require.NoError(t, err)
			assert.Equal(t, v221.CommandResponseRejected, response.Result, "there is no reservation")
			f.accepted(t, f.direct, v221.CommandTypeReserveNow, f.reserveBody(f.evse16b, "LOC16B", "R1"))
		})
	}
}

// A hub that sends a command itself sends it for the eMSP of the token; it does not own
// what is of an eMSP behind it.
func TestCommandsOfAHubItself(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	listed := func(partyId, status string) {
		_, err := f.store.SetOcpiHubParty(ctx, &store.OcpiHubParty{ConnectionId: f.hub.Id, CountryCode: "NL", PartyId: partyId, Role: "EMSP",
			Status: status, LastUpdated: testNow})
		require.NoError(t, err)
	}
	listed("EMS", "CONNECTED")
	listed("SUS", "SUSPENDED")
	hub, err := f.store.GetOcpiConnection(ctx, f.hub.Id)
	require.NoError(t, err)
	hub.PeerEndpoints = append(hub.PeerEndpoints, store.OcpiPeerEndpoint{Identifier: "hubclientinfo", Role: "SENDER", Url: "https://hub.example.com/hubclientinfo"})
	require.NoError(t, f.store.UpdateOcpiConnection(ctx, hub))
	f.hub = hub
	_, err = f.store.RecordOcpiModuleSync(ctx, hub.Id, "hubclientinfo", store.OcpiSyncPull, testNow, nil)
	require.NoError(t, err)

	queued, started := f.accepted(t, f.hub, v221.CommandTypeStartSession, f.startBody(f.evse16, "LOC16"), "HUB")
	assert.Equal(t, []string{f.hub.Id, "NL", "EMS"}, []string{started.ConnectionId, started.EmspCountryCode, started.EmspPartyId})
	auth, err := f.store.GetOcpiAuthorization(ctx, queued.Id)
	require.NoError(t, err)
	assert.Equal(t, []string{f.hub.Id, "NL", "EMS"}, []string{auth.ConnectionId, auth.EmspCountryCode, auth.EmspPartyId})
	f.AfterCompletion(ctx, ended(queued, store.CommandStatusAccepted, "Accepted"))
	callback := f.callbacks(t, f.hub)[queued.Id]
	require.NotNil(t, callback)
	assert.Equal(t, []string{"NL", "EMS"}, []string{*callback.ToCountryCode, *callback.ToPartyId})

	_, reserved := f.accepted(t, f.hub, v221.CommandTypeReserveNow, f.reserveBody(f.evse201, "LOC201", "R1"), "HUB")
	assert.Equal(t, "EMS", reserved.EmspPartyId)
	reservation, err := f.store.GetOcpiReservation(ctx, "party-a", "NL", "EMS", "R1")
	require.NoError(t, err)
	require.NotNil(t, reservation)

	f.session(t, sessionId, station16, ocpp16.ConvertToUUID(4711), f.hub, "EMS", "ACTIVE")
	for command, tc := range map[v221.CommandType]struct {
		body object
		want v221.CommandResponseType
	}{
		"STOP_SESSION":       {object{"session_id": sessionId}, v221.CommandResponseUnknownSession},
		"CANCEL_RESERVATION": {object{"reservation_id": "R1"}, v221.CommandResponseRejected},
		"UNLOCK_CONNECTOR":   {object{"location_id": "LOC16", "evse_uid": f.evse16.Id, "connector_id": "C1"}, v221.CommandResponseRejected},
	} {
		response, err := f.do(t, f.hub, command, tc.body.with(object{"response_url": responseUrl}), "HUB")
		require.NoError(t, err)
		assert.Equal(t, tc.want, response.Result, command)
	}

	for name, tc := range map[string]struct{ party, from string }{
		"an eMSP that is suspended at the hub": {"SUS", "HUB"},
		"an eMSP that the hub does not name":   {"OTH", "HUB"},
		"an eMSP for another one":              {"EMS", "OTH"},
	} {
		body := f.startBody(f.evse16b, "LOC16B").with(object{"token": tokenOf(tc.party, testUid, v221.TokenTypeRFID)})
		_, err := f.do(t, f.hub, v221.CommandTypeStartSession, body, tc.from)
		var refused *InvalidError
		assert.ErrorAs(t, err, &refused, name)
	}
}

func TestStopSession(t *testing.T) {
	f := newFixture(t)
	f.session(t, sessionId, station16, ocpp16.ConvertToUUID(4711), f.direct, "EMS", "ACTIVE")
	f.session(t, otherSession, station201, "tx-201", f.hub, "EM1", "ACTIVE")
	body := object{"response_url": responseUrl, "session_id": sessionId}

	queued, stored := f.accepted(t, f.direct, v221.CommandTypeStopSession, body)
	assert.Equal(t, "RemoteStopTransaction", queued.Action)
	assert.JSONEq(t, `{"transactionId": 4711}`, string(queued.Payload))
	assert.Equal(t, station16, stored.StationKey)

	queued, _ = f.accepted(t, f.hub, v221.CommandTypeStopSession, body.with(object{"session_id": otherSession}), "EM1")
	assert.Equal(t, "RequestStopTransaction", queued.Action)
	assert.JSONEq(t, `{"transactionId": "tx-201"}`, string(queued.Payload))

	for name, tc := range map[string]struct {
		conn *store.OcpiConnection
		from string
		id   string
	}{
		"of another eMSP":                             {f.other, "OTH", sessionId},
		"of another party of the hub":                 {f.hub, "EM2", otherSession},
		"of the hub itself":                           {f.hub, "HUB", otherSession},
		"of an eMSP that is no longer behind the hub": {f.hub, "EMS", sessionId},
		"that does not exist":                         {f.direct, "EMS", "00000000-0000-4000-8000-0000000000ff"},
		"with an id that is no UUID":                  {f.direct, "EMS", "S1"},
	} {
		response, err := f.do(t, tc.conn, v221.CommandTypeStopSession, body.with(object{"session_id": tc.id}), tc.from)
		require.NoError(t, err, name)
		assert.Equal(t, v221.CommandResponseUnknownSession, response.Result, name)
	}
	assert.Len(t, f.queue.enqueued, 2)

	f.session(t, sessionId, station16, ocpp16.ConvertToUUID(4711), f.direct, "EMS", "COMPLETED")
	response, err := f.do(t, f.direct, v221.CommandTypeStopSession, body)
	require.NoError(t, err)
	assert.Equal(t, v221.CommandResponseRejected, response.Result, "it has ended")
}

func TestUnlockConnector(t *testing.T) {
	f := newFixture(t)
	body := object{"response_url": responseUrl, "location_id": "LOC16", "evse_uid": f.evse16.Id, "connector_id": "c1"}
	body201 := body.with(object{"location_id": "LOC201", "evse_uid": f.evse201.Id, "connector_id": "C2"})

	queued, _ := f.accepted(t, f.other, v221.CommandTypeUnlockConnector, body)
	assert.JSONEq(t, `{"connectorId": 1}`, string(queued.Payload), "nobody charges")
	queued, _ = f.accepted(t, f.other, v221.CommandTypeUnlockConnector, body201)
	assert.JSONEq(t, `{"evseId": 1, "connectorId": 2}`, string(queued.Payload))

	f.session(t, sessionId, station16, ocpp16.ConvertToUUID(1), f.direct, "EMS", "ACTIVE")
	f.accepted(t, f.direct, v221.CommandTypeUnlockConnector, body)
	f.accepted(t, f.other, v221.CommandTypeUnlockConnector, body.with(object{"evse_uid": f.evse16two.Id}))
	response, err := f.do(t, f.other, v221.CommandTypeUnlockConnector, body)
	require.NoError(t, err)
	assert.Equal(t, v221.CommandResponseRejected, response.Result, "a driver of another eMSP charges")

	require.NoError(t, f.store.CreateTransaction(context.Background(), station201, "tx-local", "LOCAL", "ISO14443", nil, 0, false))
	require.NoError(t, f.store.UpdateTransactionDetails(context.Background(), station201, "tx-local", &store.TransactionDetails{EvseId: new(1)}))
	response, err = f.do(t, f.direct, v221.CommandTypeUnlockConnector, body201)
	require.NoError(t, err)
	assert.Equal(t, v221.CommandResponseRejected, response.Result, "a driver of the tenant charges")
	assert.Len(t, f.queue.enqueued, 4)
}

// answer stores what the hook and the result handler of a command do with the answer.
func (f *fixture) answer(t *testing.T, command *store.OcpiCommand, result string) {
	t.Helper()
	ctx := context.Background()
	_, err := f.store.SetOcpiCommandResult(ctx, command.Id, result, nil, f.clock.Now())
	require.NoError(t, err)
	if result != "ACCEPTED" {
		return
	}
	switch id := *command.OcppReservationId; command.Command {
	case "RESERVE_NOW":
		require.NoError(t, f.store.CreateReservation(ctx, &store.Reservation{ReservationId: id, ChargeStationId: command.StationKey, IdTag: testUid,
			ExpiryDate: testNow.Add(time.Hour), Status: store.ReservationStatusAccepted, CreatedAt: f.clock.Now()}))
	case "CANCEL_RESERVATION":
		require.NoError(t, f.store.CancelReservation(ctx, id))
	}
}

func TestReserveNow(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	expiry := testNow.Add(time.Hour).Format(time.RFC3339)
	token := tokenOf("EMS", testUid, v221.TokenTypeRFID)
	token.GroupId = new("GROUP-1")

	queued, stored := f.accepted(t, f.direct, v221.CommandTypeReserveNow, f.reserveBody(f.evse16two, "LOC16", "R1").with(object{"token": token}))
	assert.Equal(t, "ReserveNow", queued.Action)
	assert.JSONEq(t, fmt.Sprintf(`{"connectorId": 2, "expiryDate": %q, "idTag": %q, "reservationId": %d, "parentIdTag": "GROUP-1"}`,
		expiry, testUid, *stored.OcppReservationId), string(queued.Payload))
	auth, err := f.store.GetOcpiAuthorization(ctx, queued.Id)
	require.NoError(t, err)
	assert.Equal(t, testNow.Add(time.Hour), auth.ExpiresAt, "as long as the reservation")
	assert.Equal(t, store.OcpiAuthMethodCommand, auth.AuthMethod)

	token.GroupId = new("A-GROUP-WITH-21-CHARS")
	queued, stored = f.accepted(t, f.direct, v221.CommandTypeReserveNow, f.reserveBody(f.evse16, "LOC16", "R2").with(
		object{"token": token, "evse_uid": nil, "expiry_date": testNow.Add(time.Minute)}))
	assert.JSONEq(t, fmt.Sprintf(`{"connectorId": 0, "expiryDate": %q, "idTag": %q, "reservationId": %d}`,
		testNow.Add(time.Minute).Format(time.RFC3339), testUid, *stored.OcppReservationId), string(queued.Payload), "any EVSE of the station")
	auth, err = f.store.GetOcpiAuthorization(ctx, queued.Id)
	require.NoError(t, err)
	assert.Equal(t, testNow.Add(15*time.Minute), auth.ExpiresAt, "at least 15 minutes")

	queued, stored = f.accepted(t, f.direct, v221.CommandTypeReserveNow, f.reserveBody(f.evse201, "LOC201", "R3"))
	assert.JSONEq(t, fmt.Sprintf(`{"id": %d, "expiryDateTime": %q, "idToken": {"idToken": %q, "type": "ISO14443"}, "evseId": 1}`,
		*stored.OcppReservationId, expiry, testUid), string(queued.Payload))

	f.evse(t, mustLocation(t, f, "LOC16"), station16b, 3, 1)
	response, err := f.do(t, f.direct, v221.CommandTypeReserveNow, f.reserveBody(f.evse16, "LOC16", "R4").with(object{"evse_uid": nil}))
	require.NoError(t, err)
	assert.Equal(t, "evse_uid is required", response.Message[0].Text, "the EVSEs are of two stations")
}

// configure stores the config of the tenant.
func (f *fixture) configure(t *testing.T, config string) {
	t.Helper()
	tenant, err := f.store.GetTenant(context.Background(), testOrg)
	require.NoError(t, err)
	tenant.Config = json.RawMessage(config)
	tenant.ConfigVersion++
	require.NoError(t, f.store.PutTenant(context.Background(), tenant))
}

func TestTheLongestReservation(t *testing.T) {
	for name, tc := range map[string]struct {
		config string
		limit  time.Duration
		text   string
	}{
		"the default":                     {``, 24 * time.Hour, "a reservation can last 24h0m0s at most"},
		"of the tenant":                   {`{"version":1,"emsp_max_reservation_s":5430}`, 90*time.Minute + 30*time.Second, "a reservation can last 1h30m30s at most"},
		"the longest":                     {`{"version":1,"emsp_max_reservation_s":604800}`, push.AuthorizationRetention, "a reservation can last 168h0m0s at most"},
		"a config that cannot be read":    {`{"version":1,"emsp_max_reservation_s":"an hour"}`, 24 * time.Hour, "a reservation can last 24h0m0s at most"},
		"a config with a limit too large": {`{"version":1,"emsp_max_reservation_s":604801}`, 24 * time.Hour, "a reservation can last 24h0m0s at most"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			f.configure(t, tc.config)
			body := f.reserveBody(f.evse16, "LOC16", "R1")
			response, err := f.refused(t, f.direct, v221.CommandTypeReserveNow, body.with(object{"expiry_date": testNow.Add(tc.limit + time.Second)}))
			require.NoError(t, err)
			assert.Equal(t, v221.CommandResponseRejected, response.Result)
			assert.Equal(t, tc.text, response.Message[0].Text)
			f.accepted(t, f.direct, v221.CommandTypeReserveNow, body.with(object{"expiry_date": testNow.Add(tc.limit)}))
		})
	}
}

func TestATenantWithoutReservations(t *testing.T) {
	f := newFixture(t)
	_, first := f.accepted(t, f.direct, v221.CommandTypeReserveNow, f.reserveBody(f.evse16, "LOC16", "R1"))
	f.answer(t, first, "ACCEPTED")

	f.configure(t, `{"version":1,"emsp_max_reservation_s":0}`)
	response, err := f.do(t, f.direct, v221.CommandTypeReserveNow, f.reserveBody(f.evse16two, "LOC16", "R2").with(object{"expiry_date": testNow.Add(time.Second)}))
	require.NoError(t, err)
	assert.Equal(t, v221.CommandResponseNotSupported, response.Result)
	assert.Len(t, f.queue.enqueued, 1, "nothing is queued")

	running, err := f.store.GetReservation(context.Background(), *first.OcppReservationId)
	require.NoError(t, err)
	assert.Equal(t, store.ReservationStatusAccepted, running.Status, "a reservation that runs stays")
	f.accepted(t, f.direct, v221.CommandTypeCancelReservation, object{"response_url": responseUrl, "reservation_id": "R1"})
	f.accepted(t, f.direct, v221.CommandTypeStartSession, f.startBody(f.evse16two, "LOC16"))
}

func mustLocation(t *testing.T, f *fixture, ocpiId string) *store.AssetLocation {
	t.Helper()
	loc, err := f.store.LookupAssetLocationByOcpiId(context.Background(), "party-a", ocpiId)
	require.NoError(t, err)
	require.NotNil(t, loc)
	return loc
}

func TestAReservationWithTheIdOfAnotherOne(t *testing.T) {
	ctx := context.Background()
	reject := func(t *testing.T, f *fixture, conn *store.OcpiConnection, body object, from ...string) {
		t.Helper()
		response, err := f.do(t, conn, v221.CommandTypeReserveNow, body, from...)
		require.NoError(t, err)
		assert.Equal(t, v221.CommandResponseRejected, response.Result)
	}
	for _, answered := range []bool{false, true} {
		t.Run(fmt.Sprintf("that runs, answered %t", answered), func(t *testing.T) {
			f := newFixture(t)
			_, first := f.accepted(t, f.direct, v221.CommandTypeReserveNow, f.reserveBody(f.evse16, "LOC16", "Res-1"))
			if answered {
				f.answer(t, first, "ACCEPTED")
			}
			reject(t, f, f.direct, f.reserveBody(f.evse16b, "LOC16B", "RES-1"))
			_, second := f.accepted(t, f.direct, v221.CommandTypeReserveNow, f.reserveBody(f.evse16two, "LOC16", "RES-1"))
			assert.Equal(t, first.OcppReservationId, second.OcppReservationId, "the station replaces it")

			f.answer(t, second, "REJECTED")
			reject(t, f, f.direct, f.reserveBody(f.evse16b, "LOC16B", "RES-1"))
		})
	}
	for name, end := range map[string]func(t *testing.T, f *fixture, command *store.OcpiCommand){
		"that was refused": func(t *testing.T, f *fixture, c *store.OcpiCommand) { f.answer(t, c, "EVSE_OCCUPIED") },
		"that expired unanswered": func(t *testing.T, f *fixture, c *store.OcpiCommand) {
			f.answer(t, c, "TIMEOUT")
			f.clock.SetTime(testNow.Add(2 * time.Hour))
		},
		"that was used": func(t *testing.T, f *fixture, c *store.OcpiCommand) {
			f.answer(t, c, "ACCEPTED")
			require.NoError(t, f.store.UpdateReservationStatus(ctx, *c.OcppReservationId, store.ReservationStatusUsed))
		},
		"that was cancelled": func(t *testing.T, f *fixture, c *store.OcpiCommand) {
			f.answer(t, c, "ACCEPTED")
			require.NoError(t, f.store.CancelReservation(ctx, *c.OcppReservationId))
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			_, first := f.accepted(t, f.direct, v221.CommandTypeReserveNow, f.reserveBody(f.evse16, "LOC16", "R1"))
			end(t, f, first)
			body := f.reserveBody(f.evse16b, "LOC16B", "R1").with(object{"expiry_date": f.clock.Now().Add(time.Hour)})
			_, second := f.accepted(t, f.direct, v221.CommandTypeReserveNow, body)
			assert.NotEqual(t, *first.OcppReservationId, *second.OcppReservationId, "a new reservation")
		})
	}
	t.Run("of another eMSP", func(t *testing.T) {
		f := newFixture(t)
		_, first := f.accepted(t, f.direct, v221.CommandTypeReserveNow, f.reserveBody(f.evse16, "LOC16", "R1"))
		_, second := f.accepted(t, f.other, v221.CommandTypeReserveNow, f.reserveBody(f.evse16b, "LOC16B", "R1").with(
			object{"token": tokenOf("OTH", "04AA", v221.TokenTypeRFID)}))
		assert.NotEqual(t, *first.OcppReservationId, *second.OcppReservationId)
		_, third := f.accepted(t, f.hub, v221.CommandTypeReserveNow, f.reserveBody(f.evse201, "LOC201", "R1").with(
			object{"token": tokenOf("EM1", "04AB", v221.TokenTypeRFID)}), "EM1")
		_, fourth := f.accepted(t, f.hub, v221.CommandTypeReserveNow, f.reserveBody(f.evse16b, "LOC16B", "R1").with(
			object{"token": tokenOf("EM2", "04AC", v221.TokenTypeRFID)}), "EM2")
		assert.NotEqual(t, *third.OcppReservationId, *fourth.OcppReservationId)
		// a hub says that it is the eMSP of a direct connection
		reject(t, f, f.hub, f.reserveBody(f.evse16, "LOC16", "R1"), "EMS")
	})
}

func TestCancelReservation(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	cancel := object{"response_url": responseUrl, "reservation_id": "r1"}
	unknown := func(name string, conn *store.OcpiConnection, from ...string) {
		t.Helper()
		response, err := f.do(t, conn, v221.CommandTypeCancelReservation, cancel, from...)
		require.NoError(t, err)
		require.Equal(t, v221.CommandResponseRejected, response.Result, name)
		assert.Equal(t, "unknown reservation", response.Message[0].Text, name)
	}
	unknown("none", f.direct)
	_, first := f.accepted(t, f.direct, v221.CommandTypeReserveNow, f.reserveBody(f.evse16, "LOC16", "R1"))
	unknown("of another eMSP", f.other)
	unknown("of an eMSP behind the hub", f.hub, "EMS")

	queued, stored := f.accepted(t, f.direct, v221.CommandTypeCancelReservation, cancel)
	assert.Equal(t, "CancelReservation", queued.Action)
	assert.JSONEq(t, fmt.Sprintf(`{"reservationId": %d}`, *first.OcppReservationId), string(queued.Payload), "before the station answered")
	assert.Equal(t, first.OcppReservationId, stored.OcppReservationId)
	assert.Equal(t, station16, queued.StationKey)

	f.answer(t, first, "ACCEPTED")
	_, again := f.accepted(t, f.direct, v221.CommandTypeCancelReservation, cancel)
	f.answer(t, again, "ACCEPTED")
	unknown("cancelled", f.direct)

	for _, status := range []store.ReservationStatus{store.ReservationStatusUsed, store.ReservationStatusExpired} {
		_, next := f.accepted(t, f.direct, v221.CommandTypeReserveNow, f.reserveBody(f.evse16, "LOC16", "R1"))
		f.answer(t, next, "ACCEPTED")
		require.NoError(t, f.store.UpdateReservationStatus(ctx, *next.OcppReservationId, status))
		unknown(string(status), f.direct)
	}

	_, on201 := f.accepted(t, f.direct, v221.CommandTypeReserveNow, f.reserveBody(f.evse201, "LOC201", "R201"))
	f.answer(t, on201, "TIMEOUT")
	queued, _ = f.accepted(t, f.direct, v221.CommandTypeCancelReservation, cancel.with(object{"reservation_id": "R201"}))
	assert.JSONEq(t, fmt.Sprintf(`{"reservationId": %d}`, *on201.OcppReservationId), string(queued.Payload), "the station may have it")
}
