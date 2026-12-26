// SPDX-License-Identifier: Apache-2.0

package firestore

import (
	"context"
	"fmt"
	"time"

	"github.com/thoughtworks/maeve-csms/manager/store"
)

// The Firestore backend keeps no commands or reservations of eMSPs.

func (s *Store) CreateOcpiCommand(context.Context, *store.OcpiCommand) error {
	return fmt.Errorf("CreateOcpiCommand: %w", store.ErrNotImplemented)
}

func (s *Store) GetOcpiCommand(context.Context, string) (*store.OcpiCommand, error) {
	return nil, fmt.Errorf("GetOcpiCommand: %w", store.ErrNotImplemented)
}

func (s *Store) SetOcpiCommandResult(context.Context, string, string, *string, time.Time) (bool, error) {
	return false, fmt.Errorf("SetOcpiCommandResult: %w", store.ErrNotImplemented)
}

func (s *Store) MarkOcpiCommandDelivered(context.Context, string, time.Time) error {
	return fmt.Errorf("MarkOcpiCommandDelivered: %w", store.ErrNotImplemented)
}

func (s *Store) ListOverdueOcpiCommands(context.Context, time.Time, int) ([]*store.OcpiCommand, error) {
	return nil, fmt.Errorf("ListOverdueOcpiCommands: %w", store.ErrNotImplemented)
}

func (s *Store) ListOcpiReserveCommands(context.Context, string, int) ([]*store.OcpiCommand, error) {
	return nil, fmt.Errorf("ListOcpiReserveCommands: %w", store.ErrNotImplemented)
}

func (s *Store) PurgeOcpiCommands(context.Context, time.Time) (int64, error) {
	return 0, fmt.Errorf("PurgeOcpiCommands: %w", store.ErrNotImplemented)
}

func (s *Store) NextOcppReservationId(context.Context) (int, error) {
	return 0, fmt.Errorf("NextOcppReservationId: %w", store.ErrNotImplemented)
}

func (s *Store) GetOcpiReservation(context.Context, string, string, string, string) (*store.OcpiReservation, error) {
	return nil, fmt.Errorf("GetOcpiReservation: %w", store.ErrNotImplemented)
}

func (s *Store) SaveOcpiReservation(context.Context, *store.OcpiReservation) error {
	return fmt.Errorf("SaveOcpiReservation: %w", store.ErrNotImplemented)
}
