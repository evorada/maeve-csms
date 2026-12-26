// SPDX-License-Identifier: Apache-2.0

package v221

// The objects of the Locations module (OCPI 2.2.1, part 8).

// Location is a location of a CPO with its EVSEs.
type Location struct {
	CountryCode        string                  `json:"country_code"`
	PartyId            string                  `json:"party_id"`
	Id                 string                  `json:"id"`
	Publish            bool                    `json:"publish"`
	PublishAllowedTo   []PublishTokenType      `json:"publish_allowed_to,omitempty"`
	Name               *string                 `json:"name,omitempty"`
	Address            string                  `json:"address"`
	City               string                  `json:"city"`
	PostalCode         *string                 `json:"postal_code,omitempty"`
	State              *string                 `json:"state,omitempty"`
	Country            string                  `json:"country"`
	Coordinates        GeoLocation             `json:"coordinates"`
	RelatedLocations   []AdditionalGeoLocation `json:"related_locations,omitempty"`
	ParkingType        *ParkingType            `json:"parking_type,omitempty"`
	Evses              []EVSE                  `json:"evses,omitempty"`
	Directions         []DisplayText           `json:"directions,omitempty"`
	Operator           *BusinessDetails        `json:"operator,omitempty"`
	Suboperator        *BusinessDetails        `json:"suboperator,omitempty"`
	Owner              *BusinessDetails        `json:"owner,omitempty"`
	Facilities         []Facility              `json:"facilities,omitempty"`
	TimeZone           string                  `json:"time_zone"`
	OpeningTimes       *Hours                  `json:"opening_times,omitempty"`
	ChargingWhenClosed *bool                   `json:"charging_when_closed,omitempty"`
	Images             []Image                 `json:"images,omitempty"`
	EnergyMix          *EnergyMix              `json:"energy_mix,omitempty"`
	LastUpdated        DateTime                `json:"last_updated"`
}

// PublishTokenType names a token that may see a location that is not published.
type PublishTokenType struct {
	Uid          *string    `json:"uid,omitempty"`
	Type         *TokenType `json:"type,omitempty"`
	VisualNumber *string    `json:"visual_number,omitempty"`
	Issuer       *string    `json:"issuer,omitempty"`
	GroupId      *string    `json:"group_id,omitempty"`
}

// TokenType is the type of a token.
type TokenType string

const (
	TokenTypeAdHocUser TokenType = "AD_HOC_USER" // #nosec G101 -- the name of an OCPI token type, not a credential
	TokenTypeAppUser   TokenType = "APP_USER"
	TokenTypeOther     TokenType = "OTHER"
	TokenTypeRFID      TokenType = "RFID"
)

// GeoLocation is a point: decimal degrees as strings, e.g. "51.047599".
type GeoLocation struct {
	Latitude  string `json:"latitude"`
	Longitude string `json:"longitude"`
}

// AdditionalGeoLocation is a point related to a location, such as an entrance.
type AdditionalGeoLocation struct {
	Latitude  string       `json:"latitude"`
	Longitude string       `json:"longitude"`
	Name      *DisplayText `json:"name,omitempty"`
}

// EVSE is an EVSE of a location.
type EVSE struct {
	Uid                 string               `json:"uid"`
	EvseId              *string              `json:"evse_id,omitempty"`
	Status              Status               `json:"status"`
	StatusSchedule      []StatusSchedule     `json:"status_schedule,omitempty"`
	Capabilities        []Capability         `json:"capabilities,omitempty"`
	Connectors          []Connector          `json:"connectors"`
	FloorLevel          *string              `json:"floor_level,omitempty"`
	Coordinates         *GeoLocation         `json:"coordinates,omitempty"`
	PhysicalReference   *string              `json:"physical_reference,omitempty"`
	Directions          []DisplayText        `json:"directions,omitempty"`
	ParkingRestrictions []ParkingRestriction `json:"parking_restrictions,omitempty"`
	Images              []Image              `json:"images,omitempty"`
	LastUpdated         DateTime             `json:"last_updated"`
}

// EVSEStatusPatch is the body of a PATCH of an EVSE that changed its status.
type EVSEStatusPatch struct {
	Status      Status   `json:"status"`
	LastUpdated DateTime `json:"last_updated"`
}

// StatusSchedule is a planned status of an EVSE.
type StatusSchedule struct {
	PeriodBegin DateTime  `json:"period_begin"`
	PeriodEnd   *DateTime `json:"period_end,omitempty"`
	Status      Status    `json:"status"`
}

// Connector is a connector of an EVSE.
type Connector struct {
	Id                 string          `json:"id"`
	Standard           ConnectorType   `json:"standard"`
	Format             ConnectorFormat `json:"format"`
	PowerType          PowerType       `json:"power_type"`
	MaxVoltage         int             `json:"max_voltage"`
	MaxAmperage        int             `json:"max_amperage"`
	MaxElectricPower   *int            `json:"max_electric_power,omitempty"`
	TariffIds          []string        `json:"tariff_ids,omitempty"`
	TermsAndConditions *string         `json:"terms_and_conditions,omitempty"`
	LastUpdated        DateTime        `json:"last_updated"`
}

// Hours are the opening times of a location.
type Hours struct {
	TwentyFourSeven     bool                `json:"twentyfourseven"`
	RegularHours        []RegularHours      `json:"regular_hours,omitempty"`
	ExceptionalOpenings []ExceptionalPeriod `json:"exceptional_openings,omitempty"`
	ExceptionalClosings []ExceptionalPeriod `json:"exceptional_closings,omitempty"`
}

// RegularHours is an opening period of a weekday (1 = Monday ... 7 = Sunday), in the
// local time of the location ("HH:MM").
type RegularHours struct {
	Weekday     int    `json:"weekday"`
	PeriodBegin string `json:"period_begin"`
	PeriodEnd   string `json:"period_end"`
}

// ExceptionalPeriod is a period in which a location is open or closed against its
// regular hours.
type ExceptionalPeriod struct {
	PeriodBegin DateTime `json:"period_begin"`
	PeriodEnd   DateTime `json:"period_end"`
}

// EnergyMix is the energy that a location supplies.
type EnergyMix struct {
	IsGreenEnergy     bool                  `json:"is_green_energy"`
	EnergySources     []EnergySource        `json:"energy_sources,omitempty"`
	EnvironImpact     []EnvironmentalImpact `json:"environ_impact,omitempty"`
	SupplierName      *string               `json:"supplier_name,omitempty"`
	EnergyProductName *string               `json:"energy_product_name,omitempty"`
}

// EnergySource is the share of a source in an energy mix.
type EnergySource struct {
	Source     string  `json:"source"`
	Percentage float64 `json:"percentage"`
}

// EnvironmentalImpact is the impact of an energy mix, in g/kWh.
type EnvironmentalImpact struct {
	Category string  `json:"category"`
	Amount   float64 `json:"amount"`
}

// Status is the status of an EVSE.
type Status string

const (
	StatusAvailable   Status = "AVAILABLE"
	StatusBlocked     Status = "BLOCKED"
	StatusCharging    Status = "CHARGING"
	StatusInoperative Status = "INOPERATIVE"
	StatusOutOfOrder  Status = "OUTOFORDER"
	StatusPlanned     Status = "PLANNED"
	StatusRemoved     Status = "REMOVED"
	StatusReserved    Status = "RESERVED"
	StatusUnknown     Status = "UNKNOWN"
)

// Capability is what an EVSE can do.
type Capability string

const (
	CapabilityChargingProfileCapable        Capability = "CHARGING_PROFILE_CAPABLE"
	CapabilityChargingPreferencesCapable    Capability = "CHARGING_PREFERENCES_CAPABLE"
	CapabilityChipCardSupport               Capability = "CHIP_CARD_SUPPORT"
	CapabilityContactlessCardSupport        Capability = "CONTACTLESS_CARD_SUPPORT"
	CapabilityCreditCardPayable             Capability = "CREDIT_CARD_PAYABLE"
	CapabilityDebitCardPayable              Capability = "DEBIT_CARD_PAYABLE"
	CapabilityPEDTerminal                   Capability = "PED_TERMINAL"
	CapabilityRemoteStartStopCapable        Capability = "REMOTE_START_STOP_CAPABLE"
	CapabilityReservable                    Capability = "RESERVABLE"
	CapabilityRFIDReader                    Capability = "RFID_READER"
	CapabilityStartSessionConnectorRequired Capability = "START_SESSION_CONNECTOR_REQUIRED"
	CapabilityTokenGroupCapable             Capability = "TOKEN_GROUP_CAPABLE" // #nosec G101 -- the name of an OCPI capability, not a credential
	CapabilityUnlockCapable                 Capability = "UNLOCK_CAPABLE"
)

// ConnectorType is the standard of a connector, e.g. IEC_62196_T2. The asset model
// stores it as given, so the type takes any value.
type ConnectorType string

// ConnectorFormat says whether a connector is a socket or a cable.
type ConnectorFormat string

const (
	ConnectorFormatSocket ConnectorFormat = "SOCKET"
	ConnectorFormatCable  ConnectorFormat = "CABLE"
)

// PowerType is the kind of current of a connector.
type PowerType string

const (
	PowerTypeAC1Phase      PowerType = "AC_1_PHASE"
	PowerTypeAC2Phase      PowerType = "AC_2_PHASE"
	PowerTypeAC2PhaseSplit PowerType = "AC_2_PHASE_SPLIT"
	PowerTypeAC3Phase      PowerType = "AC_3_PHASE"
	PowerTypeDC            PowerType = "DC"
)

// ParkingType is the kind of parking of a location, e.g. ON_STREET.
type ParkingType string

// Facility is a facility at or near a location, e.g. CAFE.
type Facility string

// ParkingRestriction restricts who may park at an EVSE, e.g. EV_ONLY.
type ParkingRestriction string
