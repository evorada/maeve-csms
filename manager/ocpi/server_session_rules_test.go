// SPDX-License-Identifier: Apache-2.0

package ocpi_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/utils/clock"

	"github.com/thoughtworks/maeve-csms/manager/commands"
	"github.com/thoughtworks/maeve-csms/manager/events"
	"github.com/thoughtworks/maeve-csms/manager/ocpi"
	"github.com/thoughtworks/maeve-csms/manager/sessionrules"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/store/inmemory"
	"github.com/thoughtworks/maeve-csms/manager/tenancy"
)

// withSessionRules gives the server an evaluator of the session rules on its store, and
// stores in the org of startSessionStation the token DEADBEEF with a rule of 10 kWh a
// month, whose energy it has used (usedWh) this month.
func withSessionRules(t *testing.T, usedWh int64) func(*inmemory.Store, *commands.Service, clock.PassiveClock) ocpi.ServerOption {
	return func(mem *inmemory.Store, service *commands.Service, clk clock.PassiveClock) ocpi.ServerOption {
		ctx := context.Background()
		require.NoError(t, mem.SetToken(ctx, &store.Token{
			OrgId: stationOrg, CountryCode: "GB", PartyId: "TWK", Type: "APP_USER", Uid: "DEADBEEF",
			ContractId: "GBTWKTWTW000018", Issuer: "Thoughtworks", Valid: true, CacheMode: store.CacheModeNever,
		}))
		require.NoError(t, mem.CreateSessionRule(ctx, &store.SessionRule{
			OrgId: stationOrg, Scope: store.SessionRuleScopeToken, ScopeRef: "DEADBEEF", Kind: store.SessionRuleKindEnergyLimit,
			Params: json.RawMessage(`{"limit_kwh": 10}`), Enabled: true,
		}))
		startedAt := clk.Now()
		require.NoError(t, mem.CreateTransaction(ctx, startSessionStation, "earlier", "DEADBEEF", "ISO14443", nil, 0, false))
		require.NoError(t, mem.UpdateTransactionDetails(ctx, startSessionStation, "earlier",
			&store.TransactionDetails{StartedAt: &startedAt, EnergyWh: &usedWh}))
		require.NoError(t, mem.EndTransaction(ctx, startSessionStation, "earlier", "DEADBEEF", "ISO14443", nil, 1))

		evaluator := &sessionrules.Evaluator{
			Rules: mem, Groups: mem, Tokens: mem, Tx: mem, Events: events.NopEmitter{}, Commands: service, Clock: clk,
			Config: sessionrules.Config{Enabled: true, StopCommandTTL: time.Hour},
		}
		return ocpi.WithSessionRules(evaluator, &tenancy.Resolver{Stations: mem, DefaultOrgId: store.LegacyOrgId})
	}
}

// startSession posts the START_SESSION of postStartSession and returns its answer.
func startSession(t *testing.T, handler http.Handler) ocpi.CommandResponse {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/ocpi/receiver/2.2/commands/START_SESSION", strings.NewReader(`{
		"response_url": "https://example.com/ocpi/receiver/2.2/commands/START_SESSION/12345",
		"evse_uid": "BEBECE041503001", "connector_id": "2", "location_id": "loc001",
		"token": {"type": "APP_USER", "uid": "DEADBEEF", "whitelist": "NEVER", "country_code": "GB", "party_id": "TWK",
			"contract_id": "GBTWKTWTW000018", "issuer": "Thoughtworks", "valid": true}
	}`))
	for header, value := range map[string]string{
		"Authorization": "Token 123", "Content-Type": "application/json", "X-Request-ID": "123", "X-Correlation-ID": "123",
		"OCPI-from-country-code": "GB", "OCPI-from-party-id": "TWK", "OCPI-to-country-code": "GB", "OCPI-to-party-id": "TWK",
	} {
		req.Header.Set(header, value)
	}
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)
	require.Equal(t, http.StatusOK, w.Code)
	b, err := io.ReadAll(w.Result().Body)
	require.NoError(t, err)
	var answer ocpi.OcpiResponseCommandResponse
	require.NoError(t, json.Unmarshal(b, &answer), string(b))
	require.NotNil(t, answer.Data)
	return *answer.Data
}

func TestPostStartSessionOfATokenOverItsEnergyLimitIsRejected(t *testing.T) {
	handler, engine, queued, direct := setupHandlerWithCommands(t, connectedStations{startSessionStation: true}, withSessionRules(t, 10_000))
	require.NoError(t, engine.SetChargeStationRuntimeDetails(context.Background(), startSessionStation,
		&store.ChargeStationRuntimeDetails{OcppVersion: "1.6"}))

	answer := startSession(t, handler)
	assert.Equal(t, ocpi.CommandResponseResultREJECTED, answer.Result)
	assert.Nil(t, answer.Message, "as any other rejected start")

	assert.Empty(t, commandsOf(t, engine, startSessionStation), "nothing is queued")
	assert.Empty(t, queued.sent())
	assert.Empty(t, direct.sent())
	recorded, _, err := engine.ListSessionRuleEvents(context.Background(), []string{stationOrg},
		store.SessionRuleEventFilter{Page: store.PageRequest{Limit: 10}})
	require.NoError(t, err)
	require.Len(t, recorded, 1)
	assert.Equal(t, store.SessionRuleStageReject, recorded[0].Stage)
}

func TestPostStartSessionOfATokenWithinItsEnergyLimitIsQueued(t *testing.T) {
	handler, engine, _, _ := setupHandlerWithCommands(t, connectedStations{startSessionStation: true}, withSessionRules(t, 9_000))
	require.NoError(t, engine.SetChargeStationRuntimeDetails(context.Background(), startSessionStation,
		&store.ChargeStationRuntimeDetails{OcppVersion: "1.6"}))

	answer := startSession(t, handler)
	assert.Equal(t, ocpi.CommandResponseResultACCEPTED, answer.Result)
	assert.Nil(t, answer.Message)
	assert.Len(t, commandsOf(t, engine, startSessionStation), 1)
}

func TestPostStartSessionWithoutSessionRules(t *testing.T) {
	nilRules := func(*inmemory.Store, *commands.Service, clock.PassiveClock) ocpi.ServerOption {
		return ocpi.WithSessionRules(nil, nil)
	}
	handler, engine, _, _ := setupHandlerWithCommands(t, connectedStations{startSessionStation: true}, nilRules)
	require.NoError(t, engine.SetChargeStationRuntimeDetails(context.Background(), startSessionStation,
		&store.ChargeStationRuntimeDetails{OcppVersion: "1.6"}))

	assert.Equal(t, ocpi.CommandResponseResultACCEPTED, startSession(t, handler).Result)
}
