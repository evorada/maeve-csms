// SPDX-License-Identifier: Apache-2.0

package store

import (
	"context"
	"time"
)

// RoamingToken is a token of an eMSP that a driver presented at a charge station.
type RoamingToken struct {
	Uid         string
	Type        string // OCPI TokenType
	ContractId  string
	CountryCode string // the eMSP
	PartyId     string
	Language    *string // nil when it is not known
	// AdHoc: the token came through the platform's own connection for ad hoc payment.
	AdHoc bool
}

// RoamingTokenQuery names a token that was presented at a charge station of an org.
type RoamingTokenQuery struct {
	OrgId      string
	StationKey string
	Uid        string
	// TransactionId is the transaction of the token; "" when it has none yet.
	TransactionId string
	// At is when the transaction started; zero is now.
	At time.Time
}

// RoamingTokenFinder finds the tokens of the eMSPs of multi-party OCPI, for what looks a
// token up in the token store and must treat the token of an eMSP as such.
type RoamingTokenFinder interface {
	// FindRoamingToken returns the token when its session is one for an eMSP. It returns
	// nil for a token that the token store of the org has, for a token that nobody knows,
	// and when a lookup fails, which it logs.
	FindRoamingToken(ctx context.Context, q RoamingTokenQuery) *RoamingToken
}
