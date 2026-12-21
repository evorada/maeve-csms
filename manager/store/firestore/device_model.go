// SPDX-License-Identifier: Apache-2.0

package firestore

import (
	"context"
	"fmt"
	"time"

	"github.com/thoughtworks/maeve-csms/manager/store"
)

// The Firestore backend keeps no device model of the OCPP 2.0.1 charge stations.

func (s *Store) UpsertDeviceModelVariables(context.Context, string, string, []*store.DeviceModelVariable) error {
	return fmt.Errorf("UpsertDeviceModelVariables: %w", store.ErrNotImplemented)
}

func (s *Store) ListDeviceModelVariables(context.Context, string, store.DeviceModelFilter) ([]*store.DeviceModelVariable, int, error) {
	return nil, 0, fmt.Errorf("ListDeviceModelVariables: %w", store.ErrNotImplemented)
}

func (s *Store) GetDeviceModelVariable(context.Context, string, store.DeviceModelKey) (*store.DeviceModelVariable, error) {
	return nil, fmt.Errorf("GetDeviceModelVariable: %w", store.ErrNotImplemented)
}

func (s *Store) DeleteDeviceModelVariablesNotInReport(context.Context, string, int) (int64, error) {
	return 0, fmt.Errorf("DeleteDeviceModelVariablesNotInReport: %w", store.ErrNotImplemented)
}

func (s *Store) PutDeviceModelReportRequest(context.Context, *store.DeviceModelReportRequest) error {
	return fmt.Errorf("PutDeviceModelReportRequest: %w", store.ErrNotImplemented)
}

func (s *Store) GetDeviceModelReportRequest(context.Context, string, int) (*store.DeviceModelReportRequest, error) {
	return nil, fmt.Errorf("GetDeviceModelReportRequest: %w", store.ErrNotImplemented)
}

func (s *Store) FindOpenDeviceModelReportRequest(context.Context, string, time.Time) (*store.DeviceModelReportRequest, error) {
	return nil, fmt.Errorf("FindOpenDeviceModelReportRequest: %w", store.ErrNotImplemented)
}

func (s *Store) FindCompleteFullInventoryReportRequest(context.Context, string) (*store.DeviceModelReportRequest, error) {
	return nil, fmt.Errorf("FindCompleteFullInventoryReportRequest: %w", store.ErrNotImplemented)
}

func (s *Store) DeleteDeviceModelForOrg(context.Context, string) (int64, error) {
	return 0, fmt.Errorf("DeleteDeviceModelForOrg: %w", store.ErrNotImplemented)
}
