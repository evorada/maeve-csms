// SPDX-License-Identifier: Apache-2.0

package tariffs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"golang.org/x/exp/slog"

	"github.com/thoughtworks/maeve-csms/manager/money"
	"github.com/thoughtworks/maeve-csms/manager/ocpi/v221"
	"github.com/thoughtworks/maeve-csms/manager/store"
)

const (
	// noteLanguage is the language of the notes that RenderOcpiTariff writes about what
	// OCPI cannot say.
	noteLanguage = "en"
	// maxAltTextLength is the most characters of an OCPI DisplayText.
	maxAltTextLength = 512
	// idleDetectionNote is the note about the idle detection settings of a tariff.
	idleDetectionNote = "Idle time starts when the vehicle draws almost no power."
)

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
//     English text of the tariff, or is a text of its own when the tariff has none or the
//     two together are longer than OCPI allows.
//   - The price of a component with a price per step is its price per hour, which is
//     stored with it, with its step size.
//   - The idle detection settings are left out. When the tariff charges parking time, the
//     alternative text says in English when idle time starts.
//
// The id of the tariff is its OCPI id, and last_updated is when the version was made.
// The amounts have the 4 decimals of the stored ones. An energy mix that is not one of
// OCPI is left out: the prices are needed without it too.
func RenderOcpiTariff(t *store.Tariff, v *store.TariffVersion, countryCode, partyId string) (*v221.Tariff, error) {
	if t == nil || v == nil {
		return nil, errors.New("render OCPI tariff: a tariff and a version of it are required")
	}
	out := &v221.Tariff{
		CountryCode:  countryCode,
		PartyId:      partyId,
		Id:           t.OcpiId,
		Currency:     v.Currency,
		Elements:     []v221.TariffElement{},
		TariffAltUrl: v.AltUrl,
		MinPrice:     ocpiPrice(v.MinPrice),
		MaxPrice:     ocpiPrice(v.MaxPrice),
		LastUpdated:  ocpiDateTime(v.CreatedAt),
	}
	if v.Type != nil {
		tariffType := v221.TariffType(*v.Type)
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
		mix := new(v221.EnergyMix)
		if err := json.Unmarshal(v.EnergyMix, mix); err != nil {
			slog.Warn("a tariff is rendered without its energy mix, which is not one of OCPI", "tariff", t.Id, "version", v.Version, "err", err)
		} else {
			out.EnergyMix = mix
		}
	}

	// the grace period of the parking time is one for the whole tariff: the first
	// component of the dimension says which
	var parkingGrace *int
	for _, element := range v.Elements {
		var components, timed []v221.PriceComponent
		var timeGrace int
		for _, component := range element.PriceComponents {
			rendered := v221.PriceComponent{
				Type:     v221.TariffDimensionType(component.Type),
				Price:    ocpiAmount(component.Price),
				StepSize: int(component.StepSize),
			}
			if component.Vat != nil {
				vat := float64(*component.Vat) / 100
				rendered.Vat = &vat
			}
			grace := 0
			if component.GracePeriodS != nil {
				grace = int(*component.GracePeriodS)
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
				components = []v221.PriceComponent{}
			}
			out.Elements = append(out.Elements, v221.TariffElement{PriceComponents: components, Restrictions: restrictions})
		}
		if len(timed) > 0 {
			// its own copy of the restrictions, with the grace period
			graced := ocpiRestrictions(element.Restrictions)
			if graced == nil {
				graced = &v221.TariffRestrictions{}
			}
			if graced.MinDuration == nil || *graced.MinDuration < timeGrace {
				graced.MinDuration = &timeGrace
			}
			out.Elements = append(out.Elements, v221.TariffElement{PriceComponents: timed, Restrictions: graced})
		}
	}

	for _, text := range v.AltText {
		out.TariffAltText = append(out.TariffAltText, v221.DisplayText{Language: text.Language, Text: text.Text})
	}
	var notes []string
	if parkingGrace != nil && *parkingGrace > 0 {
		notes = append(notes, parkingGraceText(*parkingGrace))
	}
	if parkingGrace != nil && v.IdleDetection != nil {
		notes = append(notes, idleDetectionNote)
	}
	if len(notes) > 0 {
		out.TariffAltText = withNote(out.TariffAltText, strings.Join(notes, " "))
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

// withNote returns the alternative texts of a tariff with the note: at the end of its
// English text, or as an English text of its own when it has none or has no room for it.
func withNote(texts []v221.DisplayText, note string) []v221.DisplayText {
	for i := range texts {
		joined := strings.TrimSpace(texts[i].Text + " " + note)
		if texts[i].Language == noteLanguage && utf8.RuneCountInString(joined) <= maxAltTextLength {
			texts[i].Text = joined
			return texts
		}
	}
	return append(texts, v221.DisplayText{Language: noteLanguage, Text: note})
}

// parkingGraceText says how long a session may stay after it stopped charging before the
// parking time is charged: in minutes, or in seconds when it is no whole number of
// minutes.
func parkingGraceText(graceS int) string {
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

func ocpiRestrictions(r *store.TariffRestrictions) *v221.TariffRestrictions {
	if r == nil {
		return nil
	}
	out := &v221.TariffRestrictions{
		StartTime:   r.StartTime,
		EndTime:     r.EndTime,
		StartDate:   r.StartDate,
		EndDate:     r.EndDate,
		MinKwh:      r.MinKwh,
		MaxKwh:      r.MaxKwh,
		MinCurrent:  r.MinCurrent,
		MaxCurrent:  r.MaxCurrent,
		MinPower:    r.MinPower,
		MaxPower:    r.MaxPower,
		MinDuration: ocpiSeconds(r.MinDuration),
		MaxDuration: ocpiSeconds(r.MaxDuration),
	}
	for _, day := range r.DayOfWeek {
		out.DayOfWeek = append(out.DayOfWeek, v221.DayOfWeek(day))
	}
	if r.Reservation != nil {
		reservation := v221.ReservationRestrictionType(*r.Reservation)
		out.Reservation = &reservation
	}
	return out
}

func ocpiPrice(price *money.Price) *v221.Price {
	if price == nil {
		return nil
	}
	inclVat := ocpiAmount(price.InclVat)
	return &v221.Price{ExclVat: ocpiAmount(price.ExclVat), InclVat: &inclVat}
}

// ocpiAmount returns an amount as the OCPI number that is written with the same decimals.
func ocpiAmount(amount money.Amount) float64 {
	return float64(amount) / 10000
}

func ocpiSeconds(value *int32) *int {
	if value == nil {
		return nil
	}
	seconds := int(*value)
	return &seconds
}

// ocpiDateTime returns a time as an OCPI DateTime: UTC, to the second.
func ocpiDateTime(t time.Time) v221.DateTime {
	return v221.DateTime{Time: t.UTC().Truncate(time.Second)}
}
