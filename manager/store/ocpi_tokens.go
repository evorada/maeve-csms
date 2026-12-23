// SPDX-License-Identifier: Apache-2.0

package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/google/uuid"
)

// The most characters of the texts of an OCPI Token.
const (
	MaxOcpiContractIdLength   = 36
	MaxOcpiVisualNumberLength = 64
	MaxOcpiIssuerLength       = 64
	MaxOcpiTokenGroupIdLength = 36
	OcpiLanguageLength        = 2
)

var (
	ocpiTokenTypes   = []string{"AD_HOC_USER", "APP_USER", "OTHER", "RFID"}
	ocpiWhitelists   = []string{"ALWAYS", "ALLOWED", "ALLOWED_OFFLINE", "NEVER"}
	ocpiProfileTypes = []string{"CHEAP", "FAST", "GREEN", "REGULAR"}
)

// OcpiToken is a token of an eMSP that one of our CPO parties received (an OCPI Token): it
// is valid only at the locations of that party. The eMSP is the source of truth, so it is
// not one of the tokens of the org (Token). CountryCode, PartyId, Uid and Type name it for
// the party; the uid in another case is the same token.
type OcpiToken struct {
	OrgId              string
	PartyRef           string // our party (OcpiTenantParty.Id)
	ConnectionId       string // the connection that it arrived on
	CountryCode        string // the eMSP, in capital letters
	PartyId            string
	Uid                string // as the eMSP sent it
	Type               string // AD_HOC_USER | APP_USER | OTHER | RFID
	ContractId         string
	VisualNumber       *string
	Issuer             string
	GroupId            *string
	Valid              bool
	Whitelist          string // ALWAYS | ALLOWED | ALLOWED_OFFLINE | NEVER
	Language           *string
	DefaultProfileType *string
	EnergyContract     []byte // JSON; nil: none
	LastUpdated        time.Time
	CreatedAt          time.Time // set by the store, as UpdatedAt
	UpdatedAt          time.Time
}

// OcpiTokenStore holds the tokens of the eMSPs. Get methods return nil, nil when there is
// no such token. PostgreSQL and the in-memory store implement it; Firestore returns
// ErrNotImplemented.
type OcpiTokenStore interface {
	// UpsertOcpiToken stores the token unless the stored one has a newer LastUpdated
	// (applied is false then). ErrNotFound when the party or the connection (of the org)
	// does not exist, or when the connection is closed: a closed connection has no tokens.
	UpsertOcpiToken(ctx context.Context, t *OcpiToken) (applied bool, err error)
	GetOcpiToken(ctx context.Context, partyRef, countryCode, partyId, uid, tokenType string) (*OcpiToken, error)
	// LockOcpiToken is GetOcpiToken for a change that comes through the connection: it
	// keeps other writers of the token out until the store transaction of ctx (RunInTx)
	// ends. The in-memory store does not lock.
	LockOcpiToken(ctx context.Context, connectionId, partyRef, countryCode, partyId, uid, tokenType string) (*OcpiToken, error)
	// FindOcpiTokensByUid returns the tokens that the party received with the uid, the one
	// with the newest LastUpdated first.
	FindOcpiTokensByUid(ctx context.Context, partyRef, uid string) ([]*OcpiToken, error)
	// ListOcpiTokens returns the tokens that arrived on the connection ordered by (country
	// code, party id, uid, type), and how many there are. A limit of 0 or less returns
	// every token from offset on.
	ListOcpiTokens(ctx context.Context, connectionId string, offset, limit int) ([]*OcpiToken, int64, error)
	// DeleteOcpiTokens deletes the tokens that arrived on the connection.
	DeleteOcpiTokens(ctx context.Context, connectionId string) (int64, error)
}

// validOcpiText says whether the text has minLength to maxLength characters and no control
// characters.
func validOcpiText(text string, minLength, maxLength int) bool {
	if text == "" {
		return minLength == 0
	}
	return validOcpiId(text, maxLength) && !strings.ContainsFunc(text, unicode.IsControl)
}

func validOptionalOcpiText(text *string, maxLength int) bool {
	return text == nil || validOcpiText(*text, 0, maxLength)
}

// CheckOcpiToken says what is wrong with a token that is to be stored, or nil. The error
// does not name the token: its uid identifies a driver.
func CheckOcpiToken(t *OcpiToken) error {
	switch {
	case t == nil:
		return errors.New("ocpi token: no token")
	case uuid.Validate(t.OrgId) != nil, uuid.Validate(t.ConnectionId) != nil:
		return errors.New("ocpi token: the org or the connection is not a UUID")
	case !validOcpiPartyRef(t.PartyRef):
		return fmt.Errorf("ocpi token: the party must have 1 to %d characters", MaxOcpiPartyRefLength)
	case !ocpiCountryCode.MatchString(t.CountryCode):
		return errors.New("ocpi token: country_code must be 2 letters")
	case !ocpiPartyId.MatchString(t.PartyId):
		return errors.New("ocpi token: party_id must be 3 letters or digits")
	case !validOcpiText(t.Uid, 1, MaxOcpiTokenUidLength):
		return fmt.Errorf("ocpi token: uid must have 1 to %d printable characters", MaxOcpiTokenUidLength)
	case !slices.Contains(ocpiTokenTypes, t.Type):
		return fmt.Errorf("ocpi token: type must be one of %s", strings.Join(ocpiTokenTypes, ", "))
	case !validOcpiText(t.ContractId, 1, MaxOcpiContractIdLength):
		return fmt.Errorf("ocpi token: contract_id must have 1 to %d printable characters", MaxOcpiContractIdLength)
	case !validOptionalOcpiText(t.VisualNumber, MaxOcpiVisualNumberLength):
		return fmt.Errorf("ocpi token: visual_number must have at most %d printable characters", MaxOcpiVisualNumberLength)
	case !validOcpiText(t.Issuer, 1, MaxOcpiIssuerLength):
		return fmt.Errorf("ocpi token: issuer must have 1 to %d printable characters", MaxOcpiIssuerLength)
	case !validOptionalOcpiText(t.GroupId, MaxOcpiTokenGroupIdLength):
		return fmt.Errorf("ocpi token: group_id must have at most %d printable characters", MaxOcpiTokenGroupIdLength)
	case !slices.Contains(ocpiWhitelists, t.Whitelist):
		return fmt.Errorf("ocpi token: whitelist must be one of %s", strings.Join(ocpiWhitelists, ", "))
	case !validOptionalOcpiText(t.Language, OcpiLanguageLength):
		return fmt.Errorf("ocpi token: language must have %d letters", OcpiLanguageLength)
	case t.DefaultProfileType != nil && !slices.Contains(ocpiProfileTypes, *t.DefaultProfileType):
		return fmt.Errorf("ocpi token: default_profile_type must be one of %s", strings.Join(ocpiProfileTypes, ", "))
	case t.EnergyContract != nil && !json.Valid(t.EnergyContract):
		return errors.New("ocpi token: energy_contract is not JSON")
	case t.LastUpdated.IsZero():
		return errors.New("ocpi token: last_updated is missing")
	}
	return nil
}
