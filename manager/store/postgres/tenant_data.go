// SPDX-License-Identifier: Apache-2.0

package postgres

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/thoughtworks/maeve-csms/manager/store"
)

func tenantDataJobFromRow(row TenantDataJob) (*store.TenantDataJob, error) {
	job := &store.TenantDataJob{
		Id:          uuidString(row.ID),
		OrgId:       uuidString(row.OrgID),
		Kind:        store.TenantDataJobKind(row.Kind),
		Status:      store.TenantDataJobStatus(row.Status),
		Params:      json.RawMessage(row.Params),
		RequestedBy: row.RequestedBy,
		FileId:      optionalUUIDString(row.FileID),
		ObjectKey:   fromPgText(row.ObjectKey),
		Sha256:      fromPgText(row.Sha256),
		SizeBytes:   fromNullInt64(row.SizeBytes),
		Error:       fromPgText(row.Error),
		Attempts:    int(row.Attempts),
		CreatedAt:   fromPgTimestamptz(row.CreatedAt).UTC(),
		StartedAt:   fromNullTimestamptz(row.StartedAt),
		HeartbeatAt: fromNullTimestamptz(row.HeartbeatAt),
		CompletedAt: fromNullTimestamptz(row.CompletedAt),
	}
	for _, t := range []*time.Time{job.StartedAt, job.HeartbeatAt, job.CompletedAt} {
		if t != nil {
			*t = t.UTC()
		}
	}
	if err := json.Unmarshal(row.Counts, &job.Counts); err != nil {
		return nil, fmt.Errorf("tenant data job %s: the counts are not a JSON object of numbers", job.Id)
	}
	if job.Counts == nil {
		job.Counts = map[string]int64{}
	}
	return job, nil
}

func tenantDataJobKinds(kinds []store.TenantDataJobKind) []string {
	names := make([]string, len(kinds))
	for i, kind := range kinds {
		names[i] = string(kind)
	}
	return names
}

func tenantDataTimestamptz(t time.Time) pgtype.Timestamptz {
	return pgtype.Timestamptz{Time: store.TenantDataTimestamp(t), Valid: true}
}

// createTenantDataJobTries is how often CreateTenantDataJob looks again when the insert
// stored nothing and no active job is found: the active job of the org ended in between.
const createTenantDataJobTries = 3

func (s *Store) CreateTenantDataJob(ctx context.Context, job *store.TenantDataJob) (*store.TenantDataJob, bool, error) {
	if err := store.CheckTenantDataJob(job); err != nil {
		return nil, false, err
	}
	orgId, err := pgUUID(job.OrgId)
	if err != nil {
		return nil, false, fmt.Errorf("create tenant data job: %w", err)
	}
	id := job.Id
	if id == "" {
		generated, err := uuid.NewV7()
		if err != nil {
			return nil, false, fmt.Errorf("create tenant data job: %w", err)
		}
		id = generated.String()
	}
	jobId, err := pgUUID(id)
	if err != nil {
		return nil, false, fmt.Errorf("create tenant data job: %w", err)
	}
	params := []byte(job.Params)
	if len(params) == 0 {
		params = []byte(`{}`)
	}
	createdAt := job.CreatedAt
	if createdAt.IsZero() {
		createdAt = time.Now()
	}

	q := s.writeQueries(ctx)
	for try := 0; try < createTenantDataJobTries; try++ {
		row, err := q.InsertTenantDataJob(ctx, InsertTenantDataJobParams{
			ID:          jobId,
			OrgID:       orgId,
			Kind:        string(job.Kind),
			Params:      params,
			RequestedBy: job.RequestedBy,
			CreatedAt:   tenantDataTimestamptz(createdAt),
		})
		if err == nil {
			created, err := tenantDataJobFromRow(row)
			return created, err == nil, err
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return nil, false, fmt.Errorf("create tenant data job: %w", err)
		}
		active, err := q.GetActiveTenantDataJob(ctx, GetActiveTenantDataJobParams{OrgID: orgId, Kind: string(job.Kind)})
		if err == nil {
			existing, err := tenantDataJobFromRow(active)
			return existing, false, err
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return nil, false, fmt.Errorf("create tenant data job: %w", err)
		}
		taken, err := q.TenantDataJobExists(ctx, jobId)
		if err != nil {
			return nil, false, fmt.Errorf("create tenant data job: %w", err)
		}
		if taken {
			return nil, false, fmt.Errorf("tenant data job %s: %w", id, store.ErrAlreadyExists)
		}
	}
	return nil, false, fmt.Errorf("create tenant data job for org %s: the active job of the org keeps changing", job.OrgId)
}

func (s *Store) GetTenantDataJob(ctx context.Context, orgId, jobId string) (*store.TenantDataJob, error) {
	org, orgErr := pgUUID(orgId)
	id, idErr := pgUUID(jobId)
	if orgErr != nil || idErr != nil {
		// what is not an id names no job
		return nil, fmt.Errorf("tenant data job %s: %w", jobId, store.ErrNotFound)
	}
	row, err := s.readQueries(ctx).GetTenantDataJob(ctx, GetTenantDataJobParams{OrgID: org, ID: id})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, fmt.Errorf("tenant data job %s: %w", jobId, store.ErrNotFound)
	}
	if err != nil {
		return nil, fmt.Errorf("get tenant data job %s: %w", jobId, err)
	}
	return tenantDataJobFromRow(row)
}

func (s *Store) LatestTenantDataJob(ctx context.Context, orgId string, kind store.TenantDataJobKind, status *store.TenantDataJobStatus) (*store.TenantDataJob, error) {
	org, err := pgUUID(orgId)
	if err != nil {
		return nil, fmt.Errorf("latest %s job of org %s: %w", kind, orgId, store.ErrNotFound)
	}
	var wanted pgtype.Text
	if status != nil {
		wanted = pgtype.Text{String: string(*status), Valid: true}
	}
	row, err := s.readQueries(ctx).LatestTenantDataJob(ctx, LatestTenantDataJobParams{OrgID: org, Kind: string(kind), Status: wanted})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, fmt.Errorf("latest %s job of org %s: %w", kind, orgId, store.ErrNotFound)
	}
	if err != nil {
		return nil, fmt.Errorf("latest %s job of org %s: %w", kind, orgId, err)
	}
	return tenantDataJobFromRow(row)
}

func (s *Store) ClaimTenantDataJob(ctx context.Context, kinds []store.TenantDataJobKind, now time.Time, staleAfter time.Duration, maxAttempts int) (*store.TenantDataJob, error) {
	attempts, err := safeIntToInt32(maxAttempts)
	if err != nil {
		return nil, fmt.Errorf("claim tenant data job: %w", err)
	}
	row, err := s.writeQueries(ctx).ClaimTenantDataJob(ctx, ClaimTenantDataJobParams{
		Now:         tenantDataTimestamptz(now),
		Kinds:       tenantDataJobKinds(kinds),
		StaleBefore: tenantDataTimestamptz(now.Add(-staleAfter)),
		MaxAttempts: attempts,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, fmt.Errorf("claim tenant data job: %w", store.ErrNotFound)
	}
	if err != nil {
		return nil, fmt.Errorf("claim tenant data job: %w", err)
	}
	return tenantDataJobFromRow(row)
}

// tenantDataJobGone says why a write that needs the job running in an attempt wrote
// nothing: there is no such job, or its state does not allow the write.
func (s *Store) tenantDataJobGone(ctx context.Context, jobId string, id pgtype.UUID) error {
	exists, err := s.writeQueries(ctx).TenantDataJobExists(ctx, id)
	if err != nil {
		return fmt.Errorf("tenant data job %s: %w", jobId, err)
	}
	if !exists {
		return fmt.Errorf("tenant data job %s: %w", jobId, store.ErrNotFound)
	}
	return fmt.Errorf("tenant data job %s: %w: it is not running in this attempt", jobId, store.ErrInvalidState)
}

func (s *Store) HeartbeatTenantDataJob(ctx context.Context, jobId string, attempt int, now time.Time) error {
	id, err := pgUUID(jobId)
	if err != nil {
		return fmt.Errorf("tenant data job %s: %w", jobId, store.ErrNotFound)
	}
	n, err := safeIntToInt32(attempt)
	if err != nil {
		return fmt.Errorf("heartbeat of tenant data job %s: %w", jobId, err)
	}
	rows, err := s.writeQueries(ctx).HeartbeatTenantDataJob(ctx, HeartbeatTenantDataJobParams{
		Now: tenantDataTimestamptz(now), ID: id, Attempt: n,
	})
	if err != nil {
		return fmt.Errorf("heartbeat of tenant data job %s: %w", jobId, err)
	}
	if rows == 0 {
		return s.tenantDataJobGone(ctx, jobId, id)
	}
	return nil
}

func (s *Store) FinishTenantDataJob(ctx context.Context, job *store.TenantDataJob) error {
	if err := store.CheckTenantDataJobResult(job); err != nil {
		return err
	}
	id, err := pgUUID(job.Id)
	if err != nil {
		return fmt.Errorf("tenant data job %s: %w", job.Id, store.ErrNotFound)
	}
	attempt, err := safeIntToInt32(job.Attempts)
	if err != nil {
		return fmt.Errorf("finish tenant data job %s: %w", job.Id, err)
	}
	var fileId pgtype.UUID
	if job.FileId != nil {
		if fileId, err = pgUUID(*job.FileId); err != nil {
			return fmt.Errorf("finish tenant data job %s: %w", job.Id, err)
		}
	}
	counts := job.Counts
	if counts == nil {
		counts = map[string]int64{}
	}
	encoded, err := json.Marshal(counts)
	if err != nil {
		return fmt.Errorf("finish tenant data job %s: %w", job.Id, err)
	}
	rows, err := s.writeQueries(ctx).FinishTenantDataJob(ctx, FinishTenantDataJobParams{
		Status:      string(job.Status),
		FileID:      fileId,
		ObjectKey:   toPgText(job.ObjectKey),
		Sha256:      toPgText(job.Sha256),
		SizeBytes:   toNullInt64(job.SizeBytes),
		Counts:      encoded,
		Error:       toPgText(job.Error),
		CompletedAt: tenantDataTimestamptz(*job.CompletedAt),
		ID:          id,
		Attempt:     attempt,
	})
	if err != nil {
		return fmt.Errorf("finish tenant data job %s: %w", job.Id, err)
	}
	if rows == 0 {
		return s.tenantDataJobGone(ctx, job.Id, id)
	}
	return nil
}

func (s *Store) FailStaleTenantDataJobs(ctx context.Context, kinds []store.TenantDataJobKind, now time.Time, staleAfter time.Duration, maxAttempts int, reason string) ([]*store.TenantDataJob, error) {
	if reason == "" {
		return nil, errors.New("fail stale tenant data jobs: no reason")
	}
	attempts, err := safeIntToInt32(maxAttempts)
	if err != nil {
		return nil, fmt.Errorf("fail stale tenant data jobs: %w", err)
	}
	rows, err := s.writeQueries(ctx).FailStaleTenantDataJobs(ctx, FailStaleTenantDataJobsParams{
		Reason:      pgtype.Text{String: reason, Valid: true},
		Now:         tenantDataTimestamptz(now),
		Kinds:       tenantDataJobKinds(kinds),
		StaleBefore: tenantDataTimestamptz(now.Add(-staleAfter)),
		MaxAttempts: attempts,
	})
	if err != nil {
		return nil, fmt.Errorf("fail stale tenant data jobs: %w", err)
	}
	jobs := make([]*store.TenantDataJob, 0, len(rows))
	for _, row := range rows {
		job, err := tenantDataJobFromRow(row)
		if err != nil {
			return nil, err
		}
		jobs = append(jobs, job)
	}
	// oldest first, as they are claimed
	slices.SortFunc(jobs, func(a, b *store.TenantDataJob) int {
		return cmp.Or(a.CreatedAt.Compare(b.CreatedAt), cmp.Compare(a.Id, b.Id))
	})
	return jobs, nil
}

// The statements that export the datasets are made from store.TenantDatasets, once: the
// names of the tables and the columns come from there and from nowhere else, and they are
// checked to be plain identifiers before they are put into SQL.
var (
	tenantDatasetStatementsOnce sync.Once
	tenantDatasetStatements     map[store.TenantDataset]string
	errTenantDatasetStatements  error
)

func quoteIdentifier(name string) string {
	return `"` + name + `"`
}

// TenantDatasetStatement returns the statement that exports a dataset: it selects the
// exported columns of the rows of one org, by name, in the order of the dataset, and
// gives each row as one JSON object. $1 is the id of the org.
func TenantDatasetStatement(d *store.TenantDatasetSpec) (string, error) {
	if err := store.CheckTenantDatasets([]store.TenantDatasetSpec{*d}, nil); err != nil {
		return "", err
	}
	columns := make([]string, len(d.Columns))
	for i, c := range d.Columns {
		columns[i] = "t." + quoteIdentifier(c.Name)
	}
	order := make([]string, len(d.OrderBy))
	for i, name := range d.OrderBy {
		order[i] = "t." + quoteIdentifier(name)
	}
	var owner string
	switch d.Owner {
	case store.TenantDataOwnerOrg:
		owner = `t."org_id" = $1`
	case store.TenantDataOwnerStation:
		owner = `t."charge_station_id" IN (SELECT cs.charge_station_id FROM charge_stations cs WHERE cs.org_id = $1)`
	case store.TenantDataOwnerTransaction:
		owner = `(t."charge_station_id", t."transaction_id") IN (SELECT tx.charge_station_id, tx.id FROM transactions tx WHERE tx.org_id = $1)`
	case store.TenantDataOwnerTariff:
		owner = `t."tariff_id" IN (SELECT tf.id FROM tariffs tf WHERE tf.org_id = $1)`
	default:
		return "", fmt.Errorf("dataset %s: unknown owner %q", d.Name, d.Owner)
	}
	return "SELECT row_to_json(r) FROM (SELECT " + strings.Join(columns, ", ") +
		" FROM " + quoteIdentifier(d.Table) + " t WHERE " + owner +
		" ORDER BY " + strings.Join(order, ", ") + ") r", nil
}

func tenantDatasetStatement(name store.TenantDataset) (string, error) {
	tenantDatasetStatementsOnce.Do(func() {
		if err := store.CheckTenantDatasets(store.TenantDatasets, store.TenantDataExcludedTables); err != nil {
			errTenantDatasetStatements = err
			return
		}
		statements := make(map[store.TenantDataset]string, len(store.TenantDatasets))
		for i := range store.TenantDatasets {
			statement, err := TenantDatasetStatement(&store.TenantDatasets[i])
			if err != nil {
				errTenantDatasetStatements = err
				return
			}
			statements[store.TenantDatasets[i].Name] = statement
		}
		tenantDatasetStatements = statements
	})
	if errTenantDatasetStatements != nil {
		return "", errTenantDatasetStatements
	}
	statement, found := tenantDatasetStatements[name]
	if !found {
		return "", fmt.Errorf("unknown tenant dataset %q", name)
	}
	return statement, nil
}

// ExportTenantDataset reads the rows of the dataset with one statement and hands them on
// one by one as they come from the database: they are never all in memory. It reads from
// the read replica when one is configured. The statement runs in a read-only transaction
// of its own with the time zone UTC, so that the times read the same whatever the time
// zone of the database is; a dataset is one snapshot, two datasets are not.
func (s *Store) ExportTenantDataset(ctx context.Context, orgId string, dataset store.TenantDataset, emit func(row json.RawMessage) error) (int64, error) {
	spec, found := store.FindTenantDataset(dataset)
	if !found {
		return 0, fmt.Errorf("unknown tenant dataset %q", dataset)
	}
	if emit == nil {
		return 0, fmt.Errorf("export dataset %s: nothing takes the rows", dataset)
	}
	if err := ctx.Err(); err != nil {
		return 0, fmt.Errorf("export dataset %s: %w", dataset, err)
	}
	statement, err := tenantDatasetStatement(dataset)
	if err != nil {
		return 0, err
	}
	org, err := pgUUID(orgId)
	if err != nil {
		return 0, fmt.Errorf("export dataset %s: %w", dataset, err)
	}

	var tx pgx.Tx
	if outer := txFrom(ctx); outer != nil {
		tx, err = outer.Begin(ctx)
	} else {
		tx, err = s.readPool.BeginTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly})
	}
	if err != nil {
		return 0, fmt.Errorf("export dataset %s: %w", dataset, err)
	}
	// nothing is written: the rollback ends the transaction, and the time zone with it
	defer rollback(ctx, tx)

	if _, err := tx.Exec(ctx, "SET LOCAL TIME ZONE 'UTC'"); err != nil {
		return 0, fmt.Errorf("export dataset %s: %w", dataset, err)
	}
	rows, err := tx.Query(ctx, statement, org)
	if err != nil {
		return 0, fmt.Errorf("export dataset %s: %w", dataset, err)
	}
	defer rows.Close()

	var count int64
	for rows.Next() {
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			return count, fmt.Errorf("export dataset %s: %w", dataset, err)
		}
		var values map[string]json.RawMessage
		if err := json.Unmarshal(raw, &values); err != nil {
			return count, fmt.Errorf("export dataset %s: a row is not a JSON object", dataset)
		}
		row, err := spec.EncodeRow(values)
		if err != nil {
			return count, err
		}
		if err := emit(row); err != nil {
			return count, err
		}
		count++
	}
	if err := rows.Err(); err != nil {
		return count, fmt.Errorf("export dataset %s: %w", dataset, err)
	}
	return count, nil
}

// The statements that read the sets of the legal archive are made from
// store.TenantArchiveSets, once, as the statements of the datasets are.
var (
	tenantArchiveStatementsOnce sync.Once
	tenantArchiveStatements     map[store.TenantArchiveSet]string
	errTenantArchiveStatements  error
)

// TenantArchiveStatement returns the statement that reads a set of the legal archive: it
// selects the columns of the set by name, of the rows that belong to the archive of one
// org, in the order of the set, and gives each row as one JSON object. $1 is the id of
// the org, and every part of the statement that reads a table with an org filters by it.
func TenantArchiveStatement(a *store.TenantArchiveSetSpec) (string, error) {
	rows, err := a.Rows()
	if err != nil {
		return "", err
	}
	if err := store.CheckTenantDatasets([]store.TenantDatasetSpec{*rows}, nil); err != nil {
		return "", err
	}
	columns := make([]string, len(rows.Columns))
	for i, c := range rows.Columns {
		columns[i] = "t." + quoteIdentifier(c.Name)
	}
	order := make([]string, len(rows.OrderBy))
	for i, name := range rows.OrderBy {
		order[i] = "t." + quoteIdentifier(name)
	}
	// the CDRs of the org: what the other sets are chosen by
	const cdrsOfTheOrg = `FROM cdrs c WHERE c.org_id = $1`
	var member string
	switch a.Name {
	case store.TenantArchiveCdrs:
		member = `t."org_id" = $1`
	case store.TenantArchiveSessions:
		// a transaction that was made before its charge station had an org has the org
		// of no tenant, and its CDR the org of the charge station
		member = `(t."charge_station_id", t."id") IN (SELECT c.station_key, c.transaction_id ` + cdrsOfTheOrg + `)` +
			` AND t."org_id" IN ($1, '` + store.LegacyOrgId + `'::uuid)`
	case store.TenantArchiveTariffVersions:
		member = `(t."tariff_id", t."version") IN (SELECT c.tariff_id, c.tariff_version ` + cdrsOfTheOrg +
			` AND c.tariff_id IS NOT NULL AND c.tariff_version IS NOT NULL)` +
			` AND t."tariff_id" IN (SELECT tf.id FROM tariffs tf WHERE tf.org_id = $1)`
	default:
		return "", fmt.Errorf("archive set %s: the store does not know which rows belong to it", a.Name)
	}
	return "SELECT row_to_json(r) FROM (SELECT " + strings.Join(columns, ", ") +
		" FROM " + quoteIdentifier(rows.Table) + " t WHERE " + member +
		" ORDER BY " + strings.Join(order, ", ") + ") r", nil
}

func tenantArchiveStatement(name store.TenantArchiveSet) (string, error) {
	tenantArchiveStatementsOnce.Do(func() {
		if err := store.CheckTenantArchiveSets(store.TenantArchiveSets, store.TenantDatasets); err != nil {
			errTenantArchiveStatements = err
			return
		}
		statements := make(map[store.TenantArchiveSet]string, len(store.TenantArchiveSets))
		for i := range store.TenantArchiveSets {
			statement, err := TenantArchiveStatement(&store.TenantArchiveSets[i])
			if err != nil {
				errTenantArchiveStatements = err
				return
			}
			statements[store.TenantArchiveSets[i].Name] = statement
		}
		tenantArchiveStatements = statements
	})
	if errTenantArchiveStatements != nil {
		return "", errTenantArchiveStatements
	}
	statement, found := tenantArchiveStatements[name]
	if !found {
		return "", fmt.Errorf("unknown set of the legal archive %q", name)
	}
	return statement, nil
}

// tenantArchiveSnapshot reads the sets of the legal archive of one org in one transaction.
type tenantArchiveSnapshot struct {
	tx  pgx.Tx
	org pgtype.UUID
	// closed is set when the transaction ended: the snapshot is gone
	closed atomic.Bool
}

func (a *tenantArchiveSnapshot) ReadSet(ctx context.Context, set store.TenantArchiveSet, emit func(row json.RawMessage) error) (int64, error) {
	spec, found := store.FindTenantArchiveSet(set)
	if !found {
		return 0, fmt.Errorf("unknown set of the legal archive %q", set)
	}
	if emit == nil {
		return 0, fmt.Errorf("archive set %s: nothing takes the rows", set)
	}
	if a.closed.Load() {
		return 0, fmt.Errorf("archive set %s: the snapshot is closed", set)
	}
	statement, err := tenantArchiveStatement(set)
	if err != nil {
		return 0, err
	}
	encode, err := spec.Rows()
	if err != nil {
		return 0, err
	}
	rows, err := a.tx.Query(ctx, statement, a.org)
	if err != nil {
		return 0, fmt.Errorf("archive set %s: %w", set, err)
	}
	defer rows.Close()

	var count int64
	for rows.Next() {
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			return count, fmt.Errorf("archive set %s: %w", set, err)
		}
		var values map[string]json.RawMessage
		if err := json.Unmarshal(raw, &values); err != nil {
			return count, fmt.Errorf("archive set %s: a row is not a JSON object", set)
		}
		row, err := encode.EncodeRow(values)
		if err != nil {
			return count, err
		}
		if err := emit(row); err != nil {
			return count, err
		}
		count++
	}
	if err := rows.Err(); err != nil {
		return count, fmt.Errorf("archive set %s: %w", set, err)
	}
	return count, nil
}

// ReadTenantArchive opens one read-only transaction with the isolation REPEATABLE READ on
// the primary and reads every set in it: PostgreSQL then answers every statement from the
// snapshot that the first of them took, so the sets fit together and the number of the
// CDRs is exact for that moment. It does not read from a replica: a replica can be behind,
// and what the purge later compares with is on the primary. The transaction is open as
// long as read runs, which holds back the clean-up of dead rows in the database for that
// time; it writes nothing and locks no row. The times are in UTC.
func (s *Store) ReadTenantArchive(ctx context.Context, orgId string, read func(snapshot store.TenantArchiveSnapshot) error) error {
	if read == nil {
		return fmt.Errorf("read tenant archive: nothing reads the snapshot")
	}
	if txFrom(ctx) != nil {
		return fmt.Errorf("read tenant archive: the snapshot is a transaction of its own and cannot be read inside another")
	}
	org, err := pgUUID(orgId)
	if err != nil {
		return fmt.Errorf("read tenant archive: %w", err)
	}
	if _, err := tenantArchiveStatement(store.TenantArchiveCdrs); err != nil {
		return err
	}
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return fmt.Errorf("read tenant archive: %w", err)
	}
	snapshot := &tenantArchiveSnapshot{tx: tx, org: org}
	// nothing is written: the rollback ends the transaction, and the time zone with it
	defer func() {
		snapshot.closed.Store(true)
		rollback(ctx, tx)
	}()
	if _, err := tx.Exec(ctx, "SET LOCAL TIME ZONE 'UTC'"); err != nil {
		return fmt.Errorf("read tenant archive: %w", err)
	}
	return read(snapshot)
}
