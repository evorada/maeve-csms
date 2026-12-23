// SPDX-License-Identifier: Apache-2.0

package v221

// The Token object of the Tokens module (OCPI 2.2.1, part 12), as an eMSP describes a
// token that it authorizes.

// Token is a token of an eMSP.
type Token struct {
	CountryCode        string          `json:"country_code"`
	PartyId            string          `json:"party_id"`
	Uid                string          `json:"uid"`
	Type               TokenType       `json:"type"`
	ContractId         string          `json:"contract_id"`
	VisualNumber       *string         `json:"visual_number,omitempty"`
	Issuer             string          `json:"issuer"`
	GroupId            *string         `json:"group_id,omitempty"`
	Valid              bool            `json:"valid"`
	Whitelist          WhitelistType   `json:"whitelist"`
	Language           *string         `json:"language,omitempty"`
	DefaultProfileType *ProfileType    `json:"default_profile_type,omitempty"`
	EnergyContract     *EnergyContract `json:"energy_contract,omitempty"`
	LastUpdated        DateTime        `json:"last_updated"`
}

// WhitelistType says when a token may be used without asking the eMSP.
type WhitelistType string

const (
	WhitelistAlways         WhitelistType = "ALWAYS"
	WhitelistAllowed        WhitelistType = "ALLOWED"
	WhitelistAllowedOffline WhitelistType = "ALLOWED_OFFLINE"
	WhitelistNever          WhitelistType = "NEVER"
)

// EnergyContract is the energy supplier of the driver.
type EnergyContract struct {
	SupplierName string  `json:"supplier_name"`
	ContractId   *string `json:"contract_id,omitempty"`
}

// ProfileType is the kind of smart charging that a driver prefers.
type ProfileType string

const (
	ProfileTypeCheap   ProfileType = "CHEAP"
	ProfileTypeFast    ProfileType = "FAST"
	ProfileTypeGreen   ProfileType = "GREEN"
	ProfileTypeRegular ProfileType = "REGULAR"
)

// CdrToken returns the token as a Session or a CDR names it.
func (t *Token) CdrToken() CdrToken {
	return CdrToken{CountryCode: t.CountryCode, PartyId: t.PartyId, Uid: t.Uid, Type: t.Type, ContractId: t.ContractId}
}
