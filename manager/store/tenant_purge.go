// SPDX-License-Identifier: Apache-2.0

package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

// TenantPurgeBatchSize is the most rows that one statement of a purge deletes. Each such
// statement is a transaction of its own.
const TenantPurgeBatchSize = 5000

// ErrTenantCdrsDiffer is returned by DeleteTenantCdrs when the org does not have exactly
// the CDRs that its legal archive holds: nothing was deleted.
var ErrTenantCdrsDiffer = errors.New("the CDRs of the tenant are not the CDRs of its legal archive")

// TenantPurgeRule says which rows of a table of an org a purge deletes.
type TenantPurgeRule string

const (
	// TenantPurgeRows deletes every row of the org.
	TenantPurgeRows TenantPurgeRule = "rows"
	// TenantPurgeMessageLog deletes every row of the org in one statement, whatever the
	// size of a batch: the message log is partitioned by day, and its rows cannot be
	// picked in batches as those of the other tables are. It holds the days of its
	// retention only.
	TenantPurgeMessageLog TenantPurgeRule = "message_log"
	// TenantPurgePublished deletes the events of the org that were published. An event
	// that is not published yet stays, is published, and goes with the retention of the
	// outbox.
	TenantPurgePublished TenantPurgeRule = "published"
	// TenantPurgeExports deletes the export jobs of the org. Its archive jobs and its
	// purge jobs stay: they say what was archived and what was deleted.
	TenantPurgeExports TenantPurgeRule = "exports"
)

// TenantPurgeTable is a table that a purge deletes rows of an org from.
type TenantPurgeTable struct {
	Table string
	// Owner says how a row belongs to an org: as in a dataset. A row of a station
	// belongs to the org that has the station now, and a row whose station is not
	// registered any more to the tenant that has the org key that its station key starts
	// with.
	Owner TenantDataOwner
	Rule  TenantPurgeRule
}

// TenantPurgeOnly are the tables that hold rows of an org and that a purge never
// deletes from with PurgeTenantTable, with the way in which their rows go.
var TenantPurgeOnly = map[string]string{
	"cdrs":             "deleted by DeleteTenantCdrs only: all of them in one transaction that compares their number with the legal archive",
	"tenant_hostnames": "cleared by FinishTenantPurge, unless a charge station that was transferred to another org still connects through them",

	"ocpi_connection_modules": ocpiDeletedWithConnection,
	"ocpi_hub_parties":        ocpiDeletedWithConnection,
	"ocpi_push_queue":         ocpiDeletedWithConnection,
}

const ocpiDeletedWithConnection = "deleted with their OCPI connection through ON DELETE CASCADE"

// TenantPurgeKept are the tables that a purge deletes nothing from, with the reason.
var TenantPurgeKept = map[string]string{
	"tenants":              "the row of the tenant is what is left of it: the org id, the place in the tree, the slug and the org key are never given to another tenant, and the org key says whose a station key is",
	"certificates":         "the certificates of the ISO 15118 contracts, shared by all orgs: no row belongs to an org",
	"platform_issuing_cas": "the issuing CAs of the platform: no row belongs to an org",
	"schema_migrations":    "the version of the schema: no row belongs to an org",
}

// tenantPurgeOrder is the order in which a purge deletes from the tables: a table that
// refers to another one comes before it, so that no foreign key deletes or changes a
// row on its own and none refuses a delete. The rows of the charge stations come before
// the charge stations, which say whose they are.
var tenantPurgeOrder = []TenantPurgeTable{
	// the credentials that act for the org, before the files. A credential of another
	// org to a file of the org (a firmware that an org below inherits) goes with the file
	// through its foreign key: it opens nothing once the file is gone
	{Table: "file_credentials", Owner: TenantDataOwnerOrg},
	{Table: "files", Owner: TenantDataOwnerOrg},

	// the multi-party OCPI data: the CDRs refer to their session, which refers to its
	// authorization; all of them, the tokens, the commands and reservations of the eMSPs,
	// the index and the connections refer to their party
	{Table: "ocpi_cdrs", Owner: TenantDataOwnerOrg},
	{Table: "ocpi_sessions", Owner: TenantDataOwnerOrg},
	{Table: "ocpi_authorizations", Owner: TenantDataOwnerOrg},
	{Table: "ocpi_tokens", Owner: TenantDataOwnerOrg},
	{Table: "ocpi_commands", Owner: TenantDataOwnerOrg},
	{Table: "ocpi_reservations", Owner: TenantDataOwnerOrg},
	{Table: "ocpi_location_index", Owner: TenantDataOwnerOrg},
	{Table: "ocpi_connections", Owner: TenantDataOwnerOrg},
	{Table: "ocpi_tenant_parties", Owner: TenantDataOwnerOrg},
	{Table: "ocpi_registrations", Owner: TenantDataOwnerOrg},
	{Table: "ocpi_parties", Owner: TenantDataOwnerOrg},
	{Table: "locations", Owner: TenantDataOwnerOrg},

	// the certificates of the stations refer to the CA that issued them
	{Table: "issued_station_certificates", Owner: TenantDataOwnerOrg},
	{Table: "tenant_trust_anchors", Owner: TenantDataOwnerOrg},

	{Table: "device_model_variables", Owner: TenantDataOwnerOrg},
	{Table: "device_model_report_requests", Owner: TenantDataOwnerOrg},
	// the rows of the charge stations of the org, before the charge stations: they have
	// the org of their charge station, which a transfer moves them to
	{Table: "variable_monitoring", Owner: TenantDataOwnerOrg},
	{Table: "charge_station_event", Owner: TenantDataOwnerOrg},
	{Table: "display_messages", Owner: TenantDataOwnerOrg},
	{Table: "connector_presence_days", Owner: TenantDataOwnerOrg},
	{Table: "connector_status_history", Owner: TenantDataOwnerOrg},
	{Table: "commands", Owner: TenantDataOwnerOrg},
	{Table: "session_rule_events", Owner: TenantDataOwnerOrg},
	{Table: "session_rules", Owner: TenantDataOwnerOrg},
	{Table: "charging_profiles", Owner: TenantDataOwnerOrg},
	{Table: "reservations", Owner: TenantDataOwnerOrg},

	// the sessions of the org, wherever their charge stations are now. The CDRs are gone
	// before anything here is deleted (DeleteTenantCdrs)
	{Table: "meter_values", Owner: TenantDataOwnerOrg},
	{Table: "transaction_meter_values", Owner: TenantDataOwnerTransaction},
	{Table: "transactions", Owner: TenantDataOwnerOrg},

	// what is kept by the key of a charge station, before the charge stations
	{Table: "local_auth_list_versions", Owner: TenantDataOwnerStation},
	{Table: "local_auth_list_entries", Owner: TenantDataOwnerStation},
	{Table: "device_report", Owner: TenantDataOwnerStation},
	{Table: "connector_status", Owner: TenantDataOwnerStation},
	{Table: "charge_station_status", Owner: TenantDataOwnerStation},
	{Table: "charge_station_runtime", Owner: TenantDataOwnerStation},
	{Table: "charge_station_settings", Owner: TenantDataOwnerStation},
	{Table: "charge_station_certificates", Owner: TenantDataOwnerStation},
	{Table: "charge_station_triggers", Owner: TenantDataOwnerStation},
	{Table: "charge_station_data_transfer", Owner: TenantDataOwnerStation},
	{Table: "charge_station_clear_cache", Owner: TenantDataOwnerStation},
	{Table: "charge_station_change_availability", Owner: TenantDataOwnerStation},
	{Table: "charge_station_certificate_queries", Owner: TenantDataOwnerStation},
	{Table: "charge_station_certificate_deletions", Owner: TenantDataOwnerStation},
	{Table: "remote_start_transaction_requests", Owner: TenantDataOwnerStation},
	{Table: "remote_stop_transaction_requests", Owner: TenantDataOwnerStation},
	{Table: "reset_request", Owner: TenantDataOwnerStation},
	{Table: "unlock_connector_request", Owner: TenantDataOwnerStation},
	{Table: "diagnostics_request", Owner: TenantDataOwnerStation},
	{Table: "diagnostics_status", Owner: TenantDataOwnerStation},
	{Table: "log_request", Owner: TenantDataOwnerStation},
	{Table: "log_status", Owner: TenantDataOwnerStation},
	{Table: "firmware_update_request", Owner: TenantDataOwnerStation},
	{Table: "firmware_update_status", Owner: TenantDataOwnerStation},
	{Table: "publish_firmware_status", Owner: TenantDataOwnerStation},

	// the asset model from the connectors up: a connector refers to its EVSE, an EVSE to
	// its charge station and its location, a charge station to its location
	{Table: "asset_connectors", Owner: TenantDataOwnerOrg},
	{Table: "asset_evses", Owner: TenantDataOwnerOrg},
	{Table: "charge_stations", Owner: TenantDataOwnerOrg},
	{Table: "asset_locations", Owner: TenantDataOwnerOrg},

	// the tokens refer to their group, and the groups, the connectors and the locations
	// to a tariff: the tariffs go last
	{Table: "tokens", Owner: TenantDataOwnerOrg},
	{Table: "token_groups", Owner: TenantDataOwnerOrg},
	{Table: "tariff_versions", Owner: TenantDataOwnerTariff},
	{Table: "tariffs", Owner: TenantDataOwnerOrg},

	{Table: "ocpp_message_log", Owner: TenantDataOwnerOrg, Rule: TenantPurgeMessageLog},
	{Table: "outbox_events", Owner: TenantDataOwnerOrg, Rule: TenantPurgePublished},
	{Table: "tenant_data_jobs", Owner: TenantDataOwnerOrg, Rule: TenantPurgeExports},
}

// TenantPurgeTables returns the tables that a purge deletes rows of an org from with
// PurgeTenantTable, in the order in which it does. The slice is a copy.
func TenantPurgeTables() []TenantPurgeTable {
	tables := make([]TenantPurgeTable, len(tenantPurgeOrder))
	for i, t := range tenantPurgeOrder {
		if t.Rule == "" {
			t.Rule = TenantPurgeRows
		}
		tables[i] = t
	}
	return tables
}

// FindTenantPurgeTable returns the table of TenantPurgeTables with the name.
func FindTenantPurgeTable(table string) (TenantPurgeTable, bool) {
	for _, t := range TenantPurgeTables() {
		if t.Table == table {
			return t, true
		}
	}
	return TenantPurgeTable{}, false
}

// CheckTenantPurgeTables says what is wrong with the tables of the purge as they are
// declared, or nil. Every table of a dataset and every table that is left out of the
// export is purged in exactly one way or kept with a reason; a table of a dataset is
// purged by the owner that the export reads it by; and no table is named twice. The
// stores rely on it, and a test of the schema says that no table is missing.
func CheckTenantPurgeTables(datasets []TenantDatasetSpec, excluded map[string]string) error {
	purged := map[string]TenantPurgeTable{}
	for _, t := range TenantPurgeTables() {
		switch {
		case !tenantDataIdentifier.MatchString(t.Table):
			return fmt.Errorf("purge: the table %q is not an identifier", t.Table)
		case purged[t.Table].Table != "":
			return fmt.Errorf("purge: the table %s is named twice", t.Table)
		case TenantPurgeOnly[t.Table] != "" || TenantPurgeKept[t.Table] != "":
			return fmt.Errorf("purge: the table %s is purged and kept", t.Table)
		}
		switch t.Owner {
		case TenantDataOwnerOrg, TenantDataOwnerStation, TenantDataOwnerTransaction, TenantDataOwnerTariff:
		default:
			return fmt.Errorf("purge: the table %s has an unknown owner %q", t.Table, t.Owner)
		}
		switch t.Rule {
		case TenantPurgeRows, TenantPurgeMessageLog, TenantPurgePublished, TenantPurgeExports:
		default:
			return fmt.Errorf("purge: the table %s has an unknown rule %q", t.Table, t.Rule)
		}
		purged[t.Table] = t
	}
	for table := range TenantPurgeOnly {
		if TenantPurgeKept[table] != "" {
			return fmt.Errorf("purge: the table %s is purged and kept", table)
		}
	}
	decided := func(table string) bool {
		return purged[table].Table != "" || TenantPurgeOnly[table] != "" || TenantPurgeKept[table] != ""
	}
	for i := range datasets {
		d := &datasets[i]
		if !decided(d.Table) {
			return fmt.Errorf("purge: the table %s of the dataset %s is neither purged nor kept", d.Table, d.Name)
		}
		if t := purged[d.Table]; t.Table != "" && (t.Owner != d.Owner || t.Rule != TenantPurgeRows) {
			return fmt.Errorf("purge: the table %s of the dataset %s is not purged as it is exported", d.Table, d.Name)
		}
	}
	for table := range excluded {
		if !decided(table) {
			return fmt.Errorf("purge: the table %s is neither purged nor kept", table)
		}
	}
	return nil
}

// TenantPurgeChecks is what a purge looks at before it deletes anything.
type TenantPurgeChecks struct {
	// Cdrs is how many CDRs the org has.
	Cdrs int64
	// CdrsPending is how many ended transactions of the org have no CDR and will get one:
	// the transactions that the sweep of the CDRs takes, also when the delay of the CDRs
	// has not passed for them yet.
	CdrsPending int64
	// SessionsActive is how many transactions of the org have not ended and had activity
	// since the time that was asked for. The activity of a transaction is the newest of
	// its start, the last change of its row and the newest meter value that was received
	// for it.
	SessionsActive int64
	// ForeignReferences is how many rows of other orgs refer to a row of the org: the
	// purge would have to change or delete them, or could not delete what they refer to.
	ForeignReferences int64
	// Files is how many files of the org still have their content in the file store.
	Files int64
}

// TenantPurgeProgress is what a purge job records in its parameters when it has deleted
// the CDRs of the org: the point after which the purge does not go back.
type TenantPurgeProgress struct {
	// CdrsDeleted is true when the CDRs of the org were deleted.
	CdrsDeleted bool `json:"cdrs_deleted,omitempty"`
	// ArchiveJobId is the archive job whose count the CDRs were compared with.
	ArchiveJobId string `json:"archive_job_id,omitempty"`
	// Cdrs is how many CDRs were deleted: the number that the archive holds.
	Cdrs int64 `json:"cdrs,omitempty"`
	// LegacySessions is how many sessions without an org of their own were deleted with
	// the CDRs that name them.
	LegacySessions int64 `json:"legacy_sessions,omitempty"`
	// At is when the CDRs were deleted.
	At *time.Time `json:"at,omitempty"`
}

// tenantPurgeParams is the member of the parameters of a purge job that holds its
// progress.
const tenantPurgeParams = "purge"

// TenantPurgeProgressOf returns what a purge job has recorded, and false for a job that
// is no purge job or has recorded nothing.
func TenantPurgeProgressOf(job *TenantDataJob) (TenantPurgeProgress, bool) {
	var progress TenantPurgeProgress
	if job == nil || job.Kind != TenantDataJobPurge || len(job.Params) == 0 {
		return progress, false
	}
	var params map[string]json.RawMessage
	if err := json.Unmarshal(job.Params, &params); err != nil || len(params[tenantPurgeParams]) == 0 {
		return progress, false
	}
	if err := json.Unmarshal(params[tenantPurgeParams], &progress); err != nil {
		return TenantPurgeProgress{}, false
	}
	return progress, progress.CdrsDeleted
}

// WithTenantPurgeProgress returns the parameters of a purge job with the progress in
// them. What else the parameters hold stays.
func WithTenantPurgeProgress(params json.RawMessage, progress TenantPurgeProgress) (json.RawMessage, error) {
	members := map[string]json.RawMessage{}
	if len(params) > 0 {
		if err := json.Unmarshal(params, &members); err != nil {
			return nil, fmt.Errorf("the parameters of the purge job: %w", err)
		}
	}
	encoded, err := json.Marshal(progress)
	if err != nil {
		return nil, err
	}
	members[tenantPurgeParams] = encoded
	out, err := json.Marshal(members)
	if err != nil {
		return nil, err
	}
	if len(out) > MaxTenantDataJobParamsBytes {
		return nil, fmt.Errorf("the parameters of the purge job are longer than %d bytes", MaxTenantDataJobParamsBytes)
	}
	return out, nil
}

// TenantPurgeStore deletes the data of a tenant. It is the only part of a store that
// does, and it is for the purge job of a tenant that is being purged alone. Every call
// names the org, and no call deletes a row of another org: not by its own statements and
// not through a foreign key. Firestore returns ErrNotImplemented.
type TenantPurgeStore interface {
	// TenantPurgeChecks counts what a purge looks at before it deletes anything. A
	// transaction counts as active when it had activity after activeSince.
	TenantPurgeChecks(ctx context.Context, orgId string, activeSince time.Time) (*TenantPurgeChecks, error)

	// TenantPurgeProgress returns what the purge jobs of the org have recorded: the
	// progress of the job that deleted the CDRs of the org, and false when no job has.
	TenantPurgeProgress(ctx context.Context, orgId string) (TenantPurgeProgress, bool, error)

	// DeleteTenantCdrs deletes every CDR of the org of the purge job, in one transaction,
	// when the org has exactly want of them: the number that its legal archive holds. In
	// that transaction it also deletes the sessions without an org of their own (the
	// legacy org) that those CDRs name, with their meter values, and records in the
	// parameters of the job that the CDRs were deleted, against which archive job
	// (TenantPurgeProgressOf). It returns how many CDRs it deleted.
	//
	// Nothing is deleted and nothing is recorded when the number differs
	// (ErrTenantCdrsDiffer), when the tenant is not purging or the job is not a running
	// purge job of the org in the attempt of job (ErrInvalidState), and when the job is
	// not there (ErrNotFound).
	DeleteTenantCdrs(ctx context.Context, job *TenantDataJob, archiveJobId string, want int64, now time.Time) (int64, error)

	// PurgeTenantTable deletes at most limit rows of the org from one table of
	// TenantPurgeTables, in a transaction of its own, and returns how many it deleted:
	// less than limit when no row of the org is left in it. The limit is
	// TenantPurgeBatchSize at most; the message log, which is partitioned, is deleted for
	// the org in one statement whatever the limit. Which rows belong to the org is what
	// the export says (TenantDatasetSpec.Owner), and a row of a charge station that is
	// not registered any more belongs to the tenant whose org key its station key starts
	// with. The tenant must be purging (ErrInvalidState). A table that is not in
	// TenantPurgeTables is an error: nothing is deleted from a table that the purge does
	// not name.
	PurgeTenantTable(ctx context.Context, orgId, table string, limit int) (int64, error)

	// PurgeTenantDataset is PurgeTenantTable for the table of a dataset. The datasets
	// whose tables PurgeTenantTable does not delete from (TenantPurgeOnly,
	// TenantPurgeKept) are an error.
	PurgeTenantDataset(ctx context.Context, orgId string, dataset TenantDataset, limit int) (int64, error)

	// CountTenantRows returns, for every table that a purge deletes rows of an org from,
	// how many rows of the org it would still delete: the tables of TenantPurgeTables by
	// their rule, and the CDRs. A table without such rows is in the answer with 0. The
	// hostnames of the tenant are not counted: they go, or stay, with FinishTenantPurge.
	CountTenantRows(ctx context.Context, orgId string) (map[string]int64, error)
}
