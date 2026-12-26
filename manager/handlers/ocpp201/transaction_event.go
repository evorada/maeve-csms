// SPDX-License-Identifier: Apache-2.0

package ocpp201

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/thoughtworks/maeve-csms/manager/events"
	"github.com/thoughtworks/maeve-csms/manager/ocpp"
	types "github.com/thoughtworks/maeve-csms/manager/ocpp/ocpp201"
	"github.com/thoughtworks/maeve-csms/manager/rating"
	"github.com/thoughtworks/maeve-csms/manager/services"
	"github.com/thoughtworks/maeve-csms/manager/sessionrules"
	"github.com/thoughtworks/maeve-csms/manager/sessions"
	"github.com/thoughtworks/maeve-csms/manager/stations"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/tariffdisplay"
	"github.com/thoughtworks/maeve-csms/manager/tariffs"
	"github.com/thoughtworks/maeve-csms/manager/tenancy"
	"github.com/thoughtworks/maeve-csms/manager/transport"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
	"golang.org/x/exp/slog"
	"k8s.io/utils/clock"
)

// TransactionEventHandler records the transactions that a charge station reports, as the
// OCPP 1.6 handlers record theirs: the same session record, events, idle time, cost and
// CDR.
//
// The first event of a transaction creates it, whatever its type (the Started event may
// have been lost), with its EVSE and connector (connector 1 when the station names only
// the EVSE), its start, its meter start, its token, its reservation and its remote start.
// A later event adds its meter values and what the transaction does not have yet: the
// EVSE, the meter start, a token that was presented after the start; the charging state
// is the one reported last. The Ended event ends the transaction with its stop, the meter
// stop, the energy and the stop reason (Local when the station gives none). The meter
// start and the meter stop are the readings of the energy register with the context
// Transaction.Begin and Transaction.End, else the first and the last reading of the
// event; an Ended event without a reading takes the newest reading that is stored.
//
// The station numbers the events of a transaction (seqNo). An event whose seqNo was
// applied before, or a lower one, is one that the station sent again: nothing is changed,
// and it gets the answer that it got. The exception is the Ended event of a transaction
// that has not ended, which is always applied. The last seqNo is stored with the
// transaction, so that this holds after a restart and across instances.
//
// A station that may not charge (stations.ChargingAllowed: a pending or decommissioned
// one) starts no transaction: an event of a transaction that is not stored is answered
// without storing anything of it, its token Invalid, and logged. An event of a transaction
// that is stored (one that ran when the station was decommissioned) is recorded as any
// other, so that nothing of the transaction is lost. Only the state of the station counts,
// never that of its org. When the state cannot be read the event fails, as the OCPP 1.6
// StartTransaction does, and the station sends it again.
//
// The transaction, its details, its tariff and its session events are stored in one
// transaction. What a station of a suspended org reports is recorded like anything else:
// the state of the org plays no part. A store write that fails fails the event, as it
// fails the messages of OCPP 1.6, and the station sends it again. What fails once the
// event is stored (the token group, the reservation, the cost, the analysis, the
// CostUpdated) is logged and traced, and the event is answered as ever.
//
// The tariff of a transaction is chosen once, with the first event of the transaction
// that says at which EVSE it runs (normally the Started event): the version that the
// TariffSelector selects is stored with the transaction and stays, also when the tariff
// gets a new version during the session. It is selected for the org of the transaction.
// Charging never waits for a tariff and is never refused for want of one: when the
// selection fails or takes too long, that is logged and the event is answered as ever.
//
// When a transaction ends, its stored TxProfiles are removed (the station discards them),
// and the Analyzer (when there is one) works out from the meter values how long it
// charged and how long it was idle, and stores that with the transaction. The answer
// never depends on either: a removal or an analysis that fails or takes too long is
// logged, and the transaction is left without an analysis.
//
// Sessions (when there is one) works out what the transaction costs with its tariff: the
// cost so far with an Updated event, not more often than its interval allows, and the
// final cost with the Ended event, whose answer has it as the total cost, with VAT. The
// cost is stored with the transaction, and the cost so far goes to the station with a
// CostUpdated (CostUpdates) when the transaction has a token or a tariff. A rating that
// fails or takes too long is logged: the event is answered as ever, an Ended event
// without a total cost. With the final cost Sessions has the CDR of the transaction made,
// in the time of that rating; a CDR that is not made then is made later, by the job that
// makes the missing ones.
type TransactionEventHandler struct {
	// Store stores the transactions; its registry holds the state of the stations.
	Store store.Engine
	// TokenAuthService authorises the token of an event: the session rules apply to the
	// token of a transaction that starts or runs (sessionrules.StageStartTransaction), not
	// to the token that stops it.
	TokenAuthService services.TokenAuthService
	// Sessions works out what a transaction costs. Nil: transactions are not rated.
	Sessions *sessions.Service
	// TariffSelector selects the tariff of a transaction. Nil: transactions get no tariff.
	TariffSelector *tariffs.Selector
	// OrgResolver gives the org of a charge station: for a transaction that the store
	// gave the legacy org, or no org.
	OrgResolver tenancy.StationOrgResolver
	// Clock gives the time for an event whose timestamp cannot be read. Nil is the real
	// clock.
	Clock clock.PassiveClock
	// Analyzer works out the idle time of a transaction that ends. Nil: transactions are
	// not analysed.
	Analyzer *rating.Analyzer
	// Events emits the session events, in the database transaction that stores the event.
	// Nil: none are emitted.
	Events events.Emitter
	// CostUpdates sends the cost so far to the station. Nil: none is sent.
	CostUpdates *CostUpdates
	// SessionRules checks a transaction that runs against the energy limits of the
	// session rules with the energy that each Updated event gives. Nil: no check.
	SessionRules SessionEnergyChecker
	// CommandTracker follows the remote starts and stops of the transactions. Nil: they
	// are not followed.
	CommandTracker CommandTracker
	// TariffDisplay gives the answers the texts for the driver: the tariff for the token
	// of the first event with one, the cost so far with the Updated event that sends a
	// CostUpdated, and the final cost with the Ended event. Nil: no texts.
	TariffDisplay *tariffdisplay.Service
	// Roaming knows the tokens of the eMSPs, which are in no token group of the org. Nil:
	// there are none.
	Roaming store.RoamingTokenFinder
}

// SessionEnergyChecker checks a transaction that runs against the energy limits of the
// session rules (*sessionrules.Evaluator).
type SessionEnergyChecker interface {
	// OnSessionEnergy checks a session that runs with the energy that it has delivered.
	OnSessionEnergy(ctx context.Context, s sessionrules.SessionRef, sessionEnergyWh int64) error
}

// errResent ends the database transaction of an event that turns out to have been applied
// before: nothing of it is stored.
var errResent = errors.New("the event was applied before")

// The values of the context of a sampled value that say that it was sampled at the start
// or at the end of the transaction.
const (
	readingContextBegin = string(types.ReadingContextEnumTypeTransactionBegin)
	readingContextEnd   = string(types.ReadingContextEnumTypeTransactionEnd)
)

// defaultConnectorId is the connector of a transaction whose station names only the EVSE.
const defaultConnectorId = 1

func (t TransactionEventHandler) HandleCall(ctx context.Context, chargeStationId string, request ocpp.Request) (ocpp.Response, error) {
	req := request.(*types.TransactionEventRequestJson)
	e := t.newEvent(req)
	slog.Info("transaction event", slog.String("chargeStationId", chargeStationId),
		slog.String("transactionId", e.transactionId),
		slog.String("eventType", string(req.EventType)),
		slog.String("triggerReason", string(req.TriggerReason)),
		slog.Int("seqNo", req.SeqNo))
	trace.SpanFromContext(ctx).SetAttributes(
		attribute.String("transaction_event.transaction_id", e.transactionId),
		attribute.String("transaction_event.event_type", string(req.EventType)),
		attribute.Int("transaction_event.seq_no", req.SeqNo))

	allowed, err := stations.ChargingAllowed(ctx, t.Store, chargeStationId)
	if err != nil {
		return nil, err
	}

	existing, err := t.readTransaction(ctx, chargeStationId, e)
	if err != nil {
		return nil, err
	}

	response := &types.TransactionEventResponseJson{}
	if req.IdToken != nil {
		stage := sessionrules.StageStartTransaction
		if e.ends() {
			// the token that stops a transaction is not held to the rules of a start
			stage = ""
		}
		var evseId *int
		if req.Evse != nil {
			evseId = &req.Evse.Id
		}
		authCtx := ctx
		if existing != nil && (e.ends() || e.resentTo(existing) || strings.EqualFold(existing.IdToken, req.IdToken.IdToken)) {
			// a station may send the token with every event: its eMSP was asked already
			authCtx = services.WithTransaction(ctx, existing.TransactionId)
		}
		idTokenInfo := t.TokenAuthService.AuthorizeAt(authCtx, chargeStationId, *req.IdToken, stage, evseId)
		response.IdTokenInfo = &idTokenInfo
	}

	if existing == nil && !allowed {
		return refusedAnswer(ctx, chargeStationId, response, e), nil
	}
	if existing != nil && e.resentTo(existing) {
		return resentAnswer(ctx, chargeStationId, response, e, existing), nil
	}

	// the tariff and the cost are worked out before the database transaction that stores
	// the event, and outside of it: they read from several stores, and a read that fails
	// there would fail the transaction
	selection := t.selectTariff(ctx, chargeStationId, e, existing)
	cost := t.costBefore(ctx, chargeStationId, e, existing)

	var rec recorded
	err = t.Store.RunInTx(ctx, func(ctx context.Context) error {
		rec = recorded{}
		return t.record(ctx, chargeStationId, e, existing, selection, cost, response, &rec)
	})
	if errors.Is(err, errResent) && rec.resentTo != nil {
		return resentAnswer(ctx, chargeStationId, response, e, rec.resentTo), nil
	}
	if err != nil {
		return nil, err
	}

	t.afterRecord(ctx, chargeStationId, e, &rec, selection, cost, response)
	return response, nil
}

// transactionEvent is a TransactionEvent with what is read from it.
type transactionEvent struct {
	req           *types.TransactionEventRequestJson
	transactionId string
	// at is the time of the event; the current time when the station gave none that can
	// be read
	at          time.Time
	meterValues []store.MeterValue
	// the readings of the energy register in the meter values of the event: those with
	// the context Transaction.Begin and Transaction.End, the first and the last
	begin, end, first, last *registerReading
	idToken, tokenType      string
}

// registerReading is a reading of the energy register in whole Wh, with its time.
type registerReading struct {
	at time.Time
	wh int64
}

func (t TransactionEventHandler) newEvent(req *types.TransactionEventRequestJson) *transactionEvent {
	e := &transactionEvent{
		req:           req,
		transactionId: req.TransactionInfo.TransactionId,
		at:            t.eventTime(req),
		meterValues:   convertMeterValues(req.MeterValue),
	}
	if req.IdToken != nil {
		e.idToken, e.tokenType = req.IdToken.IdToken, string(req.IdToken.Type)
	}
	for _, mv := range e.meterValues {
		at, err := time.Parse(time.RFC3339, mv.Timestamp)
		if err != nil {
			continue
		}
		for _, sv := range mv.SampledValues {
			wh, ok := sv.EnergyRegisterWh()
			if !ok {
				continue
			}
			whole, ok := store.RoundWh(wh)
			if !ok {
				continue
			}
			reading := &registerReading{at: at, wh: whole}
			if sv.Context != nil && *sv.Context == readingContextBegin && e.begin == nil {
				e.begin = reading
			}
			if sv.Context != nil && *sv.Context == readingContextEnd {
				e.end = reading
			}
			// of two readings of the same time the one before in the message is the
			// first, the later one the last
			if e.first == nil || at.Before(e.first.at) {
				e.first = reading
			}
			if e.last == nil || !at.Before(e.last.at) {
				e.last = reading
			}
		}
	}
	return e
}

func (e *transactionEvent) ends() bool {
	return e.req.EventType == types.TransactionEventEnumTypeEnded
}

// resentTo reports whether the event was applied to the transaction before: its seqNo is
// not above the last one applied. The end of a transaction that has not ended is applied
// whatever its seqNo.
func (e *transactionEvent) resentTo(transaction *store.Transaction) bool {
	if transaction.LastSeqNo == nil || e.req.SeqNo > *transaction.LastSeqNo {
		return false
	}
	return !e.ends() || hasEnded(transaction)
}

// startedAt is the start of a transaction that the event creates: the time of the
// Started event, else of the reading at the start, else of the first reading.
func (e *transactionEvent) startedAt() time.Time {
	switch {
	case e.req.EventType == types.TransactionEventEnumTypeStarted:
		return e.at
	case e.begin != nil:
		return e.begin.at
	case e.first != nil:
		return e.first.at
	}
	return e.at
}

// meterStartWh is the meter start that the event gives a transaction that it creates.
func (e *transactionEvent) meterStartWh() *int64 {
	switch {
	case e.begin != nil:
		return &e.begin.wh
	case e.first != nil:
		return &e.first.wh
	}
	return nil
}

// meterStopWh is the meter stop of the transaction that the Ended event ends: its reading
// at the end, else its last reading, else the newest reading that is stored with the
// transaction (which has its meter values then). nil when there is none.
func (e *transactionEvent) meterStopWh(transaction *store.Transaction) *int64 {
	switch {
	case e.end != nil:
		return &e.end.wh
	case e.last != nil:
		return &e.last.wh
	case transaction == nil:
		return nil
	}
	var newest *registerReading
	for _, mv := range transaction.MeterValues {
		at, err := time.Parse(time.RFC3339, mv.Timestamp)
		if err != nil {
			continue
		}
		if wh, ok := mv.EnergyRegisterWh(); ok && (newest == nil || !at.Before(newest.at)) {
			newest = &registerReading{at: at, wh: wh}
		}
	}
	if newest == nil {
		return nil
	}
	return &newest.wh
}

// hasEnded reports whether the record of a transaction says that it has ended.
func hasEnded(transaction *store.Transaction) bool {
	return transaction.StoppedAt != nil || transaction.EndedSeqNo > 0
}

// readTransaction reads the transaction of the event in a database transaction, which is
// on the primary: a read replica may not have what the event before has just stored. Its
// meter values are not read, they are many by the end of a long session, unless an Ended
// event without a reading needs the newest one for its meter stop.
func (t TransactionEventHandler) readTransaction(ctx context.Context, chargeStationId string, e *transactionEvent) (*store.Transaction, error) {
	var transaction *store.Transaction
	err := t.Store.RunInTx(ctx, func(ctx context.Context) (err error) {
		if e.ends() && e.last == nil {
			transaction, err = t.Store.FindTransaction(ctx, chargeStationId, e.transactionId)
		} else {
			transaction, err = t.Store.FindTransactionSummary(ctx, chargeStationId, e.transactionId)
		}
		return err
	})
	if err != nil {
		return nil, fmt.Errorf("read transaction %s/%s: %w", chargeStationId, e.transactionId, err)
	}
	return transaction, nil
}

// refusedAnswer is the answer to an event of a transaction that is not stored, at a
// station that may not charge (pending or decommissioned): nothing of it is stored, and a
// token that it has is Invalid, so that the station ends the transaction. It is no
// CallError, so that the station does not send the event again and again.
func refusedAnswer(ctx context.Context, chargeStationId string, response *types.TransactionEventResponseJson,
	e *transactionEvent) *types.TransactionEventResponseJson {
	slog.Warn("refusing a transaction of a charge station that may not charge",
		slog.String("chargeStationId", chargeStationId), slog.String("transactionId", e.transactionId),
		slog.String("eventType", string(e.req.EventType)))
	trace.SpanFromContext(ctx).SetAttributes(attribute.Bool("transaction_event.charging_not_allowed", true))
	if response.IdTokenInfo != nil {
		response.IdTokenInfo = &types.IdTokenInfoType{Status: types.AuthorizationStatusEnumTypeInvalid}
	}
	return response
}

// resentAnswer completes the answer to an event that was applied before: the Ended event
// gets the final cost that is stored.
func resentAnswer(ctx context.Context, chargeStationId string, response *types.TransactionEventResponseJson, e *transactionEvent,
	transaction *store.Transaction) *types.TransactionEventResponseJson {
	slog.Info("transaction event was applied before, nothing is changed",
		slog.String("chargeStationId", chargeStationId), slog.String("transactionId", e.transactionId),
		slog.Int("seqNo", e.req.SeqNo))
	trace.SpanFromContext(ctx).SetAttributes(attribute.Bool("transaction_event.resent", true))
	if e.ends() && transaction.Cost != nil && transaction.Cost.Final {
		totalCost, _ := transaction.Cost.Total.InclVat.Rat().Float64()
		response.TotalCost = &totalCost
	}
	return response
}

// recorded is what record stored.
type recorded struct {
	// transaction is the transaction as it is stored now, with what record wrote
	transaction *store.Transaction
	// created says that the event created the transaction
	created bool
	// tokenSet says that the token of the event became the token of the transaction
	tokenSet bool
	// reservationId is the reservation that the event gave the transaction
	reservationId *int
	// remoteStartId is the remoteStartId that the event gave the transaction
	remoteStartId *int
	// energyWh is the energy that the transaction has delivered by the newest reading of
	// an Updated event, as in its session.updated event
	energyWh *int64
	// stop is the end that the Ended event wrote
	stop *store.TransactionDetails
	// resentTo is the transaction to which the event turned out to have been applied
	// before (errResent)
	resentTo *store.Transaction
}

// record stores the event: it creates or updates the transaction, writes what the event
// says about it, stores its tariff and emits its session events. It runs in a database
// transaction.
func (t TransactionEventHandler) record(ctx context.Context, chargeStationId string, e *transactionEvent, existing *store.Transaction,
	selection *tariffSelection, cost *rating.Result, response *types.TransactionEventResponseJson, rec *recorded) error {
	transactionId := e.transactionId
	if existing == nil {
		var err error
		if existing, err = t.create(ctx, chargeStationId, e); err != nil {
			return err
		}
		rec.created = existing == nil
	}

	advanced, err := t.Store.AdvanceTransactionSeqNo(ctx, chargeStationId, transactionId, e.req.SeqNo)
	if errors.Is(err, store.ErrNotImplemented) {
		// a store that keeps no seqNo applies every event
		advanced, err = true, nil
	}
	if err != nil {
		return err
	}
	if !advanced && !rec.created && !(e.ends() && !hasEnded(existing)) {
		rec.resentTo = existing
		return errResent
	}

	switch {
	case e.ends():
		// a transaction that the Ended event created gets the meter values with the end
		err = t.Store.EndTransaction(ctx, chargeStationId, transactionId, e.idToken, e.tokenType, e.meterValues, endedSeqNo(e))
	case !rec.created:
		err = t.Store.UpdateTransaction(ctx, chargeStationId, transactionId, e.meterValues)
	}
	if err != nil {
		return err
	}

	// a transaction that the event created is read for the org that the store gave it;
	// what the event writes to another one is added to it below (withDetails)
	stored := existing
	if rec.created {
		if stored, err = t.Store.FindTransactionSummary(ctx, chargeStationId, transactionId); err != nil {
			return err
		}
		if stored == nil {
			return fmt.Errorf("transaction %s/%s: %w", chargeStationId, transactionId, store.ErrNotFound)
		}
	}

	details := t.details(chargeStationId, e, stored, existing, rec, response)
	err = t.Store.UpdateTransactionDetails(ctx, chargeStationId, transactionId, details)
	if errors.Is(err, store.ErrNotImplemented) {
		slog.Debug("transaction details are not stored by this store",
			slog.String("chargeStationId", chargeStationId), slog.String("transactionId", transactionId))
	} else if err != nil {
		return err
	}
	rec.transaction = withDetails(stored, details)

	tariff := t.pinTariff(ctx, selection, rec.transaction, chargeStationId, transactionId)
	if tariff != nil {
		source := string(tariff.Source)
		rec.transaction.TariffSource = &source
		if tariff.TariffId != "" {
			rec.transaction.TariffId, rec.transaction.TariffVersion = &tariff.TariffId, &tariff.Version
		}
	}
	return t.emit(ctx, chargeStationId, e, rec, tariff, cost, response)
}

// create creates the transaction of the first event of a transaction, with the meter
// values of the event unless it is the Ended event. It returns the transaction that
// another manager has created in the meantime, nil when it created it.
func (t TransactionEventHandler) create(ctx context.Context, chargeStationId string, e *transactionEvent) (*store.Transaction, error) {
	meterValues := e.meterValues
	if e.ends() {
		meterValues = nil
	}
	err := t.Store.CreateTransaction(ctx, chargeStationId, e.transactionId, e.idToken, e.tokenType, meterValues, e.req.SeqNo, e.req.Offline)
	if !errors.Is(err, store.ErrAlreadyExists) {
		return nil, err
	}
	existing, err := t.Store.FindTransactionSummary(ctx, chargeStationId, e.transactionId)
	if err == nil && existing == nil {
		err = fmt.Errorf("transaction %s/%s exists and cannot be read", chargeStationId, e.transactionId)
	}
	return existing, err
}

// endedSeqNo is the seqNo that an Ended event ends a transaction with in the store. The
// in-memory store takes 0 for a transaction that has not ended.
func endedSeqNo(e *transactionEvent) int {
	return max(e.req.SeqNo, 1)
}

// details returns what the event says about the transaction that the transaction does not
// have yet: its EVSE and connector, its start, its meter start, its token, its remote start
// and its reservation; and what replaces what it has: the charging state, and the end.
// existing is the transaction as it was before the event, with its meter values for an
// Ended event without a reading; nil for one that the event created.
func (t TransactionEventHandler) details(chargeStationId string, e *transactionEvent, stored, existing *store.Transaction,
	rec *recorded, response *types.TransactionEventResponseJson) *store.TransactionDetails {
	req := e.req
	details := &store.TransactionDetails{}
	if req.Evse != nil && stored.EvseId == nil {
		evseId, connectorId := req.Evse.Id, defaultConnectorId
		if req.Evse.ConnectorId != nil {
			connectorId = *req.Evse.ConnectorId
		}
		details.EvseId = &evseId
		if stored.ConnectorId == nil {
			details.ConnectorId = &connectorId
		}
	}
	if rec.created {
		startedAt := e.startedAt()
		details.StartedAt = &startedAt
		details.MeterStartWh = e.meterStartWh()
	} else if stored.MeterStartWh == nil && (e.begin != nil || !e.ends() || e.first != e.last) {
		// a station may leave the reading out of the event that starts the transaction: the
		// first one that comes is its meter start, as for its price. A single reading of the
		// Ended event is its meter stop.
		details.MeterStartWh = e.meterStartWh()
	}

	// the first token that the station gives for the transaction is its token
	if e.idToken != "" && (rec.created || stored.IdToken == "") {
		rec.tokenSet = true
		if !rec.created {
			details.IdToken, details.TokenType = &e.idToken, &e.tokenType
		}
		if info := response.IdTokenInfo; info != nil && info.GroupIdToken != nil && info.GroupIdToken.IdToken != "" {
			group := info.GroupIdToken.IdToken
			details.IdTokenGroup = &group
		}
	}
	if state := req.TransactionInfo.ChargingState; state != nil {
		chargingState := string(*state)
		details.ChargingState = &chargingState
	}
	if req.TransactionInfo.RemoteStartId != nil && stored.RemoteStartId == nil {
		remoteStartId := *req.TransactionInfo.RemoteStartId
		details.RemoteStartId = &remoteStartId
		rec.remoteStartId = &remoteStartId
	}
	if req.ReservationId != nil && stored.ReservationId == nil {
		reservationId := *req.ReservationId
		details.ReservationId = &reservationId
		rec.reservationId = &reservationId
	}

	if e.ends() {
		// OCPP 2.0.1: the stopped reason may be left out when it is Local
		reason := string(types.ReasonEnumTypeLocal)
		if req.TransactionInfo.StoppedReason != nil {
			reason = string(*req.TransactionInfo.StoppedReason)
		}
		stoppedAt := e.at
		details.StopReason, details.StoppedAt = &reason, &stoppedAt
		details.MeterStopWh = e.meterStopWh(existing)
		meterStart := details.MeterStartWh
		if meterStart == nil {
			meterStart = stored.MeterStartWh
		}
		if meterStart != nil && details.MeterStopWh != nil {
			if *details.MeterStopWh >= *meterStart {
				energy := *details.MeterStopWh - *meterStart
				details.EnergyWh = &energy
			} else {
				// the meter was replaced or reset during the transaction
				slog.Warn("meter stop is lower than meter start, the energy of the transaction is not known",
					slog.String("chargeStationId", chargeStationId), slog.String("transactionId", e.transactionId),
					slog.Int64("meterStart", *meterStart), slog.Int64("meterStop", *details.MeterStopWh))
			}
		}
		rec.stop = &store.TransactionDetails{
			StoppedAt: details.StoppedAt, MeterStopWh: details.MeterStopWh, EnergyWh: details.EnergyWh, StopReason: details.StopReason,
		}
	}
	return details
}

// withDetails returns a copy of the transaction with the details written: what the store
// has now, also for a store that does not keep the details.
func withDetails(transaction *store.Transaction, details *store.TransactionDetails) *store.Transaction {
	tx := *transaction
	setInt := func(to **int, from *int) {
		if from != nil {
			*to = from
		}
	}
	setInt64 := func(to **int64, from *int64) {
		if from != nil {
			*to = from
		}
	}
	setString := func(to **string, from *string) {
		if from != nil {
			*to = from
		}
	}
	setInt(&tx.EvseId, details.EvseId)
	setInt(&tx.ConnectorId, details.ConnectorId)
	setInt(&tx.ReservationId, details.ReservationId)
	setInt(&tx.RemoteStartId, details.RemoteStartId)
	setInt64(&tx.MeterStartWh, details.MeterStartWh)
	setInt64(&tx.MeterStopWh, details.MeterStopWh)
	setInt64(&tx.EnergyWh, details.EnergyWh)
	setString(&tx.StopReason, details.StopReason)
	setString(&tx.IdTokenGroup, details.IdTokenGroup)
	setString(&tx.ChargingState, details.ChargingState)
	if details.StartedAt != nil {
		tx.StartedAt = details.StartedAt
	}
	if details.StoppedAt != nil {
		tx.StoppedAt = details.StoppedAt
	}
	if details.IdToken != nil {
		tx.IdToken = *details.IdToken
	}
	if details.TokenType != nil {
		tx.TokenType = *details.TokenType
	}
	return &tx
}

// emit emits the session events of the event: session.started for the event that created
// the transaction, session.updated for a later event of a transaction that runs with meter
// values, session.completed for the Ended event.
func (t TransactionEventHandler) emit(ctx context.Context, chargeStationId string, e *transactionEvent, rec *recorded,
	tariff *tariffs.Choice, cost *rating.Result, response *types.TransactionEventResponseJson) error {
	emitter := t.Events
	if emitter == nil {
		emitter = events.NopEmitter{}
	}
	transaction := rec.transaction
	if rec.created {
		var authStatus string
		if response.IdTokenInfo != nil {
			authStatus = string(response.IdTokenInfo.Status)
		}
		started := sessions.StartedEvent(sessions.Started{
			StationKey:        chargeStationId,
			TransactionId:     e.transactionId,
			OcppTransactionId: e.transactionId,
			OcppVersion:       string(transport.OcppVersion201),
			Details: &store.TransactionDetails{
				EvseId: transaction.EvseId, ConnectorId: transaction.ConnectorId, StartedAt: transaction.StartedAt,
				MeterStartWh: transaction.MeterStartWh, ReservationId: transaction.ReservationId, IdTokenGroup: transaction.IdTokenGroup,
			},
			IdToken:    transaction.IdToken,
			TokenType:  transaction.TokenType,
			AuthStatus: authStatus,
			OrgId:      sessions.EventOrgId(transaction),
			Tariff:     tariff,
		})
		if err := emitter.Emit(ctx, started); err != nil {
			return err
		}
	}

	switch {
	case e.ends():
		return emitter.Emit(ctx, sessions.CompletedEvent(sessions.Completed{
			StationKey:        chargeStationId,
			OcppTransactionId: e.transactionId,
			Transaction:       transaction,
			MeterStartWh:      transaction.MeterStartWh,
			Stop:              rec.stop,
			Cost:              cost,
		}))
	case !rec.created:
		readings, ok := newestReadings(e.meterValues)
		if !ok {
			return nil
		}
		var energyWh *int64
		if readings.MeterWh != nil && transaction.MeterStartWh != nil && *readings.MeterWh >= *transaction.MeterStartWh {
			energy := *readings.MeterWh - *transaction.MeterStartWh
			energyWh = &energy
		}
		rec.energyWh = energyWh
		return emitter.Emit(ctx, sessions.UpdatedEvent(sessions.Updated{
			StationKey:        chargeStationId,
			OcppTransactionId: e.transactionId,
			Transaction:       transaction,
			EvseId:            transaction.EvseId,
			ConnectorId:       transaction.ConnectorId,
			Readings:          readings,
			EnergyWh:          energyWh,
			Cost:              cost,
		}))
	}
	return nil
}

// afterRecord does what follows the storing of the event, each in a database transaction
// of its own. Nothing here fails the event.
func (t TransactionEventHandler) afterRecord(ctx context.Context, chargeStationId string, e *transactionEvent, rec *recorded,
	selection *tariffSelection, cost *rating.Result, response *types.TransactionEventResponseJson) {
	t.pinTariffOfOtherOrg(ctx, selection, chargeStationId, e.transactionId)
	if rec.reservationId != nil {
		t.consumeReservation(ctx, chargeStationId, e.transactionId, *rec.reservationId)
	}
	if rec.tokenSet {
		t.recordTokenGroup(ctx, chargeStationId, rec.transaction, e.idToken)
		if !e.ends() {
			t.showTariff(ctx, chargeStationId, e, rec.transaction, response)
		}
	}
	if rec.remoteStartId != nil {
		trackCommand(ctx, t.CommandTracker, chargeStationId, "TransactionEvent", func(tracker CommandTracker) {
			tracker.OnRemoteStartId(ctx, chargeStationId, *rec.remoteStartId, e.transactionId)
		})
	}

	switch {
	case e.ends():
		t.CostUpdates.Forget(chargeStationId, e.transactionId)
		t.analyse(ctx, chargeStationId, e.transactionId)
		if final := t.finalCost(ctx, chargeStationId, e.transactionId); final != nil {
			totalCost, _ := final.Breakdown.Total.InclVat.Rat().Float64()
			response.TotalCost = &totalCost
			response.UpdatedPersonalMessage = t.TariffDisplay.FinalCost(ctx, chargeStationId, totalCost, final.Currency, final.TotalEnergyWh)
		}
		var reason string
		if rec.stop != nil && rec.stop.StopReason != nil {
			reason = *rec.stop.StopReason
		}
		trackCommand(ctx, t.CommandTracker, chargeStationId, "TransactionEvent", func(tracker CommandTracker) {
			tracker.OnTransactionEnded(ctx, chargeStationId, e.transactionId, reason)
		})
		t.clearTxProfiles(ctx, chargeStationId, e.transactionId)
	case e.req.EventType == types.TransactionEventEnumTypeUpdated && !rec.created:
		t.storeCost(ctx, chargeStationId, e.transactionId, cost)
		if t.sendCost(ctx, chargeStationId, rec.transaction, cost) && t.TariffDisplay != nil {
			totalCost, _ := cost.Breakdown.Total.InclVat.Rat().Float64()
			text := tariffdisplay.CostText(totalCost, cost.Currency, float64(cost.TotalEnergyWh), false, "")
			response.UpdatedPersonalMessage = &text
		}
		t.checkSessionEnergy(ctx, chargeStationId, rec.transaction, rec.energyWh)
	}
}

// clearTxProfiles removes the stored TxProfiles of the transaction that has ended: the
// station discards them, as OCPP 1.6 stations do at a StopTransaction. What fails is
// logged and traced; the event is answered as ever.
func (t TransactionEventHandler) clearTxProfiles(ctx context.Context, chargeStationId, transactionId string) {
	purpose := store.ChargingProfilePurposeTxProfile
	profiles, err := t.Store.GetChargingProfiles(ctx, chargeStationId, nil, &purpose, nil)
	if err != nil {
		slog.Error("failed to read the TxProfiles of an ended transaction, they are kept",
			slog.String("chargeStationId", chargeStationId), slog.String("transactionId", transactionId), "err", err)
		trace.SpanFromContext(ctx).RecordError(err)
		return
	}
	for _, p := range profiles {
		if p.Ocpp201TransactionId == nil || *p.Ocpp201TransactionId != transactionId {
			continue
		}
		profileId := p.ChargingProfileId
		if _, err := t.Store.ClearChargingProfile(ctx, chargeStationId, &profileId, nil, nil, nil); err != nil {
			slog.Error("failed to remove a TxProfile of an ended transaction, it is kept",
				slog.String("chargeStationId", chargeStationId), slog.String("transactionId", transactionId),
				slog.Int("chargingProfileId", profileId), "err", err)
			trace.SpanFromContext(ctx).RecordError(err)
		}
	}
}

// checkSessionEnergy gives the session rules the energy that a transaction that runs has
// delivered so far (as in its session.updated event): a rule whose energy limit it
// crossed has the station stop it. The rules of the org of the transaction apply, also
// when the charge station has moved to another org since it started; a transaction of
// the legacy org belongs to the org of its charge station. Nothing here fails the event.
func (t TransactionEventHandler) checkSessionEnergy(ctx context.Context, chargeStationId string, transaction *store.Transaction,
	energyWh *int64) {
	if t.SessionRules == nil || transaction == nil || energyWh == nil || hasEnded(transaction) {
		return
	}
	logAttrs := []any{slog.String("chargeStationId", chargeStationId), slog.String("transactionId", transaction.TransactionId)}
	orgId, err := t.orgOf(ctx, chargeStationId, transaction)
	if err != nil {
		slog.Error("failed to find the org of a transaction, its session rules are not checked", append(logAttrs, "err", err)...)
		trace.SpanFromContext(ctx).RecordError(err)
		return
	}
	s := sessionrules.SessionRef{
		OrgId:             orgId,
		StationKey:        chargeStationId,
		OcppVersion:       transport.OcppVersion201,
		TransactionId:     transaction.TransactionId,
		OcppTransactionId: transaction.TransactionId,
		TokenUid:          transaction.IdToken,
		ConnectorId:       transaction.ConnectorId,
	}
	if transaction.TokenGroupId != nil {
		s.TokenGroupId = *transaction.TokenGroupId
	}
	if transaction.StartedAt != nil {
		s.StartedAt = *transaction.StartedAt
	}
	if err := t.SessionRules.OnSessionEnergy(ctx, s, *energyWh); err != nil {
		slog.Error("failed to check a running transaction against its session rules", append(logAttrs, "err", err)...)
		trace.SpanFromContext(ctx).RecordError(err)
	}
}

// costBefore works out, before the event is stored, the cost of a transaction that the
// event updates: the cost so far with its meter values (not more often than the interval
// of Sessions allows), or the final cost with the end that the Ended event gives. It is
// for the session event; the cost so far is stored once the event is (storeCost). It is
// nil for a transaction that is not known or has no price, and when the rating fails.
// Nothing here fails the event.
func (t TransactionEventHandler) costBefore(ctx context.Context, chargeStationId string, e *transactionEvent, existing *store.Transaction) *rating.Result {
	if t.Sessions == nil || existing == nil {
		return nil
	}
	var cost *rating.Result
	var err error
	if e.ends() {
		stoppedAt := e.at
		cost, err = t.Sessions.PreviewEnd(ctx, chargeStationId, e.transactionId, sessions.Pending{
			MeterValues: e.meterValues,
			StoppedAt:   &stoppedAt,
			MeterStopWh: e.meterStopWh(existing),
		})
	} else {
		cost, err = t.Sessions.RunningCost(ctx, chargeStationId, e.transactionId, e.meterValues)
	}
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		slog.Error("failed to rate a transaction, its session event has no cost",
			slog.String("chargeStationId", chargeStationId), slog.String("transactionId", e.transactionId), "err", err)
		trace.SpanFromContext(ctx).RecordError(err)
	}
	return cost
}

// storeCost stores the cost so far with the transaction, after the meter values that it
// was worked out from are stored. Nothing here fails the event.
func (t TransactionEventHandler) storeCost(ctx context.Context, chargeStationId, transactionId string, cost *rating.Result) {
	if cost == nil {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, sessions.RatingTimeout)
	defer cancel()
	if err := t.Sessions.StoreCost(ctx, chargeStationId, transactionId, cost); err != nil {
		slog.Error("failed to store the cost so far of a transaction",
			slog.String("chargeStationId", chargeStationId), slog.String("transactionId", transactionId), "err", err)
		trace.SpanFromContext(ctx).RecordError(err)
	}
}

// sendCost sends the cost so far to the station (CostUpdates), for a transaction with a
// token or a tariff. It returns whether a CostUpdated was queued. Nothing here fails the
// event.
func (t TransactionEventHandler) sendCost(ctx context.Context, chargeStationId string, transaction *store.Transaction, cost *rating.Result) bool {
	if cost == nil || t.CostUpdates == nil || (transaction.IdToken == "" && transaction.TariffId == nil) {
		return false
	}
	orgId, err := t.orgOf(ctx, chargeStationId, transaction)
	if err != nil {
		slog.Error("failed to find the org of a transaction, the station does not get its cost so far",
			slog.String("chargeStationId", chargeStationId), slog.String("transactionId", transaction.TransactionId), "err", err)
		trace.SpanFromContext(ctx).RecordError(err)
		return false
	}
	totalCost, _ := cost.Breakdown.Total.InclVat.Rat().Float64()
	return t.CostUpdates.Send(ctx, orgId, chargeStationId, transaction.TransactionId, totalCost)
}

// showTariff gives the answer to the first event of a transaction with an accepted token
// the text of its tariff: the tariff of the transaction when it has one, else the one
// for the token at the EVSE of the transaction. Nothing here fails the event.
func (t TransactionEventHandler) showTariff(ctx context.Context, chargeStationId string, e *transactionEvent,
	transaction *store.Transaction, response *types.TransactionEventResponseJson) {
	if t.TariffDisplay == nil || response.IdTokenInfo == nil {
		return
	}
	var pinned *tariffs.Choice
	if transaction.TariffSource != nil {
		pinned = &tariffs.Choice{Source: tariffs.Source(*transaction.TariffSource)}
		if transaction.TariffId != nil && transaction.TariffVersion != nil {
			pinned.TariffId, pinned.Version = *transaction.TariffId, *transaction.TariffVersion
		}
	}
	evseId := transaction.EvseId
	if e.req.Evse != nil {
		evseId = &e.req.Evse.Id
	}
	t.TariffDisplay.ForAuthorization(ctx, chargeStationId, evseId, e.idToken, pinned, response.IdTokenInfo)
}

// errNoOrgResolver says that the org of a transaction without one cannot be found.
var errNoOrgResolver = errors.New("the org of the charge station is not known")

// orgOf returns the org of a transaction: the org of its charge station for a transaction
// of the legacy org, without an org, and for one that is not stored yet (nil).
func (t TransactionEventHandler) orgOf(ctx context.Context, chargeStationId string, transaction *store.Transaction) (string, error) {
	if orgId := sessions.EventOrgId(transaction); orgId != "" {
		return orgId, nil
	}
	if t.OrgResolver == nil {
		return "", errNoOrgResolver
	}
	return t.OrgResolver.OrgIdForStation(ctx, chargeStationId)
}

// finalCost works out the cost of the transaction that has just ended, stores it with the
// transaction, and returns it for the answer; nil for a transaction without a price, and
// when the cost cannot be worked out in time. Nothing here fails the event.
func (t TransactionEventHandler) finalCost(ctx context.Context, chargeStationId, transactionId string) *rating.Result {
	if t.Sessions == nil {
		return nil
	}
	result, err := t.Sessions.End(ctx, chargeStationId, transactionId)
	if err != nil {
		slog.Error("failed to rate an ended transaction, it has no final cost",
			slog.String("chargeStationId", chargeStationId), slog.String("transactionId", transactionId), "err", err)
		trace.SpanFromContext(ctx).RecordError(err)
		return nil
	}
	return result
}

// tariffSelection is the tariff that was selected for a transaction before the event was
// stored.
type tariffSelection struct {
	// orgId is the org that the tariff was selected for: the org of the transaction, or
	// of the charge station for a transaction that is new
	orgId  string
	in     tariffs.SelectInput
	choice tariffs.Choice
	// err says why there is no choice
	err error
	// otherOrgId is set when the stored transaction turned out to belong to another org
	// than orgId (the charge station moved in between): its tariff is selected again
	otherOrgId string
}

// selectTariff selects the tariff of the transaction of an event that says at which EVSE
// it runs, when the transaction has no tariff yet. It returns nil when nothing is
// selected.
func (t TransactionEventHandler) selectTariff(ctx context.Context, chargeStationId string, e *transactionEvent, existing *store.Transaction) *tariffSelection {
	req := e.req
	if t.TariffSelector == nil || req.Evse == nil || (existing != nil && existing.TariffSource != nil) {
		return nil
	}
	// the tariff is a tariff of the org of the transaction, which stays the same when the
	// charge station moves to another org
	orgId, err := t.orgOf(ctx, chargeStationId, existing)
	if err != nil {
		return &tariffSelection{err: err}
	}
	in := tariffs.SelectInput{
		OrgId:       orgId,
		StationKey:  chargeStationId,
		OcppVersion: string(transport.OcppVersion201),
		EvseId:      req.Evse.Id,
		TokenUid:    e.idToken,
		At:          e.at,
	}
	if req.Evse.ConnectorId != nil {
		in.ConnectorId = *req.Evse.ConnectorId
	}
	if in.TokenUid == "" && existing != nil {
		// the token that an earlier event of the transaction gave
		in.TokenUid = existing.IdToken
	}
	selection := &tariffSelection{orgId: orgId, in: in}
	selection.choice, selection.err = t.TariffSelector.SelectForStart(ctx, in)
	return selection
}

// pinTariff stores the selected tariff with the transaction, in the database transaction
// that stores the event. It returns the tariff that the transaction has now, nil when it
// has none. Nothing here fails the event.
func (t TransactionEventHandler) pinTariff(ctx context.Context, selection *tariffSelection, transaction *store.Transaction,
	chargeStationId, transactionId string) *tariffs.Choice {
	if selection == nil || transaction.TariffSource != nil {
		return nil
	}
	logAttrs := []any{slog.String("chargeStationId", chargeStationId), slog.String("transactionId", transactionId)}
	// a transaction of the legacy org, or without an org, belongs to the org of its
	// charge station
	if orgId := sessions.EventOrgId(transaction); orgId != "" && selection.orgId != "" && !strings.EqualFold(orgId, selection.orgId) {
		selection.otherOrgId = orgId
		return nil
	}
	if selection.err != nil {
		slog.Error("failed to select the tariff of a transaction, it goes on without one", append(logAttrs, "err", selection.err)...)
		trace.SpanFromContext(ctx).RecordError(selection.err)
		return nil
	}
	pinned, err := tariffs.Pin(ctx, t.Store, chargeStationId, transactionId, selection.choice)
	if err != nil {
		slog.Error("failed to store the tariff of a transaction, it goes on without one", append(logAttrs, "err", err)...)
		trace.SpanFromContext(ctx).RecordError(err)
		return nil
	}
	if !pinned {
		return nil
	}
	return &selection.choice
}

// pinTariffOfOtherOrg selects and stores the tariff of a transaction that belongs to
// another org than the one that its tariff was selected for first, after the event is
// stored. Nothing here fails the event.
func (t TransactionEventHandler) pinTariffOfOtherOrg(ctx context.Context, selection *tariffSelection, chargeStationId, transactionId string) {
	if selection == nil || selection.otherOrgId == "" {
		return
	}
	in := selection.in
	in.OrgId = selection.otherOrgId
	choice, err := t.TariffSelector.SelectForStart(ctx, in)
	if err == nil {
		_, err = tariffs.Pin(ctx, t.Store, chargeStationId, transactionId, choice)
	}
	if err != nil {
		slog.Error("failed to select the tariff of a transaction, it goes on without one",
			slog.String("chargeStationId", chargeStationId), slog.String("transactionId", transactionId), "err", err)
		trace.SpanFromContext(ctx).RecordError(err)
	}
}

// consumeReservation marks the reservation that the station says the transaction used as
// used, when it is a reservation of the charge station that is still active. The station
// enforces the reservation and says which one the transaction used: the token and the
// EVSE are not checked again. Nothing here fails the event.
func (t TransactionEventHandler) consumeReservation(ctx context.Context, chargeStationId, transactionId string, reservationId int) {
	span := trace.SpanFromContext(ctx)
	logAttrs := []any{slog.String("chargeStationId", chargeStationId), slog.String("transactionId", transactionId),
		slog.Int("reservationId", reservationId)}

	reservation, err := t.Store.GetReservation(ctx, reservationId)
	if err != nil {
		slog.Error("failed to look up the reservation of a transaction", append(logAttrs, "err", err)...)
		span.RecordError(err)
		return
	}
	if reservation == nil || reservation.ChargeStationId != chargeStationId {
		slog.Warn("transaction started for an unknown reservation", logAttrs...)
		return
	}
	if reservation.Status != store.ReservationStatusAccepted {
		slog.Warn("transaction started for a reservation that is not active",
			append(logAttrs, slog.String("status", string(reservation.Status)))...)
		return
	}
	if err := t.Store.UpdateReservationStatus(ctx, reservationId, store.ReservationStatusUsed); err != nil {
		slog.Error("failed to mark the reservation of a transaction as used", append(logAttrs, "err", err)...)
		span.RecordError(err)
	}
}

// recordTokenGroup records with a transaction that has just got its token the token
// group that the token belongs to (sessionrules.RecordTokenGroup), in the org of the
// transaction, so that its energy counts for that group. Nothing here fails the event.
func (t TransactionEventHandler) recordTokenGroup(ctx context.Context, chargeStationId string, transaction *store.Transaction, idToken string) {
	orgId, err := t.orgOf(ctx, chargeStationId, transaction)
	if errors.Is(err, errNoOrgResolver) {
		return
	}
	if err == nil {
		groups := sessionrules.LocalTokenGroups(t.Store, t.Roaming, chargeStationId, transaction.TransactionId)
		_, err = sessionrules.RecordTokenGroup(ctx, groups, t.Store, orgId, chargeStationId, transaction.TransactionId, idToken)
	}
	if err != nil {
		slog.Error("failed to record the token group of a transaction, its energy counts for no group",
			slog.String("chargeStationId", chargeStationId), slog.String("transactionId", transaction.TransactionId), "err", err)
		trace.SpanFromContext(ctx).RecordError(err)
	}
}

// analyse works out the idle time of the transaction that has just ended and stores it
// with the transaction. Nothing here fails the event.
func (t TransactionEventHandler) analyse(ctx context.Context, chargeStationId, transactionId string) {
	if t.Analyzer == nil {
		return
	}
	if _, err := t.Analyzer.AnalyseAtStop(ctx, t.Store, chargeStationId, transactionId); err != nil {
		slog.Error("failed to analyse an ended transaction, it has no idle time",
			slog.String("chargeStationId", chargeStationId), slog.String("transactionId", transactionId), "err", err)
		trace.SpanFromContext(ctx).RecordError(err)
	}
}

// eventTime returns the time that the charge station gave the event; the current time
// when that cannot be read.
func (t TransactionEventHandler) eventTime(req *types.TransactionEventRequestJson) time.Time {
	if at, err := time.Parse(time.RFC3339, req.Timestamp); err == nil {
		return at
	}
	if t.Clock != nil {
		return t.Clock.Now()
	}
	return time.Now()
}

func convertMeterValues(meterValues []types.MeterValueType) []store.MeterValue {
	var converted []store.MeterValue
	for _, meterValue := range meterValues {
		converted = append(converted, convertMeterValue(meterValue))
	}
	return converted
}

func convertMeterValue(meterValue types.MeterValueType) store.MeterValue {
	return store.MeterValue{
		SampledValues: convertSampledValues(meterValue.SampledValue),
		Timestamp:     meterValue.Timestamp,
	}
}

func convertSampledValues(sampledValues []types.SampledValueType) []store.SampledValue {
	var converted []store.SampledValue
	for _, sampledValue := range sampledValues {
		converted = append(converted, convertSampledValue(sampledValue))
	}
	return converted
}

func convertSampledValue(sampledValue types.SampledValueType) store.SampledValue {
	return store.SampledValue{
		Context:       (*string)(sampledValue.Context),
		Location:      (*string)(sampledValue.Location),
		Measurand:     (*string)(sampledValue.Measurand),
		Phase:         (*string)(sampledValue.Phase),
		UnitOfMeasure: convertUnitOfMeasure(sampledValue.UnitOfMeasure),
		Value:         sampledValue.Value,
	}
}

func convertUnitOfMeasure(unitOfMeasure *types.UnitOfMeasureType) *store.UnitOfMeasure {
	if unitOfMeasure == nil {
		return nil
	}

	return &store.UnitOfMeasure{
		Unit:      unitOfMeasure.Unit,
		Multipler: unitOfMeasure.Multiplier,
	}
}
