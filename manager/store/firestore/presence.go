// SPDX-License-Identifier: Apache-2.0

package firestore

import (
	"context"
	"fmt"
	"time"

	"github.com/thoughtworks/maeve-csms/manager/store"
)

// The Firestore backend keeps no presence ledger: it stores no org for a charge station.

func (s *Store) TouchConnectorPresence(context.Context, string, string, []store.ConnectorRef, time.Time) error {
	return fmt.Errorf("TouchConnectorPresence: %w", store.ErrNotImplemented)
}

func (s *Store) ListConnectorPresence(context.Context, string, time.Time) ([]*store.ConnectorPresenceDay, error) {
	return nil, fmt.Errorf("ListConnectorPresence: %w", store.ErrNotImplemented)
}

func (s *Store) PruneConnectorPresence(context.Context, time.Time) (int64, error) {
	return 0, fmt.Errorf("PruneConnectorPresence: %w", store.ErrNotImplemented)
}

func (s *Store) DeleteConnectorPresenceForOrg(context.Context, string) (int64, error) {
	return 0, fmt.Errorf("DeleteConnectorPresenceForOrg: %w", store.ErrNotImplemented)
}
