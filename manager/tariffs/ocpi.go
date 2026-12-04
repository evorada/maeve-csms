// SPDX-License-Identifier: Apache-2.0

package tariffs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/thoughtworks/maeve-csms/manager/money"
	"github.com/thoughtworks/maeve-csms/manager/ocpi"
	"github.com/thoughtworks/maeve-csms/manager/store"
)

// parkingGraceLanguage is the language of the text that RenderOcpiTariff writes about
// the grace period of the parking time.
const parkingGraceLanguage = "en"

// RenderOcpiTariff renders a version of a tariff as the OCPI Tariff of the party with
// the country code and the party id. OCPI has no field for the extensions of a tariff
// version, so they are rendered as what OCPI can say:
//
//   - The grace period of the charging time (TIME) becomes the restriction min_duration of
//     the element of the TIME component: the higher of the grace period and the
//     min_duration that the element has. A session charges from its start, so the two
//     say the same. A restriction holds for every component of its element: when the
//     element has other components, the TIME component is moved into an element of its
//     own, which follows it and has its restrictions.
//   - The grace period of the parking time (PARKING_TIME) starts when the session stops
//     charging, which no restriction of OCPI can say. The component is rendered without
//     it, and the alternative text of the tariff says it in English: it is added to the
//     English text of the tariff, or is a text of its own when the tariff has none.
//   - The price of a component with a price per step is its price per hour, which is
//     stored with it, with its step size.
//   - The idle detection settings are left out.
//
// The id of the tariff is its OCPI id, and last_updated is when the version was made.
// The amounts have the 4 decimals of the stored ones, as far as the numbers of the
// generated OCPI types hold them.
func RenderOcpiTariff(t *store.Tariff, v *store.TariffVersion, countryCode, partyId string) (*ocpi.Tariff, error) {
	if t == nil || v == nil {
		return nil, errors.New("render OCPI tariff: a tariff and a version of it are required")
	}
	out := &ocpi.Tariff{
		CountryCode:  countryCode,
		PartyId:      partyId,
		Id:           t.OcpiId,
		Currency:     v.Currency,
		Elements:     []ocpi.TariffElement{},
		TariffAltUrl: v.AltUrl,
		MinPrice:     ocpiPrice(v.MinPrice),
		MaxPrice:     ocpiPrice(v.MaxPrice),
		LastUpdated:  ocpiDateTime(v.CreatedAt),
	}
	if v.Type != nil {
		tariffType := ocpi.TariffType(*v.Type)
		out.Type = &tariffType
	}
	if v.StartDateTime != nil {
		start := ocpiDateTime(*v.StartDateTime)
		out.StartDateTime = &start
	}
	if v.EndDateTime != nil {
		end := ocpiDateTime(*v.EndDateTime)
		out.EndDateTime = &end
	}
	if len(v.EnergyMix) > 0 {
		mix := new(ocpi.EnergyMix)
		if err := json.Unmarshal(v.EnergyMix, mix); err != nil {
			return nil, fmt.Errorf("render OCPI tariff %s: energy mix: %w", t.Id, err)
		}
		out.EnergyMix = mix
	}

	// the grace period of the parking time is one for the whole tariff: the first
	// component of the dimension says which
	var parkingGrace *int32
	for _, element := range v.Elements {
		var components, timed []ocpi.PriceComponent
		var timeGrace int32
		for _, component := range element.PriceComponents {
			rendered := ocpi.PriceComponent{
				Type:     ocpi.PriceComponentType(component.Type),
				Price:    ocpiAmount(component.Price),
				StepSize: component.StepSize,
			}
			if component.Vat != nil {
				vat := float32(float64(*component.Vat) / 100)
				rendered.Vat = &vat
			}
			grace := int32(0)
			if component.GracePeriodS != nil {
				grace = *component.GracePeriodS
			}
			switch {
			case component.Type == store.PriceComponentTime && grace > 0:
				timed = append(timed, rendered)
				timeGrace = grace
				continue
			case component.Type == store.PriceComponentParkingTime && parkingGrace == nil:
				parkingGrace = &grace
			}
			components = append(components, rendered)
		}

		restrictions := ocpiRestrictions(element.Restrictions)
		if len(components) > 0 || len(timed) == 0 {
			if components == nil {
				components = []ocpi.PriceComponent{}
			}
			out.Elements = append(out.Elements, ocpi.TariffElement{PriceComponents: components, Restrictions: restrictions})
		}
		if len(timed) > 0 {
			// its own copy of the restrictions, with the grace period
			graced := ocpiRestrictions(element.Restrictions)
			if graced == nil {
				graced = &ocpi.TariffRestrictions{}
			}
			if graced.MinDuration == nil || *graced.MinDuration < timeGrace {
				graced.MinDuration = &timeGrace
			}
			out.Elements = append(out.Elements, ocpi.TariffElement{PriceComponents: timed, Restrictions: graced})
		}
	}

	texts := make([]ocpi.DisplayText, len(v.AltText))
	for i, text := range v.AltText {
		texts[i] = ocpi.DisplayText{Language: text.Language, Text: text.Text}
	}
	if parkingGrace != nil && *parkingGrace > 0 {
		texts = withParkingGrace(texts, *parkingGrace)
	}
	if len(texts) > 0 {
		out.TariffAltText = &texts
	}
	return out, nil
}

// OcpiIds returns what gives the OCPI ids of the tariffs that a connector refers to, for
// the tariff_ids of the connector in an OCPI Location: the ids in the order of the
// references. A reference to a tariff that does not exist, or that is deleted, gives no
// id: a connector is not published with a tariff that is not in use.
func OcpiIds(tariffs store.TariffStore) func(ctx context.Context, tariffRefs []string) ([]string, error) {
	return func(ctx context.Context, tariffRefs []string) ([]string, error) {
		ids := make([]string, 0, len(tariffRefs))
		for _, ref := range tariffRefs {
			tariff, err := tariffs.LookupTariff(ctx, ref)
			if err != nil {
				return nil, fmt.Errorf("look up tariff %s: %w", ref, err)
			}
			if tariff != nil && tariff.DeletedAt == nil {
				ids = append(ids, tariff.OcpiId)
			}
		}
		return ids, nil
	}
}

// withParkingGrace returns the alternative texts of a tariff with the sentence about the
// grace period of its parking time: at the end of its English text, or as an English text
// when it has none.
func withParkingGrace(texts []ocpi.DisplayText, graceS int32) []ocpi.DisplayText {
	sentence := parkingGraceText(graceS)
	for i := range texts {
		if texts[i].Language == parkingGraceLanguage {
			if texts[i].Text != "" {
				sentence = texts[i].Text + " " + sentence
			}
			texts[i].Text = sentence
			return texts
		}
	}
	return append(texts, ocpi.DisplayText{Language: parkingGraceLanguage, Text: sentence})
}

// parkingGraceText says how long a session may stay after it stopped charging before the
// parking time is charged: in minutes, or in seconds when it is no whole number of
// minutes.
func parkingGraceText(graceS int32) string {
	switch {
	case graceS == 60:
		return "The first minute of idle time after charging is free."
	case graceS%60 == 0:
		return fmt.Sprintf("The first %d minutes of idle time after charging are free.", graceS/60)
	case graceS == 1:
		return "The first second of idle time after charging is free."
	default:
		return fmt.Sprintf("The first %d seconds of idle time after charging are free.", graceS)
	}
}

func ocpiRestrictions(r *store.TariffRestrictions) *ocpi.TariffRestrictions {
	if r == nil {
		return nil
	}
	out := &ocpi.TariffRestrictions{
		StartTime:   r.StartTime,
		EndTime:     r.EndTime,
		StartDate:   r.StartDate,
		EndDate:     r.EndDate,
		MinKwh:      ocpiNumber(r.MinKwh),
		MaxKwh:      ocpiNumber(r.MaxKwh),
		MinCurrent:  ocpiNumber(r.MinCurrent),
		MaxCurrent:  ocpiNumber(r.MaxCurrent),
		MinPower:    ocpiNumber(r.MinPower),
		MaxPower:    ocpiNumber(r.MaxPower),
		MinDuration: copyOf(r.MinDuration),
		MaxDuration: copyOf(r.MaxDuration),
	}
	if len(r.DayOfWeek) > 0 {
		days := make([]ocpi.TariffRestrictionsDayOfWeek, len(r.DayOfWeek))
		for i, day := range r.DayOfWeek {
			days[i] = ocpi.TariffRestrictionsDayOfWeek(day)
		}
		out.DayOfWeek = &days
	}
	if r.Reservation != nil {
		reservation := ocpi.TariffRestrictionsReservation(*r.Reservation)
		out.Reservation = &reservation
	}
	return out
}

func ocpiPrice(price *money.Price) *ocpi.Price {
	if price == nil {
		return nil
	}
	return &ocpi.Price{ExclVat: ocpiAmount(price.ExclVat), InclVat: ocpiAmount(price.InclVat)}
}

// ocpiAmount returns an amount as the number of the generated OCPI types.
func ocpiAmount(amount money.Amount) float32 {
	value, _ := amount.Rat().Float32()
	return value
}

func ocpiNumber(value *float64) *float32 {
	if value == nil {
		return nil
	}
	number := float32(*value)
	return &number
}

func copyOf[T any](value *T) *T {
	if value == nil {
		return nil
	}
	c := *value
	return &c
}

// ocpiDateTime formats a time as an OCPI DateTime: UTC, to the second.
func ocpiDateTime(t time.Time) string {
	return t.UTC().Format(time.RFC3339)
}
