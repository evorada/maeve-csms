// SPDX-License-Identifier: Apache-2.0

package store

import (
	"context"
	"encoding/json"
	"fmt"
)

// TenantArchiveSet names one set of rows of the legal archive of a tenant: what one file
// of the archive holds.
type TenantArchiveSet string

const (
	// TenantArchiveCdrs are the CDRs of the org, every one of them: debit CDRs, credit
	// CDRs and the CDRs that they take back, and the CDRs of sessions on a charge station
	// that belongs to another org now. A CDR keeps the org that it was made for.
	TenantArchiveCdrs TenantArchiveSet = "cdrs"
	// TenantArchiveSessions are the transactions that those CDRs name, with their totals
	// and without their meter values.
	TenantArchiveSessions TenantArchiveSet = "sessions"
	// TenantArchiveTariffVersions are the versions of the tariffs of the org that those
	// CDRs were rated with.
	TenantArchiveTariffVersions TenantArchiveSet = "tariff_versions"
)

// TenantArchiveSetSpec says what a set of the legal archive is made of. Its rows come from
// the table of a dataset of the export, and it has only columns that the export has: what
// an export never holds (TenantDatasetSpec.Omitted) the archive never holds either.
type TenantArchiveSetSpec struct {
	Name TenantArchiveSet
	// Dataset is the dataset of the export whose table the rows are read from.
	Dataset TenantDataset
	// Columns are the columns of the set in their order, each named: a set is never the
	// whole row, and a column that is added to the table is in no archive until it is
	// named here.
	Columns []string
	// Left are the exported columns of the dataset that the set does not have, with the
	// reason. Every exported column of the dataset is in Columns or in Left, so that
	// whoever adds a column to the export decides about the archive too.
	Left map[string]string
	// OrderBy are the columns that the rows are ordered by.
	OrderBy []string
}

// Why a column of a transaction is not in the sessions of the archive.
const (
	leftTokenGroup   = "the group of the token is not part of what the session cost: the CDR names the token that paid"
	leftWorkingState = "working state of the session while it ran; the totals are in the columns that are archived"
)

// TenantArchiveSets are the sets of the legal archive in the order in which they are
// written. Identifiers of tokens are in them as they are stored: an archive is not masked.
var TenantArchiveSets = []TenantArchiveSetSpec{
	{Name: TenantArchiveCdrs, Dataset: "cdrs",
		Columns: []string{"id", "org_id", "party_ref", "country_code", "party_id", "ocpi_id", "station_key",
			"transaction_id", "revision", "financial_type", "credit_reference_id", "start_date_time", "end_date_time",
			"auth_method", "authorization_reference", "token", "token_uid", "contract_id", "emsp_country_code",
			"emsp_party_id", "location", "location_id", "evse_uid", "connector_uid", "meter_id", "meter_start_wh",
			"meter_stop_wh", "currency", "tariff_id", "tariff_version", "tariff_source", "tariff", "charging_periods",
			"price_breakdown", "rating_input", "total_energy_wh", "total_time_s", "total_charging_s", "total_parking_s",
			"total_cost_excl_vat", "total_cost_incl_vat", "total_fixed_cost_excl_vat", "total_fixed_cost_incl_vat",
			"total_energy_cost_excl_vat", "total_energy_cost_incl_vat", "total_time_cost_excl_vat",
			"total_time_cost_incl_vat", "total_parking_cost_excl_vat", "total_parking_cost_incl_vat", "unpriced",
			"remark", "correction", "created_at"},
		OrderBy: []string{"id"}},
	{Name: TenantArchiveSessions, Dataset: "transactions",
		Columns: []string{"id", "charge_station_id", "org_id", "token_uid", "token_type", "meter_start", "meter_stop",
			"start_timestamp", "stop_timestamp", "stopped_reason", "offline", "evse_id", "connector_id", "energy_wh",
			"tariff_id", "tariff_version", "tariff_source", "idle_s", "charging_s", "average_power_w", "cost_currency",
			"cost_excl_vat", "cost_incl_vat", "cost_final", "cost_rated_at", "created_at", "updated_at"},
		Left: map[string]string{
			"id_token_group":  leftTokenGroup,
			"token_group_id":  leftTokenGroup,
			"updated_seq_no":  leftWorkingState,
			"last_cost":       leftWorkingState,
			"idle_started_at": leftWorkingState,
			"analysed_at":     leftWorkingState,
			"reservation_id":  "the reservation that the session used is not archived",
			"no_cdr":          "says that a session gets no CDR; every session of the archive has one",
			"remote_start_id": "says how the session was started, which is not part of what it cost",
			"charging_state":  leftWorkingState,
			"last_seq_no":     leftWorkingState,
		},
		OrderBy: []string{"charge_station_id", "id"}},
	{Name: TenantArchiveTariffVersions, Dataset: "tariff_versions",
		Columns: []string{"tariff_id", "version", "currency", "type", "tariff_alt_text", "tariff_alt_url",
			"min_price_excl_vat", "min_price_incl_vat", "max_price_excl_vat", "max_price_incl_vat", "start_date_time",
			"end_date_time", "elements", "energy_mix", "idle_detection", "created_at"},
		Left: map[string]string{
			"created_by": "names who made the version: a person or a service, and not part of the price",
		},
		OrderBy: []string{"tariff_id", "version"}},
}

// FindTenantArchiveSet returns the set of the legal archive with the name.
func FindTenantArchiveSet(name TenantArchiveSet) (*TenantArchiveSetSpec, bool) {
	for i := range TenantArchiveSets {
		if TenantArchiveSets[i].Name == name {
			return &TenantArchiveSets[i], true
		}
	}
	return nil, false
}

// Rows returns the set as the rows of its table: the table, the columns of the set with
// the filters that the export has for them, and the order. Nothing is masked. It is an
// error when the set is not declared as CheckTenantArchiveSets wants it.
func (a *TenantArchiveSetSpec) Rows() (*TenantDatasetSpec, error) {
	return a.RowsOf(TenantDatasets)
}

// RowsOf is Rows against the given datasets of the export.
func (a *TenantArchiveSetSpec) RowsOf(datasets []TenantDatasetSpec) (*TenantDatasetSpec, error) {
	if !tenantDataIdentifier.MatchString(string(a.Name)) {
		return nil, fmt.Errorf("archive set %q: the name is not an identifier", a.Name)
	}
	var dataset *TenantDatasetSpec
	for i := range datasets {
		if datasets[i].Name == a.Dataset {
			dataset = &datasets[i]
		}
	}
	if dataset == nil {
		return nil, fmt.Errorf("archive set %s: no dataset %q", a.Name, a.Dataset)
	}
	if len(a.Columns) == 0 || len(a.OrderBy) == 0 {
		return nil, fmt.Errorf("archive set %s: no columns or no order", a.Name)
	}
	exported := make(map[string]TenantDataColumn, len(dataset.Columns))
	for _, c := range dataset.Columns {
		exported[c.Name] = c
	}
	rows := &TenantDatasetSpec{Name: TenantDataset(a.Name), Table: dataset.Table, Owner: dataset.Owner}
	named := map[string]bool{}
	for _, name := range a.Columns {
		c, found := exported[name]
		switch {
		case !found:
			// also a column that the export omits: it is never read
			return nil, fmt.Errorf("archive set %s: the column %q is not a column that the dataset %s exports", a.Name, name, dataset.Name)
		case named[name]:
			return nil, fmt.Errorf("archive set %s: the column %s is declared twice", a.Name, name)
		case a.Left[name] != "":
			return nil, fmt.Errorf("archive set %s: the column %s is archived and left out", a.Name, name)
		}
		named[name] = true
		// an archive is not masked
		c.Mask, c.MaskWhen = "", nil
		if c.PathsFrom != "" && !contains(a.Columns, c.PathsFrom) {
			return nil, fmt.Errorf("archive set %s: the column %s needs the column %s", a.Name, name, c.PathsFrom)
		}
		rows.Columns = append(rows.Columns, c)
	}
	for name, reason := range a.Left {
		if _, found := exported[name]; !found || reason == "" {
			return nil, fmt.Errorf("archive set %s: the column %q that is left out is no exported column of %s, or has no reason", a.Name, name, dataset.Name)
		}
	}
	for _, c := range dataset.Columns {
		if !named[c.Name] && a.Left[c.Name] == "" {
			return nil, fmt.Errorf("archive set %s: the column %s of the dataset %s is neither archived nor left out", a.Name, c.Name, dataset.Name)
		}
	}
	for _, name := range a.OrderBy {
		if !named[name] {
			return nil, fmt.Errorf("archive set %s: the order names the column %s that is not archived", a.Name, name)
		}
		rows.OrderBy = append(rows.OrderBy, name)
	}
	return rows, nil
}

func contains(names []string, name string) bool {
	for _, n := range names {
		if n == name {
			return true
		}
	}
	return false
}

// CheckTenantArchiveSets says what is wrong with the sets of the legal archive as they
// are declared against the datasets of the export, or nil: a name that is not a plain
// identifier (it becomes a file name), a set that is declared twice, a dataset that does
// not exist, a column that the export does not have, an exported column that is neither
// archived nor left out with a reason. The stores rely on it.
func CheckTenantArchiveSets(sets []TenantArchiveSetSpec, datasets []TenantDatasetSpec) error {
	names := map[TenantArchiveSet]bool{}
	for i := range sets {
		if names[sets[i].Name] {
			return fmt.Errorf("archive set %s is declared twice", sets[i].Name)
		}
		names[sets[i].Name] = true
		if _, err := sets[i].RowsOf(datasets); err != nil {
			return err
		}
	}
	return nil
}

// TenantArchiveSnapshot is the data of one org as it was at one moment. It can be read
// only inside the call of TenantArchiveStore.ReadTenantArchive that made it.
type TenantArchiveSnapshot interface {
	// ReadSet calls emit for every row of the set, in the order of the set, with the row
	// as one JSON object that has exactly the columns of the set, and returns how many
	// rows there were. The rows are read one after the other; an error of emit ends the
	// read and is returned. One set is read at a time. A set that is not in
	// TenantArchiveSets is an error.
	ReadSet(ctx context.Context, set TenantArchiveSet, emit func(row json.RawMessage) error) (int64, error)
}

// TenantArchiveStore reads what the legal archive of a tenant holds. Nothing here writes
// or deletes. Firestore returns ErrNotImplemented.
type TenantArchiveStore interface {
	// ReadTenantArchive calls read with a snapshot of the data of the org: all sets that
	// are read from it show the same moment, so that a session that a CDR of the archive
	// names is in the archive as it was when the CDR was read, and the number of the CDRs
	// is the number of the CDRs that the org had at that moment. What is written while
	// read runs is not in the snapshot. PostgreSQL reads on the primary, in one read-only
	// transaction of its own that is open until read returns: it cannot be called inside
	// RunInTx. The error of read is returned.
	//
	// What belongs to the org:
	//   - cdrs: the CDRs whose org is the org (Cdr.OrgId).
	//   - sessions: the transactions that those CDRs name by charge station and
	//     transaction id, when the transaction belongs to the org or to no org
	//     (LegacyOrgId): a CDR is made for the org of its transaction, and for the org of
	//     the charge station when the transaction has none.
	//   - tariff_versions: the versions that those CDRs name by tariff and version, of
	//     the tariffs of the org.
	// No row of another org is in any set, whoever a row refers to.
	ReadTenantArchive(ctx context.Context, orgId string, read func(snapshot TenantArchiveSnapshot) error) error
}
