// SPDX-License-Identifier: Apache-2.0

package v221

// The objects of the CDRs module (OCPI 2.2.1, part 10). The tariffs of a CDR are not
// sent yet: they come with the Tariffs module.

// CDR is the charge detail record of a session.
type CDR struct {
	CountryCode              string           `json:"country_code"`
	PartyId                  string           `json:"party_id"`
	Id                       string           `json:"id"`
	StartDateTime            DateTime         `json:"start_date_time"`
	EndDateTime              DateTime         `json:"end_date_time"`
	SessionId                *string          `json:"session_id,omitempty"`
	CdrToken                 CdrToken         `json:"cdr_token"`
	AuthMethod               AuthMethod       `json:"auth_method"`
	AuthorizationReference   *string          `json:"authorization_reference,omitempty"`
	CdrLocation              CdrLocation      `json:"cdr_location"`
	MeterId                  *string          `json:"meter_id,omitempty"`
	Currency                 string           `json:"currency"`
	ChargingPeriods          []ChargingPeriod `json:"charging_periods"`
	SignedData               *SignedData      `json:"signed_data,omitempty"`
	TotalCost                Price            `json:"total_cost"`
	TotalFixedCost           *Price           `json:"total_fixed_cost,omitempty"`
	TotalEnergy              float64          `json:"total_energy"`
	TotalEnergyCost          *Price           `json:"total_energy_cost,omitempty"`
	TotalTime                float64          `json:"total_time"`
	TotalTimeCost            *Price           `json:"total_time_cost,omitempty"`
	TotalParkingTime         *float64         `json:"total_parking_time,omitempty"`
	TotalParkingCost         *Price           `json:"total_parking_cost,omitempty"`
	TotalReservationCost     *Price           `json:"total_reservation_cost,omitempty"`
	Remark                   *string          `json:"remark,omitempty"`
	InvoiceReferenceId       *string          `json:"invoice_reference_id,omitempty"`
	Credit                   *bool            `json:"credit,omitempty"`
	CreditReferenceId        *string          `json:"credit_reference_id,omitempty"`
	HomeChargingCompensation *bool            `json:"home_charging_compensation,omitempty"`
	LastUpdated              DateTime         `json:"last_updated"`
}

// CdrLocation is where the session of a CDR took place, as it was then.
type CdrLocation struct {
	Id                 string          `json:"id"`
	Name               *string         `json:"name,omitempty"`
	Address            string          `json:"address"`
	City               string          `json:"city"`
	PostalCode         *string         `json:"postal_code,omitempty"`
	State              *string         `json:"state,omitempty"`
	Country            string          `json:"country"`
	Coordinates        GeoLocation     `json:"coordinates"`
	EvseUid            string          `json:"evse_uid"`
	EvseId             string          `json:"evse_id"`
	ConnectorId        string          `json:"connector_id"`
	ConnectorStandard  ConnectorType   `json:"connector_standard"`
	ConnectorFormat    ConnectorFormat `json:"connector_format"`
	ConnectorPowerType PowerType       `json:"connector_power_type"`
}

// SignedData is the signed meter data of a session (not sent by this CPO).
type SignedData struct {
	EncodingMethod        string        `json:"encoding_method"`
	EncodingMethodVersion *int          `json:"encoding_method_version,omitempty"`
	PublicKey             *string       `json:"public_key,omitempty"`
	SignedValues          []SignedValue `json:"signed_values"`
	Url                   *string       `json:"url,omitempty"`
}

// SignedValue is one signed value of SignedData.
type SignedValue struct {
	Nature     string `json:"nature"`
	PlainData  string `json:"plain_data"`
	SignedData string `json:"signed_data"`
}
