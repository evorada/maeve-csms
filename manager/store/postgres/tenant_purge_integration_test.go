// SPDX-License-Identifier: Apache-2.0

//go:build integration

package postgres_test

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/utils/clock"

	"github.com/thoughtworks/maeve-csms/manager/events"
	"github.com/thoughtworks/maeve-csms/manager/files"
	"github.com/thoughtworks/maeve-csms/manager/money"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/store/postgres"
	"github.com/thoughtworks/maeve-csms/manager/store/storetest"
	"github.com/thoughtworks/maeve-csms/manager/tenantdata"
)

// schemaForeignKey is a foreign key of the schema.
type schemaForeignKey struct {
	table, parent    string
	columns, parents []string
	onDelete         string
}

func (k schemaForeignKey) String() string {
	return fmt.Sprintf("%s(%s) -> %s(%s) ON DELETE %s",
		k.table, strings.Join(k.columns, ","), k.parent, strings.Join(k.parents, ","), k.onDelete)
}

// schemaForeignKeys returns every foreign key of the schema, in the order of their text.
func schemaForeignKeys(t *testing.T) []schemaForeignKey {
	t.Helper()
	rows, err := testPool.Query(context.Background(), `
		SELECT c.conrelid::regclass::text, c.confrelid::regclass::text,
		       ARRAY(SELECT a.attname::text FROM unnest(c.conkey) WITH ORDINALITY k(n, o)
		             JOIN pg_attribute a ON a.attrelid = c.conrelid AND a.attnum = k.n ORDER BY k.o),
		       ARRAY(SELECT a.attname::text FROM unnest(c.confkey) WITH ORDINALITY k(n, o)
		             JOIN pg_attribute a ON a.attrelid = c.confrelid AND a.attnum = k.n ORDER BY k.o),
		       CASE c.confdeltype WHEN 'a' THEN 'NO ACTION' WHEN 'r' THEN 'RESTRICT' WHEN 'c' THEN 'CASCADE'
		                          WHEN 'n' THEN 'SET NULL' WHEN 'd' THEN 'SET DEFAULT' END
		FROM pg_constraint c
		JOIN pg_class r ON r.oid = c.conrelid
		JOIN pg_namespace n ON n.oid = r.relnamespace
		WHERE c.contype = 'f' AND n.nspname = 'public' AND NOT r.relispartition`)
	require.NoError(t, err)
	keys, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (schemaForeignKey, error) {
		var k schemaForeignKey
		err := row.Scan(&k.table, &k.parent, &k.columns, &k.parents, &k.onDelete)
		return k, err
	})
	require.NoError(t, err)
	sort.Slice(keys, func(i, j int) bool { return keys[i].String() < keys[j].String() })
	return keys
}

// purgeTestStationOwner is true for the station key in column when the charge station
// belongs to the org $1: it is registered in the org, or it is not registered and its key
// starts with the org key of the tenant.
func purgeTestStationOwner(column string) string {
	return `(` + column + ` IN (SELECT cs.charge_station_id FROM charge_stations cs WHERE cs.org_id::text = $1)
		OR (NOT EXISTS (SELECT 1 FROM charge_stations cs WHERE cs.charge_station_id = ` + column + `)
		    AND starts_with(` + column + `, (SELECT tn.org_key || '.' FROM tenants tn WHERE tn.org_id::text = $1))))`
}

// schemaOwnership returns, for every table of the schema whose rows can belong to an org,
// the condition that is true for the rows (t) of the org $1, as the schema says it: a row
// with an org_id belongs to that org, a row that refers to a row with an org_id belongs to
// the org of that row, and a row with the key of a charge station to the org of the
// station. It is decided from the columns and the foreign keys of the tables, not from
// the registry of the purge, which it checks.
func schemaOwnership(t *testing.T) map[string]string {
	t.Helper()
	tables := schemaTables(t)
	keys := schemaForeignKeys(t)
	owner := map[string]string{}
	for table, columns := range tables {
		if slices.Contains(columns, "org_id") {
			owner[table] = `t.org_id::text = $1`
			continue
		}
		for _, k := range keys {
			if k.table != table || !slices.Contains(tables[k.parent], "org_id") {
				continue
			}
			join := make([]string, len(k.columns))
			for i := range k.columns {
				join[i] = "p." + k.parents[i] + " = t." + k.columns[i]
			}
			owner[table] = `EXISTS (SELECT 1 FROM ` + k.parent + ` p WHERE ` + strings.Join(join, " AND ") + ` AND p.org_id::text = $1)`
			break
		}
		if owner[table] == "" && slices.Contains(columns, "charge_station_id") {
			owner[table] = purgeTestStationOwner("t.charge_station_id")
		}
	}
	return owner
}

// orgRows returns the rows of the org in every table that the ownership names, each row as
// the text of its JSON, sorted.
func orgRows(t *testing.T, ownership map[string]string, orgId string) map[string][]string {
	t.Helper()
	rows := map[string][]string{}
	for table, condition := range ownership {
		rows[table] = tableRows(t, `SELECT to_jsonb(t)::text FROM `+table+` t WHERE `+condition, orgId)
	}
	return rows
}

// tableRows returns the rows that the statement selects as text, sorted.
func tableRows(t *testing.T, statement string, args ...any) []string {
	t.Helper()
	rows, err := testPool.Query(context.Background(), statement, args...)
	require.NoError(t, err)
	texts, err := pgx.CollectRows(rows, pgx.RowTo[string])
	require.NoError(t, err, statement)
	slices.Sort(texts)
	return texts
}

func execAll(t *testing.T, statements []string, args ...any) {
	t.Helper()
	for _, statement := range statements {
		_, err := testPool.Exec(context.Background(), statement, args...)
		require.NoError(t, err, statement)
	}
}

// The tables that keep rows by the key of a charge station and that the store API of the
// fixture does not write. $1 is the station key. The ones that refer to the row of the
// charge station take a registered station only.
var (
	purgeTestStationRows = []string{
		`INSERT INTO charge_station_certificate_deletions (charge_station_id, hash_algorithm, issuer_name_hash, issuer_key_hash, serial_number, deletion_status)
			VALUES ($1, 'SHA256', 'name', 'key', 'serial', 'Pending')`,
		`INSERT INTO charge_station_certificate_queries (charge_station_id, query_status) VALUES ($1, 'Pending')`,
		`INSERT INTO charge_station_change_availability (charge_station_id, availability_type) VALUES ($1, 'Operative')`,
		`INSERT INTO charge_station_clear_cache (charge_station_id) VALUES ($1)`,
		`INSERT INTO charge_station_data_transfer (charge_station_id, vendor_id) VALUES ($1, 'vendor')`,
		`INSERT INTO charge_station_status (charge_station_id) VALUES ($1)`,
		`INSERT INTO connector_status (charge_station_id, connector_id, status) VALUES ($1, 1, 'Available')`,
		`INSERT INTO diagnostics_request (charge_station_id, location) VALUES ($1, 'ftp://diagnostics.example.com')`,
		`INSERT INTO diagnostics_status (charge_station_id) VALUES ($1)`,
		`INSERT INTO firmware_update_request (charge_station_id, location) VALUES ($1, 'ftp://firmware.example.com')`,
		`INSERT INTO firmware_update_status (charge_station_id) VALUES ($1)`,
		`INSERT INTO log_request (charge_station_id, log_type, request_id, remote_location) VALUES ($1, 'DiagnosticsLog', 1, 'ftp://log.example.com')`,
		`INSERT INTO log_status (charge_station_id) VALUES ($1)`,
		`INSERT INTO local_auth_list_versions (charge_station_id, version) VALUES ($1, 1) ON CONFLICT DO NOTHING`,
		`INSERT INTO publish_firmware_status (charge_station_id) VALUES ($1)`,
		`INSERT INTO remote_start_transaction_requests (charge_station_id, id_tag, status, request_type) VALUES ($1, 'TAG', 'Pending', 'Start')`,
		`INSERT INTO remote_stop_transaction_requests (charge_station_id, transaction_id, status, request_type) VALUES ($1, 'tx', 'Pending', 'Stop')`,
		`INSERT INTO reset_request (charge_station_id, type) VALUES ($1, 'Soft')`,
		`INSERT INTO unlock_connector_request (charge_station_id, connector_id) VALUES ($1, 1)`,
	}
	purgeTestRegisteredStationRows = []string{
		`INSERT INTO charge_station_certificates (charge_station_id, certificate_type, certificate, certificate_id, certificate_installation_status, send_after)
			VALUES ($1, 'V2GRootCertificate', 'PEM', 'certificate', 'Pending', NOW())`,
		`INSERT INTO charge_station_event (org_id, charge_station_id, timestamp, event_type)
			SELECT cs.org_id, cs.charge_station_id, NOW(), 'Alerting' FROM charge_stations cs WHERE cs.charge_station_id = $1`,
		`INSERT INTO charge_station_runtime (charge_station_id, ocpp_version) VALUES ($1, '1.6')`,
		`INSERT INTO charge_station_triggers (charge_station_id, message_type, trigger_status, send_after) VALUES ($1, 'Heartbeat', 'Pending', NOW())`,
		`INSERT INTO device_report (charge_station_id, request_id, generated_at) VALUES ($1, 1, NOW())`,
		`INSERT INTO display_messages (org_id, charge_station_id, message_id, priority, content, format)
			SELECT cs.org_id, cs.charge_station_id, 900, 'NormalCycle', 'Hello', 'ASCII' FROM charge_stations cs WHERE cs.charge_station_id = $1`,
		`INSERT INTO variable_monitoring (org_id, charge_station_id, component_name, variable_name, monitor_type, value)
			SELECT cs.org_id, cs.charge_station_id, 'EVSE', 'Power', 'UpperThreshold', 1.5 FROM charge_stations cs WHERE cs.charge_station_id = $1`,
	}
	// the meter values of a session, of both kinds. $1 is the station key, $2 the
	// transaction and $3 the org of the session
	purgeTestMeterValues = []string{
		`INSERT INTO meter_values (charge_station_id, evse_id, timestamp, sampled_values, org_id, transaction_id) VALUES ($1, 1, NOW(), '[]', $3, $2)`,
		`INSERT INTO transaction_meter_values (charge_station_id, transaction_id, timestamp, sampled_values)
			SELECT $1, $2, NOW(), '[]' WHERE $3::uuid IS NOT NULL`,
	}
	// the rows of an org that no store API of the fixture writes. $1 is the org, $2 its
	// charge station and $3 its mark
	purgeTestOrgRows = []string{
		`INSERT INTO connector_presence_days (org_id, station_key, evse_id, connector_id, subject_key, day, first_seen, last_seen)
			VALUES ($1, $2, 1, 1, 'subject-' || $3, (NOW() AT TIME ZONE 'UTC')::date, NOW(), NOW())`,
		`INSERT INTO issued_station_certificates (org_id, serial_number, issuer_fingerprint_sha256, station_key, fingerprint_sha256, not_before, not_after)
			VALUES ($1, 'a' || substr(md5($3), 1, 15), (SELECT a.fingerprint_sha256 FROM tenant_trust_anchors a WHERE a.org_id = $1 LIMIT 1),
			        $2, encode(sha256($3::bytea), 'hex'), NOW(), NOW() + interval '1 year')`,
		`INSERT INTO ocpp_message_log (ts, org_id, station_key, ocpp_version, direction, message_type, action, message_id)
			VALUES (NOW(), $1, $2, '1.6', 'in', 2, 'Heartbeat', 'message-' || $3)`,
		`INSERT INTO outbox_events (id, org_id, type, subject, actor, event_time, data, published_at)
			VALUES (gen_random_uuid(), $1::text, 'cpms.test.published', $2 || '-' || $3, 'svc:test', NOW(), '{}', NOW()),
			       (gen_random_uuid(), $1::text, 'cpms.test.unpublished', $2 || '-' || $3, 'svc:test', NOW(), '{}', NULL)`,
	}
)

// purgeTestSession stores an ended session of the station with its meter values and its
// CDR of the org.
func purgeTestSession(t *testing.T, s store.Engine, orgId, station, transactionId string) {
	t.Helper()
	ctx := context.Background()
	require.NoError(t, s.CreateTransaction(ctx, station, transactionId, "PURGETAG", "ISO14443", nil, 0, false))
	endPurgeTestSession(t, s, station, transactionId)
	execAll(t, purgeTestMeterValues, station, transactionId, orgIdOfSession(t, station, transactionId))
	require.NoError(t, s.CreateCdr(ctx, purgeTestCdr(orgId, station, transactionId)))
}

func endPurgeTestSession(t *testing.T, s store.Engine, station, transactionId string) {
	t.Helper()
	startedAt, stoppedAt := time.Now().Add(-3*time.Hour).UTC(), time.Now().Add(-2*time.Hour).UTC()
	require.NoError(t, s.UpdateTransactionDetails(context.Background(), station, transactionId,
		&store.TransactionDetails{StartedAt: &startedAt, StoppedAt: &stoppedAt}))
}

func orgIdOfSession(t *testing.T, station, transactionId string) string {
	t.Helper()
	var orgId string
	require.NoError(t, testPool.QueryRow(context.Background(),
		`SELECT org_id::text FROM transactions WHERE charge_station_id = $1 AND id = $2`, station, transactionId).Scan(&orgId))
	return orgId
}

func purgeTestCdr(orgId, station, transactionId string) *store.Cdr {
	start := time.Now().Add(-3 * time.Hour).UTC().Truncate(time.Second)
	return &store.Cdr{
		OrgId: orgId, StationKey: station, TransactionId: transactionId, FinancialType: store.CdrFinancialTypeDebit,
		StartDateTime: start, EndDateTime: start.Add(time.Hour), AuthMethod: store.CdrAuthMethodAuthRequest,
		Token:    store.CdrToken{Uid: "PURGETAG", Type: "RFID", ContractId: "GBTWKPURGETAG", CountryCode: "GB", PartyId: "TWK"},
		Currency: "EUR", ChargingPeriods: []byte(`[]`), PriceBreakdown: []byte(`{}`), RatingInput: []byte(`{}`),
		TotalEnergyWh: 1000, TotalTimeS: 3600, TotalChargingS: 3600,
		TotalCost: money.Price{ExclVat: 3000, InclVat: 3630}, TotalEnergyCost: money.Price{ExclVat: 3000, InclVat: 3630},
	}
}

// purgeTestStation registers a charge station in the org with rows in every table that
// keeps rows by the key of a charge station.
func purgeTestStation(t *testing.T, s store.Engine, orgId, station string) {
	t.Helper()
	ctx := context.Background()
	require.NoError(t, s.SetChargeStationAuth(ctx, station, &store.ChargeStationAuth{SecurityProfile: store.TLSWithBasicAuth, OrgId: orgId}))
	require.NoError(t, s.UpdateChargeStationSettings(ctx, station, &store.ChargeStationSettings{
		ChargeStationId: station,
		Settings:        map[string]*store.ChargeStationSetting{"HeartbeatInterval": {Value: "300", Status: store.ChargeStationSettingStatusAccepted}},
	}))
	execAll(t, purgeTestStationRows, station)
	execAll(t, purgeTestRegisteredStationRows, station)
}

func runTenantDataJobs(t *testing.T, service *tenantdata.Service) {
	t.Helper()
	for {
		ran, err := service.RunOnce(context.Background())
		require.NoError(t, err)
		if !ran {
			return
		}
	}
}

// The count test of the purge. Two orgs have rows in every table that can hold rows of an
// org; one is purged through the service. Every table of the schema whose rows can belong
// to an org then has no row of it, but for what is kept on purpose, and every row of the
// other org is as it was. The tables and how their rows belong to an org come from the
// schema: a table added later is in the test without a change to it.
//
// The fixture has the two transfers of a charge station: a station that was the other
// org's and is in the purged org now, with a session of the other org (the session stays,
// complete, and the station goes), and a station that was the purged org's and is in the
// other org now, with a session of the purged org (the session goes, and the station and
// its rows stay).
func TestPurgeDeletesEveryRowOfTheOrgAndNoRowOfAnother(t *testing.T) {
	ctx := context.Background()
	s := emptyTestStore(t)
	orgs := storetest.FillTenants(t, s,
		storetest.TenantFixture{OrgId: testOrgA, Mark: "MARKA"},
		storetest.TenantFixture{OrgId: testOrgB, Mark: "MARKB"})
	require.NoError(t, s.EnsureMessageLogPartitions(ctx, time.Now(), 2))

	for _, org := range orgs {
		mark := strings.ToLower(org.Mark)
		execAll(t, purgeTestStationRows, org.Station)
		execAll(t, purgeTestRegisteredStationRows, org.Station)
		execAll(t, purgeTestOrgRows, org.OrgId, org.Station, org.Mark)
		// the session of the fixture ended and has its CDR
		endPurgeTestSession(t, s, org.Station, "tx-"+mark+"-1")
		execAll(t, purgeTestMeterValues, org.Station, "tx-"+mark+"-1", org.OrgId)

		// a charge station that is not registered any more: its rows belong to the tenant
		// with its org key, and its session has the org of no tenant and a CDR of the org
		gone := mark + ".GONE"
		execAll(t, purgeTestStationRows, gone)
		purgeTestSession(t, s, org.OrgId, gone, "tx-legacy")
		require.Equal(t, store.LegacyOrgId, orgIdOfSession(t, gone, "tx-legacy"))
	}

	// the station of B that is in A now, with a session of B
	purgeTestStation(t, s, testOrgB, "markb.T1")
	purgeTestSession(t, s, testOrgB, "markb.T1", "tx-b-on-t1")
	_, err := s.TransferChargeStation(ctx, store.TransferParams{StationKey: "markb.T1", FromOrgId: testOrgB, ToOrgId: testOrgA})
	require.NoError(t, err)
	// the station of A that is in B now, with a session of A
	purgeTestStation(t, s, testOrgA, "marka.T2")
	purgeTestSession(t, s, testOrgA, "marka.T2", "tx-a-on-t2")
	_, err = s.TransferChargeStation(ctx, store.TransferParams{StationKey: "marka.T2", FromOrgId: testOrgA, ToOrgId: testOrgB})
	require.NoError(t, err)
	require.Equal(t, testOrgB, orgIdOfSession(t, "markb.T1", "tx-b-on-t1"))
	require.Equal(t, testOrgA, orgIdOfSession(t, "marka.T2", "tx-a-on-t2"))

	// the jobs: an export of each org, then the cancellation and the legal archive of A
	objects := files.NewMemoryObjectStore()
	fileService, err := files.NewService(s, objects, s, clock.RealClock{}, files.Config{
		PublicBaseURL: "https://files.example.com", SigningKey: files.Secret("purge-test-signing-key-32-bytes!"),
		MaxFirmwareBytes: 1 << 20, MaxStationUploadBytes: 1 << 20,
		DownloadMode: files.URLModeEndpoint, OperatorUploadMode: files.URLModeEndpoint, OperatorURLTTL: 15 * time.Minute,
		Retention: files.Retention{Export: 720 * time.Hour, Pending: 48 * time.Hour},
	})
	require.NoError(t, err)
	fileProvider, err := files.NewProvider(fileService)
	require.NoError(t, err)
	emitter := &events.OutboxEmitter{Store: s, Orgs: events.StaticOrgResolver{OrgId: testOrgA}, Clock: clock.RealClock{}, Product: events.Product}
	service, err := tenantdata.NewService(s, fileProvider, emitter, clock.RealClock{}, tenantdata.Config{})
	require.NoError(t, err)
	archiveProvider, err := files.NewArchiveProvider(files.NewMemoryArchiveStore())
	require.NoError(t, err)
	service.Archive = archiveProvider
	service.PurgeWait = time.Nanosecond
	service.Sleep = func(ctx context.Context, _ time.Duration) error { return ctx.Err() }

	for _, org := range orgs {
		_, err := service.RequestExport(ctx, org.OrgId, "svc:provisioner", false)
		require.NoError(t, err)
	}
	runTenantDataJobs(t, service)
	found, err := s.SetTenantStatus(ctx, testOrgA, store.TenantStatusCancelled)
	require.NoError(t, err)
	require.True(t, found)
	archiveJob, err := service.RequestArchive(ctx, testOrgA, "svc:provisioner", "", "")
	require.NoError(t, err)
	runTenantDataJobs(t, service)
	archiveJob, err = service.GetJob(ctx, testOrgA, archiveJob.Id)
	require.NoError(t, err)
	require.Equal(t, store.TenantDataJobSucceeded, archiveJob.Status, archiveJob.Error)

	// before: both orgs have rows in every table that can hold rows of an org
	ownership := schemaOwnership(t)
	beforeA := orgRows(t, ownership, testOrgA)
	beforeB := orgRows(t, ownership, testOrgB)
	for table := range ownership {
		assert.NotEmpty(t, beforeA[table], "the fixture has no row of A in %s", table)
		assert.NotEmpty(t, beforeB[table], "the fixture has no row of B in %s", table)
	}
	platform := map[string][]string{}
	for table := range schemaTables(t) {
		if ownership[table] == "" {
			platform[table] = tableRows(t, `SELECT to_jsonb(t)::text FROM `+table+` t`)
		}
	}
	assert.ElementsMatch(t, []string{"certificates", "platform_issuing_cas", "schema_migrations"}, slices.Collect(maps.Keys(platform)),
		"the tables whose rows belong to no org")
	legacyB := tableRows(t, `SELECT to_jsonb(t)::text FROM transactions t WHERE t.charge_station_id = 'markb.GONE'
		UNION ALL SELECT to_jsonb(m)::text FROM meter_values m WHERE m.charge_station_id = 'markb.GONE'
		UNION ALL SELECT to_jsonb(v)::text FROM transaction_meter_values v WHERE v.charge_station_id = 'markb.GONE'`)
	require.Len(t, legacyB, 3)
	unpublishedA := tableRows(t, `SELECT id::text FROM outbox_events WHERE org_id = $1 AND published_at IS NULL`, testOrgA)
	require.NotEmpty(t, unpublishedA)

	// the purge
	purgeJob, done, err := service.RequestPurge(ctx, testOrgA, "svc:provisioner")
	require.NoError(t, err)
	require.False(t, done)
	runTenantDataJobs(t, service)
	purgeJob, err = service.GetJob(ctx, testOrgA, purgeJob.Id)
	require.NoError(t, err)
	require.Equal(t, store.TenantDataJobSucceeded, purgeJob.Status, purgeJob.Error)
	assert.Equal(t, archiveJob.Counts[string(store.TenantArchiveCdrs)], purgeJob.Counts["cdrs"])
	assert.Equal(t, int64(1), purgeJob.Counts[tenantdata.PurgeCountLegacySessions], "the session of marka.GONE")

	// after: nothing of A, but for what is kept on purpose
	afterA := orgRows(t, ownership, testOrgA)
	kept := map[string]bool{"tenants": true, "tenant_hostnames": true, "tenant_data_jobs": true, "outbox_events": true}
	for table := range ownership {
		if !kept[table] {
			assert.Empty(t, afterA[table], "rows of the purged org are left in %s", table)
		}
	}
	tenant, err := s.GetTenant(ctx, testOrgA)
	require.NoError(t, err)
	assert.Equal(t, store.TenantStatusPurged, tenant.Status)
	assert.Len(t, afterA["tenants"], 1, "the tombstone")
	assert.Equal(t, []string{"marka.ocpp.example.com"}, tenant.Hostnames, "marka.T2 is in B now and connects through the hostname of A")
	assert.Equal(t, beforeA["tenant_hostnames"], afterA["tenant_hostnames"])
	assert.ElementsMatch(t, []string{archiveJob.Id, purgeJob.Id},
		tableRows(t, `SELECT id::text FROM tenant_data_jobs WHERE org_id = $1`, testOrgA), "the archive and the purge job stay, the export job goes")
	assert.Empty(t, tableRows(t, `SELECT id::text FROM outbox_events WHERE org_id = $1 AND published_at IS NOT NULL`, testOrgA),
		"the published events of A go")
	left := tableRows(t, `SELECT id::text FROM outbox_events WHERE org_id = $1`, testOrgA)
	assert.Subset(t, left, unpublishedA, "an event that was not published stays and is published")
	assert.Equal(t, []string{events.TypeTenantPurged},
		tableRows(t, `SELECT type FROM outbox_events WHERE org_id = $1 AND NOT (id::text = ANY ($2))`, testOrgA, unpublishedA))
	counts, err := s.CountTenantRows(ctx, testOrgA)
	require.NoError(t, err)
	for table, n := range counts {
		assert.Zero(t, n, table)
	}

	// every row of B is as it was, and so is what belongs to no org
	afterB := orgRows(t, ownership, testOrgB)
	for table := range ownership {
		assert.Equal(t, beforeB[table], afterB[table], "the rows of B in %s", table)
	}
	for table, rows := range platform {
		assert.Equal(t, rows, tableRows(t, `SELECT to_jsonb(t)::text FROM `+table+` t`), table)
	}

	// the legacy sessions: those that a CDR of A named go, those of B stay
	assert.Empty(t, tableRows(t, `SELECT to_jsonb(t)::text FROM transactions t WHERE t.charge_station_id = 'marka.GONE'
		UNION ALL SELECT to_jsonb(m)::text FROM meter_values m WHERE m.charge_station_id = 'marka.GONE'
		UNION ALL SELECT to_jsonb(v)::text FROM transaction_meter_values v WHERE v.charge_station_id = 'marka.GONE'`))
	assert.Equal(t, legacyB, tableRows(t, `SELECT to_jsonb(t)::text FROM transactions t WHERE t.charge_station_id = 'markb.GONE'
		UNION ALL SELECT to_jsonb(m)::text FROM meter_values m WHERE m.charge_station_id = 'markb.GONE'
		UNION ALL SELECT to_jsonb(v)::text FROM transaction_meter_values v WHERE v.charge_station_id = 'markb.GONE'`))

	// the transfers, said once more by station: the station that came from B went with A,
	// the session of B on it stayed with its meter values and its CDR; the station that went
	// to B stayed with its rows, the session of A on it went
	for _, check := range []struct {
		statement string
		want      int
	}{
		{`SELECT count(*) FROM charge_stations WHERE charge_station_id = 'markb.T1'`, 0},
		{`SELECT count(*) FROM transactions WHERE charge_station_id = 'markb.T1' AND org_id = '` + testOrgB + `'`, 1},
		{`SELECT count(*) FROM meter_values WHERE charge_station_id = 'markb.T1' AND transaction_id = 'tx-b-on-t1'`, 1},
		{`SELECT count(*) FROM transaction_meter_values WHERE charge_station_id = 'markb.T1' AND transaction_id = 'tx-b-on-t1'`, 1},
		{`SELECT count(*) FROM cdrs WHERE station_key = 'markb.T1' AND transaction_id = 'tx-b-on-t1'`, 1},
		{`SELECT count(*) FROM charge_station_settings WHERE charge_station_id = 'markb.T1'`, 0},
		{`SELECT count(*) FROM connector_status WHERE charge_station_id = 'markb.T1'`, 0},
		{`SELECT count(*) FROM charge_stations WHERE charge_station_id = 'marka.T2' AND org_id = '` + testOrgB + `'`, 1},
		{`SELECT count(*) FROM transactions WHERE charge_station_id = 'marka.T2'`, 0},
		{`SELECT count(*) FROM meter_values WHERE charge_station_id = 'marka.T2'`, 0},
		{`SELECT count(*) FROM transaction_meter_values WHERE charge_station_id = 'marka.T2'`, 0},
		{`SELECT count(*) FROM cdrs WHERE station_key = 'marka.T2'`, 0},
		{`SELECT count(*) FROM charge_station_settings WHERE charge_station_id = 'marka.T2'`, 1},
		{`SELECT count(*) FROM charge_station_runtime WHERE charge_station_id = 'marka.T2'`, 1},
		{`SELECT count(*) FROM connector_status WHERE charge_station_id = 'marka.T2'`, 1},
	} {
		var n int
		require.NoError(t, testPool.QueryRow(ctx, check.statement).Scan(&n))
		assert.Equal(t, check.want, n, check.statement)
	}
}

// The guard of the purge: every table of the schema is purged, purged in its own way or
// kept with a reason, and a table whose rows can belong to an org is kept only when that
// is decided. A migration that adds a table fails this test until somebody has decided
// what a purge does with it.
func TestEveryTableIsPurgedOrKeptOnPurpose(t *testing.T) {
	require.NoError(t, store.CheckTenantPurgeTables(store.TenantDatasets, store.TenantDataExcludedTables))
	tables := schemaTables(t)
	ownership := schemaOwnership(t)
	purged := map[string]store.TenantPurgeTable{}
	for _, table := range store.TenantPurgeTables() {
		purged[table.Table] = table
		assert.Contains(t, tables, table.Table, "the purge names the table %s that the schema does not have", table.Table)
	}
	for table := range store.TenantPurgeOnly {
		assert.Contains(t, tables, table, "store.TenantPurgeOnly names the table %s that the schema does not have", table)
	}
	for table := range store.TenantPurgeKept {
		assert.Contains(t, tables, table, "store.TenantPurgeKept names the table %s that the schema does not have", table)
	}
	for table := range tables {
		_, isPurged := purged[table]
		_, only := store.TenantPurgeOnly[table]
		_, isKept := store.TenantPurgeKept[table]
		assert.True(t, isPurged || only || isKept,
			"the table %s is neither in store.TenantPurgeTables, store.TenantPurgeOnly nor store.TenantPurgeKept: decide what a purge does with its rows", table)
		if ownership[table] != "" && isKept {
			assert.Equal(t, "tenants", table, "the table %s holds rows of an org and a purge keeps them", table)
		}
		if ownership[table] == "" {
			assert.True(t, isKept, "the rows of %s belong to no org: a purge keeps them", table)
		}
	}
}

// Every foreign key of the schema, with its ON DELETE rule and what the purge does about
// it. A foreign key that deletes or changes a row could reach a row of another org; the
// purge deletes in an order in which none of them acts (store.TenantPurgeTables), and the
// ones that refuse a delete are kept from refusing by the check of the references of
// other orgs (TenantPurgeChecks.ForeignReferences). A migration that adds, changes or
// drops a foreign key fails this test until it is decided here.
func TestEveryForeignKeyIsDecidedForThePurge(t *testing.T) {
	decided := map[string]string{
		"asset_connectors(adhoc_tariff_ref) -> tariffs(id) ON DELETE RESTRICT":                                                                 "a connector of another org that refers to a tariff of the org is a reference of another org: the purge is refused",
		"asset_connectors(evse_uid) -> asset_evses(id) ON DELETE CASCADE":                                                                      "the connectors go before the EVSEs; an EVSE that a connector of another org refers to is a reference of another org and is not deleted",
		"asset_connectors(tariff_ref) -> tariffs(id) ON DELETE RESTRICT":                                                                       "a reference of another org: the purge is refused",
		"asset_evses(location_id) -> asset_locations(id) ON DELETE RESTRICT":                                                                   "the EVSEs go before the locations; an EVSE of another org at a location of the org is a reference of another org",
		"asset_evses(station_key) -> charge_stations(charge_station_id) ON DELETE RESTRICT":                                                    "the EVSEs go before the charge stations; an EVSE of another org at a station of the org is a reference of another org",
		"asset_locations(default_tariff_ref) -> tariffs(id) ON DELETE RESTRICT":                                                                "a reference of another org: the purge is refused",
		"cdrs(credit_reference_id) -> cdrs(id) ON DELETE NO ACTION":                                                                            "a credit CDR of another org for a CDR of the org is a reference of another org; the CDRs of the org go in one statement",
		"charge_station_certificates(charge_station_id) -> charge_stations(charge_station_id) ON DELETE CASCADE":                               "deleted by the station before the charge stations: the rows of a station belong to the org that has it now, as the cascade does",
		"charge_station_event(charge_station_id) -> charge_stations(charge_station_id) ON DELETE CASCADE":                                      "the rows of a station have the org of the station (a transfer moves them) and go first, by their org: never across orgs (row 11-57)",
		"charge_station_runtime(charge_station_id) -> charge_stations(charge_station_id) ON DELETE CASCADE":                                    "as charge_station_certificates",
		"charge_station_settings(charge_station_id) -> charge_stations(charge_station_id) ON DELETE CASCADE":                                   "as charge_station_certificates",
		"charge_station_triggers(charge_station_id) -> charge_stations(charge_station_id) ON DELETE CASCADE":                                   "as charge_station_certificates",
		"charge_stations(location_id) -> asset_locations(id) ON DELETE SET NULL":                                                               "the charge stations go before the locations; a location that a station of another org is at is a reference of another org and is not deleted",
		"device_report(charge_station_id) -> charge_stations(charge_station_id) ON DELETE CASCADE":                                             "as charge_station_certificates",
		"file_credentials(file_id) -> files(id) ON DELETE CASCADE":                                                                             "the cascade can cross orgs (a charge station of an org below gets a credential to a file of the org that it inherits): such a credential goes with the file on purpose (row 8-89), it opens nothing once the file is gone; the credentials of the org go before the files",
		"issued_station_certificates(org_id,issuer_fingerprint_sha256) -> tenant_trust_anchors(org_id,fingerprint_sha256) ON DELETE NO ACTION": "the key has the org: never across orgs; the issued certificates go before the trust anchors",
		"ocpi_authorizations(connection_id,org_id) -> ocpi_connections(id,org_id) ON DELETE NO ACTION":                                         "the key has the org: never across orgs; the authorizations go before the connections",
		"ocpi_authorizations(party_ref,org_id) -> ocpi_tenant_parties(id,org_id) ON DELETE NO ACTION":                                          "the key has the org: never across orgs; the authorizations go before the parties",
		"ocpi_cdrs(connection_id,org_id) -> ocpi_connections(id,org_id) ON DELETE NO ACTION":                                                   "as ocpi_authorizations(connection_id,org_id)",
		"ocpi_cdrs(party_ref,org_id) -> ocpi_tenant_parties(id,org_id) ON DELETE NO ACTION":                                                    "as ocpi_authorizations(party_ref,org_id)",
		"ocpi_cdrs(session_id,org_id) -> ocpi_sessions(id,org_id) ON DELETE NO ACTION":                                                         "the key has the org: never across orgs; the OCPI CDRs go before the OCPI sessions",
		"ocpi_sessions(authorization_id) -> ocpi_authorizations(id) ON DELETE SET NULL":                                                        "a session takes only an authorization of its org (the store checks it): never across orgs; the sessions go before the authorizations",
		"ocpi_sessions(connection_id,org_id) -> ocpi_connections(id,org_id) ON DELETE NO ACTION":                                               "as ocpi_authorizations(connection_id,org_id)",
		"ocpi_sessions(party_ref,org_id) -> ocpi_tenant_parties(id,org_id) ON DELETE NO ACTION":                                                "as ocpi_authorizations(party_ref,org_id)",
		"ocpi_commands(connection_id,org_id) -> ocpi_connections(id,org_id) ON DELETE NO ACTION":                                               "the key has the org: never across orgs; the commands go before the connections",
		"ocpi_commands(party_ref,org_id) -> ocpi_tenant_parties(id,org_id) ON DELETE NO ACTION":                                                "the key has the org: never across orgs; the commands go before the parties",
		"ocpi_reservations(connection_id,org_id) -> ocpi_connections(id,org_id) ON DELETE NO ACTION":                                           "the key has the org: never across orgs; the reservations go before the connections",
		"ocpi_reservations(party_ref,org_id) -> ocpi_tenant_parties(id,org_id) ON DELETE NO ACTION":                                            "the key has the org: never across orgs; the reservations go before the parties",
		"ocpi_tokens(connection_id,org_id) -> ocpi_connections(id,org_id) ON DELETE NO ACTION":                                                 "the key has the org: never across orgs; the tokens go before the connections",
		"ocpi_tokens(party_ref,org_id) -> ocpi_tenant_parties(id,org_id) ON DELETE NO ACTION":                                                  "the key has the org: never across orgs; the tokens go before the parties",
		"ocpi_connection_modules(connection_id) -> ocpi_connections(id) ON DELETE CASCADE":                                                     "the sync state belongs to the org of its connection: never across orgs; deleted with the connections",
		"ocpi_connections(party_ref,org_id) -> ocpi_tenant_parties(id,org_id) ON DELETE NO ACTION":                                             "the key has the org: never across orgs; the connections go before the parties",
		"ocpi_hub_parties(connection_id) -> ocpi_connections(id) ON DELETE CASCADE":                                                            "as ocpi_connection_modules",
		"ocpi_location_index(party_ref,org_id) -> ocpi_tenant_parties(id,org_id) ON DELETE NO ACTION":                                          "the key has the org: never across orgs; the index goes before the parties",
		"ocpi_push_queue(connection_id) -> ocpi_connections(id) ON DELETE CASCADE":                                                             "as ocpi_connection_modules",
		"tariff_versions(tariff_id) -> tariffs(id) ON DELETE CASCADE":                                                                          "a version belongs to the org of its tariff: never across orgs; deleted before the tariffs",
		"tenant_hostnames(org_id) -> tenants(org_id) ON DELETE CASCADE":                                                                        "the row of the tenant is never deleted",
		"tenant_trust_anchors(issuing_ca_id) -> platform_issuing_cas(id) ON DELETE NO ACTION":                                                  "the issuing CAs of the platform are never deleted",
		"token_groups(override_tariff_ref) -> tariffs(id) ON DELETE RESTRICT":                                                                  "a reference of another org: the purge is refused",
		"tokens(token_group_id) -> token_groups(id) ON DELETE SET NULL":                                                                        "the tokens go before the groups; a group that a token of another org is in is a reference of another org and is not deleted",
		"transaction_meter_values(charge_station_id,transaction_id) -> transactions(charge_station_id,id) ON DELETE CASCADE":                   "the meter values belong to the org of their session, wherever the station is now: never across orgs; deleted before the sessions",
		"variable_monitoring(charge_station_id) -> charge_stations(charge_station_id) ON DELETE CASCADE":                                       "the rows of a station have the org of the station (a transfer moves them) and go first, by their org: never across orgs (row 11-57)",
	}
	var inSchema []string
	for _, k := range schemaForeignKeys(t) {
		inSchema = append(inSchema, k.String())
		assert.Contains(t, decided, k.String(), "the foreign key %s is not decided for the purge", k)
	}
	for k := range decided {
		assert.Contains(t, inSchema, k, "the foreign key %s is decided for the purge and is not in the schema", k)
	}
}

// Every statement of the purge is accepted by PostgreSQL, deletes and counts nothing of a
// tenant that is not purging, and reads its rows by the org only.
func TestPurgeStatementsAreAccepted(t *testing.T) {
	ctx := context.Background()
	s := emptyTestStore(t)
	storetest.FillTenants(t, s, storetest.TenantFixture{OrgId: testOrgA, Mark: "MARKA"})
	for _, table := range store.TenantPurgeTables() {
		statement, err := postgres.TenantPurgeStatement(table)
		require.NoError(t, err, table.Table)
		deleted, err := testPool.Exec(ctx, statement, testOrgA, store.TenantPurgeBatchSize)
		require.NoError(t, err, table.Table)
		assert.Zero(t, deleted.RowsAffected(), "%s: the tenant is active", table.Table)
		count, err := postgres.TenantPurgeCountStatement(table)
		require.NoError(t, err, table.Table)
		var n int64
		require.NoError(t, testPool.QueryRow(ctx, count, testOrgA).Scan(&n), table.Table)
		assert.Contains(t, statement, "$1::uuid", table.Table)
	}
	_, err := postgres.TenantPurgeStatement(store.TenantPurgeTable{Table: "cdrs", Owner: store.TenantDataOwnerOrg})
	assert.Error(t, err, "the CDRs are not deleted by a statement of the tables")
	_, err = postgres.TenantPurgeStatement(store.TenantPurgeTable{Table: "tenants", Owner: store.TenantDataOwnerOrg})
	assert.Error(t, err)
}

// Migration 000063 adds the statuses purging and purged. Down makes a tenant that is
// purging or purged cancelled: the older manager knows that status, and nothing comes back.
func TestMigration_TenantPurgeStatuses(t *testing.T) {
	ctx := context.Background()
	const (
		versionBefore = 62
		versionAfter  = 63
		orgPurging    = "0193b2c4-0000-7000-8000-0000000000c1"
		orgPurged     = "0193b2c4-0000-7000-8000-0000000000c2"
		orgActive     = "0193b2c4-0000-7000-8000-0000000000c3"
		orgSuspended  = "0193b2c4-0000-7000-8000-0000000000c4"
	)
	migrationConnString, pool := migrationTestDatabase(t, "maeve_migration_000063")
	statuses := func() map[string]string {
		rows, err := pool.Query(ctx, `SELECT org_id::text, status FROM tenants`)
		require.NoError(t, err)
		defer rows.Close()
		out := map[string]string{}
		for rows.Next() {
			var org, status string
			require.NoError(t, rows.Scan(&org, &status))
			out[org] = status
		}
		require.NoError(t, rows.Err())
		return out
	}
	setStatus := func(orgId, status string) error {
		_, err := pool.Exec(ctx, `UPDATE tenants SET status = $2 WHERE org_id = $1`, orgId, status)
		return err
	}

	migrateTo(t, migrationConnString, versionBefore)
	for i, org := range []string{orgPurging, orgPurged, orgActive, orgSuspended} {
		_, err := pool.Exec(ctx, `INSERT INTO tenants (org_id, path, slug, org_key) VALUES ($1, $2::ltree, $3, $4)`,
			org, strings.ReplaceAll(org, "-", ""), fmt.Sprintf("tenant-%d", i), fmt.Sprintf("tnt%02d", i))
		require.NoError(t, err)
	}
	require.NoError(t, setStatus(orgSuspended, "suspended"))
	requireConstraint(t, setStatus(orgPurging, "purging"), "tenants_status_check", "purging before the migration")
	requireConstraint(t, setStatus(orgPurged, "purged"), "tenants_status_check", "purged before the migration")

	migrateTo(t, migrationConnString, versionAfter)
	require.NoError(t, setStatus(orgPurging, "purging"))
	require.NoError(t, setStatus(orgPurged, "purged"))
	requireConstraint(t, setStatus(orgActive, "deleted"), "tenants_status_check", "a status that is none")
	assert.Equal(t, map[string]string{orgPurging: "purging", orgPurged: "purged", orgActive: "active", orgSuspended: "suspended"}, statuses())

	migrateTo(t, migrationConnString, versionBefore)
	assert.Equal(t, map[string]string{orgPurging: "cancelled", orgPurged: "cancelled", orgActive: "active", orgSuspended: "suspended"}, statuses())
	requireConstraint(t, setStatus(orgPurging, "purging"), "tenants_status_check", "purging after the down migration")

	migrateTo(t, migrationConnString, versionAfter)
	assert.Equal(t, map[string]string{orgPurging: "cancelled", orgPurged: "cancelled", orgActive: "active", orgSuspended: "suspended"}, statuses())
}
