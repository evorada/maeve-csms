// SPDX-License-Identifier: Apache-2.0

package store

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"regexp"
	"strings"
	"time"

	"github.com/thoughtworks/maeve-csms/manager/money"
)

type Transaction struct {
	ChargeStationId   string       `firestore:"chargeStationId"`
	TransactionId     string       `firestore:"transactionId"`
	IdToken           string       `firestore:"idToken"`
	TokenType         string       `firestore:"tokenType"`
	MeterValues       []MeterValue `firestore:"meterValues"`
	StartSeqNo        int          `firestore:"startSeqNo"`
	EndedSeqNo        int          `firestore:"endedSeqNo"`
	UpdatedSeqNoCount int          `firestore:"updatedSeqNoCount"`
	Offline           bool         `firestore:"offline"`
	// LastCost is the newest total cost of the transaction with VAT: the amount of Cost
	// (written with TransactionStore.SetTransactionCost), or the running cost that was
	// communicated to the charge station (CostUpdated, written with
	// TransactionStore.UpdateTransactionCost), whichever was written last.
	LastCost *float64 `firestore:"lastCost,omitempty"`

	// The fields below are written with TransactionStore.UpdateTransactionDetails.
	// A nil pointer means that the value is not known.
	EvseId        *int       `firestore:"evseId,omitempty"`        // 2.0.1 EVSE id; for 1.6 equal to ConnectorId
	ConnectorId   *int       `firestore:"connectorId,omitempty"`   // OCPP connector id
	StartedAt     *time.Time `firestore:"startedAt,omitempty"`     // station timestamp of the start
	StoppedAt     *time.Time `firestore:"stoppedAt,omitempty"`     // station timestamp of the stop
	MeterStartWh  *int64     `firestore:"meterStartWh,omitempty"`  // energy register at start, Wh
	MeterStopWh   *int64     `firestore:"meterStopWh,omitempty"`   // energy register at stop, Wh
	EnergyWh      *int64     `firestore:"energyWh,omitempty"`      // delivered energy, Wh
	StopReason    *string    `firestore:"stopReason,omitempty"`    // OCPP stop reason (1.6 Reason / 2.0.1 StoppedReason)
	IdTokenGroup  *string    `firestore:"idTokenGroup,omitempty"`  // token group id (1.6 parentIdTag) at start
	ReservationId *int       `firestore:"reservationId,omitempty"` // reservation consumed by this transaction

	// TokenGroupId is the token group of the org (TokenGroup.Id) that the token of the
	// transaction was in when the transaction started; nil when it was in none, and for a
	// transaction for which it was not recorded. It is written with
	// TransactionStore.UpdateTransactionDetails, when the transaction starts, and tells
	// which group the energy of the transaction counts for
	// (SessionRuleStore.TokenGroupEnergyUsage): a token that moves to another group later
	// leaves the transaction where it was. It is not IdTokenGroup, the group that the
	// issuer of the token gave it. Firestore, which has no token groups, does not store
	// it.
	TokenGroupId *string `firestore:"-"`

	// OrgId is the org (UUID) that owns the transaction. It is read-only: the store
	// takes it from the charge station when the transaction is created (LegacyOrgId
	// when the charge station is not registered), and it stays the same when the charge
	// station moves to another org. Firestore does not store it: it always reads as "".
	OrgId string `firestore:"-"`

	// The tariff that the transaction is charged with, chosen once, when the transaction
	// starts, and written with TransactionStore.SetTransactionTariff. TariffId and
	// TariffVersion name a version of a tariff (TariffVersion), which stays as it was
	// when the tariff gets a new version later. TariffSource says where the tariff came
	// from (the rule that chose it); a transaction for which no tariff was found has only
	// the source. All three are nil for a transaction whose tariff was not chosen.
	// Firestore does not store them.
	TariffId      *string `firestore:"-"`
	TariffVersion *int    `firestore:"-"`
	TariffSource  *string `firestore:"-"`

	// Analysis is what the manager worked out about the transaction after it ended; nil
	// before that. It is written with TransactionStore.SetTransactionAnalysis. Firestore
	// does not store it.
	Analysis *TransactionAnalysis `firestore:"-"`

	// Cost is what the transaction costs with its tariff, as the manager worked it out:
	// the cost so far while the transaction runs, the final cost after it ended. It is nil
	// for a transaction that was not rated, and written with
	// TransactionStore.SetTransactionCost. Firestore does not store it.
	Cost *TransactionCost `firestore:"-"`

	// RemoteStartId is the id of the remote start that an OCPP 2.0.1 charge station says
	// started the transaction (TransactionType.remoteStartId); nil for a transaction that
	// was not started remotely, and for OCPP 1.6. ChargingState is the charging state that
	// an OCPP 2.0.1 charge station last reported for the transaction (ChargingStateEnumType:
	// Charging, EVConnected, SuspendedEV, SuspendedEVSE, Idle); nil when it reported none.
	// Both are written with TransactionStore.UpdateTransactionDetails. Firestore does not
	// store them.
	RemoteStartId *int    `firestore:"-"`
	ChargingState *string `firestore:"-"`

	// LastSeqNo is the highest seqNo of the TransactionEvents of an OCPP 2.0.1 charge
	// station that was applied to the transaction (TransactionStore.AdvanceTransactionSeqNo):
	// an event with that seqNo or a lower one was seen before. It is nil for a transaction
	// without such an event, and for OCPP 1.6. Firestore does not store it.
	LastSeqNo *int `firestore:"-"`

	// NoCdr marks a transaction that gets no CDR: it had already ended when the storage
	// was upgraded to keep CDRs, and CDRs are made for the transactions that end after
	// that. It is read-only: no method of the store sets it, and a transaction that is
	// created does not have it. Only PostgreSQL marks transactions (when the column is
	// added); Firestore does not store it.
	NoCdr bool `firestore:"-"`
}

// MaxTransactionCost is the limit of the amounts of a TransactionCost, which must stay
// below it: PostgreSQL keeps them with eight digits before the decimal point.
const MaxTransactionCost = money.Amount(100_000_000 * 10_000)

// TransactionCost is what a transaction costs: the total of its price without and with
// VAT, in the currency of its tariff.
type TransactionCost struct {
	Currency string // ISO 4217
	Total    money.Price
	// Final is false for the cost so far of a transaction that runs, and true for the
	// cost of a transaction that has ended.
	Final bool
	// RatedAt is when the cost was worked out. It is read back in UTC.
	RatedAt time.Time
}

// MaxAveragePowerW is the limit of TransactionAnalysis.AveragePowerW, which must stay
// below it: PostgreSQL keeps the value with nine digits before the decimal point and one
// after it.
const MaxAveragePowerW = 1e9

// TransactionAnalysis is what the manager worked out about an ended transaction from the
// readings of its energy register: how long it charged and how long it stayed plugged in
// afterwards (idle time).
type TransactionAnalysis struct {
	// IdleStartedAt is when the transaction stopped charging: the end of the last interval
	// in which it drew power. It is the end of the transaction when it charged until
	// then, and nil when there was no reading to tell from.
	IdleStartedAt *time.Time
	// IdleS is the idle time in seconds: from IdleStartedAt to the end of the transaction.
	IdleS int64
	// ChargingS is the rest of the transaction in seconds: its duration less IdleS.
	ChargingS int64
	// AveragePowerW is the average power in W over the intervals between two changes of
	// the energy register in which the transaction drew more than the minimum charging
	// power: 0 when there was no such interval, nil when there were no two readings.
	// PostgreSQL keeps one decimal.
	AveragePowerW *float64
	// AnalysedAt is when this was worked out. Both times are read back in UTC.
	AnalysedAt time.Time
}

// TransactionDetails is a partial update: only non-nil fields are written.
type TransactionDetails struct {
	EvseId        *int
	ConnectorId   *int
	StartedAt     *time.Time
	StoppedAt     *time.Time
	MeterStartWh  *int64
	MeterStopWh   *int64
	EnergyWh      *int64
	StopReason    *string
	IdTokenGroup  *string
	ReservationId *int
	// TokenGroupId is the id of a token group, a UUID (Transaction.TokenGroupId).
	TokenGroupId *string
	// IdToken and TokenType replace the token of the transaction: for a token that an
	// OCPP 2.0.1 charge station gives after the transaction started.
	IdToken   *string
	TokenType *string
	// RemoteStartId and ChargingState are Transaction.RemoteStartId and
	// Transaction.ChargingState.
	RemoteStartId *int
	ChargingState *string
}

type MeterValue struct {
	SampledValues []SampledValue `firestore:"sampledValue"`
	Timestamp     string         `firestore:"timestamp"`
}

type SampledValue struct {
	Context       *string        `firestore:"context"`
	Location      *string        `firestore:"location"`
	Measurand     *string        `firestore:"measurand"`
	Phase         *string        `firestore:"phase"`
	UnitOfMeasure *UnitOfMeasure `firestore:"unitOfMeasure"`
	Value         float64        `firestore:"value"`
}

type UnitOfMeasure struct {
	Unit      string `firestore:"unit"`
	Multipler int    `firestore:"multipler"`
}

// Values of the fields of a sampled value (the same in OCPP 1.6 and 2.0.1) that say that
// it is a reading of the energy register of the connector.
const (
	measurandEnergyRegister = "Energy.Active.Import.Register"
	locationOutlet          = "Outlet"
	unitWh                  = "Wh"
	unitKWh                 = "kWh"
)

// EnergyRegisterWh returns the reading of the energy register of the connector that the
// sampled value holds, in Wh; ok is false for any other sampled value. This is the one
// rule for reading the register from what a charge station sampled: the meter start and
// the meter stop of a transaction (MeterValue.EnergyRegisterWh) and the readings that a
// transaction is rated with follow it.
//
// A sampled value is a reading when its measurand is Energy.Active.Import.Register (or
// absent: that is the default of OCPP), it is not of one phase, and it was measured at
// the outlet (or says nothing about where). kWh is converted to Wh and the multiplier (a
// power of ten) is applied; a value in another unit is not used.
func (sv SampledValue) EnergyRegisterWh() (wh float64, ok bool) {
	if sv.Measurand != nil && *sv.Measurand != measurandEnergyRegister {
		return 0, false
	}
	if sv.Phase != nil {
		return 0, false
	}
	if sv.Location != nil && *sv.Location != locationOutlet {
		return 0, false
	}

	wh = sv.Value
	if unit := sv.UnitOfMeasure; unit != nil {
		switch unit.Unit {
		case "", unitWh:
		case unitKWh:
			wh *= 1000
		default:
			return 0, false
		}
		wh *= math.Pow10(unit.Multipler)
	}
	if math.IsNaN(wh) || math.IsInf(wh, 0) {
		return 0, false
	}
	return wh, true
}

// EnergyRegisterWh returns the energy register of the connector at the time of the meter
// value, in whole Wh (RoundWh): the first of its sampled values that is a reading of the
// register (SampledValue.EnergyRegisterWh). ok is false for a meter value without one.
func (mv MeterValue) EnergyRegisterWh() (wh int64, ok bool) {
	for _, sv := range mv.SampledValues {
		reading, ok := sv.EnergyRegisterWh()
		if !ok {
			continue
		}
		if wh, ok := RoundWh(reading); ok {
			return wh, true
		}
	}
	return 0, false
}

// RoundWh returns an energy in Wh as the whole number of Wh that the records of a
// transaction keep: the nearest Wh, a half away from zero, so 0.9995 kWh is 1000 Wh and
// not 999. ok is false for a value that is not a number or too large for an int64.
//
// The energy is taken to the thousandth of a Wh first, because the conversion of a
// float64 leaves a noise far below that (2.01 kWh is 2009.9999999999998 Wh, 16.0005 kWh
// is 16000.499999999998 Wh), which must neither be cut off nor turn a half down.
func RoundWh(wh float64) (whole int64, ok bool) {
	rounded := math.Round(math.Round(wh*1000) / 1000)
	// NaN fails both comparisons
	if rounded >= math.MinInt64 && rounded < math.MaxInt64 {
		return int64(rounded), true
	}
	return 0, false
}

// The statuses that a TransactionQuery can ask for.
const (
	// TransactionStatusActive is a transaction that has not ended.
	TransactionStatusActive = "active"
	// TransactionStatusCompleted is a transaction that has ended.
	TransactionStatusCompleted = "completed"
)

// TransactionQuery selects the transactions that QueryTransactions returns. Every set
// field narrows the list.
type TransactionQuery struct {
	// OrgIds are the orgs whose transactions are listed: the orgs that the transactions
	// belong to (Transaction.OrgId), which a transaction keeps when its charge station
	// moves to another org. No org lists nothing.
	OrgIds     []string
	StationKey *string
	// LocationId is the location of the EVSE of the transaction
	// (TransactionRecord.LocationId).
	LocationId *string
	// Status is TransactionStatusActive or TransactionStatusCompleted; nil lists both.
	Status   *string
	TokenUid *string
	// From and To are a period of the start of the transaction: from From, before To.
	From *time.Time
	To   *time.Time
	// Page is the page to return. The cursor holds the start, the charge station and the
	// id of the last transaction of the previous page (EncodeTransactionCursor).
	Page PageRequest
}

// TransactionRecord is a transaction in a list across charge stations: the transaction
// without its meter values, with what such a list shows next to it.
type TransactionRecord struct {
	Transaction *Transaction
	// LocationId is the location (AssetLocation.Id) of the EVSE of the transaction in the
	// asset model as it is now: the EVSE of the charge station with the EVSE id of the
	// transaction (for OCPP 1.6 its connector id), when that EVSE belongs to the org of
	// the transaction. It is nil when there is no such EVSE: the EVSEs of a charge
	// station that moved to another org are EVSEs of that org.
	LocationId *string
	// CdrId is the debit CDR of the transaction that stands: its newest debit CDR, unless
	// a credit CDR takes that one back. It is nil for a transaction that runs, for one
	// that has no CDR, and for one whose last correction only took back.
	CdrId *string
}

// TransactionCursor is where a page of QueryTransactions starts: after the transaction
// with the start, the charge station and the id.
type TransactionCursor struct {
	Start      time.Time
	StationKey string
	Id         string
}

// EncodeTransactionCursor returns the cursor of the page of QueryTransactions that
// follows the transaction.
func EncodeTransactionCursor(after TransactionCursor) string {
	// a JSON list, so that no character of a station key or of an id can end a part
	document, _ := json.Marshal([]string{after.Start.UTC().Format(time.RFC3339Nano), after.StationKey, after.Id})
	return base64.RawURLEncoding.EncodeToString(document)
}

// DecodeTransactionCursor returns the transaction after which a page of QueryTransactions
// starts; first is true for "", the first page. A cursor that EncodeTransactionCursor did
// not make is an error wrapping ErrInvalidCursor.
func DecodeTransactionCursor(cursor string) (after TransactionCursor, first bool, err error) {
	if cursor == "" {
		return TransactionCursor{}, true, nil
	}
	document, err := base64.RawURLEncoding.DecodeString(cursor)
	if err != nil {
		return TransactionCursor{}, false, fmt.Errorf("%w: %v", ErrInvalidCursor, err)
	}
	var parts []string
	if err := json.Unmarshal(document, &parts); err != nil || len(parts) != 3 {
		return TransactionCursor{}, false, fmt.Errorf("%w: not a start, a charge station and an id", ErrInvalidCursor)
	}
	start, err := time.Parse(time.RFC3339Nano, parts[0])
	if err != nil {
		return TransactionCursor{}, false, fmt.Errorf("%w: %v", ErrInvalidCursor, err)
	}
	if parts[1] == "" || parts[2] == "" || strings.ContainsRune(parts[1]+parts[2], 0) {
		return TransactionCursor{}, false, fmt.Errorf("%w: not a charge station and an id", ErrInvalidCursor)
	}
	return TransactionCursor{Start: start.UTC(), StationKey: parts[1], Id: parts[2]}, false, nil
}

// CheckTransactionQuery checks what QueryTransactions is given: a status that it knows.
func CheckTransactionQuery(q TransactionQuery) error {
	if q.Status != nil && *q.Status != TransactionStatusActive && *q.Status != TransactionStatusCompleted {
		return fmt.Errorf("%q is not a status of a transaction: %s or %s", *q.Status, TransactionStatusActive, TransactionStatusCompleted)
	}
	return nil
}

// TransactionStore stores the charging transactions.
//
// A transaction is identified by (chargeStationId, transactionId) in every backend:
// transaction ids are only unique per charge station. OCPP 2.0.1 ids are generated by
// the station, so two stations may use the same id.
type TransactionStore interface {
	Transactions(ctx context.Context) ([]*Transaction, error)
	// FindTransaction returns the transaction with its meter values; nil, nil when the
	// charge station has no transaction with the id.
	FindTransaction(ctx context.Context, chargeStationId, transactionId string) (*Transaction, error)
	// FindTransactionSummary is FindTransaction without the meter values of the
	// transaction (MeterValues is nil): for a caller that does not need them, which is
	// spared reading every meter value of a transaction that may run for hours.
	FindTransactionSummary(ctx context.Context, chargeStationId, transactionId string) (*Transaction, error)
	// FindActiveTransactionForEvse returns the transaction that runs on an EVSE of the
	// charge station (Transaction.EvseId), without its meter values: of the transactions
	// of the EVSE that have not stopped, the one that started last. It returns nil, nil
	// when there is none, also for a transaction whose EVSE is not recorded. Firestore
	// returns ErrNotImplemented.
	FindActiveTransactionForEvse(ctx context.Context, chargeStationId string, evseId int) (*Transaction, error)
	CreateTransaction(ctx context.Context, chargeStationId, transactionId, idToken, tokenType string, meterValue []MeterValue, seqNo int, offline bool) error
	UpdateTransaction(ctx context.Context, chargeStationId, transactionId string, meterValue []MeterValue) error
	EndTransaction(ctx context.Context, chargeStationId, transactionId, idToken, tokenType string, meterValue []MeterValue, seqNo int) error
	// UpdateTransactionCost stores the most recent running cost for a transaction as
	// communicated by the CSMS via the CostUpdated message.
	UpdateTransactionCost(ctx context.Context, chargeStationId, transactionId string, totalCost float64) error
	// ListTransactionsForChargeStation retrieves transactions for a specific charge station with filtering and pagination.
	//
	// orgIds narrows the list, and its total, to the transactions that belong to one of
	// these orgs (Transaction.OrgId); without orgs the transactions of every org are
	// listed. A transaction keeps its org when its charge station moves to another org,
	// so a charge station can have transactions of more than one org. A store that does
	// not keep the org of a transaction (Firestore) lists every transaction.
	ListTransactionsForChargeStation(ctx context.Context, chargeStationId, status string, startDate, endDate *time.Time, limit, offset int, orgIds []string) ([]*Transaction, int64, error)
	// UpdateTransactionDetails merges the non-nil fields of details into the stored
	// transaction. Returns an error wrapping ErrNotFound if the transaction does not exist.
	UpdateTransactionDetails(ctx context.Context, chargeStationId, transactionId string, details *TransactionDetails) error
	// NextOcpp16TransactionId returns the next CSMS-assigned OCPP 1.6 transaction id
	// (1..2147483647, wrapping). Firestore returns ErrNotImplemented.
	NextOcpp16TransactionId(ctx context.Context) (int, error)
	// SetTransactionTariff stores the tariff version that the transaction is charged with
	// and its source. tariffId and version are both set, or both nil for a transaction
	// without a tariff, which then has only the source; the source is never empty. The
	// tariff of a transaction is set once: when the transaction has a source already,
	// nothing is written and ErrAlreadyExists is returned. A transaction that does not
	// exist is ErrNotFound. Firestore returns ErrNotImplemented.
	SetTransactionTariff(ctx context.Context, chargeStationId, transactionId string, tariffId *string, version *int, source string) error
	// SetTransactionAnalysis stores what was worked out about an ended transaction
	// (Transaction.Analysis). An analysis that the transaction has already is replaced.
	// A transaction that does not exist is ErrNotFound; an analysis that
	// CheckTransactionAnalysis refuses is not stored. Firestore returns ErrNotImplemented.
	SetTransactionAnalysis(ctx context.Context, chargeStationId, transactionId string, analysis TransactionAnalysis) error
	// SetTransactionCost stores what the transaction costs (Transaction.Cost), and its
	// amount with VAT as Transaction.LastCost. A cost that the transaction has already is
	// replaced, with one exception: a transaction that has its final cost keeps it when
	// the new cost is not final. Nothing is written then, and no error is returned: a
	// running cost that was worked out while the transaction ended comes too late. A
	// transaction that does not exist is ErrNotFound; a cost that CheckTransactionCost
	// refuses is not stored. Firestore returns ErrNotImplemented.
	SetTransactionCost(ctx context.Context, chargeStationId, transactionId string, cost TransactionCost) error
	// ListEndedTransactionsWithoutCdr returns the transactions that ended before
	// endedBefore and have no CDR (CdrStore), without their meter values, the one that
	// ended first first (then by charge station and transaction id): at most limit of
	// them, after the first offset. A transaction that gets no CDR (Transaction.NoCdr) is
	// not listed. A transaction that was ended without a time (a store that keeps none,
	// and no meter value to tell it from) is not listed either: nothing says when its
	// session was. Firestore returns ErrNotImplemented.
	ListEndedTransactionsWithoutCdr(ctx context.Context, endedBefore time.Time, offset, limit int) ([]*Transaction, error)
	// QueryTransactions returns a page of the transactions of the orgs of the query, of
	// every charge station, without their meter values: the transaction that started
	// last first, then by charge station and id (by their bytes, the last first). It
	// also returns the cursor of the next page ("" after the last page). A cursor that
	// is not one of a previous page is an error wrapping ErrInvalidCursor; a query that
	// CheckTransactionQuery refuses is an error. Firestore returns ErrNotImplemented.
	QueryTransactions(ctx context.Context, q TransactionQuery) ([]*TransactionRecord, string, error)
	// AdvanceTransactionSeqNo stores seqNo as the last seqNo of the transaction
	// (Transaction.LastSeqNo) when the transaction has none or a lower one, and returns
	// true. It returns false, and writes nothing, when the transaction has that seqNo or a
	// higher one already: the event with seqNo was applied before. In a database
	// transaction the row stays locked until it ends, so that of two managers that handle
	// the same event one applies it. A transaction that does not exist is ErrNotFound; a
	// negative seqNo is an error. Firestore returns ErrNotImplemented.
	AdvanceTransactionSeqNo(ctx context.Context, chargeStationId, transactionId string, seqNo int) (bool, error)
	// ListOpenTransactions returns a page of the transactions that have not ended, of
	// every org and every charge station, without their meter values, ordered by charge
	// station and id (by their bytes): at most limit of them, after the transaction with
	// the station key afterStationKey and the id afterTransactionId. "" and "" ask for the
	// first page; a page may start after a transaction that has ended since, or that
	// never existed. A limit below 1 is an error. A transaction ends when it gets a stop:
	// one that ends while the pages are read is not listed on a later page, and does not
	// move the others. Firestore returns ErrNotImplemented.
	ListOpenTransactions(ctx context.Context, afterStationKey, afterTransactionId string, limit int) ([]*Transaction, error)
}

// CheckTransactionTariff checks what SetTransactionTariff is given: a source, and a
// tariff id together with a version number (1 to 2147483647), or neither.
func CheckTransactionTariff(tariffId *string, version *int, source string) error {
	switch {
	case source == "":
		return errors.New("a tariff source is required")
	case (tariffId == nil) != (version == nil):
		return errors.New("a tariff id and a tariff version go together")
	case version != nil && (*version < 1 || *version > math.MaxInt32):
		return fmt.Errorf("tariff version %d is not a version number", *version)
	}
	return nil
}

// CheckTransactionAnalysis checks what SetTransactionAnalysis is given: the time of the
// analysis, an idle and a charging time that are not negative, and an average power that
// is a number from 0 and, rounded to one decimal, below MaxAveragePowerW.
func CheckTransactionAnalysis(analysis TransactionAnalysis) error {
	switch {
	case analysis.IdleS < 0:
		return fmt.Errorf("idle time %d s is negative", analysis.IdleS)
	case analysis.ChargingS < 0:
		return fmt.Errorf("charging time %d s is negative", analysis.ChargingS)
	case analysis.AnalysedAt.IsZero():
		return errors.New("the time of the analysis is required")
	}
	if power := analysis.AveragePowerW; power != nil && (math.IsNaN(*power) || *power < 0 || math.Round(*power*10)/10 >= MaxAveragePowerW) {
		return fmt.Errorf("average power %v W is not a power from 0 to below %v W", *power, float64(MaxAveragePowerW))
	}
	return nil
}

var costCurrencyPattern = regexp.MustCompile(`^[A-Z]{3}$`)

// CheckTransactionCost checks what SetTransactionCost is given: a currency code of three
// capital letters, amounts from 0 to below MaxTransactionCost, and the time of the rating.
func CheckTransactionCost(cost TransactionCost) error {
	switch {
	case !costCurrencyPattern.MatchString(cost.Currency):
		return fmt.Errorf("%q is not a currency code", cost.Currency)
	case cost.Total.ExclVat < 0 || cost.Total.ExclVat >= MaxTransactionCost:
		return fmt.Errorf("cost without VAT %s is not an amount from 0 to below %s", cost.Total.ExclVat, MaxTransactionCost)
	case cost.Total.InclVat < 0 || cost.Total.InclVat >= MaxTransactionCost:
		return fmt.Errorf("cost with VAT %s is not an amount from 0 to below %s", cost.Total.InclVat, MaxTransactionCost)
	case cost.RatedAt.IsZero():
		return errors.New("the time of the rating is required")
	}
	return nil
}

type RemoteTransactionRequestStatus string

var (
	RemoteTransactionRequestStatusPending  RemoteTransactionRequestStatus = "Pending"
	RemoteTransactionRequestStatusAccepted RemoteTransactionRequestStatus = "Accepted"
	RemoteTransactionRequestStatusRejected RemoteTransactionRequestStatus = "Rejected"
)

type RemoteTransactionRequestType string

var (
	RemoteTransactionRequestTypeStart RemoteTransactionRequestType = "Start"
	RemoteTransactionRequestTypeStop  RemoteTransactionRequestType = "Stop"
)

type RemoteStartTransactionRequest struct {
	ChargeStationId string
	IdTag           string
	ConnectorId     *int
	ChargingProfile *string
	Status          RemoteTransactionRequestStatus
	SendAfter       time.Time
	RequestType     RemoteTransactionRequestType
}

type RemoteStopTransactionRequest struct {
	ChargeStationId string
	TransactionId   string
	Status          RemoteTransactionRequestStatus
	SendAfter       time.Time
	RequestType     RemoteTransactionRequestType
}

type RemoteTransactionRequestStore interface {
	SetRemoteStartTransactionRequest(ctx context.Context, chargeStationId string, request *RemoteStartTransactionRequest) error
	GetRemoteStartTransactionRequest(ctx context.Context, chargeStationId string) (*RemoteStartTransactionRequest, error)
	DeleteRemoteStartTransactionRequest(ctx context.Context, chargeStationId string) error
	ListRemoteStartTransactionRequests(ctx context.Context, pageSize int, previousChargeStationId string) ([]*RemoteStartTransactionRequest, error)
	SetRemoteStopTransactionRequest(ctx context.Context, chargeStationId string, request *RemoteStopTransactionRequest) error
	GetRemoteStopTransactionRequest(ctx context.Context, chargeStationId string) (*RemoteStopTransactionRequest, error)
	DeleteRemoteStopTransactionRequest(ctx context.Context, chargeStationId string) error
	ListRemoteStopTransactionRequests(ctx context.Context, pageSize int, previousChargeStationId string) ([]*RemoteStopTransactionRequest, error)
}
