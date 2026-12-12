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
