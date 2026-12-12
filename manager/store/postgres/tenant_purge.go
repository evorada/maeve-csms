// SPDX-License-Identifier: Apache-2.0

package postgres

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/thoughtworks/maeve-csms/manager/store"
)

// The purge of a tenant. Every statement in this file that deletes has the id of the org
// as $1 and deletes only while the tenant with that id is purging: the statement looks at
// the status itself. No statement names a table that does not come from
// store.TenantPurgeTables, and none deletes through a foreign key what belongs to another
// org: the tables are deleted from in the order of store.TenantPurgeTables, a table that
// refers to another one before it, and a row that a row of another org still refers to
// is left where the foreign key would delete or change that other row.

// tenantPurging is the condition that every delete of a purge has: the tenant is purging.
const tenantPurging = `EXISTS (SELECT 1 FROM tenants p WHERE p.org_id = $1::uuid AND p.status = 'purging')`

// tenantStationCondition is true for the station key in column when the charge station
// belongs to the org $1: it is registered in the org now, or it is not registered any
// more and its key starts with the org key of the tenant. That is how the org of a
// station key is decided everywhere (tenancy.Resolver.OrgIdForStation).
func tenantStationCondition(column string) string {
	return `(` + column + ` IN (SELECT cs.charge_station_id FROM charge_stations cs WHERE cs.org_id = $1::uuid)` +
		` OR (NOT EXISTS (SELECT 1 FROM charge_stations cs WHERE cs.charge_station_id = ` + column + `)` +
		` AND starts_with(` + column + `, (SELECT tn.org_key || '.' FROM tenants tn WHERE tn.org_id = $1::uuid))))`
}

// tenantPurgeCondition returns the condition that is true for the rows of the org $1 in a
// table of the purge, for the rows that the alias names.
func tenantPurgeCondition(t store.TenantPurgeTable, alias string) (string, error) {
	column := func(name string) string { return alias + "." + quoteIdentifier(name) }
	var owner string
	switch t.Owner {
	case store.TenantDataOwnerOrg:
		owner = column("org_id") + ` = $1::uuid`
	case store.TenantDataOwnerStation:
		owner = tenantStationCondition(column("charge_station_id"))
	case store.TenantDataOwnerTransaction:
		owner = `(` + column("charge_station_id") + `, ` + column("transaction_id") + `) IN (SELECT tx.charge_station_id, tx.id FROM transactions tx WHERE tx.org_id = $1::uuid)`
	case store.TenantDataOwnerTariff:
		owner = column("tariff_id") + ` IN (SELECT tf.id FROM tariffs tf WHERE tf.org_id = $1::uuid)`
	default:
		return "", fmt.Errorf("purge table %s: unknown owner %q", t.Table, t.Owner)
	}
	switch t.Rule {
	case store.TenantPurgeRows, store.TenantPurgeMessageLog:
		return owner, nil
	case store.TenantPurgePublished:
		// the outbox keeps the org as text
		return column("org_id") + ` = $1::uuid::text AND ` + column("published_at") + ` IS NOT NULL`, nil
	case store.TenantPurgeExports:
		return owner + ` AND ` + column("kind") + ` = 'export'`, nil
	}
	return "", fmt.Errorf("purge table %s: unknown rule %q", t.Table, t.Rule)
}

// tenantPurgeGuards are the rows of an org that a purge leaves because a row of another
// org refers to them through a foreign key that would delete or change that other row.
// A purge is refused while there is one (TenantPurgeChecks.ForeignReferences); this is
// what keeps a reference that came to be after that check from being followed. A row
// that is left is counted (CountTenantRows), so the purge does not end as long as it is
// there.
var tenantPurgeGuards = map[string]string{ // #nosec G101 -- conditions of SQL statements, no credential
	// asset_connectors.evse_uid: ON DELETE CASCADE
	"asset_evses": `NOT EXISTS (SELECT 1 FROM asset_connectors fc WHERE fc.evse_uid = t.id AND fc.org_id <> $1::uuid)`,
	// charge_stations.location_id: ON DELETE SET NULL
	"asset_locations": `NOT EXISTS (SELECT 1 FROM charge_stations fs WHERE fs.location_id = t.id AND fs.org_id <> $1::uuid)`,
	// tokens.token_group_id: ON DELETE SET NULL
	"token_groups": `NOT EXISTS (SELECT 1 FROM tokens fk WHERE fk.token_group_id = t.id AND fk.org_id <> $1::uuid)`,
}

// TenantPurgeStatement returns the statement that deletes at most $2 rows of the org $1
// from a table of the purge.
func TenantPurgeStatement(t store.TenantPurgeTable) (string, error) {
	if _, found := store.FindTenantPurgeTable(t.Table); !found {
		return "", fmt.Errorf("purge table %s: not a table of the purge", t.Table)
	}
	outer, err := tenantPurgeCondition(t, "t")
	if err != nil {
		return "", err
	}
	if t.Rule == store.TenantPurgeMessageLog {
		// a partitioned table: the place of a row is its place in one partition, so the
		// rows are not picked by it, and all rows of the org go in one statement. $2 is
		// not used
		return `DELETE FROM ` + quoteIdentifier(t.Table) + ` t WHERE ` + tenantPurging + ` AND ` + outer + ` AND $2::int IS NOT NULL`, nil
	}
	inner, err := tenantPurgeCondition(t, "s")
	if err != nil {
		return "", err
	}
	table := quoteIdentifier(t.Table)
	guard := ""
	if g := tenantPurgeGuards[t.Table]; g != "" {
		guard = ` AND ` + g
	}
	// the rows are picked by their place in the table, which is cheap for every table,
	// and the delete has the condition of the org once more: a place that was given to
	// another row meanwhile is not deleted unless that row is of the org too
	return `DELETE FROM ` + table + ` t WHERE ` + tenantPurging + ` AND ` + outer + guard +
		` AND t.ctid = ANY (ARRAY(SELECT s.ctid FROM ` + table + ` s WHERE ` + inner + ` LIMIT $2))`, nil
}

// TenantPurgeCountStatement returns the statement that counts the rows of the org $1 that
// a purge would delete from a table.
func TenantPurgeCountStatement(t store.TenantPurgeTable) (string, error) {
	if _, found := store.FindTenantPurgeTable(t.Table); !found {
		return "", fmt.Errorf("purge table %s: not a table of the purge", t.Table)
	}
	condition, err := tenantPurgeCondition(t, "t")
	if err != nil {
		return "", err
	}
	return `SELECT count(*) FROM ` + quoteIdentifier(t.Table) + ` t WHERE ` + condition, nil
}

func checkTenantPurgeTables() error {
	return store.CheckTenantPurgeTables(store.TenantDatasets, store.TenantDataExcludedTables)
}

func (s *Store) PurgeTenantTable(ctx context.Context, orgId, table string, limit int) (int64, error) {
	if err := checkTenantPurgeTables(); err != nil {
		return 0, err
	}
	t, found := store.FindTenantPurgeTable(table)
	if !found {
		return 0, fmt.Errorf("purge table %q: not a table of the purge", table)
	}
	if limit < 1 || limit > store.TenantPurgeBatchSize {
		return 0, fmt.Errorf("purge table %s: a batch has between 1 and %d rows, not %d", table, store.TenantPurgeBatchSize, limit)
	}
	if txFrom(ctx) != nil {
		return 0, fmt.Errorf("purge table %s: a batch is a transaction of its own and cannot run inside another", table)
	}
	org, err := pgUUID(orgId)
	if err != nil {
		return 0, fmt.Errorf("purge table %s: %w", table, err)
	}
	status, err := s.q.GetTenantStatus(ctx, org)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return 0, fmt.Errorf("purge table %s: tenant %s: %w", table, orgId, store.ErrNotFound)
	case err != nil:
		return 0, fmt.Errorf("purge table %s: %w", table, err)
	case store.TenantStatus(status) != store.TenantStatusPurging:
		return 0, fmt.Errorf("purge table %s: tenant %s is %s: %w", table, orgId, status, store.ErrInvalidState)
	}

	statement, err := TenantPurgeStatement(t)
	if err != nil {
		return 0, err
	}
	// one statement outside a transaction is a transaction of its own
	tag, err := s.pool.Exec(ctx, statement, org, limit)
	if err != nil {
		return 0, fmt.Errorf("purge table %s: %w", table, err)
	}
	return tag.RowsAffected(), nil
}

func (s *Store) PurgeTenantDataset(ctx context.Context, orgId string, dataset store.TenantDataset, limit int) (int64, error) {
	spec, found := store.FindTenantDataset(dataset)
	if !found {
		return 0, fmt.Errorf("unknown tenant dataset %q", dataset)
	}
	if _, found := store.FindTenantPurgeTable(spec.Table); !found {
		return 0, fmt.Errorf("purge dataset %s: the table %s is not deleted from in this way", dataset, spec.Table)
	}
	return s.PurgeTenantTable(ctx, orgId, spec.Table, limit)
}

func (s *Store) CountTenantRows(ctx context.Context, orgId string) (map[string]int64, error) {
	if err := checkTenantPurgeTables(); err != nil {
		return nil, err
	}
	org, err := pgUUID(orgId)
	if err != nil {
		return nil, fmt.Errorf("count the rows of tenant: %w", err)
	}
	db := s.db(ctx)
	counts := map[string]int64{}
	for _, t := range store.TenantPurgeTables() {
		statement, err := TenantPurgeCountStatement(t)
		if err != nil {
			return nil, err
		}
		var count int64
		if err := db.QueryRow(ctx, statement, org).Scan(&count); err != nil {
			return nil, fmt.Errorf("count the rows of tenant %s in %s: %w", orgId, t.Table, err)
		}
		counts[t.Table] = count
	}
	var cdrs int64
	if err := db.QueryRow(ctx, tenantCdrCount, org).Scan(&cdrs); err != nil {
		return nil, fmt.Errorf("count the CDRs of tenant %s: %w", orgId, err)
	}
	counts["cdrs"] = cdrs
	return counts, nil
}

// The statements of the checks of a purge. $1 is the org; a transaction without an org of
// its own (the legacy org) counts for the org that has its charge station, as it does
// for the CDR that it gets.
const (
	tenantCdrCount = `SELECT count(*) FROM cdrs c WHERE c.org_id = $1::uuid`

	tenantOpenFiles = `SELECT count(*) FROM files f WHERE f.org_id = $1::uuid AND f.status <> 'deleted'`

	// the rule of the sweep of the CDRs (ListEndedTransactionsWithoutCdr), without its
	// delay: a transaction that ended a moment ago gets a CDR too
	tenantCdrsPending = `SELECT count(*) FROM transactions t
WHERE t.stop_timestamp IS NOT NULL AND NOT t.no_cdr
  AND NOT EXISTS (SELECT 1 FROM cdrs c WHERE c.station_key = t.charge_station_id AND c.transaction_id = t.id)
  AND `

	// $2 is the time after which activity counts
	tenantSessionsActive = `SELECT count(*) FROM transactions t
WHERE t.stop_timestamp IS NULL
  AND GREATEST(t.start_timestamp, t.created_at, t.updated_at,
        (SELECT max(mv.received_at) FROM meter_values mv
          WHERE mv.charge_station_id = t.charge_station_id AND mv.transaction_id = t.id),
        (SELECT max(tmv.created_at) FROM transaction_meter_values tmv
          WHERE tmv.charge_station_id = t.charge_station_id AND tmv.transaction_id = t.id)) > $2
  AND `

	// every foreign key from a table that holds rows of orgs to another such table,
	// from a row of another org to a row of this org
	tenantForeignReferences = `SELECT
  (SELECT count(*) FROM asset_evses e WHERE e.org_id <> $1::uuid
      AND (e.location_id IN (SELECT l.id FROM asset_locations l WHERE l.org_id = $1::uuid)
        OR e.station_key IN (SELECT cs.charge_station_id FROM charge_stations cs WHERE cs.org_id = $1::uuid)))
+ (SELECT count(*) FROM asset_connectors c WHERE c.org_id <> $1::uuid
      AND (c.evse_uid IN (SELECT e.id FROM asset_evses e WHERE e.org_id = $1::uuid)
        OR c.tariff_ref IN (SELECT tf.id FROM tariffs tf WHERE tf.org_id = $1::uuid)
        OR c.adhoc_tariff_ref IN (SELECT tf.id FROM tariffs tf WHERE tf.org_id = $1::uuid)))
+ (SELECT count(*) FROM charge_stations cs WHERE cs.org_id <> $1::uuid
      AND cs.location_id IN (SELECT l.id FROM asset_locations l WHERE l.org_id = $1::uuid))
+ (SELECT count(*) FROM asset_locations l WHERE l.org_id <> $1::uuid
      AND l.default_tariff_ref IN (SELECT tf.id FROM tariffs tf WHERE tf.org_id = $1::uuid))
+ (SELECT count(*) FROM token_groups g WHERE g.org_id <> $1::uuid
      AND g.override_tariff_ref IN (SELECT tf.id FROM tariffs tf WHERE tf.org_id = $1::uuid))
+ (SELECT count(*) FROM tokens k WHERE k.org_id <> $1::uuid
      AND k.token_group_id IN (SELECT g.id FROM token_groups g WHERE g.org_id = $1::uuid))
+ (SELECT count(*) FROM cdrs c WHERE c.org_id <> $1::uuid
      AND c.credit_reference_id IN (SELECT o.id FROM cdrs o WHERE o.org_id = $1::uuid))`
)

// tenantTransactionOrg is true for a transaction t of the org $1: it has the org, or it
// has no org of its own and its charge station belongs to the org.
func tenantTransactionOrg() string {
	return `(t.org_id = $1::uuid OR (t.org_id = '` + store.LegacyOrgId + `'::uuid AND ` + tenantStationCondition("t.charge_station_id") + `))`
}

func (s *Store) TenantPurgeChecks(ctx context.Context, orgId string, activeSince time.Time) (*store.TenantPurgeChecks, error) {
	org, err := pgUUID(orgId)
	if err != nil {
		return nil, fmt.Errorf("checks of the purge of tenant: %w", err)
	}
	// on the primary: what a replica has not seen yet must not be missed
	db := s.db(ctx)
	checks := &store.TenantPurgeChecks{}
	for _, check := range []struct {
		what      string
		statement string
		args      []any
		into      *int64
	}{
		{"CDRs", tenantCdrCount, []any{org}, &checks.Cdrs},
		{"pending CDRs", tenantCdrsPending + tenantTransactionOrg(), []any{org}, &checks.CdrsPending},
		{"active sessions", tenantSessionsActive + tenantTransactionOrg(), []any{org, toPgTimestamp(activeSince.UTC())}, &checks.SessionsActive},
		{"references of other orgs", tenantForeignReferences, []any{org}, &checks.ForeignReferences},
		{"files", tenantOpenFiles, []any{org}, &checks.Files},
	} {
		if err := db.QueryRow(ctx, check.statement, check.args...).Scan(check.into); err != nil {
			return nil, fmt.Errorf("checks of the purge of tenant %s: %s: %w", orgId, check.what, err)
		}
	}
	return checks, nil
}

func (s *Store) TenantPurgeProgress(ctx context.Context, orgId string) (store.TenantPurgeProgress, bool, error) {
	org, err := pgUUID(orgId)
	if err != nil {
		return store.TenantPurgeProgress{}, false, fmt.Errorf("progress of the purge of tenant: %w", err)
	}
	var params []byte
	err = s.db(ctx).QueryRow(ctx, `SELECT j.params FROM tenant_data_jobs j
WHERE j.org_id = $1::uuid AND j.kind = 'purge' AND (j.params #>> '{purge,cdrs_deleted}') = 'true'
ORDER BY j.created_at DESC, j.id DESC LIMIT 1`, org).Scan(&params)
	if errors.Is(err, pgx.ErrNoRows) {
		return store.TenantPurgeProgress{}, false, nil
	}
	if err != nil {
		return store.TenantPurgeProgress{}, false, fmt.Errorf("progress of the purge of tenant %s: %w", orgId, err)
	}
	progress, recorded := store.TenantPurgeProgressOf(&store.TenantDataJob{Kind: store.TenantDataJobPurge, Params: params})
	return progress, recorded, nil
}

// The statements of DeleteTenantCdrs. The sessions without an org of their own that the
// CDRs of the org name go first, while the CDRs still name them.
const (
	tenantLegacySessionsOfCdrs = `(SELECT c.station_key, c.transaction_id FROM cdrs c WHERE c.org_id = $1::uuid)`

	deleteTenantLegacyMeterValues = `DELETE FROM meter_values mv
WHERE ` + tenantPurging + ` AND mv.org_id = '` + store.LegacyOrgId + `'::uuid
  AND (mv.charge_station_id, mv.transaction_id) IN ` + tenantLegacySessionsOfCdrs

	deleteTenantLegacyTransactionMeterValues = `DELETE FROM transaction_meter_values tmv
WHERE ` + tenantPurging + `
  AND (tmv.charge_station_id, tmv.transaction_id) IN (
      SELECT t.charge_station_id, t.id FROM transactions t
      WHERE t.org_id = '` + store.LegacyOrgId + `'::uuid
        AND (t.charge_station_id, t.id) IN ` + tenantLegacySessionsOfCdrs + `)`

	deleteTenantLegacyTransactions = `DELETE FROM transactions t
WHERE ` + tenantPurging + ` AND t.org_id = '` + store.LegacyOrgId + `'::uuid
  AND (t.charge_station_id, t.id) IN ` + tenantLegacySessionsOfCdrs

	deleteTenantCdrs = `DELETE FROM cdrs c WHERE ` + tenantPurging + ` AND c.org_id = $1::uuid`

	recordTenantCdrsDeleted = `UPDATE tenant_data_jobs SET params = $4::jsonb
WHERE id = $2::uuid AND org_id = $1::uuid AND kind = 'purge' AND status = 'running' AND attempts = $3`
)

func (s *Store) DeleteTenantCdrs(ctx context.Context, job *store.TenantDataJob, archiveJobId string, want int64, now time.Time) (int64, error) {
	if job == nil || job.Kind != store.TenantDataJobPurge {
		return 0, fmt.Errorf("delete the CDRs of a tenant: not a purge job: %w", store.ErrInvalidState)
	}
	what := "delete the CDRs of tenant " + job.OrgId
	if txFrom(ctx) != nil {
		return 0, fmt.Errorf("%s: it is a transaction of its own and cannot run inside another", what)
	}
	if want < 0 {
		return 0, fmt.Errorf("%s: a negative number of CDRs", what)
	}
	org, err := pgUUID(job.OrgId)
	if err != nil {
		return 0, fmt.Errorf("%s: %w", what, err)
	}
	jobId, err := pgUUID(job.Id)
	if err != nil {
		return 0, fmt.Errorf("%s: job %q: %w", what, job.Id, store.ErrNotFound)
	}
	if _, err := pgUUID(archiveJobId); err != nil {
		return 0, fmt.Errorf("%s: archive job %q: %w", what, archiveJobId, err)
	}

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return 0, fmt.Errorf("%s: begin transaction: %w", what, err)
	}
	defer rollback(ctx, tx)

	// the row of the tenant is locked until the end: its status does not change while
	// the CDRs are deleted
	var status string
	err = tx.QueryRow(ctx, `SELECT status FROM tenants WHERE org_id = $1::uuid FOR UPDATE`, org).Scan(&status)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return 0, fmt.Errorf("%s: %w", what, store.ErrNotFound)
	case err != nil:
		return 0, fmt.Errorf("%s: %w", what, err)
	case store.TenantStatus(status) != store.TenantStatusPurging:
		return 0, fmt.Errorf("%s: the tenant is %s: %w", what, status, store.ErrInvalidState)
	}

	if _, err := tx.Exec(ctx, deleteTenantLegacyMeterValues, org); err != nil {
		return 0, fmt.Errorf("%s: meter values of sessions without an org: %w", what, err)
	}
	if _, err := tx.Exec(ctx, deleteTenantLegacyTransactionMeterValues, org); err != nil {
		return 0, fmt.Errorf("%s: meter values of sessions without an org: %w", what, err)
	}
	legacy, err := tx.Exec(ctx, deleteTenantLegacyTransactions, org)
	if err != nil {
		return 0, fmt.Errorf("%s: sessions without an org: %w", what, err)
	}
	deleted, err := tx.Exec(ctx, deleteTenantCdrs, org)
	if err != nil {
		return 0, fmt.Errorf("%s: %w", what, err)
	}
	if deleted.RowsAffected() != want {
		// the rollback gives every row back
		return 0, fmt.Errorf("%s: it has %d CDRs and its legal archive %d: %w", what, deleted.RowsAffected(), want, store.ErrTenantCdrsDiffer)
	}

	at := store.TenantDataTimestamp(now)
	params, err := store.WithTenantPurgeProgress(job.Params, store.TenantPurgeProgress{
		CdrsDeleted:    true,
		ArchiveJobId:   archiveJobId,
		Cdrs:           deleted.RowsAffected(),
		LegacySessions: legacy.RowsAffected(),
		At:             &at,
	})
	if err != nil {
		return 0, fmt.Errorf("%s: %w", what, err)
	}
	// #nosec G115 -- the attempts of a job are few
	recorded, err := tx.Exec(ctx, recordTenantCdrsDeleted, org, jobId, int32(job.Attempts), string(params))
	if err != nil {
		return 0, fmt.Errorf("%s: record it in job %s: %w", what, job.Id, err)
	}
	if recorded.RowsAffected() != 1 {
		var known bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM tenant_data_jobs WHERE id = $1::uuid)`, jobId).Scan(&known); err != nil {
			return 0, fmt.Errorf("%s: job %s: %w", what, job.Id, err)
		}
		if !known {
			return 0, fmt.Errorf("%s: job %s: %w", what, job.Id, store.ErrNotFound)
		}
		return 0, fmt.Errorf("%s: job %s is not a running purge job of the tenant in this attempt: %w", what, job.Id, store.ErrInvalidState)
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, fmt.Errorf("%s: commit: %w", what, err)
	}
	return deleted.RowsAffected(), nil
}
