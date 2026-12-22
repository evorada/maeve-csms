// SPDX-License-Identifier: Apache-2.0

package v221

// Role is the role of a party.
type Role string

const (
	RoleCPO   Role = "CPO"
	RoleEMSP  Role = "EMSP"
	RoleHUB   Role = "HUB"
	RoleNAP   Role = "NAP"
	RoleNSP   Role = "NSP"
	RoleOTHER Role = "OTHER"
	RoleSCSP  Role = "SCSP"
)

// Credentials is the object of the credentials module.
type Credentials struct {
	Token string            `json:"token"`
	Url   string            `json:"url"`
	Roles []CredentialsRole `json:"roles"`
}

// CredentialsRole is a role of the party that sends the credentials.
type CredentialsRole struct {
	Role            Role            `json:"role"`
	BusinessDetails BusinessDetails `json:"business_details"`
	PartyId         string          `json:"party_id"`
	CountryCode     string          `json:"country_code"`
}

// BusinessDetails describes the business behind a party.
type BusinessDetails struct {
	Name    string `json:"name"`
	Website string `json:"website,omitempty"`
	Logo    *Image `json:"logo,omitempty"`
}

// Image is a picture, e.g. the logo of a party.
type Image struct {
	Url       string `json:"url"`
	Thumbnail string `json:"thumbnail,omitempty"`
	Category  string `json:"category"`
	Type      string `json:"type"`
	Width     int    `json:"width,omitempty"`
	Height    int    `json:"height,omitempty"`
}
