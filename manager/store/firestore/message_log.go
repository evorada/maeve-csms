// SPDX-License-Identifier: Apache-2.0

package firestore

import (
	"context"
	"fmt"
	"time"

	"github.com/thoughtworks/maeve-csms/manager/store"
)

// The Firestore backend has no message log.

func (s *Store) AppendMessageLog(context.Context, []*store.MessageLogEntry) error {
	return fmt.Errorf("AppendMessageLog: %w", store.ErrNotImplemented)
}

func (s *Store) QueryMessageLog(context.Context, store.MessageLogQuery) (*store.MessageLogPage, error) {
	return nil, fmt.Errorf("QueryMessageLog: %w", store.ErrNotImplemented)
}

func (s *Store) GetMessageExchange(context.Context, string, string, string, time.Time, time.Duration) ([]*store.MessageLogEntry, error) {
	return nil, fmt.Errorf("GetMessageExchange: %w", store.ErrNotImplemented)
}

func (s *Store) EnsureMessageLogPartitions(context.Context, time.Time, int) error {
	return fmt.Errorf("EnsureMessageLogPartitions: %w", store.ErrNotImplemented)
}

func (s *Store) PruneMessageLog(context.Context, time.Time) (int, error) {
	return 0, fmt.Errorf("PruneMessageLog: %w", store.ErrNotImplemented)
}

func (s *Store) DeleteMessageLogForOrg(context.Context, string) (int64, error) {
	return 0, fmt.Errorf("DeleteMessageLogForOrg: %w", store.ErrNotImplemented)
}
