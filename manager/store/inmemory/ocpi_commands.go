// SPDX-License-Identifier: Apache-2.0

package inmemory

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/thoughtworks/maeve-csms/manager/store"
)

// ocpiReservationKey names a reservation of an eMSP; id is in capital letters, as OCPI ids
// are case-insensitive.
type ocpiReservationKey struct {
	partyRef, countryCode, partyId, id string
}

func copyOcpiCommand(c *store.OcpiCommand) *store.OcpiCommand {
	v := *c
	v.OcppReservationId = copyOrNil(c.OcppReservationId)
	v.Result = copyOrNil(c.Result)
	v.ResultMessage = copyOrNil(c.ResultMessage)
	v.DeliveredAt = copyOrNil(c.DeliveredAt)
	return &v
}

func (s *Store) CreateOcpiCommand(_ context.Context, c *store.OcpiCommand) error {
	if err := store.CheckOcpiCommand(c); err != nil {
		return err
	}
	c.Result, c.ResultMessage, c.DeliveredAt = nil, nil, nil
	stored := copyOcpiCommand(c)
	stored.Id = canonicalUUID(c.Id)
	stored.OrgId = canonicalUUID(c.OrgId)
	stored.ConnectionId = canonicalUUID(c.ConnectionId)
	stored.DeadlineAt = ocpiTime(c.DeadlineAt)
	stored.CreatedAt = ocpiTime(time.Now())
	stored.UpdatedAt = stored.CreatedAt

	s.Lock()
	defer s.Unlock()
	if s.ocpiCommands[stored.Id] != nil {
		return fmt.Errorf("create ocpi command %s: %w", c.Id, store.ErrAlreadyExists)
	}
	if !s.ocpiConnectionOfOrgLocked(stored.ConnectionId, stored.OrgId) || !s.ocpiPartyOfOrgLocked(c.PartyRef, stored.OrgId) {
		return fmt.Errorf("create ocpi command %s: connection or party: %w", c.Id, store.ErrNotFound)
	}
	s.ocpiCommands[stored.Id] = stored
	c.CreatedAt, c.UpdatedAt = stored.CreatedAt, stored.UpdatedAt
	return nil
}

func (s *Store) GetOcpiCommand(_ context.Context, id string) (*store.OcpiCommand, error) {
	s.Lock()
	defer s.Unlock()
	if c := s.ocpiCommands[canonicalUUID(id)]; c != nil {
		return copyOcpiCommand(c), nil
	}
	return nil, nil
}

func (s *Store) SetOcpiCommandResult(_ context.Context, id, result string, message *string, at time.Time) (bool, error) {
	if err := store.CheckOcpiCommandResult(id, result); err != nil {
		return false, err
	}
	s.Lock()
	defer s.Unlock()
	c := s.ocpiCommands[canonicalUUID(id)]
	if c == nil || c.Result != nil {
		return false, nil
	}
	c.Result, c.ResultMessage, c.UpdatedAt = &result, copyOrNil(message), ocpiTime(at)
	return true, nil
}

func (s *Store) MarkOcpiCommandDelivered(_ context.Context, id string, at time.Time) error {
	s.Lock()
	defer s.Unlock()
	c := s.ocpiCommands[canonicalUUID(id)]
	if c == nil {
		return fmt.Errorf("mark ocpi command %s delivered: %w", id, store.ErrNotFound)
	}
	c.UpdatedAt = ocpiTime(at)
	c.DeliveredAt = ocpiTimeOrNil(&at)
	return nil
}

func (s *Store) ListOverdueOcpiCommands(_ context.Context, now time.Time, limit int) ([]*store.OcpiCommand, error) {
	s.Lock()
	defer s.Unlock()
	found := []*store.OcpiCommand{}
	for _, c := range s.ocpiCommands {
		if c.Result == nil && c.DeadlineAt.Before(now) {
			found = append(found, copyOcpiCommand(c))
		}
	}
	slices.SortFunc(found, func(a, b *store.OcpiCommand) int {
		return cmp.Or(a.DeadlineAt.Compare(b.DeadlineAt), cmp.Compare(a.Id, b.Id))
	})
	return found[:min(len(found), max(limit, 0))], nil
}

func (s *Store) ListOcpiReserveCommands(_ context.Context, orgId string, ocppReservationId int) ([]*store.OcpiCommand, error) {
	org := canonicalUUID(orgId)
	s.Lock()
	defer s.Unlock()
	found := []*store.OcpiCommand{}
	for _, c := range s.ocpiCommands {
		if c.OrgId == org && c.Command == store.OcpiCommandReserveNow && c.OcppReservationId != nil && *c.OcppReservationId == ocppReservationId {
			found = append(found, copyOcpiCommand(c))
		}
	}
	slices.SortFunc(found, func(a, b *store.OcpiCommand) int {
		return cmp.Or(b.CreatedAt.Compare(a.CreatedAt), cmp.Compare(b.Id, a.Id))
	})
	return found, nil
}

func (s *Store) PurgeOcpiCommands(_ context.Context, before time.Time) (int64, error) {
	s.Lock()
	defer s.Unlock()
	count := len(s.ocpiCommands) + len(s.ocpiReservations)
	for id, c := range s.ocpiCommands {
		if c.CreatedAt.Before(before) {
			delete(s.ocpiCommands, id)
		}
	}
	for key, r := range s.ocpiReservations {
		if r.ExpiryDate.Before(before) {
			delete(s.ocpiReservations, key)
		}
	}
	return int64(count - len(s.ocpiCommands) - len(s.ocpiReservations)), nil
}

func (s *Store) NextOcppReservationId(context.Context) (int, error) {
	s.Lock()
	defer s.Unlock()
	for {
		id := store.MinOcppReservationId + s.ocppReservationSeq
		s.ocppReservationSeq = (s.ocppReservationSeq + 1) % (store.MaxOcppReservationId - store.MinOcppReservationId + 1)
		if s.reservations[id] == nil && !s.ocppReservationIdTakenLocked(id, ocpiReservationKey{}) {
			return id, nil
		}
	}
}

// ocppReservationIdTakenLocked reports whether another reservation of an eMSP than the one
// with the key has the OCPP id.
func (s *Store) ocppReservationIdTakenLocked(id int, except ocpiReservationKey) bool {
	for key, r := range s.ocpiReservations {
		if key != except && r.OcppReservationId == id {
			return true
		}
	}
	return false
}

func copyOcpiReservation(r *store.OcpiReservation) *store.OcpiReservation {
	c := *r
	c.EvseUid = copyOrNil(r.EvseUid)
	return &c
}

func (s *Store) GetOcpiReservation(_ context.Context, partyRef, emspCountryCode, emspPartyId, reservationId string) (*store.OcpiReservation, error) {
	s.Lock()
	defer s.Unlock()
	if r := s.ocpiReservations[ocpiReservationKey{partyRef, emspCountryCode, emspPartyId, strings.ToUpper(reservationId)}]; r != nil {
		return copyOcpiReservation(r), nil
	}
	return nil, nil
}

func (s *Store) SaveOcpiReservation(_ context.Context, r *store.OcpiReservation) error {
	if err := store.CheckOcpiReservation(r); err != nil {
		return err
	}
	stored := copyOcpiReservation(r)
	stored.OrgId = canonicalUUID(r.OrgId)
	stored.ConnectionId = canonicalUUID(r.ConnectionId)
	stored.ExpiryDate = ocpiTime(r.ExpiryDate)
	stored.UpdatedAt = ocpiTime(time.Now())
	stored.CreatedAt = stored.UpdatedAt

	s.Lock()
	defer s.Unlock()
	key := ocpiReservationKey{r.PartyRef, r.EmspCountryCode, r.EmspPartyId, strings.ToUpper(r.ReservationId)}
	old := s.ocpiReservations[key]
	if old == nil && !r.UpdatedAt.IsZero() || old != nil && !old.UpdatedAt.Equal(r.UpdatedAt) {
		return fmt.Errorf("save ocpi reservation %s: %w", r.ReservationId, store.ErrVersionConflict)
	}
	if !s.ocpiConnectionOfOrgLocked(stored.ConnectionId, stored.OrgId) || !s.ocpiPartyOfOrgLocked(r.PartyRef, stored.OrgId) {
		return fmt.Errorf("save ocpi reservation %s: connection or party: %w", r.ReservationId, store.ErrNotFound)
	}
	if s.ocppReservationIdTakenLocked(r.OcppReservationId, key) {
		return fmt.Errorf("save ocpi reservation %s: the OCPP id is taken: %w", r.ReservationId, store.ErrAlreadyExists)
	}
	if old != nil {
		stored.CreatedAt = old.CreatedAt
		if !stored.UpdatedAt.After(old.UpdatedAt) {
			stored.UpdatedAt = old.UpdatedAt.Add(time.Microsecond)
		}
	}
	s.ocpiReservations[key] = stored
	r.CreatedAt, r.UpdatedAt = stored.CreatedAt, stored.UpdatedAt
	return nil
}
