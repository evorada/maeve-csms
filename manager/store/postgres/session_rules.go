// SPDX-License-Identifier: Apache-2.0

package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/thoughtworks/maeve-csms/manager/store"
)

const sessionRuleEventsPrimaryKey = "session_rule_events_pkey"

// CreateSessionRule stores a rule that store.ValidateSessionRule accepts. What it is given
// is checked before anything is sent, and a rule that exists already makes no statement
// fail, so that a call that is refused leaves a transaction of the caller usable.
func (s *Store) CreateSessionRule(ctx context.Context, rule *store.SessionRule) error {
	if err := store.ValidateSessionRule(rule); err != nil {
		return fmt.Errorf("create session rule: %w", err)
	}
	id, err := newAssetId(rule.Id)
	if err != nil {
		return fmt.Errorf("create session rule: invalid id %q: %w", rule.Id, err)
	}
	orgId, err := pgUUID(rule.OrgId)
	if err != nil {
		return fmt.Errorf("create session rule: invalid org id %q: %w", rule.OrgId, err)
	}

	row, err := s.writeQueries(ctx).CreateSessionRule(ctx, CreateSessionRuleParams{
		ID:       id,
		OrgID:    orgId,
		Scope:    string(rule.Scope),
		ScopeRef: store.CanonicalSessionRuleRef(rule.Scope, rule.ScopeRef),
		Kind:     string(rule.Kind),
		Name:     toPgText(rule.Name),
		Params:   rule.Params,
		Enabled:  rule.Enabled,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		// the insert does nothing when the rule exists (ON CONFLICT DO NOTHING)
		return fmt.Errorf("create session rule: the org has a rule of the kind %s for the scope %s %q, or the id is taken: %w",
			rule.Kind, rule.Scope, rule.ScopeRef, store.ErrAlreadyExists)
	}
	if err != nil {
		return fmt.Errorf("create session rule: %w", err)
	}
	*rule = *sessionRuleFromRow(row)
	return nil
}

func (s *Store) UpdateSessionRule(ctx context.Context, rule *store.SessionRule) error {
	if rule == nil {
		return errors.New("update session rule: no rule")
	}
	what := "update session rule " + rule.Id
	if err := store.ValidateSessionRule(rule); err != nil {
		return fmt.Errorf("%s: %w", what, err)
	}
	id, ok := assetId(rule.Id)
	if !ok {
		return fmt.Errorf("%s: %w", what, store.ErrNotFound)
	}
	orgId, err := pgUUID(rule.OrgId)
	if err != nil {
		return fmt.Errorf("%s: invalid org id %q: %w", what, rule.OrgId, err)
	}

	q := s.writeQueries(ctx)
	row, err := q.UpdateSessionRule(ctx, UpdateSessionRuleParams{
		ID:       id,
		Version:  rule.Version,
		OrgID:    orgId,
		Kind:     string(rule.Kind),
		Scope:    string(rule.Scope),
		ScopeRef: store.CanonicalSessionRuleRef(rule.Scope, rule.ScopeRef),
		Name:     toPgText(rule.Name),
		Params:   rule.Params,
		Enabled:  rule.Enabled,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		current, getErr := q.GetSessionRule(ctx, id)
		switch {
		case errors.Is(getErr, pgx.ErrNoRows):
			return fmt.Errorf("%s: %w", what, store.ErrNotFound)
		case getErr != nil:
			return fmt.Errorf("%s: %w", what, getErr)
		case current.Version != rule.Version:
			return fmt.Errorf("%s: %w", what, store.ErrVersionConflict)
		default:
			return fmt.Errorf("%s: the org, the kind and the scope of a rule cannot be changed: %w", what, store.ErrInvalidState)
		}
	}
	if err != nil {
		return fmt.Errorf("%s: %w", what, err)
	}
	*rule = *sessionRuleFromRow(row)
	return nil
}

func (s *Store) LookupSessionRule(ctx context.Context, ruleId string) (*store.SessionRule, error) {
	id, ok := assetId(ruleId)
	if !ok {
		return nil, nil
	}
	row, err := s.readQueries(ctx).GetSessionRule(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("lookup session rule %s: %w", ruleId, err)
	}
	return sessionRuleFromRow(row), nil
}

func (s *Store) ListSessionRules(ctx context.Context, orgIds []string, filter store.SessionRuleFilter) ([]*store.SessionRule, string, error) {
	afterId, err := store.DecodeCursor(filter.Page.Cursor)
	if err != nil {
		return nil, "", fmt.Errorf("list session rules: %w", err)
	}
	pgAfterId, err := pgUUID(afterId)
	if err != nil {
		return nil, "", fmt.Errorf("list session rules: %w", err)
	}
	orgs, err := orgIdArray(orgIds)
	if err != nil {
		return nil, "", fmt.Errorf("list session rules: %w", err)
	}
	if len(orgs) == 0 {
		return []*store.SessionRule{}, "", nil
	}
	limit := filter.Page.EffectiveLimit()
	// one more row than the page tells whether there is a next page
	rowLimit, err := safeIntToInt32(limit + 1)
	if err != nil {
		return nil, "", fmt.Errorf("list session rules: %w", err)
	}
	params := ListSessionRulesParams{
		OrgIds:   orgs,
		ScopeRef: toPgText(filter.ScopeRef),
		Enabled:  pgBool(filter.Enabled),
		AfterID:  pgAfterId,
		RowLimit: rowLimit,
	}
	if filter.Kind != nil {
		params.Kind = pgtype.Text{String: string(*filter.Kind), Valid: true}
	}
	if filter.Scope != nil {
		params.Scope = pgtype.Text{String: string(*filter.Scope), Valid: true}
	}

	rows, err := s.readQueries(ctx).ListSessionRules(ctx, params)
	if err != nil {
		return nil, "", fmt.Errorf("list session rules: %w", err)
	}

	nextCursor := ""
	if len(rows) > limit {
		rows = rows[:limit]
		nextCursor = store.EncodeCursor(uuidString(rows[limit-1].ID))
	}
	return sessionRulesFromRows(rows), nextCursor, nil
}

// DeleteSessionRule deletes the rule. Its events have no foreign key to it: they stay.
func (s *Store) DeleteSessionRule(ctx context.Context, ruleId string) error {
	id, ok := assetId(ruleId)
	if !ok {
		return nil
	}
	if err := s.writeQueries(ctx).DeleteSessionRule(ctx, id); err != nil {
		return fmt.Errorf("delete session rule %s: %w", ruleId, err)
	}
	return nil
}

func (s *Store) ApplicableSessionRules(ctx context.Context, orgId string, kind store.SessionRuleKind, refs store.SessionRuleRefs) ([]*store.SessionRule, error) {
	org, err := pgUUID(orgId)
	if err != nil {
		return nil, fmt.Errorf("applicable session rules: invalid org id %q: %w", orgId, err)
	}
	// the refs of the rules are kept in their canonical form: an id that is not a UUID is
	// the ref of no rule
	rows, err := s.readQueries(ctx).ApplicableSessionRules(ctx, ApplicableSessionRulesParams{
		OrgID:        org,
		Kind:         string(kind),
		LocationID:   store.CanonicalSessionRuleRef(store.SessionRuleScopeLocation, refs.LocationId),
		TokenGroupID: store.CanonicalSessionRuleRef(store.SessionRuleScopeTokenGroup, refs.TokenGroupId),
		TokenUid:     refs.TokenUid,
	})
	if err != nil {
		return nil, fmt.Errorf("applicable session rules of org %s: %w", orgId, err)
	}
	return sessionRulesFromRows(rows), nil
}

// usagePeriod returns the period of a usage query as the start of a transaction is
// stored: without a time zone, in UTC.
func usagePeriod(from, to time.Time) (pgtype.Timestamp, pgtype.Timestamp) {
	return pgtype.Timestamp{Time: from.UTC(), Valid: true}, pgtype.Timestamp{Time: to.UTC(), Valid: true}
}

func (s *Store) TokenEnergyUsage(ctx context.Context, orgId, tokenUid string, from, to time.Time) (*store.EnergyUsage, error) {
	org, err := pgUUID(orgId)
	if err != nil {
		return nil, fmt.Errorf("energy usage of token %s: invalid org id %q: %w", tokenUid, orgId, err)
	}
	usage := &store.EnergyUsage{TokenUid: tokenUid, From: from, To: to}
	if tokenUid == "" {
		// no token: the transactions without a token are those of nobody
		return usage, nil
	}
	fromTime, toTime := usagePeriod(from, to)
	row, err := s.readQueries(ctx).SumTokenEnergy(ctx, SumTokenEnergyParams{OrgID: org, TokenUid: tokenUid, FromTime: fromTime, ToTime: toTime})
	if err != nil {
		return nil, fmt.Errorf("energy usage of token %s in org %s: %w", tokenUid, orgId, err)
	}
	usage.EnergyWh, usage.Sessions = row.EnergyWh, int(row.Sessions)
	return usage, nil
}

func (s *Store) TokenGroupEnergyUsage(ctx context.Context, orgId, tokenGroupId string, from, to time.Time) (*store.EnergyUsage, error) {
	org, err := pgUUID(orgId)
	if err != nil {
		return nil, fmt.Errorf("energy usage of token group %s: invalid org id %q: %w", tokenGroupId, orgId, err)
	}
	usage := &store.EnergyUsage{TokenGroupId: tokenGroupId, From: from, To: to}
	groupId, ok := assetId(tokenGroupId)
	if !ok {
		// not a UUID: no transaction was recorded under it
		return usage, nil
	}
	usage.TokenGroupId = uuidString(groupId)
	fromTime, toTime := usagePeriod(from, to)
	row, err := s.readQueries(ctx).SumTokenGroupEnergy(ctx, SumTokenGroupEnergyParams{OrgID: org, TokenGroupID: groupId, FromTime: fromTime, ToTime: toTime})
	if err != nil {
		return nil, fmt.Errorf("energy usage of token group %s in org %s: %w", tokenGroupId, orgId, err)
	}
	usage.EnergyWh, usage.Sessions = row.EnergyWh, int(row.Sessions)
	return usage, nil
}

// RecordSessionRuleEvent inserts the event and appends the outbox event together, in a
// transaction of their own or a savepoint inside the transaction of the caller, so the
// outbox event is stored exactly when the event is. The unique index on the rule and the
// dedupe key decides which of two callers records an event: the other one waits for the
// first to commit and then stores nothing.
func (s *Store) RecordSessionRuleEvent(ctx context.Context, evt *store.SessionRuleEvent, outbox *store.OutboxEvent) (bool, error) {
	if err := store.CheckSessionRuleEvent(evt); err != nil {
		return false, fmt.Errorf("record session rule event: %w", err)
	}
	what := fmt.Sprintf("record event %q of session rule %s", evt.DedupeKey, evt.RuleId)
	// CheckSessionRuleEvent has seen that the ids are UUIDs
	id, err := newAssetId(evt.Id)
	if err != nil {
		return false, fmt.Errorf("%s: invalid id %q: %w", what, evt.Id, err)
	}
	orgId, err := pgUUID(evt.OrgId)
	if err != nil {
		return false, fmt.Errorf("%s: invalid org id %q: %w", what, evt.OrgId, err)
	}
	ruleId, err := pgUUID(evt.RuleId)
	if err != nil {
		return false, fmt.Errorf("%s: invalid rule id: %w", what, err)
	}
	commandId, err := optionalUUID(evt.CommandId)
	if err != nil {
		return false, fmt.Errorf("%s: invalid command id %q: %w", what, *evt.CommandId, err)
	}
	details := evt.Details
	if len(details) == 0 {
		details = json.RawMessage(`{}`)
	}

	tx, err := s.begin(ctx)
	if err != nil {
		return false, fmt.Errorf("%s: begin transaction: %w", what, err)
	}
	committed := false
	defer func() {
		// a call that stores no event wrote nothing, so a rollback ends it too
		if !committed {
			rollback(ctx, tx)
		}
	}()

	row, err := New(tx).InsertSessionRuleEvent(ctx, InsertSessionRuleEventParams{
		ID:            id,
		OrgID:         orgId,
		RuleID:        ruleId,
		Kind:          string(evt.Kind),
		Stage:         string(evt.Stage),
		DryRun:        evt.DryRun,
		DedupeKey:     evt.DedupeKey,
		StationKey:    evt.StationKey,
		ConnectorID:   toNullInt32(evt.ConnectorId),
		TransactionID: toPgText(evt.TransactionId),
		TokenUid:      toPgText(evt.TokenUid),
		Details:       details,
		CommandID:     commandId,
		CreatedAt:     toPgTimestamptz(evt.CreatedAt),
	})
	if errors.Is(err, pgx.ErrNoRows) {
		// the rule has an event with the dedupe key (ON CONFLICT DO NOTHING)
		return false, nil
	}
	if isUniqueViolation(err, sessionRuleEventsPrimaryKey) {
		return false, fmt.Errorf("%s: event %s: %w", what, uuidString(id), store.ErrAlreadyExists)
	}
	if err != nil {
		return false, fmt.Errorf("%s: %w", what, err)
	}
	if outbox != nil {
		if err := s.AppendOutboxEvents(withTx(ctx, tx), outbox); err != nil {
			return false, fmt.Errorf("%s: %w", what, err)
		}
	}

	committed = true
	if err := tx.Commit(ctx); err != nil {
		return false, fmt.Errorf("%s: commit: %w", what, err)
	}
	*evt = *sessionRuleEventFromRow(row)
	return true, nil
}

func (s *Store) SetSessionRuleEventCommand(ctx context.Context, eventId, commandId string) error {
	command, err := pgUUID(commandId)
	if err != nil {
		return fmt.Errorf("set command of session rule event %s: invalid command id %q: %w", eventId, commandId, err)
	}
	id, ok := assetId(eventId)
	if !ok {
		return fmt.Errorf("set command of session rule event %s: %w", eventId, store.ErrNotFound)
	}
	updated, err := s.writeQueries(ctx).SetSessionRuleEventCommand(ctx, SetSessionRuleEventCommandParams{
		CommandID: command,
		ID:        id,
	})
	if err != nil {
		return fmt.Errorf("set command of session rule event %s: %w", eventId, err)
	}
	if updated == 0 {
		return fmt.Errorf("set command of session rule event %s: %w", eventId, store.ErrNotFound)
	}
	return nil
}

func (s *Store) ListSessionRuleEvents(ctx context.Context, orgIds []string, filter store.SessionRuleEventFilter) ([]*store.SessionRuleEvent, string, error) {
	afterCreated, afterId, first, err := store.DecodeSessionRuleEventCursor(filter.Page.Cursor)
	if err != nil {
		return nil, "", fmt.Errorf("list session rule events: %w", err)
	}
	orgs, err := orgIdArray(orgIds)
	if err != nil {
		return nil, "", fmt.Errorf("list session rule events: %w", err)
	}
	if len(orgs) == 0 {
		return []*store.SessionRuleEvent{}, "", nil
	}
	limit := filter.Page.EffectiveLimit()
	// one more row than the page tells whether there is a next page
	rowLimit, err := safeIntToInt32(limit + 1)
	if err != nil {
		return nil, "", fmt.Errorf("list session rule events: %w", err)
	}
	params := ListSessionRuleEventsParams{
		OrgIds:       orgs,
		StationKey:   toPgText(filter.StationKey),
		TokenUid:     toPgText(filter.TokenUid),
		FromTime:     toNullTimestamptz(filter.From),
		ToTime:       toNullTimestamptz(filter.To),
		FirstPage:    first,
		AfterCreated: pgtype.Timestamptz{Time: afterCreated, Valid: true},
		RowLimit:     rowLimit,
	}
	if filter.Stage != nil {
		params.Stage = pgtype.Text{String: string(*filter.Stage), Valid: true}
	}
	if filter.RuleId != nil {
		ruleId, ok := assetId(*filter.RuleId)
		if !ok {
			// an id that is not a UUID names no rule
			return []*store.SessionRuleEvent{}, "", nil
		}
		params.RuleID = ruleId
	}
	if !first {
		if params.AfterID, err = pgUUID(afterId); err != nil {
			return nil, "", fmt.Errorf("list session rule events: %w", err)
		}
	}

	rows, err := s.readQueries(ctx).ListSessionRuleEvents(ctx, params)
	if err != nil {
		return nil, "", fmt.Errorf("list session rule events: %w", err)
	}

	nextCursor := ""
	if len(rows) > limit {
		rows = rows[:limit]
		last := rows[limit-1]
		nextCursor = store.EncodeSessionRuleEventCursor(fromPgTimestamptz(last.CreatedAt), uuidString(last.ID))
	}
	events := make([]*store.SessionRuleEvent, len(rows))
	for i, row := range rows {
		events[i] = sessionRuleEventFromRow(row)
	}
	return events, nextCursor, nil
}

func (s *Store) DeleteSessionRuleEventsBefore(ctx context.Context, before time.Time, limit int) (int, error) {
	if limit < 1 {
		return 0, fmt.Errorf("delete session rule events: limit must be positive: %d", limit)
	}
	rowLimit, err := safeIntToInt32(limit)
	if err != nil {
		return 0, fmt.Errorf("delete session rule events: %w", err)
	}
	deleted, err := s.writeQueries(ctx).DeleteSessionRuleEventsBefore(ctx, DeleteSessionRuleEventsBeforeParams{
		Before:   pgtype.Timestamptz{Time: before, Valid: true},
		RowLimit: rowLimit,
	})
	if err != nil {
		return 0, fmt.Errorf("delete session rule events: %w", err)
	}
	return int(deleted), nil
}

func sessionRulesFromRows(rows []SessionRule) []*store.SessionRule {
	rules := make([]*store.SessionRule, len(rows))
	for i, row := range rows {
		rules[i] = sessionRuleFromRow(row)
	}
	return rules
}

func sessionRuleFromRow(row SessionRule) *store.SessionRule {
	return &store.SessionRule{
		Id:        uuidString(row.ID),
		OrgId:     uuidString(row.OrgID),
		Scope:     store.SessionRuleScope(row.Scope),
		ScopeRef:  row.ScopeRef,
		Kind:      store.SessionRuleKind(row.Kind),
		Name:      fromPgText(row.Name),
		Params:    json.RawMessage(row.Params),
		Enabled:   row.Enabled,
		Version:   row.Version,
		CreatedAt: fromPgTimestamptz(row.CreatedAt),
		UpdatedAt: fromPgTimestamptz(row.UpdatedAt),
	}
}

func sessionRuleEventFromRow(row SessionRuleEvent) *store.SessionRuleEvent {
	return &store.SessionRuleEvent{
		Id:            uuidString(row.ID),
		OrgId:         uuidString(row.OrgID),
		RuleId:        uuidString(row.RuleID),
		Kind:          store.SessionRuleKind(row.Kind),
		Stage:         store.SessionRuleStage(row.Stage),
		DryRun:        row.DryRun,
		DedupeKey:     row.DedupeKey,
		StationKey:    row.StationKey,
		ConnectorId:   fromNullInt32(row.ConnectorID),
		TransactionId: fromPgText(row.TransactionID),
		TokenUid:      fromPgText(row.TokenUid),
		Details:       json.RawMessage(row.Details),
		CommandId:     optionalUUIDString(row.CommandID),
		CreatedAt:     fromPgTimestamptz(row.CreatedAt),
	}
}
