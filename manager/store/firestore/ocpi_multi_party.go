// SPDX-License-Identifier: Apache-2.0

package firestore

import (
	"context"
	"fmt"
	"time"

	"github.com/thoughtworks/maeve-csms/manager/store"
)

// The Firestore backend keeps none of the multi-party OCPI data: no parties, connections,
// push queue or location index.

func (s *Store) SyncOcpiTenantParties(context.Context, string, []*store.OcpiTenantParty) error {
	return fmt.Errorf("SyncOcpiTenantParties: %w", store.ErrNotImplemented)
}

func (s *Store) GetOcpiTenantParty(context.Context, string) (*store.OcpiTenantParty, error) {
	return nil, fmt.Errorf("GetOcpiTenantParty: %w", store.ErrNotImplemented)
}

func (s *Store) LockOcpiTenantParty(context.Context, string) error {
	return fmt.Errorf("LockOcpiTenantParty: %w", store.ErrNotImplemented)
}

func (s *Store) LookupOcpiTenantParty(context.Context, string, string, string) (*store.OcpiTenantParty, error) {
	return nil, fmt.Errorf("LookupOcpiTenantParty: %w", store.ErrNotImplemented)
}

func (s *Store) ListOcpiTenantParties(context.Context, string) ([]*store.OcpiTenantParty, error) {
	return nil, fmt.Errorf("ListOcpiTenantParties: %w", store.ErrNotImplemented)
}

func (s *Store) CreateOcpiConnection(context.Context, *store.OcpiConnection, ...*store.OutboxEvent) error {
	return fmt.Errorf("CreateOcpiConnection: %w", store.ErrNotImplemented)
}

func (s *Store) GetOcpiConnection(context.Context, string) (*store.OcpiConnection, error) {
	return nil, fmt.Errorf("GetOcpiConnection: %w", store.ErrNotImplemented)
}

func (s *Store) LookupOcpiConnectionByInboundToken(context.Context, []byte) (*store.OcpiConnection, error) {
	return nil, fmt.Errorf("LookupOcpiConnectionByInboundToken: %w", store.ErrNotImplemented)
}

func (s *Store) ListOcpiConnections(context.Context, store.OcpiConnectionFilter) ([]*store.OcpiConnection, error) {
	return nil, fmt.Errorf("ListOcpiConnections: %w", store.ErrNotImplemented)
}

func (s *Store) UpdateOcpiConnection(context.Context, *store.OcpiConnection, ...*store.OutboxEvent) error {
	return fmt.Errorf("UpdateOcpiConnection: %w", store.ErrNotImplemented)
}

func (s *Store) FindOcpiConnectionsForPeerParty(context.Context, string, string, string) ([]*store.OcpiConnection, error) {
	return nil, fmt.Errorf("FindOcpiConnectionsForPeerParty: %w", store.ErrNotImplemented)
}

func (s *Store) RecordOcpiModuleSync(context.Context, string, string, store.OcpiSyncDirection, time.Time, *string) (*store.OcpiModuleSync, error) {
	return nil, fmt.Errorf("RecordOcpiModuleSync: %w", store.ErrNotImplemented)
}

func (s *Store) ListOcpiModuleSyncs(context.Context, string) ([]*store.OcpiModuleSync, error) {
	return nil, fmt.Errorf("ListOcpiModuleSyncs: %w", store.ErrNotImplemented)
}

func (s *Store) SetOcpiHubParty(context.Context, *store.OcpiHubParty) (bool, error) {
	return false, fmt.Errorf("SetOcpiHubParty: %w", store.ErrNotImplemented)
}

func (s *Store) GetOcpiHubParty(context.Context, string, string, string, string) (*store.OcpiHubParty, error) {
	return nil, fmt.Errorf("GetOcpiHubParty: %w", store.ErrNotImplemented)
}

func (s *Store) ListOcpiHubParties(context.Context, string, int, int) ([]*store.OcpiHubParty, int64, error) {
	return nil, 0, fmt.Errorf("ListOcpiHubParties: %w", store.ErrNotImplemented)
}

func (s *Store) LookupOcpiHubSender(context.Context, string, string, string) (store.OcpiHubSender, error) {
	return "", fmt.Errorf("LookupOcpiHubSender: %w", store.ErrNotImplemented)
}

func (s *Store) EnqueueOcpiPush(context.Context, *store.OcpiPushItem) error {
	return fmt.Errorf("EnqueueOcpiPush: %w", store.ErrNotImplemented)
}

func (s *Store) ClaimOcpiPushes(context.Context, time.Time, time.Duration, int, int, ...string) ([]*store.OcpiPushItem, error) {
	return nil, fmt.Errorf("ClaimOcpiPushes: %w", store.ErrNotImplemented)
}

func (s *Store) CompleteOcpiPush(context.Context, int64) error {
	return fmt.Errorf("CompleteOcpiPush: %w", store.ErrNotImplemented)
}

func (s *Store) RetryOcpiPush(context.Context, int64, store.OcpiPushOperation, time.Time, string) error {
	return fmt.Errorf("RetryOcpiPush: %w", store.ErrNotImplemented)
}

func (s *Store) FailOcpiPush(context.Context, int64, string) error {
	return fmt.Errorf("FailOcpiPush: %w", store.ErrNotImplemented)
}

func (s *Store) ListOcpiPushes(context.Context, string, store.OcpiPushStatus, int) ([]*store.OcpiPushItem, error) {
	return nil, fmt.Errorf("ListOcpiPushes: %w", store.ErrNotImplemented)
}

func (s *Store) DeleteOcpiPushes(context.Context, string, []string) (int64, error) {
	return 0, fmt.Errorf("DeleteOcpiPushes: %w", store.ErrNotImplemented)
}

func (s *Store) FailOcpiPushes(context.Context, string, []string, string) (int64, error) {
	return 0, fmt.Errorf("FailOcpiPushes: %w", store.ErrNotImplemented)
}

func (s *Store) CountDueOcpiPushes(context.Context, time.Time) (int64, error) {
	return 0, fmt.Errorf("CountDueOcpiPushes: %w", store.ErrNotImplemented)
}

func (s *Store) PurgeFailedOcpiPushes(context.Context, time.Time) (int64, error) {
	return 0, fmt.Errorf("PurgeFailedOcpiPushes: %w", store.ErrNotImplemented)
}

func (s *Store) TouchOcpiLocation(context.Context, *store.OcpiLocationIndexEntry) error {
	return fmt.Errorf("TouchOcpiLocation: %w", store.ErrNotImplemented)
}

func (s *Store) GetOcpiLocationIndex(context.Context, string) (*store.OcpiLocationIndexEntry, error) {
	return nil, fmt.Errorf("GetOcpiLocationIndex: %w", store.ErrNotImplemented)
}

func (s *Store) ListOcpiLocationIndex(context.Context, store.OcpiLocationIndexFilter, int, int) ([]*store.OcpiLocationIndexEntry, int64, error) {
	return nil, 0, fmt.Errorf("ListOcpiLocationIndex: %w", store.ErrNotImplemented)
}
