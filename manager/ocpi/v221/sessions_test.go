// SPDX-License-Identifier: Apache-2.0

package v221_test

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/santhosh-tekuri/jsonschema"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thoughtworks/maeve-csms/manager/ocpi/v221"
)

// schemaError validates doc against a definition of a schema of testdata/schemas, e.g.
// ("session.schema.json", "Session").
func schemaError(t *testing.T, file, definition string, doc []byte) error {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", "schemas", file))
	require.NoError(t, err)
	compiler := jsonschema.NewCompiler()
	compiler.Draft = jsonschema.Draft7
	require.NoError(t, compiler.AddResource(file, bytes.NewReader(raw)))
	schema, err := compiler.Compile(file + "#/definitions/" + definition)
	require.NoError(t, err)
	value, err := jsonschema.DecodeJSON(bytes.NewReader(doc))
	require.NoError(t, err)
	return schema.ValidateInterface(value)
}

// roundTrip checks that the fixture follows the schema, decodes into out without unknown
// fields and encodes to the same document again.
func roundTrip(t *testing.T, fixture, schema, definition string, out any) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", fixture))
	require.NoError(t, err)
	require.NoError(t, schemaError(t, schema, definition, raw), "the fixture follows the schema")

	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	require.NoError(t, decoder.Decode(out))
	encoded, err := json.Marshal(out)
	require.NoError(t, err)
	assert.JSONEq(t, string(raw), string(encoded))
}

// The fixtures are written from the tables of the OCPI 2.2.1 Sessions and CDRs modules;
// together they use every field of the objects that this CPO knows.
func TestSessionAndCdrFixturesDecodeAndEncodeAgain(t *testing.T) {
	for _, name := range []string{"full.json", "minimal.json"} {
		t.Run("session "+name, func(t *testing.T) {
			roundTrip(t, filepath.Join("sessions", name), "session.schema.json", "Session", &v221.Session{})
		})
	}
	for _, name := range []string{"full.json", "credit.json"} {
		t.Run("cdr "+name, func(t *testing.T) {
			roundTrip(t, filepath.Join("cdrs", name), "cdr.schema.json", "CDR", &v221.CDR{})
		})
	}
}

func TestSessionAndCdrSchemasRefuseWhatOcpiDoesNotAllow(t *testing.T) {
	session, err := os.ReadFile(filepath.Join("testdata", "sessions", "minimal.json"))
	require.NoError(t, err)
	change := func(doc []byte, key string, value any) []byte {
		var m map[string]any
		require.NoError(t, json.Unmarshal(doc, &m))
		if value == nil {
			delete(m, key)
		} else {
			m[key] = value
		}
		out, err := json.Marshal(m)
		require.NoError(t, err)
		return out
	}
	for name, doc := range map[string][]byte{
		"no cdr_token":          change(session, "cdr_token", nil),
		"unknown status":        change(session, "status", "CHARGING"),
		"currency of 2 letters": change(session, "currency", "EU"),
		"id too long":           change(session, "id", "0123456789012345678901234567890123456"),
		"unknown field":         change(session, "price", 1),
		"period without dimensions": change(session, "charging_periods",
			[]any{map[string]any{"start_date_time": "2026-12-01T09:00:00Z", "dimensions": []any{}}}),
	} {
		assert.Error(t, schemaError(t, "session.schema.json", "Session", doc), name)
	}

	cdr, err := os.ReadFile(filepath.Join("testdata", "cdrs", "credit.json"))
	require.NoError(t, err)
	for name, doc := range map[string][]byte{
		"no charging periods": change(cdr, "charging_periods", []any{}),
		"no total_cost":       change(cdr, "total_cost", nil),
		"id too long":         change(cdr, "id", "0123456789012345678901234567890123456789"),
		"no cdr_location":     change(cdr, "cdr_location", nil),
	} {
		assert.Error(t, schemaError(t, "cdr.schema.json", "CDR", doc), name)
	}
}

func TestTheCdrTokenOfAToken(t *testing.T) {
	token := v221.Token{CountryCode: "NL", PartyId: "EMS", Uid: "012345678", Type: v221.TokenTypeRFID,
		ContractId: "NLEMSC000000001", Issuer: "An eMSP", Valid: true, Whitelist: v221.WhitelistAllowed}
	assert.Equal(t, v221.CdrToken{CountryCode: "NL", PartyId: "EMS", Uid: "012345678", Type: v221.TokenTypeRFID,
		ContractId: "NLEMSC000000001"}, token.CdrToken())
}
