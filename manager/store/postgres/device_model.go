// SPDX-License-Identifier: Apache-2.0

package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/thoughtworks/maeve-csms/manager/store"
)

// deviceModelRow is a variable as UpsertDeviceModelVariables reads it from its JSON array.
type deviceModelRow struct {
	ComponentName      string     `json:"component_name"`
	ComponentInstance  *string    `json:"component_instance"`
	EvseId             *int       `json:"evse_id"`
	ConnectorId        *int       `json:"connector_id"`
	VariableName       string     `json:"variable_name"`
	VariableInstance   *string    `json:"variable_instance"`
	AttributeType      string     `json:"attribute_type"`
	Value              *string    `json:"value"`
	Mutability         *string    `json:"mutability"`
	Persistent         *bool      `json:"persistent"`
	Constant           *bool      `json:"constant"`
	DataType           *string    `json:"data_type"`
	Unit               *string    `json:"unit"`
	MinLimit           *float64   `json:"min_limit"`
	MaxLimit           *float64   `json:"max_limit"`
	ValuesList         *string    `json:"values_list"`
	SupportsMonitoring *bool      `json:"supports_monitoring"`
	Source             string     `json:"source"`
	ReportRequestId    *int       `json:"report_request_id"`
	ValueStatus        *string    `json:"value_status"`
	UpdatedAt          *time.Time `json:"updated_at"`
}

func (s *Store) UpsertDeviceModelVariables(ctx context.Context, orgId, stationKey string, vars []*store.DeviceModelVariable) error {
	org, err := pgUUID(orgId)
	if err != nil {
		return fmt.Errorf("upsert device model variables: invalid org id %q: %w", orgId, err)
	}
	storable, err := store.StorableDeviceModelVariables(vars)
	if err != nil {
		return fmt.Errorf("upsert device model variables of %s: %w", stationKey, err)
	}
	if len(storable) == 0 {
		return nil
	}
	now := time.Now().UTC()
	rows := make([]deviceModelRow, len(storable))
	for i, v := range storable {
		updatedAt := now
		if !v.UpdatedAt.IsZero() {
			updatedAt = v.UpdatedAt.UTC()
		}
		rows[i] = deviceModelRow{
			ComponentName: v.ComponentName, ComponentInstance: v.ComponentInstance, EvseId: v.EvseId,
			ConnectorId: v.ConnectorId, VariableName: v.VariableName, VariableInstance: v.VariableInstance,
			AttributeType: string(v.AttributeType), Value: v.Value, Mutability: v.Mutability,
			Persistent: v.Persistent, Constant: v.Constant, DataType: v.DataType, Unit: v.Unit,
			MinLimit: v.MinLimit, MaxLimit: v.MaxLimit, ValuesList: v.ValuesList,
			SupportsMonitoring: v.SupportsMonitoring, Source: v.Source, ReportRequestId: v.ReportRequestId,
			ValueStatus: v.ValueStatus, UpdatedAt: &updatedAt,
		}
	}
	data, err := json.Marshal(rows)
	if err != nil {
		return fmt.Errorf("upsert device model variables of %s: %w", stationKey, err)
	}
	err = s.writeQueries(ctx).UpsertDeviceModelVariables(ctx, UpsertDeviceModelVariablesParams{
		OrgID: org, StationKey: stationKey, Rows: data,
	})
	if err != nil {
		return fmt.Errorf("upsert device model variables of %s: %w", stationKey, err)
	}
	return nil
}

func (s *Store) ListDeviceModelVariables(ctx context.Context, stationKey string, f store.DeviceModelFilter) ([]*store.DeviceModelVariable, int, error) {
	evseId, err := optionalInt4(f.EvseId)
	if err != nil {
		return nil, 0, fmt.Errorf("list device model variables of %s: %w", stationKey, err)
	}
	offset, err := safeIntToInt32(max(f.Offset, 0))
	if err != nil {
		return nil, 0, fmt.Errorf("list device model variables of %s: %w", stationKey, err)
	}
	var limit pgtype.Int4
	if f.Limit > 0 {
		n, err := safeIntToInt32(f.Limit)
		if err != nil {
			return nil, 0, fmt.Errorf("list device model variables of %s: %w", stationKey, err)
		}
		limit = pgtype.Int4{Int32: n, Valid: true}
	}
	q := s.readQueries(ctx)
	rows, err := q.ListDeviceModelVariables(ctx, ListDeviceModelVariablesParams{
		StationKey: stationKey, ComponentName: textFromString(f.ComponentName),
		VariableName: textFromString(f.VariableName), EvseID: evseId, SkipRows: offset, MaxRows: limit,
	})
	if err != nil {
		return nil, 0, fmt.Errorf("list device model variables of %s: %w", stationKey, err)
	}
	total, err := q.CountDeviceModelVariables(ctx, CountDeviceModelVariablesParams{
		StationKey: stationKey, ComponentName: textFromString(f.ComponentName),
		VariableName: textFromString(f.VariableName), EvseID: evseId,
	})
	if err != nil {
		return nil, 0, fmt.Errorf("count device model variables of %s: %w", stationKey, err)
	}
	out := make([]*store.DeviceModelVariable, len(rows))
	for i := range rows {
		out[i] = toStoreDeviceModelVariable(&rows[i])
	}
	return out, int(total), nil
}

func (s *Store) GetDeviceModelVariable(ctx context.Context, stationKey string, key store.DeviceModelKey) (*store.DeviceModelVariable, error) {
	key = key.Normalized()
	evseId, err := optionalInt4(key.EvseId)
	if err != nil {
		return nil, fmt.Errorf("get device model variable %s of %s: %w", key, stationKey, err)
	}
	connectorId, err := optionalInt4(key.ConnectorId)
	if err != nil {
		return nil, fmt.Errorf("get device model variable %s of %s: %w", key, stationKey, err)
	}
	row, err := s.readQueries(ctx).GetDeviceModelVariable(ctx, GetDeviceModelVariableParams{
		StationKey: stationKey, ComponentName: key.ComponentName,
		ComponentInstance: textFromString(key.ComponentInstance), EvseID: evseId, ConnectorID: connectorId,
		VariableName: key.VariableName, VariableInstance: textFromString(key.VariableInstance),
		AttributeType: string(key.AttributeType),
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, fmt.Errorf("device model variable %s of %s: %w", key, stationKey, store.ErrNotFound)
	}
	if err != nil {
		return nil, fmt.Errorf("get device model variable %s of %s: %w", key, stationKey, err)
	}
	return toStoreDeviceModelVariable(&row), nil
}

func (s *Store) DeleteDeviceModelVariablesNotInReport(ctx context.Context, stationKey string, requestId int) (int64, error) {
	id, err := safeIntToInt32(requestId)
	if err != nil {
		return 0, fmt.Errorf("delete device model variables of %s: %w", stationKey, err)
	}
	removed, err := s.writeQueries(ctx).DeleteDeviceModelVariablesNotInReport(ctx, DeleteDeviceModelVariablesNotInReportParams{
		StationKey: stationKey, RequestID: id,
	})
	if err != nil {
		return 0, fmt.Errorf("delete device model variables of %s not in report %d: %w", stationKey, requestId, err)
	}
	return removed, nil
}

func (s *Store) PutDeviceModelReportRequest(ctx context.Context, req *store.DeviceModelReportRequest) error {
	if err := store.CheckDeviceModelReportRequest(req); err != nil {
		return fmt.Errorf("put device model report request: %w", err)
	}
	org, err := pgUUID(req.OrgId)
	if err != nil {
		return fmt.Errorf("put device model report request: invalid org id %q: %w", req.OrgId, err)
	}
	requestId, err := safeIntToInt32(req.RequestId)
	if err != nil {
		return fmt.Errorf("put device model report request: %w", err)
	}
	frames, err := safeIntToInt32(req.Frames)
	if err != nil {
		return fmt.Errorf("put device model report request %d: %w", req.RequestId, err)
	}
	lastSeqNo, err := optionalInt4(req.LastSeqNo)
	if err != nil {
		return fmt.Errorf("put device model report request %d: %w", req.RequestId, err)
	}
	commandId, err := optionalUUID(req.CommandId)
	if err != nil {
		return fmt.Errorf("put device model report request %d: invalid command id: %w", req.RequestId, err)
	}
	err = s.writeQueries(ctx).PutDeviceModelReportRequest(ctx, PutDeviceModelReportRequestParams{
		OrgID: org, StationKey: req.StationKey, RequestID: requestId, Kind: req.Kind,
		ReportBase: textFromString(req.ReportBase), Status: req.Status, CommandID: commandId,
		RequestedAt: pgtype.Timestamptz{Time: req.RequestedAt, Valid: true},
		GeneratedAt: toNullTimestamptz(req.GeneratedAt), LastSeqNo: lastSeqNo, Frames: frames,
		CompletedAt: toNullTimestamptz(req.CompletedAt),
	})
	if err != nil {
		return fmt.Errorf("put device model report request %d of %s: %w", req.RequestId, req.StationKey, err)
	}
	return nil
}

// GetDeviceModelReportRequest reads from the primary: a station can answer before a read
// replica has the row.
func (s *Store) GetDeviceModelReportRequest(ctx context.Context, stationKey string, requestId int) (*store.DeviceModelReportRequest, error) {
	id, err := safeIntToInt32(requestId)
	if err != nil {
		return nil, fmt.Errorf("report request %d of %s: %w", requestId, stationKey, store.ErrNotFound)
	}
	row, err := s.writeQueries(ctx).GetDeviceModelReportRequest(ctx, GetDeviceModelReportRequestParams{
		StationKey: stationKey, RequestID: id,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, fmt.Errorf("report request %d of %s: %w", requestId, stationKey, store.ErrNotFound)
	}
	if err != nil {
		return nil, fmt.Errorf("get report request %d of %s: %w", requestId, stationKey, err)
	}
	return toStoreDeviceModelReportRequest(&row), nil
}

// FindOpenDeviceModelReportRequest reads from the primary: a station can answer before a read
// replica has the row.
func (s *Store) FindOpenDeviceModelReportRequest(ctx context.Context, stationKey string, since time.Time) (*store.DeviceModelReportRequest, error) {
	row, err := s.writeQueries(ctx).FindOpenDeviceModelReportRequest(ctx, FindOpenDeviceModelReportRequestParams{
		StationKey: stationKey, Since: pgtype.Timestamptz{Time: since, Valid: true},
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("find open report request of %s: %w", stationKey, err)
	}
	return toStoreDeviceModelReportRequest(&row), nil
}

func (s *Store) FindCompleteFullInventoryReportRequest(ctx context.Context, stationKey string) (*store.DeviceModelReportRequest, error) {
	row, err := s.readQueries(ctx).FindCompleteFullInventoryReportRequest(ctx, stationKey)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("find complete full inventory of %s: %w", stationKey, err)
	}
	return toStoreDeviceModelReportRequest(&row), nil
}

func (s *Store) DeleteDeviceModelForOrg(ctx context.Context, orgId string) (int64, error) {
	org, err := pgUUID(orgId)
	if err != nil {
		return 0, fmt.Errorf("delete device model for org: invalid org id %q: %w", orgId, err)
	}
	removed, err := s.writeQueries(ctx).DeleteDeviceModelForOrg(ctx, org)
	if err != nil {
		return 0, fmt.Errorf("delete device model for org %s: %w", orgId, err)
	}
	return removed, nil
}

// optionalInt4 converts an optional OCPP number to pgtype.Int4.
func optionalInt4(i *int) (pgtype.Int4, error) {
	if i == nil {
		return pgtype.Int4{}, nil
	}
	n, err := safeIntToInt32(*i)
	if err != nil {
		return pgtype.Int4{}, err
	}
	return pgtype.Int4{Int32: n, Valid: true}, nil
}

func float8FromPg(f pgtype.Float8) *float64 {
	if !f.Valid {
		return nil
	}
	v := f.Float64
	return &v
}

func toStoreDeviceModelVariable(r *DeviceModelVariable) *store.DeviceModelVariable {
	return &store.DeviceModelVariable{
		DeviceModelKey: store.DeviceModelKey{
			ComponentName: r.ComponentName, ComponentInstance: stringFromText(r.ComponentInstance),
			EvseId: fromNullInt32(r.EvseID), ConnectorId: fromNullInt32(r.ConnectorID),
			VariableName: r.VariableName, VariableInstance: stringFromText(r.VariableInstance),
			AttributeType: store.DeviceModelAttributeType(r.AttributeType),
		},
		OrgId: uuidString(r.OrgID), StationKey: r.StationKey,
		Value: stringFromText(r.Value), Mutability: stringFromText(r.Mutability),
		Persistent: boolFromPg(r.Persistent), Constant: boolFromPg(r.Constant),
		DataType: stringFromText(r.DataType), Unit: stringFromText(r.Unit),
		MinLimit: float8FromPg(r.MinLimit), MaxLimit: float8FromPg(r.MaxLimit),
		ValuesList: stringFromText(r.ValuesList), SupportsMonitoring: boolFromPg(r.SupportsMonitoring),
		Source: r.Source, ReportRequestId: fromNullInt32(r.ReportRequestID),
		ValueStatus: stringFromText(r.ValueStatus), UpdatedAt: fromPgTimestamptz(r.UpdatedAt),
	}
}

func toStoreDeviceModelReportRequest(r *DeviceModelReportRequest) *store.DeviceModelReportRequest {
	return &store.DeviceModelReportRequest{
		OrgId: uuidString(r.OrgID), StationKey: r.StationKey, RequestId: int(r.RequestID), Kind: r.Kind,
		ReportBase: stringFromText(r.ReportBase), Status: r.Status, CommandId: optionalUUIDString(r.CommandID),
		RequestedAt: fromPgTimestamptz(r.RequestedAt), GeneratedAt: fromNullTimestamptz(r.GeneratedAt),
		LastSeqNo: fromNullInt32(r.LastSeqNo), Frames: int(r.Frames),
		CompletedAt: fromNullTimestamptz(r.CompletedAt),
	}
}
