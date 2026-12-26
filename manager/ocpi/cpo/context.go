// SPDX-License-Identifier: Apache-2.0

package cpo

import (
	"context"

	"github.com/thoughtworks/maeve-csms/manager/ocpi/peer"
	"github.com/thoughtworks/maeve-csms/manager/store"
)

// requestState is what the middleware found out about a request. It is put into the
// context once and filled in by the middleware in turn.
type requestState struct {
	requestID, correlationID string
	tenant                   *store.Tenant
	party                    *store.OcpiTenantParty
	connection               *store.OcpiConnection
	presentedToken           string
	peerCountryCode          string
	peerPartyId              string
}

type stateKey struct{}

func withState(ctx context.Context, state *requestState) context.Context {
	return peer.WithCorrelationID(context.WithValue(ctx, stateKey{}, state), state.correlationID)
}

func stateFrom(ctx context.Context) *requestState {
	if state, ok := ctx.Value(stateKey{}).(*requestState); ok {
		return state
	}
	return &requestState{}
}

// TenantFrom is the tenant of the host of the request.
func TenantFrom(ctx context.Context) *store.Tenant { return stateFrom(ctx).tenant }

// PartyFrom is our party that the path of the request names.
func PartyFrom(ctx context.Context) *store.OcpiTenantParty { return stateFrom(ctx).party }

// ConnectionFrom is the connection whose token the request carries.
func ConnectionFrom(ctx context.Context) *store.OcpiConnection { return stateFrom(ctx).connection }

// PresentedToken is the token that the request was authenticated with. Only its hash is
// stored, so this is the one place where the server has it: it is never logged.
func PresentedToken(ctx context.Context) string { return stateFrom(ctx).presentedToken }

// PeerPartyFrom is the party of the peer that the request comes from: the OCPI-from-*
// headers, or the primary role of a connection that is no hub. Set for the functional
// modules only.
func PeerPartyFrom(ctx context.Context) (countryCode, partyId string) {
	state := stateFrom(ctx)
	return state.peerCountryCode, state.peerPartyId
}

// RequestIDsFrom are the X-Request-ID and X-Correlation-ID of the request, generated when
// it had none.
func RequestIDsFrom(ctx context.Context) (requestID, correlationID string) {
	state := stateFrom(ctx)
	return state.requestID, state.correlationID
}
