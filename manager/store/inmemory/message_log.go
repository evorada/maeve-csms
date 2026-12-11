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

// The message log of the in-memory store is a ring buffer of the newest entries: once it
// holds its capacity, each new entry replaces the oldest one. It answers the queries of
// the PostgreSQL store by scanning the buffer.

// messageLogRing holds at most capacity entries in the order in which they were
// appended. It grows up to its capacity; once full, next is the index of the oldest entry
// (the one that the next entry replaces).
type messageLogRing struct {
	capacity int
	entries  []*store.MessageLogEntry
	next     int
}

func (r *messageLogRing) add(e *store.MessageLogEntry) {
	if len(r.entries) < r.capacity {
		r.entries = append(r.entries, e)
		return
	}
	r.entries[r.next] = e
	r.next = (r.next + 1) % r.capacity
}

// all returns the entries, the oldest first, in a new slice.
func (r *messageLogRing) all() []*store.MessageLogEntry {
	all := make([]*store.MessageLogEntry, 0, len(r.entries))
	all = append(all, r.entries[r.next:]...)
	return append(all, r.entries[:r.next]...)
}

// remove removes the entries for which drop is true and returns how many it removed.
func (r *messageLogRing) remove(drop func(e *store.MessageLogEntry) bool) int {
	kept := slices.DeleteFunc(r.all(), drop)
	removed := len(r.entries) - len(kept)
	r.entries = kept
	r.next = 0
	return removed
}

func copyMessageLogEntry(e *store.MessageLogEntry) *store.MessageLogEntry {
	c := *e
	c.Payload = slices.Clone(e.Payload)
	c.ErrorCode = copyOrNil(e.ErrorCode)
	c.ErrorDescription = copyOrNil(e.ErrorDescription)
	c.TraceId = copyOrNil(e.TraceId)
	c.Reply = nil
	return &c
}

// newestFirst orders the entries of a query: by time, then by id, the last first.
func newestFirst(a, b *store.MessageLogEntry) int {
	if c := b.Timestamp.Compare(a.Timestamp); c != 0 {
		return c
	}
	return cmp.Compare(b.Id, a.Id)
}

// olderThan reports whether e comes after the cursor in the order of a query.
func olderThan(e *store.MessageLogEntry, cursor *store.MessageLogCursor) bool {
	if c := e.Timestamp.Compare(cursor.Timestamp); c != 0 {
		return c < 0
	}
	return e.Id < cursor.Id
}

func (s *Store) AppendMessageLog(_ context.Context, entries []*store.MessageLogEntry) error {
	stored := make([]*store.MessageLogEntry, len(entries))
	for i, e := range entries {
		if err := store.CheckMessageLogEntry(e); err != nil {
			return fmt.Errorf("append message log: entry %d: %w", i, err)
		}
		stored[i] = store.StorableMessageLogEntry(e)
	}

	s.Lock()
	defer s.Unlock()
	for i, e := range stored {
		s.messageLogSeq++
		e.Id = s.messageLogSeq
		s.messageLog.add(e)
		entries[i].Id = e.Id
		entries[i].Timestamp = e.Timestamp
	}
	return nil
}

func (s *Store) QueryMessageLog(_ context.Context, q store.MessageLogQuery) (*store.MessageLogPage, error) {
	if err := store.CheckMessageLogQuery(q); err != nil {
		return nil, fmt.Errorf("query message log: %w", err)
	}
	orgId, err := canonicalOrgId(q.OrgId)
	if err != nil {
		return nil, fmt.Errorf("query message log: %w", err)
	}
	from, to := store.MessageLogTimestamp(q.From), store.MessageLogTimestamp(q.To)
	var cursor *store.MessageLogCursor
	if q.After != nil {
		cursor = &store.MessageLogCursor{Timestamp: store.MessageLogTimestamp(q.After.Timestamp), Id: q.After.Id}
	}

	s.Lock()
	defer s.Unlock()

	all := s.messageLog.all()
	var matched []*store.MessageLogEntry
	for _, e := range all {
		switch {
		case e.OrgId != orgId || e.StationKey != q.StationKey:
		case e.Timestamp.Before(from) || !e.Timestamp.Before(to):
		case q.Pair && e.MessageType != store.MessageLogTypeCall:
		case !q.Pair && len(q.MessageTypes) > 0 && !slices.Contains(q.MessageTypes, e.MessageType):
		case len(q.Actions) > 0 && !slices.Contains(q.Actions, e.Action):
		case q.MessageId != nil && e.MessageId != *q.MessageId:
		case q.Direction != nil && e.Direction != *q.Direction:
		case cursor != nil && !olderThan(e, cursor):
		default:
			matched = append(matched, e)
		}
	}
	slices.SortFunc(matched, newestFirst)

	page := &store.MessageLogPage{Entries: []*store.MessageLogEntry{}}
	if len(matched) > q.Limit {
		matched = matched[:q.Limit]
		last := matched[len(matched)-1]
		page.Next = &store.MessageLogCursor{Timestamp: last.Timestamp, Id: last.Id}
	}
	for _, e := range matched {
		c := copyMessageLogEntry(e)
		if q.Pair {
			if reply := messageLogReply(all, e); reply != nil {
				c.Reply = copyMessageLogEntry(reply)
			}
		}
		page.Entries = append(page.Entries, c)
	}
	return page, nil
}

// messageLogReply returns the reply to a call as the PostgreSQL store pairs it: the first
// CallResult or CallError of the org and station with the message id of the call, in the
// other direction, in the MessageLogPairWindow from the call on.
func messageLogReply(all []*store.MessageLogEntry, call *store.MessageLogEntry) *store.MessageLogEntry {
	end := call.Timestamp.Add(store.MessageLogPairWindow)
	var reply *store.MessageLogEntry
	for _, e := range all {
		switch {
		case e.OrgId != call.OrgId || e.StationKey != call.StationKey || e.MessageId != call.MessageId:
		case e.MessageType != store.MessageLogTypeCallResult && e.MessageType != store.MessageLogTypeCallError:
		case e.Direction == call.Direction:
		case e.Timestamp.Before(call.Timestamp) || !e.Timestamp.Before(end):
		case reply == nil || newestFirst(e, reply) > 0:
			// the oldest one, the one with the lowest id at the same time
			reply = e
		}
	}
	return reply
}

func (s *Store) GetMessageExchange(_ context.Context, orgId, stationKey, messageId string, around time.Time, window time.Duration) ([]*store.MessageLogEntry, error) {
	if window < 0 {
		return nil, fmt.Errorf("get message exchange: the window %s is negative", window)
	}
	orgId, err := canonicalOrgId(orgId)
	if err != nil {
		return nil, fmt.Errorf("get message exchange: %w", err)
	}
	from, to := store.MessageLogTimestamp(around.Add(-window)), store.MessageLogTimestamp(around.Add(window))

	s.Lock()
	defer s.Unlock()

	frames := []*store.MessageLogEntry{}
	for _, e := range s.messageLog.all() {
		if e.OrgId == orgId && e.StationKey == stationKey && e.MessageId == messageId &&
			!e.Timestamp.Before(from) && !e.Timestamp.After(to) {
			frames = append(frames, copyMessageLogEntry(e))
		}
	}
	slices.SortFunc(frames, func(a, b *store.MessageLogEntry) int { return newestFirst(b, a) })
	return frames, nil
}

// EnsureMessageLogPartitions does nothing: the ring buffer has no partitions. It checks
// its arguments as the PostgreSQL store does.
func (s *Store) EnsureMessageLogPartitions(_ context.Context, from time.Time, days int) error {
	if from.IsZero() {
		return errors.New("ensure message log partitions: no time")
	}
	if days < 1 {
		return fmt.Errorf("ensure message log partitions: days must be at least 1, got %d", days)
	}
	return nil
}

// PruneMessageLog removes the entries from before the UTC day of before, as PostgreSQL
// drops the partitions of those days, and returns how many entries it removed.
func (s *Store) PruneMessageLog(_ context.Context, before time.Time) (int, error) {
	if before.IsZero() {
		return 0, errors.New("prune message log: no time")
	}
	cutoff := store.MessageLogDay(before)

	s.Lock()
	defer s.Unlock()
	return s.messageLog.remove(func(e *store.MessageLogEntry) bool { return e.Timestamp.Before(cutoff) }), nil
}

func (s *Store) DeleteMessageLogForOrg(_ context.Context, orgId string) (int64, error) {
	orgId, err := canonicalOrgId(orgId)
	if err != nil {
		return 0, fmt.Errorf("delete message log for org: %w", err)
	}

	s.Lock()
	defer s.Unlock()
	return int64(s.messageLog.remove(func(e *store.MessageLogEntry) bool { return e.OrgId == orgId })), nil
}
