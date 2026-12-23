// SPDX-License-Identifier: Apache-2.0

// Package tokens has the tokens of the eMSPs of multi-party OCPI: it pulls their lists
// from the peers and authorizes the drivers who present one at a charge station. What it
// logs names the connection and the eMSP, never the uid or the contract of a driver.
package tokens

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/thoughtworks/maeve-csms/manager/ocpi/v221"
	"github.com/thoughtworks/maeve-csms/manager/store"
)

// maxEnergyContractLength is the most characters of the texts of an EnergyContract.
const maxEnergyContractLength = 64

// Decode reads a Token object of a peer; FromPeer checks its fields.
func Decode(data []byte) (*v221.Token, error) {
	token := new(v221.Token)
	// a token without valid must not become one that is not valid
	var required struct {
		Valid *bool `json:"valid"`
	}
	if json.Unmarshal(data, token) != nil || json.Unmarshal(data, &required) != nil {
		return nil, errors.New("it is not a Token object")
	}
	if required.Valid == nil {
		return nil, errors.New("valid is missing")
	}
	return token, nil
}

// FromPeer returns the token as the store keeps it, for the connection that it arrived
// on. The error says what is wrong with a token that is not valid, without its uid.
func FromPeer(conn *store.OcpiConnection, t *v221.Token) (*store.OcpiToken, error) {
	stored := &store.OcpiToken{
		OrgId: conn.OrgId, PartyRef: conn.PartyRef, ConnectionId: conn.Id,
		CountryCode: strings.ToUpper(t.CountryCode), PartyId: strings.ToUpper(t.PartyId), Uid: t.Uid, Type: string(t.Type),
		ContractId: t.ContractId, VisualNumber: t.VisualNumber, Issuer: t.Issuer, GroupId: t.GroupId, Valid: t.Valid,
		Whitelist: string(t.Whitelist), Language: t.Language, DefaultProfileType: (*string)(t.DefaultProfileType),
		LastUpdated: t.LastUpdated.Time,
	}
	if c := t.EnergyContract; c != nil {
		if c.SupplierName == "" || utf8.RuneCountInString(c.SupplierName) > maxEnergyContractLength ||
			(c.ContractId != nil && utf8.RuneCountInString(*c.ContractId) > maxEnergyContractLength) ||
			strings.ContainsRune(c.SupplierName, 0) || (c.ContractId != nil && strings.ContainsRune(*c.ContractId, 0)) {
			return nil, errors.New("energy_contract: supplier_name must have 1 and both texts at most 64 characters")
		}
		data, err := json.Marshal(c)
		if err != nil {
			return nil, fmt.Errorf("energy_contract: %w", err)
		}
		stored.EnergyContract = data
	}
	if err := store.CheckOcpiToken(stored); err != nil {
		return nil, err
	}
	return stored, nil
}

// ToOcpi returns the stored token as the eMSP sent it.
func ToOcpi(t *store.OcpiToken) (*v221.Token, error) {
	token := &v221.Token{
		CountryCode: t.CountryCode, PartyId: t.PartyId, Uid: t.Uid, Type: v221.TokenType(t.Type), ContractId: t.ContractId,
		VisualNumber: t.VisualNumber, Issuer: t.Issuer, GroupId: t.GroupId, Valid: t.Valid,
		Whitelist: v221.WhitelistType(t.Whitelist), Language: t.Language,
		DefaultProfileType: (*v221.ProfileType)(t.DefaultProfileType), LastUpdated: v221.DateTime{Time: t.LastUpdated},
	}
	if len(t.EnergyContract) > 0 {
		if err := json.Unmarshal(t.EnergyContract, &token.EnergyContract); err != nil {
			return nil, fmt.Errorf("the energy contract of a token of %s%s: %w", t.CountryCode, t.PartyId, err)
		}
	}
	return token, nil
}

// Offered reports whether the peer of the connection has tokens to ask for: a tokens
// module as SENDER that is not disabled.
func Offered(conn *store.OcpiConnection) bool {
	_, ok := endpoint(conn)
	return ok
}

func endpoint(conn *store.OcpiConnection) (string, bool) {
	if !conn.ModuleEnabled(string(v221.ModuleTokens)) {
		return "", false
	}
	return conn.Endpoint(string(v221.ModuleTokens), string(v221.InterfaceRoleSender))
}
