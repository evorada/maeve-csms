// SPDX-License-Identifier: Apache-2.0

package postgres

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/thoughtworks/maeve-csms/manager/store"
)

// TouchConnectorPresence is one statement that inserts the rows of the connectors or
// widens those that exist, so that the instances of the manager that see a station at the
// same time cannot interleave between a read and a write. It joins the transaction that
// ctx carries.
func (s *Store) TouchConnectorPresence(ctx context.Context, orgId, stationKey string, connectors []store.ConnectorRef, seenAt time.Time) error {
	if err := store.CheckConnectorPresence(orgId, stationKey, connectors, seenAt); err != nil {
		return fmt.Errorf("touch connector presence: %w", err)
	}
	refs := store.StorableConnectorRefs(connectors)
	if len(refs) == 0 {
		return nil
	}
	pgOrgId, err := pgUUID(orgId)
	if err != nil {
		return fmt.Errorf("touch connector presence: invalid org id %q: %w", orgId, err)
	}

	params := TouchConnectorPresenceParams{
		OrgID:        pgOrgId,
		StationKey:   stationKey,
		SeenAt:       pgtype.Timestamptz{Time: store.PresenceTimestamp(seenAt), Valid: true},
		EvseIds:      make([]int32, len(refs)),
		ConnectorIds: make([]int32, len(refs)),
		SubjectKeys:  make([]string, len(refs)),
	}
	for i, ref := range refs {
		// CheckConnectorPresence saw that the ids fit
		params.EvseIds[i], params.ConnectorIds[i], err = statusHistoryIds(ref.EvseId, ref.ConnectorId)
		if err != nil {
			return fmt.Errorf("touch connector presence: %w", err)
		}
		params.SubjectKeys[i] = ref.SubjectKey
	}
	if err := s.writeQueries(ctx).TouchConnectorPresence(ctx, params); err != nil {
		return fmt.Errorf("touch connector presence of %s: %w", stationKey, err)
	}
	return nil
}

// ListConnectorPresence reads the read replica when one is configured (in a transaction
// that ctx carries: the transaction).
func (s *Store) ListConnectorPresence(ctx context.Context, orgId string, day time.Time) ([]*store.ConnectorPresenceDay, error) {
	pgOrgId, err := pgUUID(orgId)
	if err != nil {
		return nil, fmt.Errorf("list connector presence: invalid org id %q: %w", orgId, err)
	}
	if day.IsZero() {
		return nil, errors.New("list connector presence: no day")
	}
	rows, err := s.readQueries(ctx).ListConnectorPresence(ctx, ListConnectorPresenceParams{
		OrgID: pgOrgId,
		Day:   presenceDate(day),
	})
	if err != nil {
		return nil, fmt.Errorf("list connector presence: %w", err)
	}
	days := make([]*store.ConnectorPresenceDay, len(rows))
	for i, row := range rows {
		days[i] = &store.ConnectorPresenceDay{
			OrgId:       uuidString(row.OrgID),
			StationKey:  row.StationKey,
			EvseId:      int(row.EvseID),
			ConnectorId: int(row.ConnectorID),
			SubjectKey:  row.SubjectKey,
			Day:         store.PresenceDay(row.Day.Time),
			FirstSeen:   fromPgTimestamptz(row.FirstSeen),
			LastSeen:    fromPgTimestamptz(row.LastSeen),
		}
	}
	return days, nil
}

func (s *Store) PruneConnectorPresence(ctx context.Context, before time.Time) (int64, error) {
	if before.IsZero() {
		return 0, errors.New("prune connector presence: no time")
	}
	removed, err := s.writeQueries(ctx).PruneConnectorPresence(ctx, presenceDate(before))
	if err != nil {
		return 0, fmt.Errorf("prune connector presence: %w", err)
	}
	return removed, nil
}

func (s *Store) DeleteConnectorPresenceForOrg(ctx context.Context, orgId string) (int64, error) {
	pgOrgId, err := pgUUID(orgId)
	if err != nil {
		return 0, fmt.Errorf("delete connector presence for org: invalid org id %q: %w", orgId, err)
	}
	removed, err := s.writeQueries(ctx).DeleteConnectorPresenceForOrg(ctx, pgOrgId)
	if err != nil {
		return 0, fmt.Errorf("delete connector presence for org: %w", err)
	}
	return removed, nil
}

// presenceDate is the UTC day of t as a date of the database: the date is taken from the
// time in UTC, whatever the location of t.
func presenceDate(t time.Time) pgtype.Date {
	return pgtype.Date{Time: store.PresenceDay(t), Valid: true}
}
