// SPDX-License-Identifier: Apache-2.0

package postgres

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/thoughtworks/maeve-csms/manager/store"
)

// The partitions of ocpp_message_log are managed with raw pgx statements, not with sqlc:
// their names are made from a date. A partition holds one UTC day and is named
// ocpp_message_log_pYYYYMMDD; the name is made from time.Format only and quoted with
// pgx.Identifier, so nothing else ever reaches the statements.
//
// A partition is attached, not created with PARTITION OF: CREATE TABLE ... PARTITION OF
// takes an ACCESS EXCLUSIVE lock on the whole table, which would stop every insert and
// every read of the message log while it waits for its lock (behind a long pg_dump, for
// example). ATTACH PARTITION takes SHARE UPDATE EXCLUSIVE, which lets them go on, and
// checks the new table, which is empty, at once.
//
// Old partitions are detached CONCURRENTLY, which takes the same lock, and then dropped as
// tables of their own. DETACH ... CONCURRENTLY runs in two transactions and cannot run in
// a transaction block; when it is interrupted between the two, the partition stays
// "detach pending", and PostgreSQL refuses to detach any other partition of the table
// until that detach is finished (DETACH ... FINALIZE). PruneMessageLog finishes it first.

const (
	messageLogTable           = "ocpp_message_log"
	messageLogPartitionPrefix = "ocpp_message_log_p"
	messageLogPartitionLayout = "20060102"
	// the keys (hashtext) of the advisory locks: one for the creation of partitions, held
	// by a transaction, and one for the prune, held by a session while it runs
	messageLogPartitionsLock = "ocpp_message_log_partitions"
	messageLogPruneLock      = "ocpp_message_log_prune"
)

// messageLogPartition is a table of a day of the message log: a partition of
// ocpp_message_log, or a table of that name that is no partition (detached, not dropped).
type messageLogPartition struct {
	name     string
	day      time.Time
	attached bool
	// pending says that the partition is detach pending: a DETACH ... CONCURRENTLY was
	// interrupted
	pending bool
}

func messageLogPartitionName(day time.Time) string {
	return messageLogPartitionPrefix + day.Format(messageLogPartitionLayout)
}

// messageLogPartitionDay returns the day of a partition name, false for a name that is not
// one of ocpp_message_log_pYYYYMMDD with a date that exists.
func messageLogPartitionDay(name string) (time.Time, bool) {
	if len(name) != len(messageLogPartitionPrefix)+len(messageLogPartitionLayout) ||
		name[:len(messageLogPartitionPrefix)] != messageLogPartitionPrefix {
		return time.Time{}, false
	}
	day, err := time.ParseInLocation(messageLogPartitionLayout, name[len(messageLogPartitionPrefix):], time.UTC)
	if err != nil || messageLogPartitionName(day) != name {
		return time.Time{}, false
	}
	return day, true
}

// partitionBound is a bound of a partition as an SQL literal.
func partitionBound(day time.Time) string {
	return "'" + day.UTC().Format(time.RFC3339) + "'"
}

type querier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}

// listMessageLogPartitions returns the schema of ocpp_message_log and the tables of its
// days in that schema: its partitions, and the tables of the same names that are no
// partition of any table. Partitions that are named otherwise are not listed, and are
// never touched.
func listMessageLogPartitions(ctx context.Context, db querier) (string, []messageLogPartition, error) {
	var schema string
	rows, err := db.Query(ctx, `
		SELECT n.nspname FROM pg_class p JOIN pg_namespace n ON n.oid = p.relnamespace
		WHERE p.oid = $1::regclass`, messageLogTable)
	if err == nil {
		schema, err = pgx.CollectExactlyOneRow(rows, pgx.RowTo[string])
	}
	if err != nil {
		return "", nil, fmt.Errorf("the schema of %s: %w", messageLogTable, err)
	}

	rows, err = db.Query(ctx, `
		SELECT c.relname, i.inhrelid IS NOT NULL, COALESCE(i.inhdetachpending, false)
		FROM pg_class p
		JOIN pg_class c ON c.relnamespace = p.relnamespace AND c.relkind = 'r'
		LEFT JOIN pg_inherits i ON i.inhrelid = c.oid AND i.inhparent = p.oid
		WHERE p.oid = $1::regclass
		  AND c.relname LIKE 'ocpp\_message\_log\_p%'
		  AND (i.inhrelid IS NOT NULL OR NOT EXISTS (SELECT 1 FROM pg_inherits o WHERE o.inhrelid = c.oid))
		ORDER BY c.relname`, messageLogTable)
	if err != nil {
		return "", nil, fmt.Errorf("list the partitions of %s: %w", messageLogTable, err)
	}
	defer rows.Close()

	var partitions []messageLogPartition
	for rows.Next() {
		var p messageLogPartition
		if err := rows.Scan(&p.name, &p.attached, &p.pending); err != nil {
			return "", nil, fmt.Errorf("list the partitions of %s: %w", messageLogTable, err)
		}
		day, ok := messageLogPartitionDay(p.name)
		if !ok {
			continue
		}
		p.day = day
		partitions = append(partitions, p)
	}
	if err := rows.Err(); err != nil {
		return "", nil, fmt.Errorf("list the partitions of %s: %w", messageLogTable, err)
	}
	return schema, partitions, nil
}

// EnsureMessageLogPartitions attaches a partition for each UTC day of [day(from),
// day(from)+days) that has none, in one transaction on the primary under an advisory lock,
// so that several instances of the manager can call it at the same time.
func (s *Store) EnsureMessageLogPartitions(ctx context.Context, from time.Time, days int) error {
	if from.IsZero() {
		return errors.New("ensure message log partitions: no time")
	}
	if days < 1 {
		return fmt.Errorf("ensure message log partitions: days must be at least 1, got %d", days)
	}
	first := store.MessageLogDay(from)
	list := make([]time.Time, days)
	for i := range list {
		list[i] = first.AddDate(0, 0, i)
	}
	if err := s.ensureMessageLogPartitions(ctx, list); err != nil {
		return fmt.Errorf("ensure message log partitions: %w", err)
	}
	return nil
}

// ensureMessageLogPartitions attaches a partition for each of the days (midnight UTC) that
// has none. A table of the name of a day that is no partition is an error: it holds the
// data of that day, which a prune detached (it is dropped by the next prune when it is old
// enough) or someone detached by hand.
func (s *Store) ensureMessageLogPartitions(ctx context.Context, days []time.Time) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	committed := false
	defer func() {
		if !committed {
			rollback(ctx, tx)
		}
	}()

	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext($1))`, messageLogPartitionsLock); err != nil {
		return err
	}
	schema, partitions, err := listMessageLogPartitions(ctx, tx)
	if err != nil {
		return err
	}
	existing := make(map[string]messageLogPartition, len(partitions))
	for _, p := range partitions {
		existing[p.name] = p
	}

	parent := pgx.Identifier{schema, messageLogTable}.Sanitize()
	var created []string
	for _, day := range days {
		name := messageLogPartitionName(day)
		if p, ok := existing[name]; ok {
			if p.attached {
				continue
			}
			return fmt.Errorf("the table %s.%s is not a partition of %s: it holds the data of %s that a prune "+
				"or someone else detached; drop it, or attach it again", schema, name, messageLogTable, day.Format(time.DateOnly))
		}
		table := pgx.Identifier{schema, name}.Sanitize()
		if _, err := tx.Exec(ctx, "CREATE TABLE "+table+" (LIKE "+parent+" INCLUDING DEFAULTS INCLUDING CONSTRAINTS)"); err != nil {
			return fmt.Errorf("create %s: %w", name, err)
		}
		if _, err := tx.Exec(ctx, "ALTER TABLE "+parent+" ATTACH PARTITION "+table+
			" FOR VALUES FROM ("+partitionBound(day)+") TO ("+partitionBound(day.AddDate(0, 0, 1))+")"); err != nil {
			return fmt.Errorf("attach %s: %w", name, err)
		}
		existing[name] = messageLogPartition{name: name, day: day, attached: true}
		created = append(created, name)
	}

	committed = true
	if err := tx.Commit(ctx); err != nil {
		return err
	}
	if len(created) > 0 {
		slog.Info("created message log partitions", "partitions", created)
	}
	return nil
}

// PruneMessageLog detaches and drops the partitions of the days before the UTC day of
// before (that day is kept) and returns how many it dropped. It runs on one connection of
// the primary that holds an advisory lock, outside a transaction (DETACH ... CONCURRENTLY
// cannot run in one); when another instance holds the lock, it does nothing and returns 0.
//
// A detach that was interrupted is finished first, whatever its day: while it is pending,
// PostgreSQL refuses to detach any other partition. Its table is dropped when its day is
// old enough, and otherwise stays as a table of its own (a warning says so). A table of a
// day that was detached and not dropped is dropped when the day is old enough. Each
// partition is detached CONCURRENTLY, which waits for the transactions that use the
// message log and started before it, but lets inserts and queries go on.
func (s *Store) PruneMessageLog(ctx context.Context, before time.Time) (int, error) {
	if before.IsZero() {
		return 0, errors.New("prune message log: no time")
	}
	cutoff := store.MessageLogDay(before)

	conn, err := s.pool.Acquire(ctx)
	if err != nil {
		return 0, fmt.Errorf("prune message log: %w", err)
	}
	var locked bool
	if err := conn.QueryRow(ctx, `SELECT pg_try_advisory_lock(hashtext($1))`, messageLogPruneLock).Scan(&locked); err != nil {
		conn.Release()
		return 0, fmt.Errorf("prune message log: %w", err)
	}
	if !locked {
		conn.Release()
		slog.Info("the message log is being pruned by another instance")
		return 0, nil
	}
	defer releasePruneLock(ctx, conn)

	removed, err := pruneMessageLog(ctx, conn, cutoff)
	if err != nil {
		return removed, fmt.Errorf("prune message log: %w", err)
	}
	return removed, nil
}

func pruneMessageLog(ctx context.Context, conn *pgxpool.Conn, cutoff time.Time) (int, error) {
	schema, partitions, err := listMessageLogPartitions(ctx, conn)
	if err != nil {
		return 0, err
	}
	parent := pgx.Identifier{schema, messageLogTable}.Sanitize()
	removed := 0
	drop := func(p messageLogPartition) error {
		if _, err := conn.Exec(ctx, "DROP TABLE IF EXISTS "+pgx.Identifier{schema, p.name}.Sanitize()); err != nil {
			return fmt.Errorf("drop %s: %w", p.name, err)
		}
		removed++
		return nil
	}

	for _, p := range partitions {
		if !p.pending {
			continue
		}
		if _, err := conn.Exec(ctx, "ALTER TABLE "+parent+" DETACH PARTITION "+pgx.Identifier{schema, p.name}.Sanitize()+" FINALIZE"); err != nil {
			return removed, fmt.Errorf("finish the detach of %s: %w", p.name, err)
		}
		if !p.day.Before(cutoff) {
			slog.Warn("finished an interrupted detach of a message log partition that is not old enough to be dropped: "+
				"its table stays, and the day has no partition", "table", p.name)
			continue
		}
		slog.Warn("finished an interrupted detach of a message log partition", "table", p.name)
		if err := drop(p); err != nil {
			return removed, err
		}
	}

	for _, p := range partitions {
		if p.pending || !p.day.Before(cutoff) {
			continue
		}
		if p.attached {
			if _, err := conn.Exec(ctx, "ALTER TABLE "+parent+" DETACH PARTITION "+pgx.Identifier{schema, p.name}.Sanitize()+" CONCURRENTLY"); err != nil {
				return removed, fmt.Errorf("detach %s: %w", p.name, err)
			}
		} else {
			slog.Warn("dropping a message log table that was detached and not dropped", "table", p.name)
		}
		if err := drop(p); err != nil {
			return removed, err
		}
	}
	return removed, nil
}

// releasePruneLock gives the advisory lock of the prune back and the connection to the
// pool. When the unlock fails (the connection broke, or a context that ended closed it),
// the connection is closed, which releases the lock, and the pool drops it: a connection
// that still held the lock must not go back to the pool.
func releasePruneLock(ctx context.Context, conn *pgxpool.Conn) {
	unlockCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), rollbackTimeout)
	defer cancel()
	if _, err := conn.Exec(unlockCtx, `SELECT pg_advisory_unlock(hashtext($1))`, messageLogPruneLock); err != nil {
		_ = conn.Conn().Close(unlockCtx)
	}
	conn.Release()
}
