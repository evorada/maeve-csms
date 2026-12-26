// SPDX-License-Identifier: Apache-2.0

package store

import (
	"context"
	"time"
)

// MonitoringType represents the type of variable monitoring
type MonitoringType string

var (
	MonitoringTypeUpperThreshold       MonitoringType = "UpperThreshold"
	MonitoringTypeLowerThreshold       MonitoringType = "LowerThreshold"
	MonitoringTypeDelta                MonitoringType = "Delta"
	MonitoringTypePeriodic             MonitoringType = "Periodic"
	MonitoringTypePeriodicClockAligned MonitoringType = "PeriodicClockAligned"
)

// The statuses of a monitor besides those of the answer of the charge station to
// SetVariableMonitoring (Rejected, UnknownComponent, UnknownVariable,
// UnsupportedMonitorType, Duplicate).
const (
	// VariableMonitoringPending is a monitor that the CSMS asked the charge station for and
	// that the charge station has not answered yet: it has no monitor id.
	VariableMonitoringPending = "Pending"
	// VariableMonitoringAccepted is a monitor that the charge station has.
	VariableMonitoringAccepted = "Accepted"
	// VariableMonitoringClearing is a monitor that the CSMS asked the charge station to
	// remove (ClearVariableMonitoring), until the charge station answers.
	VariableMonitoringClearing = "Clearing"
)

// The sources of a monitor.
const (
	// VariableMonitoringSourceCsms is a monitor that the CSMS asked for.
	VariableMonitoringSourceCsms = "csms"
	// VariableMonitoringSourceReport is a monitor that a report of the charge station named
	// (NotifyMonitoringReport).
	VariableMonitoringSourceReport = "report"
)

// VariableMonitoringConfig represents a monitoring configuration for a variable. Id is
// the key of the row in the store; MonitorId is the id that the charge station gave the
// monitor, nil until it accepted it. OrgId is the org of the charge station: the one it
// had when the monitor was written, changed by a transfer of the charge station (empty
// when the backend does not store it).
type VariableMonitoringConfig struct {
	Id                int
	OrgId             string
	ChargeStationId   string
	MonitorId         *int
	ComponentName     string
	ComponentInstance *string
	EvseId            *int
	ConnectorId       *int
	VariableName      string
	VariableInstance  *string
	MonitorType       MonitoringType
	Value             float64
	Severity          int
	Transaction       bool
	// Status is VariableMonitoringAccepted when empty.
	Status string
	// Source is VariableMonitoringSourceCsms when empty.
	Source string
	// CommandId is the command that asked the charge station for the monitor.
	CommandId *string
	CreatedAt time.Time
	UpdatedAt time.Time
}

// Normalized returns the monitor with the defaults of its status and its source.
func (c VariableMonitoringConfig) Normalized() VariableMonitoringConfig {
	if c.Status == "" {
		c.Status = VariableMonitoringAccepted
	}
	if c.Source == "" {
		c.Source = VariableMonitoringSourceCsms
	}
	return c
}

// ChargeStationEventCategory tells which kind of station message an event comes from
type ChargeStationEventCategory string

const (
	// ChargeStationEventCategoryDevice is a device model event (OCPP 2.0.1 NotifyEvent).
	// It is the category of an event that is stored without one.
	ChargeStationEventCategoryDevice ChargeStationEventCategory = "device"
	// ChargeStationEventCategorySecurity is a SecurityEventNotification
	ChargeStationEventCategorySecurity ChargeStationEventCategory = "security"
	// ChargeStationEventCategoryLogStatus is an OCPP 1.6 LogStatusNotification
	ChargeStationEventCategoryLogStatus ChargeStationEventCategory = "log_status"
)

// ChargeStationEvent represents an event reported by a charge station.
// Category is empty when the backend does not store it (Firestore). OrgId is the org of
// the charge station: the one it had when the event was stored, changed by a transfer of
// the charge station (empty when the backend does not store it). The fields from EventId
// on are those of an OCPP 2.0.1 NotifyEvent: EventType is its trigger, and Severity is
// the severity of the monitor that raised it, when the manager knows the monitor.
type ChargeStationEvent struct {
	Id                   int
	OrgId                string
	ChargeStationId      string
	Timestamp            time.Time
	EventType            string
	TechCode             *string
	TechInfo             *string
	EventData            *string
	ComponentId          *string
	VariableId           *string
	Cleared              bool
	Category             ChargeStationEventCategory
	EventId              *int
	Trigger              *string
	NotificationType     *string
	ActualValue          *string
	Severity             *int
	EvseId               *int
	ConnectorId          *int
	TransactionId        *string
	VariableMonitoringId *int
	CreatedAt            time.Time
}

// ChargeStationEventFilter says which events of a charge station a list takes; a field
// that is nil takes every event. From is inclusive, To exclusive. MaxSeverity takes the
// events whose severity is that number or lower (0 is the most severe); an event without
// a severity is left out.
type ChargeStationEventFilter struct {
	EventType   *string
	Trigger     *string
	From        *time.Time
	To          *time.Time
	MaxSeverity *int
}

// Empty reports whether the filter takes every event.
func (f ChargeStationEventFilter) Empty() bool {
	return f == ChargeStationEventFilter{}
}

// Takes reports whether the filter takes the event.
func (f ChargeStationEventFilter) Takes(e *ChargeStationEvent) bool {
	switch {
	case f.EventType != nil && e.EventType != *f.EventType,
		f.Trigger != nil && (e.Trigger == nil || *e.Trigger != *f.Trigger),
		f.From != nil && e.Timestamp.Before(*f.From),
		f.To != nil && !e.Timestamp.Before(*f.To),
		f.MaxSeverity != nil && (e.Severity == nil || *e.Severity > *f.MaxSeverity):
		return false
	}
	return true
}

// DeviceReport represents a device model report from a charge station
type DeviceReport struct {
	Id              int
	ChargeStationId string
	RequestId       int
	GeneratedAt     time.Time
	ReportType      *string
	ReportData      *string // JSON-encoded report data
	CreatedAt       time.Time
}

// VariableMonitoringStore defines the interface for managing variable monitoring
// configurations. The monitors of a charge station are kept per charge station: two
// charge stations can have a monitor with the same monitor id.
type VariableMonitoringStore interface {
	// SetVariableMonitoring stores a new monitor when config.Id is 0, and gives it its
	// Id; otherwise it replaces the monitor of the charge station with that Id
	// (ErrNotFound when there is none).
	SetVariableMonitoring(ctx context.Context, chargeStationId string, config *VariableMonitoringConfig) error
	// GetVariableMonitoring returns the monitor with the Id, nil when there is none.
	GetVariableMonitoring(ctx context.Context, chargeStationId string, monitorId int) (*VariableMonitoringConfig, error)
	// DeleteVariableMonitoring removes the monitor with the Id.
	DeleteVariableMonitoring(ctx context.Context, chargeStationId string, monitorId int) error
	ListVariableMonitoring(ctx context.Context, chargeStationId string, offset int, limit int) ([]*VariableMonitoringConfig, error)
	// GetVariableMonitoringByMonitorId returns the monitor that the charge station gave
	// the monitor id (ErrNotFound when there is none).
	GetVariableMonitoringByMonitorId(ctx context.Context, stationKey string, monitorId int) (*VariableMonitoringConfig, error)
	// UpsertReportedVariableMonitoring stores the monitors that the charge station says it
	// has, by their monitor id (which each must have): a monitor of the charge station
	// with the same monitor id is replaced, and keeps its CommandId when the config has
	// none. A config with an Id names the pending monitor (without a monitor id) that it
	// takes the place of, which is removed. Each config gets the Id of its row.
	UpsertReportedVariableMonitoring(ctx context.Context, stationKey string, configs []*VariableMonitoringConfig) error
	// ListVariableMonitoringByCommand returns the monitors of the charge station that the
	// command asked for, in the order in which they were stored.
	ListVariableMonitoringByCommand(ctx context.Context, stationKey, commandId string) ([]*VariableMonitoringConfig, error)
}

// ChargeStationEventStore defines the interface for managing charge station events
type ChargeStationEventStore interface {
	AddChargeStationEvent(ctx context.Context, chargeStationId string, event *ChargeStationEvent) error
	// ListChargeStationEvents returns a page of the events of the charge station that the
	// filter takes, and how many it takes. A backend that cannot filter answers
	// ErrNotImplemented for a filter that is not empty.
	ListChargeStationEvents(ctx context.Context, chargeStationId string, filter ChargeStationEventFilter, offset int, limit int) ([]*ChargeStationEvent, int, error)
}

// DeviceReportStore defines the interface for managing device reports
type DeviceReportStore interface {
	AddDeviceReport(ctx context.Context, chargeStationId string, report *DeviceReport) error
	ListDeviceReports(ctx context.Context, chargeStationId string, offset int, limit int) ([]*DeviceReport, int, error)
}
