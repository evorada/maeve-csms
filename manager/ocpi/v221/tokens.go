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

// LocationReferences names the location, and possibly its EVSEs, that a token is to be
// authorized for.
type LocationReferences struct {
	LocationId string   `json:"location_id"`
	EvseUids   []string `json:"evse_uids,omitempty"`
}

// AuthorizationInfo is the answer of an eMSP to a real-time authorization.
type AuthorizationInfo struct {
	Allowed                AllowedType         `json:"allowed"`
	Token                  Token               `json:"token"`
	Location               *LocationReferences `json:"location,omitempty"`
	AuthorizationReference *string             `json:"authorization_reference,omitempty"`
	Info                   *DisplayText        `json:"info,omitempty"`
}

// AllowedType says whether an eMSP lets a token charge.
type AllowedType string

const (
	AllowedTypeAllowed    AllowedType = "ALLOWED"
	AllowedTypeBlocked    AllowedType = "BLOCKED"
	AllowedTypeExpired    AllowedType = "EXPIRED"
	AllowedTypeNoCredit   AllowedType = "NO_CREDIT"
	AllowedTypeNotAllowed AllowedType = "NOT_ALLOWED"
)
