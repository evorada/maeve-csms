// SPDX-License-Identifier: Apache-2.0

package ocpp16

import (
	"context"
	"strconv"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
	"golang.org/x/exp/slog"
	"k8s.io/utils/clock"

	"github.com/thoughtworks/maeve-csms/manager/sessionrules"
	"github.com/thoughtworks/maeve-csms/manager/sessions"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/tenancy"
	"github.com/thoughtworks/maeve-csms/manager/transport"
)

// SessionRuleChecker applies the session rules of the orgs (*sessionrules.Evaluator).
type SessionRuleChecker interface {
	// CheckAuthorization says whether the session rules allow the authorization of a
	// stored token. When the rules cannot be evaluated it returns the error with the
	// decision of its policy, and has logged the error already.
	CheckAuthorization(ctx context.Context, orgId, stationKey string, tok *store.Token, stage sessionrules.Stage, connectorId *int) (sessionrules.AuthDecision, error)
	// OnSessionEnergy checks a session that runs with the energy that it has delivered.
	OnSessionEnergy(ctx context.Context, s sessionrules.SessionRef, sessionEnergyWh int64) error
}

// checkSessionRules refuses an authorization that the token store accepted when a
// session rule of the org of the charge station says so: the status of the rule, with the
// current time as expiry date, so that the charge station does not keep the refusal in
// its authorization cache. A nil checker, a status that is not Accepted and an idTag
// that the token store does not have leave the authorization as it is. When the rules
// cannot be evaluated the checker's decision, allowed unless it fails closed, stands.
func checkSessionRules(ctx context.Context, rules SessionRuleChecker, clk clock.PassiveClock, chargeStationId string,
	auth *idTagAuthorization, stage sessionrules.Stage, connectorId *int) {
	if rules == nil || auth.Status != idTagStatusAccepted || auth.Token == nil {
		return
	}
	// an error is logged by the checker, and its decision is the one for an error
	decision, _ := rules.CheckAuthorization(ctx, auth.OrgId, chargeStationId, auth.Token, stage, connectorId)
	if decision.Allowed {
		return
	}
	status := decision.Status
	if status != idTagStatusBlocked {
		status = idTagStatusInvalid
	}
	auth.Status = status
	auth.ExpiryDate = idTagExpiryDate(clk.Now())
	trace.SpanFromContext(ctx).SetAttributes(attribute.String("authorize.session_rule_status", status))
}

// sessionEnergyWh returns the energy that a transaction has delivered by the energy
// register reading meterWh: the reading less the meter start of the transaction. It is
// nil when either is not known, and for a reading below the meter start.
func sessionEnergyWh(transaction *store.Transaction, meterWh *int64) *int64 {
	meterStart, ok := transactionMeterStartWh(transaction)
	if !ok || meterWh == nil || *meterWh < meterStart {
		return nil
	}
	energy := *meterWh - meterStart
	return &energy
}

// onSessionEnergy gives the session rules the energy that a transaction that runs has
// delivered so far (sessionEnergyWh, as in its session.updated event). The rules of the
// org of the transaction apply, also when the charge station has moved to another org
// since it started; a transaction of the legacy org belongs to the org of its charge
// station. Nothing here fails the message.
func onSessionEnergy(ctx context.Context, rules SessionRuleChecker, orgs tenancy.StationOrgResolver, chargeStationId string,
	ocppTransactionId int, transaction *store.Transaction, energyWh *int64) {
	if rules == nil || transaction == nil || energyWh == nil || transaction.StoppedAt != nil || transaction.EndedSeqNo > 0 {
		return
	}
	logAttrs := []any{slog.String("chargeStationId", chargeStationId), slog.String("transactionId", transaction.TransactionId)}

	orgId := sessions.EventOrgId(transaction)
	if orgId == "" && orgs != nil {
		var err error
		if orgId, err = orgs.OrgIdForStation(ctx, chargeStationId); err != nil {
			slog.Error("failed to find the org of a transaction, its session rules are not checked", append(logAttrs, "err", err)...)
			trace.SpanFromContext(ctx).RecordError(err)
			return
		}
	}
	s := sessionrules.SessionRef{
		OrgId:             orgId,
		StationKey:        chargeStationId,
		OcppVersion:       transport.OcppVersion16,
		TransactionId:     transaction.TransactionId,
		OcppTransactionId: strconv.Itoa(ocppTransactionId),
		TokenUid:          transaction.IdToken,
		ConnectorId:       transaction.ConnectorId,
	}
	if transaction.TokenGroupId != nil {
		s.TokenGroupId = *transaction.TokenGroupId
	}
	if transaction.StartedAt != nil {
		s.StartedAt = *transaction.StartedAt
	}
	if err := rules.OnSessionEnergy(ctx, s, *energyWh); err != nil {
		slog.Error("failed to check a running transaction against its session rules", append(logAttrs, "err", err)...)
		trace.SpanFromContext(ctx).RecordError(err)
	}
}
