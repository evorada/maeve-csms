// SPDX-License-Identifier: Apache-2.0

package postgres

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/thoughtworks/maeve-csms/manager/store"
)

// AppendStatusHistory writes one entry, in the transaction that ctx carries: the status
// that changed, its entry and its domain event are stored together or not at all.
func (s *Store) AppendStatusHistory(ctx context.Context, entry *store.StatusHistoryEntry) error {
	if err := store.CheckStatusHistoryEntry(entry); err != nil {
		return fmt.Errorf("append status history: %w", err)
	}
	stored := store.StorableStatusHistoryEntry(entry)

	orgId, err := pgUUID(stored.OrgId)
	if err != nil {
		return fmt.Errorf("append status history: invalid org id %q: %w", stored.OrgId, err)
	}
	evseId, connectorId, err := statusHistoryIds(stored.EvseId, stored.ConnectorId)
	if err != nil {
		return fmt.Errorf("append status history: %w", err)
	}
	row, err := s.writeQueries(ctx).InsertStatusHistory(ctx, InsertStatusHistoryParams{
		OrgID:            orgId,
		StationKey:       stored.StationKey,
		EvseID:           evseId,
		ConnectorID:      connectorId,
		Kind:             string(stored.Kind),
		Status:           stored.Status,
		ErrorCode:        toNullableTextPtr(stored.ErrorCode),
		Info:             toNullableTextPtr(stored.Info),
		VendorID:         toNullableTextPtr(stored.VendorId),
		VendorErrorCode:  toNullableTextPtr(stored.VendorErrorCode),
		StationTimestamp: toNullTimestamptz(stored.StationTimestamp),
		EffectiveAt:      pgtype.Timestamptz{Time: stored.EffectiveAt, Valid: true},
		// NULL for an entry without one: the time of the database
		RecordedAt: toPgTimestamptz(stored.RecordedAt),
	})
	if err != nil {
		return fmt.Errorf("append status history: %w", err)
	}

	entry.Id = row.ID
	entry.EffectiveAt = stored.EffectiveAt
	entry.StationTimestamp = stored.StationTimestamp
	entry.RecordedAt = fromPgTimestamptz(row.RecordedAt)
	return nil
}

// statusHistoryIds converts the EVSE id and the connector id of a subject to the type of
// their columns.
func statusHistoryIds(evseId, connectorId int) (int32, int32, error) {
	evse, err := safeIntToInt32(evseId)
	if err != nil {
		return 0, 0, fmt.Errorf("EVSE id: %w", err)
	}
	connector, err := safeIntToInt32(connectorId)
	if err != nil {
		return 0, 0, fmt.Errorf("connector id: %w", err)
	}
	return evse, connector, nil
}

func statusHistoryEntryFromRow(row ConnectorStatusHistory) *store.StatusHistoryEntry {
	return &store.StatusHistoryEntry{
		Id:               row.ID,
		OrgId:            uuidString(row.OrgID),
		StationKey:       row.StationKey,
		EvseId:           int(row.EvseID),
		ConnectorId:      int(row.ConnectorID),
		Kind:             store.StatusHistoryKind(row.Kind),
		Status:           row.Status,
		ErrorCode:        fromNullableTextPtr(row.ErrorCode),
		Info:             fromNullableTextPtr(row.Info),
		VendorId:         fromNullableTextPtr(row.VendorID),
		VendorErrorCode:  fromNullableTextPtr(row.VendorErrorCode),
		StationTimestamp: fromNullTimestamptz(row.StationTimestamp),
		EffectiveAt:      fromPgTimestamptz(row.EffectiveAt),
		RecordedAt:       fromPgTimestamptz(row.RecordedAt),
	}
}

// ListStatusHistory reads the read replica when one is configured (in a transaction that
// ctx carries: the transaction).
func (s *Store) ListStatusHistory(ctx context.Context, q store.StatusHistoryQuery) (*store.StatusHistoryPage, error) {
	if err := store.CheckStatusHistoryQuery(q); err != nil {
		return nil, fmt.Errorf("list status history: %w", err)
	}
	orgId, err := pgUUID(q.OrgId)
	if err != nil {
		return nil, fmt.Errorf("list status history: invalid org id %q: %w", q.OrgId, err)
	}
	// one more row than the page tells whether there is a next page
	rowLimit, err := safeIntToInt32(q.Limit + 1)
	if err != nil {
		return nil, fmt.Errorf("list status history: %w", err)
	}
	params := ListStatusHistoryParams{
		OrgID:       orgId,
		StationKey:  q.StationKey,
		FromAt:      pgtype.Timestamptz{Time: store.StatusHistoryTimestamp(q.From), Valid: true},
		ToAt:        pgtype.Timestamptz{Time: store.StatusHistoryTimestamp(q.To), Valid: true},
		EvseID:      toNullInt32(q.EvseId),
		ConnectorID: toNullInt32(q.ConnectorId),
		RowLimit:    rowLimit,
	}
	if q.Kind != nil {
		params.Kind = pgtype.Text{String: string(*q.Kind), Valid: true}
	}
	if q.After != nil {
		params.CursorAt = pgtype.Timestamptz{Time: store.StatusHistoryTimestamp(q.After.EffectiveAt), Valid: true}
		params.CursorID = pgtype.Int8{Int64: q.After.Id, Valid: true}
	}

	rows, err := s.readQueries(ctx).ListStatusHistory(ctx, params)
	if err != nil {
		return nil, fmt.Errorf("list status history: %w", err)
	}
	page := &store.StatusHistoryPage{Entries: make([]*store.StatusHistoryEntry, 0, min(len(rows), q.Limit))}
	if len(rows) > q.Limit {
		rows = rows[:q.Limit]
		last := rows[len(rows)-1]
		page.Next = &store.StatusHistoryCursor{EffectiveAt: fromPgTimestamptz(last.EffectiveAt), Id: last.ID}
	}
	for _, row := range rows {
		page.Entries = append(page.Entries, statusHistoryEntryFromRow(row))
	}
	return page, nil
}

// LastStatusBefore reads the read replica when one is configured (in a transaction that
// ctx carries: the transaction).
func (s *Store) LastStatusBefore(ctx context.Context, orgId, stationKey string, kind store.StatusHistoryKind, evseId, connectorId int, at time.Time) (*store.StatusHistoryEntry, error) {
	if err := store.CheckStatusHistorySubject(orgId, stationKey, kind, evseId, connectorId); err != nil {
		return nil, fmt.Errorf("last status before: %w", err)
	}
	pgOrgId, err := pgUUID(orgId)
	if err != nil {
		return nil, fmt.Errorf("last status before: invalid org id %q: %w", orgId, err)
	}
	evse, connector, err := statusHistoryIds(evseId, connectorId)
	if err != nil {
		return nil, fmt.Errorf("last status before: %w", err)
	}
	row, err := s.readQueries(ctx).LastStatusBefore(ctx, LastStatusBeforeParams{
		OrgID:       pgOrgId,
		StationKey:  stationKey,
		Kind:        string(kind),
		EvseID:      evse,
		ConnectorID: connector,
		BeforeAt:    pgtype.Timestamptz{Time: store.StatusHistoryTimestamp(at), Valid: true},
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("last status before: %w", err)
	}
	return statusHistoryEntryFromRow(row), nil
}

// ListStatusHistoryRange reads the read replica when one is configured (in a transaction
// that ctx carries: the transaction).
func (s *Store) ListStatusHistoryRange(ctx context.Context, orgId, stationKey string, kind store.StatusHistoryKind, evseId, connectorId int, from, to time.Time) ([]*store.StatusHistoryEntry, error) {
	if err := store.CheckStatusHistorySubject(orgId, stationKey, kind, evseId, connectorId); err != nil {
		return nil, fmt.Errorf("list status history range: %w", err)
	}
	pgOrgId, err := pgUUID(orgId)
	if err != nil {
		return nil, fmt.Errorf("list status history range: invalid org id %q: %w", orgId, err)
	}
	evse, connector, err := statusHistoryIds(evseId, connectorId)
	if err != nil {
		return nil, fmt.Errorf("list status history range: %w", err)
	}
	rows, err := s.readQueries(ctx).ListStatusHistoryRange(ctx, ListStatusHistoryRangeParams{
		OrgID:       pgOrgId,
		StationKey:  stationKey,
		Kind:        string(kind),
		EvseID:      evse,
		ConnectorID: connector,
		FromAt:      pgtype.Timestamptz{Time: store.StatusHistoryTimestamp(from), Valid: true},
		ToAt:        pgtype.Timestamptz{Time: store.StatusHistoryTimestamp(to), Valid: true},
	})
	if err != nil {
		return nil, fmt.Errorf("list status history range: %w", err)
	}
	entries := make([]*store.StatusHistoryEntry, len(rows))
	for i, row := range rows {
		entries[i] = statusHistoryEntryFromRow(row)
	}
	return entries, nil
}

func (s *Store) PruneStatusHistory(ctx context.Context, before time.Time) (int64, error) {
	if before.IsZero() {
		return 0, errors.New("prune status history: no time")
	}
	removed, err := s.writeQueries(ctx).PruneStatusHistory(ctx, pgtype.Timestamptz{Time: store.StatusHistoryTimestamp(before), Valid: true})
	if err != nil {
		return 0, fmt.Errorf("prune status history: %w", err)
	}
	return removed, nil
}

func (s *Store) DeleteStatusHistoryForOrg(ctx context.Context, orgId string) (int64, error) {
	pgOrgId, err := pgUUID(orgId)
	if err != nil {
		return 0, fmt.Errorf("delete status history for org: invalid org id %q: %w", orgId, err)
	}
	removed, err := s.writeQueries(ctx).DeleteStatusHistoryForOrg(ctx, pgOrgId)
	if err != nil {
		return 0, fmt.Errorf("delete status history for org: %w", err)
	}
	return removed, nil
}
