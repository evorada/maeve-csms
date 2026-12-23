// SPDX-License-Identifier: Apache-2.0

package firestore

import (
	"context"
	"fmt"
	"time"

	"github.com/thoughtworks/maeve-csms/manager/store"
)

// The Firestore backend keeps none of the OCPI sessions, CDRs or authorizations.

func (s *Store) CreateOcpiAuthorization(context.Context, *store.OcpiAuthorization) error {
	return fmt.Errorf("CreateOcpiAuthorization: %w", store.ErrNotImplemented)
}

func (s *Store) FindOcpiAuthorization(context.Context, string, string, string, time.Time) (*store.OcpiAuthorization, error) {
	return nil, fmt.Errorf("FindOcpiAuthorization: %w", store.ErrNotImplemented)
}

func (s *Store) GetOcpiAuthorization(context.Context, string) (*store.OcpiAuthorization, error) {
	return nil, fmt.Errorf("GetOcpiAuthorization: %w", store.ErrNotImplemented)
}

func (s *Store) EndOcpiAuthorization(context.Context, string, time.Time) error {
	return fmt.Errorf("EndOcpiAuthorization: %w", store.ErrNotImplemented)
}

func (s *Store) PurgeOcpiAuthorizations(context.Context, time.Time) (int64, error) {
	return 0, fmt.Errorf("PurgeOcpiAuthorizations: %w", store.ErrNotImplemented)
}

func (s *Store) UpsertOcpiSession(context.Context, *store.OcpiSessionRecord) error {
	return fmt.Errorf("UpsertOcpiSession: %w", store.ErrNotImplemented)
}

func (s *Store) GetOcpiSession(context.Context, string) (*store.OcpiSessionRecord, error) {
	return nil, fmt.Errorf("GetOcpiSession: %w", store.ErrNotImplemented)
}

func (s *Store) LookupOcpiSessionByTransaction(context.Context, string, string) (*store.OcpiSessionRecord, error) {
	return nil, fmt.Errorf("LookupOcpiSessionByTransaction: %w", store.ErrNotImplemented)
}

func (s *Store) ListOcpiSessions(context.Context, store.OcpiObjectFilter, int, int) ([]*store.OcpiSessionRecord, int64, error) {
	return nil, 0, fmt.Errorf("ListOcpiSessions: %w", store.ErrNotImplemented)
}

func (s *Store) MarkOcpiSessionPushed(context.Context, string, time.Time) error {
	return fmt.Errorf("MarkOcpiSessionPushed: %w", store.ErrNotImplemented)
}

func (s *Store) CreateOcpiCdr(context.Context, *store.OcpiCdrRecord) error {
	return fmt.Errorf("CreateOcpiCdr: %w", store.ErrNotImplemented)
}

func (s *Store) GetOcpiCdr(context.Context, string) (*store.OcpiCdrRecord, error) {
	return nil, fmt.Errorf("GetOcpiCdr: %w", store.ErrNotImplemented)
}

func (s *Store) ListOcpiCdrs(context.Context, store.OcpiObjectFilter, int, int) ([]*store.OcpiCdrRecord, int64, error) {
	return nil, 0, fmt.Errorf("ListOcpiCdrs: %w", store.ErrNotImplemented)
}

func (s *Store) ListUndeliveredOcpiCdrs(context.Context, string, []store.OcpiPartyCode, int) ([]*store.OcpiCdrRecord, error) {
	return nil, fmt.Errorf("ListUndeliveredOcpiCdrs: %w", store.ErrNotImplemented)
}

func (s *Store) MarkOcpiCdrDelivered(context.Context, string, string, time.Time, *string) error {
	return fmt.Errorf("MarkOcpiCdrDelivered: %w", store.ErrNotImplemented)
}
