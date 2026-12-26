// SPDX-License-Identifier: Apache-2.0

package postgres

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/thoughtworks/maeve-csms/manager/store"
)

// Variable Monitoring

func (s *Store) SetVariableMonitoring(ctx context.Context, chargeStationId string, config *store.VariableMonitoringConfig) error {
	c := config.Normalized()
	commandId, err := optionalCommandId(c.CommandId)
	if err != nil {
		return fmt.Errorf("failed to set variable monitoring: %w", err)
	}
	if c.Id != 0 {
		row, err := s.writeQueries(ctx).UpdateVariableMonitoring(ctx, UpdateVariableMonitoringParams{
			ChargeStationID:   chargeStationId,
			ID:                int32(c.Id),
			MonitorID:         toNullInt32(c.MonitorId),
			ComponentName:     c.ComponentName,
			ComponentInstance: toPgText(c.ComponentInstance),
			EvseID:            toNullInt32(c.EvseId),
			ConnectorID:       toNullInt32(c.ConnectorId),
			VariableName:      c.VariableName,
			VariableInstance:  toPgText(c.VariableInstance),
			MonitorType:       string(c.MonitorType),
			Value:             c.Value,
			Severity:          int32(c.Severity),
			Transaction:       c.Transaction,
			Status:            c.Status,
			Source:            c.Source,
			CommandID:         commandId,
		})
		if errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("variable monitoring %d of %s: %w", c.Id, chargeStationId, store.ErrNotFound)
		}
		if err != nil {
			return fmt.Errorf("failed to set variable monitoring: %w", err)
		}
		config.CreatedAt, config.UpdatedAt = row.CreatedAt.Time, row.UpdatedAt.Time
		return nil
	}

	row, err := s.writeQueries(ctx).InsertVariableMonitoring(ctx, InsertVariableMonitoringParams{
		ChargeStationID:   chargeStationId,
		MonitorID:         toNullInt32(c.MonitorId),
		ComponentName:     c.ComponentName,
		ComponentInstance: toPgText(c.ComponentInstance),
		EvseID:            toNullInt32(c.EvseId),
		ConnectorID:       toNullInt32(c.ConnectorId),
		VariableName:      c.VariableName,
		VariableInstance:  toPgText(c.VariableInstance),
		MonitorType:       string(c.MonitorType),
		Value:             c.Value,
		Severity:          int32(c.Severity),
		Transaction:       c.Transaction,
		Status:            c.Status,
		Source:            c.Source,
		CommandID:         commandId,
	})
	if err != nil {
		return fmt.Errorf("failed to set variable monitoring: %w", err)
	}
	config.Id, config.CreatedAt, config.UpdatedAt = int(row.ID), row.CreatedAt.Time, row.UpdatedAt.Time
	return nil
}

func (s *Store) GetVariableMonitoring(ctx context.Context, chargeStationId string, monitorId int) (*store.VariableMonitoringConfig, error) {
	row, err := s.readQueries(ctx).GetVariableMonitoring(ctx, GetVariableMonitoringParams{
		ChargeStationID: chargeStationId,
		ID:              int32(monitorId),
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil
		}
		return nil, fmt.Errorf("failed to get variable monitoring: %w", err)
	}
	return variableMonitoringFromRow(row), nil
}

// GetVariableMonitoringByMonitorId reads from the primary: a station can answer before a read
// replica has the row.
func (s *Store) GetVariableMonitoringByMonitorId(ctx context.Context, stationKey string, monitorId int) (*store.VariableMonitoringConfig, error) {
	row, err := s.writeQueries(ctx).GetVariableMonitoringByMonitorId(ctx, GetVariableMonitoringByMonitorIdParams{
		ChargeStationID: stationKey,
		MonitorID:       pgtype.Int4{Int32: int32(monitorId), Valid: true},
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, fmt.Errorf("monitor %d of %s: %w", monitorId, stationKey, store.ErrNotFound)
	}
	if err != nil {
		return nil, fmt.Errorf("get monitor %d of %s: %w", monitorId, stationKey, err)
	}
	return variableMonitoringFromRow(row), nil
}

func (s *Store) UpsertReportedVariableMonitoring(ctx context.Context, stationKey string, configs []*store.VariableMonitoringConfig) error {
	for _, config := range configs {
		if config.MonitorId == nil {
			return fmt.Errorf("upsert monitors of %s: a monitor without a monitor id", stationKey)
		}
		if _, err := optionalCommandId(config.CommandId); err != nil {
			return fmt.Errorf("upsert monitors of %s: %w", stationKey, err)
		}
	}
	return s.RunInTx(ctx, func(ctx context.Context) error {
		q := s.writeQueries(ctx)
		for _, config := range configs {
			c := config.Normalized()
			if c.Id != 0 {
				if err := q.DeletePendingVariableMonitoring(ctx, DeletePendingVariableMonitoringParams{
					ChargeStationID: stationKey, ID: int32(c.Id),
				}); err != nil {
					return fmt.Errorf("upsert monitors of %s: removing the pending monitor %d: %w", stationKey, c.Id, err)
				}
			}
			commandId, _ := optionalCommandId(c.CommandId)
			row, err := q.UpsertReportedVariableMonitoring(ctx, UpsertReportedVariableMonitoringParams{
				ChargeStationID:   stationKey,
				MonitorID:         toNullInt32(c.MonitorId),
				ComponentName:     c.ComponentName,
				ComponentInstance: toPgText(c.ComponentInstance),
				EvseID:            toNullInt32(c.EvseId),
				ConnectorID:       toNullInt32(c.ConnectorId),
				VariableName:      c.VariableName,
				VariableInstance:  toPgText(c.VariableInstance),
				MonitorType:       string(c.MonitorType),
				Value:             c.Value,
				Severity:          int32(c.Severity),
				Transaction:       c.Transaction,
				Status:            c.Status,
				Source:            c.Source,
				CommandID:         commandId,
			})
			if err != nil {
				return fmt.Errorf("upsert monitor %d of %s: %w", *c.MonitorId, stationKey, err)
			}
			config.Id, config.CreatedAt, config.UpdatedAt = int(row.ID), row.CreatedAt.Time, row.UpdatedAt.Time
		}
		return nil
	})
}

// ListVariableMonitoringByCommand reads from the primary: a station can answer before a read
// replica has the row.
func (s *Store) ListVariableMonitoringByCommand(ctx context.Context, stationKey, command string) ([]*store.VariableMonitoringConfig, error) {
	id, ok := commandId(command)
	if !ok {
		return []*store.VariableMonitoringConfig{}, nil
	}
	rows, err := s.writeQueries(ctx).ListVariableMonitoringByCommand(ctx, ListVariableMonitoringByCommandParams{
		ChargeStationID: stationKey, CommandID: id,
	})
	if err != nil {
		return nil, fmt.Errorf("list monitors of command %s of %s: %w", command, stationKey, err)
	}
	results := make([]*store.VariableMonitoringConfig, 0, len(rows))
	for _, row := range rows {
		results = append(results, variableMonitoringFromRow(row))
	}
	return results, nil
}

// optionalCommandId converts the id of a command to pgtype.UUID; nil is NULL.
func optionalCommandId(id *string) (pgtype.UUID, error) {
	if id == nil {
		return pgtype.UUID{}, nil
	}
	u, ok := commandId(*id)
	if !ok {
		return pgtype.UUID{}, fmt.Errorf("the command id %q is not a UUID", *id)
	}
	return u, nil
}

func variableMonitoringFromRow(row VariableMonitoring) *store.VariableMonitoringConfig {
	result := &store.VariableMonitoringConfig{
		Id:                int(row.ID),
		OrgId:             uuidString(row.OrgID),
		ChargeStationId:   row.ChargeStationID,
		MonitorId:         fromNullInt32(row.MonitorID),
		ComponentName:     row.ComponentName,
		ComponentInstance: fromPgText(row.ComponentInstance),
		EvseId:            fromNullInt32(row.EvseID),
		ConnectorId:       fromNullInt32(row.ConnectorID),
		VariableName:      row.VariableName,
		VariableInstance:  fromPgText(row.VariableInstance),
		MonitorType:       store.MonitoringType(row.MonitorType),
		Value:             row.Value,
		Severity:          int(row.Severity),
		Transaction:       row.Transaction,
		Status:            row.Status,
		Source:            row.Source,
		CreatedAt:         row.CreatedAt.Time,
		UpdatedAt:         row.UpdatedAt.Time,
	}
	if row.CommandID.Valid {
		id := uuidString(row.CommandID)
		result.CommandId = &id
	}
	return result
}

func (s *Store) DeleteVariableMonitoring(ctx context.Context, chargeStationId string, monitorId int) error {
	err := s.writeQueries(ctx).DeleteVariableMonitoring(ctx, DeleteVariableMonitoringParams{
		ChargeStationID: chargeStationId,
		ID:              int32(monitorId),
	})
	if err != nil {
		return fmt.Errorf("failed to delete variable monitoring: %w", err)
	}
	return nil
}

func (s *Store) ListVariableMonitoring(ctx context.Context, chargeStationId string, offset int, limit int) ([]*store.VariableMonitoringConfig, error) {
	rows, err := s.readQueries(ctx).ListVariableMonitoring(ctx, ListVariableMonitoringParams{
		ChargeStationID: chargeStationId,
		Limit:           int32(limit),
		Offset:          int32(offset),
	})
	if err != nil {
		return nil, fmt.Errorf("failed to list variable monitoring: %w", err)
	}
	results := make([]*store.VariableMonitoringConfig, 0, len(rows))
	for _, row := range rows {
		results = append(results, variableMonitoringFromRow(row))
	}
	return results, nil
}

// Charge Station Events

func (s *Store) AddChargeStationEvent(ctx context.Context, chargeStationId string, event *store.ChargeStationEvent) error {
	category := event.Category
	if category == "" {
		category = store.ChargeStationEventCategoryDevice
	}
	row, err := s.writeQueries(ctx).InsertChargeStationEvent(ctx, InsertChargeStationEventParams{
		ChargeStationID:      chargeStationId,
		Timestamp:            pgtype.Timestamptz{Time: event.Timestamp, Valid: true},
		EventType:            event.EventType,
		TechCode:             toPgText(event.TechCode),
		TechInfo:             toPgText(event.TechInfo),
		EventData:            toPgText(event.EventData),
		ComponentID:          toPgText(event.ComponentId),
		VariableID:           toPgText(event.VariableId),
		Cleared:              event.Cleared,
		Category:             string(category),
		EventID:              toNullInt32(event.EventId),
		Trigger:              toPgText(event.Trigger),
		NotificationType:     toPgText(event.NotificationType),
		ActualValue:          toPgText(event.ActualValue),
		Severity:             toNullInt32(event.Severity),
		EvseID:               toNullInt32(event.EvseId),
		ConnectorID:          toNullInt32(event.ConnectorId),
		TransactionID:        toPgText(event.TransactionId),
		VariableMonitoringID: toNullInt32(event.VariableMonitoringId),
	})
	if err != nil {
		return fmt.Errorf("failed to insert charge station event: %w", err)
	}
	event.Id = int(row.ID)
	return nil
}

func (s *Store) ListChargeStationEvents(ctx context.Context, chargeStationId string, filter store.ChargeStationEventFilter, offset int, limit int) ([]*store.ChargeStationEvent, int, error) {
	count, err := s.readQueries(ctx).CountChargeStationEvents(ctx, CountChargeStationEventsParams{
		ChargeStationID: chargeStationId,
		EventType:       toPgText(filter.EventType),
		Trigger:         toPgText(filter.Trigger),
		FromTime:        toNullTimestamptz(filter.From),
		ToTime:          toNullTimestamptz(filter.To),
		MaxSeverity:     toNullInt32(filter.MaxSeverity),
	})
	if err != nil {
		return nil, 0, fmt.Errorf("failed to count events: %w", err)
	}

	rows, err := s.readQueries(ctx).ListChargeStationEvents(ctx, ListChargeStationEventsParams{
		ChargeStationID: chargeStationId,
		EventType:       toPgText(filter.EventType),
		Trigger:         toPgText(filter.Trigger),
		FromTime:        toNullTimestamptz(filter.From),
		ToTime:          toNullTimestamptz(filter.To),
		MaxSeverity:     toNullInt32(filter.MaxSeverity),
		Lim:             int32(limit),
		Off:             int32(offset),
	})
	if err != nil {
		return nil, 0, fmt.Errorf("failed to list events: %w", err)
	}

	results := make([]*store.ChargeStationEvent, 0, len(rows))
	for _, row := range rows {
		results = append(results, &store.ChargeStationEvent{
			Id:                   int(row.ID),
			OrgId:                uuidString(row.OrgID),
			ChargeStationId:      row.ChargeStationID,
			Timestamp:            row.Timestamp.Time,
			EventType:            row.EventType,
			TechCode:             fromPgText(row.TechCode),
			TechInfo:             fromPgText(row.TechInfo),
			EventData:            fromPgText(row.EventData),
			ComponentId:          fromPgText(row.ComponentID),
			VariableId:           fromPgText(row.VariableID),
			Cleared:              row.Cleared,
			Category:             store.ChargeStationEventCategory(row.Category),
			EventId:              fromNullInt32(row.EventID),
			Trigger:              fromPgText(row.Trigger),
			NotificationType:     fromPgText(row.NotificationType),
			ActualValue:          fromPgText(row.ActualValue),
			Severity:             fromNullInt32(row.Severity),
			EvseId:               fromNullInt32(row.EvseID),
			ConnectorId:          fromNullInt32(row.ConnectorID),
			TransactionId:        fromPgText(row.TransactionID),
			VariableMonitoringId: fromNullInt32(row.VariableMonitoringID),
			CreatedAt:            row.CreatedAt.Time,
		})
	}
	return results, int(count), nil
}

// Device Reports

func (s *Store) AddDeviceReport(ctx context.Context, chargeStationId string, report *store.DeviceReport) error {
	var reportType pgtype.Text
	if report.ReportType != nil {
		reportType = pgtype.Text{String: *report.ReportType, Valid: true}
	}

	var reportData []byte
	if report.ReportData != nil {
		reportData = []byte(*report.ReportData)
	}

	id, err := s.writeQueries(ctx).InsertDeviceReport(ctx, InsertDeviceReportParams{
		ChargeStationID: chargeStationId,
		RequestID:       int32(report.RequestId),
		GeneratedAt:     pgtype.Timestamptz{Time: report.GeneratedAt, Valid: true},
		ReportType:      reportType,
		ReportData:      reportData,
	})
	if err != nil {
		return fmt.Errorf("failed to insert device report: %w", err)
	}
	report.Id = int(id)
	return nil
}

func (s *Store) ListDeviceReports(ctx context.Context, chargeStationId string, offset int, limit int) ([]*store.DeviceReport, int, error) {
	count, err := s.readQueries(ctx).CountDeviceReports(ctx, chargeStationId)
	if err != nil {
		return nil, 0, fmt.Errorf("failed to count device reports: %w", err)
	}

	rows, err := s.readQueries(ctx).ListDeviceReports(ctx, ListDeviceReportsParams{
		ChargeStationID: chargeStationId,
		Limit:           int32(limit),
		Offset:          int32(offset),
	})
	if err != nil {
		return nil, 0, fmt.Errorf("failed to list device reports: %w", err)
	}

	var results []*store.DeviceReport
	for _, row := range rows {
		result := &store.DeviceReport{
			Id:              int(row.ID),
			ChargeStationId: row.ChargeStationID,
			RequestId:       int(row.RequestID),
		}
		if row.GeneratedAt.Valid {
			result.GeneratedAt = row.GeneratedAt.Time
		}
		if row.ReportType.Valid {
			result.ReportType = &row.ReportType.String
		}
		if row.ReportData != nil {
			reportData := string(row.ReportData)
			result.ReportData = &reportData
		}
		if row.CreatedAt.Valid {
			result.CreatedAt = row.CreatedAt.Time
		}
		results = append(results, result)
	}

	if results == nil {
		return []*store.DeviceReport{}, int(count), nil
	}
	return results, int(count), nil
}
