// SPDX-License-Identifier: Apache-2.0

package tariffs_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/thoughtworks/maeve-csms/manager/money"
	"github.com/thoughtworks/maeve-csms/manager/ocpi"
	"github.com/thoughtworks/maeve-csms/manager/ocpi/v221"
	"github.com/thoughtworks/maeve-csms/manager/rating"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/store/inmemory"
	"github.com/thoughtworks/maeve-csms/manager/tariffs"
	"k8s.io/utils/clock"
)

// ocpiTariffOf is a tariff of the tests with the version.
func ocpiTariffOf(t *testing.T, v *store.TariffVersion) *v221.Tariff {
	t.Helper()
	tariff := &store.Tariff{Id: "0193b2c5-0000-7000-8000-000000000021", OcpiId: "TARIFF-1", Name: "Not rendered"}
	rendered, err := tariffs.RenderOcpiTariff(tariff, v, "BE", "AAA")
	require.NoError(t, err)
	return rendered
}

func renderedJSON(t *testing.T, tariff *v221.Tariff) string {
	t.Helper()
	document, err := json.Marshal(tariff)
	require.NoError(t, err)
	return string(document)
}

// versionOf reads a tariff version from its JSON.
func versionOf(t *testing.T, document string) *store.TariffVersion {
	t.Helper()
	v := &store.TariffVersion{}
	require.NoError(t, json.Unmarshal([]byte(document), v))
	require.Empty(t, tariffs.Validate(v), "the version of the test is valid")
	return v
}

// A version with every field renders as the OCPI Tariff of the party: the id is the OCPI
// id of the tariff, the amounts are numbers, the times are in UTC, and what OCPI has no
// field for is not there.
func TestRenderOcpiTariff(t *testing.T) {
	v := versionOf(t, `{
		"currency": "EUR",
		"type": "AD_HOC_PAYMENT",
		"tariff_alt_text": [{"language": "nl", "text": "Laden"}],
		"tariff_alt_url": "https://example.com/tariffs/1",
		"min_price": {"excl_vat": 0.5, "incl_vat": 0.61},
		"max_price": {"excl_vat": 25, "incl_vat": 30.25},
		"start_date_time": "2026-01-01T00:00:00+01:00",
		"end_date_time": "2027-01-01T00:00:00+01:00",
		"elements": [
			{"price_components": [
				{"type": "FLAT", "price": 1.5, "vat": 21, "step_size": 1},
				{"type": "ENERGY", "price": 0.3456, "vat": 6.5, "step_size": 100},
				{"type": "TIME", "price": 2, "step_size": 60}
			], "restrictions": {
				"start_time": "08:00", "end_time": "20:00", "start_date": "2026-03-01", "end_date": "2026-10-01",
				"min_kwh": 1.5, "max_kwh": 80, "min_current": 6, "max_current": 32, "min_power": 3.7, "max_power": 22,
				"min_duration": 600, "max_duration": 14400, "day_of_week": ["MONDAY", "SUNDAY"], "reservation": "RESERVATION"
			}},
			{"price_components": [{"type": "ENERGY", "price": 0.25, "step_size": 1}]}
		],
		"energy_mix": {"is_green_energy": true, "supplier_name": "Green"},
		"idle_detection": {"charging_power_share": 0.02, "min_charging_power_w": 150}
	}`)
	v.TariffId, v.Version, v.CreatedBy = "0193b2c5-0000-7000-8000-000000000021", 3, "user:alice"
	v.CreatedAt = time.Date(2026, 2, 3, 4, 5, 6, 789_000_000, time.FixedZone("CET", 3600))

	assert.JSONEq(t, `{
		"country_code": "BE",
		"party_id": "AAA",
		"id": "TARIFF-1",
		"currency": "EUR",
		"type": "AD_HOC_PAYMENT",
		"tariff_alt_text": [{"language": "nl", "text": "Laden"}],
		"tariff_alt_url": "https://example.com/tariffs/1",
		"min_price": {"excl_vat": 0.5, "incl_vat": 0.61},
		"max_price": {"excl_vat": 25, "incl_vat": 30.25},
		"start_date_time": "2025-12-31T23:00:00Z",
		"end_date_time": "2026-12-31T23:00:00Z",
		"elements": [
			{"price_components": [
				{"type": "FLAT", "price": 1.5, "vat": 21, "step_size": 1},
				{"type": "ENERGY", "price": 0.3456, "vat": 6.5, "step_size": 100},
				{"type": "TIME", "price": 2, "step_size": 60}
			], "restrictions": {
				"start_time": "08:00", "end_time": "20:00", "start_date": "2026-03-01", "end_date": "2026-10-01",
				"min_kwh": 1.5, "max_kwh": 80, "min_current": 6, "max_current": 32, "min_power": 3.7, "max_power": 22,
				"min_duration": 600, "max_duration": 14400, "day_of_week": ["MONDAY", "SUNDAY"], "reservation": "RESERVATION"
			}},
			{"price_components": [{"type": "ENERGY", "price": 0.25, "step_size": 1}]}
		],
		"energy_mix": {"is_green_energy": true, "supplier_name": "Green"},
		"last_updated": "2026-02-03T03:05:06Z"
	}`, renderedJSON(t, ocpiTariffOf(t, v)))

	t.Run("a version with only what it must have", func(t *testing.T) {
		v := versionOf(t, `{"currency": "EUR", "elements": [{"price_components": [{"type": "ENERGY", "price": 0.3, "step_size": 1}]}]}`)
		v.CreatedAt = time.Date(2026, 2, 3, 4, 5, 6, 0, time.UTC)
		assert.JSONEq(t, `{
			"country_code": "BE", "party_id": "AAA", "id": "TARIFF-1", "currency": "EUR",
			"elements": [{"price_components": [{"type": "ENERGY", "price": 0.3, "step_size": 1}]}],
			"last_updated": "2026-02-03T04:05:06Z"
		}`, renderedJSON(t, ocpiTariffOf(t, v)))
	})

	t.Run("the version is left as it is", func(t *testing.T) {
		before, err := json.Marshal(v)
		require.NoError(t, err)
		rendered := ocpiTariffOf(t, v)
		*rendered.Elements[0].Restrictions.MinDuration = 1
		rendered.Elements[0].Restrictions.DayOfWeek[0] = "FRIDAY"
		after, err := json.Marshal(v)
		require.NoError(t, err)
		assert.JSONEq(t, string(before), string(after))
	})

	t.Run("what cannot be rendered", func(t *testing.T) {
		tariff := &store.Tariff{Id: "0193b2c5-0000-7000-8000-000000000021", OcpiId: "TARIFF-1"}
		_, err := tariffs.RenderOcpiTariff(nil, v, "BE", "AAA")
		assert.Error(t, err)
		_, err = tariffs.RenderOcpiTariff(tariff, nil, "BE", "AAA")
		assert.Error(t, err)
	})

	t.Run("an energy mix that is not one of OCPI is left out", func(t *testing.T) {
		broken := *v
		broken.EnergyMix = json.RawMessage(`{"is_green_energy": "yes"}`)
		rendered := ocpiTariffOf(t, &broken)
		assert.Nil(t, rendered.EnergyMix)
		assert.Len(t, rendered.Elements, 2)
	})

	t.Run("every price keeps its value", func(t *testing.T) {
		for _, price := range []string{"0.0001", "0.1", "0.2999", "0.3", "0.57", "1.005", "12.3456", "99999.9999"} {
			document := renderedJSON(t, ocpiTariffOf(t, versionOf(t, `{"currency": "EUR",
				"min_price": {"excl_vat": `+price+`, "incl_vat": `+price+`},
				"elements": [{"price_components": [{"type": "ENERGY", "price": `+price+`, "step_size": 1}]}]}`)))
			assert.Contains(t, document, `"price":`+price+`,`)
			assert.Contains(t, document, `"min_price":{"excl_vat":`+price+`,"incl_vat":`+price+`}`)
		}
	})
}

// The grace period of the charging time is the restriction min_duration of the element of
// the TIME component, which is an element of its own when the element has other
// components.
func TestRenderOcpiTariffTimeGrace(t *testing.T) {
	elements := func(t *testing.T, version string) string {
		t.Helper()
		document, err := json.Marshal(ocpiTariffOf(t, versionOf(t, version)).Elements)
		require.NoError(t, err)
		return string(document)
	}

	t.Run("an element with only the TIME component gets the restriction", func(t *testing.T) {
		assert.JSONEq(t, `[
			{"price_components": [{"type": "ENERGY", "price": 0.25, "step_size": 1}]},
			{"price_components": [{"type": "TIME", "price": 1.2, "vat": 21, "step_size": 300}], "restrictions": {"min_duration": 1800}}
		]`, elements(t, `{"currency": "EUR", "elements": [
			{"price_components": [{"type": "ENERGY", "price": 0.25, "step_size": 1}]},
			{"price_components": [{"type": "TIME", "price": 1.2, "vat": 21, "step_size": 300, "grace_period_s": 1800, "price_per_step": 0.1}]}
		]}`))
	})

	t.Run("the TIME component leaves an element with other components", func(t *testing.T) {
		// the restriction would hold for the energy and the start fee as well
		assert.JSONEq(t, `[
			{"price_components": [
				{"type": "FLAT", "price": 1, "step_size": 1},
				{"type": "ENERGY", "price": 0.25, "step_size": 1},
				{"type": "PARKING_TIME", "price": 3, "step_size": 60}
			], "restrictions": {"day_of_week": ["SATURDAY"], "max_kwh": 50}},
			{"price_components": [{"type": "TIME", "price": 1.2, "step_size": 300}],
			 "restrictions": {"day_of_week": ["SATURDAY"], "max_kwh": 50, "min_duration": 1800}},
			{"price_components": [{"type": "ENERGY", "price": 0.2, "step_size": 1}]},
			{"price_components": [{"type": "TIME", "price": 0.6, "step_size": 300}], "restrictions": {"min_duration": 1800}}
		]`, elements(t, `{"currency": "EUR", "elements": [
			{"price_components": [
				{"type": "FLAT", "price": 1, "step_size": 1},
				{"type": "ENERGY", "price": 0.25, "step_size": 1},
				{"type": "TIME", "price": 1.2, "step_size": 300, "grace_period_s": 1800, "price_per_step": 0.1},
				{"type": "PARKING_TIME", "price": 3, "step_size": 60}
			], "restrictions": {"day_of_week": ["SATURDAY"], "max_kwh": 50}},
			{"price_components": [
				{"type": "ENERGY", "price": 0.2, "step_size": 1},
				{"type": "TIME", "price": 0.6, "step_size": 300, "grace_period_s": 1800}
			]}
		]}`))
	})

	t.Run("the higher of the grace period and the min_duration of the element", func(t *testing.T) {
		for name, tc := range map[string]struct {
			restrictions string
			want         string
		}{
			"a lower min_duration":   {`{"min_duration": 600}`, `{"min_duration": 1800}`},
			"a higher min_duration":  {`{"min_duration": 3600}`, `{"min_duration": 3600}`},
			"the same":               {`{"min_duration": 1800}`, `{"min_duration": 1800}`},
			"with a max_duration":    {`{"max_duration": 7200}`, `{"min_duration": 1800, "max_duration": 7200}`},
			"with other limits only": {`{"start_time": "08:00"}`, `{"start_time": "08:00", "min_duration": 1800}`},
		} {
			assert.JSONEq(t, `[{"price_components": [{"type": "TIME", "price": 1.2, "step_size": 300}], "restrictions": `+tc.want+`}]`,
				elements(t, `{"currency": "EUR", "elements": [{"price_components": [
					{"type": "TIME", "price": 1.2, "step_size": 300, "grace_period_s": 1800}
				], "restrictions": `+tc.restrictions+`}]}`), name)
		}
	})

	t.Run("no grace period, no restriction", func(t *testing.T) {
		for _, grace := range []string{``, `, "grace_period_s": 0`} {
			assert.JSONEq(t, `[{"price_components": [
				{"type": "ENERGY", "price": 0.25, "step_size": 1}, {"type": "TIME", "price": 1.2, "step_size": 300}
			]}]`, elements(t, `{"currency": "EUR", "elements": [{"price_components": [
				{"type": "ENERGY", "price": 0.25, "step_size": 1},
				{"type": "TIME", "price": 1.2, "step_size": 300`+grace+`}
			]}]}`))
		}
	})
}

// A session costs the same with the rendered tariff, which has no extension, as with the
// version that it was rendered from: the restriction says what the grace period of the
// charging time says.
func TestRenderedTimeGraceRatesTheSame(t *testing.T) {
	native := versionOf(t, `{"currency": "EUR", "elements": [
		{"price_components": [
			{"type": "FLAT", "price": 0.5, "vat": 21, "step_size": 1},
			{"type": "ENERGY", "price": 0.25, "vat": 21, "step_size": 1},
			{"type": "TIME", "price": 1.2, "vat": 21, "step_size": 300, "grace_period_s": 1800, "price_per_step": 0.1}
		]}
	]}`)
	document, err := json.Marshal(ocpiTariffOf(t, native))
	require.NoError(t, err)
	assert.NotContains(t, string(document), "grace_period_s")
	assert.NotContains(t, string(document), "price_per_step")
	rendered := versionOf(t, string(document))

	start := time.Date(2026, 3, 2, 9, 0, 0, 0, time.UTC)
	for _, minutes := range []int{10, 30, 31, 47, 90, 240} {
		stop := start.Add(time.Duration(minutes) * time.Minute)
		energy := float64(minutes) * 100
		session := rating.Session{
			Start: start, Stop: &stop, TotalEnergyWh: &energy,
			Samples: []rating.Sample{{At: start.Add(time.Duration(minutes) * 30 * time.Second), EnergyWh: energy / 2}, {At: stop, EnergyWh: energy}},
		}
		want, err := rating.Rater{}.Rate("native", native, session)
		require.NoError(t, err)
		got, err := rating.Rater{}.Rate("rendered", rendered, session)
		require.NoError(t, err)
		assert.Equal(t, want.Breakdown.Total, got.Breakdown.Total, "%d minutes", minutes)
		assert.Equal(t, want.Breakdown.Time.Cost, got.Breakdown.Time.Cost, "%d minutes", minutes)
		if minutes > 30 {
			assert.Positive(t, int64(got.Breakdown.Time.Cost.ExclVat), "%d minutes: the time after the grace period is charged", minutes)
		} else {
			assert.Zero(t, got.Breakdown.Time.Cost.ExclVat, "%d minutes: all of it in the grace period", minutes)
		}
	}
}

// The grace period of the parking time has no OCPI form: the component is rendered
// without it, and the English text of the tariff says it.
func TestRenderOcpiTariffParkingGrace(t *testing.T) {
	version := func(graceS string, altText string) string {
		return `{"currency": "EUR"` + altText + `, "elements": [
			{"price_components": [{"type": "ENERGY", "price": 0.3, "step_size": 1}]},
			{"price_components": [{"type": "PARKING_TIME", "price": 2, "step_size": 900, "price_per_step": 0.5` + graceS + `}],
			 "restrictions": {"start_time": "08:00", "end_time": "20:00"}},
			{"price_components": [{"type": "PARKING_TIME", "price": 1, "step_size": 900, "price_per_step": 0.25` + graceS + `}]}
		]}`
	}

	rendered := ocpiTariffOf(t, versionOf(t, version(`, "grace_period_s": 1800`, ``)))
	assert.Equal(t, []v221.DisplayText{{Language: "en", Text: "The first 30 minutes of idle time after charging are free."}}, rendered.TariffAltText)
	// the components are rendered without the grace period, and their elements keep their
	// restrictions
	document, err := json.Marshal(rendered.Elements)
	require.NoError(t, err)
	assert.JSONEq(t, `[
		{"price_components": [{"type": "ENERGY", "price": 0.3, "step_size": 1}]},
		{"price_components": [{"type": "PARKING_TIME", "price": 2, "step_size": 900}], "restrictions": {"start_time": "08:00", "end_time": "20:00"}},
		{"price_components": [{"type": "PARKING_TIME", "price": 1, "step_size": 900}]}
	]`, string(document))

	t.Run("how the text says the time", func(t *testing.T) {
		for graceS, want := range map[string]string{
			"60":   "The first minute of idle time after charging is free.",
			"120":  "The first 2 minutes of idle time after charging are free.",
			"5400": "The first 90 minutes of idle time after charging are free.",
			"90":   "The first 90 seconds of idle time after charging are free.",
			"1":    "The first second of idle time after charging is free.",
		} {
			rendered := ocpiTariffOf(t, versionOf(t, version(`, "grace_period_s": `+graceS, ``)))
			assert.Equal(t, []v221.DisplayText{{Language: "en", Text: want}}, rendered.TariffAltText, graceS)
		}
	})

	t.Run("no grace period, no text", func(t *testing.T) {
		for _, graceS := range []string{``, `, "grace_period_s": 0`} {
			assert.Nil(t, ocpiTariffOf(t, versionOf(t, version(graceS, ``))).TariffAltText)
		}
	})

	t.Run("next to the texts of the tariff", func(t *testing.T) {
		rendered := ocpiTariffOf(t, versionOf(t, version(`, "grace_period_s": 900`,
			`, "tariff_alt_text": [{"language": "nl", "text": "Parkeren kost geld."}]`)))
		assert.Equal(t, []v221.DisplayText{
			{Language: "nl", Text: "Parkeren kost geld."},
			{Language: "en", Text: "The first 15 minutes of idle time after charging are free."},
		}, rendered.TariffAltText)

		// a tariff has one text per language: the sentence joins its English text
		rendered = ocpiTariffOf(t, versionOf(t, version(`, "grace_period_s": 900`,
			`, "tariff_alt_text": [{"language": "en", "text": "Parking is charged."}, {"language": "nl", "text": "Parkeren kost geld."}]`)))
		assert.Equal(t, []v221.DisplayText{
			{Language: "en", Text: "Parking is charged. The first 15 minutes of idle time after charging are free."},
			{Language: "nl", Text: "Parkeren kost geld."},
		}, rendered.TariffAltText)
	})

	t.Run("a text that has no room for the note", func(t *testing.T) {
		long := strings.Repeat("é", 500)
		rendered := ocpiTariffOf(t, versionOf(t, version(`, "grace_period_s": 900`, `, "tariff_alt_text": [{"language": "en", "text": "`+long+`"}]`)))
		assert.Equal(t, []v221.DisplayText{
			{Language: "en", Text: long},
			{Language: "en", Text: "The first 15 minutes of idle time after charging are free."},
		}, rendered.TariffAltText)
	})

	t.Run("the settings of the idle detection", func(t *testing.T) {
		detection := `, "idle_detection": {"min_charging_power_w": 150}`
		rendered := ocpiTariffOf(t, versionOf(t, version(`, "grace_period_s": 900`, detection)))
		assert.Equal(t, []v221.DisplayText{{Language: "en",
			Text: "The first 15 minutes of idle time after charging are free. Idle time starts when the vehicle draws almost no power."}}, rendered.TariffAltText)
		rendered = ocpiTariffOf(t, versionOf(t, version(``, detection)))
		assert.Equal(t, []v221.DisplayText{{Language: "en", Text: "Idle time starts when the vehicle draws almost no power."}}, rendered.TariffAltText)
		// idle time costs nothing with a tariff without a price for it
		rendered = ocpiTariffOf(t, versionOf(t, `{"currency": "EUR"`+detection+`, "elements": [{"price_components": [{"type": "TIME", "price": 1, "step_size": 60}]}]}`))
		assert.Empty(t, rendered.TariffAltText)
	})

	t.Run("the text of the version is not changed", func(t *testing.T) {
		v := versionOf(t, version(`, "grace_period_s": 900`, `, "tariff_alt_text": [{"language": "en", "text": "Parking is charged."}]`))
		ocpiTariffOf(t, v)
		assert.Equal(t, []store.DisplayText{{Language: "en", Text: "Parking is charged."}}, v.AltText)
	})
}

// Every shape of the simple tariff form renders as an OCPI Tariff that the OCPI
// specification accepts, without the fields of the extensions, and with every price of
// the version.
func TestRenderOcpiTariffOfTheSimpleFixtures(t *testing.T) {
	swagger, err := ocpi.GetSwagger()
	require.NoError(t, err)
	schema := swagger.Components.Schemas["Tariff"]
	require.NotNil(t, schema)

	fixtures := loadSimpleFixtures(t)
	require.Len(t, fixtures, 9)
	for file, fixture := range fixtures {
		t.Run(file, func(t *testing.T) {
			v, err := tariffs.FromSimple(fixture.Simple)
			require.NoError(t, err)
			v.CreatedAt = time.Date(2026, 2, 3, 4, 5, 6, 0, time.UTC)
			rendered := ocpiTariffOf(t, v)

			document := renderedJSON(t, rendered)
			var value any
			require.NoError(t, json.Unmarshal([]byte(document), &value))
			require.NoError(t, schema.Value.VisitJSON(value), document)
			for _, extension := range []string{"grace_period_s", "price_per_step", "idle_detection", "tariff_id", "version", "created_"} {
				assert.NotContains(t, document, extension)
			}

			// it is a valid tariff version of its own, with the prices of the version
			asVersion := versionOf(t, document)
			assert.Equal(t, v.Currency, asVersion.Currency)
			assert.Equal(t, v.Type, asVersion.Type)
			prices := func(v *store.TariffVersion) map[store.PriceComponentType][]money.Amount {
				found := map[store.PriceComponentType][]money.Amount{}
				for _, element := range v.Elements {
					for _, component := range element.PriceComponents {
						found[component.Type] = append(found[component.Type], component.Price)
					}
				}
				return found
			}
			assert.Equal(t, prices(v), prices(asVersion))

			// the grace periods are where OCPI can say them
			var timeGrace, parkingGrace int
			for _, element := range v.Elements {
				for _, component := range element.PriceComponents {
					if component.GracePeriodS == nil {
						continue
					}
					switch component.Type {
					case store.PriceComponentTime:
						timeGrace = int(*component.GracePeriodS)
					case store.PriceComponentParkingTime:
						parkingGrace = int(*component.GracePeriodS)
					}
				}
			}
			for _, element := range rendered.Elements {
				for _, component := range element.PriceComponents {
					if component.Type == "TIME" && timeGrace > 0 {
						require.NotNil(t, element.Restrictions)
						assert.Equal(t, &timeGrace, element.Restrictions.MinDuration)
						assert.Len(t, element.PriceComponents, 1, "the restriction holds for the TIME component only")
					}
				}
			}
			assert.Equal(t, parkingGrace > 0, rendered.TariffAltText != nil)
		})
	}
}

// failingTariffs is a tariff store that cannot be read.
type failingTariffs struct {
	store.TariffStore
}

func (failingTariffs) LookupTariff(context.Context, string) (*store.Tariff, error) {
	return nil, errors.New("the tariffs cannot be read")
}

// The OCPI ids of the tariffs that a connector refers to, in the order of the references:
// a tariff that does not exist, or that is deleted, has none.
func TestOcpiIds(t *testing.T) {
	ctx := context.Background()
	engine := inmemory.NewStore(clock.RealClock{})
	create := func(ocpiId string) string {
		tariff := &store.Tariff{OrgId: "0193b2c4-0000-7000-8000-0000000000a1", PartyRef: "cpo-a", OcpiId: ocpiId, Name: ocpiId}
		require.NoError(t, engine.CreateTariff(ctx, tariff, versionOf(t,
			`{"currency": "EUR", "elements": [{"price_components": [{"type": "ENERGY", "price": 0.3, "step_size": 1}]}]}`)))
		return tariff.Id
	}
	regular, adHoc, deleted := create("REGULAR-1"), create("ADHOC-1"), create("GONE-1")
	require.NoError(t, engine.DeleteTariff(ctx, deleted))
	withoutOcpiId := create("")
	resolve := tariffs.OcpiIds(engine)

	for name, tc := range map[string]struct {
		refs []string
		want []string
	}{
		"in the order of the references": {[]string{adHoc, regular}, []string{"ADHOC-1", "REGULAR-1"}},
		"a tariff twice":                 {[]string{regular, regular}, []string{"REGULAR-1", "REGULAR-1"}},
		"an id in capital letters":       {[]string{strings.ToUpper(regular)}, []string{"REGULAR-1"}},
		"a deleted tariff":               {[]string{regular, deleted, adHoc}, []string{"REGULAR-1", "ADHOC-1"}},
		"a tariff that does not exist":   {[]string{"0193b2c5-0000-7000-8000-00000000ffff", adHoc}, []string{"ADHOC-1"}},
		"a reference that is no id":      {[]string{"standard"}, []string{}},
		"the id of the tariff as its id": {[]string{withoutOcpiId}, []string{withoutOcpiId}},
		"no reference":                   {nil, []string{}},
	} {
		ids, err := resolve(ctx, tc.refs)
		require.NoError(t, err, name)
		assert.Equal(t, tc.want, ids, name)
	}

	_, err := tariffs.OcpiIds(failingTariffs{})(ctx, []string{regular})
	assert.ErrorContains(t, err, "the tariffs cannot be read")
}
