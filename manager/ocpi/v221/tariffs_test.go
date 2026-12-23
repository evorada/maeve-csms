// SPDX-License-Identifier: Apache-2.0

package v221_test

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/thoughtworks/maeve-csms/manager/ocpi/v221"
)

// The fixtures are written from the tables of the OCPI 2.2.1 Tariffs module; full.json
// has every field.
func TestTariffFixturesDecodeAndEncodeAgain(t *testing.T) {
	for _, name := range []string{"full.json", "minimal.json"} {
		t.Run(name, func(t *testing.T) {
			roundTrip(t, filepath.Join("tariffs", name), "tariff.schema.json", "Tariff", &v221.Tariff{})
		})
	}
}

func TestTheTariffSchemaRefusesWhatOcpiDoesNotAllow(t *testing.T) {
	doc := func(currency, elements string) []byte {
		return []byte(`{"country_code":"ES","party_id":"CPO","id":"T","currency":"` + currency + `","elements":` + elements +
			`,"last_updated":"2026-12-01T10:16:00Z"}`)
	}
	component := `{"type":"TIME","price":1,"step_size":60}`
	assert.NoError(t, schemaError(t, "tariff.schema.json", "Tariff", doc("EUR", `[{"price_components":[`+component+`]}]`)))
	for name, tariff := range map[string][]byte{
		"no elements":           doc("EUR", `[]`),
		"no price components":   doc("EUR", `[{"price_components":[]}]`),
		"currency of 2 letters": doc("EU", `[{"price_components":[`+component+`]}]`),
		"an extension":          doc("EUR", `[{"price_components":[{"type":"TIME","price":1,"step_size":60,"grace_period_s":60}]}]`),
		"a price as text":       doc("EUR", `[{"price_components":[{"type":"TIME","price":"1","step_size":60}]}]`),
		"unknown dimension":     doc("EUR", `[{"price_components":[{"type":"IDLE","price":1,"step_size":60}]}]`),
		"unknown restriction":   doc("EUR", `[{"price_components":[`+component+`],"restrictions":{"max_time":1}}]`),
	} {
		assert.Error(t, schemaError(t, "tariff.schema.json", "Tariff", tariff), name)
	}
}
