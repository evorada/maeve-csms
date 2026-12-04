// SPDX-License-Identifier: Apache-2.0

package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/thoughtworks/maeve-csms/manager/store"
)

// checkViolationCode is the SQLSTATE of a CHECK constraint that a row breaks, and of a row
// for which a partitioned table has no partition.
const checkViolationCode = "23514"

// AppendMessageLog writes a batch with one COPY on the primary. The ids are taken from the
// sequence of the table first, because COPY returns none. When a day of the batch has no
// partition, the partitions of the days of the batch are created and the batch is copied
// once more: the COPY that failed wrote nothing.
//
// It does not join a transaction that ctx carries: the frames were on the wire whatever
// that transaction does, and the second COPY needs a connection on which the first one
// failed without aborting a transaction.
func (s *Store) AppendMessageLog(ctx context.Context, entries []*store.MessageLogEntry) error {
	if len(entries) == 0 {
		return nil
	}
	stored := make([]*store.MessageLogEntry, len(entries))
	for i, e := range entries {
		if err := store.CheckMessageLogEntry(e); err != nil {
			return fmt.Errorf("append message log: entry %d: %w", i, err)
		}
		stored[i] = store.StorableMessageLogEntry(e)
	}

	count, err := safeIntToInt32(len(stored))
	if err != nil {
		return fmt.Errorf("append message log: %w", err)
	}
	ids, err := s.q.NextMessageLogIds(ctx, count)
	if err != nil {
		return fmt.Errorf("append message log: ids: %w", err)
	}
	if len(ids) != len(stored) {
		return fmt.Errorf("append message log: %d ids for %d entries", len(ids), len(stored))
	}
	rows := make([]InsertMessageLogEntriesParams, len(stored))
	for i, e := range stored {
		e.Id = ids[i]
		rows[i], err = messageLogRow(e)
		if err != nil {
			return fmt.Errorf("append message log: entry %d: %w", i, err)
		}
	}

	_, err = s.q.InsertMessageLogEntries(ctx, rows)
	if isNoPartition(err) {
		if ensureErr := s.ensureMessageLogPartitions(ctx, messageLogDays(stored)); ensureErr != nil {
			return fmt.Errorf("append message log: a day of the batch has no partition (%w), and it could not be created: %w", err, ensureErr)
		}
		_, err = s.q.InsertMessageLogEntries(ctx, rows)
	}
	if err != nil {
		return fmt.Errorf("append message log: %w", err)
	}

	for i, e := range stored {
		entries[i].Id = e.Id
		entries[i].Timestamp = e.Timestamp
	}
	return nil
}

// isNoPartition reports whether err is the refusal of a row for which the partitioned
// table has no partition: a check violation of no constraint.
func isNoPartition(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == checkViolationCode && pgErr.ConstraintName == ""
}

// messageLogDays returns the UTC days of the entries, each once, in order.
func messageLogDays(entries []*store.MessageLogEntry) []time.Time {
	days := make([]time.Time, 0, len(entries))
	for _, e := range entries {
		days = append(days, store.MessageLogDay(e.Timestamp))
	}
	slices.SortFunc(days, time.Time.Compare)
	return slices.CompactFunc(days, time.Time.Equal)
}

// messageLogRow converts an entry that StorableMessageLogEntry returned to a row.
func messageLogRow(e *store.MessageLogEntry) (InsertMessageLogEntriesParams, error) {
	orgId, err := pgUUID(e.OrgId)
	if err != nil {
		return InsertMessageLogEntriesParams{}, fmt.Errorf("invalid org id %q: %w", e.OrgId, err)
	}
	payloadBytes, err := safeIntToInt32(e.PayloadBytes)
	if err != nil {
		return InsertMessageLogEntriesParams{}, fmt.Errorf("payload bytes: %w", err)
	}
	var messageType int16
	switch e.MessageType {
	case store.MessageLogTypeCall, store.MessageLogTypeCallResult, store.MessageLogTypeCallError:
		messageType = int16(e.MessageType) // #nosec G115 -- 2, 3 or 4
	default:
		return InsertMessageLogEntriesParams{}, fmt.Errorf("message type %d is not 2, 3 or 4", e.MessageType)
	}
	return InsertMessageLogEntriesParams{
		ID:               e.Id,
		Ts:               pgtype.Timestamptz{Time: e.Timestamp, Valid: true},
		OrgID:            orgId,
		StationKey:       e.StationKey,
		OcppVersion:      e.OcppVersion,
		Direction:        string(e.Direction),
		MessageType:      messageType,
		Action:           e.Action,
		MessageID:        e.MessageId,
		Payload:          e.Payload,
		ErrorCode:        toNullableTextPtr(e.ErrorCode),
		ErrorDescription: toNullableTextPtr(e.ErrorDescription),
		PayloadBytes:     payloadBytes,
		Truncated:        e.Truncated,
		TraceID:          toNullableTextPtr(e.TraceId),
	}, nil
}

func messageLogEntryFromRow(row OcppMessageLog) *store.MessageLogEntry {
	return &store.MessageLogEntry{
		Id:               row.ID,
		Timestamp:        fromPgTimestamptz(row.Ts),
		OrgId:            uuidString(row.OrgID),
		StationKey:       row.StationKey,
		OcppVersion:      row.OcppVersion,
		Direction:        store.MessageDirection(row.Direction),
		MessageType:      int(row.MessageType),
		Action:           row.Action,
		MessageId:        row.MessageID,
		Payload:          messageLogPayload(row.Payload),
		ErrorCode:        fromNullableTextPtr(row.ErrorCode),
		ErrorDescription: fromNullableTextPtr(row.ErrorDescription),
		PayloadBytes:     int(row.PayloadBytes),
		Truncated:        row.Truncated,
		TraceId:          fromNullableTextPtr(row.TraceID),
	}
}

// messageLogPayload is the payload of a row: nil for NULL.
func messageLogPayload(payload []byte) json.RawMessage {
	if payload == nil {
		return nil
	}
	return payload
}

// QueryMessageLog reads the read replica when one is configured (in a transaction that
// ctx carries: the transaction).
func (s *Store) QueryMessageLog(ctx context.Context, q store.MessageLogQuery) (*store.MessageLogPage, error) {
	if err := store.CheckMessageLogQuery(q); err != nil {
		return nil, fmt.Errorf("query message log: %w", err)
	}
	orgId, err := pgUUID(q.OrgId)
	if err != nil {
		return nil, fmt.Errorf("query message log: invalid org id %q: %w", q.OrgId, err)
	}
	// one more row than the page tells whether there is a next page
	rowLimit, err := safeIntToInt32(q.Limit + 1)
	if err != nil {
		return nil, fmt.Errorf("query message log: %w", err)
	}
	params := QueryMessageLogParams{
		OrgID:      orgId,
		StationKey: q.StationKey,
		FromTs:     pgtype.Timestamptz{Time: store.MessageLogTimestamp(q.From), Valid: true},
		ToTs:       pgtype.Timestamptz{Time: store.MessageLogTimestamp(q.To), Valid: true},
		// empty arrays, not NULL: an empty array selects every action and message type
		Actions:      append([]string{}, q.Actions...),
		MessageTypes: make([]int16, 0, len(q.MessageTypes)),
		MessageID:    toNullableTextPtr(q.MessageId),
		RowLimit:     rowLimit,
	}
	for _, messageType := range q.MessageTypes {
		if messageType >= store.MessageLogTypeCall && messageType <= store.MessageLogTypeCallError {
			params.MessageTypes = append(params.MessageTypes, int16(messageType)) // #nosec G115 -- 2, 3 or 4
		} else {
			// a type that no entry has selects nothing (and stays out of the smallint range)
			params.MessageTypes = append(params.MessageTypes, 0)
		}
	}
	if q.Direction != nil {
		params.Direction = pgtype.Text{String: string(*q.Direction), Valid: true}
	}
	if q.After != nil {
		params.CursorTs = pgtype.Timestamptz{Time: store.MessageLogTimestamp(q.After.Timestamp), Valid: true}
		params.CursorID = pgtype.Int8{Int64: q.After.Id, Valid: true}
	}

	var entries []*store.MessageLogEntry
	if q.Pair {
		entries, err = s.queryMessageLogPaired(ctx, params)
	} else {
		var rows []OcppMessageLog
		rows, err = s.readQueries(ctx).QueryMessageLog(ctx, params)
		for _, row := range rows {
			entries = append(entries, messageLogEntryFromRow(row))
		}
	}
	if err != nil {
		return nil, fmt.Errorf("query message log: %w", err)
	}

	page := &store.MessageLogPage{Entries: []*store.MessageLogEntry{}}
	if len(entries) > q.Limit {
		entries = entries[:q.Limit]
		last := entries[len(entries)-1]
		page.Next = &store.MessageLogCursor{Timestamp: last.Timestamp, Id: last.Id}
	}
	page.Entries = append(page.Entries, entries...)
	return page, nil
}

// queryMessageLogPaired is QueryMessageLog with Pair, written by hand because sqlc types
// the columns of a LEFT JOIN LATERAL as NOT NULL. Its filters are those of the query
// QueryMessageLog for the Calls (message type 2, so not params.MessageTypes); the reply of
// a Call is the first CallResult or CallError of the same org, station and message id in
// the other direction in store.MessageLogPairWindow (one hour) from the Call on.
func (s *Store) queryMessageLogPaired(ctx context.Context, params QueryMessageLogParams) ([]*store.MessageLogEntry, error) {
	rows, err := s.readQueries(ctx).db.Query(ctx, queryMessageLogPairedSQL,
		params.OrgID, params.StationKey, params.FromTs, params.ToTs, params.Actions,
		params.MessageID, params.Direction, params.CursorTs, params.CursorID, params.RowLimit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var entries []*store.MessageLogEntry
	for rows.Next() {
		var call OcppMessageLog
		var reply struct {
			id               pgtype.Int8
			ts               pgtype.Timestamptz
			ocppVersion      pgtype.Text
			direction        pgtype.Text
			messageType      pgtype.Int2
			action           pgtype.Text
			messageId        pgtype.Text
			payload          []byte
			errorCode        pgtype.Text
			errorDescription pgtype.Text
			payloadBytes     pgtype.Int4
			truncated        pgtype.Bool
			traceId          pgtype.Text
		}
		if err := rows.Scan(
			&call.ID, &call.Ts, &call.OrgID, &call.StationKey, &call.OcppVersion, &call.Direction, &call.MessageType,
			&call.Action, &call.MessageID, &call.Payload, &call.ErrorCode, &call.ErrorDescription, &call.PayloadBytes,
			&call.Truncated, &call.TraceID,
			&reply.id, &reply.ts, &reply.ocppVersion, &reply.direction, &reply.messageType, &reply.action,
			&reply.messageId, &reply.payload, &reply.errorCode, &reply.errorDescription, &reply.payloadBytes,
			&reply.truncated, &reply.traceId,
		); err != nil {
			return nil, err
		}
		entry := messageLogEntryFromRow(call)
		if reply.id.Valid {
			entry.Reply = messageLogEntryFromRow(OcppMessageLog{
				ID:               reply.id.Int64,
				Ts:               reply.ts,
				OrgID:            call.OrgID,
				StationKey:       call.StationKey,
				OcppVersion:      reply.ocppVersion.String,
				Direction:        reply.direction.String,
				MessageType:      reply.messageType.Int16,
				Action:           reply.action.String,
				MessageID:        reply.messageId.String,
				Payload:          reply.payload,
				ErrorCode:        reply.errorCode,
				ErrorDescription: reply.errorDescription,
				PayloadBytes:     reply.payloadBytes.Int32,
				Truncated:        reply.truncated.Bool,
				TraceID:          reply.traceId,
			})
		}
		entries = append(entries, entry)
	}
	return entries, rows.Err()
}

// queryMessageLogPairedSQL: the window of the reply is store.MessageLogPairWindow.
const queryMessageLogPairedSQL = `
SELECT c.id, c.ts, c.org_id, c.station_key, c.ocpp_version, c.direction, c.message_type, c.action, c.message_id,
       c.payload, c.error_code, c.error_description, c.payload_bytes, c.truncated, c.trace_id,
       r.id, r.ts, r.ocpp_version, r.direction, r.message_type, r.action, r.message_id,
       r.payload, r.error_code, r.error_description, r.payload_bytes, r.truncated, r.trace_id
FROM ocpp_message_log c
LEFT JOIN LATERAL (
    SELECT x.id, x.ts, x.ocpp_version, x.direction, x.message_type, x.action, x.message_id,
           x.payload, x.error_code, x.error_description, x.payload_bytes, x.truncated, x.trace_id
    FROM ocpp_message_log x
    WHERE x.org_id = c.org_id AND x.station_key = c.station_key AND x.message_id = c.message_id
      AND x.message_type IN (3, 4) AND x.direction <> c.direction
      AND x.ts >= c.ts AND x.ts < c.ts + INTERVAL '1 hour'
    ORDER BY x.ts, x.id
    LIMIT 1
) r ON true
WHERE c.message_type = 2 AND c.org_id = $1 AND c.station_key = $2
  AND c.ts >= $3 AND c.ts < $4
  AND (cardinality($5::text[]) = 0 OR c.action = ANY($5::text[]))
  AND ($6::text IS NULL OR c.message_id = $6::text)
  AND ($7::text IS NULL OR c.direction = $7::text)
  AND ($8::timestamptz IS NULL OR (c.ts, c.id) < ($8::timestamptz, $9::bigint))
ORDER BY c.ts DESC, c.id DESC
LIMIT $10`

// GetMessageExchange reads the read replica when one is configured (in a transaction that
// ctx carries: the transaction).
func (s *Store) GetMessageExchange(ctx context.Context, orgId, stationKey, messageId string, around time.Time, window time.Duration) ([]*store.MessageLogEntry, error) {
	if window < 0 {
		return nil, fmt.Errorf("get message exchange: the window %s is negative", window)
	}
	pgOrgId, err := pgUUID(orgId)
	if err != nil {
		return nil, fmt.Errorf("get message exchange: invalid org id %q: %w", orgId, err)
	}
	rows, err := s.readQueries(ctx).GetMessageExchange(ctx, GetMessageExchangeParams{
		OrgID:      pgOrgId,
		StationKey: stationKey,
		MessageID:  messageId,
		FromTs:     pgtype.Timestamptz{Time: store.MessageLogTimestamp(around.Add(-window)), Valid: true},
		ToTs:       pgtype.Timestamptz{Time: store.MessageLogTimestamp(around.Add(window)), Valid: true},
	})
	if err != nil {
		return nil, fmt.Errorf("get message exchange: %w", err)
	}
	frames := make([]*store.MessageLogEntry, len(rows))
	for i, row := range rows {
		frames[i] = messageLogEntryFromRow(row)
	}
	return frames, nil
}

// DeleteMessageLogForOrg deletes the rows of the org from every partition, in a
// transaction that ctx carries when there is one, otherwise on the primary.
func (s *Store) DeleteMessageLogForOrg(ctx context.Context, orgId string) (int64, error) {
	pgOrgId, err := pgUUID(orgId)
	if err != nil {
		return 0, fmt.Errorf("delete message log for org: invalid org id %q: %w", orgId, err)
	}
	deleted, err := s.writeQueries(ctx).DeleteMessageLogForOrg(ctx, pgOrgId)
	if err != nil {
		return 0, fmt.Errorf("delete message log for org: %w", err)
	}
	return deleted, nil
}
