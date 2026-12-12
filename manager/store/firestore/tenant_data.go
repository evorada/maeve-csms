// SPDX-License-Identifier: Apache-2.0

package firestore

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/thoughtworks/maeve-csms/manager/store"
)

// The Firestore backend keeps no jobs on the data of a tenant and exports nothing: the
// export and the legal archive of a tenant cannot be used on it.

func (s *Store) CreateTenantDataJob(context.Context, *store.TenantDataJob) (*store.TenantDataJob, bool, error) {
	return nil, false, fmt.Errorf("CreateTenantDataJob: %w", store.ErrNotImplemented)
}

func (s *Store) GetTenantDataJob(context.Context, string, string) (*store.TenantDataJob, error) {
	return nil, fmt.Errorf("GetTenantDataJob: %w", store.ErrNotImplemented)
}

func (s *Store) LatestTenantDataJob(context.Context, string, store.TenantDataJobKind, *store.TenantDataJobStatus) (*store.TenantDataJob, error) {
	return nil, fmt.Errorf("LatestTenantDataJob: %w", store.ErrNotImplemented)
}

func (s *Store) ClaimTenantDataJob(context.Context, []store.TenantDataJobKind, time.Time, time.Duration, int) (*store.TenantDataJob, error) {
	return nil, fmt.Errorf("ClaimTenantDataJob: %w", store.ErrNotImplemented)
}

func (s *Store) HeartbeatTenantDataJob(context.Context, string, int, time.Time) error {
	return fmt.Errorf("HeartbeatTenantDataJob: %w", store.ErrNotImplemented)
}

func (s *Store) FinishTenantDataJob(context.Context, *store.TenantDataJob) error {
	return fmt.Errorf("FinishTenantDataJob: %w", store.ErrNotImplemented)
}

func (s *Store) FailStaleTenantDataJobs(context.Context, []store.TenantDataJobKind, time.Time, time.Duration, int, string) ([]*store.TenantDataJob, error) {
	return nil, fmt.Errorf("FailStaleTenantDataJobs: %w", store.ErrNotImplemented)
}

func (s *Store) ExportTenantDataset(context.Context, string, store.TenantDataset, func(json.RawMessage) error) (int64, error) {
	return 0, fmt.Errorf("ExportTenantDataset: %w", store.ErrNotImplemented)
}

func (s *Store) ReadTenantArchive(context.Context, string, func(store.TenantArchiveSnapshot) error) error {
	return fmt.Errorf("ReadTenantArchive: %w", store.ErrNotImplemented)
}

// The purge of a tenant is not implemented either: this backend has no tenants.

func (s *Store) TenantPurgeChecks(context.Context, string, time.Time) (*store.TenantPurgeChecks, error) {
	return nil, fmt.Errorf("TenantPurgeChecks: %w", store.ErrNotImplemented)
}

func (s *Store) TenantPurgeProgress(context.Context, string) (store.TenantPurgeProgress, bool, error) {
	return store.TenantPurgeProgress{}, false, fmt.Errorf("TenantPurgeProgress: %w", store.ErrNotImplemented)
}

func (s *Store) DeleteTenantCdrs(context.Context, *store.TenantDataJob, string, int64, time.Time) (int64, error) {
	return 0, fmt.Errorf("DeleteTenantCdrs: %w", store.ErrNotImplemented)
}

func (s *Store) PurgeTenantTable(context.Context, string, string, int) (int64, error) {
	return 0, fmt.Errorf("PurgeTenantTable: %w", store.ErrNotImplemented)
}

func (s *Store) PurgeTenantDataset(context.Context, string, store.TenantDataset, int) (int64, error) {
	return 0, fmt.Errorf("PurgeTenantDataset: %w", store.ErrNotImplemented)
}

func (s *Store) CountTenantRows(context.Context, string) (map[string]int64, error) {
	return nil, fmt.Errorf("CountTenantRows: %w", store.ErrNotImplemented)
}
