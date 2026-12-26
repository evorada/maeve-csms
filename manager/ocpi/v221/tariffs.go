// SPDX-License-Identifier: Apache-2.0

package v221

// The objects of the Tariffs module (OCPI 2.2.1, part 11).

// Tariff is a tariff of a CPO.
type Tariff struct {
	CountryCode   string          `json:"country_code"`
	PartyId       string          `json:"party_id"`
	Id            string          `json:"id"`
	Currency      string          `json:"currency"`
	Type          *TariffType     `json:"type,omitempty"`
	TariffAltText []DisplayText   `json:"tariff_alt_text,omitempty"`
	TariffAltUrl  *string         `json:"tariff_alt_url,omitempty"`
	MinPrice      *Price          `json:"min_price,omitempty"`
	MaxPrice      *Price          `json:"max_price,omitempty"`
	Elements      []TariffElement `json:"elements"`
	StartDateTime *DateTime       `json:"start_date_time,omitempty"`
	EndDateTime   *DateTime       `json:"end_date_time,omitempty"`
	EnergyMix     *EnergyMix      `json:"energy_mix,omitempty"`
	LastUpdated   DateTime        `json:"last_updated"`
}

// TariffType is what a tariff is for.
type TariffType string

const (
	TariffTypeAdHocPayment TariffType = "AD_HOC_PAYMENT"
	TariffTypeProfileCheap TariffType = "PROFILE_CHEAP"
	TariffTypeProfileFast  TariffType = "PROFILE_FAST"
	TariffTypeProfileGreen TariffType = "PROFILE_GREEN"
	TariffTypeRegular      TariffType = "REGULAR"
)

// TariffElement is a group of prices that applies under its restrictions.
type TariffElement struct {
	PriceComponents []PriceComponent    `json:"price_components"`
	Restrictions    *TariffRestrictions `json:"restrictions,omitempty"`
}

// PriceComponent is the price of one dimension of a session.
type PriceComponent struct {
	Type     TariffDimensionType `json:"type"`
	Price    float64             `json:"price"`
	Vat      *float64            `json:"vat,omitempty"`
	StepSize int                 `json:"step_size"`
}

// TariffDimensionType is what a price component charges for.
type TariffDimensionType string

const (
	TariffDimensionEnergy      TariffDimensionType = "ENERGY"
	TariffDimensionFlat        TariffDimensionType = "FLAT"
	TariffDimensionParkingTime TariffDimensionType = "PARKING_TIME"
	TariffDimensionTime        TariffDimensionType = "TIME"
)

// TariffRestrictions say when a tariff element applies.
type TariffRestrictions struct {
	StartTime   *string                     `json:"start_time,omitempty"`
	EndTime     *string                     `json:"end_time,omitempty"`
	StartDate   *string                     `json:"start_date,omitempty"`
	EndDate     *string                     `json:"end_date,omitempty"`
	MinKwh      *float64                    `json:"min_kwh,omitempty"`
	MaxKwh      *float64                    `json:"max_kwh,omitempty"`
	MinCurrent  *float64                    `json:"min_current,omitempty"`
	MaxCurrent  *float64                    `json:"max_current,omitempty"`
	MinPower    *float64                    `json:"min_power,omitempty"`
	MaxPower    *float64                    `json:"max_power,omitempty"`
	MinDuration *int                        `json:"min_duration,omitempty"`
	MaxDuration *int                        `json:"max_duration,omitempty"`
	DayOfWeek   []DayOfWeek                 `json:"day_of_week,omitempty"`
	Reservation *ReservationRestrictionType `json:"reservation,omitempty"`
}

// DayOfWeek is a day of the week, "MONDAY" to "SUNDAY".
type DayOfWeek string

// ReservationRestrictionType is "RESERVATION" or "RESERVATION_EXPIRES".
type ReservationRestrictionType string
