// SPDX-License-Identifier: Apache-2.0

// Package sessions projects the transactions of roaming tokens as OCPI sessions and their
// CDRs as OCPI CDRs, and enqueues the pushes of both to the eMSP of the token. The
// transactions and the CDRs of the manager stay the source of truth: nothing here changes
// them or the flow of a charge station.
package sessions

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/thoughtworks/maeve-csms/manager/ocpi/v221"
	"github.com/thoughtworks/maeve-csms/manager/store"
)

// TokenResolver finds the OCPI token that an eMSP sent for a party, with the connection
// it came through (*tokens.Authorizer); nil, nil, nil when there is none that vouches for
// its sessions without an authorization.
type TokenResolver interface {
	ResolveOcpiToken(ctx context.Context, partyRef, uid string) (*v221.Token, *store.OcpiConnection, error)
}

// Attribution is the eMSP that a session of a token is for.
type Attribution struct {
	Connection             *store.OcpiConnection
	Token                  v221.Token
	AuthMethod             v221.AuthMethod
	AuthorizationReference *string
	AuthorizationId        *string
}

// Attributor finds the eMSP of the token of a session.
type Attributor struct {
	Sessions    store.OcpiSessionStore
	Connections store.OcpiConnectionStore
	// Tokens may be nil: then only the authorizations attribute sessions.
	Tokens TokenResolver
}

// Attribute returns the eMSP of the session of the token that starts at the station at
// startedAt: the newest authorization of the token there that has not expired and that no
// other session took, else the token that an eMSP sent for the party (a whitelist). nil
// when it is neither: a local token, whose session is not sent anywhere.
func (a *Attributor) Attribute(ctx context.Context, orgId, partyRef, stationKey, tokenUid string, startedAt time.Time) (*Attribution, error) {
	auth, err := a.Sessions.FindOcpiAuthorization(ctx, orgId, stationKey, tokenUid, startedAt)
	if err != nil {
		return nil, fmt.Errorf("find an authorization at %s: %w", stationKey, err)
	}
	if auth != nil && auth.PartyRef == partyRef {
		conn, err := a.Connections.GetOcpiConnection(ctx, auth.ConnectionId)
		if err != nil {
			return nil, fmt.Errorf("read the connection %s of the authorization %s: %w", auth.ConnectionId, auth.Id, err)
		}
		if conn != nil {
			token, err := AuthorizedToken(auth)
			if err != nil {
				return nil, err
			}
			id := auth.Id
			return &Attribution{Connection: conn, Token: *token, AuthMethod: v221.AuthMethod(auth.AuthMethod),
				AuthorizationReference: auth.AuthorizationReference, AuthorizationId: &id}, nil
		}
	}
	if a.Tokens == nil {
		return nil, nil
	}
	token, conn, err := a.Tokens.ResolveOcpiToken(ctx, partyRef, tokenUid)
	if err != nil {
		return nil, fmt.Errorf("resolve the token of a session at %s: %w", stationKey, err)
	}
	if token == nil || conn == nil {
		return nil, nil
	}
	return &Attribution{Connection: conn, Token: *token, AuthMethod: v221.AuthMethodWhitelist}, nil
}

// AuthorizedToken is the token of the authorization, at least with its uid and its eMSP.
func AuthorizedToken(auth *store.OcpiAuthorization) (*v221.Token, error) {
	token := new(v221.Token)
	if err := json.Unmarshal(auth.Token, token); err != nil {
		return nil, fmt.Errorf("the token of the authorization %s: %w", auth.Id, err)
	}
	if token.CountryCode == "" || token.PartyId == "" {
		token.CountryCode, token.PartyId = auth.EmspCountryCode, auth.EmspPartyId
	}
	if token.Uid == "" {
		token.Uid = auth.TokenUid
	}
	return token, nil
}
