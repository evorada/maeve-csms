// SPDX-License-Identifier: Apache-2.0

package tariffdisplay_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thoughtworks/maeve-csms/manager/ocpp/ocpp201"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/tariffdisplay"
)

// fixtureVersion is the tariff version that a fixture of Module 6 expects
// (tariffs/testdata/simple).
func fixtureVersion(t *testing.T, name string) *store.TariffVersion {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("..", "tariffs", "testdata", "simple", name))
	require.NoError(t, err)
	var fixture struct {
		Expected json.RawMessage `json:"expected"`
	}
	require.NoError(t, json.Unmarshal(data, &fixture))
	v := &store.TariffVersion{}
	require.NoError(t, json.Unmarshal(fixture.Expected, v))
	return v
}

func TestTariffTextSummary(t *testing.T) {
	// the prices are with VAT (21% in the fixtures), in the decimals of the currency or
	// more, up to 4
	for fixture, want := range map[string]string{
		"S1-energy-only.json":              "0.363 EUR/kWh",
		"S2-start-fee-and-energy.json":     "1.21 EUR start · 0.4235 EUR/kWh",
		"S3-energy-and-charging-time.json": "0.3025 EUR/kWh · 0.121 EUR/5 min after 30 min",
		"S4-energy-and-parking.json":       "0.363 EUR/kWh · 0.605 EUR/15 min after 30 min idle",
		"S5-parking-windows.json":          "0.363 EUR/kWh · 0.242 EUR/10 min after 15 min idle (Mon,Tue,Wed,Thu,Fri 08:00-20:00)",
		"S5b-parking-windows-two-times.json": "0.363 EUR/kWh · 0.242 EUR/10 min after 15 min idle (Mon,Tue,Wed,Thu,Fri 08:00-20:00) · " +
			"0.242 EUR/10 min after 15 min idle (Sat 09:00-14:00)",
		"S8-free.json": "0.00 EUR/kWh",
	} {
		t.Run(fixture, func(t *testing.T) {
			msg := tariffdisplay.TariffText(fixtureVersion(t, fixture), []string{"en"})
			assert.Equal(t, want, msg.Content)
			assert.Equal(t, ocpp201.MessageFormatEnumTypeUTF8, msg.Format)
			assert.Nil(t, msg.Language, "a summary has no language")
		})
	}

	t.Run("a time price per hour", func(t *testing.T) {
		v := &store.TariffVersion{Currency: "EUR", Elements: []store.TariffElement{{PriceComponents: []store.PriceComponent{
			{Type: store.PriceComponentTime, Price: 20000, StepSize: 60},
		}}}}
		assert.Equal(t, "2.00 EUR/h", tariffdisplay.TariffText(v, nil).Content)
	})
}

func TestTariffTextLanguage(t *testing.T) {
	v := fixtureVersion(t, "S1-energy-only.json")
	v.AltText = []store.DisplayText{
		{Language: "en", Text: "0.36 EUR per kWh"},
		{Language: "de", Text: "0,36 EUR pro kWh"},
		{Language: "fr", Text: ""},
	}

	for name, tc := range map[string]struct {
		languages []string
		text      string
		language  string
	}{
		"the language of the token":                  {[]string{"de"}, "0,36 EUR pro kWh", "de"},
		"the same primary language":                  {[]string{"de-AT"}, "0,36 EUR pro kWh", "de"},
		"another case":                               {[]string{"DE"}, "0,36 EUR pro kWh", "de"},
		"no language: the first text":                {nil, "0.36 EUR per kWh", "en"},
		"a language without a text: the first text":  {[]string{"es"}, "0.36 EUR per kWh", "en"},
		"an empty text is no text":                   {[]string{"fr"}, "0.36 EUR per kWh", "en"},
		"the first of the languages that has a text": {[]string{"es", "de"}, "0,36 EUR pro kWh", "de"},
	} {
		t.Run(name, func(t *testing.T) {
			msg := tariffdisplay.TariffText(v, tc.languages)
			assert.Equal(t, tc.text, msg.Content)
			require.NotNil(t, msg.Language)
			assert.Equal(t, tc.language, *msg.Language)
		})
	}

	t.Run("a language code longer than OCPP allows is left out", func(t *testing.T) {
		v := fixtureVersion(t, "S1-energy-only.json")
		v.AltText = []store.DisplayText{{Language: "x-private-language", Text: "Text"}}
		msg := tariffdisplay.TariffText(v, nil)
		assert.Equal(t, "Text", msg.Content)
		assert.Nil(t, msg.Language)
	})

	t.Run("only empty texts: the summary", func(t *testing.T) {
		v := fixtureVersion(t, "S1-energy-only.json")
		v.AltText = []store.DisplayText{{Language: "en", Text: "  "}}
		msg := tariffdisplay.TariffText(v, []string{"en"})
		assert.Equal(t, "0.363 EUR/kWh", msg.Content)
		assert.Nil(t, msg.Language)
	})
}

func TestTariffTextIsCut(t *testing.T) {
	word := "Tarif"
	long := strings.TrimSpace(strings.Repeat(word+" ", 200)) // 1199 characters
	v := &store.TariffVersion{Currency: "EUR", AltText: []store.DisplayText{{Language: "fr", Text: long}}}
	msg := tariffdisplay.TariffText(v, nil)
	assert.LessOrEqual(t, utf8.RuneCountInString(msg.Content), tariffdisplay.MaxLength)
	assert.True(t, strings.HasPrefix(long, msg.Content))
	assert.True(t, strings.HasSuffix(msg.Content, word), "cut at a word boundary: %q", msg.Content[len(msg.Content)-10:])
	// 85 words of 5 characters and 84 spaces
	assert.Equal(t, 509, utf8.RuneCountInString(msg.Content))
}

func TestCut(t *testing.T) {
	assert.Equal(t, "short", tariffdisplay.Cut("short", 10))
	assert.Equal(t, "one two", tariffdisplay.Cut("one two three", 10))
	assert.Equal(t, "one two", tariffdisplay.Cut("one two three", 8), "the boundary after the last word")
	assert.Equal(t, "abcdefghij", tariffdisplay.Cut("abcdefghijklmn", 10), "a word longer than the text is cut in the middle")
	assert.Equal(t, "1.00 EUR", tariffdisplay.Cut("1.00 EUR · 0.30 EUR/kWh", 12), "without the separator at the end")
	assert.Equal(t, "ünï cödé", tariffdisplay.Cut("ünï cödé text", 10), "characters, not bytes")
}

func TestCostText(t *testing.T) {
	msg := tariffdisplay.CostText(7.0215, "EUR", 11000, false, "")
	assert.Equal(t, "7.02 EUR · 11.00 kWh", msg.Content)
	assert.Equal(t, ocpp201.MessageFormatEnumTypeUTF8, msg.Format)
	assert.Nil(t, msg.Language)

	msg = tariffdisplay.CostText(7.0215, "EUR", 11000, true, "de")
	assert.Equal(t, "Total 7.02 EUR · 11.00 kWh", msg.Content)
	require.NotNil(t, msg.Language)
	assert.Equal(t, "de", *msg.Language)

	assert.Equal(t, "702 JPY · 1.50 kWh", tariffdisplay.CostText(701.6, "JPY", 1500, false, "").Content)
	assert.Equal(t, "1.235 KWD · 0.25 kWh", tariffdisplay.CostText(1.2345, "KWD", 250, false, "").Content)
}

func TestCurrencyDecimals(t *testing.T) {
	assert.Equal(t, 2, tariffdisplay.CurrencyDecimals("EUR"))
	assert.Equal(t, 0, tariffdisplay.CurrencyDecimals("jpy"))
	assert.Equal(t, 3, tariffdisplay.CurrencyDecimals("BHD"))
	assert.Equal(t, 2, tariffdisplay.CurrencyDecimals("XYZ"), "2 when unsure")
}
