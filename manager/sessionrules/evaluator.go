// SPDX-License-Identifier: Apache-2.0

package sessionrules

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strconv"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
	"golang.org/x/exp/slog"
	"k8s.io/utils/clock"

	"github.com/thoughtworks/maeve-csms/manager/events"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/transport"
)

// Actor is the actor of the commands that the session rules send: "svc:<name>", as the
// services of the manager name themselves.
const Actor = "svc:session-rules"

// CommandEnqueuer queues a command to a charge station (*commands.Service). It must not
// be called inside a store transaction.
type CommandEnqueuer interface {
	Enqueue(ctx context.Context, cmd *store.Command) (*store.Command, error)
}

// Stage is where an authorization is checked.
type Stage string

const (
	// StageAuthorize is an OCPP Authorize request of a charge station.
	StageAuthorize Stage = "authorize"
	// StageStartTransaction is the start of a transaction that a charge station reports.
	StageStartTransaction Stage = "start_transaction"
	// StageRemoteStart is a remote start that the API or OCPI asks for.
	StageRemoteStart Stage = "remote_start"
)

// SessionRef is a session that runs, whatever its OCPP version.
type SessionRef struct {
	// OrgId is the org of the session (store.Transaction.OrgId): it stays the org of the
	// session when its charge station moves to another org.
	OrgId       string
	StationKey  string
	OcppVersion transport.OcppVersion
	// TransactionId is the id that the transaction is stored with (the UUID form of the
	// id of an OCPP 1.6 transaction).
	TransactionId string
	// OcppTransactionId is the id of the transaction in OCPP ("123" for OCPP 1.6).
	OcppTransactionId string
	TokenUid          string
	// TokenGroupId is the token group that was recorded on the transaction when it
	// started (store.Transaction.TokenGroupId); "" when there is none.
	TokenGroupId string
	ConnectorId  *int
	// LocationId is the location of the session; "" when it is not known.
	LocationId string
	// StartedAt is when the session started; the zero time when it is not known.
	StartedAt time.Time
}

// AuthDecision is what the session rules say of an authorization. Rule and the figures
// are set when a rule applies.
type AuthDecision struct {
	Allowed bool
	// Status is the OCPP authorization status to answer with when the authorization is
	// not allowed: store.RejectStatusBlocked or store.RejectStatusInvalid.
	Status      string
	Rule        *store.SessionRule
	ConsumedWh  int64
	LimitWh     int64
	PeriodStart time.Time
	PeriodEnd   time.Time
	// BudgetMode is store.BudgetModePerToken or store.BudgetModeShared.
	BudgetMode string
	// DryRun says that the rule would have refused the authorization, but is in dry run.
	DryRun bool
}

// Evaluator applies the session rules of the orgs: it refuses the authorization of a
// token that has used up its energy limit, and asks the charge station to stop a session
// that crosses it or that runs longer than its time limit. Every trigger of a rule is
// recorded once (store.SessionRuleStore.RecordSessionRuleEvent) and published as
// session.rule_triggered, in the same store transaction.
//
// Only the rules that an org made can refuse a token or stop a session: the evaluator
// never reads the state of the tenant (a suspension, its billing).
type Evaluator struct {
	Rules store.SessionRuleStore
	// Groups finds the token group of a token UID for the rules of token groups.
	Groups TokenGroupFinder
	// Tokens finds the token of a remote start (CheckRemoteStart).
	Tokens TokenFinder
	Tx     store.Transactor
	Events events.Emitter
	// Commands queues the commands that stop the sessions.
	Commands CommandEnqueuer
	Clock    clock.PassiveClock
	Config   Config

	// Transactions, Locations, Connectors, Idle and RuntimeDetails are what the time
	// limits read (EnforceTimeLimits): the sessions that run, where their charge stations
	// are, the status of their connectors, how long they have been idle and the OCPP
	// version of their charge stations. Idle is needed for the rules that do not count
	// idle time only.
	Transactions   OpenTransactionLister
	Locations      StationLocator
	Connectors     ConnectorStatusSource
	Idle           IdleSource
	RuntimeDetails RuntimeDetailsFinder
}

// TokenFinder finds the token of an org with a UID (store.TokenStore).
type TokenFinder interface {
	LookupTokenForOrg(ctx context.Context, orgId, tokenUid string) (*store.Token, error)
}

// allowed is the decision when no rule applies.
var allowed = AuthDecision{Allowed: true}

// CheckAuthorization checks the energy limit of a token that the token store accepted,
// in the org that the charge station belongs to now: the rule of the narrowest scope
// that matches the token (its own, that of its token group, that of the org). The
// authorization is refused, with the reject status of the rule, when the energy of the
// ended sessions of the current period has reached the limit: those of the token, or for
// a shared budget those of its token group. The first refusal of a token in a period is
// recorded and published; a rule in dry run records it and allows the authorization.
// Sessions that run are not counted. An unknown token (nil) is allowed: the caller has
// decided about it already.
//
// When the rules cannot be evaluated the error is returned with the decision that
// Config.FailClosed gives: allowed, or refused with the status Invalid. The error is
// logged and recorded on the span of ctx already.
func (e *Evaluator) CheckAuthorization(ctx context.Context, orgId, stationKey string, tok *store.Token, stage Stage, connectorId *int) (AuthDecision, error) {
	if tok == nil || orgId == "" {
		return allowed, nil
	}
	span := trace.SpanFromContext(ctx)
	decision, err := e.checkAuthorization(ctx, orgId, stationKey, tok, stage, connectorId)
	if err != nil {
		decision = e.failed()
		span.RecordError(err)
		span.SetStatus(codes.Error, "session rules")
		slog.Error("the session rules could not be evaluated", "err", err, "org_id", orgId,
			"station_key", stationKey, "token", tok.Uid, "stage", stage, "allowed", decision.Allowed)
		return decision, err
	}
	if decision.Rule != nil {
		span.SetAttributes(
			attribute.String("session_rules.rule_id", decision.Rule.Id),
			attribute.Bool("session_rules.allowed", decision.Allowed),
			attribute.Bool("session_rules.dry_run", decision.DryRun),
			attribute.Int64("session_rules.consumed_wh", decision.ConsumedWh),
			attribute.Int64("session_rules.limit_wh", decision.LimitWh))
	}
	return decision, nil
}

// CheckRemoteStart is CheckAuthorization for a remote start that the API or OCPI asks
// for, before it is queued: the token is the token of the org with the UID, and a UID
// that the org has no token for is allowed. When the token cannot be looked up the error
// is returned with the decision that Config.FailClosed gives, as for any other error.
func (e *Evaluator) CheckRemoteStart(ctx context.Context, orgId, stationKey, tokenUid string, connectorId *int) (AuthDecision, error) {
	if orgId == "" || tokenUid == "" || e.Tokens == nil {
		return allowed, nil
	}
	tok, err := e.Tokens.LookupTokenForOrg(ctx, orgId, tokenUid)
	if err != nil {
		err = fmt.Errorf("token %s of org %s: %w", tokenUid, orgId, err)
		decision := e.failed()
		trace.SpanFromContext(ctx).RecordError(err)
		slog.Error("the session rules could not be evaluated", "err", err, "org_id", orgId,
			"station_key", stationKey, "token", tokenUid, "stage", StageRemoteStart, "allowed", decision.Allowed)
		return decision, err
	}
	return e.CheckAuthorization(ctx, orgId, stationKey, tok, StageRemoteStart, connectorId)
}

// Refusal describes a refusal of the session rules for a person: the limit that was
// reached, or that the rules could not be evaluated.
func (d AuthDecision) Refusal() string {
	if d.Rule == nil {
		return "the session rules could not be evaluated"
	}
	return fmt.Sprintf("energy limit reached (%d of %d Wh in the period from %s to %s)", d.ConsumedWh, d.LimitWh,
		d.PeriodStart.UTC().Format(time.RFC3339), d.PeriodEnd.UTC().Format(time.RFC3339))
}

// failed is the decision when the rules cannot be evaluated.
func (e *Evaluator) failed() AuthDecision {
	if e.Config.FailClosed {
		return AuthDecision{Allowed: false, Status: store.RejectStatusInvalid}
	}
	return allowed
}

func (e *Evaluator) checkAuthorization(ctx context.Context, orgId, stationKey string, tok *store.Token, stage Stage, connectorId *int) (AuthDecision, error) {
	groupId, err := TokenGroupOf(ctx, e.Groups, orgId, tok.Uid)
	if err != nil {
		return AuthDecision{}, err
	}
	rule, params, err := e.energyLimit(ctx, orgId, store.SessionRuleRefs{TokenUid: tok.Uid, TokenGroupId: groupId})
	if err != nil || rule == nil {
		return allowed, err
	}

	now := e.Clock.Now()
	start, end, err := period(now, params)
	if err != nil {
		return AuthDecision{}, fmt.Errorf("session rule %s: %w", rule.Id, err)
	}
	consumed, err := e.usage(ctx, orgId, rule, params, tok.Uid, start, end)
	if err != nil {
		return AuthDecision{}, err
	}
	decision := AuthDecision{
		Allowed:     true,
		Rule:        rule,
		ConsumedWh:  consumed,
		LimitWh:     limitWh(params),
		PeriodStart: start,
		PeriodEnd:   end,
		BudgetMode:  params.BudgetMode,
	}
	if consumed < decision.LimitWh {
		return decision, nil
	}

	if params.DryRun {
		decision.DryRun = true
	} else {
		decision.Allowed = false
		decision.Status = params.RejectStatus
	}
	slog.Info("a token reached its energy limit", "org_id", orgId, "station_key", stationKey, "token", tok.Uid,
		"stage", stage, "rule_id", rule.Id, "consumed_wh", consumed, "limit_wh", decision.LimitWh,
		"dry_run", params.DryRun)

	uid := tok.Uid
	trigger := trigger{
		orgId:       orgId,
		rule:        rule,
		stage:       store.SessionRuleStageReject,
		dryRun:      params.DryRun,
		dedupeKey:   "reject:" + uid + ":" + start.UTC().Format(time.RFC3339) + ":" + mode(params.DryRun),
		stationKey:  stationKey,
		connectorId: connectorId,
		tokenUid:    &uid,
		energy:      &energyFigures{params: params, consumedWh: consumed, start: start, end: end},
		checkStage:  stage,
		now:         now,
	}
	// a refusal that cannot be recorded is still a refusal
	if _, err := e.record(ctx, trigger); err != nil {
		trace.SpanFromContext(ctx).RecordError(err)
		slog.Error("the refusal of a token by a session rule was not recorded", "err", err,
			"org_id", orgId, "rule_id", rule.Id, "token", uid)
	}
	return decision, nil
}

// OnSessionEnergy checks a session that runs against the energy limit of its token, with
// the energy that the session has delivered so far: the rule of the narrowest scope that
// matches its token and the token group that was recorded when it started. A session
// that brings the energy of the period in which it started to the limit (with the ended
// sessions of the token, or for a shared budget of the token group) is recorded and
// published once, and, unless the rule is in dry run or does not stop running sessions,
// the charge station is asked to stop it. Of two callers for the same session only the
// one that records the trigger sends the command.
func (e *Evaluator) OnSessionEnergy(ctx context.Context, s SessionRef, sessionEnergyWh int64) error {
	if s.TokenUid == "" || s.OrgId == "" {
		return nil
	}
	rule, params, err := e.energyLimit(ctx, s.OrgId, store.SessionRuleRefs{TokenUid: s.TokenUid, TokenGroupId: s.TokenGroupId})
	if err != nil || rule == nil {
		return err
	}
	if params.StopRunning != nil && !*params.StopRunning {
		return nil
	}

	now := e.Clock.Now()
	// a session counts for the period in which it started
	startedAt := s.StartedAt
	if startedAt.IsZero() {
		startedAt = now
	}
	start, end, err := period(startedAt, params)
	if err != nil {
		return fmt.Errorf("session rule %s: %w", rule.Id, err)
	}
	consumed, err := e.usage(ctx, s.OrgId, rule, params, s.TokenUid, start, end)
	if err != nil {
		return err
	}
	total := consumed + max(sessionEnergyWh, 0)
	if total < limitWh(params) {
		return nil
	}

	transactionId, uid := s.TransactionId, s.TokenUid
	evt, err := e.record(ctx, trigger{
		orgId:         s.OrgId,
		rule:          rule,
		stage:         store.SessionRuleStageStop,
		dryRun:        params.DryRun,
		dedupeKey:     "stop:" + s.TransactionId + ":" + mode(params.DryRun),
		stationKey:    s.StationKey,
		connectorId:   s.ConnectorId,
		transactionId: &transactionId,
		tokenUid:      &uid,
		locationId:    s.LocationId,
		energy:        &energyFigures{params: params, consumedWh: total, start: start, end: end},
		now:           now,
	})
	if err != nil || evt == nil || params.DryRun {
		// not recorded: the session was handled before
		return err
	}
	slog.Info("a session crossed its energy limit, stopping it", "org_id", s.OrgId, "station_key", s.StationKey,
		"transaction_id", s.TransactionId, "token", s.TokenUid, "rule_id", rule.Id, "consumed_wh", total,
		"limit_wh", limitWh(params))

	cmd, err := e.requestStop(ctx, s, rule)
	if err != nil {
		return fmt.Errorf("stop transaction %s of %s for session rule %s: %w", s.TransactionId, s.StationKey, rule.Id, err)
	}
	if err := e.Rules.SetSessionRuleEventCommand(ctx, evt.Id, cmd.Id); err != nil {
		return fmt.Errorf("record command %s of session rule event %s: %w", cmd.Id, evt.Id, err)
	}
	return nil
}

// requestStop asks the charge station to stop the session: a command that waits in the
// queue for Config.StopCommandTTL at most. Only OCPP 1.6 sessions can be stopped yet.
func (e *Evaluator) requestStop(ctx context.Context, s SessionRef, rule *store.SessionRule) (*store.Command, error) {
	if s.OcppVersion != transport.OcppVersion16 {
		return nil, fmt.Errorf("a session of %q cannot be stopped by session rule %s", s.OcppVersion, rule.Id)
	}
	transactionId, err := strconv.Atoi(s.OcppTransactionId)
	if err != nil {
		return nil, fmt.Errorf("OCPP 1.6 transaction id %q: %w", s.OcppTransactionId, err)
	}
	payload, err := json.Marshal(map[string]int{"transactionId": transactionId})
	if err != nil {
		return nil, err
	}
	actor := Actor
	cmd := &store.Command{
		OrgId:       s.OrgId,
		StationKey:  s.StationKey,
		OcppVersion: string(transport.OcppVersion16),
		Action:      "RemoteStopTransaction",
		Payload:     payload,
		Actor:       &actor,
	}
	if e.Config.StopCommandTTL > 0 {
		cmd.ExpiresAt = e.Clock.Now().Add(e.Config.StopCommandTTL)
	}
	return e.Commands.Enqueue(ctx, cmd)
}

// energyLimit returns the energy limit that applies to the refs in the org and its
// settings; nil when none applies. A store without session rules has none.
func (e *Evaluator) energyLimit(ctx context.Context, orgId string, refs store.SessionRuleRefs) (*store.SessionRule, *store.EnergyLimitParams, error) {
	rules, err := e.Rules.ApplicableSessionRules(ctx, orgId, store.SessionRuleKindEnergyLimit, refs)
	if errors.Is(err, store.ErrNotImplemented) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, fmt.Errorf("energy limits of org %s: %w", orgId, err)
	}
	rule := Resolve(rules)
	if rule == nil {
		return nil, nil, nil
	}
	params, err := rule.EnergyLimit()
	if err != nil {
		return nil, nil, err
	}
	return rule, params, nil
}

// usage returns the energy, in Wh, that the budget of the rule has used in the period:
// the ended sessions of the token or, for a shared budget, those that were recorded under
// the token group of the rule when they started.
func (e *Evaluator) usage(ctx context.Context, orgId string, rule *store.SessionRule, params *store.EnergyLimitParams, tokenUid string, from, to time.Time) (int64, error) {
	var (
		usage *store.EnergyUsage
		err   error
	)
	if params.BudgetMode == store.BudgetModeShared {
		usage, err = e.Rules.TokenGroupEnergyUsage(ctx, orgId, rule.ScopeRef, from, to)
	} else {
		usage, err = e.Rules.TokenEnergyUsage(ctx, orgId, tokenUid, from, to)
	}
	if err != nil {
		return 0, fmt.Errorf("energy used under session rule %s: %w", rule.Id, err)
	}
	if usage == nil {
		return 0, nil
	}
	return usage.EnergyWh, nil
}

// trigger is one time that a rule was triggered.
type trigger struct {
	orgId         string
	rule          *store.SessionRule
	stage         store.SessionRuleStage
	dryRun        bool
	dedupeKey     string
	stationKey    string
	connectorId   *int
	transactionId *string
	tokenUid      *string
	locationId    string
	// energy holds the figures of an energy limit, time those of a time limit: one of
	// them is set
	energy *energyFigures
	time   *timeFigures
	// checkStage is where an authorization was refused; "" for a session that runs
	checkStage Stage
	now        time.Time
}

// energyFigures are the figures of an energy limit when it is triggered.
type energyFigures struct {
	params *store.EnergyLimitParams
	// consumedWh is the energy that counts against the limit
	consumedWh int64
	// start and end are the period of the limit
	start, end time.Time
}

// timeFigures are the figures of a time limit when it is triggered.
type timeFigures struct {
	// elapsedS is how long the session has run, without its idle time when the rule
	// does not count it; limitS is the longest that the rule allows
	elapsedS, limitS int64
	countIdle        bool
}

// record stores the event of the trigger and publishes it in one store transaction. It
// returns the stored event, or nil when the rule has the event already: the trigger was
// handled before.
func (e *Evaluator) record(ctx context.Context, t trigger) (*store.SessionRuleEvent, error) {
	details := map[string]any{}
	data := events.SessionRuleTriggeredData{
		RuleId:        t.rule.Id,
		OrgId:         t.orgId,
		Kind:          string(t.rule.Kind),
		Stage:         string(t.stage),
		DryRun:        t.dryRun,
		StationKey:    t.stationKey,
		StationId:     events.StationId(t.stationKey),
		ConnectorId:   t.connectorId,
		TransactionId: t.transactionId,
		TokenUid:      t.tokenUid,
		OccurredAt:    t.now.UTC(),
	}
	if t.checkStage != "" {
		details["stage"] = t.checkStage
	}
	if t.locationId != "" {
		details["location_id"] = t.locationId
		data.LocationId = &t.locationId
	}
	if f := t.energy; f != nil {
		limit := limitWh(f.params)
		start, end := f.start.UTC(), f.end.UTC()
		details["budget_mode"] = f.params.BudgetMode
		details["consumed_wh"] = f.consumedWh
		details["limit_wh"] = limit
		details["period_start"] = start
		details["period_end"] = end
		data.ConsumedWh = &f.consumedWh
		data.LimitWh = &limit
		data.PeriodStart = &start
		data.PeriodEnd = &end
		data.BudgetMode = &f.params.BudgetMode
		if f.params.BudgetMode == store.BudgetModeShared {
			groupId := t.rule.ScopeRef
			details["token_group_id"] = groupId
			data.TokenGroupId = &groupId
		}
	}
	if f := t.time; f != nil {
		details["elapsed_s"] = f.elapsedS
		details["limit_s"] = f.limitS
		details["count_idle"] = f.countIdle
		data.ElapsedS = &f.elapsedS
		data.LimitS = &f.limitS
	}
	encoded, err := json.Marshal(details)
	if err != nil {
		return nil, err
	}
	evt := &store.SessionRuleEvent{
		OrgId:         t.orgId,
		RuleId:        t.rule.Id,
		Kind:          t.rule.Kind,
		Stage:         t.stage,
		DryRun:        t.dryRun,
		DedupeKey:     t.dedupeKey,
		StationKey:    t.stationKey,
		ConnectorId:   t.connectorId,
		TransactionId: t.transactionId,
		TokenUid:      t.tokenUid,
		Details:       encoded,
		CreatedAt:     t.now,
	}

	recorded := false
	err = e.Tx.RunInTx(ctx, func(ctx context.Context) error {
		stored, err := e.Rules.RecordSessionRuleEvent(ctx, evt, nil)
		if err != nil || !stored {
			return err
		}
		recorded = true
		return e.Events.Emit(ctx, events.Event{
			Type:         events.TypeSessionRuleTriggered,
			OrgId:        t.orgId,
			StationKey:   t.stationKey,
			ResourceType: events.ResourceSessionRule,
			ResourceId:   t.rule.Id,
			Time:         t.now,
			Data:         data,
		})
	})
	if err != nil {
		return nil, fmt.Errorf("record event %q of session rule %s: %w", t.dedupeKey, t.rule.Id, err)
	}
	if !recorded {
		return nil, nil
	}
	return evt, nil
}

// period returns the period of the energy limit that contains the time.
func period(t time.Time, params *store.EnergyLimitParams) (start, end time.Time, err error) {
	loc, err := time.LoadLocation(params.TimeZone)
	if err != nil {
		return time.Time{}, time.Time{}, fmt.Errorf("time zone %q: %w", params.TimeZone, err)
	}
	start, end = PeriodBounds(t, params.AnchorDay, loc)
	return start, end, nil
}

// limitWh returns the limit of an energy limit in Wh.
func limitWh(params *store.EnergyLimitParams) int64 {
	return int64(math.Round(params.LimitKwh * 1000))
}

// mode is the part of a dedupe key that tells a rule in dry run from one that acts, so
// that a rule that is switched from dry run to enforcement still acts once.
func mode(dryRun bool) string {
	if dryRun {
		return "dry"
	}
	return "live"
}
