// SPDX-License-Identifier: Apache-2.0

package store

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
)

// StatusHistoryKind says what an entry of the status history is about.
type StatusHistoryKind string

const (
	// StatusHistoryKindConnector is a status that a charge station reported for one of
	// its connectors, or for itself (connector 0).
	StatusHistoryKindConnector StatusHistoryKind = "connector"
	// StatusHistoryKindConnectivity is the connection of a charge station that opened or
	// closed.
	StatusHistoryKindConnectivity StatusHistoryKind = "connectivity"
)

// The statuses of the entries of the kind connectivity.
const (
	ConnectivityConnected    = "Connected"
	ConnectivityDisconnected = "Disconnected"
)

// The widths of the status history columns. The station key and the status are set by the
// manager and refused when they are longer (CheckStatusHistoryEntry). The error code comes
// from the charge station, so a longer one is cut to the width when it is stored
// (StorableStatusHistoryEntry).
const (
	MaxStatusHistoryStationKeyLength = 80
	MaxStatusHistoryStatusLength     = 32
	MaxStatusHistoryErrorCodeLength  = 64
)

// MaxStatusHistoryQueryLimit is the largest page that ListStatusHistory returns.
const MaxStatusHistoryQueryLimit = 1000

// StatusHistoryEntry is one change in the history of a charge station: a connector that
// reported another status, error code or vendor error code (kind connector), or the
// connection of the station that opened or closed (kind connectivity).
//
// An entry belongs to the org that owned the charge station when the entry was recorded,
// and stays with it when the station moves to another org.
type StatusHistoryEntry struct {
	Id               int64 // assigned by the store
	OrgId            string
	StationKey       string
	EvseId           int // 0 for OCPP 1.6 and for the entries about the whole station
	ConnectorId      int // 0 = the whole station (connector 0 of OCPP 1.6, connectivity)
	Kind             StatusHistoryKind
	Status           string     // a ConnectorStatusType, or Connected/Disconnected
	ErrorCode        *string    // the errorCode of OCPP 1.6; nil for connectivity
	Info             *string    // what the charge station said about the status
	VendorId         *string    // the vendor of VendorErrorCode
	VendorErrorCode  *string    // the error code of the vendor
	StationTimestamp *time.Time // the time that the charge station gave, when it gave one
	EffectiveAt      time.Time  // the time of the change, which orders the history
	RecordedAt       time.Time  // when the manager stored it; the store sets it when it is zero
}

// StatusHistoryCursor is the position of an entry in the order of ListStatusHistory.
type StatusHistoryCursor struct {
	EffectiveAt time.Time
	Id          int64
}

// StatusHistoryQuery selects the entries of one charge station of one org in a period.
type StatusHistoryQuery struct {
	OrgId       string               // required
	StationKey  string               // required
	Kind        *StatusHistoryKind   // nil = both kinds
	EvseId      *int                 // nil = every EVSE
	ConnectorId *int                 // nil = every connector
	From        time.Time            // EffectiveAt at or after it, required
	To          time.Time            // EffectiveAt before it, required
	After       *StatusHistoryCursor // keyset: entries strictly older than the cursor
	Limit       int                  // 1..MaxStatusHistoryQueryLimit
}

// StatusHistoryPage is a page of the status history.
type StatusHistoryPage struct {
	Entries []*StatusHistoryEntry // newest first
	Next    *StatusHistoryCursor  // nil when there are no more entries
}

// StatusHistoryStore keeps the changes of the statuses of the connectors and of the
// connections of the charge stations, per org and station.
//
// A subject is what one timeline is about: the connector (EVSE id, connector id) of a
// station for the kind connector, with connector 0 for the station as a whole, and the
// station (0, 0) for the kind connectivity. Every read names the org: the entries that
// were recorded while another org owned the station are not among its results.
type StatusHistoryStore interface {
	// AppendStatusHistory writes one entry, in the transaction that ctx carries when it
	// carries one. The entry must pass CheckStatusHistoryEntry and is stored as
	// StorableStatusHistoryEntry makes it. The store sets the Id of the entry, its
	// EffectiveAt and StationTimestamp to the stored times (UTC, to the microsecond) and
	// its RecordedAt (now, when the entry has none).
	AppendStatusHistory(ctx context.Context, entry *StatusHistoryEntry) error
	// ListStatusHistory returns a page of the entries of a station, newest first (by
	// EffectiveAt, then Id). The query must pass CheckStatusHistoryQuery.
	ListStatusHistory(ctx context.Context, q StatusHistoryQuery) (*StatusHistoryPage, error)
	// LastStatusBefore returns the newest entry of a subject with EffectiveAt < at (of
	// those at the same time, the one stored last), or nil when there is none.
	LastStatusBefore(ctx context.Context, orgId, stationKey string, kind StatusHistoryKind, evseId, connectorId int, at time.Time) (*StatusHistoryEntry, error)
	// ListStatusHistoryRange returns all entries of a subject with EffectiveAt in
	// [from, to), oldest first (by EffectiveAt, then Id). It has no limit: it is what the
	// availability of a connector is worked out from.
	ListStatusHistoryRange(ctx context.Context, orgId, stationKey string, kind StatusHistoryKind, evseId, connectorId int, from, to time.Time) ([]*StatusHistoryEntry, error)
	// PruneStatusHistory removes the entries of every org with EffectiveAt < before and
	// returns how many it removed.
	PruneStatusHistory(ctx context.Context, before time.Time) (int64, error)
	// DeleteStatusHistoryForOrg removes every entry of an org (the purge of a tenant) and
	// returns how many it removed.
	DeleteStatusHistoryForOrg(ctx context.Context, orgId string) (int64, error)
}

// StatusHistoryTimestamp is a time as the status history stores it and compares it: UTC,
// to the microsecond (the precision of PostgreSQL), so that a cursor made from an entry
// that was read back matches that entry exactly.
func StatusHistoryTimestamp(t time.Time) time.Time {
	return t.UTC().Truncate(time.Microsecond)
}

// EncodeStatusHistoryCursor returns the cursor of a page of the status history that starts
// after the entry at c: the time and the id of that entry, as the cursor of a page of the
// message log has them (EncodeMessageLogCursor).
func EncodeStatusHistoryCursor(c StatusHistoryCursor) string {
	return encodeTimeIdCursor(c.EffectiveAt, c.Id)
}

// DecodeStatusHistoryCursor returns the position after which a page of the status history
// starts; it is nil for "", the first page. A cursor that EncodeStatusHistoryCursor did
// not make is an error wrapping ErrInvalidCursor.
func DecodeStatusHistoryCursor(cursor string) (*StatusHistoryCursor, error) {
	if cursor == "" {
		return nil, nil
	}
	at, id, err := decodeTimeIdCursor(cursor)
	if err != nil {
		return nil, err
	}
	return &StatusHistoryCursor{EffectiveAt: at, Id: id}, nil
}

// validStatusHistoryKind reports whether kind is one of the kinds of the status history.
func validStatusHistoryKind(kind StatusHistoryKind) bool {
	return kind == StatusHistoryKindConnector || kind == StatusHistoryKindConnectivity
}

// CheckStatusHistoryEntry checks what the manager sets in an entry: a store refuses an
// entry that does not pass. What the charge station sends (the error code, the info, the
// vendor fields) is not checked: StorableStatusHistoryEntry makes it storable.
func CheckStatusHistoryEntry(e *StatusHistoryEntry) error {
	if e == nil {
		return errors.New("no entry")
	}
	var problems []string
	if _, err := uuid.Parse(e.OrgId); err != nil {
		problems = append(problems, fmt.Sprintf("org id %q is not a UUID", e.OrgId))
	}
	if n := utf8.RuneCountInString(e.StationKey); n == 0 || n > MaxStatusHistoryStationKeyLength || !utf8.ValidString(e.StationKey) {
		problems = append(problems, fmt.Sprintf("station key %q is not 1 to %d characters", e.StationKey, MaxStatusHistoryStationKeyLength))
	}
	if !validStatusHistoryKind(e.Kind) {
		problems = append(problems, fmt.Sprintf("kind %q is not %q or %q", e.Kind, StatusHistoryKindConnector, StatusHistoryKindConnectivity))
	}
	if n := utf8.RuneCountInString(e.Status); n == 0 || n > MaxStatusHistoryStatusLength || !utf8.ValidString(e.Status) || strings.IndexByte(e.Status, 0) >= 0 {
		problems = append(problems, fmt.Sprintf("status %q is not 1 to %d characters", e.Status, MaxStatusHistoryStatusLength))
	}
	if e.EvseId < 0 || e.EvseId > math.MaxInt32 {
		problems = append(problems, fmt.Sprintf("EVSE id %d is not 0 to %d", e.EvseId, math.MaxInt32))
	}
	if e.ConnectorId < 0 || e.ConnectorId > math.MaxInt32 {
		problems = append(problems, fmt.Sprintf("connector id %d is not 0 to %d", e.ConnectorId, math.MaxInt32))
	}
	if e.Kind == StatusHistoryKindConnectivity {
		if e.EvseId != 0 || e.ConnectorId != 0 {
			problems = append(problems, "a connectivity entry is about the whole station: its EVSE id and its connector id must be 0")
		}
		if e.Status != ConnectivityConnected && e.Status != ConnectivityDisconnected {
			problems = append(problems, fmt.Sprintf("the status of a connectivity entry must be %q or %q", ConnectivityConnected, ConnectivityDisconnected))
		}
	}
	if e.EffectiveAt.IsZero() {
		problems = append(problems, "no effective time")
	}
	if len(problems) > 0 {
		return errors.New(strings.Join(problems, "; "))
	}
	return nil
}

// StorableStatusHistoryEntry returns the copy of an entry that passed
// CheckStatusHistoryEntry that a store keeps: the org id in its canonical form, the times
// as StatusHistoryTimestamp, and what the charge station sent made storable
// (SanitizeMessageLogText): the error code, the info, the vendor id and the vendor error
// code are valid UTF-8 without a zero character, the error code cut to the width of its
// column, and an empty one of them is none (nil). The copy has no Id, and the RecordedAt
// that it was given.
func StorableStatusHistoryEntry(e *StatusHistoryEntry) *StatusHistoryEntry {
	c := *e
	c.Id = 0
	if orgId, err := uuid.Parse(e.OrgId); err == nil {
		c.OrgId = orgId.String()
	}
	c.ErrorCode = sanitizedText(e.ErrorCode, MaxStatusHistoryErrorCodeLength)
	c.Info = sanitizedText(e.Info, 0)
	c.VendorId = sanitizedText(e.VendorId, 0)
	c.VendorErrorCode = sanitizedText(e.VendorErrorCode, 0)
	if e.StationTimestamp != nil {
		at := StatusHistoryTimestamp(*e.StationTimestamp)
		c.StationTimestamp = &at
	}
	c.EffectiveAt = StatusHistoryTimestamp(e.EffectiveAt)
	if !e.RecordedAt.IsZero() {
		c.RecordedAt = StatusHistoryTimestamp(e.RecordedAt)
	}
	return &c
}

// sanitizedText is a copy of a text of a charge station that a store can keep
// (SanitizeMessageLogText); nil for nil and for an empty text.
func sanitizedText(s *string, maxLength int) *string {
	if s == nil || *s == "" {
		return nil
	}
	text := SanitizeMessageLogText(*s, maxLength)
	return &text
}

// CheckStatusHistoryQuery checks the fields of a query that are required, its filters and
// its limit.
func CheckStatusHistoryQuery(q StatusHistoryQuery) error {
	var problems []string
	if _, err := uuid.Parse(q.OrgId); err != nil {
		problems = append(problems, fmt.Sprintf("org id %q is not a UUID", q.OrgId))
	}
	if q.StationKey == "" {
		problems = append(problems, "no station key")
	}
	if q.Kind != nil && !validStatusHistoryKind(*q.Kind) {
		problems = append(problems, fmt.Sprintf("kind %q is not %q or %q", *q.Kind, StatusHistoryKindConnector, StatusHistoryKindConnectivity))
	}
	if q.EvseId != nil && (*q.EvseId < 0 || *q.EvseId > math.MaxInt32) {
		problems = append(problems, fmt.Sprintf("EVSE id %d is not 0 to %d", *q.EvseId, math.MaxInt32))
	}
	if q.ConnectorId != nil && (*q.ConnectorId < 0 || *q.ConnectorId > math.MaxInt32) {
		problems = append(problems, fmt.Sprintf("connector id %d is not 0 to %d", *q.ConnectorId, math.MaxInt32))
	}
	if q.From.IsZero() || q.To.IsZero() {
		problems = append(problems, "no time range")
	}
	if q.Limit < 1 || q.Limit > MaxStatusHistoryQueryLimit {
		problems = append(problems, fmt.Sprintf("limit %d is not 1 to %d", q.Limit, MaxStatusHistoryQueryLimit))
	}
	if len(problems) > 0 {
		return errors.New(strings.Join(problems, "; "))
	}
	return nil
}

// CheckStatusHistorySubject checks what names the subject of LastStatusBefore and
// ListStatusHistoryRange.
func CheckStatusHistorySubject(orgId, stationKey string, kind StatusHistoryKind, evseId, connectorId int) error {
	var problems []string
	if _, err := uuid.Parse(orgId); err != nil {
		problems = append(problems, fmt.Sprintf("org id %q is not a UUID", orgId))
	}
	if stationKey == "" {
		problems = append(problems, "no station key")
	}
	if !validStatusHistoryKind(kind) {
		problems = append(problems, fmt.Sprintf("kind %q is not %q or %q", kind, StatusHistoryKindConnector, StatusHistoryKindConnectivity))
	}
	if evseId < 0 || evseId > math.MaxInt32 {
		problems = append(problems, fmt.Sprintf("EVSE id %d is not 0 to %d", evseId, math.MaxInt32))
	}
	if connectorId < 0 || connectorId > math.MaxInt32 {
		problems = append(problems, fmt.Sprintf("connector id %d is not 0 to %d", connectorId, math.MaxInt32))
	}
	if len(problems) > 0 {
		return errors.New(strings.Join(problems, "; "))
	}
	return nil
}
