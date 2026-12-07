// SPDX-License-Identifier: Apache-2.0

//go:build integration

package postgres_test

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/store/storetest"
)

func TestSessionRuleStore(t *testing.T) {
	storetest.TestSessionRuleStore(t, emptyTestStore)
}

func TestSessionRuleEvents(t *testing.T) {
	storetest.TestSessionRuleEvents(t, emptyTestStore)
}

func TestSessionRuleEnergyUsage(t *testing.T) {
	storetest.TestSessionRuleEnergyUsage(t, emptyTestStore)
}

func TestTransactionTokenGroup(t *testing.T) {
	storetest.TestTransactionTokenGroup(t, emptyTestStore)
}

const (
	ruleTestGroup = "0193b2c5-0000-7000-8000-000000000031"
	ruleTestRule  = "0193b2c7-0000-7000-8000-000000000071"
)

func ruleTestEnergyRule(scope store.SessionRuleScope, scopeRef string) *store.SessionRule {
	return &store.SessionRule{
		OrgId: testOrgA, Scope: scope, ScopeRef: scopeRef,
		Kind: store.SessionRuleKindEnergyLimit, Params: json.RawMessage(`{"limit_kwh": 10}`), Enabled: true,
	}
}

func ruleTestEvent(ruleId, dedupeKey string) *store.SessionRuleEvent {
	return &store.SessionRuleEvent{
		OrgId: testOrgA, RuleId: ruleId, Kind: store.SessionRuleKindEnergyLimit, Stage: store.SessionRuleStageStop,
		DedupeKey: dedupeKey, StationKey: "k7f2.cs001",
	}
}

func ruleTestOutboxEvent(ruleId string) *store.OutboxEvent {
	return &store.OutboxEvent{
		Id:      uuid.Must(uuid.NewV7()).String(),
		OrgId:   testOrgA,
		Type:    "session.rule_triggered",
		Subject: "urn:cpms:" + testOrgA + ":session-rule/" + ruleId,
		Actor:   "svc:maeve",
		Time:    time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC),
		Data:    json.RawMessage(`{"rule_id":"` + ruleId + `"}`),
	}
}

// countRows counts the rows of a table of the rule store, read outside every transaction.
func countRows(t *testing.T, table string) int {
	t.Helper()
	var count int
	require.NoError(t, testPool.QueryRow(context.Background(), `SELECT count(*) FROM `+table).Scan(&count))
	return count
}

// The tables hold a rule and an event as the store writes them, and the database refuses
// what the store never sends.
func TestSessionRules_StoredShapeAndConstraints(t *testing.T) {
	ctx := context.Background()
	emptyTestStore(t)

	rule := ruleTestEnergyRule(store.SessionRuleScopeTokenGroup, ruleTestGroup)
	rule.Params = json.RawMessage(`{"limit_kwh": 250.5, "budget_mode": "shared"}`)
	require.NoError(t, testStore.CreateSessionRule(ctx, rule))
	var (
		scope, scopeRef, kind string
		limit                 float64
		budgetMode            string
		enabled               bool
		version               int64
	)
	require.NoError(t, testPool.QueryRow(ctx, `
		SELECT scope, scope_ref, kind, (params->>'limit_kwh')::float8, params->>'budget_mode', enabled, version
		FROM session_rules WHERE id = $1 AND org_id = $2`, rule.Id, testOrgA).
		Scan(&scope, &scopeRef, &kind, &limit, &budgetMode, &enabled, &version))
	assert.Equal(t, "token_group", scope)
	assert.Equal(t, ruleTestGroup, scopeRef)
	assert.Equal(t, "energy_limit", kind)
	assert.Equal(t, 250.5, limit, "the params are a JSON object that the database can read")
	assert.Equal(t, "shared", budgetMode)
	assert.True(t, enabled)
	assert.Equal(t, int64(1), version)

	evt := ruleTestEvent(rule.Id, "stop:tx-1:live")
	evt.Details = json.RawMessage(`{"consumed_wh": 10250}`)
	recorded, err := testStore.RecordSessionRuleEvent(ctx, evt, nil)
	require.NoError(t, err)
	require.True(t, recorded)
	var consumed int64
	var stage string
	require.NoError(t, testPool.QueryRow(ctx, `SELECT stage, (details->>'consumed_wh')::bigint FROM session_rule_events WHERE id = $1 AND rule_id = $2`,
		evt.Id, rule.Id).Scan(&stage, &consumed))
	assert.Equal(t, "stop", stage)
	assert.Equal(t, int64(10250), consumed)

	insertRule := func(scope, scopeRef, kind, params string) error {
		_, err := testPool.Exec(ctx, `INSERT INTO session_rules (id, org_id, scope, scope_ref, kind, params) VALUES ($1, $2, $3, $4, $5, $6::jsonb)`,
			uuid.Must(uuid.NewV7()).String(), testOrgB, scope, scopeRef, kind, params)
		return err
	}
	require.NoError(t, insertRule("org", "", "energy_limit", `{"limit_kwh": 10}`), "a row as the store writes it")
	for name, tc := range map[string]struct{ scope, scopeRef, kind, params string }{
		"an unknown scope":              {"evse", "1", "energy_limit", `{"limit_kwh": 10}`},
		"an unknown kind":               {"token", "TAG1", "power_limit", `{"limit_kw": 10}`},
		"the org with a ref":            {"org", "TAG1", "time_limit", `{"max_duration_s": 60}`},
		"a token without a ref":         {"token", "", "energy_limit", `{"limit_kwh": 10}`},
		"an energy limit of a location": {"location", "0193b2c5-0000-7000-8000-000000000011", "energy_limit", `{"limit_kwh": 10}`},
		"a time limit of a token":       {"token", "TAG1", "time_limit", `{"max_duration_s": 60}`},
		"a time limit of a token group": {"token_group", ruleTestGroup, "time_limit", `{"max_duration_s": 60}`},
		"params that are a list":        {"token", "TAG2", "energy_limit", `[]`},
		"params that are null":          {"token", "TAG2", "energy_limit", `null`},
		"a second rule for the scope":   {"org", "", "energy_limit", `{"limit_kwh": 20}`},
	} {
		assert.Error(t, insertRule(tc.scope, tc.scopeRef, tc.kind, tc.params), name)
	}

	insertEvent := func(ruleId, stage, dedupeKey string) error {
		_, err := testPool.Exec(ctx, `INSERT INTO session_rule_events (id, org_id, rule_id, kind, stage, dry_run, dedupe_key, station_key)
			VALUES ($1, $2, $3, 'energy_limit', $4, false, $5, 'k7f2.cs001')`, uuid.Must(uuid.NewV7()).String(), testOrgB, ruleId, stage, dedupeKey)
		return err
	}
	require.NoError(t, insertEvent(ruleTestRule, "warn", "warn:tx-1:live"), "a row as the store writes it, of a rule that does not exist")
	assert.Error(t, insertEvent(ruleTestRule, "notify", "notify:tx-1"), "an unknown stage")
	assert.Error(t, insertEvent(ruleTestRule, "stop", "warn:tx-1:live"), "a second event of the rule for the key")

	// the token group of a transaction does not have to exist
	require.NoError(t, testStore.CreateTransaction(ctx, "k7f2.cs001", "tx-1", "TAG1", "ISO14443", nil, 0, false))
	_, err = testPool.Exec(ctx, `UPDATE transactions SET token_group_id = $1 WHERE id = 'tx-1'`, ruleTestGroup)
	assert.NoError(t, err)
}

// A rule and an event are written in the database transaction of the caller. A call that
// is refused there (the scope has its rule, the event was recorded, the event id is
// taken, what it is given is not valid) leaves the transaction usable; and the event, with
// its outbox event, is rolled back with the transaction.
func TestSessionRules_JoinTheTransaction(t *testing.T) {
	ctx := context.Background()
	emptyTestStore(t)
	existing := ruleTestEnergyRule(store.SessionRuleScopeOrg, "")
	require.NoError(t, testStore.CreateSessionRule(ctx, existing))
	recordedBefore := ruleTestEvent(existing.Id, "stop:tx-0:live")
	recorded, err := testStore.RecordSessionRuleEvent(ctx, recordedBefore, nil)
	require.NoError(t, err)
	require.True(t, recorded)

	var tokenRuleId, eventId, outboxId string
	work := func(ctx context.Context) {
		// what is refused
		require.ErrorIs(t, testStore.CreateSessionRule(ctx, ruleTestEnergyRule(store.SessionRuleScopeOrg, "")), store.ErrAlreadyExists)
		require.Error(t, testStore.CreateSessionRule(ctx, ruleTestEnergyRule(store.SessionRuleScopeLocation, ruleTestGroup)))
		stale := *existing
		stale.Version = 7
		require.ErrorIs(t, testStore.UpdateSessionRule(ctx, &stale), store.ErrVersionConflict)
		moved := *existing
		moved.Scope, moved.ScopeRef = store.SessionRuleScopeToken, "TAG9"
		require.ErrorIs(t, testStore.UpdateSessionRule(ctx, &moved), store.ErrInvalidState)
		missing := *existing
		missing.Id = "0193b2c7-0000-7000-8000-000000000099"
		require.ErrorIs(t, testStore.UpdateSessionRule(ctx, &missing), store.ErrNotFound)

		duplicateOutbox := ruleTestOutboxEvent(existing.Id)
		recorded, err := testStore.RecordSessionRuleEvent(ctx, ruleTestEvent(existing.Id, "stop:tx-0:live"), duplicateOutbox)
		require.NoError(t, err)
		require.False(t, recorded)
		sameId := ruleTestEvent(existing.Id, "stop:tx-9:live")
		sameId.Id = recordedBefore.Id
		recorded, err = testStore.RecordSessionRuleEvent(ctx, sameId, ruleTestOutboxEvent(existing.Id))
		require.ErrorIs(t, err, store.ErrAlreadyExists)
		require.False(t, recorded)
		recorded, err = testStore.RecordSessionRuleEvent(ctx, ruleTestEvent("not-a-uuid", "stop:tx-9:live"), nil)
		require.Error(t, err)
		require.False(t, recorded)

		// what is written
		tokenRule := ruleTestEnergyRule(store.SessionRuleScopeToken, "TAG1")
		require.NoError(t, testStore.CreateSessionRule(ctx, tokenRule), "the transaction is still usable")
		tokenRuleId = tokenRule.Id
		tokenRule.Enabled = false
		require.NoError(t, testStore.UpdateSessionRule(ctx, tokenRule))
		evt := ruleTestEvent(tokenRule.Id, "stop:tx-1:live")
		outbox := ruleTestOutboxEvent(tokenRule.Id)
		recorded, err = testStore.RecordSessionRuleEvent(ctx, evt, outbox)
		require.NoError(t, err)
		require.True(t, recorded)
		eventId, outboxId = evt.Id, outbox.Id

		// the transaction reads what it wrote
		got, err := testStore.LookupSessionRule(ctx, tokenRule.Id)
		require.NoError(t, err)
		require.NotNil(t, got)
		require.Equal(t, int64(2), got.Version)
		rules, err := testStore.ApplicableSessionRules(ctx, testOrgA, store.SessionRuleKindEnergyLimit, store.SessionRuleRefs{TokenUid: "TAG1"})
		require.NoError(t, err)
		require.Len(t, rules, 1, "the rule of the token is switched off")
		events, _, err := testStore.ListSessionRuleEvents(ctx, []string{testOrgA}, store.SessionRuleEventFilter{RuleId: &tokenRule.Id})
		require.NoError(t, err)
		require.Len(t, events, 1)
	}
	outboxCount := func(id string) int {
		var count int
		require.NoError(t, testPool.QueryRow(ctx, `SELECT count(*) FROM outbox_events WHERE id = $1`, id).Scan(&count))
		return count
	}

	err = testStore.RunInTx(ctx, func(ctx context.Context) error {
		work(ctx)
		return errStopTx
	})
	require.ErrorIs(t, err, errStopTx)
	assert.Equal(t, 1, countRows(t, "session_rules"), "rolled back with the transaction")
	assert.Equal(t, 1, countRows(t, "session_rule_events"), "rolled back with the transaction")
	assert.Zero(t, countRows(t, "outbox_events"))
	got, err := testStore.LookupSessionRule(ctx, tokenRuleId)
	require.NoError(t, err)
	assert.Nil(t, got)

	require.NoError(t, testStore.RunInTx(ctx, func(ctx context.Context) error {
		work(ctx)
		return nil
	}))
	assert.Equal(t, 2, countRows(t, "session_rules"))
	assert.Equal(t, 2, countRows(t, "session_rule_events"))
	assert.Equal(t, 1, countRows(t, "outbox_events"), "only the outbox event of the event that was stored")
	assert.Equal(t, 1, outboxCount(outboxId))
	got, err = testStore.LookupSessionRule(ctx, tokenRuleId)
	require.NoError(t, err)
	require.NotNil(t, got)
	assert.False(t, got.Enabled)
	events, _, err := testStore.ListSessionRuleEvents(ctx, []string{testOrgA}, store.SessionRuleEventFilter{RuleId: &tokenRuleId})
	require.NoError(t, err)
	require.Len(t, events, 1)
	assert.Equal(t, eventId, events[0].Id)
	requireNoOpenTransaction(t)

	// outside a transaction of the caller, an outbox event that cannot be stored takes
	// the event with it
	evt := ruleTestEvent(existing.Id, "stop:tx-2:live")
	badOutbox := ruleTestOutboxEvent(existing.Id)
	badOutbox.Id = "not-a-uuid"
	recorded, err = testStore.RecordSessionRuleEvent(ctx, evt, badOutbox)
	require.Error(t, err)
	assert.False(t, recorded)
	assert.Equal(t, 2, countRows(t, "session_rule_events"))
	goodOutbox := ruleTestOutboxEvent(existing.Id)
	recorded, err = testStore.RecordSessionRuleEvent(ctx, evt, goodOutbox)
	require.NoError(t, err)
	assert.True(t, recorded, "the trigger was not recorded, so it can be recorded now")
	requireNoOpenTransaction(t)

	// the event and its outbox event are written by one database transaction: the two rows
	// carry the id of the transaction that inserted them
	var eventTx, outboxTx string
	require.NoError(t, testPool.QueryRow(ctx, `SELECT xmin::text FROM session_rule_events WHERE id = $1`, evt.Id).Scan(&eventTx))
	require.NoError(t, testPool.QueryRow(ctx, `SELECT xmin::text FROM outbox_events WHERE id = $1`, goodOutbox.Id).Scan(&outboxTx))
	assert.Equal(t, eventTx, outboxTx)
	// and so are those that were written inside the transaction of a caller
	require.NoError(t, testPool.QueryRow(ctx, `SELECT xmin::text FROM session_rule_events WHERE id = $1`, eventId).Scan(&eventTx))
	require.NoError(t, testPool.QueryRow(ctx, `SELECT xmin::text FROM outbox_events WHERE id = $1`, outboxId).Scan(&outboxTx))
	assert.Equal(t, eventTx, outboxTx)
}

// Of the callers that record the same trigger of a rule at the same time, one stores the
// event, with its outbox event, and the others are told that it was recorded: this is
// what lets one of several managers act on a trigger.
func TestRecordSessionRuleEvent_Concurrent(t *testing.T) {
	ctx := context.Background()
	const callers = 12

	for round := range 5 {
		emptyTestStore(t)
		recorded := make([]bool, callers)
		errs := make([]error, callers)
		start := make(chan struct{})
		var wg sync.WaitGroup
		for i := range callers {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				evt := ruleTestEvent(ruleTestRule, "stop:tx-1:live")
				evt.TokenUid = ptr(fmt.Sprintf("caller-%d", i))
				work := func(ctx context.Context) error {
					var err error
					recorded[i], err = testStore.RecordSessionRuleEvent(ctx, evt, ruleTestOutboxEvent(ruleTestRule))
					return err
				}
				if i%2 == 0 {
					// half of the callers inside a transaction of their own
					errs[i] = testStore.RunInTx(ctx, work)
				} else {
					errs[i] = work(ctx)
				}
			}()
		}
		close(start)
		wg.Wait()

		winners := 0
		for i := range callers {
			require.NoError(t, errs[i], "round %d, caller %d", round, i)
			if recorded[i] {
				winners++
			}
		}
		assert.Equal(t, 1, winners, "round %d", round)
		assert.Equal(t, 1, countRows(t, "session_rule_events"), "round %d", round)
		assert.Equal(t, 1, countRows(t, "outbox_events"), "round %d", round)
	}
	requireNoOpenTransaction(t)
}

// Of the callers that create the rule of a scope at the same time one wins, and of the
// callers that update a rule from the same version one wins.
func TestSessionRules_ConcurrentWrites(t *testing.T) {
	ctx := context.Background()
	emptyTestStore(t)
	const callers = 8

	created := make([]*store.SessionRule, callers)
	errs := make([]error, callers)
	var wg sync.WaitGroup
	for i := range callers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			created[i] = ruleTestEnergyRule(store.SessionRuleScopeToken, "TAG1")
			created[i].Name = ptr(fmt.Sprintf("caller %d", i))
			errs[i] = testStore.CreateSessionRule(ctx, created[i])
		}()
	}
	wg.Wait()
	winner := -1
	for i, err := range errs {
		if err == nil {
			require.Equal(t, -1, winner, "two callers created the rule")
			winner = i
			continue
		}
		assert.ErrorIs(t, err, store.ErrAlreadyExists)
	}
	require.NotEqual(t, -1, winner, "no caller created the rule")
	rule := created[winner]
	require.Equal(t, 1, countRows(t, "session_rules"))

	updates := make([]store.SessionRule, callers)
	for i := range callers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			updates[i] = *rule
			updates[i].Name = ptr(fmt.Sprintf("update %d", i))
			errs[i] = testStore.UpdateSessionRule(ctx, &updates[i])
		}()
	}
	wg.Wait()
	winner = -1
	for i, err := range errs {
		if err == nil {
			require.Equal(t, -1, winner, "two callers updated the rule")
			winner = i
			continue
		}
		assert.ErrorIs(t, err, store.ErrVersionConflict)
	}
	require.NotEqual(t, -1, winner, "no caller updated the rule")
	got, err := testStore.LookupSessionRule(ctx, rule.Id)
	require.NoError(t, err)
	require.NotNil(t, got)
	assert.Equal(t, int64(2), got.Version)
	assert.Equal(t, updates[winner].Name, got.Name)
}

// Migration 000053 adds the two tables of the rule store, the token group of a
// transaction and the two indexes of the usage queries, and leaves the transactions, the
// tokens and the token groups as they are. Down takes all of it away again.
func TestMigration_CreateSessionRules(t *testing.T) {
	ctx := context.Background()

	const (
		versionBefore = 52
		versionAfter  = 53
		orgId         = "0193b2c4-0000-7000-8000-0000000000a1"
		groupId       = "0193b2c5-0000-7000-8000-000000000031"
		ruleId        = "0193b2c7-0000-7000-8000-000000000071"
		eventId       = "0193b2c8-0000-7000-8000-000000000081"
	)

	migrationConnString, pool := migrationTestDatabase(t, "maeve_migration_000053")

	exec := func(statement string, args ...any) {
		t.Helper()
		_, err := pool.Exec(ctx, statement, args...)
		require.NoError(t, err, statement)
	}
	lines := func(query string) []string {
		t.Helper()
		rows, err := pool.Query(ctx, query)
		require.NoError(t, err)
		defer rows.Close()
		got := []string{}
		for rows.Next() {
			var line string
			require.NoError(t, rows.Scan(&line))
			got = append(got, line)
		}
		require.NoError(t, rows.Err())
		return got
	}
	added := func() []string {
		t.Helper()
		return lines(`
			SELECT name FROM (
				SELECT 'table ' || table_name FROM information_schema.tables
				  WHERE table_schema = 'public' AND table_name IN ('session_rules', 'session_rule_events')
				UNION ALL SELECT 'column ' || table_name || '.' || column_name FROM information_schema.columns
				  WHERE table_name = 'transactions' AND column_name = 'token_group_id'
				UNION ALL SELECT 'index ' || indexname FROM pg_indexes
				  WHERE indexname LIKE 'idx_session_rule%' OR indexname LIKE 'session_rule%'
				     OR indexname IN ('idx_transactions_org_token_start', 'idx_transactions_org_token_group_start')
			) objects(name)
			ORDER BY name COLLATE "C"`)
	}
	wantAdded := []string{
		"column transactions.token_group_id",
		"index idx_session_rule_events_created",
		"index idx_session_rule_events_org_created",
		"index idx_session_rules_org",
		"index idx_transactions_org_token_group_start",
		"index idx_transactions_org_token_start",
		"index session_rule_events_dedupe_unique",
		"index session_rule_events_pkey",
		"index session_rules_pkey",
		"index session_rules_scope_unique",
		"table session_rule_events",
		"table session_rules",
	}
	// what the migration must leave as it is: the transactions, the token and its group
	kept := func() []string {
		t.Helper()
		return lines(`
			SELECT line FROM (
				SELECT 'transaction ' || t.id || ' ' || t.token_uid || ' ' || COALESCE(t.energy_wh::text, '-') || ' ' ||
				       COALESCE(t.stop_timestamp::text, 'running') || ' ' || COALESCE(t.id_token_group, '-') AS line
				FROM transactions t
				UNION ALL SELECT 'token ' || k.uid || ' ' || COALESCE(k.token_group_id::text, '-') FROM tokens k
				UNION ALL SELECT 'group ' || g.name || ' ' || g.version::text FROM token_groups g
			) lines
			ORDER BY line COLLATE "C"`)
	}
	usage := func() string {
		t.Helper()
		var energy, sessions int64
		require.NoError(t, pool.QueryRow(ctx, `
			SELECT COALESCE(SUM(COALESCE(energy_wh, meter_stop - meter_start)), 0)::bigint, COUNT(*)
			FROM transactions WHERE org_id = $1 AND token_group_id = $2 AND stop_timestamp IS NOT NULL`, orgId, groupId).Scan(&energy, &sessions))
		return fmt.Sprintf("%d Wh in %d sessions", energy, sessions)
	}

	// 1. before the migration: an ended and a running transaction of a token in a group
	migrateTo(t, migrationConnString, versionBefore)
	assert.Empty(t, added())
	exec(`INSERT INTO charge_stations (charge_station_id, security_profile, org_id) VALUES ('k7f2.cs001', 1, $1)`, orgId)
	exec(`INSERT INTO token_groups (id, org_id, name) VALUES ($1, $2, 'Staff')`, groupId, orgId)
	exec(`INSERT INTO tokens (org_id, country_code, party_id, type, uid, contract_id, issuer, valid, cache_mode, last_updated, token_group_id)
	      VALUES ($1, 'GB', 'TWK', 'RFID', 'TAG1', 'GBTWK012345678V', 'Issuer', true, 'ALWAYS', NOW(), $2)`, orgId, groupId)
	exec(`INSERT INTO transactions (id, charge_station_id, token_uid, token_type, meter_start, meter_stop, energy_wh, start_timestamp, stop_timestamp,
	                                org_id, id_token_group)
	      VALUES ('tx-ended', 'k7f2.cs001', 'TAG1', 'ISO14443', 100000, 111000, 11000, '2026-11-28 09:00:00', '2026-11-28 11:30:00', $1, 'PARENT1'),
	             ('tx-running', 'k7f2.cs001', 'TAG1', 'ISO14443', 111000, NULL, NULL, '2026-11-28 12:00:00', NULL, $1, NULL)`, orgId)
	wantKept := []string{
		"group Staff 1",
		"token TAG1 " + groupId,
		"transaction tx-ended TAG1 11000 2026-11-28 11:30:00 PARENT1",
		"transaction tx-running TAG1 - running -",
	}
	require.Equal(t, wantKept, kept())

	// 2. up: the tables are there and empty, and no transaction has a token group: the
	// group of a transaction is recorded when it starts, not worked out afterwards
	migrateTo(t, migrationConnString, versionAfter)
	assert.Equal(t, wantAdded, added())
	assert.Equal(t, wantKept, kept())
	assert.Equal(t, "0 Wh in 0 sessions", usage())
	assert.Equal(t, []string{"0"}, lines(`SELECT count(*)::text FROM transactions WHERE token_group_id IS NOT NULL`))

	// 3. a rule, an event, and transactions with their token group
	exec(`INSERT INTO session_rules (id, org_id, scope, scope_ref, kind, name, params)
	      VALUES ($1, $2, 'token_group', $3, 'energy_limit', 'Staff budget', '{"limit_kwh": 250, "budget_mode": "shared"}')`, ruleId, orgId, groupId)
	exec(`INSERT INTO session_rule_events (id, org_id, rule_id, kind, stage, dry_run, dedupe_key, station_key, transaction_id, token_uid, details)
	      VALUES ($1, $2, $3, 'energy_limit', 'stop', false, 'stop:tx-running:live', 'k7f2.cs001', 'tx-running', 'TAG1', '{"consumed_wh": 250100}')`,
		eventId, orgId, ruleId)
	exec(`UPDATE transactions SET token_group_id = $1 WHERE id = 'tx-ended'`, groupId)
	exec(`INSERT INTO transactions (id, charge_station_id, token_uid, token_type, meter_start, meter_stop, start_timestamp, stop_timestamp, org_id, token_group_id)
	      VALUES ('tx-new', 'k7f2.cs001', 'TAG1', 'ISO14443', 111000, 114000, '2026-12-03 09:00:00', '2026-12-03 10:00:00', $1, $2)`, orgId, groupId)
	assert.Equal(t, "14000 Wh in 2 sessions", usage())
	assert.Equal(t, []string{"Staff budget 1 true"}, lines(`SELECT name || ' ' || version::text || ' ' || enabled::text FROM session_rules`),
		"a new rule is enabled and has version 1")
	wantKept = []string{
		"group Staff 1",
		"token TAG1 " + groupId,
		"transaction tx-ended TAG1 11000 2026-11-28 11:30:00 PARENT1",
		"transaction tx-new TAG1 - 2026-12-03 10:00:00 -",
		"transaction tx-running TAG1 - running -",
	}
	require.Equal(t, wantKept, kept())

	// 4. down, with the rule, the event and the token groups of the transactions there:
	// they go, and the transactions, the token and its group stay
	migrateTo(t, migrationConnString, versionBefore)
	assert.Empty(t, added())
	assert.Equal(t, wantKept, kept())

	// 5. up again: empty tables, and no transaction has a token group
	migrateTo(t, migrationConnString, versionAfter)
	assert.Equal(t, wantAdded, added())
	assert.Equal(t, wantKept, kept())
	assert.Equal(t, "0 Wh in 0 sessions", usage())
	assert.Equal(t, []string{"0"}, lines(`SELECT (SELECT count(*) FROM session_rules)::text`))
	assert.Equal(t, []string{"0"}, lines(`SELECT (SELECT count(*) FROM session_rule_events)::text`))

	// 6. up when everything is there already (a migration that is applied by hand): what
	// is stored stays
	exec(`INSERT INTO session_rules (id, org_id, scope, kind, params) VALUES ($1, $2, 'org', 'time_limit', '{"max_duration_s": 7200}')`, ruleId, orgId)
	exec(`UPDATE transactions SET token_group_id = $1 WHERE id = 'tx-new'`, groupId)
	up, err := os.ReadFile("migrations/000053_create_session_rules.up.sql")
	require.NoError(t, err)
	exec(string(up))
	assert.Equal(t, wantAdded, added())
	assert.Equal(t, wantKept, kept())
	assert.Equal(t, "3000 Wh in 1 sessions", usage())
	assert.Equal(t, []string{"1"}, lines(`SELECT count(*)::text FROM session_rules`))
}
