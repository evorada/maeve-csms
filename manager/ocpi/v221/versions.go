// SPDX-License-Identifier: Apache-2.0

package v221

// Version221 is the OCPI version that the multi-party CPO server speaks.
const Version221 = "2.2.1"

// ModuleID is the identifier of an OCPI module.
type ModuleID string

const (
	ModuleCdrs             ModuleID = "cdrs"
	ModuleChargingProfiles ModuleID = "chargingprofiles"
	ModuleCommands         ModuleID = "commands"
	ModuleCredentials      ModuleID = "credentials"
	ModuleHubClientInfo    ModuleID = "hubclientinfo"
	ModuleLocations        ModuleID = "locations"
	ModuleSessions         ModuleID = "sessions"
	ModuleTariffs          ModuleID = "tariffs"
	ModuleTokens           ModuleID = "tokens"
	// ModuleVersions names the version information endpoints (the versions list and the
	// version details). It is not a module of the version details.
	ModuleVersions ModuleID = "versions"
)

// Functional reports whether requests of the module carry the routing headers
// (OCPI-from-* and OCPI-to-*): every module but the configuration modules (versions,
// credentials, hubclientinfo).
func (m ModuleID) Functional() bool {
	switch m {
	case ModuleVersions, ModuleCredentials, ModuleHubClientInfo:
		return false
	}
	return true
}

// InterfaceRole is the role of an endpoint of a module.
type InterfaceRole string

const (
	InterfaceRoleSender   InterfaceRole = "SENDER"
	InterfaceRoleReceiver InterfaceRole = "RECEIVER"
)

// Version is an entry of the versions list.
type Version struct {
	Version string `json:"version"`
	Url     string `json:"url"`
}

// VersionDetail lists the endpoints of a version.
type VersionDetail struct {
	Version   string     `json:"version"`
	Endpoints []Endpoint `json:"endpoints"`
}

// Endpoint is the URL of a module in a role.
type Endpoint struct {
	Identifier ModuleID      `json:"identifier"`
	Role       InterfaceRole `json:"role"`
	Url        string        `json:"url"`
}
