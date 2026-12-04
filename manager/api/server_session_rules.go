// SPDX-License-Identifier: Apache-2.0

package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/render"
	openapi_types "github.com/oapi-codegen/runtime/types"

	"github.com/thoughtworks/maeve-csms/manager/assets"
	"github.com/thoughtworks/maeve-csms/manager/sessionrules"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/tenancy"
)

// The errors of a session rule that the API refuses, besides those of
// store.ValidateSessionRule.
const (
	// errorTimeLimitStartsInDryRun refuses a new time limit that would stop sessions: a
	// time limit is created in dry run, and a change of the rule makes it stop sessions.
	errorTimeLimitStartsInDryRun = "time_limit_starts_in_dry_run"
	// errorUnknownScopeRef refuses a rule for a location, a token group or a token that
	// the org of the rule does not have.
	errorUnknownScopeRef = "unknown_scope_ref"
)

// errSessionRulesNotAvailable answers a session rule operation of a manager whose storage
// engine does not keep session rules.
var errSessionRulesNotAvailable = &ErrResponse{
	HTTPStatusCode: http.StatusNotImplemented,
	StatusText:     http.StatusText(http.StatusNotImplemented),
	ErrorText:      "the storage engine of the manager does not keep session rules",
}

// renderSessionRuleError answers a session rule operation that failed with err.
func renderSessionRuleError(w http.ResponseWriter, r *http.Request, err error) {
	var invalid *store.SessionRuleError
	switch {
	case errors.Is(err, store.ErrNotImplemented):
		_ = render.Render(w, r, errSessionRulesNotAvailable)
	case errors.As(err, &invalid):
		_ = render.Render(w, r, newValidationFailed(assets.ValidationErrors{{Field: invalid.Field, Reason: invalid.Reason}}))
	case errors.Is(err, store.ErrInvalidCursor):
		_ = render.Render(w, r, ErrInvalidRequest(errors.New("cursor is not the nextCursor of a page")))
	default:
		renderAssetError(w, r, "session rule", err)
	}
}

// lookupSessionRule returns the session rule when it exists and the caller may reach its
// org, and otherwise the answer (404) as the error.
func (s *Server) lookupSessionRule(ctx context.Context, p *tenancy.Principal, ruleId string) (*store.SessionRule, error) {
	rule, err := s.store.LookupSessionRule(ctx, ruleId)
	if err != nil {
		return nil, fmt.Errorf("look up session rule %s: %w", ruleId, err)
	}
	if rule == nil {
		return nil, answerWith(ErrNotFound)
	}
	if err := s.visible(ctx, p, rule.OrgId); err != nil {
		return nil, err
	}
	return rule, nil
}

// storeSessionRule is the session rule of a request body, without its org and what the
// store sets.
func storeSessionRule(scope SessionRuleScope, scopeRef *string, kind SessionRuleKind, name *string, enabled *bool, params SessionRuleParams) *store.SessionRule {
	rule := &store.SessionRule{
		Scope:   store.SessionRuleScope(scope),
		Kind:    store.SessionRuleKind(kind),
		Name:    name,
		Params:  json.RawMessage(params),
		Enabled: true,
	}
	if scopeRef != nil {
		rule.ScopeRef = store.CanonicalSessionRuleRef(rule.Scope, *scopeRef)
	}
	if enabled != nil {
		rule.Enabled = *enabled
	}
	return rule
}

// withDefaults returns the params of a rule that store.ValidateSessionRule accepted, with
// the defaults that the API writes when the params leave them out (or have them as null):
// budget_mode per_token for an energy limit, dry_run true for a time limit. The rule
// means the same with them; they are written so that whoever reads the rule sees them.
func withDefaults(kind store.SessionRuleKind, params json.RawMessage) (json.RawMessage, error) {
	var key, value string
	switch kind {
	case store.SessionRuleKindEnergyLimit:
		key, value = "budget_mode", `"`+store.BudgetModePerToken+`"`
	case store.SessionRuleKindTimeLimit:
		key, value = "dry_run", "true"
	default:
		return params, nil
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(params, &fields); err != nil {
		return nil, fmt.Errorf("read the params of a session rule: %w", err)
	}
	if set, ok := fields[key]; ok && !bytes.Equal(bytes.TrimSpace(set), []byte("null")) {
		return params, nil
	}
	fields[key] = json.RawMessage(value)
	return json.Marshal(fields)
}

// checkSessionRule checks the rule as store.ValidateSessionRule does and writes the
// defaults into its params. A new rule must also name a location, a token group or a
// token of its org, and a new time limit must be in dry run. The fields that break a rule
// are returned as a *store.SessionRuleError or assets.ValidationErrors.
func (s *Server) checkSessionRule(ctx context.Context, rule *store.SessionRule, created bool) error {
	if err := store.ValidateSessionRule(rule); err != nil {
		return err
	}
	params, err := withDefaults(rule.Kind, rule.Params)
	if err != nil {
		return err
	}
	rule.Params = params
	if !created {
		return nil
	}

	var invalid []assets.ValidationError
	if rule.Kind == store.SessionRuleKindTimeLimit {
		limit, err := rule.TimeLimit()
		if err != nil {
			return err
		}
		if !*limit.DryRun {
			invalid = append(invalid, assets.ValidationError{Field: "params.dry_run",
				Reason: errorTimeLimitStartsInDryRun + ": a time limit is created in dry run; a change of the rule with dry_run false makes it stop sessions"})
		}
	}
	known, what, err := s.scopeRefExists(ctx, rule)
	if err != nil {
		return err
	}
	if !known {
		invalid = append(invalid, assets.ValidationError{Field: "scopeRef",
			Reason: fmt.Sprintf("%s: is not %s of the org of the rule", errorUnknownScopeRef, what)})
	}
	return validation(nil, invalid...)
}

// scopeRefExists reports whether the org of the rule has what the scope ref of the rule
// names: a location, a token group or a token. It also returns what the scope ref names.
func (s *Server) scopeRefExists(ctx context.Context, rule *store.SessionRule) (bool, string, error) {
	switch rule.Scope {
	case store.SessionRuleScopeLocation:
		loc, err := s.store.LookupAssetLocation(ctx, rule.ScopeRef)
		if err != nil {
			return false, "", fmt.Errorf("look up location %s: %w", rule.ScopeRef, err)
		}
		return loc != nil && strings.EqualFold(loc.OrgId, rule.OrgId), "a location", nil
	case store.SessionRuleScopeTokenGroup:
		group, err := s.store.LookupTokenGroup(ctx, rule.ScopeRef)
		if err != nil {
			return false, "", fmt.Errorf("look up token group %s: %w", rule.ScopeRef, err)
		}
		return group != nil && strings.EqualFold(group.OrgId, rule.OrgId), "a token group", nil
	case store.SessionRuleScopeToken:
		tok, err := s.store.LookupTokenForOrg(ctx, rule.OrgId, rule.ScopeRef)
		if err != nil {
			return false, "", fmt.Errorf("look up token %s of org %s: %w", rule.ScopeRef, rule.OrgId, err)
		}
		return tok != nil, "a token", nil
	default:
		return true, "", nil
	}
}

// checkUnchanged returns the fields of a change of a rule that give it another org, kind,
// scope or scope ref than it has: those cannot be changed.
func checkUnchanged(current *store.SessionRule, in *SessionRuleUpdate) error {
	var invalid []assets.ValidationError
	if in.OrgId != nil && !strings.EqualFold(in.OrgId.String(), current.OrgId) {
		invalid = append(invalid, assets.ValidationError{Field: "orgId", Reason: "must be the org of the rule: a rule does not move to another org"})
	}
	if store.SessionRuleKind(in.Kind) != current.Kind {
		invalid = append(invalid, assets.ValidationError{Field: "kind", Reason: fmt.Sprintf("cannot be changed: the rule is a %s", current.Kind)})
	}
	if store.SessionRuleScope(in.Scope) != current.Scope {
		invalid = append(invalid, assets.ValidationError{Field: "scope", Reason: fmt.Sprintf("cannot be changed: the rule is for the scope %s", current.Scope)})
	}
	scopeRef := ""
	if in.ScopeRef != nil {
		scopeRef = store.CanonicalSessionRuleRef(current.Scope, *in.ScopeRef)
	}
	if scopeRef != current.ScopeRef {
		invalid = append(invalid, assets.ValidationError{Field: "scopeRef", Reason: "cannot be changed: a rule applies to what it was created for"})
	}
	return validation(nil, invalid...)
}

// apiSessionRule is the session rule as the API shows it.
func apiSessionRule(rule *store.SessionRule) SessionRule {
	out := SessionRule{
		Id:        rule.Id,
		OrgId:     rule.OrgId,
		Name:      rule.Name,
		Scope:     SessionRuleScope(rule.Scope),
		Kind:      SessionRuleKind(rule.Kind),
		Enabled:   rule.Enabled,
		Params:    SessionRuleParams(rule.Params),
		Version:   rule.Version,
		CreatedAt: rule.CreatedAt,
		UpdatedAt: rule.UpdatedAt,
	}
	if rule.ScopeRef != "" {
		scopeRef := rule.ScopeRef
		out.ScopeRef = &scopeRef
	}
	return out
}

// renderSessionRule answers with the session rule.
func renderSessionRule(w http.ResponseWriter, r *http.Request, code int, rule *store.SessionRule) {
	render.Status(r, code)
	render.JSON(w, r, apiSessionRule(rule))
}

// ListSessionRules answers a page of the session rules of the orgs that the caller may
// reach.
func (s *Server) ListSessionRules(w http.ResponseWriter, r *http.Request, params ListSessionRulesParams) {
	p, ok := s.caller(w, r)
	if !ok {
		return
	}
	limit, ok := pageLimit(w, r, params.Limit)
	if !ok {
		return
	}
	orgIds, err := s.scoper.OrgIds(r.Context(), p)
	if err != nil {
		renderScopeError(w, r, err)
		return
	}
	filter := store.SessionRuleFilter{Enabled: params.Enabled, Page: store.PageRequest{Limit: limit}}
	if params.Cursor != nil {
		filter.Page.Cursor = *params.Cursor
	}
	if params.Kind != nil {
		kind := store.SessionRuleKind(*params.Kind)
		filter.Kind = &kind
	}
	if params.Scope != nil {
		scope := store.SessionRuleScope(*params.Scope)
		filter.Scope = &scope
	}
	if params.ScopeRef != nil {
		scopeRef := *params.ScopeRef
		if filter.Scope != nil {
			scopeRef = store.CanonicalSessionRuleRef(*filter.Scope, scopeRef)
		}
		filter.ScopeRef = &scopeRef
	}

	rules, next, err := s.store.ListSessionRules(r.Context(), orgIds, filter)
	if err != nil {
		renderSessionRuleError(w, r, fmt.Errorf("list session rules: %w", err))
		return
	}
	page := SessionRulePage{Items: make([]SessionRule, len(rules))}
	for i, rule := range rules {
		page.Items[i] = apiSessionRule(rule)
	}
	if next != "" {
		page.NextCursor = &next
	}
	render.JSON(w, r, page)
}

// CreateSessionRule creates a session rule of the requested org, or of the org of the
// caller. It does not read the status of the tenant: a suspended tenant keeps managing
// its rules, which never block charging because of the state of the tenant.
func (s *Server) CreateSessionRule(w http.ResponseWriter, r *http.Request) {
	in := new(SessionRuleInput)
	if !decodeBody(w, r, in) {
		return
	}
	orgId, ok := s.scopedOrg(w, r, in.OrgId)
	if !ok {
		return
	}

	rule := storeSessionRule(in.Scope, in.ScopeRef, in.Kind, in.Name, in.Enabled, in.Params)
	rule.OrgId = orgId
	err := s.store.RunInTx(r.Context(), func(ctx context.Context) error {
		if err := s.checkSessionRule(ctx, rule, true); err != nil {
			return err
		}
		if err := s.store.CreateSessionRule(ctx, rule); err != nil {
			if errors.Is(err, store.ErrAlreadyExists) {
				return answerWith(ErrConflict(errorAlreadyExists + ": the org already has a rule of this kind for the scope"))
			}
			return fmt.Errorf("create a session rule: %w", err)
		}
		return nil
	})
	if err != nil {
		renderSessionRuleError(w, r, err)
		return
	}

	w.Header().Set("Location", BasePath+"/session-rules/"+rule.Id)
	renderSessionRule(w, r, http.StatusCreated, rule)
}

// GetSessionRule answers the session rule.
func (s *Server) GetSessionRule(w http.ResponseWriter, r *http.Request, ruleId openapi_types.UUID) {
	p, ok := s.caller(w, r)
	if !ok {
		return
	}
	rule, err := s.lookupSessionRule(r.Context(), p, ruleId.String())
	if err != nil {
		renderSessionRuleError(w, r, err)
		return
	}
	renderSessionRule(w, r, http.StatusOK, rule)
}

// UpdateSessionRule replaces the name, the params and enabled of the session rule when it
// still has the version of the body; otherwise it answers with the rule as it is now
// (409).
func (s *Server) UpdateSessionRule(w http.ResponseWriter, r *http.Request, ruleId openapi_types.UUID) {
	p, ok := s.caller(w, r)
	if !ok {
		return
	}
	in := new(SessionRuleUpdate)
	if !decodeBody(w, r, in) {
		return
	}

	var rule *store.SessionRule
	err := s.store.RunInTx(r.Context(), func(ctx context.Context) error {
		current, err := s.lookupSessionRule(ctx, p, ruleId.String())
		if err != nil {
			return err
		}
		if in.Version != current.Version {
			return store.ErrVersionConflict
		}
		if err := checkUnchanged(current, in); err != nil {
			return err
		}

		rule = storeSessionRule(in.Scope, in.ScopeRef, in.Kind, in.Name, in.Enabled, in.Params)
		rule.Id, rule.OrgId, rule.Version = current.Id, current.OrgId, current.Version
		rule.Scope, rule.ScopeRef, rule.Kind = current.Scope, current.ScopeRef, current.Kind
		if err := s.checkSessionRule(ctx, rule, false); err != nil {
			return err
		}
		if err := s.store.UpdateSessionRule(ctx, rule); err != nil {
			return fmt.Errorf("update session rule %s: %w", rule.Id, err)
		}
		return nil
	})
	if errors.Is(err, store.ErrVersionConflict) {
		// the rule as it is now, for the caller to apply its change to
		current, err := s.lookupSessionRule(r.Context(), p, ruleId.String())
		if err != nil {
			renderSessionRuleError(w, r, err)
			return
		}
		renderSessionRule(w, r, http.StatusConflict, current)
		return
	}
	if err != nil {
		renderSessionRuleError(w, r, err)
		return
	}
	renderSessionRule(w, r, http.StatusOK, rule)
}

// DeleteSessionRule deletes the session rule. Its events stay.
func (s *Server) DeleteSessionRule(w http.ResponseWriter, r *http.Request, ruleId openapi_types.UUID) {
	p, ok := s.caller(w, r)
	if !ok {
		return
	}
	err := s.store.RunInTx(r.Context(), func(ctx context.Context) error {
		rule, err := s.lookupSessionRule(ctx, p, ruleId.String())
		if err != nil {
			return err
		}
		if err := s.store.DeleteSessionRule(ctx, rule.Id); err != nil {
			return fmt.Errorf("delete session rule %s: %w", rule.Id, err)
		}
		return nil
	})
	if err != nil {
		renderSessionRuleError(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// ListSessionRuleEvents answers a page of the times that the session rules of the orgs
// that the caller may reach were triggered, the newest first.
func (s *Server) ListSessionRuleEvents(w http.ResponseWriter, r *http.Request, params ListSessionRuleEventsParams) {
	p, ok := s.caller(w, r)
	if !ok {
		return
	}
	limit, ok := pageLimit(w, r, params.Limit)
	if !ok {
		return
	}
	orgIds, err := s.scoper.OrgIds(r.Context(), p)
	if err != nil {
		renderScopeError(w, r, err)
		return
	}
	filter := store.SessionRuleEventFilter{
		StationKey: params.ChargeStationId,
		TokenUid:   params.TokenUid,
		From:       params.From,
		To:         params.To,
		Page:       store.PageRequest{Limit: limit},
	}
	if params.Cursor != nil {
		filter.Page.Cursor = *params.Cursor
	}
	if params.RuleId != nil {
		ruleId := params.RuleId.String()
		filter.RuleId = &ruleId
	}
	if params.Stage != nil {
		stage := store.SessionRuleStage(*params.Stage)
		filter.Stage = &stage
	}

	found, next, err := s.store.ListSessionRuleEvents(r.Context(), orgIds, filter)
	if err != nil {
		renderSessionRuleError(w, r, fmt.Errorf("list session rule events: %w", err))
		return
	}
	page := SessionRuleEventPage{Items: make([]SessionRuleEvent, len(found))}
	for i, evt := range found {
		page.Items[i] = apiSessionRuleEvent(evt)
	}
	if next != "" {
		page.NextCursor = &next
	}
	render.JSON(w, r, page)
}

// apiSessionRuleEvent is the event of a session rule as the API shows it: its details as
// they were recorded.
func apiSessionRuleEvent(evt *store.SessionRuleEvent) SessionRuleEvent {
	details := evt.Details
	if len(bytes.TrimSpace(details)) == 0 {
		details = json.RawMessage("{}")
	}
	return SessionRuleEvent{
		Id:              evt.Id,
		RuleId:          evt.RuleId,
		OrgId:           evt.OrgId,
		Kind:            SessionRuleKind(evt.Kind),
		Stage:           SessionRuleStage(evt.Stage),
		DryRun:          evt.DryRun,
		ChargeStationId: evt.StationKey,
		ConnectorId:     evt.ConnectorId,
		TransactionId:   evt.TransactionId,
		TokenUid:        evt.TokenUid,
		CommandId:       evt.CommandId,
		Details:         details,
		CreatedAt:       evt.CreatedAt,
	}
}

// usagePeriod is the period of a usage request: the period of the energy limit that
// contains at, or from and to when both are given.
type usagePeriod struct {
	at       time.Time
	from, to *time.Time
}

// explicit reports whether the period was given with from and to.
func (u usagePeriod) explicit() bool {
	return u.from != nil
}

// usagePeriodOf reads the period of a usage request: at (now when it is left out), or
// from and to. When they do not go together the request is answered (400) and false is
// reported.
func (s *Server) usagePeriodOf(w http.ResponseWriter, r *http.Request, at, from, to *time.Time) (usagePeriod, bool) {
	var problem string
	switch {
	case (from == nil) != (to == nil):
		problem = "from and to are given together, or neither"
	case from != nil && at != nil:
		problem = "at is not given together with from and to"
	case from != nil && !to.After(*from):
		problem = "to must be after from"
	}
	if problem != "" {
		_ = render.Render(w, r, ErrInvalidRequest(errors.New(problem)))
		return usagePeriod{}, false
	}
	period := usagePeriod{at: s.clock.Now(), from: from, to: to}
	if at != nil {
		period.at = *at
	}
	return period, true
}

// wh returns a pointer to an energy in Wh, for the optional fields of a usage.
func wh(v int64) *int64 {
	return &v
}

// calendarMonth is the period of a usage without an energy limit: the calendar month in
// UTC that contains at.
func calendarMonth(at time.Time) (start, end time.Time) {
	return sessionrules.PeriodBounds(at, store.MinAnchorDay, time.UTC)
}

// GetTokenUsage answers the energy that the token used in a period against the energy
// limit that applies to it, which the authorization of the token is checked against.
func (s *Server) GetTokenUsage(w http.ResponseWriter, r *http.Request, tokenUid string, params GetTokenUsageParams) {
	p, ok := s.caller(w, r)
	if !ok {
		return
	}
	period, ok := s.usagePeriodOf(w, r, params.At, params.From, params.To)
	if !ok {
		return
	}
	orgId := p.OrgId
	if params.OrgId != nil {
		orgId = params.OrgId.String()
	}
	orgId = strings.ToLower(orgId)
	// a token of an org that the caller may not reach is answered like a token that does
	// not exist
	inScope, err := s.scoper.InScope(r.Context(), p, orgId)
	if err != nil {
		renderScopeError(w, r, err)
		return
	}
	if !inScope {
		_ = render.Render(w, r, ErrNotFound)
		return
	}
	tok, err := s.store.LookupTokenForOrg(r.Context(), orgId, tokenUid)
	if err != nil {
		renderSessionRuleError(w, r, fmt.Errorf("look up token %s of org %s: %w", tokenUid, orgId, err))
		return
	}
	if tok == nil {
		_ = render.Render(w, r, ErrNotFound)
		return
	}

	usage, err := s.tokenUsage(r.Context(), orgId, tokenUid, period)
	if err != nil {
		renderSessionRuleError(w, r, err)
		return
	}
	render.JSON(w, r, usage)
}

// tokenUsage works out the usage of the token with the UID in the org. The limit and the
// budget are those of the authorization of the token (sessionrules.TokenEnergyLimit and
// EnergyLimit.Budget): blocked says what the authorization does.
func (s *Server) tokenUsage(ctx context.Context, orgId, tokenUid string, period usagePeriod) (*TokenUsage, error) {
	ownUsage := func(start, end time.Time) (*store.EnergyUsage, error) {
		used, err := s.store.TokenEnergyUsage(ctx, orgId, tokenUid, start, end)
		if err != nil {
			return nil, fmt.Errorf("energy used by token %s of org %s: %w", tokenUid, orgId, err)
		}
		return used, nil
	}
	withoutLimit := func(start, end time.Time) (*TokenUsage, error) {
		used, err := ownUsage(start, end)
		if err != nil {
			return nil, err
		}
		return &TokenUsage{TokenUid: tokenUid, PeriodStart: start.UTC(), PeriodEnd: end.UTC(), EnergyWh: used.EnergyWh, Sessions: used.Sessions}, nil
	}

	if period.explicit() {
		return withoutLimit(*period.from, *period.to)
	}
	limit, _, err := sessionrules.TokenEnergyLimit(ctx, s.store, s.store, orgId, tokenUid)
	if err != nil {
		return nil, err
	}
	if limit == nil {
		return withoutLimit(calendarMonth(period.at))
	}

	budget, err := limit.Budget(ctx, s.store, orgId, tokenUid, period.at)
	if err != nil {
		return nil, err
	}
	own := &budget.Usage
	budgetMode := SessionRuleBudgetMode(limit.Params.BudgetMode)
	usage := &TokenUsage{
		TokenUid:     tokenUid,
		RuleId:       &limit.Rule.Id,
		PeriodStart:  budget.PeriodStart.UTC(),
		PeriodEnd:    budget.PeriodEnd.UTC(),
		BudgetMode:   &budgetMode,
		BudgetUsedWh: wh(budget.UsedWh()),
		LimitWh:      wh(budget.LimitWh()),
		RemainingWh:  wh(budget.RemainingWh()),
		Blocked:      budget.Blocks(),
	}
	if limit.Params.BudgetMode == store.BudgetModeShared {
		// the budget is of the token group; the token used a part of it
		groupId := limit.Rule.ScopeRef
		usage.TokenGroupId = &groupId
		if own, err = ownUsage(budget.PeriodStart, budget.PeriodEnd); err != nil {
			return nil, err
		}
	}
	usage.EnergyWh, usage.Sessions = own.EnergyWh, own.Sessions
	return usage, nil
}

// GetTokenGroupUsage answers the energy of the sessions that were recorded under the
// token group in a period, against the energy limit of the group when its budget is
// shared.
func (s *Server) GetTokenGroupUsage(w http.ResponseWriter, r *http.Request, groupId openapi_types.UUID, params GetTokenGroupUsageParams) {
	p, ok := s.caller(w, r)
	if !ok {
		return
	}
	period, ok := s.usagePeriodOf(w, r, params.At, params.From, params.To)
	if !ok {
		return
	}
	group, err := s.lookupTokenGroup(r.Context(), p, groupId.String())
	if err != nil {
		renderTokenGroupError(w, r, err)
		return
	}
	usage, err := s.tokenGroupUsage(r.Context(), group, period)
	if err != nil {
		renderSessionRuleError(w, r, err)
		return
	}
	render.JSON(w, r, usage)
}

// tokenGroupUsage works out the usage of the token group. The limit is the energy limit
// that applies to the group (sessionrules.ApplicableEnergyLimit): its own, else the one
// of the org. Only a shared budget is a limit of the group itself (EnergyLimit.Budget).
func (s *Server) tokenGroupUsage(ctx context.Context, group *store.TokenGroup, period usagePeriod) (*TokenGroupUsage, error) {
	groupUsage := func(start, end time.Time) (*store.EnergyUsage, error) {
		used, err := s.store.TokenGroupEnergyUsage(ctx, group.OrgId, group.Id, start, end)
		if err != nil {
			return nil, fmt.Errorf("energy used by token group %s: %w", group.Id, err)
		}
		return used, nil
	}

	usage := &TokenGroupUsage{TokenGroupId: group.Id}
	var start, end time.Time
	var limit *sessionrules.EnergyLimit
	switch {
	case period.explicit():
		start, end = *period.from, *period.to
	default:
		var err error
		limit, err = sessionrules.ApplicableEnergyLimit(ctx, s.store, group.OrgId, store.SessionRuleRefs{TokenGroupId: group.Id})
		if err != nil {
			return nil, err
		}
		if limit == nil {
			start, end = calendarMonth(period.at)
		} else if start, end, err = limit.Period(period.at); err != nil {
			return nil, err
		}
	}

	used, err := groupUsage(start, end)
	if err != nil {
		return nil, err
	}
	usage.PeriodStart, usage.PeriodEnd = start.UTC(), end.UTC()
	usage.EnergyWh, usage.Sessions = used.EnergyWh, used.Sessions
	if limit == nil {
		return usage, nil
	}

	budgetMode := SessionRuleBudgetMode(limit.Params.BudgetMode)
	usage.RuleId, usage.BudgetMode = &limit.Rule.Id, &budgetMode
	if limit.Params.BudgetMode == store.BudgetModeShared {
		budget, err := limit.Budget(ctx, s.store, group.OrgId, "", period.at)
		if err != nil {
			return nil, err
		}
		usage.LimitWh, usage.RemainingWh = wh(budget.LimitWh()), wh(budget.RemainingWh())
		usage.Blocked = budget.Blocks()
	}
	return usage, nil
}
