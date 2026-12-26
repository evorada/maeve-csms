// SPDX-License-Identifier: Apache-2.0

package store_test

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thoughtworks/maeve-csms/manager/store"
)

func TestTenantDataJobKindsAndStatuses(t *testing.T) {
	assert.Equal(t, []store.TenantDataJobKind{store.TenantDataJobExport, store.TenantDataJobArchive, store.TenantDataJobPurge},
		store.TenantDataJobKinds())
	for _, kind := range store.TenantDataJobKinds() {
		assert.True(t, kind.Valid(), string(kind))
	}
	for _, kind := range []store.TenantDataJobKind{"", "Export", "delete", "export "} {
		assert.False(t, kind.Valid(), string(kind))
	}

	active := map[store.TenantDataJobStatus]bool{
		store.TenantDataJobQueued: true, store.TenantDataJobRunning: true,
		store.TenantDataJobSucceeded: false, store.TenantDataJobFailed: false,
	}
	for status, want := range active {
		assert.True(t, status.Valid(), string(status))
		assert.Equal(t, want, status.Active(), string(status))
	}
	for _, status := range []store.TenantDataJobStatus{"", "done", "Queued"} {
		assert.False(t, status.Valid(), string(status))
		assert.False(t, status.Active(), string(status))
	}
}

func TestTenantDataTimestamp(t *testing.T) {
	berlin := time.FixedZone("CET", 3600)
	got := store.TenantDataTimestamp(time.Date(2026, 12, 12, 10, 0, 0, 123456789, berlin))
	assert.Equal(t, time.Date(2026, 12, 12, 9, 0, 0, 123456000, time.UTC), got)
	assert.Equal(t, time.UTC, got.Location())
}

const tenantDataOrg = "0193b2c4-0000-7000-8000-0000000000a1"

func TestCheckTenantDataJob(t *testing.T) {
	valid := func() *store.TenantDataJob {
		return &store.TenantDataJob{OrgId: tenantDataOrg, Kind: store.TenantDataJobExport, RequestedBy: "svc:provisioner",
			Params: json.RawMessage(`{"unmasked":false}`)}
	}
	require.NoError(t, store.CheckTenantDataJob(valid()))
	withoutParams := valid()
	withoutParams.Params = nil
	require.NoError(t, store.CheckTenantDataJob(withoutParams))
	withId := valid()
	withId.Id = "0193b2c4-0000-7000-8000-00000000f001"
	require.NoError(t, store.CheckTenantDataJob(withId))

	assert.Error(t, store.CheckTenantDataJob(nil))
	for name, change := range map[string]func(job *store.TenantDataJob){
		"no org":                  func(job *store.TenantDataJob) { job.OrgId = "" },
		"an org that is no UUID":  func(job *store.TenantDataJob) { job.OrgId = "tenant-a" },
		"an id that is no UUID":   func(job *store.TenantDataJob) { job.Id = "job-1" },
		"no kind":                 func(job *store.TenantDataJob) { job.Kind = "" },
		"an unknown kind":         func(job *store.TenantDataJob) { job.Kind = "delete" },
		"nobody asked":            func(job *store.TenantDataJob) { job.RequestedBy = "" },
		"a long requester":        func(job *store.TenantDataJob) { job.RequestedBy = strings.Repeat("x", 256) },
		"a requester with a NUL":  func(job *store.TenantDataJob) { job.RequestedBy = "svc:\x00" },
		"a requester not in UTF8": func(job *store.TenantDataJob) { job.RequestedBy = "svc:\xff" },
		"parameters in a list":    func(job *store.TenantDataJob) { job.Params = json.RawMessage(`[]`) },
		"parameters that are null": func(job *store.TenantDataJob) {
			job.Params = json.RawMessage(`null`)
		},
		"parameters that are no JSON": func(job *store.TenantDataJob) { job.Params = json.RawMessage(`{`) },
		"large parameters": func(job *store.TenantDataJob) {
			job.Params = json.RawMessage(`{"x":"` + strings.Repeat("x", store.MaxTenantDataJobParamsBytes) + `"}`)
		},
	} {
		t.Run(name, func(t *testing.T) {
			job := valid()
			change(job)
			assert.ErrorContains(t, store.CheckTenantDataJob(job), "tenant data job: ")
		})
	}
}

func TestCheckTenantDataJobResult(t *testing.T) {
	now := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)
	reason := "the export file could not be written"
	fileId := "0193b2c4-0000-7000-8000-00000000f002"
	size := int64(12)
	succeeded := func() *store.TenantDataJob {
		sum := strings.Repeat("0f", 32)
		return &store.TenantDataJob{Status: store.TenantDataJobSucceeded, FileId: &fileId, SizeBytes: &size, Sha256: &sum,
			Counts: map[string]int64{"tokens": 2, "cdrs": 0}, CompletedAt: &now}
	}
	failed := func() *store.TenantDataJob {
		return &store.TenantDataJob{Status: store.TenantDataJobFailed, Error: &reason, CompletedAt: &now}
	}
	require.NoError(t, store.CheckTenantDataJobResult(succeeded()))
	require.NoError(t, store.CheckTenantDataJobResult(failed()))

	assert.Error(t, store.CheckTenantDataJobResult(nil))
	empty, long, notUUID, negative := "", strings.Repeat("x", store.MaxTenantDataJobErrorLength+1), "file-1", int64(-1)
	capitals := strings.Repeat("AB", 32)
	for name, job := range map[string]func() *store.TenantDataJob{
		"still running": func() *store.TenantDataJob { j := succeeded(); j.Status = store.TenantDataJobRunning; return j },
		"queued again":  func() *store.TenantDataJob { j := succeeded(); j.Status = store.TenantDataJobQueued; return j },
		"failed without an error": func() *store.TenantDataJob {
			j := failed()
			j.Error = nil
			return j
		},
		"failed with an empty error": func() *store.TenantDataJob { j := failed(); j.Error = &empty; return j },
		"a long error":               func() *store.TenantDataJob { j := failed(); j.Error = &long; return j },
		"a file id that is no UUID":  func() *store.TenantDataJob { j := succeeded(); j.FileId = &notUUID; return j },
		"a negative size":            func() *store.TenantDataJob { j := succeeded(); j.SizeBytes = &negative; return j },
		"a SHA-256 in capitals":      func() *store.TenantDataJob { j := succeeded(); j.Sha256 = &capitals; return j },
		"a short SHA-256":            func() *store.TenantDataJob { j := succeeded(); j.Sha256 = &notUUID; return j },
		"no time of the end":         func() *store.TenantDataJob { j := succeeded(); j.CompletedAt = nil; return j },
		"a negative count":           func() *store.TenantDataJob { j := succeeded(); j.Counts["tokens"] = -1; return j },
		"a count without a dataset":  func() *store.TenantDataJob { j := succeeded(); j.Counts[""] = 1; return j },
	} {
		t.Run(name, func(t *testing.T) {
			assert.ErrorContains(t, store.CheckTenantDataJobResult(job()), "tenant data job: ")
		})
	}
}

// The datasets as they are declared are sound, and every one of them can be found.
func TestTenantDatasetsAreSound(t *testing.T) {
	require.NoError(t, store.CheckTenantDatasets(store.TenantDatasets, store.TenantDataExcludedTables))
	require.NotEmpty(t, store.TenantDatasets)
	for i := range store.TenantDatasets {
		spec, found := store.FindTenantDataset(store.TenantDatasets[i].Name)
		require.True(t, found, string(store.TenantDatasets[i].Name))
		assert.Same(t, &store.TenantDatasets[i], spec)
	}
	_, found := store.FindTenantDataset("no_such_dataset")
	assert.False(t, found)

	// the tenant is the first file of an export: what the other rows belong to
	assert.Equal(t, store.TenantDataset("tenant"), store.TenantDatasets[0].Name)
}

// What must never leave the manager is in no dataset: the columns are omitted with a
// reason, or their table is excluded with one.
func TestTenantDatasetsLeaveTheSecretsOut(t *testing.T) {
	omitted := map[string][]string{
		"stations":            {"base64_sha256_password", "pending_base64_sha256_password"},
		"trust_anchors":       {"key_ref"},
		"ocpi_parties":        {"token"},
		"ocpi_registrations":  {"token"},
		"ocpi_connections":    {"inbound_token_hash", "outbound_token_key_id", "outbound_token_ciphertext"},
		"commands":            {"jti"},
		"files":               {"jti", "object_key"},
		"session_rule_events": {"dedupe_key"},
	}
	for name, columns := range omitted {
		spec, found := store.FindTenantDataset(store.TenantDataset(name))
		require.True(t, found, name)
		for _, column := range columns {
			assert.NotEmpty(t, spec.Omitted[column], "%s.%s is omitted with a reason", name, column)
			for _, exported := range spec.Columns {
				assert.NotEqual(t, column, exported.Name, "%s.%s is not exported", name, column)
			}
		}
	}
	for _, table := range []string{"file_credentials", "ocpp_message_log", "outbox_events", "tenant_data_jobs", "platform_issuing_cas", "ocpi_push_queue"} {
		assert.NotEmpty(t, store.TenantDataExcludedTables[table], table)
		for i := range store.TenantDatasets {
			assert.NotEqual(t, table, store.TenantDatasets[i].Table, table)
		}
	}

	// what an operator or a charge station put into the payloads of a command is filtered
	commands, _ := store.FindTenantDataset("commands")
	filters := map[string]store.TenantDataFilter{}
	for _, column := range commands.Columns {
		filters[column.Name] = column.Filter
	}
	assert.Equal(t, store.TenantDataFilterRedact, filters["payload"])
	assert.Equal(t, store.TenantDataFilterOcppSecrets, filters["result"])
	assert.Equal(t, store.TenantDataFilterOcppSecrets, filters["progress"])

	// the hash of the onboarding password of the org is known to be dropped from its config
	tenant, _ := store.FindTenantDataset("tenant")
	for _, column := range tenant.Columns {
		if column.Name == "config" {
			assert.Equal(t, store.TenantDataFilterMembers, column.Filter)
			assert.NotContains(t, column.Members, "onboarding_password_sha256")
			assert.NotEmpty(t, column.Dropped["onboarding_password_sha256"])
		}
	}
}

// The columns that can identify a token are marked, so that a masked export masks them.
func TestTenantDatasetsMarkTheIdentifiersOfTokens(t *testing.T) {
	masks := map[string]map[string]store.TenantDataMask{
		"tokens":       {"uid": store.TenantDataMaskToken, "contract_id": store.TenantDataMaskToken, "visual_number": store.TenantDataMaskToken, "group_id": store.TenantDataMaskToken},
		"transactions": {"token_uid": store.TenantDataMaskToken, "id_token_group": store.TenantDataMaskToken},
		"cdrs":         {"token_uid": store.TenantDataMaskToken, "contract_id": store.TenantDataMaskToken, "token": store.TenantDataMaskCdrToken},
		"reservations": {"id_tag": store.TenantDataMaskToken, "parent_id_tag": store.TenantDataMaskToken},
		"local_auth_list": {
			"id_tag": store.TenantDataMaskToken, "parent_id_tag": store.TenantDataMaskToken,
		},
		"session_rules":       {"scope_ref": store.TenantDataMaskToken},
		"session_rule_events": {"token_uid": store.TenantDataMaskToken},
		"commands":            {"payload": store.TenantDataMaskOcpp, "result": store.TenantDataMaskOcpp, "progress": store.TenantDataMaskOcpp},
		"ocpi_authorizations": {"token_uid": store.TenantDataMaskToken, "token": store.TenantDataMaskCdrToken},
		"ocpi_tokens": {"uid": store.TenantDataMaskToken, "contract_id": store.TenantDataMaskToken,
			"visual_number": store.TenantDataMaskToken, "group_id": store.TenantDataMaskToken},
		"ocpi_sessions": {"data": store.TenantDataMaskOcpiObject},
		"ocpi_cdrs":     {"data": store.TenantDataMaskOcpiObject},
	}
	for i := range store.TenantDatasets {
		spec := &store.TenantDatasets[i]
		want := masks[string(spec.Name)]
		got := map[string]store.TenantDataMask{}
		for _, column := range spec.Columns {
			if column.Mask != "" {
				got[column.Name] = column.Mask
			}
		}
		if want == nil {
			want = map[string]store.TenantDataMask{}
		}
		assert.Equal(t, want, got, string(spec.Name))
		assert.Equal(t, len(want) > 0, spec.HasMasks(), string(spec.Name))
	}

	// the reference of a rule is a token only when the rule is for a token
	rules, _ := store.FindTenantDataset("session_rules")
	for _, column := range rules.Columns {
		if column.Name == "scope_ref" {
			require.NotNil(t, column.MaskWhen)
			assert.Equal(t, store.TenantDataCondition{Column: "scope", Equals: "token"}, *column.MaskWhen)
		}
	}
}

func TestCheckTenantDatasetsRefuses(t *testing.T) {
	valid := func() []store.TenantDatasetSpec {
		return []store.TenantDatasetSpec{{
			Name: "things", Table: "things", Owner: store.TenantDataOwnerOrg,
			Columns: []store.TenantDataColumn{{Name: "id"}, {Name: "org_id"}, {Name: "kind"}, {Name: "paths"},
				{Name: "uid", Mask: store.TenantDataMaskToken, MaskWhen: &store.TenantDataCondition{Column: "kind", Equals: "token"}},
				{Name: "config", Filter: store.TenantDataFilterMembers, Members: []string{"version"}, Dropped: map[string]string{"secret": "a secret"}},
				{Name: "payload", Filter: store.TenantDataFilterRedact, PathsFrom: "paths"}},
			Omitted: map[string]string{"hash": "a hash"},
			OrderBy: []string{"id"},
		}}
	}
	excluded := map[string]string{"queue": "working state"}
	require.NoError(t, store.CheckTenantDatasets(valid(), excluded))

	second := func(change func(d *store.TenantDatasetSpec)) func(ds []store.TenantDatasetSpec) []store.TenantDatasetSpec {
		return func(ds []store.TenantDatasetSpec) []store.TenantDatasetSpec {
			other := valid()[0]
			other.Name, other.Table = "others", "others"
			change(&other)
			return append(ds, other)
		}
	}
	for name, tc := range map[string]struct {
		change   func(ds []store.TenantDatasetSpec) []store.TenantDatasetSpec
		excluded map[string]string
		want     string
	}{
		"a name that is no identifier": {change: func(ds []store.TenantDatasetSpec) []store.TenantDatasetSpec {
			ds[0].Name = "things;drop"
			return ds
		}, want: "the name is not an identifier"},
		"a name with a path": {change: func(ds []store.TenantDatasetSpec) []store.TenantDatasetSpec {
			ds[0].Name = "../things"
			return ds
		}, want: "the name is not an identifier"},
		"a table that is no identifier": {change: func(ds []store.TenantDatasetSpec) []store.TenantDatasetSpec {
			ds[0].Table = `things" t; --`
			return ds
		}, want: "is not an identifier"},
		"a dataset twice":          {change: second(func(d *store.TenantDatasetSpec) { d.Name = "things" }), want: "declared twice"},
		"a table in two datasets":  {change: second(func(d *store.TenantDatasetSpec) { d.Table = "things" }), want: "in two datasets"},
		"a table that is excluded": {change: func(ds []store.TenantDatasetSpec) []store.TenantDatasetSpec { return ds }, excluded: map[string]string{"things": "no"}, want: "is excluded too"},
		"no columns": {change: func(ds []store.TenantDatasetSpec) []store.TenantDatasetSpec {
			ds[0].Columns = nil
			return ds
		}, want: "no columns or no order"},
		"no order": {change: func(ds []store.TenantDatasetSpec) []store.TenantDatasetSpec {
			ds[0].OrderBy = nil
			return ds
		}, want: "no columns or no order"},
		"an unknown owner": {change: func(ds []store.TenantDatasetSpec) []store.TenantDatasetSpec {
			ds[0].Owner = "everybody"
			return ds
		}, want: "unknown owner"},
		"a column that is no identifier": {change: func(ds []store.TenantDatasetSpec) []store.TenantDatasetSpec {
			ds[0].Columns[0].Name = `id", t."hash`
			return ds
		}, want: "is not an identifier"},
		"a column twice": {change: func(ds []store.TenantDatasetSpec) []store.TenantDatasetSpec {
			ds[0].Columns[1].Name = "id"
			return ds
		}, want: "declared twice"},
		"a column that is exported and omitted": {change: func(ds []store.TenantDatasetSpec) []store.TenantDatasetSpec {
			ds[0].Omitted["id"] = "no"
			return ds
		}, want: "exported and omitted"},
		"an unknown mask": {change: func(ds []store.TenantDatasetSpec) []store.TenantDatasetSpec {
			ds[0].Columns[0].Mask = "stars"
			return ds
		}, want: "unknown mask"},
		"an unknown filter": {change: func(ds []store.TenantDatasetSpec) []store.TenantDatasetSpec {
			ds[0].Columns[0].Filter = "some"
			return ds
		}, want: "unknown filter"},
		"a filter that keeps nothing": {change: func(ds []store.TenantDatasetSpec) []store.TenantDatasetSpec {
			ds[0].Columns[5].Members = nil
			return ds
		}, want: "keeps no members"},
		"a member that is kept and dropped": {change: func(ds []store.TenantDatasetSpec) []store.TenantDatasetSpec {
			ds[0].Columns[5].Members = []string{"version", "secret"}
			return ds
		}, want: "kept and dropped"},
		"a condition on a column that is not exported": {change: func(ds []store.TenantDatasetSpec) []store.TenantDatasetSpec {
			ds[0].Columns[4].MaskWhen.Column = "hash"
			return ds
		}, want: "names no exported column"},
		"a condition without a mask": {change: func(ds []store.TenantDatasetSpec) []store.TenantDatasetSpec {
			ds[0].Columns[4].Mask = ""
			return ds
		}, want: "names no exported column"},
		"a redaction without its paths": {change: func(ds []store.TenantDatasetSpec) []store.TenantDatasetSpec {
			ds[0].Columns[6].PathsFrom = ""
			return ds
		}, want: "names no column with its paths"},
		"a redaction with paths that are not exported": {change: func(ds []store.TenantDatasetSpec) []store.TenantDatasetSpec {
			ds[0].Columns[6].PathsFrom = "hash"
			return ds
		}, want: "name no exported column"},
		"paths without a redaction": {change: func(ds []store.TenantDatasetSpec) []store.TenantDatasetSpec {
			ds[0].Columns[0].PathsFrom = "paths"
			return ds
		}, want: "name no exported column"},
		"an omitted column without a reason": {change: func(ds []store.TenantDatasetSpec) []store.TenantDatasetSpec {
			ds[0].Omitted["hash"] = ""
			return ds
		}, want: "needs a name and a reason"},
		"an order by a column that is not declared": {change: func(ds []store.TenantDatasetSpec) []store.TenantDatasetSpec {
			ds[0].OrderBy = []string{"created_at"}
			return ds
		}, want: "is not declared"},
		"an excluded table without a reason": {change: func(ds []store.TenantDatasetSpec) []store.TenantDatasetSpec { return ds },
			excluded: map[string]string{"queue": ""}, want: "needs a name and a reason"},
	} {
		t.Run(name, func(t *testing.T) {
			exclusions := excluded
			if tc.excluded != nil {
				exclusions = tc.excluded
			}
			assert.ErrorContains(t, store.CheckTenantDatasets(tc.change(valid()), exclusions), tc.want)
		})
	}
}

func rowOf(t *testing.T, pairs ...string) map[string]json.RawMessage {
	t.Helper()
	require.Zero(t, len(pairs)%2)
	row := map[string]json.RawMessage{}
	for i := 0; i < len(pairs); i += 2 {
		row[pairs[i]] = json.RawMessage(pairs[i+1])
	}
	return row
}

func TestEncodeRow(t *testing.T) {
	spec := &store.TenantDatasetSpec{Name: "things", Table: "things", Owner: store.TenantDataOwnerOrg,
		Columns: []store.TenantDataColumn{{Name: "id"}, {Name: "name"}, {Name: "data"}}, OrderBy: []string{"id"}}

	t.Run("the columns of the dataset in their order, on one line", func(t *testing.T) {
		row, err := spec.EncodeRow(rowOf(t, "data", "{\n  \"b\": [1, 2],\n  \"a\": 1.50\n}", "name", `"A <thing>"`, "id", "7"))
		require.NoError(t, err)
		assert.Equal(t, `{"id":7,"name":"A <thing>","data":{"b":[1,2],"a":1.50}}`, string(row))
	})

	t.Run("a column without a value is null", func(t *testing.T) {
		row, err := spec.EncodeRow(rowOf(t, "id", "7", "name", " null "))
		require.NoError(t, err)
		assert.Equal(t, `{"id":7,"name":null,"data":null}`, string(row))

		row, err = spec.EncodeRow(nil)
		require.NoError(t, err)
		assert.Equal(t, `{"id":null,"name":null,"data":null}`, string(row))
	})

	t.Run("a value that the dataset does not name does not leave the store", func(t *testing.T) {
		_, err := spec.EncodeRow(rowOf(t, "id", "7", "password_hash", `"x"`))
		assert.ErrorContains(t, err, "columns that the dataset does not export")
		_, err = spec.EncodeRow(rowOf(t, "id", "7", "name", `"n"`, "data", "1", "password_hash", `"x"`))
		assert.ErrorContains(t, err, "columns that the dataset does not export")
	})

	t.Run("a value that is no JSON is refused", func(t *testing.T) {
		_, err := spec.EncodeRow(rowOf(t, "id", "{"))
		assert.ErrorContains(t, err, "the column id is not JSON")
	})
}

func TestEncodeRowKeepsOnlyTheNamedMembers(t *testing.T) {
	tenant, found := store.FindTenantDataset("tenant")
	require.True(t, found)

	row, err := tenant.EncodeRow(rowOf(t, "org_id", `"`+tenantDataOrg+`"`,
		"config", `{"version":4,"heartbeat_interval_s":300,"onboarding_password_sha256":"SECRETHASH","a_new_setting":"SECRETTOO","onboarding_mode":"pending_approval"}`))
	require.NoError(t, err)
	assert.NotContains(t, string(row), "SECRETHASH")
	assert.NotContains(t, string(row), "SECRETTOO", "a member that the dataset does not know is not exported")

	var decoded struct {
		Config map[string]any `json:"config"`
	}
	require.NoError(t, json.Unmarshal(row, &decoded))
	assert.Equal(t, map[string]any{"version": float64(4), "heartbeat_interval_s": float64(300), "onboarding_mode": "pending_approval"}, decoded.Config)

	t.Run("no config", func(t *testing.T) {
		row, err := tenant.EncodeRow(rowOf(t, "org_id", `"`+tenantDataOrg+`"`, "config", "null"))
		require.NoError(t, err)
		assert.Contains(t, string(row), `"config":null`)
	})

	t.Run("a config that is not an object is not exported", func(t *testing.T) {
		_, err := tenant.EncodeRow(rowOf(t, "config", `"SECRETHASH"`))
		assert.ErrorContains(t, err, "the column config is not a JSON object")
	})
}

func TestEncodeRowReplacesTheSecretSettings(t *testing.T) {
	settings, found := store.FindTenantDataset("station_settings")
	require.True(t, found)

	row, err := settings.EncodeRow(rowOf(t, "charge_station_id", `"CP001"`, "settings", `{
		"AuthorizationKey": {"value": "SECRET1", "status": "Pending"},
		"SecurityCtrlr/BasicAuthPassword": {"Value": "SECRET2", "status": "Accepted", "send_after": "2026-12-12T10:00:00Z"},
		"WifiPassphrase": "SECRET3",
		"HeartbeatInterval": {"value": "300", "status": "Accepted"}
	}`))
	require.NoError(t, err)
	for _, secret := range []string{"SECRET1", "SECRET2", "SECRET3"} {
		assert.NotContains(t, string(row), secret)
	}

	var decoded struct {
		Settings map[string]map[string]string `json:"settings"`
	}
	require.NoError(t, json.Unmarshal(row, &decoded))
	assert.Equal(t, map[string]map[string]string{
		"AuthorizationKey":                {"value": store.TenantDataRedactedValue, "status": "Pending"},
		"SecurityCtrlr/BasicAuthPassword": {"Value": store.TenantDataRedactedValue, "status": "Accepted", "send_after": "2026-12-12T10:00:00Z"},
		"HeartbeatInterval":               {"value": "300", "status": "Accepted"},
	}, decoded.Settings, "a secret in a form that is not known is left out")

	t.Run("settings that are not an object are not exported", func(t *testing.T) {
		_, err := settings.EncodeRow(rowOf(t, "settings", `["SECRET1"]`))
		assert.ErrorContains(t, err, "the column settings is not a JSON object")
	})
}

func TestSecretSettingName(t *testing.T) {
	for _, name := range []string{"AuthorizationKey", "authorizationkey", "BasicAuthPassword", "SecurityCtrlr/BasicAuthPassword",
		"WifiPassphrase", "ApiSecret", "PrivateKey", "WpaPsk", "FTP_PASSWORD"} {
		assert.True(t, store.SecretSettingName(name), name)
	}
	for _, name := range []string{"", "HeartbeatInterval", "MeterValueSampleInterval", "AuthorizeRemoteTxRequests", "LocalAuthListEnabled"} {
		assert.False(t, store.SecretSettingName(name), name)
	}
}

// The payload of a command holds its secrets until the command is sent: they are replaced
// at the paths that the command names, whatever the state of the command.
func TestEncodeRowRedactsThePayloadOfACommand(t *testing.T) {
	commands, found := store.FindTenantDataset("commands")
	require.True(t, found)

	payload := func(t *testing.T, payload, paths string) string {
		t.Helper()
		row, err := commands.EncodeRow(rowOf(t, "id", `"c1"`, "payload", payload, "redact_paths", paths))
		require.NoError(t, err)
		var decoded struct {
			Payload json.RawMessage `json:"payload"`
		}
		require.NoError(t, json.Unmarshal(row, &decoded))
		return string(decoded.Payload)
	}

	assert.JSONEq(t, `{"key":"AuthorizationKey","value":"***"}`,
		payload(t, `{"key":"AuthorizationKey","value":"SECRET1"}`, `["value"]`))
	assert.JSONEq(t, `{"setVariableData":[{"attributeValue":"***","variable":{"name":"BasicAuthPassword"}},{"attributeValue":"kept"}]}`,
		payload(t, `{"setVariableData":[{"attributeValue":"SECRET2","variable":{"name":"BasicAuthPassword"}},{"attributeValue":"kept"}]}`,
			`["setVariableData.0.attributeValue"]`))
	assert.JSONEq(t, `{"list":["a","***"],"n":12345678901234567890}`,
		payload(t, `{"list":["a","SECRET3"],"n":12345678901234567890}`, `["list.1","list.7","list.x","no.such.path","n.deeper"]`),
		"a path that the payload does not have is left out, and a number stays what it was")
	assert.JSONEq(t, `"***"`, payload(t, `{"value":"SECRET4"`, `["value"]`), "what cannot be read is replaced as a whole")

	// no paths: the payload is what it was
	assert.Equal(t, `{"connectorId":1,"idTag":"04A1B2C3"}`, payload(t, `{"connectorId":1,"idTag":"04A1B2C3"}`, `[]`))
	assert.Equal(t, `{"connectorId":1}`, payload(t, `{"connectorId":1}`, `null`))

	t.Run("paths that cannot be read export nothing", func(t *testing.T) {
		_, err := commands.EncodeRow(rowOf(t, "payload", `{"value":"SECRET1"}`, "redact_paths", `"value"`))
		assert.ErrorContains(t, err, "the column redact_paths is not a list of paths")
	})
}

// A command that an operator made names no paths to its secrets. What an OCPP payload is
// known to carry is replaced all the same, in what was sent and in what came back: the
// location of a file transfer, and the value of a setting that is a secret.
func TestEncodeRowReplacesTheSecretsOfOcppPayloads(t *testing.T) {
	commands, found := store.FindTenantDataset("commands")
	require.True(t, found)

	exported := func(t *testing.T, column, value string) string {
		t.Helper()
		row, err := commands.EncodeRow(rowOf(t, "id", `"c1"`, column, value))
		require.NoError(t, err)
		var decoded map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(row, &decoded))
		return string(decoded[column])
	}

	for name, c := range map[string]struct{ payload, want string }{
		"UpdateFirmware": {
			`{"location":"ftp://user:SECRET@files.example.com/fw.bin","retrieveDate":"2026-03-01T10:00:00Z","retries":3}`,
			`{"location":"***","retrieveDate":"2026-03-01T10:00:00Z","retries":3}`},
		"GetDiagnostics": {
			`{"location":"https://files.example.com/u/SECRETTOKEN"}`,
			`{"location":"***"}`},
		"GetLog": {
			`{"logType":"DiagnosticsLog","requestId":7,"log":{"remoteLocation":"sftp://user:SECRET@files.example.com/logs"}}`,
			`{"logType":"DiagnosticsLog","requestId":7,"log":{"remoteLocation":"***"}}`},
		"SignedUpdateFirmware": {
			`{"requestId":1,"firmware":{"location":"https://s3.example.com/fw.bin?X-Amz-Signature=SECRET","signature":"abc"}}`,
			`{"requestId":1,"firmware":{"location":"***","signature":"abc"}}`},
		"ChangeConfiguration of a secret": {
			`{"key":"AuthorizationKey","value":"SECRET"}`,
			`{"key":"AuthorizationKey","value":"***"}`},
		"SetVariables": {
			`{"setVariableData":[{"attributeValue":"SECRET","component":{"name":"SecurityCtrlr"},"variable":{"name":"BasicAuthPassword"}},{"attributeValue":"300","component":{"name":"OCPPCommCtrlr"},"variable":{"name":"HeartbeatInterval"}}]}`,
			`{"setVariableData":[{"attributeValue":"***","component":{"name":"SecurityCtrlr"},"variable":{"name":"BasicAuthPassword"}},{"attributeValue":"300","component":{"name":"OCPPCommCtrlr"},"variable":{"name":"HeartbeatInterval"}}]}`},
	} {
		got := exported(t, "payload", c.payload)
		assert.JSONEq(t, c.want, got, name)
		assert.NotContains(t, got, "SECRET", name)
	}

	// what is no secret stays as it was, byte for byte
	for _, payload := range []string{
		`{"key":"HeartbeatInterval","value":"300"}`,
		`{"connectorId":1,"idTag":"04A1B2C3"}`,
		`{"location":7,"key":12,"variable":"x","value":"kept"}`,
		`{"key":"AuthorizationKey"}`,
		`[1,"location"]`,
	} {
		assert.Equal(t, payload, exported(t, "payload", payload))
	}

	t.Run("in what the charge station answered", func(t *testing.T) {
		result := `{"configurationKey":[{"key":"AuthorizationKey","readonly":false,"value":"SECRET"},{"key":"HeartbeatInterval","readonly":false,"value":"300"}],"unknownKey":["Password"]}`
		want := `{"configurationKey":[{"key":"AuthorizationKey","readonly":false,"value":"***"},{"key":"HeartbeatInterval","readonly":false,"value":"300"}],"unknownKey":["Password"]}`
		for _, column := range []string{"result", "progress"} {
			got := exported(t, column, result)
			assert.JSONEq(t, want, got, column)
			assert.NotContains(t, got, "SECRET", column)
			assert.Equal(t, `{"status":"Accepted"}`, exported(t, column, `{"status":"Accepted"}`), column)
			assert.JSONEq(t, `"***"`, exported(t, column, `{"status":`), "what cannot be read is replaced as a whole")
		}
	})

	t.Run("a second pass changes nothing", func(t *testing.T) {
		once := exported(t, "payload", `{"location":"ftp://user:SECRET@files.example.com/fw.bin","key":"Password","value":"SECRET"}`)
		assert.Equal(t, once, exported(t, "payload", once))
	})
}
