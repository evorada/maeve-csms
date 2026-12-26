// SPDX-License-Identifier: Apache-2.0

package v221_test

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/thoughtworks/maeve-csms/manager/ocpi/v221"
)

// The fixtures are written from the tables of the OCPI 2.2.1 Tokens module; the full ones
// have every field.
func TestTokenFixturesDecodeAndEncodeAgain(t *testing.T) {
	for _, name := range []string{"full.json", "minimal.json"} {
		t.Run(name, func(t *testing.T) {
			roundTrip(t, filepath.Join("tokens", name), "token.schema.json", "Token", &v221.Token{})
		})
	}
	for _, name := range []string{"authorization_full.json", "authorization_minimal.json"} {
		t.Run(name, func(t *testing.T) {
			roundTrip(t, filepath.Join("tokens", name), "authorization_info.schema.json", "AuthorizationInfo", &v221.AuthorizationInfo{})
		})
	}
}

func TestTheTokenSchemaRefusesWhatOcpiDoesNotAllow(t *testing.T) {
	doc := func(uid, whitelist, more string) []byte {
		return []byte(`{"country_code":"NL","party_id":"EMS","uid":"` + uid + `","type":"RFID","contract_id":"C1","issuer":"I",` +
			`"valid":true,"whitelist":"` + whitelist + `","last_updated":"2026-12-01T10:16:00Z"` + more + `}`)
	}
	assert.NoError(t, schemaError(t, "token.schema.json", "Token", doc("U1", "ALWAYS", "")))
	for name, token := range map[string][]byte{
		"no uid":            doc("", "ALWAYS", ""),
		"unknown whitelist": doc("U1", "SOMETIMES", ""),
		"an extension":      doc("U1", "ALWAYS", `,"expires":"2027-01-01T00:00:00Z"`),
		"a long language":   doc("U1", "ALWAYS", `,"language":"dutch"`),
	} {
		assert.Error(t, schemaError(t, "token.schema.json", "Token", token), name)
	}
}
