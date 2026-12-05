// SPDX-License-Identifier: Apache-2.0

package inmemory

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/thoughtworks/maeve-csms/manager/store"
)

// The presence ledger of the in-memory store: the rows by their key, as the table of the
// PostgreSQL store has them. A touch checks and writes under the store mutex. Like the
// status history, a row is not part of a transaction: it stays when the transaction that
// wrote it fails.

// presenceKey is the key of a row of the presence ledger.
type presenceKey struct {
	orgId       string // canonical
	stationKey  string
	evseId      int
	connectorId int
	day         time.Time // midnight UTC
}

func (s *Store) TouchConnectorPresence(_ context.Context, orgId, stationKey string, connectors []store.ConnectorRef, seenAt time.Time) error {
	if err := store.CheckConnectorPresence(orgId, stationKey, connectors, seenAt); err != nil {
		return fmt.Errorf("touch connector presence: %w", err)
	}
	orgId, err := canonicalOrgId(orgId)
	if err != nil {
		return fmt.Errorf("touch connector presence: %w", err)
	}
	seenAt = store.PresenceTimestamp(seenAt)
	day := store.PresenceDay(seenAt)

	s.Lock()
	defer s.Unlock()
	for _, ref := range store.StorableConnectorRefs(connectors) {
		key := presenceKey{orgId: orgId, stationKey: stationKey, evseId: ref.EvseId, connectorId: ref.ConnectorId, day: day}
		row := s.connectorPresence[key]
		if row == nil {
			s.connectorPresence[key] = &store.ConnectorPresenceDay{
				OrgId:       orgId,
				StationKey:  stationKey,
				EvseId:      ref.EvseId,
				ConnectorId: ref.ConnectorId,
				SubjectKey:  ref.SubjectKey,
				Day:         day,
				FirstSeen:   seenAt,
				LastSeen:    seenAt,
			}
			continue
		}
		if seenAt.Before(row.FirstSeen) {
			row.FirstSeen = seenAt
		}
		// the subject key of the latest touch
		if !seenAt.Before(row.LastSeen) {
			row.LastSeen = seenAt
			row.SubjectKey = ref.SubjectKey
		}
	}
	return nil
}

func (s *Store) ListConnectorPresence(_ context.Context, orgId string, day time.Time) ([]*store.ConnectorPresenceDay, error) {
	orgId, err := canonicalOrgId(orgId)
	if err != nil {
		return nil, fmt.Errorf("list connector presence: %w", err)
	}
	if day.IsZero() {
		return nil, errors.New("list connector presence: no day")
	}
	day = store.PresenceDay(day)

	s.Lock()
	defer s.Unlock()
	days := []*store.ConnectorPresenceDay{}
	for key, row := range s.connectorPresence {
		if key.orgId == orgId && key.day.Equal(day) {
			c := *row
			days = append(days, &c)
		}
	}
	slices.SortFunc(days, func(a, b *store.ConnectorPresenceDay) int {
		return cmp.Or(
			cmp.Compare(a.SubjectKey, b.SubjectKey),
			cmp.Compare(a.StationKey, b.StationKey),
			cmp.Compare(a.EvseId, b.EvseId),
			cmp.Compare(a.ConnectorId, b.ConnectorId),
		)
	})
	return days, nil
}

func (s *Store) PruneConnectorPresence(_ context.Context, before time.Time) (int64, error) {
	if before.IsZero() {
		return 0, errors.New("prune connector presence: no time")
	}
	before = store.PresenceDay(before)

	s.Lock()
	defer s.Unlock()
	return s.removeConnectorPresence(func(key presenceKey) bool { return key.day.Before(before) }), nil
}

func (s *Store) DeleteConnectorPresenceForOrg(_ context.Context, orgId string) (int64, error) {
	orgId, err := canonicalOrgId(orgId)
	if err != nil {
		return 0, fmt.Errorf("delete connector presence for org: %w", err)
	}

	s.Lock()
	defer s.Unlock()
	return s.removeConnectorPresence(func(key presenceKey) bool { return key.orgId == orgId }), nil
}

// removeConnectorPresence removes the rows for whose key drop is true and returns how
// many it removed. It must be called with the store locked.
func (s *Store) removeConnectorPresence(drop func(key presenceKey) bool) int64 {
	var removed int64
	for key := range s.connectorPresence {
		if drop(key) {
			delete(s.connectorPresence, key)
			removed++
		}
	}
	return removed
}
