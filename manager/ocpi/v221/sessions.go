// SPDX-License-Identifier: Apache-2.0

package v221

// The objects of the Sessions module (OCPI 2.2.1, part 9).

// Session is a charging session at a location of a CPO, as the CPO sends it to the eMSP
// of its token.
type Session struct {
	CountryCode            string           `json:"country_code"`
	PartyId                string           `json:"party_id"`
	Id                     string           `json:"id"`
	StartDateTime          DateTime         `json:"start_date_time"`
	EndDateTime            *DateTime        `json:"end_date_time,omitempty"`
	Kwh                    float64          `json:"kwh"`
	CdrToken               CdrToken         `json:"cdr_token"`
	AuthMethod             AuthMethod       `json:"auth_method"`
	AuthorizationReference *string          `json:"authorization_reference,omitempty"`
	LocationId             string           `json:"location_id"`
	EvseUid                string           `json:"evse_uid"`
	ConnectorId            string           `json:"connector_id"`
	MeterId                *string          `json:"meter_id,omitempty"`
	Currency               string           `json:"currency"`
	ChargingPeriods        []ChargingPeriod `json:"charging_periods,omitempty"`
	TotalCost              *Price           `json:"total_cost,omitempty"`
	Status                 SessionStatus    `json:"status"`
	LastUpdated            DateTime         `json:"last_updated"`
}

// SessionPatch is what a PATCH of a session that runs sends: the fields that change while
// it charges. The charging periods only travel with a PUT of the whole session.
type SessionPatch struct {
	Kwh         float64       `json:"kwh"`
	TotalCost   *Price        `json:"total_cost,omitempty"`
	Status      SessionStatus `json:"status"`
	EndDateTime *DateTime     `json:"end_date_time,omitempty"`
	LastUpdated DateTime      `json:"last_updated"`
}

// CdrToken names the token of a session or of a CDR.
type CdrToken struct {
	CountryCode string    `json:"country_code"`
	PartyId     string    `json:"party_id"`
	Uid         string    `json:"uid"`
	Type        TokenType `json:"type"`
	ContractId  string    `json:"contract_id"`
}

// AuthMethod is how a session was authorized.
type AuthMethod string

const (
	AuthMethodAuthRequest AuthMethod = "AUTH_REQUEST"
	AuthMethodCommand     AuthMethod = "COMMAND"
	AuthMethodWhitelist   AuthMethod = "WHITELIST"
)

// SessionStatus is the state of a session.
type SessionStatus string

const (
	SessionStatusActive      SessionStatus = "ACTIVE"
	SessionStatusCompleted   SessionStatus = "COMPLETED"
	SessionStatusInvalid     SessionStatus = "INVALID"
	SessionStatusPending     SessionStatus = "PENDING"
	SessionStatusReservation SessionStatus = "RESERVATION"
)

// ChargingPeriod is a part of a session during which the same prices applied.
type ChargingPeriod struct {
	StartDateTime DateTime       `json:"start_date_time"`
	Dimensions    []CdrDimension `json:"dimensions"`
	TariffId      *string        `json:"tariff_id,omitempty"`
}

// CdrDimension is a measured fact of a charging period.
type CdrDimension struct {
	Type   CdrDimensionType `json:"type"`
	Volume float64          `json:"volume"`
}

// CdrDimensionType is what a CdrDimension measures.
type CdrDimensionType string

const (
	CdrDimensionCurrent         CdrDimensionType = "CURRENT"
	CdrDimensionEnergy          CdrDimensionType = "ENERGY"
	CdrDimensionEnergyExport    CdrDimensionType = "ENERGY_EXPORT"
	CdrDimensionEnergyImport    CdrDimensionType = "ENERGY_IMPORT"
	CdrDimensionMaxCurrent      CdrDimensionType = "MAX_CURRENT"
	CdrDimensionMinCurrent      CdrDimensionType = "MIN_CURRENT"
	CdrDimensionMaxPower        CdrDimensionType = "MAX_POWER"
	CdrDimensionMinPower        CdrDimensionType = "MIN_POWER"
	CdrDimensionParkingTime     CdrDimensionType = "PARKING_TIME"
	CdrDimensionPower           CdrDimensionType = "POWER"
	CdrDimensionReservationTime CdrDimensionType = "RESERVATION_TIME"
	CdrDimensionStateOfCharge   CdrDimensionType = "STATE_OF_CHARGE"
	CdrDimensionTime            CdrDimensionType = "TIME"
)

// Price is an amount without and, when known, with VAT.
type Price struct {
	ExclVat float64  `json:"excl_vat"`
	InclVat *float64 `json:"incl_vat,omitempty"`
}

// ChargingPreferences are what a driver asks of the charging of a session.
type ChargingPreferences struct {
	ProfileType      ProfileType `json:"profile_type"`
	DepartureTime    *DateTime   `json:"departure_time,omitempty"`
	EnergyNeed       *float64    `json:"energy_need,omitempty"`
	DischargeAllowed *bool       `json:"discharge_allowed,omitempty"`
}

// ChargingPreferencesResponse is the answer of the CPO to charging preferences.
type ChargingPreferencesResponse string

const (
	ChargingPreferencesAccepted                ChargingPreferencesResponse = "ACCEPTED"
	ChargingPreferencesDepartureRequired       ChargingPreferencesResponse = "DEPARTURE_REQUIRED"
	ChargingPreferencesEnergyNeedRequired      ChargingPreferencesResponse = "ENERGY_NEED_REQUIRED"
	ChargingPreferencesNotPossible             ChargingPreferencesResponse = "NOT_POSSIBLE"
	ChargingPreferencesProfileTypeNotSupported ChargingPreferencesResponse = "PROFILE_TYPE_NOT_SUPPORTED"
)
