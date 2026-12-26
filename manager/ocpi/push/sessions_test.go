// SPDX-License-Identifier: Apache-2.0

package push_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thoughtworks/maeve-csms/manager/events"
	"github.com/thoughtworks/maeve-csms/manager/money"
	"github.com/thoughtworks/maeve-csms/manager/ocpi/internal/ocpitest"
	"github.com/thoughtworks/maeve-csms/manager/ocpi/push"
	"github.com/thoughtworks/maeve-csms/manager/ocpi/render"
	"github.com/thoughtworks/maeve-csms/manager/ocpi/v221"
	"github.com/thoughtworks/maeve-csms/manager/rating"
	"github.com/thoughtworks/maeve-csms/manager/store"
)

const (
	sessionsPath = "/2.2.1/sessions/DE/ACM/"
	cdrsPath     = "/2.2.1/cdrs"
)

var testParty = &store.OcpiTenantParty{Id: "party-a", OrgId: testOrg, CountryCode: "DE", PartyId: "ACM"}

// ocpiSession stores the OCPI session n of the eMSP NL*EMS on the connection, as the
// projector renders it.
func (f *fixture) ocpiSession(t *testing.T, conn *store.OcpiConnection, n int) *store.OcpiSessionRecord {
	t.Helper()
	started := testNow.Add(-time.Hour)
	energy := int64(2500)
	id := fmt.Sprintf("0193b2c4-0000-7000-8000-00000000d%03d", n)
	session := render.Session(render.SessionInput{
		Party: testParty, Id: id,
		Transaction: &store.Transaction{ChargeStationId: testStation, TransactionId: fmt.Sprintf("tx-%d", n), StartedAt: &started, EnergyWh: &energy},
		Place:       render.SessionPlace{LocationId: "LOC1", EvseUid: "0193b2c4-0000-7000-8000-00000000e001", ConnectorId: "1"},
		Token:       v221.CdrToken{CountryCode: "NL", PartyId: "EMS", Uid: "0102030405", Type: "RFID", ContractId: "NL-EMS-C12345678-X"},
		AuthMethod:  v221.AuthMethodWhitelist,
		Rating: &rating.Result{Currency: "EUR", TotalEnergyWh: energy, ChargingPeriods: []rating.ChargingPeriod{
			{StartDateTime: started, Dimensions: []rating.Dimension{{Type: "ENERGY", Volume: 2.5}, {Type: "TIME", Volume: 1}}}},
			Breakdown: rating.PriceBreakdown{Total: money.Price{ExclVat: 7500, InclVat: 8925}}},
		LastUpdated: testNow,
	})
	data, err := json.Marshal(session)
	require.NoError(t, err)
	rec := &store.OcpiSessionRecord{Id: id, OrgId: testOrg, PartyRef: "party-a", ConnectionId: conn.Id, EmspCountryCode: "NL", EmspPartyId: "EMS",
		StationKey: testStation, TransactionId: fmt.Sprintf("tx-%d", n), Status: store.OcpiSessionStatusActive, Data: data, LastUpdated: testNow}
	require.NoError(t, f.store.UpsertOcpiSession(context.Background(), rec))
	return rec
}

// ocpiCdr stores the OCPI CDR n of the session, as the projector renders it.
func (f *fixture) ocpiCdr(t *testing.T, conn *store.OcpiConnection, rec *store.OcpiSessionRecord, n int) *store.OcpiCdrRecord {
	t.Helper()
	var session v221.Session
	require.NoError(t, json.Unmarshal(rec.Data, &session))
	native := &store.Cdr{Id: fmt.Sprintf("0193b2c4-0000-7000-8000-00000000f%03d", n), OcpiId: fmt.Sprintf("CDR%03d", n),
		FinancialType: store.CdrFinancialTypeDebit, StartDateTime: testNow.Add(-time.Hour), EndDateTime: testNow, Currency: "EUR",
		Location: &store.CdrLocation{Id: "LOC1", Address: "Example Street 1", City: "Exampletown", Country: "DEU", Latitude: "52.52",
			Longitude: "13.405", EvseUid: session.EvseUid, EvseId: "DE*ACM*E1", ConnectorId: "1", ConnectorStandard: "IEC_62196_T2",
			ConnectorFormat: "SOCKET", ConnectorPowerType: "AC_3_PHASE"},
		TotalEnergyWh: 2500, TotalTimeS: 3600, TotalChargingS: 3600, TotalCost: money.Price{ExclVat: 7500, InclVat: 8925}, CreatedAt: testNow}
	cdr, err := render.CDR(render.CdrInput{Party: testParty, Cdr: native, Session: &session})
	require.NoError(t, err)
	data, err := json.Marshal(cdr)
	require.NoError(t, err)
	stored := &store.OcpiCdrRecord{Id: native.Id, OrgId: testOrg, PartyRef: "party-a", ConnectionId: conn.Id, EmspCountryCode: "NL",
		EmspPartyId: "EMS", SessionId: &rec.Id, Data: data, LastUpdated: testNow}
	require.NoError(t, f.store.CreateOcpiCdr(context.Background(), stored))
	return stored
}

func (f *fixture) enqueueTo(t *testing.T, conn *store.OcpiConnection, module, objectKey string, op store.OcpiPushOperation) {
	t.Helper()
	require.NoError(t, f.store.EnqueueOcpiPush(context.Background(), &store.OcpiPushItem{
		ConnectionId: conn.Id, Module: module, ObjectKey: objectKey, Operation: op}))
}

// typicalSession is what a typical eMSP reads from a session it gets.
type typicalSession struct {
	CountryCode   string    `json:"country_code"`
	PartyId       string    `json:"party_id"`
	Id            string    `json:"id"`
	StartDateTime time.Time `json:"start_date_time"`
	Kwh           float64   `json:"kwh"`
	CdrToken      struct {
		Uid        string `json:"uid"`
		Type       string `json:"type"`
		ContractId string `json:"contract_id"`
	} `json:"cdr_token"`
	AuthMethod      string `json:"auth_method"`
	LocationId      string `json:"location_id"`
	EvseUid         string `json:"evse_uid"`
	ConnectorId     string `json:"connector_id"`
	Currency        string `json:"currency"`
	ChargingPeriods []struct {
		StartDateTime time.Time `json:"start_date_time"`
		Dimensions    []struct {
			Type   string  `json:"type"`
			Volume float64 `json:"volume"`
		} `json:"dimensions"`
	} `json:"charging_periods"`
	TotalCost *struct {
		ExclVat float64  `json:"excl_vat"`
		InclVat *float64 `json:"incl_vat"`
	} `json:"total_cost"`
	Status      string    `json:"status"`
	LastUpdated time.Time `json:"last_updated"`
}

// typicalCdr is what a typical eMSP reads from a CDR it gets.
type typicalCdr struct {
	Id            string    `json:"id"`
	StartDateTime time.Time `json:"start_date_time"`
	EndDateTime   time.Time `json:"end_date_time"`
	SessionId     string    `json:"session_id"`
	CdrToken      struct {
		Uid        string `json:"uid"`
		ContractId string `json:"contract_id"`
	} `json:"cdr_token"`
	CdrLocation struct {
		Id          string `json:"id"`
		Address     string `json:"address"`
		City        string `json:"city"`
		Country     string `json:"country"`
		Coordinates struct {
			Latitude  string `json:"latitude"`
			Longitude string `json:"longitude"`
		} `json:"coordinates"`
		EvseUid     string `json:"evse_uid"`
		EvseId      string `json:"evse_id"`
		ConnectorId string `json:"connector_id"`
	} `json:"cdr_location"`
	Currency        string `json:"currency"`
	ChargingPeriods []struct {
		Dimensions []struct {
			Type   string  `json:"type"`
			Volume float64 `json:"volume"`
		} `json:"dimensions"`
	} `json:"charging_periods"`
	TotalCost struct {
		ExclVat float64  `json:"excl_vat"`
		InclVat *float64 `json:"incl_vat"`
	} `json:"total_cost"`
	TotalEnergy float64   `json:"total_energy"`
	TotalTime   float64   `json:"total_time"`
	Credit      *bool     `json:"credit"`
	LastUpdated time.Time `json:"last_updated"`
}

func TestPushOfASession(t *testing.T) {
	f := newFixture(t)
	conn := f.connection(t, store.OcpiConnectionKindDirect)
	rec := f.ocpiSession(t, conn, 1)
	f.enqueueTo(t, conn, "sessions", rec.Id, store.OcpiPushPut)

	assert.Equal(t, 1, f.process(t))
	puts := f.emsp.RequestsTo(http.MethodPut, sessionsPath+rec.Id)
	require.Len(t, puts, 1)
	assert.JSONEq(t, string(rec.Data), string(puts[0].Body), "the session as it was stored")
	assert.Equal(t, "NL", puts[0].Header.Get("OCPI-to-country-code"))
	assert.Equal(t, "EMS", puts[0].Header.Get("OCPI-to-party-id"))
	assert.Equal(t, "DE", puts[0].Header.Get("OCPI-from-country-code"))

	got := decodeBody[typicalSession](t, puts[0])
	assert.Equal(t, rec.Id, got.Id)
	assert.Equal(t, testNow.Add(-time.Hour), got.StartDateTime)
	assert.Equal(t, 2.5, got.Kwh)
	assert.Equal(t, "0102030405", got.CdrToken.Uid)
	assert.Equal(t, "WHITELIST", got.AuthMethod)
	assert.Equal(t, "LOC1", got.LocationId)
	assert.Equal(t, "EUR", got.Currency)
	require.Len(t, got.ChargingPeriods, 1)
	assert.Equal(t, "ENERGY", got.ChargingPeriods[0].Dimensions[0].Type)
	require.NotNil(t, got.TotalCost)
	assert.Equal(t, 0.75, got.TotalCost.ExclVat)
	assert.Equal(t, "ACTIVE", got.Status)

	pushed, err := f.store.GetOcpiSession(context.Background(), rec.Id)
	require.NoError(t, err)
	require.NotNil(t, pushed.LastPushedAt)
	assert.Equal(t, testNow, *pushed.LastPushedAt)
	assert.Empty(t, f.pushes(t, conn, ""))

	t.Run("a PATCH sends what changes while it runs", func(t *testing.T) {
		f.enqueueTo(t, conn, "sessions", rec.Id, store.OcpiPushPatch)
		f.process(t)
		patches := f.emsp.RequestsTo(http.MethodPatch, sessionsPath+rec.Id)
		require.Len(t, patches, 1)
		var fields map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(patches[0].Body, &fields))
		assert.NotContains(t, fields, "charging_periods")
		assert.Contains(t, fields, "kwh")
		assert.Contains(t, fields, "total_cost")
		assert.Contains(t, fields, "last_updated")
		patch := decodeBody[v221.SessionPatch](t, patches[0])
		assert.Equal(t, v221.SessionStatusActive, patch.Status)
		assert.Equal(t, "EMS", patches[0].Header.Get("OCPI-to-party-id"))
	})
}

func TestPushOfASessionThroughAHubGoesToTheEmspOfTheToken(t *testing.T) {
	f := newFixture(t)
	conn := f.connection(t, store.OcpiConnectionKindHub)
	rec := f.ocpiSession(t, conn, 1)
	f.enqueueTo(t, conn, "sessions", rec.Id, store.OcpiPushPut)
	f.process(t)
	puts := f.emsp.RequestsTo(http.MethodPut, sessionsPath+rec.Id)
	require.Len(t, puts, 1)
	assert.Equal(t, "NL", puts[0].Header.Get("OCPI-to-country-code"))
	assert.Equal(t, "EMS", puts[0].Header.Get("OCPI-to-party-id"), "not the hub")
}

func TestPushOfACdr(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	conn := f.connection(t, store.OcpiConnectionKindDirect)
	rec := f.ocpiSession(t, conn, 1)
	cdr := f.ocpiCdr(t, conn, rec, 1)
	where := "https://emsp.example.com/ocpi/2.2.1/cdrs/received/1"
	f.emsp.Script(http.MethodPost, cdrsPath, ocpitest.Scripted{Header: http.Header{"Location": {where}}})
	f.enqueueTo(t, conn, "cdrs", cdr.Id, store.OcpiPushPost)

	f.process(t)
	posts := f.emsp.RequestsTo(http.MethodPost, cdrsPath)
	require.Len(t, posts, 1)
	assert.JSONEq(t, string(cdr.Data), string(posts[0].Body))
	assert.Equal(t, "NL", posts[0].Header.Get("OCPI-to-country-code"))
	assert.Equal(t, "EMS", posts[0].Header.Get("OCPI-to-party-id"))
	got := decodeBody[typicalCdr](t, posts[0])
	assert.Equal(t, "CDR001", got.Id)
	assert.Equal(t, rec.Id, got.SessionId)
	assert.Equal(t, "0102030405", got.CdrToken.Uid)
	assert.Equal(t, "DEU", got.CdrLocation.Country)
	assert.Equal(t, "52.520000", got.CdrLocation.Coordinates.Latitude)
	assert.Equal(t, "DE*ACM*E1", got.CdrLocation.EvseId)
	assert.Equal(t, 2.5, got.TotalEnergy)
	assert.Equal(t, 1.0, got.TotalTime)
	assert.Equal(t, 0.75, got.TotalCost.ExclVat)
	assert.False(t, *got.Credit)
	assert.Equal(t, testNow.Add(-time.Hour), got.StartDateTime)

	delivered, err := f.store.GetOcpiCdr(ctx, cdr.Id)
	require.NoError(t, err)
	require.NotNil(t, delivered.DeliveredAt)
	assert.Equal(t, testNow, *delivered.DeliveredAt)
	require.NotNil(t, delivered.PeerLocationUrl)
	assert.Equal(t, where, *delivered.PeerLocationUrl)
	assert.Empty(t, f.pushes(t, conn, ""))

	t.Run("a delivered CDR is not sent again", func(t *testing.T) {
		f.enqueueTo(t, conn, "cdrs", cdr.Id, store.OcpiPushPost)
		f.process(t)
		assert.Len(t, f.emsp.RequestsTo(http.MethodPost, cdrsPath), 1)
		assert.Empty(t, f.pushes(t, conn, ""))
	})
}

func TestPushesOfCdrsThatFail(t *testing.T) {
	post := func(t *testing.T, f *fixture, answer ocpitest.Scripted) (*store.OcpiConnection, *store.OcpiCdrRecord) {
		conn := f.connection(t, store.OcpiConnectionKindDirect)
		cdr := f.ocpiCdr(t, conn, f.ocpiSession(t, conn, 1), 1)
		f.emsp.Script(http.MethodPost, cdrsPath, answer)
		f.enqueueTo(t, conn, "cdrs", cdr.Id, store.OcpiPushPost)
		return conn, cdr
	}

	t.Run("a CDR is retried long after the max_age of the other pushes", func(t *testing.T) {
		f := newFixture(t)
		conn, _ := post(t, f, ocpitest.Scripted{HTTPStatus: http.StatusServiceUnavailable, StatusCode: v221.StatusServerError})
		f.clock.Step(25 * time.Hour)
		f.process(t)
		pending := f.pushes(t, conn, store.OcpiPushPending)
		require.Len(t, pending, 1)
		assert.Equal(t, 1, pending[0].Attempts)
		f.clock.Step(30 * 24 * time.Hour)
		f.process(t)
		assert.Len(t, f.pushes(t, conn, store.OcpiPushPending), 1)
		assert.Empty(t, f.pushes(t, conn, store.OcpiPushFailed))
		assert.Len(t, f.emsp.RequestsTo(http.MethodPost, cdrsPath), 2)
	})

	t.Run("an answer with the status code 2001 fails for good", func(t *testing.T) {
		f := newFixture(t)
		conn, cdr := post(t, f, ocpitest.Scripted{StatusCode: v221.StatusInvalidParameters, StatusMessage: "invalid CDR"})
		f.process(t)
		failed := f.pushes(t, conn, store.OcpiPushFailed)
		require.Len(t, failed, 1)
		assert.Contains(t, *failed[0].LastError, "invalid CDR")
		evs := f.events.events()
		require.Len(t, evs, 1)
		assert.Equal(t, events.TypeOcpiModuleSyncFailed, evs[0].Type)
		data := evs[0].Data.(events.OcpiModuleSyncFailedData)
		assert.Equal(t, "cdrs", data.Module)
		assert.Equal(t, cdr.Id, data.ObjectKey)
		assert.Equal(t, 1, f.moduleSyncOf(t, conn, "cdrs").ConsecutiveFailures)
		got, err := f.store.GetOcpiCdr(context.Background(), cdr.Id)
		require.NoError(t, err)
		assert.Nil(t, got.DeliveredAt)
	})
}

func TestPushesOfSessionsAndCdrsOfATenant(t *testing.T) {
	for _, status := range []store.TenantStatus{store.TenantStatusSuspended, store.TenantStatusCancelled, store.TenantStatusPurging} {
		t.Run(string(status), func(t *testing.T) {
			ctx := context.Background()
			f := newFixture(t)
			conn := f.connection(t, store.OcpiConnectionKindDirect)
			rec := f.ocpiSession(t, conn, 1)
			cdr := f.ocpiCdr(t, conn, rec, 1)
			f.enqueueTo(t, conn, "sessions", rec.Id, store.OcpiPushPut)
			f.enqueueTo(t, conn, "cdrs", cdr.Id, store.OcpiPushPost)
			set := status
			if status == store.TenantStatusPurging {
				set = store.TenantStatusCancelled
			}
			_, err := f.store.SetTenantStatus(ctx, testOrg, set)
			require.NoError(t, err)
			if status == store.TenantStatusPurging {
				require.NoError(t, f.store.BeginTenantPurge(ctx, testOrg))
			}

			f.process(t)
			assert.Empty(t, f.pushes(t, conn, ""))
			sent := len(f.emsp.Requests())
			if status.Purged() {
				assert.Zero(t, sent, "nothing is sent for a tenant whose data is deleted")
			} else {
				assert.Equal(t, 2, sent, "a tenant that does not pay is pushed for")
			}
		})
	}
}

func TestCdrSync(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	syncer := &push.CdrSyncer{Cdrs: f.store, Pushes: f.store}
	conn := f.connection(t, store.OcpiConnectionKindDirect)
	rec := f.ocpiSession(t, conn, 1)
	delivered := f.ocpiCdr(t, conn, rec, 1)
	undelivered := f.ocpiCdr(t, conn, rec, 2)
	require.NoError(t, f.store.MarkOcpiCdrDelivered(ctx, delivered.Id, conn.Id, testNow, nil))

	n, err := syncer.Sync(ctx, conn)
	require.NoError(t, err)
	assert.Equal(t, 1, n)
	pending := f.pushes(t, conn, store.OcpiPushPending)
	require.Len(t, pending, 1)
	assert.Equal(t, "cdrs", pending[0].Module)
	assert.Equal(t, undelivered.Id, pending[0].ObjectKey)
	assert.Equal(t, store.OcpiPushPost, pending[0].Operation)
	assert.Equal(t, "EMS", *pending[0].ToPartyId)

	t.Run("a hub gets the CDRs of the sessions that came through it", func(t *testing.T) {
		hub := f.connection(t, store.OcpiConnectionKindHub)
		throughHub := f.ocpiCdr(t, hub, f.ocpiSession(t, hub, 2), 3)
		n, err := syncer.Sync(ctx, hub)
		require.NoError(t, err)
		assert.Equal(t, 1, n)
		pending := f.pushes(t, hub, store.OcpiPushPending)
		require.Len(t, pending, 1)
		assert.Equal(t, throughHub.Id, pending[0].ObjectKey)
	})

	t.Run("a peer that is no eMSP gets none", func(t *testing.T) {
		other := f.connection(t, store.OcpiConnectionKindDirect)
		f.update(t, other, func(c *store.OcpiConnection) {
			c.PeerRoles = []store.OcpiPeerRole{{Role: "CPO", CountryCode: "NL", PartyId: "CPX"}}
		})
		other, err := f.store.GetOcpiConnection(ctx, other.Id)
		require.NoError(t, err)
		n, err := syncer.Sync(ctx, other)
		require.NoError(t, err)
		assert.Zero(t, n)
	})
}
