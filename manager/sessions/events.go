// SPDX-License-Identifier: Apache-2.0

package sessions

import (
	"time"

	"github.com/thoughtworks/maeve-csms/manager/events"
	"github.com/thoughtworks/maeve-csms/manager/rating"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/tariffs"
)

// The session events of a transaction (session.started, session.updated,
// session.completed) are made here for every OCPP version, so that a session of OCPP 1.6
// and one of OCPP 2.0.1 give the same events. What the handlers of a version read from
// their messages (the readings of the energy register, the meter start) they give.

// EventOrgId returns the org of the session events of a transaction: the org that owns
// the transaction. A transaction keeps its org when its charge station moves to another
// org, so the events of a session that runs during the move still go to the org that the
// session belongs to.
//
// It is "" when the store gives the transaction no org: a store that does not keep the
// org of a transaction (Firestore), or the legacy org (store.LegacyOrgId), which is not
// an org of its own. The event then belongs to the org of the charge station, which the
// emitter resolves.
func EventOrgId(transaction *store.Transaction) string {
	if transaction == nil || transaction.OrgId == store.LegacyOrgId {
		return ""
	}
	return transaction.OrgId
}

// Started is what the session.started event of a transaction says.
type Started struct {
	StationKey string
	// TransactionId is the id that the transaction is stored with, OcppTransactionId the
	// id that the charge station knows it by.
	TransactionId     string
	OcppTransactionId string
	OcppVersion       string
	// Details are what was stored with the transaction when it started: its EVSE and
	// connector, its start (StartedAt is required), its meter start, its reservation and
	// the group of its token.
	Details   *store.TransactionDetails
	IdToken   string
	TokenType string
	// AuthStatus is the status of the token that the charge station got.
	AuthStatus string
	// OrgId is the org of the stored transaction (EventOrgId).
	OrgId string
	// Tariff is the tariff that was stored with the transaction; nil when it has none.
	Tariff *tariffs.Choice
}

// StartedEvent returns the session.started event of a transaction that started.
func StartedEvent(s Started) events.Event {
	var tariffId, tariffSource *string
	var tariffVersion *int
	if s.Tariff != nil {
		source := string(s.Tariff.Source)
		tariffSource = &source
		if s.Tariff.TariffId != "" {
			id, version := s.Tariff.TariffId, s.Tariff.Version
			tariffId, tariffVersion = &id, &version
		}
	}
	return events.Event{
		Type:         events.TypeSessionStarted,
		OrgId:        s.OrgId,
		StationKey:   s.StationKey,
		ResourceType: events.ResourceSession,
		ResourceId:   s.TransactionId,
		Actor:        events.StationActor(s.StationKey),
		Data: events.SessionStartedData{
			StationKey:        s.StationKey,
			StationId:         events.StationId(s.StationKey),
			TransactionId:     s.TransactionId,
			OcppTransactionId: s.OcppTransactionId,
			OcppVersion:       s.OcppVersion,
			EvseId:            s.Details.EvseId,
			ConnectorId:       s.Details.ConnectorId,
			IdToken:           s.IdToken,
			TokenType:         s.TokenType,
			IdTokenGroup:      s.Details.IdTokenGroup,
			AuthStatus:        s.AuthStatus,
			StartedAt:         s.Details.StartedAt.UTC(),
			MeterStartWh:      s.Details.MeterStartWh,
			ReservationId:     s.Details.ReservationId,
			TariffId:          tariffId,
			TariffVersion:     tariffVersion,
			TariffSource:      tariffSource,
		},
	}
}

// Readings are the newest readings of a connector in a message with meter values.
type Readings struct {
	SampledAt  time.Time // time of the newest meter value
	MeterWh    *int64    // energy register (Wh)
	PowerW     *float64  // active power imported (W)
	SocPercent *float64  // state of charge of the EV (%)
}

// Updated is what the session.updated event of a transaction that runs says.
type Updated struct {
	StationKey        string
	OcppTransactionId string
	// Transaction is the stored transaction, which gives the id and the org of the event.
	Transaction *store.Transaction
	// EvseId and ConnectorId are where the transaction runs.
	EvseId      *int
	ConnectorId *int
	Readings    Readings
	// EnergyWh is the energy that the transaction delivered by Readings.MeterWh; nil when
	// that is not known.
	EnergyWh *int64
	// Cost is the cost so far that was worked out with the message; nil when there is none.
	Cost *rating.Result
}

// UpdatedEvent returns the session.updated event of the meter values of a known
// transaction, in the org of the transaction (EventOrgId).
func UpdatedEvent(u Updated) events.Event {
	return events.Event{
		Type:         events.TypeSessionUpdated,
		OrgId:        EventOrgId(u.Transaction),
		StationKey:   u.StationKey,
		ResourceType: events.ResourceSession,
		ResourceId:   u.Transaction.TransactionId,
		Actor:        events.StationActor(u.StationKey),
		Data: events.SessionUpdatedData{
			StationKey:        u.StationKey,
			StationId:         events.StationId(u.StationKey),
			TransactionId:     u.Transaction.TransactionId,
			OcppTransactionId: u.OcppTransactionId,
			EvseId:            u.EvseId,
			ConnectorId:       u.ConnectorId,
			SampledAt:         u.Readings.SampledAt.UTC(),
			MeterWh:           u.Readings.MeterWh,
			EnergyWh:          u.EnergyWh,
			PowerW:            u.Readings.PowerW,
			SocPercent:        u.Readings.SocPercent,
			Cost:              EventCost(u.Cost),
		},
	}
}

// Completed is what the session.completed event of a transaction that ended says.
type Completed struct {
	StationKey        string
	OcppTransactionId string
	// Transaction is the transaction as it is stored with its end.
	Transaction *store.Transaction
	// MeterStartWh is the energy register at the start of the transaction; nil when it is
	// not known.
	MeterStartWh *int64
	// Stop is the end that the handler wrote: StoppedAt and StopReason are required,
	// MeterStopWh and EnergyWh may be nil. So a store that does not keep the details
	// (Firestore) still gives the event its stop.
	Stop *store.TransactionDetails
	// Cost is what the transaction costs; nil when that is not known.
	Cost *rating.Result
}

// CompletedEvent returns the session.completed event of an ended transaction, in the org
// of the transaction (EventOrgId). The stop comes from Completed.Stop, the rest from the
// stored transaction.
func CompletedEvent(c Completed) events.Event {
	transaction := c.Transaction
	stoppedAt := c.Stop.StoppedAt.UTC()
	data := events.SessionCompletedData{
		StationKey:        c.StationKey,
		StationId:         events.StationId(c.StationKey),
		TransactionId:     transaction.TransactionId,
		OcppTransactionId: c.OcppTransactionId,
		EvseId:            transaction.EvseId,
		ConnectorId:       transaction.ConnectorId,
		IdToken:           transaction.IdToken,
		TokenType:         transaction.TokenType,
		IdTokenGroup:      transaction.IdTokenGroup,
		StoppedAt:         stoppedAt,
		MeterStartWh:      c.MeterStartWh,
		MeterStopWh:       c.Stop.MeterStopWh,
		EnergyWh:          c.Stop.EnergyWh,
		StopReason:        *c.Stop.StopReason,
		Cost:              EventCost(c.Cost),
	}
	if transaction.StartedAt != nil {
		startedAt := transaction.StartedAt.UTC()
		data.StartedAt = &startedAt
		// a station clock that went backwards gives no duration
		if duration := int64(stoppedAt.Sub(startedAt) / time.Second); duration >= 0 {
			data.DurationS = &duration
		}
	}
	return events.Event{
		Type:         events.TypeSessionCompleted,
		OrgId:        EventOrgId(transaction),
		StationKey:   c.StationKey,
		ResourceType: events.ResourceSession,
		ResourceId:   transaction.TransactionId,
		Actor:        events.StationActor(c.StationKey),
		Data:         data,
	}
}
