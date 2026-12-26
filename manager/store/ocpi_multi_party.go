// SPDX-License-Identifier: Apache-2.0

package store

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/google/uuid"
)

// The store of the multi-party OCPI CPO role: the CPO parties that each org owns, the
// connections of each party to OCPI peers, a durable push queue and a location index for
// OCPI delta queries. PostgreSQL and the in-memory store implement it; Firestore returns
// ErrNotImplemented. Nothing here looks at the status of a tenant.

// OcpiInternalCountryCode is the country code of an internal identity: a party that only
// peers of the platform itself talk to.
const OcpiInternalCountryCode = "XX"

var (
	// ErrOcpiPartyCodeTaken is returned when the country code and party id of a party are
	// those that a party of another org has or had, or those of another party of the org
	// that is not retired. The error that wraps it is an *OcpiPartyCodeTakenError.
	ErrOcpiPartyCodeTaken = fmt.Errorf("ocpi party code is used by another party: %w", ErrAlreadyExists)
	// ErrOcpiConnectionConflict is returned when a connection was changed since the caller
	// read it.
	ErrOcpiConnectionConflict = fmt.Errorf("ocpi connection was modified concurrently: %w", ErrVersionConflict)
)

// ----- Own parties (a projection of the parties of the tenant) -----

type OcpiTenantPartyStatus string

const (
	OcpiTenantPartyStatusActive  OcpiTenantPartyStatus = "active"
	OcpiTenantPartyStatusDraft   OcpiTenantPartyStatus = "draft"
	OcpiTenantPartyStatusRetired OcpiTenantPartyStatus = "retired"
)

type OcpiBusinessDetails struct {
	Name    string  `json:"name"`
	Website *string `json:"website,omitempty"`
	LogoUrl *string `json:"logo_url,omitempty"`
}

// MaxOcpiPartyRefLength is the most characters of the id of a party (the platform's party
// id, Tenant.Parties[].Id).
const MaxOcpiPartyRefLength = 64

// OcpiTenantParty is a CPO identity owned by an org. Id is the platform's party id
// (Tenant.Parties[].Id) and is what locations, tariffs and connections refer to as
// party_ref. A party never moves to another org.
type OcpiTenantParty struct {
	Id              string
	OrgId           string
	CountryCode     string // upper case; "XX" for internal identities
	PartyId         string // upper case, 3 characters
	Internal        bool   // CountryCode == "XX"
	BusinessDetails OcpiBusinessDetails
	Status          OcpiTenantPartyStatus
	CreatedAt       time.Time
	UpdatedAt       time.Time
}

func (p *OcpiTenantParty) Code() string { return p.CountryCode + p.PartyId }

// OcpiPartyCodeTakenError names the party of a sync whose code is taken. It is
// ErrOcpiPartyCodeTaken for errors.Is.
type OcpiPartyCodeTakenError struct {
	PartyId string // the id of the party of the sync
	Code    string // its country code and party id, e.g. "DEABC"
}

func (e *OcpiPartyCodeTakenError) Error() string {
	return fmt.Sprintf("party %s (%s): %v", e.PartyId, e.Code, ErrOcpiPartyCodeTaken)
}

func (e *OcpiPartyCodeTakenError) Unwrap() error { return ErrOcpiPartyCodeTaken }

var (
	ocpiCountryCode = regexp.MustCompile(`^[A-Z]{2}$`)
	ocpiPartyId     = regexp.MustCompile(`^[A-Z0-9]{3}$`)
)

// validOcpiPartyRef reports whether ref can be the id of a party.
func validOcpiPartyRef(ref string) bool {
	return ref != "" && utf8.ValidString(ref) && utf8.RuneCountInString(ref) <= MaxOcpiPartyRefLength &&
		!strings.ContainsFunc(ref, unicode.IsControl)
}

// CheckOcpiTenantParty says what is wrong with a party that is to be stored, or nil.
func CheckOcpiTenantParty(p *OcpiTenantParty) error {
	switch {
	case p == nil:
		return errors.New("ocpi party: no party")
	case !validOcpiPartyRef(p.Id):
		return fmt.Errorf("ocpi party: the id must have 1 to %d characters, without control characters", MaxOcpiPartyRefLength)
	case !ocpiCountryCode.MatchString(p.CountryCode):
		return fmt.Errorf("ocpi party %s: the country code %q is not two upper case letters", p.Id, p.CountryCode)
	case !ocpiPartyId.MatchString(p.PartyId):
		return fmt.Errorf("ocpi party %s: the party id %q is not three upper case letters or digits", p.Id, p.PartyId)
	case p.Internal != (p.CountryCode == OcpiInternalCountryCode):
		return fmt.Errorf("ocpi party %s: internal must be true exactly for the country code %s", p.Id, OcpiInternalCountryCode)
	}
	switch p.Status {
	case OcpiTenantPartyStatusActive, OcpiTenantPartyStatusDraft, OcpiTenantPartyStatusRetired:
	default:
		return fmt.Errorf("ocpi party %s: unknown status %q", p.Id, p.Status)
	}
	return nil
}

type OcpiPartyStore interface {
	// SyncOcpiTenantParties makes the stored parties of orgId equal to parties in one
	// transaction: sets status=retired on stored parties of orgId that are not in the
	// list, then inserts new ids and updates existing ids in the order of the list.
	//
	// A code (country_code, party_id) is unique among the parties that are not retired,
	// and it stays with its org: a party of the org may take the code of a retired party
	// of the same org (which keeps its id and its connections), never a code that a party
	// of another org has or had (only a purge of that org frees it). A party that breaks
	// either rule is refused with an *OcpiPartyCodeTakenError (ErrOcpiPartyCodeTaken).
	// ErrAlreadyExists when an id belongs to a party of another org; an error of
	// CheckOcpiTenantParty for a party that is not valid. Nothing is written then. The
	// OrgId of a party is empty or orgId.
	SyncOcpiTenantParties(ctx context.Context, orgId string, parties []*OcpiTenantParty) error
	GetOcpiTenantParty(ctx context.Context, id string) (*OcpiTenantParty, error)
	// LockOcpiTenantParty makes other callers with the same party wait until the
	// transaction of ctx (RunInTx) ends. The in-memory store does not wait.
	LockOcpiTenantParty(ctx context.Context, id string) error
	// LookupOcpiTenantParty compares the codes as they are stored (upper case). When the
	// org has more than one party with the code (retired ones of an earlier id), the one
	// that is not retired is returned, else the retired one that was changed last.
	LookupOcpiTenantParty(ctx context.Context, orgId, countryCode, partyId string) (*OcpiTenantParty, error)
	// ListOcpiTenantParties returns the parties of the org, retired ones included, ordered
	// by country code and party id.
	ListOcpiTenantParties(ctx context.Context, orgId string) ([]*OcpiTenantParty, error)
}

// ----- Connections -----

type OcpiConnectionKind string    // direct | hub | internal
type OcpiConnectionPurpose string // roaming | adhoc
type OcpiConnectionStatus string  // pending | registering | connected | suspended | failed | closed
type OcpiConnectionInitiator string

const (
	OcpiConnectionKindDirect   OcpiConnectionKind = "direct"
	OcpiConnectionKindHub      OcpiConnectionKind = "hub"
	OcpiConnectionKindInternal OcpiConnectionKind = "internal"

	OcpiConnectionPurposeRoaming OcpiConnectionPurpose = "roaming"
	OcpiConnectionPurposeAdhoc   OcpiConnectionPurpose = "adhoc"

	OcpiConnectionStatusPending     OcpiConnectionStatus = "pending"     // token A issued, waiting for the peer's POST /credentials
	OcpiConnectionStatusRegistering OcpiConnectionStatus = "registering" // we are running the handshake with the peer's token A
	OcpiConnectionStatusConnected   OcpiConnectionStatus = "connected"
	OcpiConnectionStatusSuspended   OcpiConnectionStatus = "suspended" // by the operator; inbound rejected, pushes held
	OcpiConnectionStatusFailed      OcpiConnectionStatus = "failed"    // our handshake failed
	OcpiConnectionStatusClosed      OcpiConnectionStatus = "closed"    // DELETE /credentials (either side)

	OcpiConnectionInitiatorPeer OcpiConnectionInitiator = "peer"
	OcpiConnectionInitiatorUs   OcpiConnectionInitiator = "us"
)

// MaxOcpiTokenKeyIdLength is the most characters of the id of the key that sealed a
// token.
const MaxOcpiTokenKeyIdLength = 32

// SealedSecret is a secret encrypted by the application (AES-256-GCM). The store keeps
// the bytes as they are given and never logs them.
type SealedSecret struct {
	KeyId      string
	Ciphertext []byte // nonce || ciphertext || tag
}

type OcpiPeerRole struct {
	Role            string               `json:"role"` // CPO|EMSP|HUB|NAP|NSP|OTHER|SCSP
	CountryCode     string               `json:"country_code"`
	PartyId         string               `json:"party_id"`
	BusinessDetails *OcpiBusinessDetails `json:"business_details,omitempty"`
}

type OcpiPeerEndpoint struct {
	Identifier string `json:"identifier"` // OCPI module id, e.g. "sessions"
	Role       string `json:"role"`       // SENDER | RECEIVER
	Url        string `json:"url"`
}

// OcpiConnection is one OCPI peer of one of our parties. Token naming (OCPI 2.2.1):
// when the peer registers with us we issue token A, the peer sends token B (stored as
// OutboundToken) and we answer with token C (InboundTokenHash). When we register with the
// peer, its token A is the first OutboundToken, we send token B (InboundTokenHash) and the
// peer answers with token C (the final OutboundToken). A token is only ever stored sealed
// or hashed. While the platform rotates the token the peer calls us with, the old one
// (PreviousInboundTokenHash) works as well as the new one.
type OcpiConnection struct {
	Id               string // UUID
	OrgId            string // UUID; the org of the party
	PartyRef         string // OcpiTenantParty.Id
	Name             string
	Kind             OcpiConnectionKind
	Purpose          OcpiConnectionPurpose
	Status           OcpiConnectionStatus
	InitiatedBy      OcpiConnectionInitiator
	Version          string // negotiated, "2.2.1"
	PeerVersionsUrl  string
	PeerVersionUrl   string // version details URL
	PeerRoles        []OcpiPeerRole
	PeerEndpoints    []OcpiPeerEndpoint
	InboundTokenHash []byte // SHA-256 of the token the peer calls us with; nil when none is valid
	// PreviousInboundTokenHash is the SHA-256 of the token the peer called us with before a
	// rotation that is not confirmed yet; nil when none. Only set with InboundTokenHash.
	PreviousInboundTokenHash []byte
	OutboundToken            *SealedSecret // token we call the peer with
	DisabledModules          []string
	LastError                *string
	RegisteredAt             *time.Time
	CreatedAt                time.Time
	UpdatedAt                time.Time // optimistic concurrency token for UpdateOcpiConnection
}

// Endpoint returns the peer URL for (module, role), e.g. ("locations", "RECEIVER").
func (c *OcpiConnection) Endpoint(module, role string) (string, bool) {
	for _, e := range c.PeerEndpoints {
		if e.Identifier == module && e.Role == role {
			return e.Url, true
		}
	}
	return "", false
}

// ModuleEnabled is false when the module is in DisabledModules.
func (c *OcpiConnection) ModuleEnabled(module string) bool {
	return !slices.Contains(c.DisabledModules, module)
}

// HasPeerParty reports whether (countryCode, partyId) is one of PeerRoles (any role). The
// codes are compared without regard to case, as OCPI does.
func (c *OcpiConnection) HasPeerParty(countryCode, partyId string) bool {
	return slices.ContainsFunc(c.PeerRoles, func(r OcpiPeerRole) bool {
		return strings.EqualFold(r.CountryCode, countryCode) && strings.EqualFold(r.PartyId, partyId)
	})
}

// OwnsParty reports whether what belongs to the party (countryCode, partyId) is the
// peer's in a request that comes from the party from: a direct or internal connection
// speaks for all of its PeerRoles, a hub only for the party that it passes the request on
// from.
func (c *OcpiConnection) OwnsParty(from OcpiPartyCode, countryCode, partyId string) bool {
	if c.Kind == OcpiConnectionKindHub {
		return strings.EqualFold(from.CountryCode, countryCode) && strings.EqualFold(from.PartyId, partyId)
	}
	return c.HasPeerParty(countryCode, partyId)
}

// PrimaryPeerRole returns the first EMSP role, else the HUB role, else the first role.
func (c *OcpiConnection) PrimaryPeerRole() (OcpiPeerRole, bool) {
	for _, want := range []string{"EMSP", "HUB"} {
		if i := slices.IndexFunc(c.PeerRoles, func(r OcpiPeerRole) bool { return r.Role == want }); i >= 0 {
			return c.PeerRoles[i], true
		}
	}
	if len(c.PeerRoles) > 0 {
		return c.PeerRoles[0], true
	}
	return OcpiPeerRole{}, false
}

// CheckOcpiConnection says what is wrong with a connection that is to be stored, or nil.
func CheckOcpiConnection(c *OcpiConnection) error {
	switch {
	case c == nil:
		return errors.New("ocpi connection: no connection")
	case uuid.Validate(c.Id) != nil:
		return errors.New("ocpi connection: the id is not a UUID")
	case uuid.Validate(c.OrgId) != nil:
		return fmt.Errorf("ocpi connection %s: the org id is not a UUID", c.Id)
	case !validOcpiPartyRef(c.PartyRef):
		return fmt.Errorf("ocpi connection %s: the party must have 1 to %d characters", c.Id, MaxOcpiPartyRefLength)
	case len(c.Version) > 8:
		return fmt.Errorf("ocpi connection %s: the version has more than 8 characters", c.Id)
	case len(c.InboundTokenHash) != 0 && len(c.InboundTokenHash) != sha256.Size,
		len(c.PreviousInboundTokenHash) != 0 && len(c.PreviousInboundTokenHash) != sha256.Size:
		// a raw token passed by mistake is refused, not stored
		return fmt.Errorf("ocpi connection %s: the inbound token hash is not a SHA-256", c.Id)
	case len(c.PreviousInboundTokenHash) != 0 && (len(c.InboundTokenHash) == 0 || bytes.Equal(c.PreviousInboundTokenHash, c.InboundTokenHash)):
		return fmt.Errorf("ocpi connection %s: a previous inbound token hash needs another current one", c.Id)
	case c.OutboundToken != nil && (c.OutboundToken.KeyId == "" || len(c.OutboundToken.KeyId) > MaxOcpiTokenKeyIdLength ||
		len(c.OutboundToken.Ciphertext) == 0):
		return fmt.Errorf("ocpi connection %s: a sealed outbound token needs a key id of 1 to %d characters and a ciphertext",
			c.Id, MaxOcpiTokenKeyIdLength)
	}
	switch c.Kind {
	case OcpiConnectionKindDirect, OcpiConnectionKindHub, OcpiConnectionKindInternal:
	default:
		return fmt.Errorf("ocpi connection %s: unknown kind %q", c.Id, c.Kind)
	}
	switch c.Purpose {
	case OcpiConnectionPurposeRoaming, OcpiConnectionPurposeAdhoc:
	default:
		return fmt.Errorf("ocpi connection %s: unknown purpose %q", c.Id, c.Purpose)
	}
	switch c.Status {
	case OcpiConnectionStatusPending, OcpiConnectionStatusRegistering, OcpiConnectionStatusConnected,
		OcpiConnectionStatusSuspended, OcpiConnectionStatusFailed, OcpiConnectionStatusClosed:
	default:
		return fmt.Errorf("ocpi connection %s: unknown status %q", c.Id, c.Status)
	}
	switch c.InitiatedBy {
	case OcpiConnectionInitiatorPeer, OcpiConnectionInitiatorUs:
	default:
		return fmt.Errorf("ocpi connection %s: unknown initiator %q", c.Id, c.InitiatedBy)
	}
	return nil
}

type OcpiConnectionFilter struct {
	OrgId    string
	PartyRef *string
	Statuses []OcpiConnectionStatus // empty: all
}

type OcpiSyncDirection string

const (
	OcpiSyncPush  OcpiSyncDirection = "push"  // we sent objects to the peer
	OcpiSyncPull  OcpiSyncDirection = "pull"  // we fetched objects from the peer
	OcpiSyncServe OcpiSyncDirection = "serve" // the peer fetched from or pushed to us
)

// MaxOcpiModuleLength is the most characters of the name of an OCPI module.
const MaxOcpiModuleLength = 32

type OcpiModuleSync struct {
	ConnectionId        string
	Module              string
	Direction           OcpiSyncDirection
	LastSuccessAt       *time.Time
	LastFailureAt       *time.Time
	LastError           *string
	ConsecutiveFailures int
}

// CheckOcpiModuleSync says what is wrong with a module and a direction of a sync, or nil.
func CheckOcpiModuleSync(module string, direction OcpiSyncDirection) error {
	if module == "" || len(module) > MaxOcpiModuleLength {
		return fmt.Errorf("ocpi module sync: the module must have 1 to %d characters", MaxOcpiModuleLength)
	}
	switch direction {
	case OcpiSyncPush, OcpiSyncPull, OcpiSyncServe:
		return nil
	}
	return fmt.Errorf("ocpi module sync of %s: unknown direction %q", module, direction)
}

type OcpiHubParty struct {
	ConnectionId string
	CountryCode  string
	PartyId      string
	Role         string // CPO|EMSP|...
	Status       string // CONNECTED|OFFLINE|PLANNED|SUSPENDED
	LastUpdated  time.Time
}

// CheckOcpiHubParty says what is wrong with a party of a hub that is to be stored, or nil.
func CheckOcpiHubParty(p *OcpiHubParty) error {
	switch {
	case p == nil:
		return errors.New("ocpi hub party: no party")
	case !ocpiCountryCode.MatchString(p.CountryCode) || !ocpiPartyId.MatchString(p.PartyId):
		return fmt.Errorf("ocpi hub party %q %q: a country code has 2 letters and a party id 3 letters or digits, in capitals", p.CountryCode, p.PartyId)
	case p.Role == "" || len(p.Role) > 8:
		return fmt.Errorf("ocpi hub party %s%s: the role must have 1 to 8 characters", p.CountryCode, p.PartyId)
	case p.LastUpdated.IsZero():
		return fmt.Errorf("ocpi hub party %s%s: no time of the last update", p.CountryCode, p.PartyId)
	}
	switch p.Status {
	case "CONNECTED", "OFFLINE", "PLANNED", "SUSPENDED":
		return nil
	}
	return fmt.Errorf("ocpi hub party %s%s: unknown status %q", p.CountryCode, p.PartyId, p.Status)
}

// OcpiHubSender is what the list of a hub says of a party that sends through the hub.
type OcpiHubSender string

const (
	OcpiHubSenderListed    OcpiHubSender = "listed"    // in the list, not SUSPENDED in every role
	OcpiHubSenderSuspended OcpiHubSender = "suspended" // in the list, SUSPENDED in every role
	OcpiHubSenderUnknown   OcpiHubSender = "unknown"   // not in the list
	OcpiHubSenderNoList    OcpiHubSender = "no_list"   // the list of the hub is empty
)

type OcpiConnectionStore interface {
	// CreateOcpiConnection inserts conn (Id, CreatedAt, UpdatedAt set by the caller; zero
	// times are now) and appends events to the outbox in the same transaction. The times
	// of conn are set to the stored ones. The party must be a party of conn.OrgId
	// (ErrNotFound otherwise); ErrAlreadyExists when the id or an inbound token hash is
	// taken (the current or the previous hash of another connection).
	CreateOcpiConnection(ctx context.Context, conn *OcpiConnection, events ...*OutboxEvent) error
	GetOcpiConnection(ctx context.Context, id string) (*OcpiConnection, error)
	// LookupOcpiConnectionByInboundToken finds the connection whose current or previous
	// inbound token hash is tokenHash.
	LookupOcpiConnectionByInboundToken(ctx context.Context, tokenHash []byte) (*OcpiConnection, error)
	// ListOcpiConnections returns the connections of the filter ordered by creation.
	ListOcpiConnections(ctx context.Context, filter OcpiConnectionFilter) ([]*OcpiConnection, error)
	// UpdateOcpiConnection writes every mutable field when the stored updated_at equals
	// conn.UpdatedAt, sets conn.UpdatedAt to the new value and appends events in the same
	// transaction. ErrOcpiConnectionConflict otherwise, and nothing is written. Id, OrgId,
	// PartyRef and CreatedAt are not changed. ErrNotFound when there is no connection
	// with the id; ErrAlreadyExists when one of its inbound token hashes (current or
	// previous) is one of another connection's.
	UpdateOcpiConnection(ctx context.Context, conn *OcpiConnection, events ...*OutboxEvent) error
	// FindOcpiConnectionsForPeerParty returns the non-closed, non-failed connections of
	// partyRef whose PeerRoles contain (countryCode, partyId), followed by hub connections
	// of partyRef that list the party in ocpi_hub_parties. Each connection comes once;
	// the codes are compared as they are stored (upper case).
	FindOcpiConnectionsForPeerParty(ctx context.Context, partyRef, countryCode, partyId string) ([]*OcpiConnection, error)

	// RecordOcpiModuleSync sets last_success_at (syncErr == nil, consecutive_failures = 0)
	// or last_failure_at/last_error (consecutive_failures + 1) and returns the new row.
	// ErrNotFound when the connection does not exist.
	RecordOcpiModuleSync(ctx context.Context, connectionId, module string, direction OcpiSyncDirection, at time.Time, syncErr *string) (*OcpiModuleSync, error)
	// ListOcpiModuleSyncs returns the rows of the connection ordered by module and direction.
	ListOcpiModuleSyncs(ctx context.Context, connectionId string) ([]*OcpiModuleSync, error)

	// SetOcpiHubParty stores the party by its key (connection, codes, role) unless the
	// stored one has a newer LastUpdated (applied is false then). ErrNotFound when the
	// connection does not exist.
	SetOcpiHubParty(ctx context.Context, party *OcpiHubParty) (applied bool, err error)
	// GetOcpiHubParty returns the party in the role, nil when there is none; for the role
	// "" in any of its roles, EMSP first.
	GetOcpiHubParty(ctx context.Context, connectionId, countryCode, partyId, role string) (*OcpiHubParty, error)
	// ListOcpiHubParties returns the parties of the hub ordered by codes and role, and how
	// many there are. A limit of 0 or less returns every party from offset on.
	ListOcpiHubParties(ctx context.Context, connectionId string, offset, limit int) ([]*OcpiHubParty, int64, error)
	// LookupOcpiHubSender says what the list of the hub says of the party (codes in
	// capitals). It is never read from a replica: the hub may have sent the party a moment
	// ago.
	LookupOcpiHubSender(ctx context.Context, connectionId, countryCode, partyId string) (OcpiHubSender, error)
}

// ----- Push queue -----

type OcpiPushOperation string // PATCH < POST < PUT < DELETE (merge precedence)
type OcpiPushStatus string    // pending | in_flight | failed

const (
	OcpiPushPatch  OcpiPushOperation = "PATCH"
	OcpiPushPost   OcpiPushOperation = "POST"
	OcpiPushPut    OcpiPushOperation = "PUT"
	OcpiPushDelete OcpiPushOperation = "DELETE"

	OcpiPushPending  OcpiPushStatus = "pending"
	OcpiPushInFlight OcpiPushStatus = "in_flight"
	OcpiPushFailed   OcpiPushStatus = "failed"
)

// OcpiPushRank is the merge precedence of an operation: DELETE 4, PUT 3, POST 2, PATCH 1.
func OcpiPushRank(op OcpiPushOperation) int {
	switch op {
	case OcpiPushDelete:
		return 4
	case OcpiPushPut:
		return 3
	case OcpiPushPost:
		return 2
	}
	return 1
}

// MaxOcpiPushObjectKeyLength is the most bytes of the key of an object of a push.
const MaxOcpiPushObjectKeyLength = 255

type OcpiPushItem struct {
	Id            int64
	ConnectionId  string
	Module        string // locations | sessions | cdrs | tariffs | commands
	ObjectKey     string // module specific: "LOC", "LOC/EVSE", "LOC/EVSE/CONN", session id, cdr id, tariff id, ocpi command id
	Operation     OcpiPushOperation
	Payload       []byte  // optional pre-rendered JSON body; nil: the renderer reads current state at send time
	ToCountryCode *string // OCPI-to-*; nil: derived from the connection
	ToPartyId     *string
	Status        OcpiPushStatus
	Attempts      int
	NextAttemptAt time.Time
	ClaimedUntil  *time.Time
	LastError     *string
	CreatedAt     time.Time // when it was enqueued, or the later time that it was enqueued for: its age counts from then
	UpdatedAt     time.Time
}

// CheckOcpiPushOperation says what is wrong with an operation of a push, or nil.
func CheckOcpiPushOperation(op OcpiPushOperation) error {
	switch op {
	case OcpiPushPatch, OcpiPushPost, OcpiPushPut, OcpiPushDelete:
		return nil
	}
	return fmt.Errorf("ocpi push: unknown operation %q", op)
}

// CheckOcpiPushItem says what is wrong with an item that is to be enqueued, or nil.
func CheckOcpiPushItem(item *OcpiPushItem) error {
	switch {
	case item == nil:
		return errors.New("ocpi push: no item")
	case uuid.Validate(item.ConnectionId) != nil:
		return errors.New("ocpi push: the connection id is not a UUID")
	case item.Module == "" || len(item.Module) > MaxOcpiModuleLength:
		return fmt.Errorf("ocpi push: the module must have 1 to %d characters", MaxOcpiModuleLength)
	case item.ObjectKey == "" || len(item.ObjectKey) > MaxOcpiPushObjectKeyLength:
		return fmt.Errorf("ocpi push of %s: the object key must have 1 to %d bytes", item.Module, MaxOcpiPushObjectKeyLength)
	case item.Payload != nil && !json.Valid(item.Payload):
		return fmt.Errorf("ocpi push of %s %s: the payload is not JSON", item.Module, item.ObjectKey)
	case (item.ToCountryCode == nil) != (item.ToPartyId == nil):
		return fmt.Errorf("ocpi push of %s %s: the country code and the party id of OCPI-to come together", item.Module, item.ObjectKey)
	case item.ToCountryCode != nil && (len(*item.ToCountryCode) != 2 || len(*item.ToPartyId) != 3):
		return fmt.Errorf("ocpi push of %s %s: OCPI-to needs a country code of 2 and a party id of 3 characters", item.Module, item.ObjectKey)
	}
	return CheckOcpiPushOperation(item.Operation)
}

type OcpiPushStore interface {
	// EnqueueOcpiPush inserts a pending item (a zero NextAttemptAt is now), or merges into
	// the pending item with the same (connection_id, module, object_key): operation =
	// higher precedence of the two; payload = the new one when the new operation has >=
	// precedence, else kept; to_* = the new ones when set, else kept; next_attempt_at =
	// LEAST(existing, new) when the existing item has attempts = 0, else kept; created_at =
	// the earlier of the two. An in_flight item for the same key is never modified (a new
	// pending row is created).
	// ErrNotFound when the connection does not exist.
	EnqueueOcpiPush(ctx context.Context, item *OcpiPushItem) error
	// ClaimOcpiPushes marks up to limit due items in_flight with claimed_until = now+lease and
	// returns them ordered by (next_attempt_at, id). Due = pending with next_attempt_at <= now,
	// or in_flight with claimed_until < now (crashed worker). A pending item is not due while
	// another unexpired in_flight item has the same key. Concurrent callers never get the same item.
	// maxPerConnection is the most unexpired in_flight items that a connection has after
	// the claim, those of every caller together (concurrent claims can pass it by a few);
	// 0 is no limit. With modules only the items of those are claimed.
	ClaimOcpiPushes(ctx context.Context, now time.Time, lease time.Duration, limit, maxPerConnection int, modules ...string) ([]*OcpiPushItem, error)
	CompleteOcpiPush(ctx context.Context, id int64) error // deletes the row; ErrNotFound when there is none
	// RetryOcpiPush sets status=pending, attempts+1, operation, next_attempt_at, last_error (also used to
	// re-queue a failed item). When another pending item with the same key exists (enqueued while this one
	// was in flight), the retried item is merged into it instead (operation/payload by precedence, the
	// pending item's to_* when set, attempts = retried attempts + 1, next_attempt_at = nextAttemptAt, the
	// earlier created_at) and the retried row is deleted, so the partial unique index on pending keys is
	// never violated. ErrNotFound when there is no item with the id.
	RetryOcpiPush(ctx context.Context, id int64, operation OcpiPushOperation, nextAttemptAt time.Time, errMsg string) error
	FailOcpiPush(ctx context.Context, id int64, errMsg string) error // status=failed, attempts+1, kept for inspection; ErrNotFound
	// ListOcpiPushes returns the items of the connection with the status (all when empty)
	// ordered by id; a limit of 0 or less returns all of them.
	ListOcpiPushes(ctx context.Context, connectionId string, status OcpiPushStatus, limit int) ([]*OcpiPushItem, error)
	// DeleteOcpiPushes deletes pending/in_flight items of the connection for the given modules (all when empty).
	DeleteOcpiPushes(ctx context.Context, connectionId string, modules []string) (int64, error)
	// FailOcpiPushes marks pending items of the connection for the given modules (all when
	// empty) failed with errMsg.
	FailOcpiPushes(ctx context.Context, connectionId string, modules []string, errMsg string) (int64, error)
	// PurgeFailedOcpiPushes deletes the failed items that last changed before olderThan.
	PurgeFailedOcpiPushes(ctx context.Context, olderThan time.Time) (int64, error)
	// CountDueOcpiPushes counts the pending items with next_attempt_at <= now.
	CountDueOcpiPushes(ctx context.Context, now time.Time) (int64, error)
}

// ----- Location index (drives OCPI last_updated and date_from/date_to for locations) -----

// MaxOcpiLocationIdLength is the most characters of the id of a location in the index.
const MaxOcpiLocationIdLength = 36

type OcpiLocationIndexEntry struct {
	LocationId  string
	OrgId       string // the org of the party
	PartyRef    string
	Publish     bool
	LastUpdated time.Time
}

type OcpiLocationIndexFilter struct {
	PartyRef           string
	IncludeUnpublished bool
	UpdatedFrom        *time.Time // inclusive
	UpdatedTo          *time.Time // exclusive
}

type OcpiLocationIndexStore interface {
	// TouchOcpiLocation upserts the entry: party_ref, org_id and publish are overwritten,
	// last_updated = GREATEST(stored, entry.LastUpdated). The party must be a party of
	// entry.OrgId (ErrNotFound otherwise).
	TouchOcpiLocation(ctx context.Context, entry *OcpiLocationIndexEntry) error
	GetOcpiLocationIndex(ctx context.Context, locationId string) (*OcpiLocationIndexEntry, error)
	// ListOcpiLocationIndex returns entries ordered by (last_updated, location_id) and the
	// total count of the filter. A limit of 0 or less returns every entry from offset on.
	ListOcpiLocationIndex(ctx context.Context, filter OcpiLocationIndexFilter, offset, limit int) ([]*OcpiLocationIndexEntry, int64, error)
}

// CheckOcpiLocationIndexEntry says what is wrong with an entry that is to be stored, or nil.
func CheckOcpiLocationIndexEntry(e *OcpiLocationIndexEntry) error {
	switch {
	case e == nil:
		return errors.New("ocpi location index: no entry")
	case e.LocationId == "" || utf8.RuneCountInString(e.LocationId) > MaxOcpiLocationIdLength:
		return fmt.Errorf("ocpi location index: the location id must have 1 to %d characters", MaxOcpiLocationIdLength)
	case uuid.Validate(e.OrgId) != nil:
		return fmt.Errorf("ocpi location index %s: the org id is not a UUID", e.LocationId)
	case !validOcpiPartyRef(e.PartyRef):
		return fmt.Errorf("ocpi location index %s: the party must have 1 to %d characters", e.LocationId, MaxOcpiPartyRefLength)
	case e.LastUpdated.IsZero():
		return fmt.Errorf("ocpi location index %s: no time of the last update", e.LocationId)
	}
	return nil
}
