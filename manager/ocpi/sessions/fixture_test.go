// SPDX-License-Identifier: Apache-2.0

package sessions_test

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	clocktest "k8s.io/utils/clock/testing"

	"github.com/thoughtworks/maeve-csms/manager/ocpi/cpo"
	"github.com/thoughtworks/maeve-csms/manager/ocpi/peer"
	"github.com/thoughtworks/maeve-csms/manager/ocpi/sessions"
	"github.com/thoughtworks/maeve-csms/manager/ocpi/v221"
	"github.com/thoughtworks/maeve-csms/manager/rating"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/store/inmemory"
)

const (
	testOrg      = "0193b2c4-0000-7000-8000-0000000000a1"
	testStation  = "acme01.CP001"
	bareStation  = "acme01.CP002" // a station without a location
	roamingToken = "0102030405"
	localToken   = "LOCAL-1"
)

var testNow = time.Date(2026, 12, 22, 9, 0, 0, 0, time.UTC)

func ptr[T any](v T) *T { return &v }

// stubTokens is a TokenResolver with the tokens that eMSPs sent, by uid.
type stubTokens struct {
	conn   *store.OcpiConnection
	tokens map[string]*v221.Token
}

func (s *stubTokens) ResolveOcpiToken(_ context.Context, _, uid string) (*v221.Token, *store.OcpiConnection, error) {
	if t := s.tokens[uid]; t != nil {
		return t, s.conn, nil
	}
	return nil, nil, nil
}

// stubRater rates every transaction with result (nil: no price).
type stubRater struct {
	result *rating.Result
	err    error
}

func (r *stubRater) Rate(context.Context, string, string, bool) (*rating.Result, *rating.Session, error) {
	return r.result, nil, r.err
}

// fixture is the tenant acme with the CPO party DE*ACM, the station acme01.CP001 at a
// location of the party, the station acme01.CP002 at none, a connection to the eMSP
// NL*EMS and the projector, on a fake clock.
type fixture struct {
	store     *inmemory.Store
	clock     *clocktest.FakeClock
	conn      *store.OcpiConnection
	tokens    *stubTokens
	rater     *stubRater
	projector *sessions.Projector
	n         int // authorizations so far
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	ctx := context.Background()
	clk := clocktest.NewFakeClock(testNow)
	s := inmemory.NewStore(clk)
	tenant := &store.Tenant{
		OrgId: testOrg, Path: store.OrgPathLabel(testOrg), Slug: "acme", OrgKey: "acme01", Hostnames: []string{"acme.ocpi.example.com"},
		Parties: []store.TenantParty{{Id: "party-a", Role: "CPO", CountryCode: "DE", PartyId: "ACM", Name: "Acme Charging"}},
	}
	require.NoError(t, s.PutTenant(ctx, tenant))
	require.NoError(t, cpo.SyncTenantParties(ctx, s, tenant))
	for _, station := range []string{testStation, bareStation} {
		require.NoError(t, s.SetChargeStationAuth(ctx, station, &store.ChargeStationAuth{SecurityProfile: store.TLSWithBasicAuth, OrgId: testOrg}))
	}
	loc := &store.AssetLocation{OrgId: testOrg, PartyRef: "party-a", OcpiId: "LOC-1", Address: "Example Street 1", City: "Exampletown",
		Country: "DEU", Latitude: "52.52", Longitude: "13.405", TimeZone: "Europe/Berlin", Publish: true}
	require.NoError(t, s.CreateAssetLocation(ctx, loc))
	require.NoError(t, s.CreateAssetEvse(ctx, &store.AssetEvse{OrgId: testOrg, LocationId: loc.Id, StationKey: testStation, OcppEvseId: 1,
		Connectors: []*store.AssetConnector{
			{OcppConnectorId: 1, Standard: "IEC_62196_T2", Format: "SOCKET", PowerType: "AC_3_PHASE", MaxVoltage: 400, MaxAmperage: 32},
			{OcppConnectorId: 2, OcpiId: "2B", Standard: "IEC_62196_T2", Format: "CABLE", PowerType: "AC_3_PHASE", MaxVoltage: 400, MaxAmperage: 32},
		}}))

	conn := &store.OcpiConnection{
		Id: "00000000-0000-4000-8000-000000000001", OrgId: testOrg, PartyRef: "party-a", Name: "an eMSP",
		Kind: store.OcpiConnectionKindDirect, Purpose: store.OcpiConnectionPurposeRoaming, Status: store.OcpiConnectionStatusConnected,
		InitiatedBy: store.OcpiConnectionInitiatorUs, Version: "2.2.1",
		PeerVersionsUrl: "https://emsp.example.com/ocpi/versions", PeerVersionUrl: "https://emsp.example.com/ocpi/2.2.1",
		PeerRoles: []store.OcpiPeerRole{{Role: "EMSP", CountryCode: "NL", PartyId: "EMS"}},
		PeerEndpoints: []store.OcpiPeerEndpoint{
			{Identifier: "sessions", Role: "RECEIVER", Url: "https://emsp.example.com/ocpi/2.2.1/sessions"},
			{Identifier: "cdrs", Role: "RECEIVER", Url: "https://emsp.example.com/ocpi/2.2.1/cdrs"},
		},
		InboundTokenHash: peer.HashToken("the-token-of-the-emsp"),
	}
	require.NoError(t, s.CreateOcpiConnection(ctx, conn))

	f := &fixture{store: s, clock: clk, conn: conn, rater: &stubRater{},
		tokens: &stubTokens{conn: conn, tokens: map[string]*v221.Token{roamingToken: whitelistToken()}}}
	f.projector = &sessions.Projector{
		Tx: s, Tenants: s, Transactions: s, Assets: s, Parties: s, Rater: f.rater, Cdrs: s, Sessions: s, OcpiCdrs: s, Pushes: s, Tariffs: s,
		Attributor: &sessions.Attributor{Sessions: s, Connections: s, Tokens: f.tokens},
		Clock:      clk,
		Config:     sessions.Config{PushMinInterval: time.Minute, DefaultCurrency: "EUR"},
	}
	return f
}

func whitelistToken() *v221.Token {
	return &v221.Token{CountryCode: "NL", PartyId: "EMS", Uid: roamingToken, Type: "RFID", ContractId: "NL-EMS-C12345678-X",
		Issuer: "An eMSP", Valid: true, Whitelist: v221.WhitelistAlways, LastUpdated: v221.DateTime{Time: testNow.Add(-24 * time.Hour)}}
}

// authorize stores an authorization of the token at the station that expires in a minute.
func (f *fixture) authorize(t *testing.T, station, uid string, method store.OcpiAuthMethod) *store.OcpiAuthorization {
	t.Helper()
	f.n++
	token, err := json.Marshal(whitelistToken())
	require.NoError(t, err)
	a := &store.OcpiAuthorization{
		Id: fmt.Sprintf("0193b2c4-0000-7000-8000-00000000e%03d", f.n), OrgId: testOrg, PartyRef: "party-a", ConnectionId: f.conn.Id,
		AuthMethod: method, AuthorizationReference: ptr(fmt.Sprintf("REF-%d", f.n)), Token: token, TokenUid: uid,
		EmspCountryCode: "NL", EmspPartyId: "EMS", StationKey: station, LocationId: "LOC-1", ExpiresAt: f.clock.Now().Add(time.Minute),
	}
	require.NoError(t, f.store.CreateOcpiAuthorization(context.Background(), a))
	return a
}

// start starts a transaction of the token at connector 1 of the station with the energy
// register at 1000 Wh.
func (f *fixture) start(t *testing.T, station, txId, token string) {
	t.Helper()
	ctx := context.Background()
	now := f.clock.Now()
	require.NoError(t, f.store.CreateTransaction(ctx, station, txId, token, "ISO14443", []store.MeterValue{reading(now, 1000)}, 0, false))
	require.NoError(t, f.store.UpdateTransactionDetails(ctx, station, txId, &store.TransactionDetails{
		EvseId: ptr(1), ConnectorId: ptr(1), StartedAt: &now, MeterStartWh: ptr[int64](1000)}))
}

// meter adds a reading of the energy register to the transaction.
func (f *fixture) meter(t *testing.T, station, txId string, wh float64) {
	t.Helper()
	require.NoError(t, f.store.UpdateTransaction(context.Background(), station, txId, []store.MeterValue{reading(f.clock.Now(), wh)}))
}

// stop ends the transaction with the energy register at wh.
func (f *fixture) stop(t *testing.T, station, txId, token string, wh int64) {
	t.Helper()
	ctx := context.Background()
	now := f.clock.Now()
	require.NoError(t, f.store.EndTransaction(ctx, station, txId, token, "ISO14443", []store.MeterValue{reading(now, float64(wh))}, 1))
	require.NoError(t, f.store.UpdateTransactionDetails(ctx, station, txId, &store.TransactionDetails{
		StoppedAt: &now, MeterStopWh: &wh, EnergyWh: ptr(wh - 1000)}))
}

func reading(at time.Time, wh float64) store.MeterValue {
	return store.MeterValue{Timestamp: at.Format(time.RFC3339), SampledValues: []store.SampledValue{{Value: wh}}}
}

func (f *fixture) event(t *testing.T, station, txId, kind string) {
	t.Helper()
	require.NoError(t, f.projector.OnSessionEvent(context.Background(), testOrg, station, txId, kind))
}

func (f *fixture) record(t *testing.T, station, txId string) *store.OcpiSessionRecord {
	t.Helper()
	rec, err := f.store.LookupOcpiSessionByTransaction(context.Background(), station, txId)
	require.NoError(t, err)
	return rec
}

func (f *fixture) session(t *testing.T, rec *store.OcpiSessionRecord) v221.Session {
	t.Helper()
	var s v221.Session
	require.NoError(t, json.Unmarshal(rec.Data, &s))
	return s
}

func (f *fixture) pending(t *testing.T) []*store.OcpiPushItem {
	t.Helper()
	items, err := f.store.ListOcpiPushes(context.Background(), f.conn.Id, store.OcpiPushPending, 0)
	require.NoError(t, err)
	return items
}

// deliver completes the pending pushes as the worker does after a delivery.
func (f *fixture) deliver(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	for _, item := range f.pending(t) {
		require.NoError(t, f.store.CompleteOcpiPush(ctx, item.Id))
		if item.Module == "sessions" {
			require.NoError(t, f.store.MarkOcpiSessionPushed(ctx, item.ObjectKey, f.clock.Now()))
		}
	}
}

// cdr stores a CDR of the transaction.
func (f *fixture) cdr(t *testing.T, station, txId string, revision int, financial store.CdrFinancialType, creditOf *string, change ...func(c *store.Cdr)) *store.Cdr {
	t.Helper()
	c := &store.Cdr{OrgId: testOrg, StationKey: station, TransactionId: txId, Revision: revision, FinancialType: financial,
		CreditReferenceId: creditOf, StartDateTime: testNow, EndDateTime: f.clock.Now(), AuthMethod: "WHITELIST", Currency: "EUR",
		Token:           store.CdrToken{Uid: roamingToken, Type: "RFID", ContractId: "NL-EMS-C12345678-X"},
		ChargingPeriods: json.RawMessage(`[]`), PriceBreakdown: json.RawMessage(`{}`), RatingInput: json.RawMessage(`{}`),
		TotalEnergyWh: 4000, TotalTimeS: 3600, TotalChargingS: 3600}
	for _, apply := range change {
		apply(c)
	}
	require.NoError(t, f.store.CreateCdr(context.Background(), c))
	return c
}
