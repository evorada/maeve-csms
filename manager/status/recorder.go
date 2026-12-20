// SPDX-License-Identifier: Apache-2.0

// Package status keeps what the charge stations report about their connectors and their
// connections: the current status of each connector, the history of its changes and of
// the connections of the station (Recorder), the availability that the history shows
// (ConnectorAvailability) and the retention of the history (Retention).
package status

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"go.opentelemetry.io/otel/trace"
	"golang.org/x/exp/slog"
	"k8s.io/utils/clock"

	"github.com/thoughtworks/maeve-csms/manager/events"
	"github.com/thoughtworks/maeve-csms/manager/msglog"
	"github.com/thoughtworks/maeve-csms/manager/store"
)

const (
	// MaxStationClockBehind is how far in the past the time that a charge station gives
	// for a status may be for the history to take it: a station that was offline sends
	// its queued notifications with their real times when it is back.
	MaxStationClockBehind = 24 * time.Hour
	// MaxStationClockAhead is how far in the future that time may be.
	MaxStationClockAhead = 5 * time.Minute
)

// ConnectorStatusUpdate is a status that a charge station reported for one of its
// connectors, or for itself (connector 0).
type ConnectorStatusUpdate struct {
	// EvseId is the OCPP 2.0.1 EVSE of the connector; 0 for OCPP 1.6, which has no EVSEs.
	EvseId           int
	ConnectorId      int
	Status           store.ConnectorStatusType
	ErrorCode        store.ConnectorErrorCode
	Info             *string
	VendorId         *string
	VendorErrorCode  *string
	StationTimestamp *time.Time // the time that the charge station gave, when it gave one
}

// Recorder stores what the charge stations report about their connectors and what the
// gateways report about their connections.
//
// The current status of a connector is written for every report. When the status, the
// error code or the vendor error code is another one than before, the report is a change:
// it gets an entry in the status history and a connector.status_changed event. The
// current status, the entry and the event are written in one transaction, so that they do
// not drift apart: with a store that has transactions either all of them are stored or
// none is.
//
// An entry belongs to the org that owns the charge station when it is recorded (Orgs). A
// station that no org owns has no history: its current status and its events are written
// all the same. So are those of every station when the store keeps no history (History is
// nil, or the store answers store.ErrNotImplemented).
//
// A Recorder must not be copied after first use.
type Recorder struct {
	Status store.StatusStore
	// History is nil when no history is kept.
	History store.StatusHistoryStore
	// Orgs gives the org that owns a charge station; nil when no history is kept.
	Orgs msglog.OrgResolver
	// Clock is nil for the real clock.
	Clock clock.PassiveClock
	// Events receives connector.status_changed.
	Events events.Emitter
	// Tx runs the writes of a report in one transaction.
	Tx store.Transactor

	// notKept logs, once, that the store keeps no status history.
	notKept sync.Once
}

// RecordConnectorStatus writes the current status of a connector and, when the report is
// a change, its entry in the history and its event. It returns whether it was a change.
//
// The time of the entry is the time that the station gave, when it gave one that is at
// most MaxStationClockBehind before and MaxStationClockAhead after the time of the
// manager, and otherwise the time of the manager: the clocks of the stations can be wrong.
func (r *Recorder) RecordConnectorStatus(ctx context.Context, stationKey string, u ConnectorStatusUpdate) (changed bool, err error) {
	now := r.now()
	current := &store.ConnectorStatus{
		ChargeStationId: stationKey,
		EvseId:          u.EvseId,
		ConnectorId:     u.ConnectorId,
		Status:          u.Status,
		ErrorCode:       u.ErrorCode,
		Info:            u.Info,
		Timestamp:       u.StationTimestamp,
		VendorErrorCode: u.VendorErrorCode,
		VendorId:        u.VendorId,
		UpdatedAt:       now,
	}

	err = r.Tx.RunInTx(ctx, func(ctx context.Context) error {
		previous := r.previousStatus(ctx, stationKey, u.EvseId, u.ConnectorId)
		if err := r.Status.SetConnectorStatus(ctx, stationKey, u.ConnectorId, current); err != nil {
			return err
		}
		changed = statusChanged(previous, current)
		if !changed {
			return nil
		}
		if err := r.appendConnectorStatus(ctx, stationKey, u, now); err != nil {
			return err
		}
		return r.Events.Emit(ctx, connectorStatusChangedEvent(stationKey, u.EvseId, current, previous, now))
	})
	if err != nil {
		return false, err
	}
	return changed, nil
}

// RecordConnectivity writes the entry of a connection of a charge station that opened
// (connected) or closed at at. It is for the changes only: a station that is connected
// and connects again has no new entry to get. The entry is written in the transaction
// that ctx carries, with the change that it is about.
//
// A nil Recorder records nothing.
func (r *Recorder) RecordConnectivity(ctx context.Context, stationKey string, connected bool, at time.Time) error {
	if r == nil {
		return nil
	}
	status := store.ConnectivityDisconnected
	if connected {
		status = store.ConnectivityConnected
	}
	now := r.now()
	if at.IsZero() {
		at = now
	}
	return r.appendHistory(ctx, &store.StatusHistoryEntry{
		StationKey:  stationKey,
		Kind:        store.StatusHistoryKindConnectivity,
		Status:      status,
		EffectiveAt: at,
		RecordedAt:  now,
	})
}

// appendConnectorStatus writes the entry of a change of a connector.
func (r *Recorder) appendConnectorStatus(ctx context.Context, stationKey string, u ConnectorStatusUpdate, now time.Time) error {
	entry := &store.StatusHistoryEntry{
		StationKey:       stationKey,
		EvseId:           u.EvseId,
		ConnectorId:      u.ConnectorId,
		Kind:             store.StatusHistoryKindConnector,
		Status:           string(u.Status),
		Info:             u.Info,
		VendorId:         u.VendorId,
		VendorErrorCode:  u.VendorErrorCode,
		StationTimestamp: u.StationTimestamp,
		EffectiveAt:      EffectiveAt(now, u.StationTimestamp),
		RecordedAt:       now,
	}
	if u.ErrorCode != "" {
		errorCode := string(u.ErrorCode)
		entry.ErrorCode = &errorCode
	}
	return r.appendHistory(ctx, entry)
}

// appendHistory writes an entry under the org that owns its station now. It writes
// nothing, and returns no error, when no history is kept, when no org owns the station
// and for an entry that the history cannot hold (a connector id that is negative, say):
// what a station reports is handled whether it has a history or not. Any other error is
// returned: the history could not be written, so what it belongs to must not be either.
func (r *Recorder) appendHistory(ctx context.Context, entry *store.StatusHistoryEntry) error {
	if r.History == nil || r.Orgs == nil {
		return nil
	}
	orgId, err := r.Orgs.OrgIdForStationKey(ctx, entry.StationKey)
	if errors.Is(err, msglog.ErrUnknownOrg) {
		slog.Debug("no status history: no org owns the charge station", slog.String("station", entry.StationKey),
			slog.String("kind", string(entry.Kind)), slog.String("status", entry.Status))
		return nil
	}
	if err != nil {
		return fmt.Errorf("status history: org of charge station %s: %w", entry.StationKey, err)
	}
	entry.OrgId = orgId
	if err := store.CheckStatusHistoryEntry(entry); err != nil {
		slog.Warn("no status history: the entry cannot be stored", slog.String("station", entry.StationKey),
			slog.String("kind", string(entry.Kind)), "err", err)
		return nil
	}

	err = r.History.AppendStatusHistory(ctx, entry)
	if errors.Is(err, store.ErrNotImplemented) {
		r.notKept.Do(func() {
			slog.Warn("the status history is not kept: the storage does not implement it")
		})
		return nil
	}
	if err != nil {
		return fmt.Errorf("status history of charge station %s: %w", entry.StationKey, err)
	}
	return nil
}

// previousStatus returns the stored status of a connector, or nil when it has none. When
// it cannot be read, the report is taken as a change: the status is stored all the same,
// and its event has no previous status.
func (r *Recorder) previousStatus(ctx context.Context, stationKey string, evseId, connectorId int) *store.ConnectorStatus {
	previous, err := r.Status.GetEvseConnectorStatus(ctx, stationKey, evseId, connectorId)
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	if err != nil {
		slog.Warn("cannot read the previous status of the connector", slog.String("chargeStationId", stationKey),
			slog.Int("evseId", evseId), slog.Int("connectorId", connectorId), "err", err)
		trace.SpanFromContext(ctx).RecordError(err)
		return nil
	}
	return previous
}

func (r *Recorder) now() time.Time {
	if r.Clock == nil {
		return time.Now()
	}
	return r.Clock.Now()
}

// statusChanged reports whether current is another status than previous: there was none,
// or the status, the error code or the vendor error code differs. A vendor error code
// that is missing is the same as an empty one.
func statusChanged(previous, current *store.ConnectorStatus) bool {
	if previous == nil {
		return true
	}
	return previous.Status != current.Status ||
		previous.ErrorCode != current.ErrorCode ||
		textOf(previous.VendorErrorCode) != textOf(current.VendorErrorCode)
}

func textOf(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// EffectiveAt is the time that the history gives a status that the manager received at
// now: the time that the station gave, when it gave one that is plausible (at most
// MaxStationClockBehind before now and MaxStationClockAhead after it), else now.
func EffectiveAt(now time.Time, stationTimestamp *time.Time) time.Time {
	if stationTimestamp == nil || stationTimestamp.IsZero() {
		return now
	}
	if stationTimestamp.Before(now.Add(-MaxStationClockBehind)) || stationTimestamp.After(now.Add(MaxStationClockAhead)) {
		return now
	}
	return *stationTimestamp
}

// connectorStatusChangedEvent is the connector.status_changed event of a stored status.
// Its timestamp is the time of the station, else the time the report was received.
func connectorStatusChangedEvent(stationKey string, evseId int, status, previous *store.ConnectorStatus, receivedAt time.Time) events.Event {
	timestamp := receivedAt
	if status.Timestamp != nil {
		timestamp = *status.Timestamp
	}
	resourceId := events.EvseConnectorResourceId(stationKey, evseId, status.ConnectorId)
	if evseId == 0 {
		// OCPP 1.6 has no EVSEs: the connector id is used for both
		evseId = status.ConnectorId
		resourceId = events.ConnectorResourceId(stationKey, status.ConnectorId)
	}
	data := events.ConnectorStatusChangedData{
		StationKey:      stationKey,
		StationId:       events.StationId(stationKey),
		EvseId:          evseId,
		ConnectorId:     status.ConnectorId,
		Status:          string(status.Status),
		ErrorCode:       string(status.ErrorCode),
		Info:            status.Info,
		VendorId:        status.VendorId,
		VendorErrorCode: status.VendorErrorCode,
		Timestamp:       timestamp.UTC(),
	}
	if previous != nil {
		data.PreviousStatus = string(previous.Status)
	}
	return events.Event{
		Type:         events.TypeConnectorStatusChanged,
		StationKey:   stationKey,
		ResourceType: events.ResourceConnector,
		ResourceId:   resourceId,
		Actor:        events.StationActor(stationKey),
		Data:         data,
	}
}
