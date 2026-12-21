// SPDX-License-Identifier: Apache-2.0

package ocpp201

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/thoughtworks/maeve-csms/manager/ocpp"
	"github.com/thoughtworks/maeve-csms/manager/ocpp/ocpp201"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
	"golang.org/x/exp/slog"
	"k8s.io/utils/clock"
)

// NotifyEventHandler stores each event of a NotifyEvent as an event of the charge station
// (category device): its trigger is its event type, and the severity of the monitor that
// raised it, when the store has the monitor, is its severity. The whole event is kept as
// its event data.
type NotifyEventHandler struct {
	Events store.ChargeStationEventStore
	// Monitoring gives the severity of the monitor of an event. Nil: events have none.
	Monitoring store.VariableMonitoringStore
	Clock      clock.PassiveClock
}

func (h NotifyEventHandler) HandleCall(ctx context.Context, chargeStationId string, request ocpp.Request) (response ocpp.Response, err error) {
	req := request.(*ocpp201.NotifyEventRequestJson)

	span := trace.SpanFromContext(ctx)
	span.SetAttributes(
		attribute.Int("notify_event.seq_no", req.SeqNo),
		attribute.Bool("notify_event.tbc", req.Tbc),
		attribute.String("notify_event.generated_at", req.GeneratedAt),
		attribute.Int("notify_event.event_count", len(req.EventData)),
	)

	for _, item := range req.EventData {
		event, err := h.event(ctx, chargeStationId, item)
		if err != nil {
			return nil, err
		}
		if err := h.Events.AddChargeStationEvent(ctx, chargeStationId, event); err != nil {
			return nil, fmt.Errorf("storing event %d: %w", item.EventId, err)
		}
	}

	return &ocpp201.NotifyEventResponseJson{}, nil
}

// event is the event of the charge station that the item of a NotifyEvent is.
func (h NotifyEventHandler) event(ctx context.Context, stationKey string, item ocpp201.EventDataType) (*store.ChargeStationEvent, error) {
	data, err := json.Marshal(item)
	if err != nil {
		return nil, fmt.Errorf("reading event %d: %w", item.EventId, err)
	}
	timestamp, err := time.Parse(time.RFC3339, item.Timestamp)
	if err != nil {
		timestamp = h.Clock.Now()
	}
	eventData := string(data)
	eventId := item.EventId
	trigger := string(item.Trigger)
	notificationType := string(item.EventNotificationType)
	actualValue := item.ActualValue
	event := &store.ChargeStationEvent{
		ChargeStationId:      stationKey,
		Timestamp:            timestamp,
		EventType:            trigger,
		TechCode:             item.TechCode,
		TechInfo:             item.TechInfo,
		EventData:            &eventData,
		ComponentId:          nameWithInstance(item.Component.Name, item.Component.Instance),
		VariableId:           nameWithInstance(item.Variable.Name, item.Variable.Instance),
		Cleared:              item.Cleared != nil && *item.Cleared,
		Category:             store.ChargeStationEventCategoryDevice,
		EventId:              &eventId,
		Trigger:              &trigger,
		NotificationType:     &notificationType,
		ActualValue:          &actualValue,
		TransactionId:        item.TransactionId,
		VariableMonitoringId: item.VariableMonitoringId,
	}
	if item.Component.Evse != nil {
		evseId := item.Component.Evse.Id
		event.EvseId = &evseId
		event.ConnectorId = item.Component.Evse.ConnectorId
	}
	if item.VariableMonitoringId != nil && h.Monitoring != nil {
		event.Severity = h.severity(ctx, stationKey, *item.VariableMonitoringId)
	}
	return event, nil
}

// severity is the severity of the monitor of the charge station, nil when the store has
// no such monitor. An event is stored without one when the monitor cannot be looked up.
func (h NotifyEventHandler) severity(ctx context.Context, stationKey string, monitorId int) *int {
	monitor, err := h.Monitoring.GetVariableMonitoringByMonitorId(ctx, stationKey, monitorId)
	switch {
	case errors.Is(err, store.ErrNotFound), errors.Is(err, store.ErrNotImplemented):
		return nil
	case err != nil:
		slog.Warn("looking up the monitor of an event, the event is stored without its severity", "chargeStationId", stationKey,
			"monitorId", monitorId, "err", err)
		return nil
	}
	severity := monitor.Severity
	return &severity
}

// nameWithInstance is the name of a component or a variable followed by its instance, if
// it has one: name;instance.
func nameWithInstance(name string, instance *string) *string {
	if instance != nil && *instance != "" {
		name += ";" + *instance
	}
	return &name
}
