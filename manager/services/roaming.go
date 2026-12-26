// SPDX-License-Identifier: Apache-2.0

package services

import (
	"context"

	"github.com/thoughtworks/maeve-csms/manager/ocpp/ocpp201"
	"github.com/thoughtworks/maeve-csms/manager/sessionrules"
	"github.com/thoughtworks/maeve-csms/manager/store"
)

// RoamingAuthorizer authorizes the tokens of the eMSPs of multi-party OCPI. It is asked
// about a token that the token store of the org of the charge station does not have.
type RoamingAuthorizer interface {
	// AuthorizeRoaming returns the answer for the token, nil when it is not a token of an
	// eMSP or when that cannot be found out. A token that it accepts has a session that its
	// eMSP gets.
	AuthorizeRoaming(ctx context.Context, req RoamingRequest) *ocpp201.IdTokenInfoType
	store.RoamingTokenFinder
}

// RoamingRequest is a token that is presented at a charge station.
type RoamingRequest struct {
	OrgId           string // the org of the charge station
	ChargeStationId string
	Token           ocpp201.IdTokenType
	// Stage is the stage of the session as for the session rules. At the stage "", of a
	// token that stops a transaction, no eMSP is asked and nothing is recorded.
	Stage sessionrules.Stage
	// EvseId is the EVSE that the token is presented at (OCPP 1.6: the connector); nil when
	// that is not known.
	EvseId *int
	// TransactionId is the stored transaction that the token belongs to already; "" when it
	// is to start one. No eMSP is asked about such a token and nothing is recorded.
	TransactionId string
	// AnyTokenAccepted: the charge station accepts a token that nobody knows. No eMSP is
	// asked about such a token then.
	AnyTokenAccepted bool
}

type transactionKey struct{}

// WithTransaction says to AuthorizeAt that the token belongs to the stored transaction
// already: the charge station presents it once more, or stops the transaction with it.
func WithTransaction(ctx context.Context, transactionId string) context.Context {
	return context.WithValue(ctx, transactionKey{}, transactionId)
}

func transactionFrom(ctx context.Context) string {
	id, _ := ctx.Value(transactionKey{}).(string)
	return id
}
