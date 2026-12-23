// SPDX-License-Identifier: Apache-2.0

package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
)

// The sessions and CDRs of the multi-party OCPI CPO role: who authorized a roaming token
// at a station (an authorization), the OCPI Session that a transaction of such a token is
// projected as, and the OCPI CDRs of its native CDRs. PostgreSQL and the in-memory store
// implement it; Firestore returns ErrNotImplemented. Nothing here looks at the status of
// a tenant.

// OcpiAuthMethod is how an eMSP authorized a token (OCPI AuthMethod).
type OcpiAuthMethod string

const (
	OcpiAuthMethodAuthRequest OcpiAuthMethod = "AUTH_REQUEST"
	OcpiAuthMethodCommand     OcpiAuthMethod = "COMMAND"
	OcpiAuthMethodWhitelist   OcpiAuthMethod = "WHITELIST"
)

// The statuses of an OCPI session record.
const (
	OcpiSessionStatusActive    = "ACTIVE"
	OcpiSessionStatusCompleted = "COMPLETED"
	OcpiSessionStatusInvalid   = "INVALID"
)

// The most characters of the ids that the OCPI sessions and CDRs keep.
const (
	MaxOcpiTokenUidLength      = 36 // OCPI CiString(36), and the token uid of a transaction
	MaxOcpiObjectIdLength      = 36 // a location id, an EVSE uid, a connector id, an authorization reference
	MaxOcpiStationKeyLength    = 80
	MaxOcpiTransactionIdLength = 64
	MaxOcpiCdrIdLength         = 39
)

// OcpiPartyCode is the country code and party id of an OCPI party, in capital letters.
type OcpiPartyCode struct{ CountryCode, PartyId string }

// Valid reports whether the codes have the form of OCPI, in capital letters.
func (c OcpiPartyCode) Valid() bool {
	return ocpiCountryCode.MatchString(c.CountryCode) && ocpiPartyId.MatchString(c.PartyId)
}

// OcpiAuthorization records that an eMSP authorized a token at a station: a session that
// starts there with the token before ExpiresAt is attributed to the eMSP. The
// authorization of roaming tokens writes them, and the commands of the eMSPs (their id is
// the one of the OcpiCommand then).
type OcpiAuthorization struct {
	Id                     string // UUID
	OrgId                  string
	PartyRef               string // our party (OcpiTenantParty.Id)
	ConnectionId           string // the connection that the authorization came through
	AuthMethod             OcpiAuthMethod
	AuthorizationReference *string
	Token                  []byte // v221.Token JSON snapshot
	TokenUid               string // the uid that the station reports
	EmspCountryCode        string
	EmspPartyId            string
	StationKey             string
	LocationId             string // OCPI id of the location
	EvseUid                *string
	ConnectorId            *string
	ExpiresAt              time.Time
	ConsumedBySession      *string // set by UpsertOcpiSession
	CreatedAt              time.Time
}

// OcpiSessionRecord is a transaction of a roaming token as an OCPI Session: Data is the
// rendered v221.Session (a projection; the transaction stays the source of truth).
type OcpiSessionRecord struct {
	Id              string // OCPI session id (UUID)
	OrgId           string
	PartyRef        string
	ConnectionId    string
	EmspCountryCode string
	EmspPartyId     string
	StationKey      string
	TransactionId   string
	AuthorizationId *string // nil once the authorization was purged
	Status          string  // ACTIVE | COMPLETED | INVALID
	Data            []byte
	LastUpdated     time.Time
	LastPushedAt    *time.Time
	CreatedAt       time.Time
}

// OcpiCdrRecord is a native CDR of an OCPI session as an OCPI CDR: Data is the rendered
// v221.CDR, which never changes.
type OcpiCdrRecord struct {
	Id              string // the id of the native CDR (Cdr.Id)
	OrgId           string
	PartyRef        string
	ConnectionId    string // the connection of the session; the one that took the CDR once delivered
	EmspCountryCode string
	EmspPartyId     string
	SessionId       *string // OCPI session id
	Credit          bool
	Data            []byte
	LastUpdated     time.Time
	DeliveredAt     *time.Time
	PeerLocationUrl *string // the Location header that the eMSP answered the POST with
	CreatedAt       time.Time
}

// OcpiObjectFilter selects the sessions or CDRs of a party.
type OcpiObjectFilter struct {
	PartyRef     string
	EmspParties  []OcpiPartyCode // empty: any
	ConnectionId *string
	UpdatedFrom  *time.Time // inclusive
	UpdatedTo    *time.Time // exclusive
}

// OcpiSessionStore holds the authorizations and the OCPI sessions. Get and lookup methods
// return nil, nil when there is no such record; an id that is not a UUID names none.
type OcpiSessionStore interface {
	// CreateOcpiAuthorization stores the authorization; CreatedAt is set by the store.
	// ErrNotFound when the connection or the party (of the org) does not exist.
	CreateOcpiAuthorization(ctx context.Context, a *OcpiAuthorization) error
	// FindOcpiAuthorization returns the newest authorization of the token uid at the
	// station of the org that is not consumed and expires after at. The uid in another case
	// is the same token.
	FindOcpiAuthorization(ctx context.Context, orgId, stationKey, tokenUid string, at time.Time) (*OcpiAuthorization, error)
	GetOcpiAuthorization(ctx context.Context, id string) (*OcpiAuthorization, error)
	// EndOcpiAuthorization has the authorization expire at the time, when it does not
	// expire earlier: it is still found for a session that started before. Nothing happens
	// when a session consumed it or there is none.
	EndOcpiAuthorization(ctx context.Context, id string, at time.Time) error
	// PurgeOcpiAuthorizations deletes the authorizations created before createdBefore; a
	// session that refers to one keeps its data and loses the reference.
	PurgeOcpiAuthorizations(ctx context.Context, createdBefore time.Time) (int64, error)

	// UpsertOcpiSession inserts the session or replaces every field of it but Id and
	// CreatedAt; LastPushedAt never goes back. A session that ended does not become ACTIVE
	// again: ErrInvalidState, the caller worked with an old transaction. When AuthorizationId is set, the authorization is marked consumed by the
	// session in the same transaction; an authorization that another session consumed is
	// ErrAlreadyExists, and nothing is written. Another session of the transaction is
	// ErrAlreadyExists too; a connection, party or authorization that does not exist is
	// ErrNotFound.
	UpsertOcpiSession(ctx context.Context, s *OcpiSessionRecord) error
	GetOcpiSession(ctx context.Context, id string) (*OcpiSessionRecord, error)
	LookupOcpiSessionByTransaction(ctx context.Context, stationKey, transactionId string) (*OcpiSessionRecord, error)
	// ListOcpiSessions returns the sessions ordered by (last_updated, id) and the total of
	// the filter. A limit of 0 or less returns every session from offset on.
	ListOcpiSessions(ctx context.Context, f OcpiObjectFilter, offset, limit int) ([]*OcpiSessionRecord, int64, error)
	// MarkOcpiSessionPushed sets LastPushedAt; ErrNotFound when there is no such session.
	MarkOcpiSessionPushed(ctx context.Context, id string, at time.Time) error
}

// OcpiCdrStore holds the OCPI CDRs. Get returns nil, nil for an id that it does not have.
type OcpiCdrStore interface {
	// CreateOcpiCdr stores the CDR; nothing happens when a CDR with the id exists.
	// CreatedAt is set by the store. ErrNotFound when the connection, the party or the
	// session does not exist.
	CreateOcpiCdr(ctx context.Context, c *OcpiCdrRecord) error
	GetOcpiCdr(ctx context.Context, id string) (*OcpiCdrRecord, error)
	// ListOcpiCdrs is ListOcpiSessions for the CDRs.
	ListOcpiCdrs(ctx context.Context, f OcpiObjectFilter, offset, limit int) ([]*OcpiCdrRecord, int64, error)
	// ListUndeliveredOcpiCdrs returns the CDRs of the party for the eMSPs (any when empty)
	// that were never delivered, ordered by (last_updated, id); a limit of 0 or less
	// returns all of them.
	ListUndeliveredOcpiCdrs(ctx context.Context, partyRef string, emsp []OcpiPartyCode, limit int) ([]*OcpiCdrRecord, error)
	// MarkOcpiCdrDelivered records the delivery through the connection; ErrNotFound when
	// there is no such CDR, or no such connection.
	MarkOcpiCdrDelivered(ctx context.Context, id, connectionId string, at time.Time, peerLocationUrl *string) error
}

func validOcpiId(id string, maxLength int) bool {
	return id != "" && utf8.ValidString(id) && utf8.RuneCountInString(id) <= maxLength
}

func validOptionalOcpiId(id *string, maxLength int) bool {
	return id == nil || validOcpiId(*id, maxLength)
}

// checkOcpiEmsp says what is wrong with the eMSP of a record, or nil.
func checkOcpiEmsp(what, countryCode, partyId string) error {
	if !ocpiCountryCode.MatchString(countryCode) || !ocpiPartyId.MatchString(partyId) {
		return fmt.Errorf("%s: the eMSP %q %q is not a country code of 2 and a party id of 3 capital letters or digits", what, countryCode, partyId)
	}
	return nil
}

// CheckOcpiAuthorization says what is wrong with an authorization that is to be stored,
// or nil.
func CheckOcpiAuthorization(a *OcpiAuthorization) error {
	switch {
	case a == nil:
		return errors.New("ocpi authorization: no authorization")
	case uuid.Validate(a.Id) != nil:
		return errors.New("ocpi authorization: the id is not a UUID")
	case uuid.Validate(a.OrgId) != nil, uuid.Validate(a.ConnectionId) != nil:
		return fmt.Errorf("ocpi authorization %s: the org or the connection is not a UUID", a.Id)
	case !validOcpiPartyRef(a.PartyRef):
		return fmt.Errorf("ocpi authorization %s: the party must have 1 to %d characters", a.Id, MaxOcpiPartyRefLength)
	case a.AuthMethod != OcpiAuthMethodAuthRequest && a.AuthMethod != OcpiAuthMethodCommand && a.AuthMethod != OcpiAuthMethodWhitelist:
		return fmt.Errorf("ocpi authorization %s: unknown auth method %q", a.Id, a.AuthMethod)
	case !validOptionalOcpiId(a.AuthorizationReference, MaxOcpiObjectIdLength):
		return fmt.Errorf("ocpi authorization %s: the authorization reference must have 1 to %d characters", a.Id, MaxOcpiObjectIdLength)
	case !json.Valid(a.Token):
		return fmt.Errorf("ocpi authorization %s: the token is not JSON", a.Id)
	case !validOcpiId(a.TokenUid, MaxOcpiTokenUidLength):
		return fmt.Errorf("ocpi authorization %s: the token uid must have 1 to %d characters", a.Id, MaxOcpiTokenUidLength)
	case !validOcpiId(a.StationKey, MaxOcpiStationKeyLength):
		return fmt.Errorf("ocpi authorization %s: the station key must have 1 to %d characters", a.Id, MaxOcpiStationKeyLength)
	case !validOcpiId(a.LocationId, MaxOcpiObjectIdLength), !validOptionalOcpiId(a.EvseUid, MaxOcpiObjectIdLength),
		!validOptionalOcpiId(a.ConnectorId, MaxOcpiObjectIdLength):
		return fmt.Errorf("ocpi authorization %s: the location, EVSE and connector ids must have 1 to %d characters", a.Id, MaxOcpiObjectIdLength)
	case a.ExpiresAt.IsZero():
		return fmt.Errorf("ocpi authorization %s: no expiry", a.Id)
	}
	return checkOcpiEmsp("ocpi authorization "+a.Id, a.EmspCountryCode, a.EmspPartyId)
}

// CheckOcpiSessionRecord says what is wrong with a session that is to be stored, or nil.
func CheckOcpiSessionRecord(s *OcpiSessionRecord) error {
	switch {
	case s == nil:
		return errors.New("ocpi session: no session")
	case uuid.Validate(s.Id) != nil:
		return errors.New("ocpi session: the id is not a UUID")
	case uuid.Validate(s.OrgId) != nil, uuid.Validate(s.ConnectionId) != nil:
		return fmt.Errorf("ocpi session %s: the org or the connection is not a UUID", s.Id)
	case s.AuthorizationId != nil && uuid.Validate(*s.AuthorizationId) != nil:
		return fmt.Errorf("ocpi session %s: the authorization is not a UUID", s.Id)
	case !validOcpiPartyRef(s.PartyRef):
		return fmt.Errorf("ocpi session %s: the party must have 1 to %d characters", s.Id, MaxOcpiPartyRefLength)
	case !validOcpiId(s.StationKey, MaxOcpiStationKeyLength), !validOcpiId(s.TransactionId, MaxOcpiTransactionIdLength):
		return fmt.Errorf("ocpi session %s: the station key and the transaction id must have 1 to %d and %d characters",
			s.Id, MaxOcpiStationKeyLength, MaxOcpiTransactionIdLength)
	case s.Status != OcpiSessionStatusActive && s.Status != OcpiSessionStatusCompleted && s.Status != OcpiSessionStatusInvalid:
		return fmt.Errorf("ocpi session %s: unknown status %q", s.Id, s.Status)
	case !json.Valid(s.Data):
		return fmt.Errorf("ocpi session %s: the data is not JSON", s.Id)
	case s.LastUpdated.IsZero():
		return fmt.Errorf("ocpi session %s: no time of the last update", s.Id)
	}
	return checkOcpiEmsp("ocpi session "+s.Id, s.EmspCountryCode, s.EmspPartyId)
}

// CheckOcpiCdrRecord says what is wrong with a CDR that is to be stored, or nil.
func CheckOcpiCdrRecord(c *OcpiCdrRecord) error {
	switch {
	case c == nil:
		return errors.New("ocpi cdr: no CDR")
	case !validOcpiId(c.Id, MaxOcpiCdrIdLength):
		return fmt.Errorf("ocpi cdr: the id must have 1 to %d characters", MaxOcpiCdrIdLength)
	case uuid.Validate(c.OrgId) != nil, uuid.Validate(c.ConnectionId) != nil:
		return fmt.Errorf("ocpi cdr %s: the org or the connection is not a UUID", c.Id)
	case c.SessionId != nil && uuid.Validate(*c.SessionId) != nil:
		return fmt.Errorf("ocpi cdr %s: the session is not a UUID", c.Id)
	case !validOcpiPartyRef(c.PartyRef):
		return fmt.Errorf("ocpi cdr %s: the party must have 1 to %d characters", c.Id, MaxOcpiPartyRefLength)
	case !json.Valid(c.Data):
		return fmt.Errorf("ocpi cdr %s: the data is not JSON", c.Id)
	case c.LastUpdated.IsZero():
		return fmt.Errorf("ocpi cdr %s: no time of the last update", c.Id)
	}
	return checkOcpiEmsp("ocpi cdr "+c.Id, c.EmspCountryCode, c.EmspPartyId)
}
