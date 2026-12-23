// SPDX-License-Identifier: Apache-2.0

package sessionrules

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"golang.org/x/exp/slog"

	"github.com/thoughtworks/maeve-csms/manager/commands"
	"github.com/thoughtworks/maeve-csms/manager/jobs"
	ocpp16types "github.com/thoughtworks/maeve-csms/manager/ocpp/ocpp16"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/transport"
)

// The jobs of the session rules.
const (
	// TimeLimitsJobName is the job that applies the time limits (EnforceTimeLimits).
	TimeLimitsJobName = "session-rules-time-limits"
	// PurgeJobName is the job that deletes the old events of the rules (PurgeEvents).
	PurgeJobName = "session-rules-purge"
	// PurgeInterval is the pause between two runs of the purge.
	PurgeInterval = 24 * time.Hour
)

const (
	// timeLimitPageSize is how many sessions that run one store call of the time limits
	// reads.
	timeLimitPageSize = 500
	// purgeBatchSize is how many events one delete of the purge removes at most.
	purgeBatchSize = 1000
)

// OpenTransactionLister lists the transactions that have not ended
// (store.TransactionStore).
type OpenTransactionLister interface {
	ListOpenTransactions(ctx context.Context, afterStationKey, afterTransactionId string, limit int) ([]*store.Transaction, error)
}

// StationLocation is where a charge station is now.
type StationLocation struct {
	// OrgId is the org that the charge station belongs to now; "" for a charge station
	// that is not registered.
	OrgId string
	// LocationId is the location of the charge station and LocationOrgId the org of the
	// location; both are "" when the charge station has no location.
	LocationId    string
	LocationOrgId string
}

// StationLocator finds where a charge station is now (AssetStationLocator).
type StationLocator interface {
	LocateStation(ctx context.Context, stationKey string) (StationLocation, error)
}

// ConnectorStatusSource tells the status that a connector reported last
// (StatusStoreConnectors).
type ConnectorStatusSource interface {
	// ConnectorStatus returns the status that the connector of the charge station
	// reported last; "" when it has reported none.
	ConnectorStatus(ctx context.Context, stationKey string, connectorId int) (store.ConnectorStatusType, error)
}

// IdleSource tells how long a session that runs has been idle (*rating.Analyzer).
type IdleSource interface {
	// IdleSeconds returns how long the transaction has been idle at the moment now: the
	// time since it last charged, 0 while it charges.
	IdleSeconds(ctx context.Context, stationKey, transactionId string, now time.Time) (int64, error)
}

// RuntimeDetailsFinder gives what a charge station reported when it last booted
// (store.ChargeStationRuntimeDetailsStore).
type RuntimeDetailsFinder interface {
	LookupChargeStationRuntimeDetails(ctx context.Context, chargeStationId string) (*store.ChargeStationRuntimeDetails, error)
}

// TimeLimitsJob returns the job that runs EnforceTimeLimits every
// Config.TimeLimitInterval.
func (e *Evaluator) TimeLimitsJob() jobs.Job {
	return jobs.Job{Name: TimeLimitsJobName, Interval: e.Config.timeLimitInterval(), Run: e.EnforceTimeLimits}
}

// PurgeJob returns the job that runs PurgeEvents every PurgeInterval.
func (e *Evaluator) PurgeJob() jobs.Job {
	return jobs.Job{Name: PurgeJobName, Interval: PurgeInterval, Run: e.PurgeEvents}
}

// EnforceTimeLimits applies the time limits to the sessions that run, in one pass over
// the transactions that have not ended. The rule of a session is that of the location of
// its charge station or, when the location has none, that of the org (Resolve: an exempt
// location has no limit).
//
// Only a session that charges is warned or stopped: an OCPP 2.0.1 session whose charging
// state is Charging, and a session without a charging state (OCPP 1.6) whose connector
// reports Charging. One whose car is idle (SuspendedEV, SuspendedEVSE, EVConnected,
// Idle), that is Finishing, or that has reported neither is left alone and checked again
// on the next pass. A session is warned WarnBeforeS before its limit and stopped when it
// reaches it: each of them is recorded and published once per transaction and, unless
// the rule is in dry run, the charge station is asked to stop the session
// (RemoteStopTransaction for OCPP 1.6, RequestStopTransaction for OCPP 2.0.1). A stop that
// is recorded in dry run does not keep the session from being stopped once the rule
// leaves dry run. The stop of a session of another OCPP version is recorded and logged.
//
// The time of a session is the time since it started. A rule that does not count idle
// time takes off the time that the session has been idle since it last charged.
//
// A session belongs to the org of its transaction, and a transaction of the legacy org
// to the org of its charge station. When the charge station has moved to another org
// since, its location is not one of the org of the session, and only the rules of that
// org itself apply.
//
// A session that cannot be checked is logged and does not stop the pass: the pass ends
// with an error that counts those sessions. When the transactions cannot be listed the
// pass ends with that error.
func (e *Evaluator) EnforceTimeLimits(ctx context.Context) error {
	if e.Transactions == nil || e.Locations == nil || e.Connectors == nil {
		return errors.New("the time limits need the transactions, the locations and the connectors")
	}
	now := e.Clock.Now()
	pass := &timeLimitPass{stations: map[string]StationLocation{}, limits: map[timeLimitScope]*timeLimit{}}
	afterStation, afterTransaction := "", ""
	checked, failed := 0, 0
	for {
		page, err := e.Transactions.ListOpenTransactions(ctx, afterStation, afterTransaction, timeLimitPageSize)
		if errors.Is(err, store.ErrNotImplemented) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("list the sessions that run: %w", err)
		}
		for _, txn := range page {
			if err := ctx.Err(); err != nil {
				return err
			}
			checked++
			if err := e.checkTimeLimit(ctx, pass, txn, now); err != nil {
				failed++
				slog.Error("failed to check a session against its time limit", "station_key", txn.ChargeStationId,
					"transaction_id", txn.TransactionId, "err", err)
			}
		}
		if len(page) < timeLimitPageSize {
			break
		}
		last := page[len(page)-1]
		afterStation, afterTransaction = last.ChargeStationId, last.TransactionId
	}
	if failed > 0 {
		return fmt.Errorf("%d of %d sessions could not be checked against their time limits", failed, checked)
	}
	return nil
}

// timeLimitPass keeps what one pass of the time limits would otherwise read again and
// again: where the charge stations are and the time limits of the orgs and locations.
type timeLimitPass struct {
	stations map[string]StationLocation
	limits   map[timeLimitScope]*timeLimit
}

// timeLimitScope is where a time limit applies: an org, and one of its locations or "".
type timeLimitScope struct {
	orgId, locationId string
}

// timeLimit is the rule that applies in a scope and its settings; rule is nil when none
// applies.
type timeLimit struct {
	rule   *store.SessionRule
	params *store.TimeLimitParams
}

// checkTimeLimit applies the time limit of one session that runs (EnforceTimeLimits).
func (e *Evaluator) checkTimeLimit(ctx context.Context, pass *timeLimitPass, txn *store.Transaction, now time.Time) error {
	// a session whose start or connector is not known cannot be told about
	if txn.StartedAt == nil || txn.ConnectorId == nil {
		return nil
	}
	station, err := e.locate(ctx, pass, txn.ChargeStationId)
	if err != nil {
		return err
	}
	orgId := txn.OrgId
	if orgId == "" || orgId == store.LegacyOrgId {
		orgId = station.OrgId
	}
	if orgId == "" {
		// a session of no org has no rules
		return nil
	}
	// the location of a charge station that moved to another org is not one of the org
	// of the session
	locationId := ""
	if station.LocationId != "" && strings.EqualFold(station.LocationOrgId, orgId) {
		locationId = station.LocationId
	}
	limit, err := e.cachedTimeLimit(ctx, pass, orgId, locationId)
	if err != nil || limit.rule == nil {
		return err
	}

	charging, err := e.charging(ctx, txn)
	if err != nil || !charging {
		return err
	}

	params := limit.params
	maxDuration := time.Duration(params.MaxDurationS) * time.Second
	warnAt := maxDuration - time.Duration(max(params.WarnBeforeS, 0))*time.Second
	elapsed := now.Sub(*txn.StartedAt)
	if elapsed < warnAt {
		return nil
	}
	countIdle := params.CountIdle == nil || *params.CountIdle
	if !countIdle {
		// the idle time is read only for a session that may be over its limit
		if e.Idle == nil {
			return fmt.Errorf("session rule %s does not count idle time, and the idle time is not known", limit.rule.Id)
		}
		idleS, err := e.Idle.IdleSeconds(ctx, txn.ChargeStationId, txn.TransactionId, now)
		if err != nil {
			return fmt.Errorf("idle time of transaction %s of %s: %w", txn.TransactionId, txn.ChargeStationId, err)
		}
		elapsed -= time.Duration(max(idleS, 0)) * time.Second
		if elapsed < warnAt {
			return nil
		}
	}

	s := SessionRef{
		OrgId:         orgId,
		StationKey:    txn.ChargeStationId,
		TransactionId: txn.TransactionId,
		TokenUid:      txn.IdToken,
		ConnectorId:   txn.ConnectorId,
		LocationId:    locationId,
		StartedAt:     *txn.StartedAt,
	}
	if txn.TokenGroupId != nil {
		s.TokenGroupId = *txn.TokenGroupId
	}
	if e.roaming(ctx, s) {
		return nil
	}
	dryRun := params.DryRun == nil || *params.DryRun
	figures := &timeFigures{elapsedS: int64(elapsed / time.Second), limitS: int64(params.MaxDurationS), countIdle: countIdle}
	if params.WarnBeforeS > 0 {
		if _, err := e.record(ctx, timeLimitTrigger(s, limit.rule, store.SessionRuleStageWarn, dryRun, figures, now)); err != nil {
			return err
		}
	}
	if elapsed < maxDuration {
		return nil
	}
	evt, err := e.record(ctx, timeLimitTrigger(s, limit.rule, store.SessionRuleStageStop, dryRun, figures, now))
	if err != nil || evt == nil || dryRun {
		// not recorded: the session was handled before
		return err
	}
	return e.stopOverTimeLimit(ctx, s, limit.rule, evt, figures)
}

// charging reports whether a session that runs charges: by the charging state that an
// OCPP 2.0.1 charge station reported for it, else by the status of its connector.
func (e *Evaluator) charging(ctx context.Context, txn *store.Transaction) (bool, error) {
	if txn.ChargingState != nil {
		return *txn.ChargingState == chargingStateCharging, nil
	}
	status, err := e.Connectors.ConnectorStatus(ctx, txn.ChargeStationId, *txn.ConnectorId)
	if err != nil {
		return false, fmt.Errorf("status of connector %d of %s: %w", *txn.ConnectorId, txn.ChargeStationId, err)
	}
	return status == store.ConnectorStatusCharging, nil
}

// chargingStateCharging is the OCPP 2.0.1 charging state of a transaction that charges.
const chargingStateCharging = "Charging"

// stopOverTimeLimit asks the charge station to stop a session over its time limit whose
// stop was just recorded, and records the command with the event. A session that is not
// one of OCPP 1.6 or 2.0.1 cannot be stopped: that is logged, and is not an error.
func (e *Evaluator) stopOverTimeLimit(ctx context.Context, s SessionRef, rule *store.SessionRule, evt *store.SessionRuleEvent,
	figures *timeFigures) error {
	logAttrs := []any{"org_id", s.OrgId, "station_key", s.StationKey, "transaction_id", s.TransactionId,
		"rule_id", rule.Id, "elapsed_s", figures.elapsedS, "limit_s", figures.limitS}
	if e.RuntimeDetails == nil {
		return fmt.Errorf("the OCPP version of %s is not known", s.StationKey)
	}
	details, err := e.RuntimeDetails.LookupChargeStationRuntimeDetails(ctx, s.StationKey)
	if err != nil {
		return fmt.Errorf("OCPP version of %s: %w", s.StationKey, err)
	}
	if details == nil {
		return fmt.Errorf("the OCPP version of %s is not known: it has not booted", s.StationKey)
	}
	version, ok := commands.VersionFromRuntime(details.OcppVersion)
	if !ok {
		return fmt.Errorf("the OCPP version %q of %s is not known", details.OcppVersion, s.StationKey)
	}
	s.OcppVersion = version
	s.OcppTransactionId = s.TransactionId
	switch version {
	case transport.OcppVersion16:
		if n, ok := ocpp16types.ConvertFromUUID(s.TransactionId); ok {
			s.OcppTransactionId = strconv.Itoa(n)
		}
	case transport.OcppVersion201:
		// the transaction is stored with the id that the charge station gave it
	default:
		slog.Warn("a session reached its time limit, but sessions of its OCPP version cannot be stopped",
			append(logAttrs, "ocpp_version", version)...)
		return nil
	}
	slog.Info("a session reached its time limit, stopping it", logAttrs...)

	cmd, err := e.requestStop(ctx, s, rule)
	if err != nil {
		return fmt.Errorf("stop transaction %s of %s for session rule %s: %w", s.TransactionId, s.StationKey, rule.Id, err)
	}
	if err := e.Rules.SetSessionRuleEventCommand(ctx, evt.Id, cmd.Id); err != nil {
		return fmt.Errorf("record command %s of session rule event %s: %w", cmd.Id, evt.Id, err)
	}
	return nil
}

// timeLimitTrigger is the trigger of a time limit at a stage: once per transaction for
// each stage and for each of dry run and enforcement.
func timeLimitTrigger(s SessionRef, rule *store.SessionRule, stage store.SessionRuleStage, dryRun bool, figures *timeFigures,
	now time.Time) trigger {
	transactionId := s.TransactionId
	t := trigger{
		orgId:         s.OrgId,
		rule:          rule,
		stage:         stage,
		dryRun:        dryRun,
		dedupeKey:     string(stage) + ":" + s.TransactionId + ":" + mode(dryRun),
		stationKey:    s.StationKey,
		connectorId:   s.ConnectorId,
		transactionId: &transactionId,
		locationId:    s.LocationId,
		time:          figures,
		now:           now,
	}
	if s.TokenUid != "" {
		uid := s.TokenUid
		t.tokenUid = &uid
	}
	return t
}

// locate returns where the charge station is, once per pass.
func (e *Evaluator) locate(ctx context.Context, pass *timeLimitPass, stationKey string) (StationLocation, error) {
	if station, ok := pass.stations[stationKey]; ok {
		return station, nil
	}
	station, err := e.Locations.LocateStation(ctx, stationKey)
	if err != nil {
		return StationLocation{}, fmt.Errorf("location of %s: %w", stationKey, err)
	}
	pass.stations[stationKey] = station
	return station, nil
}

// cachedTimeLimit returns the time limit of the org at the location, once per pass.
func (e *Evaluator) cachedTimeLimit(ctx context.Context, pass *timeLimitPass, orgId, locationId string) (*timeLimit, error) {
	scope := timeLimitScope{orgId: orgId, locationId: locationId}
	if limit, ok := pass.limits[scope]; ok {
		return limit, nil
	}
	rule, params, err := e.timeLimit(ctx, orgId, locationId)
	if err != nil {
		return nil, err
	}
	limit := &timeLimit{rule: rule, params: params}
	pass.limits[scope] = limit
	return limit, nil
}

// timeLimit returns the time limit that applies at the location of the org ("" for the
// org alone) and its settings; nil when none applies. A store without session rules has
// none.
func (e *Evaluator) timeLimit(ctx context.Context, orgId, locationId string) (*store.SessionRule, *store.TimeLimitParams, error) {
	rules, err := e.Rules.ApplicableSessionRules(ctx, orgId, store.SessionRuleKindTimeLimit, store.SessionRuleRefs{LocationId: locationId})
	if errors.Is(err, store.ErrNotImplemented) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, fmt.Errorf("time limits of org %s: %w", orgId, err)
	}
	rule := Resolve(rules)
	if rule == nil {
		return nil, nil, nil
	}
	params, err := rule.TimeLimit()
	if err != nil {
		return nil, nil, err
	}
	return rule, params, nil
}

// PurgeEvents deletes the events of the rules, of every org, that were created more than
// Config.EventRetention ago.
func (e *Evaluator) PurgeEvents(ctx context.Context) error {
	before := e.Clock.Now().Add(-e.Config.eventRetention())
	total := 0
	for {
		n, err := e.Rules.DeleteSessionRuleEventsBefore(ctx, before, purgeBatchSize)
		if errors.Is(err, store.ErrNotImplemented) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("delete the session rule events created before %s: %w", before.Format(time.RFC3339), err)
		}
		total += n
		if n < purgeBatchSize {
			break
		}
	}
	if total > 0 {
		slog.Info("deleted old session rule events", "count", total, "created_before", before)
	}
	return nil
}
