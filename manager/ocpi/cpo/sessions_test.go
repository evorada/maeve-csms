// SPDX-License-Identifier: Apache-2.0

package cpo

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thoughtworks/maeve-csms/manager/ocpi/peer"
	"github.com/thoughtworks/maeve-csms/manager/ocpi/v221"
	"github.com/thoughtworks/maeve-csms/manager/store"
)

const (
	sessionsURL = "http://" + testHost + "/DEACM/cpo/2.2.1/sessions"
	cdrsURL     = "http://" + testHost + "/DEACM/cpo/2.2.1/cdrs"

	connA       = "00000000-0000-4000-8000-000000000001" // tokenA: party-a, eMSPs NL*EMS and NL*EM2
	connB       = "00000000-0000-4000-8000-000000000002" // tokenB: party-b
	connHub     = "00000000-0000-4000-8000-000000000006" // tokenHub: party-a through a hub
	connAnother = "00000000-0000-4000-8000-0000000000bb" // tokenAnother: party-a, the eMSP BE*OTH
	// tokenAnother is the token of another eMSP of party-a.
	tokenAnother = "token-of-another-emsp"
)

// withSessions serves the sessions and the cdrs modules on the fixture, with a connection
// of party-a to another eMSP.
func withSessions(t *testing.T, f *fixture) {
	t.Helper()
	config := f.server.deps.Config
	config.MaxRequestBytes = 1 << 10
	f.server = NewServer(Deps{
		Tenants: f.store, Parties: f.store, Connections: f.store, Credentials: f.svc, Clock: f.svc.Clock,
		Sessions: f.store, Cdrs: f.store, Config: config,
	})
	require.NoError(t, f.store.CreateOcpiConnection(context.Background(), &store.OcpiConnection{
		Id: connAnother, OrgId: testOrg, PartyRef: "party-a", Name: "another eMSP", Kind: store.OcpiConnectionKindDirect,
		Purpose: store.OcpiConnectionPurposeRoaming, Status: store.OcpiConnectionStatusConnected, InitiatedBy: store.OcpiConnectionInitiatorUs,
		PeerRoles:        []store.OcpiPeerRole{{Role: "EMSP", CountryCode: "BE", PartyId: "OTH"}},
		InboundTokenHash: peer.HashToken(tokenAnother), CreatedAt: testNow, UpdatedAt: testNow,
	}))
}

// nextSession numbers the sessions of the tests.
var nextSession atomic.Int32

// addSession stores a session of the party for the eMSP on the connection, updated at the
// time, and its CDR.
func addSession(t *testing.T, f *fixture, id, partyRef, connectionId, emsp string, at time.Time) {
	t.Helper()
	ctx := context.Background()
	data := fmt.Sprintf(`{"id":%q}`, id)
	sessionId := fmt.Sprintf("0193b2c4-0000-7000-8000-%012d", nextSession.Add(1))
	require.NoError(t, f.store.UpsertOcpiSession(ctx, &store.OcpiSessionRecord{
		Id: sessionId, OrgId: testOrg, PartyRef: partyRef, ConnectionId: connectionId, EmspCountryCode: emsp[:2], EmspPartyId: emsp[2:],
		StationKey: "acme01.CP001", TransactionId: "tx-" + id, Status: store.OcpiSessionStatusActive, Data: []byte(data), LastUpdated: at,
	}))
	require.NoError(t, f.store.CreateOcpiCdr(ctx, &store.OcpiCdrRecord{
		Id: "CDR-" + id, OrgId: testOrg, PartyRef: partyRef, ConnectionId: connectionId, EmspCountryCode: emsp[:2], EmspPartyId: emsp[2:],
		SessionId: &sessionId, Data: []byte(fmt.Sprintf(`{"id":"CDR-%s"}`, id)), LastUpdated: at,
	}))
}

func objectIds(t *testing.T, data json.RawMessage) []string {
	t.Helper()
	var objects []struct {
		Id string `json:"id"`
	}
	require.NoError(t, json.Unmarshal(data, &objects))
	ids := []string{}
	for _, o := range objects {
		ids = append(ids, o.Id)
	}
	return ids
}

func sessionIdOf(t *testing.T, f *fixture, id string) string {
	t.Helper()
	rec, err := f.store.LookupOcpiSessionByTransaction(context.Background(), "acme01.CP001", "tx-"+id)
	require.NoError(t, err)
	require.NotNil(t, rec)
	return rec.Id
}

func TestSessionsAndCdrsLists(t *testing.T) {
	f := newFixture(t)
	withSessions(t, f)
	for i := range 12 {
		addSession(t, f, fmt.Sprintf("S%02d", i), "party-a", connA, "NLEMS", testNow.Add(time.Duration(i)*time.Minute))
	}
	addSession(t, f, "E2", "party-a", connA, "NLEM2", testNow.Add(time.Hour))
	addSession(t, f, "OTHER", "party-a", connAnother, "BEOTH", testNow)
	addSession(t, f, "HUB1", "party-a", connHub, "FRHMS", testNow)
	addSession(t, f, "HUB2", "party-a", connHub, "NLEMS", testNow.Add(2*time.Hour))
	addSession(t, f, "OFB", "party-b", connB, "NLEMS", testNow)

	t.Run("a page of the sessions of the eMSPs of the connection, with the headers of the next one", func(t *testing.T) {
		rec := f.call(t, http.MethodGet, sessionsURL+"?offset=4&limit=4", tokenA, nil)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		env := decodeEnvelope(t, rec)
		assert.Equal(t, v221.StatusSuccess, env.StatusCode)
		assert.Equal(t, []string{"S04", "S05", "S06", "S07"}, objectIds(t, env.Data))
		assert.Equal(t, "14", rec.Header().Get("X-Total-Count"), "12, E2 of the second eMSP and HUB2 that came through a hub")
		assert.Equal(t, "4", rec.Header().Get("X-Limit"))
		assert.Equal(t, `<https://acme.ocpi.example.com/DEACM/cpo/2.2.1/sessions?limit=4&offset=8>; rel="next"`, rec.Header().Get("Link"))
		assert.Equal(t, "DE", rec.Header().Get(peer.HeaderFromCountryCode))

		rec = f.call(t, http.MethodGet, sessionsURL+"?offset=10", tokenA, nil)
		assert.Equal(t, []string{"S10", "S11", "E2", "HUB2"}, objectIds(t, decodeEnvelope(t, rec).Data))
		assert.Empty(t, rec.Header().Get("Link"))
	})

	t.Run("date_from is inclusive and date_to exclusive", func(t *testing.T) {
		from := testNow.Add(3 * time.Minute).Format(time.RFC3339)
		to := testNow.Add(6 * time.Minute).Format(time.RFC3339)
		rec := f.call(t, http.MethodGet, sessionsURL+"?date_from="+from+"&date_to="+to, tokenA, nil)
		require.Equal(t, http.StatusOK, rec.Code)
		assert.Equal(t, []string{"S03", "S04", "S05"}, objectIds(t, decodeEnvelope(t, rec).Data))
	})

	t.Run("an eMSP sees only its own", func(t *testing.T) {
		rec := f.call(t, http.MethodGet, sessionsURL, tokenAnother, nil)
		require.Equal(t, http.StatusOK, rec.Code)
		assert.Equal(t, []string{"OTHER"}, objectIds(t, decodeEnvelope(t, rec).Data))
		rec = f.call(t, http.MethodGet, cdrsURL, tokenAnother, nil)
		require.Equal(t, http.StatusOK, rec.Code)
		assert.Equal(t, []string{"CDR-OTHER"}, objectIds(t, decodeEnvelope(t, rec).Data))
	})

	t.Run("a hub sees those that came through it, a party behind it only its own", func(t *testing.T) {
		rec := f.call(t, http.MethodGet, sessionsURL, tokenHub, nil, fromHub...)
		require.Equal(t, http.StatusOK, rec.Code)
		assert.Equal(t, []string{"HUB1", "HUB2"}, objectIds(t, decodeEnvelope(t, rec).Data))
		rec = f.call(t, http.MethodGet, sessionsURL, tokenHub, nil,
			peer.HeaderFromCountryCode, "FR", peer.HeaderFromPartyId, "HMS", peer.HeaderToCountryCode, "DE", peer.HeaderToPartyId, "ACM")
		require.Equal(t, http.StatusOK, rec.Code)
		assert.Equal(t, []string{"HUB1"}, objectIds(t, decodeEnvelope(t, rec).Data))
	})

	t.Run("the CDRs", func(t *testing.T) {
		rec := f.call(t, http.MethodGet, cdrsURL+"?limit=2", tokenA, nil)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		assert.Equal(t, []string{"CDR-S00", "CDR-S01"}, objectIds(t, decodeEnvelope(t, rec).Data))
		assert.Equal(t, "14", rec.Header().Get("X-Total-Count"))
		assert.Equal(t, `<https://acme.ocpi.example.com/DEACM/cpo/2.2.1/cdrs?limit=2&offset=2>; rel="next"`, rec.Header().Get("Link"))
	})

	t.Run("a list is recorded as a sync of its module", func(t *testing.T) {
		syncs, err := f.store.ListOcpiModuleSyncs(context.Background(), connA)
		require.NoError(t, err)
		modules := []string{}
		for _, s := range syncs {
			assert.Equal(t, store.OcpiSyncServe, s.Direction)
			modules = append(modules, s.Module)
		}
		assert.ElementsMatch(t, []string{"sessions", "cdrs"}, modules)
	})

	t.Run("a disabled module is not served", func(t *testing.T) {
		conn, err := f.store.GetOcpiConnection(context.Background(), connAnother)
		require.NoError(t, err)
		conn.DisabledModules = []string{"cdrs"}
		require.NoError(t, f.store.UpdateOcpiConnection(context.Background(), conn))
		rec := f.call(t, http.MethodGet, cdrsURL, tokenAnother, nil)
		assert.Equal(t, http.StatusNotFound, rec.Code)
		rec = f.call(t, http.MethodGet, sessionsURL, tokenAnother, nil)
		assert.Equal(t, http.StatusOK, rec.Code)
	})
}

func TestChargingPreferences(t *testing.T) {
	f := newFixture(t)
	withSessions(t, f)
	addSession(t, f, "S1", "party-a", connA, "NLEMS", testNow)
	url := sessionsURL + "/" + sessionIdOf(t, f, "S1") + "/charging_preferences"
	body := func() *strings.Reader {
		return strings.NewReader(`{"profile_type":"FAST","departure_time":"2026-12-22T18:00:00Z","energy_need":20}`)
	}

	rec := f.call(t, http.MethodPut, url, tokenA, body())
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	env := decodeEnvelope(t, rec)
	assert.Equal(t, v221.StatusSuccess, env.StatusCode)
	assert.JSONEq(t, `"NOT_POSSIBLE"`, string(env.Data))

	t.Run("the session of another eMSP is unknown", func(t *testing.T) {
		rec := f.call(t, http.MethodPut, url, tokenAnother, body())
		assert.Equal(t, http.StatusNotFound, rec.Code)
		env := decodeEnvelope(t, rec)
		assert.Equal(t, v221.StatusUnknownLocation, env.StatusCode)
		assert.Equal(t, "Unknown session", env.StatusMessage)
	})

	t.Run("a session that does not exist is unknown", func(t *testing.T) {
		rec := f.call(t, http.MethodPut, sessionsURL+"/0193b2c4-0000-7000-8000-000000000404/charging_preferences", tokenA, body())
		assert.Equal(t, http.StatusNotFound, rec.Code)
		assert.Equal(t, v221.StatusUnknownLocation, decodeEnvelope(t, rec).StatusCode)
	})

	t.Run("a body that is not charging preferences is 2001", func(t *testing.T) {
		rec := f.call(t, http.MethodPut, url, tokenA, strings.NewReader(`{"energy_need":20}`))
		assert.Equal(t, v221.StatusInvalidParameters, decodeEnvelope(t, rec).StatusCode)
	})
}

func TestVersionDetailsListSessionsAndCdrs(t *testing.T) {
	f := newFixture(t)
	withSessions(t, f)
	rec := f.call(t, http.MethodGet, "http://"+testHost+"/DEACM/cpo/2.2.1", tokenA, nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	data := string(decodeEnvelope(t, rec).Data)
	assert.Contains(t, data, `{"identifier":"sessions","role":"SENDER","url":"https://acme.ocpi.example.com/DEACM/cpo/2.2.1/sessions"}`)
	assert.Contains(t, data, `{"identifier":"cdrs","role":"SENDER","url":"https://acme.ocpi.example.com/DEACM/cpo/2.2.1/cdrs"}`)
}
