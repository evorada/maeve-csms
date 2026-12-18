// SPDX-License-Identifier: Apache-2.0

package store_test

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thoughtworks/maeve-csms/manager/store"
)

// The sets of the legal archive as they are declared are sound: the CDRs, the sessions
// and the tariff versions, each with columns that the export has too.
func TestTenantArchiveSetsAreSound(t *testing.T) {
	require.NoError(t, store.CheckTenantArchiveSets(store.TenantArchiveSets, store.TenantDatasets))
	var names []store.TenantArchiveSet
	for i := range store.TenantArchiveSets {
		set := &store.TenantArchiveSets[i]
		names = append(names, set.Name)
		found, ok := store.FindTenantArchiveSet(set.Name)
		require.True(t, ok, string(set.Name))
		assert.Same(t, set, found)

		dataset, ok := store.FindTenantDataset(set.Dataset)
		require.True(t, ok, string(set.Name))
		exported := map[string]bool{}
		for _, c := range dataset.Columns {
			exported[c.Name] = true
		}
		for _, name := range set.Columns {
			assert.True(t, exported[name], "%s.%s is a column that the export has", set.Name, name)
			assert.Empty(t, dataset.Omitted[name], "%s.%s is not a column that the export leaves out", set.Name, name)
		}

		rows, err := set.Rows()
		require.NoError(t, err, string(set.Name))
		assert.Equal(t, dataset.Table, rows.Table)
		assert.False(t, rows.HasMasks(), "%s: an archive is not masked", set.Name)
		require.Len(t, rows.Columns, len(set.Columns))
		for j, c := range rows.Columns {
			assert.Equal(t, set.Columns[j], c.Name)
		}
		assert.Equal(t, set.OrderBy, rows.OrderBy)
	}
	assert.Equal(t, []store.TenantArchiveSet{store.TenantArchiveCdrs, store.TenantArchiveSessions, store.TenantArchiveTariffVersions}, names)
	_, found := store.FindTenantArchiveSet("tokens")
	assert.False(t, found)
}

// A session of the archive has its totals and none of what the archive is not for.
func TestTenantArchiveSessionsHoldTheTotalsOnly(t *testing.T) {
	sessions, found := store.FindTenantArchiveSet(store.TenantArchiveSessions)
	require.True(t, found)
	assert.Equal(t, store.TenantDataset("transactions"), sessions.Dataset, "the sessions are rows of the transactions, not of their meter values")
	for _, name := range []string{"id", "charge_station_id", "org_id", "token_uid", "meter_start", "meter_stop", "start_timestamp",
		"stop_timestamp", "energy_wh", "tariff_id", "tariff_version", "cost_excl_vat", "cost_incl_vat"} {
		assert.Contains(t, sessions.Columns, name)
	}
	for _, name := range []string{"id_token_group", "token_group_id", "last_cost", "updated_seq_no", "sampled_values"} {
		assert.NotContains(t, sessions.Columns, name)
	}

	cdrs, _ := store.FindTenantArchiveSet(store.TenantArchiveCdrs)
	assert.Empty(t, cdrs.Left, "a CDR is archived with every column that the export has")
	versions, _ := store.FindTenantArchiveSet(store.TenantArchiveTariffVersions)
	assert.Equal(t, []string{"created_by"}, keysOf(versions.Left))
}

func keysOf(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for key := range m {
		keys = append(keys, key)
	}
	return keys
}

// A row of a set is encoded with exactly the columns of the set, in their order.
func TestTenantArchiveSetEncodesItsColumnsOnly(t *testing.T) {
	versions, found := store.FindTenantArchiveSet(store.TenantArchiveTariffVersions)
	require.True(t, found)
	rows, err := versions.Rows()
	require.NoError(t, err)

	row, err := rows.EncodeRow(map[string]json.RawMessage{
		"tariff_id": json.RawMessage(`"0193b2c6-0000-7000-8000-000000000021"`), "version": json.RawMessage(`3`),
		"currency": json.RawMessage(`"EUR"`),
	})
	require.NoError(t, err)
	assert.Equal(t, `{"tariff_id":"0193b2c6-0000-7000-8000-000000000021","version":3,"currency":"EUR","type":null,`+
		`"tariff_alt_text":null,"tariff_alt_url":null,"min_price_excl_vat":null,"min_price_incl_vat":null,`+
		`"max_price_excl_vat":null,"max_price_incl_vat":null,"start_date_time":null,"end_date_time":null,`+
		`"elements":null,"energy_mix":null,"idle_detection":null,"created_at":null}`, string(row))

	// what the set leaves out cannot be in a row
	_, err = rows.EncodeRow(map[string]json.RawMessage{"version": json.RawMessage(`3`), "created_by": json.RawMessage(`"user:alice"`)})
	require.Error(t, err)
}

func TestCheckTenantArchiveSets(t *testing.T) {
	datasets := []store.TenantDatasetSpec{{
		Name: "things", Table: "things", Owner: store.TenantDataOwnerOrg,
		Columns: []store.TenantDataColumn{{Name: "id"}, {Name: "org_id"}, {Name: "payload", Filter: store.TenantDataFilterRedact, PathsFrom: "paths"},
			{Name: "paths"}, {Name: "uid", Mask: store.TenantDataMaskToken}},
		Omitted: map[string]string{"password": "a secret"},
		OrderBy: []string{"id"},
	}}
	sound := func() store.TenantArchiveSetSpec {
		return store.TenantArchiveSetSpec{
			Name: "things", Dataset: "things", Columns: []string{"id", "org_id", "uid"},
			Left:    map[string]string{"payload": "not needed", "paths": "not needed"},
			OrderBy: []string{"id"},
		}
	}
	require.NoError(t, store.CheckTenantArchiveSets([]store.TenantArchiveSetSpec{sound()}, datasets))

	for name, change := range map[string]func(*store.TenantArchiveSetSpec){
		"a name that is not an identifier":           func(a *store.TenantArchiveSetSpec) { a.Name = "../things" },
		"a dataset that does not exist":              func(a *store.TenantArchiveSetSpec) { a.Dataset = "others" },
		"no columns":                                 func(a *store.TenantArchiveSetSpec) { a.Columns = nil },
		"no order":                                   func(a *store.TenantArchiveSetSpec) { a.OrderBy = nil },
		"a column that the export omits":             func(a *store.TenantArchiveSetSpec) { a.Columns = append(a.Columns, "password") },
		"a column that the table does not have":      func(a *store.TenantArchiveSetSpec) { a.Columns = append(a.Columns, "nothing") },
		"a column twice":                             func(a *store.TenantArchiveSetSpec) { a.Columns = append(a.Columns, "id") },
		"a column that is archived and left out":     func(a *store.TenantArchiveSetSpec) { a.Left["uid"] = "both" },
		"a column that is neither":                   func(a *store.TenantArchiveSetSpec) { delete(a.Left, "paths") },
		"a column that is left out without a reason": func(a *store.TenantArchiveSetSpec) { a.Left["paths"] = "" },
		"a column left out that the export has not":  func(a *store.TenantArchiveSetSpec) { a.Left["password"] = "a secret" },
		"an order by a column that is not archived":  func(a *store.TenantArchiveSetSpec) { a.OrderBy = []string{"paths"} },
		"a filtered column without its paths": func(a *store.TenantArchiveSetSpec) {
			a.Columns = append(a.Columns, "payload")
			delete(a.Left, "payload")
		},
		"an order by a column that does not exist":    func(a *store.TenantArchiveSetSpec) { a.OrderBy = []string{"nothing"} },
		"a column whose name is not a plain column":   func(a *store.TenantArchiveSetSpec) { a.Columns = append(a.Columns, `id", "password`) },
		"a dataset name that is not the declared one": func(a *store.TenantArchiveSetSpec) { a.Dataset = "Things" },
	} {
		t.Run(name, func(t *testing.T) {
			set := sound()
			change(&set)
			require.Error(t, store.CheckTenantArchiveSets([]store.TenantArchiveSetSpec{set}, datasets))
			_, err := set.RowsOf(datasets)
			require.Error(t, err)
		})
	}

	t.Run("a set that is declared twice", func(t *testing.T) {
		require.Error(t, store.CheckTenantArchiveSets([]store.TenantArchiveSetSpec{sound(), sound()}, datasets))
	})

	t.Run("a column with a filter keeps it, and loses its mask", func(t *testing.T) {
		set := sound()
		set.Columns = []string{"id", "org_id", "payload", "paths", "uid"}
		set.Left = nil
		require.NoError(t, store.CheckTenantArchiveSets([]store.TenantArchiveSetSpec{set}, datasets))
		rows, err := set.RowsOf(datasets)
		require.NoError(t, err)
		assert.False(t, rows.HasMasks())
		assert.Equal(t, store.TenantDataFilterRedact, rows.Columns[2].Filter)
		row, err := rows.EncodeRow(map[string]json.RawMessage{
			"id": json.RawMessage(`1`), "payload": json.RawMessage(`{"key":"k","value":"hidden"}`), "paths": json.RawMessage(`["value"]`),
		})
		require.NoError(t, err)
		assert.Equal(t, `{"id":1,"org_id":null,"payload":{"key":"k","value":"***"},"paths":["value"],"uid":null}`, string(row))
	})
}
