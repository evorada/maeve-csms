// SPDX-License-Identifier: Apache-2.0

package firestore

import (
	"context"
	"fmt"
	"time"

	"github.com/thoughtworks/maeve-csms/manager/store"
)

// The Firestore backend keeps no history of the statuses: only the current ones.

func (s *Store) AppendStatusHistory(context.Context, *store.StatusHistoryEntry) error {
	return fmt.Errorf("AppendStatusHistory: %w", store.ErrNotImplemented)
}

func (s *Store) ListStatusHistory(context.Context, store.StatusHistoryQuery) (*store.StatusHistoryPage, error) {
	return nil, fmt.Errorf("ListStatusHistory: %w", store.ErrNotImplemented)
}

func (s *Store) LastStatusBefore(context.Context, string, string, store.StatusHistoryKind, int, int, time.Time) (*store.StatusHistoryEntry, error) {
	return nil, fmt.Errorf("LastStatusBefore: %w", store.ErrNotImplemented)
}

func (s *Store) ListStatusHistoryRange(context.Context, string, string, store.StatusHistoryKind, int, int, time.Time, time.Time) ([]*store.StatusHistoryEntry, error) {
	return nil, fmt.Errorf("ListStatusHistoryRange: %w", store.ErrNotImplemented)
}

func (s *Store) PruneStatusHistory(context.Context, time.Time) (int64, error) {
	return 0, fmt.Errorf("PruneStatusHistory: %w", store.ErrNotImplemented)
}

func (s *Store) DeleteStatusHistoryForOrg(context.Context, string) (int64, error) {
	return 0, fmt.Errorf("DeleteStatusHistoryForOrg: %w", store.ErrNotImplemented)
}
