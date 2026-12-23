// SPDX-License-Identifier: Apache-2.0

package cpo

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thoughtworks/maeve-csms/manager/ocpi/commands"
	"github.com/thoughtworks/maeve-csms/manager/ocpi/v221"
	"github.com/thoughtworks/maeve-csms/manager/store"
)

const commandsURL = "http://" + testHost + "/DEACM/cpo/2.2.1/commands/"

// commandQueue takes every command.
type commandQueue struct{ enqueued []*store.Command }

func (q *commandQueue) Enqueue(_ context.Context, cmd *store.Command) (*store.Command, error) {
	q.enqueued = append(q.enqueued, cmd)
	return cmd, nil
}

func (q *commandQueue) Cancel(context.Context, string) (*store.Command, error) { return nil, nil }

// withCommands serves the commands module on the fixture, with a station at LOC-1 whose
// EVSE is that of the fixtures.
func withCommands(t *testing.T) (*fixture, *commandQueue) {
	t.Helper()
	ctx := context.Background()
	f := newFixture(t)
	config := f.server.deps.Config
	config.MaxRequestBytes = 1 << 12
	q := &commandQueue{}
	f.server = NewServer(Deps{Tenants: f.store, Parties: f.store, Connections: f.store, Credentials: f.svc, Clock: f.svc.Clock, Config: config,
		Commands: &commands.Service{Store: f.store, Queue: q, Client: f.svc.Peer, Clock: f.svc.Clock,
			Config: commands.Config{ResultTimeout: time.Minute, ResponseTimeout: 30 * time.Second}}})
	conn, err := f.store.GetOcpiConnection(ctx, connA)
	require.NoError(t, err)
	conn.PeerVersionsUrl = "https://emsp.example.com/ocpi/versions"
	require.NoError(t, f.store.UpdateOcpiConnection(ctx, conn))

	f.addLocation(t, testOrg, "party-a", "acme01.CP001", "0193b2c4-0000-7000-8000-00000000e001")
	return f, q
}

// addLocation adds LOC-1 of the party with the EVSE of a connected station.
func (f *fixture) addLocation(t *testing.T, org, party, station, evse string) {
	t.Helper()
	ctx := context.Background()
	require.NoError(t, f.store.SetChargeStationAuth(ctx, station, &store.ChargeStationAuth{OrgId: org}))
	require.NoError(t, f.store.SetChargeStationRuntimeDetails(ctx, station, &store.ChargeStationRuntimeDetails{OcppVersion: "1.6"}))
	require.NoError(t, f.store.SetChargeStationStatus(ctx, station, &store.ChargeStationStatus{Connected: true}))
	loc := &store.AssetLocation{OrgId: org, PartyRef: party, OcpiId: "LOC-1", Address: "Example Street 1", City: "Exampletown",
		Country: "DEU", Latitude: "52.52", Longitude: "13.405", TimeZone: "Europe/Berlin", Publish: true}
	require.NoError(t, f.store.CreateAssetLocation(ctx, loc))
	require.NoError(t, f.store.CreateAssetEvse(ctx, &store.AssetEvse{Id: evse, OrgId: org, LocationId: loc.Id,
		StationKey: station, OcppEvseId: 1, Connectors: []*store.AssetConnector{{OcppConnectorId: 1, Standard: "IEC_62196_T2", Format: "SOCKET",
			PowerType: "AC_3_PHASE", MaxVoltage: 400, MaxAmperage: 32}}}))
}

// commandBody is a fixture of a command with the changes.
func commandBody(t *testing.T, name string, changes map[string]any) *strings.Reader {
	t.Helper()
	raw, err := os.ReadFile("../v221/testdata/commands/" + name)
	require.NoError(t, err)
	var body map[string]any
	require.NoError(t, json.Unmarshal(raw, &body))
	for name, value := range changes {
		body[name] = value
	}
	data, err := json.Marshal(body)
	require.NoError(t, err)
	return strings.NewReader(string(data))
}

func TestTheCommandsModule(t *testing.T) {
	f, q := withCommands(t)
	details := decodeEnvelope(t, f.call(t, http.MethodGet, "http://"+testHost+"/DEACM/cpo/2.2.1", tokenA, nil))
	assert.Contains(t, string(details.Data), `{"identifier":"commands","role":"RECEIVER","url":"https://acme.ocpi.example.com/DEACM/cpo/2.2.1/commands"}`)

	for command, tc := range map[string]struct {
		file    string
		changes map[string]any
		answer  string
	}{
		"START_SESSION":      {"start_session.json", nil, `{"result": "ACCEPTED", "timeout": 60}`},
		"UNLOCK_CONNECTOR":   {"unlock_connector.json", nil, `{"result": "ACCEPTED", "timeout": 60}`},
		"RESERVE_NOW":        {"reserve_now.json", map[string]any{"expiry_date": testNow.Add(time.Hour)}, `{"result": "ACCEPTED", "timeout": 60}`},
		"STOP_SESSION":       {"stop_session.json", nil, `{"result": "UNKNOWN_SESSION", "timeout": 60, "message": [{"language": "en", "text": "unknown session"}]}`},
		"CANCEL_RESERVATION": {"cancel_reservation.json", map[string]any{"reservation_id": "NONE"}, `{"result": "REJECTED", "timeout": 60, "message": [{"language": "en", "text": "unknown reservation"}]}`},
	} {
		rec := f.call(t, http.MethodPost, commandsURL+command, tokenA, commandBody(t, tc.file, tc.changes),
			"OCPI-from-country-code", "NL", "OCPI-from-party-id", "EMS", "OCPI-to-country-code", "DE", "OCPI-to-party-id", "ACM")
		assertStatus(t, rec, http.StatusOK, v221.StatusSuccess, command)
		assert.JSONEq(t, tc.answer, string(decodeEnvelope(t, rec).Data), command)
		assert.Equal(t, "EMS", rec.Header().Get("OCPI-to-party-id"))
	}
	assert.Len(t, q.enqueued, 3)
}

func TestEachTenantHasItsOwnLongestReservation(t *testing.T) {
	ctx := context.Background()
	f, q := withCommands(t)
	const evse = "0193b2c4-0000-7000-8000-00000000e002"
	f.addLocation(t, testOtherOrg, "party-o", "other1.CP001", evse)
	conns, err := f.store.ListOcpiConnections(ctx, store.OcpiConnectionFilter{OrgId: testOtherOrg})
	require.NoError(t, err)
	require.Len(t, conns, 1)
	conns[0].PeerVersionsUrl = "https://emsp.example.com/ocpi/versions"
	require.NoError(t, f.store.UpdateOcpiConnection(ctx, conns[0]))
	tenant, err := f.store.GetTenant(ctx, testOtherOrg)
	require.NoError(t, err)
	tenant.Config = json.RawMessage(`{"version":1,"emsp_max_reservation_s":3600}`)
	require.NoError(t, f.store.PutTenant(ctx, tenant))

	inTwoHours := map[string]any{"expiry_date": testNow.Add(2 * time.Hour)}
	rec := f.call(t, http.MethodPost, commandsURL+"RESERVE_NOW", tokenA, commandBody(t, "reserve_now.json", inTwoHours))
	assert.JSONEq(t, `{"result": "ACCEPTED", "timeout": 60}`, string(decodeEnvelope(t, rec).Data))
	inTwoHours["evse_uid"] = evse
	rec = f.call(t, http.MethodPost, "http://other.ocpi.example.com/DEOTH/cpo/2.2.1/commands/RESERVE_NOW", tokenOtherOrg, commandBody(t, "reserve_now.json", inTwoHours))
	assert.JSONEq(t, `{"result": "REJECTED", "timeout": 60, "message": [{"language": "en", "text": "a reservation can last 1h0m0s at most"}]}`,
		string(decodeEnvelope(t, rec).Data))
	assert.Len(t, q.enqueued, 1)
}

func TestCommandsThatAreRefused(t *testing.T) {
	f, q := withCommands(t)
	post := func(command, token string, body *strings.Reader, httpStatus, code int, msg string, headers ...string) {
		t.Helper()
		assertStatus(t, f.call(t, http.MethodPost, commandsURL+command, token, body, headers...), httpStatus, code, msg)
	}
	post("SET_CHARGING_PROFILE", tokenA, commandBody(t, "start_session.json", nil), http.StatusBadRequest, v221.StatusInvalidParameters, "an unknown command")
	post("START_SESSION", tokenA, strings.NewReader("{"), http.StatusBadRequest, v221.StatusInvalidParameters, "no JSON")
	post("START_SESSION", tokenA, strings.NewReader("[]"), http.StatusBadRequest, v221.StatusInvalidParameters, "no object")
	post("START_SESSION", tokenA, commandBody(t, "start_session.json", map[string]any{"response_url": "https://evil.example.com/42"}),
		http.StatusBadRequest, v221.StatusInvalidParameters, "a response_url of somebody else")
	post("START_SESSION", tokenA, commandBody(t, "start_session.json", map[string]any{"location_id": "LOC-2"}),
		http.StatusNotFound, v221.StatusUnknownLocation, "an unknown location")
	post("START_SESSION", tokenHub, commandBody(t, "start_session.json", nil), http.StatusBadRequest, v221.StatusInvalidParameters, "a hub without a URL", fromHub...)

	conn, err := f.store.GetOcpiConnection(context.Background(), connA)
	require.NoError(t, err)
	conn.DisabledModules = []string{"commands"}
	require.NoError(t, f.store.UpdateOcpiConnection(context.Background(), conn))
	post("START_SESSION", tokenA, commandBody(t, "start_session.json", nil), http.StatusNotFound, v221.StatusClientError, "the module is disabled")
	assert.Empty(t, q.enqueued)
}

// failingCommands is a store that has no sessions to read.
type failingCommands struct{ store.Engine }

func (failingCommands) GetOcpiSession(context.Context, string) (*store.OcpiSessionRecord, error) {
	return nil, errors.New("the database is gone")
}

func TestACommandWithAnErrorOfOurSide(t *testing.T) {
	f, _ := withCommands(t)
	f.server.deps.Commands.Store = failingCommands{f.store}
	rec := f.call(t, http.MethodPost, commandsURL+"STOP_SESSION", tokenA, commandBody(t, "stop_session.json", nil))
	assert.Equal(t, http.StatusInternalServerError, rec.Code)
	assert.NotContains(t, rec.Body.String(), "database")
}
