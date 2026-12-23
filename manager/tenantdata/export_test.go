// SPDX-License-Identifier: Apache-2.0

package tenantdata_test

import (
	"bytes"
	"encoding/json"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thoughtworks/maeve-csms/manager/commands"
	"github.com/thoughtworks/maeve-csms/manager/files"
	"github.com/thoughtworks/maeve-csms/manager/privacy"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/tenancy"
	"github.com/thoughtworks/maeve-csms/manager/tenantdata"
)

func dataset(t testing.TB, name store.TenantDataset) *store.TenantDatasetSpec {
	t.Helper()
	spec, found := store.FindTenantDataset(name)
	require.True(t, found, string(name))
	return spec
}

// maskRow masks the row of the dataset and returns its values.
func maskRow(t testing.TB, name store.TenantDataset, row string) map[string]json.RawMessage {
	t.Helper()
	masked, err := tenantdata.MaskRow(dataset(t, name), json.RawMessage(row))
	require.NoError(t, err)
	var values map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(masked, &values))
	return values
}

func TestMaskRow(t *testing.T) {
	t.Run("all but the last 4 characters of the identifier of a token are replaced", func(t *testing.T) {
		row := maskRow(t, "tokens", `{"uid":"04A1B2C3D4E5F6","contract_id":"GBTWK012345678V","visual_number":"1234 5678","group_id":"G1","issuer":"Issuer","valid":true}`)
		assert.JSONEq(t, `"**********E5F6"`, string(row["uid"]))
		assert.JSONEq(t, `"***********678V"`, string(row["contract_id"]))
		assert.JSONEq(t, `"*****5678"`, string(row["visual_number"]))
		assert.JSONEq(t, `"****"`, string(row["group_id"]), "an identifier of 4 characters or less shows nothing")
		assert.JSONEq(t, `"Issuer"`, string(row["issuer"]))
		assert.JSONEq(t, `true`, string(row["valid"]))
		assert.Equal(t, privacy.MaskTokenValue("04A1B2C3D4E5F6"), "**********E5F6", "the mask of the message log")
	})

	t.Run("the row keeps the columns of the dataset in their order", func(t *testing.T) {
		spec := dataset(t, "reservations")
		masked, err := tenantdata.MaskRow(spec, json.RawMessage(`{"id_tag":"04A1B2C3D4E5F6","parent_id_tag":null}`))
		require.NoError(t, err)

		decoder := json.NewDecoder(bytes.NewReader(masked))
		_, err = decoder.Token()
		require.NoError(t, err)
		var names []string
		for decoder.More() {
			name, err := decoder.Token()
			require.NoError(t, err)
			names = append(names, name.(string))
			var value json.RawMessage
			require.NoError(t, decoder.Decode(&value))
		}
		want := make([]string, len(spec.Columns))
		for i, c := range spec.Columns {
			want[i] = c.Name
		}
		assert.Equal(t, want, names)
		assert.NotContains(t, string(masked), "\n", "one row is one line")
	})

	t.Run("a value that is no identifier is left or hidden as a whole", func(t *testing.T) {
		row := maskRow(t, "reservations", `{"id_tag":null,"parent_id_tag":12345678}`)
		assert.JSONEq(t, `null`, string(row["id_tag"]))
		assert.JSONEq(t, `"****"`, string(row["parent_id_tag"]), "what is not a string shows nothing")

		row = maskRow(t, "transactions", `{"id":"tx-1"}`)
		assert.JSONEq(t, `null`, string(row["token_uid"]), "a column that the row does not have")
	})

	t.Run("the token of a CDR", func(t *testing.T) {
		row := maskRow(t, "cdrs", `{"token_uid":"04A1B2C3D4E5F6","contract_id":"GBTWK012345678V",
			"token":{"uid":"04A1B2C3D4E5F6","type":"RFID","contract_id":"GBTWK012345678V","country_code":"GB","party_id":"TWK"}}`)
		assert.JSONEq(t, `"**********E5F6"`, string(row["token_uid"]))
		assert.JSONEq(t, `"***********678V"`, string(row["contract_id"]))
		assert.JSONEq(t, `{"uid":"**********E5F6","type":"RFID","contract_id":"***********678V","country_code":"GB","party_id":"TWK"}`, string(row["token"]))

		row = maskRow(t, "cdrs", `{"token":"04A1B2C3D4E5F6"}`)
		assert.JSONEq(t, `"****"`, string(row["token"]), "a token in a form that is not known shows nothing")
		row = maskRow(t, "cdrs", `{"token":{"uid":7,"type":"RFID"}}`)
		assert.JSONEq(t, `{"uid":"****","type":"RFID"}`, string(row["token"]))
		row = maskRow(t, "cdrs", `{"token":null}`)
		assert.JSONEq(t, `null`, string(row["token"]))
	})

	t.Run("the members that OCPP has for a token, at any depth of a payload", func(t *testing.T) {
		row := maskRow(t, "commands", `{
			"payload":{"connectorId":1,"idTag":"04A1B2C3D4E5F6","chargingProfile":{"stackLevel":0}},
			"result":{"status":"Accepted","idTokenInfo":{"groupIdToken":{"idToken":"GROUP0001","type":"Central"}}},
			"progress":{"transactionInfo":{"idToken":{"idToken":"04A1B2C3D4E5F6","type":"ISO14443"}}},
			"action":"RemoteStartTransaction"}`)
		assert.JSONEq(t, `{"connectorId":1,"idTag":"**********E5F6","chargingProfile":{"stackLevel":0}}`, string(row["payload"]))
		assert.NotContains(t, string(row["result"]), "GROUP0001")
		assert.Contains(t, string(row["result"]), `"Accepted"`)
		assert.NotContains(t, string(row["progress"]), "04A1B2C3D4E5F6")
		assert.JSONEq(t, `"RemoteStartTransaction"`, string(row["action"]))
	})

	t.Run("the data that a station reported on a customer", func(t *testing.T) {
		row := maskRow(t, "commands", `{
			"payload":{"requestId":55,"report":true,"clear":false,"idToken":{"idToken":"04A1B2C3D4E5F6","type":"ISO14443"}},
			"progress":{"state":"complete","notifications":[{"action":"NotifyCustomerInformation","at":"2026-02-16T18:20:00Z",
				"payload":{"data":"Jane Doe, card 04A1B2C3D4E5F6","seqNo":0,"generatedAt":"2026-02-16T18:20:00Z","requestId":55}}]},
			"action":"CustomerInformation"}`)
		assert.NotContains(t, string(row["payload"]), "04A1B2C3D4E5F6")
		assert.JSONEq(t, `{"state":"complete","notifications":[{"action":"NotifyCustomerInformation","at":"2026-02-16T18:20:00Z",`+
			`"payload":{"data":"[masked]","seqNo":0,"generatedAt":"2026-02-16T18:20:00Z","requestId":55}}]}`, string(row["progress"]))
	})

	t.Run("the token of an OCPI authorization, session and CDR", func(t *testing.T) {
		row := maskRow(t, "ocpi_authorizations", `{"token_uid":"04A1B2C3D4E5F6",
			"token":{"uid":"04A1B2C3D4E5F6","type":"RFID","contract_id":"NLEMSC12345678","visual_number":"1234 5678","group_id":"GROUP0001","issuer":"An eMSP"}}`)
		assert.JSONEq(t, `"**********E5F6"`, string(row["token_uid"]))
		assert.JSONEq(t, `{"uid":"**********E5F6","type":"RFID","contract_id":"**********5678","visual_number":"*****5678",`+
			`"group_id":"*****0001","issuer":"An eMSP"}`, string(row["token"]))

		for _, name := range []store.TenantDataset{"ocpi_sessions", "ocpi_cdrs"} {
			row = maskRow(t, name, `{"data":{"id":"S1","kwh":1.5,"cdr_token":{"uid":"04A1B2C3D4E5F6","type":"RFID","contract_id":"NLEMSC12345678"}}}`)
			assert.JSONEq(t, `{"id":"S1","kwh":1.5,"cdr_token":{"uid":"**********E5F6","type":"RFID","contract_id":"**********5678"}}`,
				string(row["data"]), string(name))
			row = maskRow(t, name, `{"data":{"id":"S1"}}`)
			assert.JSONEq(t, `{"id":"S1"}`, string(row["data"]), string(name))
			row = maskRow(t, name, `{"data":"04A1B2C3D4E5F6"}`)
			assert.JSONEq(t, `"****"`, string(row["data"]), "what is not an object is masked whole")
		}
	})

	t.Run("a column that is an identifier in some rows only", func(t *testing.T) {
		row := maskRow(t, "session_rules", `{"scope":"token","scope_ref":"04A1B2C3D4E5F6"}`)
		assert.JSONEq(t, `"**********E5F6"`, string(row["scope_ref"]))

		for _, scope := range []store.SessionRuleScope{store.SessionRuleScopeOrg, store.SessionRuleScopeLocation, store.SessionRuleScopeTokenGroup} {
			row = maskRow(t, "session_rules", `{"scope":"`+string(scope)+`","scope_ref":"0193b2c4-0000-7000-8000-00000000cafe"}`)
			assert.JSONEq(t, `"0193b2c4-0000-7000-8000-00000000cafe"`, string(row["scope_ref"]), string(scope))
		}

		// when it cannot be told what the row is for, the value is masked
		row = maskRow(t, "session_rules", `{"scope":7,"scope_ref":"04A1B2C3D4E5F6"}`)
		assert.JSONEq(t, `"**********E5F6"`, string(row["scope_ref"]))
		row = maskRow(t, "session_rules", `{"scope_ref":"04A1B2C3D4E5F6"}`)
		assert.JSONEq(t, `"**********E5F6"`, string(row["scope_ref"]))
	})

	t.Run("a row that is not a row of the dataset is refused", func(t *testing.T) {
		for _, row := range []string{``, `null`, `[]`, `"uid"`, `{"uid":`} {
			_, err := tenantdata.MaskRow(dataset(t, "tokens"), json.RawMessage(row))
			require.ErrorContains(t, err, "dataset tokens: a row is not a JSON object", row)
		}
		_, err := tenantdata.MaskRow(dataset(t, "tokens"), json.RawMessage(`{"uid":"04A1B2C3D4E5F6","password":"x"}`))
		require.ErrorContains(t, err, "columns that the dataset does not export")
	})

	t.Run("a mask that is not known is an error and not a clear value", func(t *testing.T) {
		spec := &store.TenantDatasetSpec{Name: "tokens", Columns: []store.TenantDataColumn{{Name: "uid", Mask: "rot13"}}}
		_, err := tenantdata.MaskRow(spec, json.RawMessage(`{"uid":"04A1B2C3D4E5F6"}`))
		require.ErrorContains(t, err, `dataset tokens: the column uid: unknown mask "rot13"`)
	})
}

// Every column of the registry that holds the identifier of a token has a mask that MaskRow
// knows.
func TestMaskRowKnowsEveryMaskOfTheRegistry(t *testing.T) {
	masked := 0
	for i := range store.TenantDatasets {
		spec := &store.TenantDatasets[i]
		row := map[string]json.RawMessage{}
		for _, c := range spec.Columns {
			switch c.Mask {
			case "":
				continue
			case store.TenantDataMaskOcpp:
				row[c.Name] = json.RawMessage(`{"idTag":"04A1B2C3D4E5F6"}`)
			case store.TenantDataMaskCdrToken:
				row[c.Name] = json.RawMessage(`{"uid":"04A1B2C3D4E5F6","contract_id":"04A1B2C3D4E5F6"}`)
			case store.TenantDataMaskOcpiObject:
				row[c.Name] = json.RawMessage(`{"cdr_token":{"uid":"04A1B2C3D4E5F6","contract_id":"04A1B2C3D4E5F6"}}`)
			default:
				row[c.Name] = json.RawMessage(`"04A1B2C3D4E5F6"`)
			}
			masked++
		}
		if len(row) == 0 {
			assert.False(t, spec.HasMasks(), string(spec.Name))
			continue
		}
		assert.True(t, spec.HasMasks(), string(spec.Name))
		encoded, err := json.Marshal(row)
		require.NoError(t, err)
		out, err := tenantdata.MaskRow(spec, encoded)
		require.NoError(t, err, string(spec.Name))
		assert.NotContains(t, string(out), "04A1B2C3D4", string(spec.Name))
	}
	assert.NotZero(t, masked)
}

// The config of a tenant is exported by a list of the settings that may leave the manager.
// A setting that is added to the config is in that list or in the list of what is dropped,
// with the reason: a new secret is not exported because nobody thought of it.
func TestEverySettingOfTheTenantConfigIsExportedOrDroppedOnPurpose(t *testing.T) {
	var schema struct {
		Properties map[string]json.RawMessage `json:"properties"`
	}
	require.NoError(t, json.Unmarshal(tenancy.ConfigSchema(), &schema))
	require.NotEmpty(t, schema.Properties)

	var config *store.TenantDataColumn
	spec := dataset(t, "tenant")
	for i := range spec.Columns {
		if spec.Columns[i].Name == "config" {
			config = &spec.Columns[i]
		}
	}
	require.NotNil(t, config)
	require.Equal(t, store.TenantDataFilterMembers, config.Filter)

	for setting := range schema.Properties {
		_, dropped := config.Dropped[setting]
		kept := slices.Contains(config.Members, setting)
		assert.True(t, kept != dropped, "the setting %s of the tenant config must be either in Members or in Dropped of the column config", setting)
	}
	for _, setting := range config.Members {
		assert.Contains(t, schema.Properties, setting, "the column config keeps a setting that the config does not have")
	}
	for setting, reason := range config.Dropped {
		assert.Contains(t, schema.Properties, setting, "the column config drops a setting that the config does not have")
		assert.NotEmpty(t, reason, setting)
	}
	assert.Contains(t, config.Dropped, "onboarding_password_sha256")
}

// The store takes the secrets out of the payload of a command at the paths that the
// command names, as the commands themselves do when a command has been sent
// (commands.RedactPayload). The store cannot use that function, so this test holds the two
// together. An export replaces more than that: the secrets that a payload is known to
// carry without a path to them, which the tests of the store cover. The payloads here have
// none of those outside their paths.
func TestTheExportRedactsAPayloadAsTheCommandsDo(t *testing.T) {
	assert.Equal(t, commands.RedactedValue, store.TenantDataRedactedValue)

	spec := dataset(t, "commands")
	for name, tc := range map[string]struct {
		payload string
		paths   []string
	}{
		"a member":               {`{"key":"AuthorizationKey","value":"secret"}`, []string{"value"}},
		"a member of an element": {`{"setVariableData":[{"attributeValue":"secret","variable":{"name":"BasicAuthPassword"}},{"attributeValue":"30"}]}`, []string{"setVariableData.0.attributeValue"}},
		"two paths":              {`{"a":{"b":"secret","c":1},"d":["x","secret"]}`, []string{"a.b", "d.1"}},
		"a whole object":         {`{"a":{"b":"secret"},"e":1.50}`, []string{"a"}},
		"a path that is not there": {`{"key":"HeartbeatInterval","value":"300"}`,
			[]string{"password", "value.0", "setVariableData.0.attributeValue", "key.x"}},
		"an index out of range": {`{"d":["x"]}`, []string{"d.4", "d.-1", "d.x"}},
		"redacted before":       {`{"key":"AuthorizationKey","value":"***"}`, []string{"value"}},
		"large numbers":         {`{"id":12345678901234567890,"value":"secret"}`, []string{"value"}},
		"no paths":              {`{"key":"HeartbeatInterval","value":"not marked"}`, nil},
		"not a document":        {`{"key":"AuthorizationKey","value":"secret"`, []string{"value"}},
	} {
		paths, err := json.Marshal(tc.paths)
		require.NoError(t, err)
		row, err := spec.EncodeRow(map[string]json.RawMessage{"payload": json.RawMessage(tc.payload), "redact_paths": paths})
		if name == "not a document" {
			// such a payload cannot be in the store (the column is JSON); the two agree on
			// what a document is, and the row is refused or redacted as a whole
			if err == nil {
				var values map[string]json.RawMessage
				require.NoError(t, json.Unmarshal(row, &values))
				assert.JSONEq(t, `"***"`, string(values["payload"]))
			}
			want, _ := commands.RedactPayload(json.RawMessage(tc.payload), tc.paths)
			assert.JSONEq(t, `"***"`, string(want))
			continue
		}
		require.NoError(t, err, name)
		var values map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(row, &values))

		want, _ := commands.RedactPayload(json.RawMessage(tc.payload), tc.paths)
		assert.JSONEq(t, string(want), string(values["payload"]), name)
		if len(tc.paths) > 0 {
			assert.NotContains(t, string(values["payload"]), "secret", name)
		}
	}
}

func TestExportFileName(t *testing.T) {
	assert.Equal(t, "cpms-export-0193b2c4-0000-7000-8000-00000000cafe.zip", tenantdata.ExportFileName("0193b2c4-0000-7000-8000-00000000cafe"))
	assert.Equal(t, "application/zip", tenantdata.ExportContentType)
	assert.Equal(t, "manifest.json", tenantdata.ManifestName)
	assert.Equal(t, ".ndjson", tenantdata.DatasetSuffix)
}

func TestConfigValidate(t *testing.T) {
	for _, ttl := range []time.Duration{0, time.Second, 24 * time.Hour, files.MaxURLLifetime} {
		require.NoError(t, tenantdata.Config{ExportURLTTL: ttl}.Validate(), ttl.String())
	}
	for _, ttl := range []time.Duration{-time.Nanosecond, files.MaxURLLifetime + time.Nanosecond} {
		require.ErrorContains(t, tenantdata.Config{ExportURLTTL: ttl}.Validate(), "168h0m0s at most", ttl.String())
	}
	assert.Equal(t, 24*time.Hour, tenantdata.DefaultExportURLTTL)
}

// The time after which a job counts as left alone is a multiple of the time between two
// heartbeats: one heartbeat that is late does not give the job away.
func TestTheDefaultsLeaveRoomForLateHeartbeats(t *testing.T) {
	assert.GreaterOrEqual(t, tenantdata.DefaultStaleAfter, 4*tenantdata.DefaultHeartbeatInterval)
	assert.Positive(t, tenantdata.DefaultMaxAttempts)
	assert.Equal(t, "tenant-data-jobs", tenantdata.JobName)
}
