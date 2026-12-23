// SPDX-License-Identifier: Apache-2.0

package firestore

import (
	"context"
	"fmt"

	"github.com/thoughtworks/maeve-csms/manager/store"
)

// The Firestore backend keeps no tokens of eMSPs.

func (s *Store) UpsertOcpiToken(context.Context, *store.OcpiToken) (bool, error) {
	return false, fmt.Errorf("UpsertOcpiToken: %w", store.ErrNotImplemented)
}

func (s *Store) GetOcpiToken(context.Context, string, string, string, string, string) (*store.OcpiToken, error) {
	return nil, fmt.Errorf("GetOcpiToken: %w", store.ErrNotImplemented)
}

func (s *Store) LockOcpiToken(context.Context, string, string, string, string, string, string) (*store.OcpiToken, error) {
	return nil, fmt.Errorf("LockOcpiToken: %w", store.ErrNotImplemented)
}

func (s *Store) FindOcpiTokensByUid(context.Context, string, string) ([]*store.OcpiToken, error) {
	return nil, fmt.Errorf("FindOcpiTokensByUid: %w", store.ErrNotImplemented)
}

func (s *Store) ListOcpiTokens(context.Context, string, int, int) ([]*store.OcpiToken, int64, error) {
	return nil, 0, fmt.Errorf("ListOcpiTokens: %w", store.ErrNotImplemented)
}

func (s *Store) DeleteOcpiTokens(context.Context, string) (int64, error) {
	return 0, fmt.Errorf("DeleteOcpiTokens: %w", store.ErrNotImplemented)
}
