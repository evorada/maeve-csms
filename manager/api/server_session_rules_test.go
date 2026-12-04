// SPDX-License-Identifier: Apache-2.0

package api_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thoughtworks/maeve-csms/manager/api"
	"github.com/thoughtworks/maeve-csms/manager/sessionrules"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/tenancy"
)

// ruledToken is a token of A that has used up the energy of its rule.
const ruledToken = "RULED001"

// newSessionRulesFixture is the fixture of the command API with an evaluator of the
// session rules (nil: none) behind the remote start. A has the token ruledToken, whose
// rule gives it 10 kWh in a month, all of which it has used.
func newSessionRulesFixture(t *testing.T, evaluator func(f *commandsFixture) *sessionrules.Evaluator) *commandsFixture {
	t.Helper()
	ctx := context.Background()
	f := newWrappersFixture(t)
	require.NoError(t, f.engine.SetToken(ctx, &store.Token{
		OrgId: orgA, CountryCode: "BE", PartyId: "AAA", Type: "RFID", Uid: ruledToken, ContractId: "BEAAAC" + ruledToken,
		Issuer: "Issuer", Valid: true, CacheMode: store.CacheModeAllowed,
	}))
	require.NoError(t, f.engine.CreateSessionRule(ctx, &store.SessionRule{
		OrgId: orgA, Scope: store.SessionRuleScopeToken, ScopeRef: ruledToken, Kind: store.SessionRuleKindEnergyLimit,
		Params: json.RawMessage(`{"limit_kwh": 10}`), Enabled: true,
	}))
	startedAt := f.clock.Now()
	energy := int64(10_000)
	require.NoError(t, f.engine.CreateTransaction(ctx, stationOfA, "earlier", ruledToken, "ISO14443", nil, 0, false))
	require.NoError(t, f.engine.UpdateTransactionDetails(ctx, stationOfA, "earlier", &store.TransactionDetails{StartedAt: &startedAt, EnergyWh: &energy}))
	require.NoError(t, f.engine.EndTransaction(ctx, stationOfA, "earlier", ruledToken, "ISO14443", nil, 1))

	srv, err := api.NewServer(f.engine, f.clock, nil, f.service.Events, api.WithScoper(f.scoper), api.WithCommands(f.service),
		api.WithSessionRules(evaluator(f)))
	require.NoError(t, err)
	f.router = routerOf(t, srv, f.scoper, func(r *http.Request) *tenancy.Principal {
		p, _ := tenancy.FromContext(r.Context())
		return p
	})
	return f
}

func evaluatorOf(f *commandsFixture) *sessionrules.Evaluator {
	return &sessionrules.Evaluator{
		Rules: f.engine, Groups: f.engine, Tokens: f.engine, Tx: f.engine, Events: f.service.Events, Commands: f.service,
		Clock: f.clock, Config: sessionrules.Config{Enabled: true, StopCommandTTL: time.Hour},
	}
}

func remoteStartBody(idTag string) string {
	return `{"idTag":"` + idTag + `","connectorId":1}`
}

func TestRemoteStartOfATokenOverItsEnergyLimitIsRefused(t *testing.T) {
	for _, station := range []string{stationOfA, stationOfA201} {
		t.Run(station, func(t *testing.T) {
			f := newSessionRulesFixture(t, evaluatorOf)

			rr := f.call(commandCaller(), http.MethodPost, "/cs/"+station+"/start-transaction", remoteStartBody(ruledToken))
			require.Equal(t, http.StatusConflict, rr.Code, rr.Body.String())
			var answer api.ErrResponse
			require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &answer))
			assert.Equal(t, "session_rule_blocked: energy limit reached (10000 of 10000 Wh in the period from "+
				"2026-01-01T00:00:00Z to 2026-02-01T00:00:00Z)", answer.ErrorText)

			assert.Zero(t, f.storedCommands(t), "nothing is queued")
			assert.Empty(t, f.sentCalls(), "nothing reaches the station")
			remoteStart, err := f.engine.GetRemoteStartTransactionRequest(context.Background(), station)
			require.NoError(t, err)
			assert.Nil(t, remoteStart)

			recorded, _, err := f.engine.ListSessionRuleEvents(context.Background(), []string{orgA},
				store.SessionRuleEventFilter{Page: store.PageRequest{Limit: 10}})
			require.NoError(t, err)
			require.Len(t, recorded, 1)
			assert.Equal(t, store.SessionRuleStageReject, recorded[0].Stage)
			assert.Equal(t, station, recorded[0].StationKey)
			var details map[string]any
			require.NoError(t, json.Unmarshal(recorded[0].Details, &details))
			assert.Equal(t, "remote_start", details["stage"])
		})
	}
}

func TestRemoteStartOfATokenWithinItsLimitsIsQueued(t *testing.T) {
	f := newSessionRulesFixture(t, evaluatorOf)

	// a token without a rule, and one that the org does not have (left to the station)
	for _, idTag := range []string{"DEADBEEF", "UNKNOWN1"} {
		rr := f.call(commandCaller(), http.MethodPost, "/cs/"+stationOfA+"/start-transaction", remoteStartBody(idTag))
		require.Equal(t, http.StatusAccepted, rr.Code, rr.Body.String())
	}
	assert.Equal(t, 2, f.storedCommands(t))
}

func TestRemoteStartWithoutSessionRules(t *testing.T) {
	f := newSessionRulesFixture(t, func(*commandsFixture) *sessionrules.Evaluator { return nil })

	rr := f.call(commandCaller(), http.MethodPost, "/cs/"+stationOfA+"/start-transaction", remoteStartBody(ruledToken))
	require.Equal(t, http.StatusAccepted, rr.Code, rr.Body.String())
	assert.Equal(t, 1, f.storedCommands(t))
}

// failingTokens is a token store that is down.
type failingTokens struct{}

func (failingTokens) LookupTokenForOrg(context.Context, string, string) (*store.Token, error) {
	return nil, errors.New("the token store is down")
}

func TestRemoteStartWhenTheSessionRulesCannotBeEvaluated(t *testing.T) {
	t.Run("fails open", func(t *testing.T) {
		f := newSessionRulesFixture(t, func(f *commandsFixture) *sessionrules.Evaluator {
			e := evaluatorOf(f)
			e.Tokens = failingTokens{}
			return e
		})
		rr := f.call(commandCaller(), http.MethodPost, "/cs/"+stationOfA+"/start-transaction", remoteStartBody(ruledToken))
		require.Equal(t, http.StatusAccepted, rr.Code, rr.Body.String())
	})

	t.Run("fails closed", func(t *testing.T) {
		f := newSessionRulesFixture(t, func(f *commandsFixture) *sessionrules.Evaluator {
			e := evaluatorOf(f)
			e.Tokens = failingTokens{}
			e.Config.FailClosed = true
			return e
		})
		rr := f.call(commandCaller(), http.MethodPost, "/cs/"+stationOfA+"/start-transaction", remoteStartBody("DEADBEEF"))
		require.Equal(t, http.StatusConflict, rr.Code, rr.Body.String())
		var answer api.ErrResponse
		require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &answer))
		assert.Equal(t, "session_rule_blocked: the session rules could not be evaluated", answer.ErrorText)
		assert.Zero(t, f.storedCommands(t))
	})
}
