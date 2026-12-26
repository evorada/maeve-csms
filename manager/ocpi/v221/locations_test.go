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

// locationSchemaError validates doc against a definition of location.schema.json, e.g.
// "Location" or "EVSE".
func locationSchemaError(t *testing.T, definition string, doc []byte) error {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", "schemas", "location.schema.json"))
	require.NoError(t, err)
	compiler := jsonschema.NewCompiler()
	compiler.Draft = jsonschema.Draft7
	require.NoError(t, compiler.AddResource("location.schema.json", bytes.NewReader(raw)))
	schema, err := compiler.Compile("location.schema.json#/definitions/" + definition)
	require.NoError(t, err)
	value, err := jsonschema.DecodeJSON(bytes.NewReader(doc))
	require.NoError(t, err)
	return schema.ValidateInterface(value)
}

// The fixtures are written from the tables of the OCPI 2.2.1 Locations module; they use
// every field of the objects.
func TestLocationFixturesDecodeAndEncodeAgain(t *testing.T) {
	for _, name := range []string{"full.json", "minimal.json"} {
		t.Run(name, func(t *testing.T) {
			raw, err := os.ReadFile(filepath.Join("testdata", "locations", name))
			require.NoError(t, err)
			require.NoError(t, locationSchemaError(t, "Location", raw), "the fixture follows the schema")

			decoder := json.NewDecoder(bytes.NewReader(raw))
			decoder.DisallowUnknownFields()
			var loc v221.Location
			require.NoError(t, decoder.Decode(&loc))

			encoded, err := json.Marshal(loc)
			require.NoError(t, err)
			assert.JSONEq(t, string(raw), string(encoded))
		})
	}
}

func TestLocationSchemaRefusesWhatOcpiDoesNotAllow(t *testing.T) {
	connector := `{"id": "1", "standard": "IEC_62196_T2", "format": "SOCKET", "power_type": "AC_3_PHASE",
		"max_voltage": 230, "max_amperage": 16, "last_updated": "2026-06-01T00:00:00Z"}`
	require.NoError(t, locationSchemaError(t, "Connector", []byte(connector)))
	require.NoError(t, locationSchemaError(t, "EVSE",
		[]byte(`{"uid": "E1", "status": "AVAILABLE", "connectors": [`+connector+`], "last_updated": "2026-06-01T00:00:00Z"}`)))

	for name, doc := range map[string]string{
		"EVSE without connectors": `{"uid": "E1", "status": "AVAILABLE", "connectors": [], "last_updated": "2026-06-01T00:00:00Z"}`,
		"unknown status":          `{"uid": "E1", "status": "FREE", "connectors": [` + connector + `], "last_updated": "2026-06-01T00:00:00Z"}`,
		"uid too long":            `{"uid": "0123456789012345678901234567890123456", "status": "AVAILABLE", "connectors": [` + connector + `], "last_updated": "2026-06-01T00:00:00Z"}`,
	} {
		assert.Error(t, locationSchemaError(t, "EVSE", []byte(doc)), name)
	}

	location := func(change string) []byte {
		return []byte(`{"country_code": "ES", "party_id": "XMP", "id": "L1", "publish": true, "address": "A",
			"city": "C", "country": "ESP", "time_zone": "Europe/Madrid", "last_updated": "2026-06-01T00:00:00Z", ` + change + `}`)
	}
	require.NoError(t, locationSchemaError(t, "Location", location(`"coordinates": {"latitude": "40.416775", "longitude": "-3.703790"}`)))
	for name, change := range map[string]string{
		"latitude with 4 decimals": `"coordinates": {"latitude": "40.4167", "longitude": "-3.703790"}`,
		"latitude as a number":     `"coordinates": {"latitude": 40.416775, "longitude": "-3.703790"}`,
		"no coordinates":           `"name": "x"`,
		"country of two letters":   `"coordinates": {"latitude": "40.416775", "longitude": "-3.703790"}, "country": "ES"`,
		"unknown facility":         `"coordinates": {"latitude": "40.416775", "longitude": "-3.703790"}, "facilities": ["SPA"]`,
		"address too long":         `"coordinates": {"latitude": "40.416775", "longitude": "-3.703790"}, "address": "0123456789012345678901234567890123456789012345"`,
	} {
		assert.Error(t, locationSchemaError(t, "Location", location(change)), name)
	}
}
