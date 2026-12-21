// SPDX-License-Identifier: Apache-2.0

package inmemory

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/thoughtworks/maeve-csms/manager/store"
)

// The device model of the in-memory store: the rows of the two tables of the PostgreSQL
// store, by station key. Like the presence ledger, a row is not part of a transaction.

// deviceModelTime is a time as the PostgreSQL store keeps it: in UTC, to the microsecond.
func deviceModelTime(t time.Time) time.Time {
	return t.UTC().Truncate(time.Microsecond)
}

func copyDeviceModelVariable(v *store.DeviceModelVariable) *store.DeviceModelVariable {
	c := *v
	c.ComponentInstance = copyOrNil(v.ComponentInstance)
	c.EvseId = copyOrNil(v.EvseId)
	c.ConnectorId = copyOrNil(v.ConnectorId)
	c.VariableInstance = copyOrNil(v.VariableInstance)
	c.Value = copyOrNil(v.Value)
	c.Mutability = copyOrNil(v.Mutability)
	c.Persistent = copyOrNil(v.Persistent)
	c.Constant = copyOrNil(v.Constant)
	c.DataType = copyOrNil(v.DataType)
	c.Unit = copyOrNil(v.Unit)
	c.MinLimit = copyOrNil(v.MinLimit)
	c.MaxLimit = copyOrNil(v.MaxLimit)
	c.ValuesList = copyOrNil(v.ValuesList)
	c.SupportsMonitoring = copyOrNil(v.SupportsMonitoring)
	c.ReportRequestId = copyOrNil(v.ReportRequestId)
	c.ValueStatus = copyOrNil(v.ValueStatus)
	return &c
}

func copyDeviceModelReportRequest(r *store.DeviceModelReportRequest) *store.DeviceModelReportRequest {
	c := *r
	c.ReportBase = copyOrNil(r.ReportBase)
	c.CommandId = copyOrNil(r.CommandId)
	c.GeneratedAt = copyOrNil(r.GeneratedAt)
	c.LastSeqNo = copyOrNil(r.LastSeqNo)
	c.CompletedAt = copyOrNil(r.CompletedAt)
	return &c
}

// orKeep is what an upsert stores for a field: the new value, or the stored one when
// there is no new one.
func orKeep[T any](v, stored *T) *T {
	if v != nil {
		return v
	}
	return stored
}

func (s *Store) UpsertDeviceModelVariables(_ context.Context, orgId, stationKey string, vars []*store.DeviceModelVariable) error {
	orgId, err := canonicalOrgId(orgId)
	if err != nil {
		return fmt.Errorf("upsert device model variables: %w", err)
	}
	rows, err := store.StorableDeviceModelVariables(vars)
	if err != nil {
		return fmt.Errorf("upsert device model variables of %s: %w", stationKey, err)
	}

	s.Lock()
	defer s.Unlock()
	now := deviceModelTime(s.clock.Now())
	station := s.deviceModel[stationKey]
	if station == nil {
		station = map[string]*store.DeviceModelVariable{}
		s.deviceModel[stationKey] = station
	}
	for _, v := range rows {
		row := copyDeviceModelVariable(v)
		row.OrgId, row.StationKey = orgId, stationKey
		row.UpdatedAt = now
		if !v.UpdatedAt.IsZero() {
			row.UpdatedAt = deviceModelTime(v.UpdatedAt)
		}
		key := row.DeviceModelKey.String()
		if stored := station[key]; stored != nil {
			row.Value = orKeep(row.Value, stored.Value)
			row.Mutability = orKeep(row.Mutability, stored.Mutability)
			row.Persistent = orKeep(row.Persistent, stored.Persistent)
			row.Constant = orKeep(row.Constant, stored.Constant)
			row.DataType = orKeep(row.DataType, stored.DataType)
			row.Unit = orKeep(row.Unit, stored.Unit)
			row.MinLimit = orKeep(row.MinLimit, stored.MinLimit)
			row.MaxLimit = orKeep(row.MaxLimit, stored.MaxLimit)
			row.ValuesList = orKeep(row.ValuesList, stored.ValuesList)
			row.SupportsMonitoring = orKeep(row.SupportsMonitoring, stored.SupportsMonitoring)
			row.ValueStatus = orKeep(row.ValueStatus, stored.ValueStatus)
			if row.Source != store.DeviceModelSourceReport {
				row.ReportRequestId = stored.ReportRequestId
			}
		}
		if row.Mutability != nil && *row.Mutability == store.DeviceModelWriteOnly {
			row.Value = nil
		}
		station[key] = row
	}
	return nil
}

func (s *Store) ListDeviceModelVariables(_ context.Context, stationKey string, f store.DeviceModelFilter) ([]*store.DeviceModelVariable, int, error) {
	s.Lock()
	defer s.Unlock()
	selected := []*store.DeviceModelVariable{}
	for _, v := range s.deviceModel[stationKey] {
		if f.Matches(v) {
			selected = append(selected, v)
		}
	}
	slices.SortFunc(selected, func(a, b *store.DeviceModelVariable) int {
		return store.CompareDeviceModelKeys(a.DeviceModelKey, b.DeviceModelKey)
	})
	total := len(selected)
	page := selected[min(max(f.Offset, 0), total):]
	if f.Limit > 0 && len(page) > f.Limit {
		page = page[:f.Limit]
	}
	out := make([]*store.DeviceModelVariable, len(page))
	for i, v := range page {
		out[i] = copyDeviceModelVariable(v)
	}
	return out, total, nil
}

func (s *Store) GetDeviceModelVariable(_ context.Context, stationKey string, key store.DeviceModelKey) (*store.DeviceModelVariable, error) {
	s.Lock()
	defer s.Unlock()
	v := s.deviceModel[stationKey][key.String()]
	if v == nil {
		return nil, fmt.Errorf("device model variable %s of %s: %w", key, stationKey, store.ErrNotFound)
	}
	return copyDeviceModelVariable(v), nil
}

func (s *Store) DeleteDeviceModelVariablesNotInReport(_ context.Context, stationKey string, requestId int) (int64, error) {
	s.Lock()
	defer s.Unlock()
	var removed int64
	for key, v := range s.deviceModel[stationKey] {
		if v.ReportRequestId == nil || *v.ReportRequestId != requestId {
			delete(s.deviceModel[stationKey], key)
			removed++
		}
	}
	return removed, nil
}

func (s *Store) PutDeviceModelReportRequest(_ context.Context, req *store.DeviceModelReportRequest) error {
	if err := store.CheckDeviceModelReportRequest(req); err != nil {
		return fmt.Errorf("put device model report request: %w", err)
	}
	orgId, err := canonicalOrgId(req.OrgId)
	if err != nil {
		return fmt.Errorf("put device model report request: %w", err)
	}
	row := copyDeviceModelReportRequest(req)
	row.OrgId = orgId
	row.RequestedAt = deviceModelTime(row.RequestedAt)
	for _, t := range []*time.Time{row.GeneratedAt, row.CompletedAt} {
		if t != nil {
			*t = deviceModelTime(*t)
		}
	}

	s.Lock()
	defer s.Unlock()
	if s.deviceModelRequests[req.StationKey] == nil {
		s.deviceModelRequests[req.StationKey] = map[int]*store.DeviceModelReportRequest{}
	}
	s.deviceModelRequests[req.StationKey][req.RequestId] = row
	return nil
}

func (s *Store) GetDeviceModelReportRequest(_ context.Context, stationKey string, requestId int) (*store.DeviceModelReportRequest, error) {
	s.Lock()
	defer s.Unlock()
	r := s.deviceModelRequests[stationKey][requestId]
	if r == nil {
		return nil, fmt.Errorf("report request %d of %s: %w", requestId, stationKey, store.ErrNotFound)
	}
	return copyDeviceModelReportRequest(r), nil
}

func (s *Store) FindOpenDeviceModelReportRequest(_ context.Context, stationKey string, since time.Time) (*store.DeviceModelReportRequest, error) {
	s.Lock()
	defer s.Unlock()
	var newest *store.DeviceModelReportRequest
	for _, r := range s.deviceModelRequests[stationKey] {
		if !store.DeviceModelReportOpen(r.Status) || r.RequestedAt.Before(since) {
			continue
		}
		if newest == nil || r.RequestedAt.After(newest.RequestedAt) ||
			(r.RequestedAt.Equal(newest.RequestedAt) && r.RequestId > newest.RequestId) {
			newest = r
		}
	}
	if newest == nil {
		return nil, nil
	}
	return copyDeviceModelReportRequest(newest), nil
}

func (s *Store) FindCompleteFullInventoryReportRequest(_ context.Context, stationKey string) (*store.DeviceModelReportRequest, error) {
	s.Lock()
	defer s.Unlock()
	var last *store.DeviceModelReportRequest
	completed := func(r *store.DeviceModelReportRequest) time.Time {
		if r.CompletedAt == nil {
			return time.Time{}
		}
		return *r.CompletedAt
	}
	for _, r := range s.deviceModelRequests[stationKey] {
		if r.Kind != store.DeviceModelReportBase || r.ReportBase == nil || *r.ReportBase != store.DeviceModelFullInventory ||
			r.Status != store.DeviceModelReportComplete {
			continue
		}
		if last == nil || completed(r).After(completed(last)) ||
			(completed(r).Equal(completed(last)) && r.RequestId > last.RequestId) {
			last = r
		}
	}
	if last == nil {
		return nil, nil
	}
	return copyDeviceModelReportRequest(last), nil
}

func (s *Store) DeleteDeviceModelForOrg(_ context.Context, orgId string) (int64, error) {
	orgId, err := canonicalOrgId(orgId)
	if err != nil {
		return 0, fmt.Errorf("delete device model for org: %w", err)
	}

	s.Lock()
	defer s.Unlock()
	var removed int64
	for _, variables := range s.deviceModel {
		for key, v := range variables {
			if v.OrgId == orgId {
				delete(variables, key)
				removed++
			}
		}
	}
	for _, requests := range s.deviceModelRequests {
		for id, r := range requests {
			if r.OrgId == orgId {
				delete(requests, id)
				removed++
			}
		}
	}
	return removed, nil
}
