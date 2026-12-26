// SPDX-License-Identifier: Apache-2.0

package status

import (
	"cmp"
	"context"
	"fmt"
	"math"
	"slices"
	"time"

	"github.com/thoughtworks/maeve-csms/manager/store"
)

// AvailabilityReport says how long a connector was in each state in a period, as the
// status history of the org shows it.
//
// The period is cut to whole seconds, and the seconds of the states add up to
// TotalSeconds: UnknownSeconds, OfflineSeconds and the values of StatusSeconds.
type AvailabilityReport struct {
	StationKey  string
	EvseId      int
	ConnectorId int
	// From and To are the period that the report is about: the one that was asked for,
	// in whole seconds, and not beyond the time of the report.
	From time.Time
	To   time.Time
	// TotalSeconds is the length of the period.
	TotalSeconds int64
	// UnknownSeconds is the time for which the history has no status of the connector:
	// before its first entry.
	UnknownSeconds int64
	// OfflineSeconds is the time for which the charge station was not connected.
	OfflineSeconds int64
	// StatusSeconds is the time in each status while the station was connected; a status
	// the connector never had in the period is not in it.
	StatusSeconds map[string]int64
	// AvailableSeconds is the time for which the connector could be used or was in use.
	AvailableSeconds int64
	// OccupiedSeconds is the time for which the connector was in use.
	OccupiedSeconds int64
	// AvailabilityPct is AvailableSeconds as a percentage of the time that is known
	// (TotalSeconds - UnknownSeconds), to two decimals; nil when nothing is known.
	AvailabilityPct *float64
	// OccupancyPct is OccupiedSeconds as a percentage of the time that is known and for
	// which the station was connected (TotalSeconds - UnknownSeconds - OfflineSeconds),
	// to two decimals; nil when there is no such time.
	OccupancyPct *float64
}

// ConnectorRef names a connector of a charge station. The EVSE id is 0 for OCPP 1.6.
type ConnectorRef struct {
	EvseId      int
	ConnectorId int
}

// The statuses in which a connector counts as available (it can be used, or is in use)
// and as occupied (it is in use). Unavailable, Faulted and the time for which the station
// is not connected count as neither; the time that is unknown is left out of the
// percentages.
var (
	availableStatuses = map[string]bool{
		string(store.ConnectorStatusAvailable):     true,
		string(store.ConnectorStatusPreparing):     true,
		string(store.ConnectorStatusCharging):      true,
		string(store.ConnectorStatusSuspendedEV):   true,
		string(store.ConnectorStatusSuspendedEVSE): true,
		string(store.ConnectorStatusFinishing):     true,
		string(store.ConnectorStatusReserved):      true,
		string(store.ConnectorStatusOccupied):      true,
	}
	occupiedStatuses = map[string]bool{
		string(store.ConnectorStatusPreparing):     true,
		string(store.ConnectorStatusCharging):      true,
		string(store.ConnectorStatusSuspendedEV):   true,
		string(store.ConnectorStatusSuspendedEVSE): true,
		string(store.ConnectorStatusFinishing):     true,
		string(store.ConnectorStatusOccupied):      true,
	}
)

// ConnectorAvailability works out the availability of one connector of a charge station
// between from and to, from the entries of the status history that belong to the org.
// See StationAvailability.
func ConnectorAvailability(ctx context.Context, h store.StatusHistoryStore, orgId, stationKey string, evseId, connectorId int, from, to, now time.Time) (*AvailabilityReport, error) {
	reports, err := StationAvailability(ctx, h, orgId, stationKey, []ConnectorRef{{EvseId: evseId, ConnectorId: connectorId}}, from, to, now)
	if err != nil {
		return nil, err
	}
	return reports[0], nil
}

// StationAvailability works out the availability of connectors of one charge station
// between from and to, one report for each of them, in their order.
//
// Three timelines of the history say what state a connector is in at a time: the
// connections of the station, the status of the station as a whole (connector 0 of
// OCPP 1.6) and the status of the connector. The connector is
//
//   - offline, while the station is not connected (a station whose connections have no
//     entry yet counts as connected);
//   - else in the status of the station as a whole, while that is Unavailable or Faulted;
//   - else in its own status;
//   - unknown, before its first status.
//
// Only the entries of the org count: when the station belonged to another org before, the
// time before the first entry of this org is unknown (or offline). A period that reaches
// beyond now ends at now: what the connector will do is not known. The times are cut to
// whole seconds.
func StationAvailability(ctx context.Context, h store.StatusHistoryStore, orgId, stationKey string, connectors []ConnectorRef, from, to, now time.Time) ([]*AvailabilityReport, error) {
	from, to = from.UTC().Truncate(time.Second), to.UTC().Truncate(time.Second)
	if now = now.UTC().Truncate(time.Second); to.After(now) {
		to = now
	}
	if to.Before(from) {
		to = from
	}

	load := func(kind store.StatusHistoryKind, evseId, connectorId int) (timeline, error) {
		return loadTimeline(ctx, h, orgId, stationKey, kind, evseId, connectorId, from, to)
	}
	connections, err := load(store.StatusHistoryKindConnectivity, 0, 0)
	if err != nil {
		return nil, err
	}
	station, err := load(store.StatusHistoryKindConnector, 0, 0)
	if err != nil {
		return nil, err
	}

	reports := make([]*AvailabilityReport, 0, len(connectors))
	for _, c := range connectors {
		connector := station
		if c.EvseId != 0 || c.ConnectorId != 0 {
			connector, err = load(store.StatusHistoryKindConnector, c.EvseId, c.ConnectorId)
			if err != nil {
				return nil, err
			}
		}
		report := &AvailabilityReport{
			StationKey:    stationKey,
			EvseId:        c.EvseId,
			ConnectorId:   c.ConnectorId,
			From:          from,
			To:            to,
			TotalSeconds:  int64(to.Sub(from) / time.Second),
			StatusSeconds: map[string]int64{},
		}
		sweep(report, connections, station, connector)
		reports = append(reports, report)
	}
	return reports, nil
}

// change is a status that a timeline has from a time on.
type change struct {
	at     time.Time // in whole seconds, not before the start of the period
	status string
}

// timeline is the statuses of one subject in a period, in the order of their times: the
// one that it had when the period started, when the history knows it, and its changes in
// the period.
type timeline []change

// loadTimeline reads a timeline of a period from the history: the last entry before the
// period, which is the status at its start, and the entries in it.
func loadTimeline(ctx context.Context, h store.StatusHistoryStore, orgId, stationKey string, kind store.StatusHistoryKind, evseId, connectorId int, from, to time.Time) (timeline, error) {
	before, err := h.LastStatusBefore(ctx, orgId, stationKey, kind, evseId, connectorId, from)
	if err != nil {
		return nil, fmt.Errorf("availability of charge station %s: %w", stationKey, err)
	}
	var entries []*store.StatusHistoryEntry
	if to.After(from) {
		entries, err = h.ListStatusHistoryRange(ctx, orgId, stationKey, kind, evseId, connectorId, from, to)
		if err != nil {
			return nil, fmt.Errorf("availability of charge station %s: %w", stationKey, err)
		}
	}

	line := make(timeline, 0, len(entries)+1)
	if before != nil {
		line = append(line, change{at: from, status: before.Status})
	}
	for _, e := range entries {
		at := e.EffectiveAt.UTC().Truncate(time.Second)
		if at.Before(from) {
			at = from
		}
		line = append(line, change{at: at, status: e.Status})
	}
	return line, nil
}

// cursor walks a timeline in the order of time.
type cursor struct {
	line   timeline
	next   int
	status string // "" before the first change
}

// advance takes every change up to and including at, and returns the time of the change
// after them (the zero time when there is none).
func (c *cursor) advance(at time.Time) time.Time {
	for c.next < len(c.line) && !c.line[c.next].at.After(at) {
		c.status = c.line[c.next].status
		c.next++
	}
	if c.next < len(c.line) {
		return c.line[c.next].at
	}
	return time.Time{}
}

// sweep adds the seconds of the period of the report to its states, from the timelines of
// the connections of the station, of the station as a whole and of the connector, and
// works out the percentages.
func sweep(report *AvailabilityReport, connections, station, connector timeline) {
	cursors := []*cursor{{line: connections}, {line: station}, {line: connector}}

	for at := report.From; at.Before(report.To); {
		// the segment starts at at and ends at the next change of any timeline
		end := report.To
		for _, c := range cursors {
			if next := c.advance(at); !next.IsZero() && next.Before(end) {
				end = next
			}
		}
		seconds := int64(end.Sub(at) / time.Second)
		at = end

		connectivity, stationStatus, connectorStatus := cursors[0].status, cursors[1].status, cursors[2].status
		status := connectorStatus
		if stationStatus == string(store.ConnectorStatusUnavailable) || stationStatus == string(store.ConnectorStatusFaulted) {
			status = stationStatus
		}
		switch {
		case connectivity == store.ConnectivityDisconnected:
			report.OfflineSeconds += seconds
		case status == "":
			report.UnknownSeconds += seconds
		default:
			report.StatusSeconds[status] += seconds
			if availableStatuses[status] {
				report.AvailableSeconds += seconds
			}
			if occupiedStatuses[status] {
				report.OccupiedSeconds += seconds
			}
		}
	}

	known := report.TotalSeconds - report.UnknownSeconds
	report.AvailabilityPct = percentage(report.AvailableSeconds, known)
	report.OccupancyPct = percentage(report.OccupiedSeconds, known-report.OfflineSeconds)
}

// percentage is part as a percentage of whole, to two decimals; nil when whole is not
// positive.
func percentage(part, whole int64) *float64 {
	if whole <= 0 {
		return nil
	}
	pct := math.Round(float64(part)/float64(whole)*10000) / 100
	return &pct
}

// ConnectorRefs returns the connectors that have a current status, without the station
// or an EVSE as a whole (connector 0), in the order of their EVSE ids and connector ids.
// The EVSE id is 0 for the connectors of OCPP 1.6.
func ConnectorRefs(statuses []*store.ConnectorStatus) []ConnectorRef {
	refs := make([]ConnectorRef, 0, len(statuses))
	for _, s := range statuses {
		if s != nil && s.ConnectorId > 0 {
			refs = append(refs, ConnectorRef{EvseId: s.EvseId, ConnectorId: s.ConnectorId})
		}
	}
	slices.SortFunc(refs, func(a, b ConnectorRef) int { return cmp.Or(a.EvseId-b.EvseId, a.ConnectorId-b.ConnectorId) })
	return slices.Compact(refs)
}
