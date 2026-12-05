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

// The status history of the in-memory store: the entries of each station key in the order
// in which they were appended. It answers the queries of the PostgreSQL store by scanning
// them. Like the statuses themselves, an entry is not part of a transaction: it stays when
// the transaction that wrote it fails.

func copyStatusHistoryEntry(e *store.StatusHistoryEntry) *store.StatusHistoryEntry {
	c := *e
	c.ErrorCode = copyOrNil(e.ErrorCode)
	c.Info = copyOrNil(e.Info)
	c.VendorId = copyOrNil(e.VendorId)
	c.VendorErrorCode = copyOrNil(e.VendorErrorCode)
	c.StationTimestamp = copyOrNil(e.StationTimestamp)
	return &c
}

// statusHistoryOldestFirst orders the entries of a timeline: by time, then by id.
func statusHistoryOldestFirst(a, b *store.StatusHistoryEntry) int {
	if c := a.EffectiveAt.Compare(b.EffectiveAt); c != 0 {
		return c
	}
	return cmp.Compare(a.Id, b.Id)
}

// sameStatusHistorySubject reports whether e is an entry of the timeline.
func sameStatusHistorySubject(e *store.StatusHistoryEntry, orgId string, kind store.StatusHistoryKind, evseId, connectorId int) bool {
	return e.OrgId == orgId && e.Kind == kind && e.EvseId == evseId && e.ConnectorId == connectorId
}

func (s *Store) AppendStatusHistory(_ context.Context, entry *store.StatusHistoryEntry) error {
	if err := store.CheckStatusHistoryEntry(entry); err != nil {
		return fmt.Errorf("append status history: %w", err)
	}
	stored := store.StorableStatusHistoryEntry(entry)

	s.Lock()
	defer s.Unlock()
	if stored.RecordedAt.IsZero() {
		stored.RecordedAt = store.StatusHistoryTimestamp(s.clock.Now())
	}
	s.statusHistorySeq++
	stored.Id = s.statusHistorySeq
	s.statusHistory[stored.StationKey] = append(s.statusHistory[stored.StationKey], stored)

	entry.Id = stored.Id
	entry.EffectiveAt = stored.EffectiveAt
	entry.StationTimestamp = copyOrNil(stored.StationTimestamp)
	entry.RecordedAt = stored.RecordedAt
	return nil
}

func (s *Store) ListStatusHistory(_ context.Context, q store.StatusHistoryQuery) (*store.StatusHistoryPage, error) {
	if err := store.CheckStatusHistoryQuery(q); err != nil {
		return nil, fmt.Errorf("list status history: %w", err)
	}
	orgId, err := canonicalOrgId(q.OrgId)
	if err != nil {
		return nil, fmt.Errorf("list status history: %w", err)
	}
	from, to := store.StatusHistoryTimestamp(q.From), store.StatusHistoryTimestamp(q.To)
	var cursor *store.StatusHistoryCursor
	if q.After != nil {
		cursor = &store.StatusHistoryCursor{EffectiveAt: store.StatusHistoryTimestamp(q.After.EffectiveAt), Id: q.After.Id}
	}

	s.Lock()
	defer s.Unlock()

	var matched []*store.StatusHistoryEntry
	for _, e := range s.statusHistory[q.StationKey] {
		switch {
		case e.OrgId != orgId:
		case e.EffectiveAt.Before(from) || !e.EffectiveAt.Before(to):
		case q.Kind != nil && e.Kind != *q.Kind:
		case q.EvseId != nil && e.EvseId != *q.EvseId:
		case q.ConnectorId != nil && e.ConnectorId != *q.ConnectorId:
		case cursor != nil && statusHistoryOldestFirst(e, &store.StatusHistoryEntry{EffectiveAt: cursor.EffectiveAt, Id: cursor.Id}) >= 0:
		default:
			matched = append(matched, e)
		}
	}
	// the newest first
	slices.SortFunc(matched, func(a, b *store.StatusHistoryEntry) int { return statusHistoryOldestFirst(b, a) })

	page := &store.StatusHistoryPage{Entries: []*store.StatusHistoryEntry{}}
	if len(matched) > q.Limit {
		matched = matched[:q.Limit]
		last := matched[len(matched)-1]
		page.Next = &store.StatusHistoryCursor{EffectiveAt: last.EffectiveAt, Id: last.Id}
	}
	for _, e := range matched {
		page.Entries = append(page.Entries, copyStatusHistoryEntry(e))
	}
	return page, nil
}

func (s *Store) LastStatusBefore(_ context.Context, orgId, stationKey string, kind store.StatusHistoryKind, evseId, connectorId int, at time.Time) (*store.StatusHistoryEntry, error) {
	if err := store.CheckStatusHistorySubject(orgId, stationKey, kind, evseId, connectorId); err != nil {
		return nil, fmt.Errorf("last status before: %w", err)
	}
	orgId, err := canonicalOrgId(orgId)
	if err != nil {
		return nil, fmt.Errorf("last status before: %w", err)
	}
	at = store.StatusHistoryTimestamp(at)

	s.Lock()
	defer s.Unlock()

	var last *store.StatusHistoryEntry
	for _, e := range s.statusHistory[stationKey] {
		if sameStatusHistorySubject(e, orgId, kind, evseId, connectorId) && e.EffectiveAt.Before(at) &&
			(last == nil || statusHistoryOldestFirst(e, last) > 0) {
			last = e
		}
	}
	if last == nil {
		return nil, nil
	}
	return copyStatusHistoryEntry(last), nil
}

func (s *Store) ListStatusHistoryRange(_ context.Context, orgId, stationKey string, kind store.StatusHistoryKind, evseId, connectorId int, from, to time.Time) ([]*store.StatusHistoryEntry, error) {
	if err := store.CheckStatusHistorySubject(orgId, stationKey, kind, evseId, connectorId); err != nil {
		return nil, fmt.Errorf("list status history range: %w", err)
	}
	orgId, err := canonicalOrgId(orgId)
	if err != nil {
		return nil, fmt.Errorf("list status history range: %w", err)
	}
	from, to = store.StatusHistoryTimestamp(from), store.StatusHistoryTimestamp(to)

	s.Lock()
	defer s.Unlock()

	entries := []*store.StatusHistoryEntry{}
	for _, e := range s.statusHistory[stationKey] {
		if sameStatusHistorySubject(e, orgId, kind, evseId, connectorId) && !e.EffectiveAt.Before(from) && e.EffectiveAt.Before(to) {
			entries = append(entries, copyStatusHistoryEntry(e))
		}
	}
	slices.SortFunc(entries, statusHistoryOldestFirst)
	return entries, nil
}

func (s *Store) PruneStatusHistory(_ context.Context, before time.Time) (int64, error) {
	if before.IsZero() {
		return 0, errors.New("prune status history: no time")
	}
	before = store.StatusHistoryTimestamp(before)

	s.Lock()
	defer s.Unlock()
	return s.removeStatusHistory(func(e *store.StatusHistoryEntry) bool { return e.EffectiveAt.Before(before) }), nil
}

func (s *Store) DeleteStatusHistoryForOrg(_ context.Context, orgId string) (int64, error) {
	orgId, err := canonicalOrgId(orgId)
	if err != nil {
		return 0, fmt.Errorf("delete status history for org: %w", err)
	}

	s.Lock()
	defer s.Unlock()
	return s.removeStatusHistory(func(e *store.StatusHistoryEntry) bool { return e.OrgId == orgId }), nil
}

// removeStatusHistory removes the entries for which drop is true and returns how many it
// removed. It must be called with the store locked.
func (s *Store) removeStatusHistory(drop func(e *store.StatusHistoryEntry) bool) int64 {
	var removed int64
	for stationKey, entries := range s.statusHistory {
		kept := slices.DeleteFunc(entries, drop)
		removed += int64(len(entries) - len(kept))
		if len(kept) == 0 {
			delete(s.statusHistory, stationKey)
			continue
		}
		s.statusHistory[stationKey] = kept
	}
	return removed
}
