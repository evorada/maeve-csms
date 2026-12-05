// SPDX-License-Identifier: Apache-2.0

package store

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
)

// The widths of the columns of the presence ledger. What is longer is refused
// (CheckConnectorPresence): a key that is cut would name another connector.
const (
	MaxPresenceStationKeyLength = 80
	MaxPresenceSubjectKeyLength = 120
)

// ConnectorRef names a connector of a charge station as the asset model does, with the
// id that the inventory and the usage facts give it.
type ConnectorRef struct {
	// EvseId is the OCPP EVSE id; for OCPP 1.6 the 1.6 connector id.
	EvseId int
	// ConnectorId is the OCPP connector id within the EVSE; always 1 for OCPP 1.6.
	ConnectorId int
	// SubjectKey is the id of the connector in the inventory of its org and in the usage
	// facts (ConnectorSubjectKey).
	SubjectKey string
}

// ConnectorPresenceDay says that a connector was registered to an org on a UTC day on
// which its charge station was connected to the manager or talked to it. The times are
// times of the clock of the manager, never times that a charge station reported.
//
// A row belongs to the org that owned the charge station when the station was seen, and
// stays with it when the station moves to another org: a station that moves during a day
// has a row of that day with each of the two orgs.
type ConnectorPresenceDay struct {
	OrgId       string
	StationKey  string
	EvseId      int
	ConnectorId int
	// SubjectKey is the subject key of the connector when the station was last seen that
	// day: it changes when its EVSE gets a second connector or loses one.
	SubjectKey string
	// Day is the UTC day, as its midnight.
	Day time.Time
	// FirstSeen and LastSeen are the first and the last time of that day at which the
	// station was seen with the connector, in UTC, to the microsecond.
	FirstSeen time.Time
	LastSeen  time.Time
}

// PresenceStore keeps the presence ledger: one row for each org, charge station, connector
// and UTC day on which the connector was present. The ledger is what the usage of an org
// is counted from, and nothing else: it decides nothing about a station or a session.
type PresenceStore interface {
	// TouchConnectorPresence says that the charge station of the org was seen at seenAt
	// with the connectors: each of them gets its row of the UTC day of seenAt, or the row
	// that it has is widened (FirstSeen is the earliest and LastSeen the latest time that
	// it was touched with, SubjectKey the one of the latest). Touching again with the same
	// arguments changes nothing, and touches may arrive in any order and from several
	// instances at once. What it is given must pass CheckConnectorPresence; a connector
	// that is named more than once is written once. No connector writes nothing. It is
	// written in the transaction that ctx carries when it carries one.
	TouchConnectorPresence(ctx context.Context, orgId, stationKey string, connectors []ConnectorRef, seenAt time.Time) error
	// ListConnectorPresence returns every row of the org for the UTC day of day, ordered
	// byte by byte by subject key, then by station key, EVSE id and connector id; an
	// empty list when there is none.
	ListConnectorPresence(ctx context.Context, orgId string, day time.Time) ([]*ConnectorPresenceDay, error)
	// PruneConnectorPresence removes the rows of every org whose day is before the UTC
	// day of before, and returns how many it removed.
	PruneConnectorPresence(ctx context.Context, before time.Time) (int64, error)
	// DeleteConnectorPresenceForOrg removes every row of an org (the purge of a tenant)
	// and returns how many it removed.
	DeleteConnectorPresenceForOrg(ctx context.Context, orgId string) (int64, error)
}

// PresenceDay is the start (midnight UTC) of the UTC day of t: the day of the row of the
// presence ledger that a sighting at t belongs to.
func PresenceDay(t time.Time) time.Time {
	return MessageLogDay(t)
}

// PresenceTimestamp is a time as the presence ledger stores it: UTC, to the microsecond
// (the precision of PostgreSQL).
func PresenceTimestamp(t time.Time) time.Time {
	return MessageLogTimestamp(t)
}

// CheckConnectorPresence checks what TouchConnectorPresence is given: a store refuses what
// does not pass, and writes none of it.
func CheckConnectorPresence(orgId, stationKey string, connectors []ConnectorRef, seenAt time.Time) error {
	var problems []string
	if _, err := uuid.Parse(orgId); err != nil {
		problems = append(problems, fmt.Sprintf("org id %q is not a UUID", orgId))
	}
	if !validPresenceKey(stationKey, MaxPresenceStationKeyLength) {
		problems = append(problems, fmt.Sprintf("station key %q is not 1 to %d characters", stationKey, MaxPresenceStationKeyLength))
	}
	if seenAt.IsZero() {
		problems = append(problems, "no time")
	}
	for _, c := range connectors {
		if c.EvseId < 0 || c.EvseId > math.MaxInt32 {
			problems = append(problems, fmt.Sprintf("EVSE id %d is not 0 to %d", c.EvseId, math.MaxInt32))
		}
		if c.ConnectorId < 0 || c.ConnectorId > math.MaxInt32 {
			problems = append(problems, fmt.Sprintf("connector id %d is not 0 to %d", c.ConnectorId, math.MaxInt32))
		}
		if !validPresenceKey(c.SubjectKey, MaxPresenceSubjectKeyLength) {
			problems = append(problems, fmt.Sprintf("subject key %q of connector %d/%d is not 1 to %d characters",
				c.SubjectKey, c.EvseId, c.ConnectorId, MaxPresenceSubjectKeyLength))
		}
	}
	if len(problems) > 0 {
		return errors.New(strings.Join(problems, "; "))
	}
	return nil
}

// validPresenceKey reports whether key is a text of 1 to maxLength characters that a store
// can keep: valid UTF-8 without a zero character.
func validPresenceKey(key string, maxLength int) bool {
	n := utf8.RuneCountInString(key)
	return n >= 1 && n <= maxLength && utf8.ValidString(key) && strings.IndexByte(key, 0) < 0
}

// StorableConnectorRefs returns the connectors as a store writes them in one touch: each
// connector (EVSE id, connector id) once, with the subject key of its last mention, ordered
// by EVSE id and connector id. Every touch then takes the rows of a station in one order,
// so that two touches of a station at the same time cannot wait for each other.
func StorableConnectorRefs(connectors []ConnectorRef) []ConnectorRef {
	type connector struct{ evseId, connectorId int }
	last := make(map[connector]string, len(connectors))
	for _, c := range connectors {
		last[connector{c.EvseId, c.ConnectorId}] = c.SubjectKey
	}
	refs := make([]ConnectorRef, 0, len(last))
	for c, subjectKey := range last {
		refs = append(refs, ConnectorRef{EvseId: c.evseId, ConnectorId: c.connectorId, SubjectKey: subjectKey})
	}
	slices.SortFunc(refs, func(a, b ConnectorRef) int {
		return cmp.Or(cmp.Compare(a.EvseId, b.EvseId), cmp.Compare(a.ConnectorId, b.ConnectorId))
	})
	return refs
}
