// SPDX-License-Identifier: Apache-2.0

package postgres_test

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/store/postgres"
)

// The statement of a dataset names its columns one by one and never a column that the
// dataset leaves out: what is omitted is not read from the database.
func TestTenantDatasetStatementNamesTheExportedColumnsOnly(t *testing.T) {
	for i := range store.TenantDatasets {
		spec := &store.TenantDatasets[i]
		statement, err := postgres.TenantDatasetStatement(spec)
		require.NoError(t, err, string(spec.Name))

		assert.NotContains(t, statement, "*", "%s: every column is named", spec.Name)
		for _, c := range spec.Columns {
			assert.Contains(t, statement, `t."`+c.Name+`"`, string(spec.Name))
		}
		for name := range spec.Omitted {
			assert.NotContains(t, statement, `"`+name+`"`, "%s reads the omitted column %s", spec.Name, name)
		}
		assert.Contains(t, statement, `FROM "`+spec.Table+`" t`, string(spec.Name))
		assert.Equal(t, 1, strings.Count(statement, "$1"), "%s: the org is the one parameter", spec.Name)
		assert.NotContains(t, statement, "$2", string(spec.Name))
		assert.Contains(t, statement, "ORDER BY", string(spec.Name))
	}
}

func TestTenantDatasetStatementOfTheStations(t *testing.T) {
	spec, found := store.FindTenantDataset("station_settings")
	require.True(t, found)
	statement, err := postgres.TenantDatasetStatement(spec)
	require.NoError(t, err)
	assert.Equal(t, `SELECT row_to_json(r) FROM (SELECT t."charge_station_id", t."settings", t."created_at", t."updated_at" `+
		`FROM "charge_station_settings" t `+
		`WHERE t."charge_station_id" IN (SELECT cs.charge_station_id FROM charge_stations cs WHERE cs.org_id = $1) `+
		`ORDER BY t."charge_station_id") r`, statement)
}

// A dataset that is not declared as it must be gets no statement: its names become SQL.
func TestTenantDatasetStatementRefusesWhatIsNotAnIdentifier(t *testing.T) {
	for name, spec := range map[string]store.TenantDatasetSpec{
		"a table": {Name: "things", Table: `things" t; DROP TABLE tenants; --`, Owner: store.TenantDataOwnerOrg,
			Columns: []store.TenantDataColumn{{Name: "id"}}, OrderBy: []string{"id"}},
		"a column": {Name: "things", Table: "things", Owner: store.TenantDataOwnerOrg,
			Columns: []store.TenantDataColumn{{Name: `id", t."password`}}, OrderBy: []string{"id"}},
		"an order": {Name: "things", Table: "things", Owner: store.TenantDataOwnerOrg,
			Columns: []store.TenantDataColumn{{Name: "id"}}, OrderBy: []string{"id; DROP TABLE tenants"}},
		"an owner": {Name: "things", Table: "things", Owner: "everybody",
			Columns: []store.TenantDataColumn{{Name: "id"}}, OrderBy: []string{"id"}},
	} {
		statement, err := postgres.TenantDatasetStatement(&spec)
		require.Error(t, err, name)
		assert.Empty(t, statement, name)
	}
}

// The statement of a set of the legal archive names its columns one by one, never a
// column that the set leaves out, and filters every table that has an org by the org.
func TestTenantArchiveStatementNamesTheArchivedColumnsOnly(t *testing.T) {
	require.NoError(t, store.CheckTenantArchiveSets(store.TenantArchiveSets, store.TenantDatasets))
	for i := range store.TenantArchiveSets {
		set := &store.TenantArchiveSets[i]
		statement, err := postgres.TenantArchiveStatement(set)
		require.NoError(t, err, string(set.Name))

		assert.NotContains(t, statement, "*", "%s: every column is named", set.Name)
		for _, name := range set.Columns {
			assert.Contains(t, statement, `t."`+name+`"`, string(set.Name))
		}
		for name := range set.Left {
			assert.NotContains(t, statement, `"`+name+`"`, "%s reads the column %s that it leaves out", set.Name, name)
		}
		assert.NotContains(t, statement, "$2", "%s: the org is the one parameter", set.Name)
		assert.Contains(t, statement, "ORDER BY", string(set.Name))
		// the rows of every set are chosen by the org, wherever the statement reads a
		// table that has one
		_, where, found := strings.Cut(statement, ` FROM "`)
		require.True(t, found, string(set.Name))
		assert.Contains(t, where, "org_id", string(set.Name))
		assert.Equal(t, strings.Count(where, "org_id"), strings.Count(where, `org_id" = $1`)+
			strings.Count(where, "org_id = $1")+strings.Count(where, `org_id" IN ($1, `), "%s: every org is the org of the archive", set.Name)
	}
}

func TestTenantArchiveStatements(t *testing.T) {
	statement := func(name store.TenantArchiveSet) string {
		set, found := store.FindTenantArchiveSet(name)
		require.True(t, found)
		statement, err := postgres.TenantArchiveStatement(set)
		require.NoError(t, err)
		// without the columns
		from := strings.Index(statement, ` FROM "`)
		require.Positive(t, from)
		return statement[from:]
	}
	assert.Equal(t, ` FROM "cdrs" t WHERE t."org_id" = $1 ORDER BY t."id") r`, statement(store.TenantArchiveCdrs))
	assert.Equal(t, ` FROM "transactions" t WHERE (t."charge_station_id", t."id") IN `+
		`(SELECT c.station_key, c.transaction_id FROM cdrs c WHERE c.org_id = $1) `+
		`AND t."org_id" IN ($1, '00000000-0000-0000-0000-000000000000'::uuid) `+
		`ORDER BY t."charge_station_id", t."id") r`, statement(store.TenantArchiveSessions))
	assert.Equal(t, ` FROM "tariff_versions" t WHERE (t."tariff_id", t."version") IN `+
		`(SELECT c.tariff_id, c.tariff_version FROM cdrs c WHERE c.org_id = $1 AND c.tariff_id IS NOT NULL AND c.tariff_version IS NOT NULL) `+
		`AND t."tariff_id" IN (SELECT tf.id FROM tariffs tf WHERE tf.org_id = $1) `+
		`ORDER BY t."tariff_id", t."version") r`, statement(store.TenantArchiveTariffVersions))
}

// A set that is not declared as it must be, or that the store does not know, gets no
// statement.
func TestTenantArchiveStatementRefusesWhatIsNotDeclared(t *testing.T) {
	for name, set := range map[string]store.TenantArchiveSetSpec{
		"a column that the export does not have": {Name: store.TenantArchiveCdrs, Dataset: "cdrs", Columns: []string{"id", `id", t."x`}, OrderBy: []string{"id"}},
		"a dataset that does not exist":          {Name: store.TenantArchiveCdrs, Dataset: "passwords", Columns: []string{"id"}, OrderBy: []string{"id"}},
		"a name that is not an identifier":       {Name: "cdrs; DROP TABLE cdrs", Dataset: "cdrs", Columns: []string{"id"}, OrderBy: []string{"id"}},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := postgres.TenantArchiveStatement(&set)
			require.Error(t, err)
		})
	}

	t.Run("a set whose rows the store cannot choose", func(t *testing.T) {
		tokens, found := store.FindTenantDataset("token_groups")
		require.True(t, found)
		set := store.TenantArchiveSetSpec{Name: "token_groups", Dataset: "token_groups", OrderBy: tokens.OrderBy}
		for _, c := range tokens.Columns {
			set.Columns = append(set.Columns, c.Name)
		}
		_, err := postgres.TenantArchiveStatement(&set)
		require.ErrorContains(t, err, "does not know which rows")
	})
}
