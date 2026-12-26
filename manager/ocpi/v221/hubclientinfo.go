// SPDX-License-Identifier: Apache-2.0

package v221

// The ClientInfo object of the HubClientInfo module (OCPI 2.2.1, part 15).

// ClientInfo is a party that is connected to a hub, in one of its roles.
type ClientInfo struct {
	PartyId     string           `json:"party_id"`
	CountryCode string           `json:"country_code"`
	Role        Role             `json:"role"`
	Status      ConnectionStatus `json:"status"`
	LastUpdated DateTime         `json:"last_updated"`
}

// ConnectionStatus is the state of the connection of a party to a hub.
type ConnectionStatus string

const (
	ConnectionStatusConnected ConnectionStatus = "CONNECTED"
	ConnectionStatusOffline   ConnectionStatus = "OFFLINE"
	ConnectionStatusPlanned   ConnectionStatus = "PLANNED"
	ConnectionStatusSuspended ConnectionStatus = "SUSPENDED"
)
