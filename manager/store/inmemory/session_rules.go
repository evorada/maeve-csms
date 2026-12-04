// SPDX-License-Identifier: Apache-2.0

package inmemory

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/thoughtworks/maeve-csms/manager/store"
)

// The session rule store keeps the rules of the PostgreSQL tables: an org has one rule of
// a kind for a scope, a rule has one event for a dedupe key, and the events of a rule that
// is deleted stay. The energy that was used is summed over the transactions of the store,
// by the rules of the queries of PostgreSQL.

func copySessionRule(rule *store.SessionRule) *store.SessionRule {
	c := *rule
	c.Name = copyOrNil(rule.Name)
	c.Params = slices.Clone(rule.Params)
	return &c
}

func copySessionRuleEvent(evt *store.SessionRuleEvent) *store.SessionRuleEvent {
	c := *evt
	c.ConnectorId = copyOrNil(evt.ConnectorId)
	c.TransactionId = copyOrNil(evt.TransactionId)
	c.TokenUid = copyOrNil(evt.TokenUid)
	c.Details = slices.Clone(evt.Details)
	c.CommandId = copyOrNil(evt.CommandId)
	return &c
}

// compactDocument returns a copy of a JSON document without the white space between its
// values.
func compactDocument(document json.RawMessage) (json.RawMessage, error) {
	var compact bytes.Buffer
	if err := json.Compact(&compact, document); err != nil {
		return nil, err
	}
	return compact.Bytes(), nil
}

// sessionRuleDedupeKey is the key under which the event of a rule with a dedupe key is
// known: no rule id has a zero byte.
func sessionRuleDedupeKey(ruleId, dedupeKey string) string {
	return ruleId + "\x00" + dedupeKey
}

// sameSessionRuleScope reports whether two rules are of the same org and kind and for the
// same scope: an org has one such rule.
func sameSessionRuleScope(a, b *store.SessionRule) bool {
	return a.OrgId == b.OrgId && a.Kind == b.Kind && a.Scope == b.Scope && a.ScopeRef == b.ScopeRef
}

func (s *Store) CreateSessionRule(_ context.Context, rule *store.SessionRule) error {
	if err := store.ValidateSessionRule(rule); err != nil {
		return fmt.Errorf("create session rule: %w", err)
	}
	id, err := newAssetKey(rule.Id)
	if err != nil {
		return fmt.Errorf("create session rule: invalid id %q: %w", rule.Id, err)
	}
	orgId, err := canonicalOrgId(rule.OrgId)
	if err != nil {
		return fmt.Errorf("create session rule: %w", err)
	}
	params, err := compactDocument(rule.Params)
	if err != nil {
		return fmt.Errorf("create session rule: params: %w", err)
	}

	s.Lock()
	defer s.Unlock()
	stored := &store.SessionRule{
		Id:       id,
		OrgId:    orgId,
		Scope:    rule.Scope,
		ScopeRef: store.CanonicalSessionRuleRef(rule.Scope, rule.ScopeRef),
		Kind:     rule.Kind,
		Name:     copyOrNil(rule.Name),
		Params:   params,
		Enabled:  rule.Enabled,
		Version:  1,
	}
	if _, found := s.sessionRules[id]; found {
		return fmt.Errorf("create session rule %s: %w", id, store.ErrAlreadyExists)
	}
	for _, other := range s.sessionRules {
		if sameSessionRuleScope(other, stored) {
			return fmt.Errorf("create session rule: the org has a rule of the kind %s for the scope %s %q: %w",
				stored.Kind, stored.Scope, stored.ScopeRef, store.ErrAlreadyExists)
		}
	}
	now := tariffTime(s.clock.Now())
	stored.CreatedAt = now
	stored.UpdatedAt = now
	s.sessionRules[id] = stored
	*rule = *copySessionRule(stored)
	return nil
}

func (s *Store) UpdateSessionRule(_ context.Context, rule *store.SessionRule) error {
	if rule == nil {
		return errors.New("update session rule: no rule")
	}
	what := "update session rule " + rule.Id
	if err := store.ValidateSessionRule(rule); err != nil {
		return fmt.Errorf("%s: %w", what, err)
	}
	id, ok := assetKey(rule.Id)
	if !ok {
		return fmt.Errorf("%s: %w", what, store.ErrNotFound)
	}
	orgId, err := canonicalOrgId(rule.OrgId)
	if err != nil {
		return fmt.Errorf("%s: %w", what, err)
	}
	params, err := compactDocument(rule.Params)
	if err != nil {
		return fmt.Errorf("%s: params: %w", what, err)
	}

	s.Lock()
	defer s.Unlock()
	current := s.sessionRules[id]
	if current == nil {
		return fmt.Errorf("%s: %w", what, store.ErrNotFound)
	}
	if current.Version != rule.Version {
		return fmt.Errorf("%s: %w", what, store.ErrVersionConflict)
	}
	given := &store.SessionRule{OrgId: orgId, Kind: rule.Kind, Scope: rule.Scope, ScopeRef: store.CanonicalSessionRuleRef(rule.Scope, rule.ScopeRef)}
	if !sameSessionRuleScope(current, given) {
		return fmt.Errorf("%s: the org, the kind and the scope of a rule cannot be changed: %w", what, store.ErrInvalidState)
	}
	updated := copySessionRule(current)
	updated.Name = copyOrNil(rule.Name)
	updated.Params = params
	updated.Enabled = rule.Enabled
	updated.Version++
	updated.UpdatedAt = tariffTime(s.clock.Now())
	s.sessionRules[id] = updated
	*rule = *copySessionRule(updated)
	return nil
}

func (s *Store) LookupSessionRule(_ context.Context, ruleId string) (*store.SessionRule, error) {
	id, ok := assetKey(ruleId)
	if !ok {
		return nil, nil
	}
	s.Lock()
	defer s.Unlock()
	if rule := s.sessionRules[id]; rule != nil {
		return copySessionRule(rule), nil
	}
	return nil, nil
}

func (s *Store) ListSessionRules(_ context.Context, orgIds []string, filter store.SessionRuleFilter) ([]*store.SessionRule, string, error) {
	afterId, err := store.DecodeCursor(filter.Page.Cursor)
	if err != nil {
		return nil, "", fmt.Errorf("list session rules: %w", err)
	}
	orgs, err := orgIdSet(orgIds)
	if err != nil {
		return nil, "", fmt.Errorf("list session rules: %w", err)
	}

	s.Lock()
	defer s.Unlock()
	var matching []*store.SessionRule
	for _, rule := range s.sessionRules {
		switch {
		case !orgs[rule.OrgId],
			filter.Kind != nil && rule.Kind != *filter.Kind,
			filter.Scope != nil && rule.Scope != *filter.Scope,
			filter.ScopeRef != nil && rule.ScopeRef != *filter.ScopeRef,
			filter.Enabled != nil && rule.Enabled != *filter.Enabled,
			// the canonical text of a UUID sorts like its bytes
			rule.Id <= afterId:
			continue
		}
		matching = append(matching, rule)
	}
	slices.SortFunc(matching, func(a, b *store.SessionRule) int { return strings.Compare(a.Id, b.Id) })

	limit := filter.Page.EffectiveLimit()
	nextCursor := ""
	if len(matching) > limit {
		matching = matching[:limit]
		nextCursor = store.EncodeCursor(matching[limit-1].Id)
	}
	rules := make([]*store.SessionRule, len(matching))
	for i, rule := range matching {
		rules[i] = copySessionRule(rule)
	}
	return rules, nextCursor, nil
}

// DeleteSessionRule deletes the rule; its events stay.
func (s *Store) DeleteSessionRule(_ context.Context, ruleId string) error {
	id, ok := assetKey(ruleId)
	if !ok {
		return nil
	}
	s.Lock()
	defer s.Unlock()
	delete(s.sessionRules, id)
	return nil
}

// sessionRuleScopeRank orders the scopes of the rules from the narrowest to the widest.
func sessionRuleScopeRank(scope store.SessionRuleScope) int {
	switch scope {
	case store.SessionRuleScopeToken:
		return 0
	case store.SessionRuleScopeTokenGroup:
		return 1
	case store.SessionRuleScopeLocation:
		return 2
	default:
		return 3
	}
}

func (s *Store) ApplicableSessionRules(_ context.Context, orgId string, kind store.SessionRuleKind, refs store.SessionRuleRefs) ([]*store.SessionRule, error) {
	org, err := canonicalOrgId(orgId)
	if err != nil {
		return nil, fmt.Errorf("applicable session rules: %w", err)
	}
	// the refs of the rules are kept in their canonical form; an empty ref matches no rule
	scopeRefs := map[store.SessionRuleScope]string{
		store.SessionRuleScopeLocation:   store.CanonicalSessionRuleRef(store.SessionRuleScopeLocation, refs.LocationId),
		store.SessionRuleScopeTokenGroup: store.CanonicalSessionRuleRef(store.SessionRuleScopeTokenGroup, refs.TokenGroupId),
		store.SessionRuleScopeToken:      refs.TokenUid,
	}

	s.Lock()
	defer s.Unlock()
	var matching []*store.SessionRule
	for _, rule := range s.sessionRules {
		if rule.OrgId != org || rule.Kind != kind || !rule.Enabled {
			continue
		}
		if ref := scopeRefs[rule.Scope]; rule.Scope == store.SessionRuleScopeOrg || (ref != "" && rule.ScopeRef == ref) {
			matching = append(matching, rule)
		}
	}
	slices.SortFunc(matching, func(a, b *store.SessionRule) int {
		return cmp.Or(cmp.Compare(sessionRuleScopeRank(a.Scope), sessionRuleScopeRank(b.Scope)), strings.Compare(a.Id, b.Id))
	})
	rules := make([]*store.SessionRule, len(matching))
	for i, rule := range matching {
		rules[i] = copySessionRule(rule)
	}
	return rules, nil
}

// transactionEnergyWh returns the energy of an ended transaction as a usage counts it: its
// stored energy or, without it, its meter stop less its meter start; 0 when its energy is
// not known (no reading, or a meter stop below the meter start). This store keeps no
// meter start and no meter stop for a transaction that was created and ended with meter
// values: for those they are the readings of its first and of its last meter value
// (store.MeterValue.EnergyRegisterWh), which is what PostgreSQL stores as them.
func transactionEnergyWh(transaction *store.Transaction) int64 {
	if transaction.EnergyWh != nil && *transaction.EnergyWh >= 0 {
		return *transaction.EnergyWh
	}
	start, stop := transaction.MeterStartWh, transaction.MeterStopWh
	if meterValues := transaction.MeterValues; len(meterValues) > 0 {
		if start == nil {
			if wh, ok := meterValues[0].EnergyRegisterWh(); ok {
				start = &wh
			}
		}
		if stop == nil {
			if wh, ok := meterValues[len(meterValues)-1].EnergyRegisterWh(); ok {
				stop = &wh
			}
		}
	}
	if start != nil && stop != nil && *stop >= *start {
		return *stop - *start
	}
	return 0
}

// sumEnergy adds up the ended transactions of the org that match and started in the
// period, from from and before to, into usage. The caller holds the lock.
func (s *Store) sumEnergy(usage *store.EnergyUsage, orgId string, matches func(*store.Transaction) bool) {
	// the start of a transaction is kept to the microsecond, as PostgreSQL keeps it
	from, to := tariffTime(usage.From), tariffTime(usage.To)
	for _, transaction := range s.transactions {
		if stationOrgId(transaction.OrgId) != orgId || !matches(transaction) {
			continue
		}
		if _, ended := transactionEnd(transaction); !ended && transaction.EndedSeqNo <= 0 {
			continue
		}
		start, known := transactionStart(transaction)
		if start = tariffTime(start); !known || start.Before(from) || !start.Before(to) {
			continue
		}
		usage.EnergyWh += transactionEnergyWh(transaction)
		usage.Sessions++
	}
}

func (s *Store) TokenEnergyUsage(_ context.Context, orgId, tokenUid string, from, to time.Time) (*store.EnergyUsage, error) {
	org, err := canonicalOrgId(orgId)
	if err != nil {
		return nil, fmt.Errorf("energy usage of token %s: %w", tokenUid, err)
	}
	usage := &store.EnergyUsage{TokenUid: tokenUid, From: from, To: to}
	if tokenUid == "" {
		// no token: the transactions without a token are those of nobody
		return usage, nil
	}

	s.Lock()
	defer s.Unlock()
	s.sumEnergy(usage, org, func(transaction *store.Transaction) bool { return transaction.IdToken == tokenUid })
	return usage, nil
}

func (s *Store) TokenGroupEnergyUsage(_ context.Context, orgId, tokenGroupId string, from, to time.Time) (*store.EnergyUsage, error) {
	org, err := canonicalOrgId(orgId)
	if err != nil {
		return nil, fmt.Errorf("energy usage of token group %s: %w", tokenGroupId, err)
	}
	usage := &store.EnergyUsage{TokenGroupId: tokenGroupId, From: from, To: to}
	groupId, ok := assetKey(tokenGroupId)
	if !ok {
		// not a UUID: no transaction was recorded under it
		return usage, nil
	}
	usage.TokenGroupId = groupId

	s.Lock()
	defer s.Unlock()
	s.sumEnergy(usage, org, func(transaction *store.Transaction) bool {
		return transaction.TokenGroupId != nil && *transaction.TokenGroupId == groupId
	})
	return usage, nil
}

// RecordSessionRuleEvent stores the event and, in the same step, appends the outbox event
// (inside a transaction it is set aside with the other outbox events of the transaction).
func (s *Store) RecordSessionRuleEvent(ctx context.Context, evt *store.SessionRuleEvent, outbox *store.OutboxEvent) (bool, error) {
	if err := store.CheckSessionRuleEvent(evt); err != nil {
		return false, fmt.Errorf("record session rule event: %w", err)
	}
	what := fmt.Sprintf("record event %q of session rule %s", evt.DedupeKey, evt.RuleId)
	// CheckSessionRuleEvent has seen that the ids are UUIDs
	id, err := newAssetKey(evt.Id)
	if err != nil {
		return false, fmt.Errorf("%s: invalid id %q: %w", what, evt.Id, err)
	}
	orgId, err := canonicalOrgId(evt.OrgId)
	if err != nil {
		return false, fmt.Errorf("%s: %w", what, err)
	}
	ruleId, ok := assetKey(evt.RuleId)
	if !ok {
		return false, fmt.Errorf("%s: invalid rule id", what)
	}
	commandId, err := optionalAssetKey(evt.CommandId)
	if err != nil {
		return false, fmt.Errorf("%s: invalid command id %q: %w", what, *evt.CommandId, err)
	}
	details := json.RawMessage(`{}`)
	if len(evt.Details) > 0 {
		if details, err = compactDocument(evt.Details); err != nil {
			return false, fmt.Errorf("%s: details: %w", what, err)
		}
	}

	s.Lock()
	defer s.Unlock()
	dedupeKey := sessionRuleDedupeKey(ruleId, evt.DedupeKey)
	if _, found := s.sessionRuleDedupeKeys[dedupeKey]; found {
		return false, nil
	}
	if _, found := s.sessionRuleEvents[id]; found {
		return false, fmt.Errorf("%s: event %s: %w", what, id, store.ErrAlreadyExists)
	}
	createdAt := evt.CreatedAt
	if createdAt.IsZero() {
		createdAt = s.clock.Now()
	}
	stored := copySessionRuleEvent(evt)
	stored.Id = id
	stored.OrgId = orgId
	stored.RuleId = ruleId
	stored.CommandId = commandId
	stored.Details = details
	stored.CreatedAt = tariffTime(createdAt)
	s.sessionRuleEvents[id] = stored
	s.sessionRuleDedupeKeys[dedupeKey] = id
	if outbox != nil {
		s.appendOutboxEventsLocked(ctx, outbox)
	}
	*evt = *copySessionRuleEvent(stored)
	return true, nil
}

func (s *Store) SetSessionRuleEventCommand(_ context.Context, eventId, commandId string) error {
	command, err := optionalAssetKey(&commandId)
	if err != nil {
		return fmt.Errorf("set command of session rule event %s: invalid command id %q: %w", eventId, commandId, err)
	}
	id, ok := assetKey(eventId)
	if !ok {
		return fmt.Errorf("set command of session rule event %s: %w", eventId, store.ErrNotFound)
	}

	s.Lock()
	defer s.Unlock()
	evt, found := s.sessionRuleEvents[id]
	if !found {
		return fmt.Errorf("set command of session rule event %s: %w", eventId, store.ErrNotFound)
	}
	// the stored event is replaced, not changed: a copy that a reader holds stays as it was
	updated := copySessionRuleEvent(evt)
	updated.CommandId = command
	s.sessionRuleEvents[id] = updated
	return nil
}

// compareSessionRuleEvents orders events as a list has them: the newest first, then by
// id, the last first.
func compareSessionRuleEvents(createdAt time.Time, id string, otherCreatedAt time.Time, otherId string) int {
	return cmp.Or(otherCreatedAt.Compare(createdAt), strings.Compare(otherId, id))
}

func (s *Store) ListSessionRuleEvents(_ context.Context, orgIds []string, filter store.SessionRuleEventFilter) ([]*store.SessionRuleEvent, string, error) {
	afterCreated, afterId, first, err := store.DecodeSessionRuleEventCursor(filter.Page.Cursor)
	if err != nil {
		return nil, "", fmt.Errorf("list session rule events: %w", err)
	}
	orgs, err := orgIdSet(orgIds)
	if err != nil {
		return nil, "", fmt.Errorf("list session rule events: %w", err)
	}
	ruleId := ""
	if filter.RuleId != nil {
		key, ok := assetKey(*filter.RuleId)
		if !ok {
			// an id that is not a UUID names no rule
			return []*store.SessionRuleEvent{}, "", nil
		}
		ruleId = key
	}

	s.Lock()
	defer s.Unlock()
	matching := []*store.SessionRuleEvent{}
	for _, evt := range s.sessionRuleEvents {
		switch {
		case !orgs[evt.OrgId],
			filter.RuleId != nil && evt.RuleId != ruleId,
			filter.StationKey != nil && evt.StationKey != *filter.StationKey,
			filter.TokenUid != nil && (evt.TokenUid == nil || *evt.TokenUid != *filter.TokenUid),
			filter.Stage != nil && evt.Stage != *filter.Stage,
			filter.From != nil && evt.CreatedAt.Before(*filter.From),
			filter.To != nil && !evt.CreatedAt.Before(*filter.To),
			!first && compareSessionRuleEvents(evt.CreatedAt, evt.Id, afterCreated, afterId) <= 0:
			continue
		}
		matching = append(matching, evt)
	}
	slices.SortFunc(matching, func(a, b *store.SessionRuleEvent) int {
		return compareSessionRuleEvents(a.CreatedAt, a.Id, b.CreatedAt, b.Id)
	})

	limit := filter.Page.EffectiveLimit()
	nextCursor := ""
	if len(matching) > limit {
		matching = matching[:limit]
		last := matching[limit-1]
		nextCursor = store.EncodeSessionRuleEventCursor(last.CreatedAt, last.Id)
	}
	events := make([]*store.SessionRuleEvent, len(matching))
	for i, evt := range matching {
		events[i] = copySessionRuleEvent(evt)
	}
	return events, nextCursor, nil
}

func (s *Store) DeleteSessionRuleEventsBefore(_ context.Context, before time.Time, limit int) (int, error) {
	if limit < 1 {
		return 0, fmt.Errorf("delete session rule events: limit must be positive: %d", limit)
	}
	s.Lock()
	defer s.Unlock()

	var old []*store.SessionRuleEvent
	for _, evt := range s.sessionRuleEvents {
		if evt.CreatedAt.Before(before) {
			old = append(old, evt)
		}
	}
	// the oldest first
	slices.SortFunc(old, func(a, b *store.SessionRuleEvent) int {
		return cmp.Or(a.CreatedAt.Compare(b.CreatedAt), strings.Compare(a.Id, b.Id))
	})
	old = old[:min(limit, len(old))]
	for _, evt := range old {
		delete(s.sessionRuleEvents, evt.Id)
		delete(s.sessionRuleDedupeKeys, sessionRuleDedupeKey(evt.RuleId, evt.DedupeKey))
	}
	return len(old), nil
}
