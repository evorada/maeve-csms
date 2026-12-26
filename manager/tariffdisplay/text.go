// SPDX-License-Identifier: Apache-2.0

// Package tariffdisplay shows the tariff, the cost so far and the final cost of a session
// on the OCPP 2.0.1 charge stations that can show them (the use cases I01 to I03 of OCPP
// 2.0.1), and keeps the TariffCostCtrlr of a station in line with the tariffs that apply
// to it.
package tariffdisplay

import (
	"math/big"
	"strconv"
	"strings"
	"unicode"

	"github.com/thoughtworks/maeve-csms/manager/money"
	"github.com/thoughtworks/maeve-csms/manager/ocpp/ocpp201"
	"github.com/thoughtworks/maeve-csms/manager/store"
)

// MaxLength is the most characters of a message to a charge station (MessageContentType
// of OCPP 2.0.1).
const MaxLength = 512

// separator joins the parts of a generated text.
const separator = " · "

// TariffText is the text of a tariff version for the driver, in UTF8, of MaxLength
// characters at most (cut at a word boundary): the alternative text of the tariff in the
// first of the languages that it has (a language matches the same language or its
// primary subtag, "de" matches "de-AT"), else its first alternative text, else a summary
// of its prices with VAT, such as "0.363 EUR/kWh · 0.242 EUR/10 min after 15 min idle
// (Mon,Tue 08:00-20:00) · 1.21 EUR start". The summary has no language.
func TariffText(v *store.TariffVersion, languages []string) ocpp201.MessageContentType {
	msg := ocpp201.MessageContentType{Format: ocpp201.MessageFormatEnumTypeUTF8}
	if text := altText(v.AltText, languages); text != nil {
		msg.Content = Cut(text.Text, MaxLength)
		msg.Language = languageCode(text.Language)
		return msg
	}
	msg.Content = Cut(summary(v), MaxLength)
	return msg
}

// CostText is the text of the cost of a session for the driver, in UTF8: the amount in
// the decimals of the currency and the energy in kWh, "7.02 EUR · 11.00 kWh" for the cost
// so far, "Total 7.02 EUR · 11.00 kWh" for the final cost. language is the language of
// the message; "" leaves it out.
func CostText(amount float64, currency string, energyWh float64, final bool, language string) ocpp201.MessageContentType {
	text := strings.TrimSpace(amountText(amount, CurrencyDecimals(currency))+" "+currency) +
		separator + strconv.FormatFloat(energyWh/1000, 'f', 2, 64) + " kWh"
	if final {
		text = "Total " + text
	}
	return ocpp201.MessageContentType{Content: text, Format: ocpp201.MessageFormatEnumTypeUTF8, Language: languageCode(language)}
}

// maxLanguageLength is the most characters of a language code in OCPP 2.0.1.
const maxLanguageLength = 8

// languageCode is the language for a message of OCPP 2.0.1; nil for "" and for a code
// that is too long for it.
func languageCode(language string) *string {
	if language == "" || len(language) > maxLanguageLength {
		return nil
	}
	return &language
}

// amountText is the amount with the decimals, rounded half up from its first 6 decimals
// (a float such as 1.2345 is a bit less than that).
func amountText(amount float64, decimals int) string {
	r, ok := new(big.Rat).SetString(strconv.FormatFloat(amount, 'f', 6, 64))
	if !ok || decimals > 4 {
		return strconv.FormatFloat(amount, 'f', decimals, 64)
	}
	return money.RoundRat(r, decimals, money.RoundHalfUp).Rat().FloatString(decimals)
}

// Cut returns the text with at most max characters: a longer text is cut at the last
// word boundary before that (in the middle of a word only when it has none), without the
// spaces and separators at its end.
func Cut(text string, max int) string {
	runes := []rune(text)
	if len(runes) <= max {
		return text
	}
	kept := runes[:max]
	if !unicode.IsSpace(runes[max]) {
		for i := len(kept) - 1; i > 0; i-- {
			if unicode.IsSpace(kept[i]) {
				kept = kept[:i]
				break
			}
		}
	}
	return strings.TrimRightFunc(string(kept), func(r rune) bool { return unicode.IsSpace(r) || r == '·' })
}

// CurrencyDecimals is the number of decimals of an amount in the currency (ISO 4217): 0
// or 3 for the currencies that have them, 2 for every other one.
func CurrencyDecimals(currency string) int {
	switch strings.ToUpper(currency) {
	case "BIF", "CLP", "DJF", "GNF", "ISK", "JPY", "KMF", "KRW", "PYG", "RWF", "UGX", "UYI", "VND", "VUV", "XAF", "XOF", "XPF":
		return 0
	case "BHD", "IQD", "JOD", "KWD", "LYD", "OMR", "TND":
		return 3
	}
	return 2
}

// altText returns the alternative text in the first of the languages that the texts
// have, else the first text; nil when there is no text.
func altText(texts []store.DisplayText, languages []string) *store.DisplayText {
	var usable []store.DisplayText
	for _, text := range texts {
		if strings.TrimSpace(text.Text) != "" {
			usable = append(usable, text)
		}
	}
	if len(usable) == 0 {
		return nil
	}
	primary := func(language string) string {
		tag, _, _ := strings.Cut(language, "-")
		return tag
	}
	for _, language := range languages {
		if language == "" {
			continue
		}
		for _, same := range []func(a, b string) bool{
			strings.EqualFold,
			func(a, b string) bool { return strings.EqualFold(primary(a), primary(b)) },
		} {
			for i := range usable {
				if same(usable[i].Language, language) {
					return &usable[i]
				}
			}
		}
	}
	return &usable[0]
}

// summary sums up the prices of the tariff version, with VAT, element by element: the
// days and times of an element that has them follow its prices. Other restrictions are
// not said.
func summary(v *store.TariffVersion) string {
	decimals := CurrencyDecimals(v.Currency)
	var parts []string
	for _, element := range v.Elements {
		when := restrictionText(element.Restrictions)
		for _, c := range element.PriceComponents {
			parts = append(parts, componentText(c, v.Currency, decimals)+when)
		}
	}
	return strings.Join(parts, separator)
}

// componentText is a price component: per kWh, per session ("start"), or per hour or per
// step of time, after its grace period; parking time is "idle".
func componentText(c store.PriceComponent, currency string, decimals int) string {
	switch c.Type {
	case store.PriceComponentEnergy:
		return price(c.Price, c.Vat, decimals) + " " + currency + "/kWh"
	case store.PriceComponentFlat:
		return price(c.Price, c.Vat, decimals) + " " + currency + " start"
	}
	text := price(c.Price, c.Vat, decimals) + " " + currency + "/h"
	if c.PricePerStep != nil && c.StepSize > 0 {
		text = price(*c.PricePerStep, c.Vat, decimals) + " " + currency + "/" + strings.TrimPrefix(duration(int64(c.StepSize)), "1 ")
	}
	if c.GracePeriodS != nil && *c.GracePeriodS > 0 {
		text += " after " + duration(int64(*c.GracePeriodS))
	}
	if c.Type == store.PriceComponentParkingTime {
		text += " idle"
	}
	return text
}

// price is the amount with the VAT, with the decimals of the currency or more, up to the
// 4 of an amount.
func price(amount money.Amount, vat *money.Percent, decimals int) string {
	r := amount.Rat()
	if vat != nil {
		factor := new(big.Rat).Add(big.NewRat(1, 1), new(big.Rat).Quo(vat.Rat(), big.NewRat(100, 1)))
		r.Mul(r, factor)
	}
	text := money.RoundRat(r, 4, money.RoundHalfUp).Rat().FloatString(4)
	for decimals < 4 && strings.HasSuffix(text, "0") && len(text)-strings.IndexByte(text, '.')-1 > decimals {
		text = text[:len(text)-1]
	}
	return strings.TrimSuffix(text, ".")
}

// duration is a number of seconds in hours, minutes or seconds: "1 h", "15 min", "30 s".
func duration(seconds int64) string {
	switch {
	case seconds%3600 == 0:
		return strconv.FormatInt(seconds/3600, 10) + " h"
	case seconds%60 == 0:
		return strconv.FormatInt(seconds/60, 10) + " min"
	}
	return strconv.FormatInt(seconds, 10) + " s"
}

// restrictionText is the days and the times of day of an element, " (Mon,Tue
// 08:00-20:00)"; "" when it has neither.
func restrictionText(r *store.TariffRestrictions) string {
	if r == nil {
		return ""
	}
	var bits []string
	if len(r.DayOfWeek) > 0 {
		days := make([]string, len(r.DayOfWeek))
		for i, day := range r.DayOfWeek {
			days[i] = string(day)
			if len(days[i]) > 3 {
				days[i] = days[i][:1] + strings.ToLower(days[i][1:3])
			}
		}
		bits = append(bits, strings.Join(days, ","))
	}
	if r.StartTime != nil || r.EndTime != nil {
		start, end := "00:00", "24:00"
		if r.StartTime != nil {
			start = *r.StartTime
		}
		if r.EndTime != nil {
			end = *r.EndTime
		}
		bits = append(bits, start+"-"+end)
	}
	if len(bits) == 0 {
		return ""
	}
	return " (" + strings.Join(bits, " ") + ")"
}
