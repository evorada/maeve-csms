// SPDX-License-Identifier: Apache-2.0

package status_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/utils/clock"

	"github.com/thoughtworks/maeve-csms/manager/status"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/store/inmemory"
)

// day is the day of the availability tests; the reports are made a week later.
var (
	day       = time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	reportsAt = day.AddDate(0, 0, 7)
)

// at is a time on the day of the tests, "15:04" or "15:04:05".
func at(t *testing.T, clockTime string) time.Time {
	t.Helper()
	layout := "15:04"
	if len(clockTime) > len(layout) {
		layout = "15:04:05"
	}
	parsed, err := time.Parse(layout, clockTime)
	require.NoError(t, err)
	return day.Add(parsed.Sub(time.Date(0, 1, 1, 0, 0, 0, 0, time.UTC)))
}

// change is an entry of the history of the tests: "connectivity", "station" (connector 0)
// or the number of a connector, a time of the day (or a full time), and a status.
type change struct {
	subject string
	at      string
	status  string
}

func newHistory(t *testing.T, changes ...change) *inmemory.Store {
	t.Helper()
	s := inmemory.NewStore(clock.RealClock{})
	appendChanges(t, s, orgA, changes...)
	return s
}

func appendChanges(t *testing.T, s store.StatusHistoryStore, orgId string, changes ...change) {
	t.Helper()
	for _, c := range changes {
		entry := &store.StatusHistoryEntry{OrgId: orgId, StationKey: stationKey, Status: c.status}
		switch c.subject {
		case "connectivity":
			entry.Kind = store.StatusHistoryKindConnectivity
		case "station":
			entry.Kind = store.StatusHistoryKindConnector
		default:
			entry.Kind = store.StatusHistoryKindConnector
			entry.ConnectorId = int(c.subject[0] - '0')
		}
		if full, err := time.Parse(time.RFC3339Nano, c.at); err == nil {
			entry.EffectiveAt = full
		} else {
			entry.EffectiveAt = at(t, c.at)
		}
		require.NoError(t, s.AppendStatusHistory(context.Background(), entry))
	}
}

const hour = int64(3600)

func TestConnectorAvailability(t *testing.T) {
	type want struct {
		total, unknown, offline, available, occupied int64
		statuses                                     map[string]int64
		availabilityPct, occupancyPct                *float64
	}
	for name, c := range map[string]struct {
		history   []change
		connector int
		from, to  string // times of the day; the whole day without them
		want      want
	}{
		"available for the whole period": {
			history:   []change{{"1", "2026-11-30T08:00:00Z", "Available"}},
			connector: 1,
			want: want{total: 24 * hour, available: 24 * hour, statuses: map[string]int64{"Available": 24 * hour},
				availabilityPct: ptr(100.0), occupancyPct: ptr(0.0)},
		},
		"2 hours faulted in 24": {
			history: []change{
				{"1", "2026-11-30T08:00:00Z", "Available"},
				{"1", "10:00", "Faulted"},
				{"1", "12:00", "Available"},
			},
			connector: 1,
			want: want{total: 24 * hour, available: 22 * hour,
				statuses:        map[string]int64{"Available": 22 * hour, "Faulted": 2 * hour},
				availabilityPct: ptr(91.67), occupancyPct: ptr(0.0)},
		},
		"a session": {
			history: []change{
				{"1", "2026-11-30T08:00:00Z", "Available"},
				{"1", "09:00", "Preparing"},
				{"1", "09:01", "Charging"},
				{"1", "11:00", "SuspendedEV"},
				{"1", "11:30", "Finishing"},
				{"1", "11:35", "Available"},
				{"1", "20:00", "Reserved"},
				{"1", "21:00", "Unavailable"},
			},
			connector: 1,
			want: want{total: 24 * hour, available: 21 * hour, occupied: 2*hour + 35*60,
				statuses: map[string]int64{
					"Available": 9*hour + 8*hour + 25*60, "Preparing": 60, "Charging": 2*hour - 60, "SuspendedEV": 30 * 60,
					"Finishing": 5 * 60, "Reserved": hour, "Unavailable": 3 * hour,
				},
				availabilityPct: ptr(87.5), occupancyPct: ptr(10.76)},
		},
		"the station offline overrides the status of the connector": {
			history: []change{
				{"connectivity", "2026-11-30T08:00:00Z", "Connected"},
				{"1", "2026-11-30T08:00:01Z", "Charging"},
				{"connectivity", "06:00", "Disconnected"},
				{"connectivity", "12:00", "Connected"},
			},
			connector: 1,
			want: want{total: 24 * hour, offline: 6 * hour, available: 18 * hour, occupied: 18 * hour,
				statuses:        map[string]int64{"Charging": 18 * hour},
				availabilityPct: ptr(75.0), occupancyPct: ptr(100.0)},
		},
		"a station that was disconnected before the period": {
			history: []change{
				{"1", "2026-11-30T08:00:00Z", "Available"},
				{"connectivity", "2026-11-30T09:00:00Z", "Disconnected"},
			},
			connector: 1,
			want: want{total: 24 * hour, offline: 24 * hour, statuses: map[string]int64{},
				availabilityPct: ptr(0.0)},
		},
		"the station as a whole unavailable overrides the status of the connector": {
			history: []change{
				{"station", "2026-11-30T08:00:00Z", "Available"},
				{"1", "2026-11-30T08:00:00Z", "Available"},
				{"station", "06:00", "Unavailable"},
				{"station", "09:00", "Available"},
				{"station", "22:00", "Faulted"},
			},
			connector: 1,
			want: want{total: 24 * hour, available: 19 * hour,
				statuses:        map[string]int64{"Available": 19 * hour, "Unavailable": 3 * hour, "Faulted": 2 * hour},
				availabilityPct: ptr(79.17), occupancyPct: ptr(0.0)},
		},
		"another status of the station as a whole does not": {
			history: []change{
				{"station", "2026-11-30T08:00:00Z", "Charging"},
				{"1", "2026-11-30T08:00:00Z", "Available"},
			},
			connector: 1,
			want: want{total: 24 * hour, available: 24 * hour, statuses: map[string]int64{"Available": 24 * hour},
				availabilityPct: ptr(100.0), occupancyPct: ptr(0.0)},
		},
		"the station as a whole unavailable while the connector has no status yet": {
			history: []change{
				{"station", "2026-11-30T08:00:00Z", "Unavailable"},
			},
			connector: 1,
			want: want{total: 24 * hour, statuses: map[string]int64{"Unavailable": 24 * hour},
				availabilityPct: ptr(0.0), occupancyPct: ptr(0.0)},
		},
		"no status before the period: the unknown time is left out": {
			history: []change{
				{"1", "18:00", "Available"},
				{"1", "21:00", "Faulted"},
			},
			connector: 1,
			want: want{total: 24 * hour, unknown: 18 * hour, available: 3 * hour,
				statuses:        map[string]int64{"Available": 3 * hour, "Faulted": 3 * hour},
				availabilityPct: ptr(50.0), occupancyPct: ptr(0.0)},
		},
		"a status exactly at the start of the period": {
			history:   []change{{"1", "00:00", "Charging"}},
			connector: 1,
			want: want{total: 24 * hour, available: 24 * hour, occupied: 24 * hour, statuses: map[string]int64{"Charging": 24 * hour},
				availabilityPct: ptr(100.0), occupancyPct: ptr(100.0)},
		},
		"a status exactly at the end of the period is not in it": {
			history: []change{
				{"1", "2026-11-30T08:00:00Z", "Available"},
				{"1", "2026-12-02T00:00:00Z", "Faulted"},
			},
			connector: 1,
			want: want{total: 24 * hour, available: 24 * hour, statuses: map[string]int64{"Available": 24 * hour},
				availabilityPct: ptr(100.0), occupancyPct: ptr(0.0)},
		},
		"no history": {
			connector: 1,
			want:      want{total: 24 * hour, unknown: 24 * hour, statuses: map[string]int64{}},
		},
		"offline with no status at all": {
			history: []change{
				{"connectivity", "12:00", "Disconnected"},
			},
			connector: 1,
			want: want{total: 24 * hour, unknown: 12 * hour, offline: 12 * hour, statuses: map[string]int64{},
				availabilityPct: ptr(0.0)},
		},
		"another connector and the changes of another one do not count": {
			history: []change{
				{"1", "2026-11-30T08:00:00Z", "Available"},
				{"2", "2026-11-30T08:00:00Z", "Faulted"},
				{"2", "12:00", "Charging"},
			},
			connector: 1,
			want: want{total: 24 * hour, available: 24 * hour, statuses: map[string]int64{"Available": 24 * hour},
				availabilityPct: ptr(100.0), occupancyPct: ptr(0.0)},
		},
		"the station as a whole": {
			history: []change{
				{"station", "2026-11-30T08:00:00Z", "Available"},
				{"station", "12:00", "Unavailable"},
				{"1", "2026-11-30T08:00:00Z", "Charging"},
			},
			connector: 0,
			want: want{total: 24 * hour, available: 12 * hour,
				statuses:        map[string]int64{"Available": 12 * hour, "Unavailable": 12 * hour},
				availabilityPct: ptr(50.0), occupancyPct: ptr(0.0)},
		},
		"a part of the day": {
			history: []change{
				{"1", "2026-11-30T08:00:00Z", "Available"},
				{"1", "10:00", "Charging"},
				{"1", "12:00", "Available"},
			},
			connector: 1,
			from:      "09:00", to: "11:00",
			want: want{total: 2 * hour, available: 2 * hour, occupied: hour,
				statuses:        map[string]int64{"Available": hour, "Charging": hour},
				availabilityPct: ptr(100.0), occupancyPct: ptr(50.0)},
		},
		"changes within a second: the last one counts from that second": {
			history: []change{
				{"1", "2026-12-01T10:00:00.2Z", "Preparing"},
				{"1", "2026-12-01T10:00:00.7Z", "Charging"},
				{"1", "2026-12-01T10:00:01.9Z", "Finishing"},
			},
			connector: 1,
			from:      "10:00", to: "10:00:10",
			want: want{total: 10, available: 10, occupied: 10,
				statuses:        map[string]int64{"Charging": 1, "Finishing": 9},
				availabilityPct: ptr(100.0), occupancyPct: ptr(100.0)},
		},
		"a status that the manager does not know": {
			history:   []change{{"1", "00:00", "Sleeping"}},
			connector: 1,
			want: want{total: 24 * hour, statuses: map[string]int64{"Sleeping": 24 * hour},
				availabilityPct: ptr(0.0), occupancyPct: ptr(0.0)},
		},
		"connections that have no entry yet count as connected": {
			history: []change{
				{"1", "2026-11-30T08:00:00Z", "Available"},
				{"connectivity", "23:00", "Disconnected"},
			},
			connector: 1,
			want: want{total: 24 * hour, offline: hour, available: 23 * hour, statuses: map[string]int64{"Available": 23 * hour},
				availabilityPct: ptr(95.83), occupancyPct: ptr(0.0)},
		},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHistory(t, c.history...)
			from, to := day, day.AddDate(0, 0, 1)
			if c.from != "" {
				from, to = at(t, c.from), at(t, c.to)
			}

			report, err := status.ConnectorAvailability(context.Background(), h, orgA, stationKey, 0, c.connector, from, to, reportsAt)
			require.NoError(t, err)

			assert.Equal(t, &status.AvailabilityReport{
				StationKey:       stationKey,
				ConnectorId:      c.connector,
				From:             from,
				To:               to,
				TotalSeconds:     c.want.total,
				UnknownSeconds:   c.want.unknown,
				OfflineSeconds:   c.want.offline,
				StatusSeconds:    c.want.statuses,
				AvailableSeconds: c.want.available,
				OccupiedSeconds:  c.want.occupied,
				AvailabilityPct:  c.want.availabilityPct,
				OccupancyPct:     c.want.occupancyPct,
			}, report)

			// the seconds of the states add up to the period
			sum := report.UnknownSeconds + report.OfflineSeconds
			for _, seconds := range report.StatusSeconds {
				sum += seconds
			}
			assert.Equal(t, report.TotalSeconds, sum)
		})
	}
}

func TestAvailabilityOfAPeriodThatReachesBeyondNow(t *testing.T) {
	h := newHistory(t, change{"1", "2026-11-30T08:00:00Z", "Available"}, change{"1", "06:00", "Charging"})
	ctx := context.Background()
	now := at(t, "12:00:00").Add(300 * time.Millisecond)

	// the period ends now, in whole seconds: what the connector does later is not known
	report, err := status.ConnectorAvailability(ctx, h, orgA, stationKey, 0, 1, day, day.AddDate(0, 0, 30), now)
	require.NoError(t, err)
	assert.Equal(t, day, report.From)
	assert.Equal(t, at(t, "12:00"), report.To)
	assert.Equal(t, 12*hour, report.TotalSeconds)
	assert.Equal(t, map[string]int64{"Available": 6 * hour, "Charging": 6 * hour}, report.StatusSeconds)
	assert.Equal(t, ptr(50.0), report.OccupancyPct)

	// a period that is still to come is empty
	report, err = status.ConnectorAvailability(ctx, h, orgA, stationKey, 0, 1, day.AddDate(0, 0, 1), day.AddDate(0, 0, 2), now)
	require.NoError(t, err)
	assert.Equal(t, day.AddDate(0, 0, 1), report.From)
	assert.Equal(t, report.From, report.To)
	assert.Zero(t, report.TotalSeconds)
	assert.Empty(t, report.StatusSeconds)
	assert.Nil(t, report.AvailabilityPct)
	assert.Nil(t, report.OccupancyPct)
}

func TestAvailabilityCutsThePeriodToWholeSeconds(t *testing.T) {
	h := newHistory(t, change{"1", "2026-11-30T08:00:00Z", "Available"})
	paris := time.FixedZone("CET", 3600)

	report, err := status.ConnectorAvailability(context.Background(), h, orgA, stationKey, 0, 1,
		time.Date(2026, 12, 1, 11, 0, 0, 900_000_000, paris), time.Date(2026, 12, 1, 11, 0, 10, 100_000_000, paris), reportsAt)
	require.NoError(t, err)
	assert.Equal(t, at(t, "10:00:00"), report.From, "in UTC")
	assert.Equal(t, at(t, "10:00:10"), report.To)
	assert.Equal(t, int64(10), report.TotalSeconds)
	assert.Equal(t, map[string]int64{"Available": 10}, report.StatusSeconds)
}

// The history of a station that moved belongs to the org that owned it then: for the org
// that owns it now, the time before its own first entry is unknown.
func TestAvailabilityCountsTheEntriesOfTheOrgOnly(t *testing.T) {
	h := newHistory(t,
		change{"connectivity", "2026-11-30T08:00:00Z", "Disconnected"},
		change{"station", "2026-11-30T08:00:00Z", "Unavailable"},
		change{"1", "2026-11-30T08:00:00Z", "Faulted"},
	)
	appendChanges(t, h, orgB, change{"1", "12:00", "Available"})
	ctx := context.Background()

	ofB, err := status.ConnectorAvailability(ctx, h, orgB, stationKey, 0, 1, day, day.AddDate(0, 0, 1), reportsAt)
	require.NoError(t, err)
	assert.Equal(t, 12*hour, ofB.UnknownSeconds)
	assert.Zero(t, ofB.OfflineSeconds)
	assert.Equal(t, map[string]int64{"Available": 12 * hour}, ofB.StatusSeconds)
	assert.Equal(t, ptr(100.0), ofB.AvailabilityPct)

	ofA, err := status.ConnectorAvailability(ctx, h, orgA, stationKey, 0, 1, day, day.AddDate(0, 0, 1), reportsAt)
	require.NoError(t, err)
	assert.Equal(t, 24*hour, ofA.OfflineSeconds)
}

func TestStationAvailabilityReportsEachConnector(t *testing.T) {
	h := newHistory(t,
		change{"connectivity", "2026-11-30T08:00:00Z", "Connected"},
		change{"station", "2026-11-30T08:00:00Z", "Available"},
		change{"1", "2026-11-30T08:00:00Z", "Available"},
		change{"2", "2026-11-30T08:00:00Z", "Charging"},
		change{"connectivity", "18:00", "Disconnected"},
	)
	// an EVSE of its own
	require.NoError(t, h.AppendStatusHistory(context.Background(), &store.StatusHistoryEntry{
		OrgId: orgA, StationKey: stationKey, EvseId: 2, ConnectorId: 1, Kind: store.StatusHistoryKindConnector,
		Status: "Faulted", EffectiveAt: day.Add(-time.Hour),
	}))

	reports, err := status.StationAvailability(context.Background(), h, orgA, stationKey,
		[]status.ConnectorRef{{ConnectorId: 2}, {ConnectorId: 1}, {EvseId: 2, ConnectorId: 1}, {ConnectorId: 7}}, day, day.AddDate(0, 0, 1), reportsAt)
	require.NoError(t, err)
	require.Len(t, reports, 4)

	// in the order that was asked for
	assert.Equal(t, 2, reports[0].ConnectorId)
	assert.Equal(t, map[string]int64{"Charging": 18 * hour}, reports[0].StatusSeconds)
	assert.Equal(t, 6*hour, reports[0].OfflineSeconds)
	assert.Equal(t, ptr(100.0), reports[0].OccupancyPct)

	assert.Equal(t, 1, reports[1].ConnectorId)
	assert.Equal(t, map[string]int64{"Available": 18 * hour}, reports[1].StatusSeconds)
	assert.Equal(t, ptr(75.0), reports[1].AvailabilityPct)

	assert.Equal(t, 2, reports[2].EvseId)
	assert.Equal(t, map[string]int64{"Faulted": 18 * hour}, reports[2].StatusSeconds)

	// a connector that never reported: nothing is known but that the station was offline
	assert.Equal(t, 7, reports[3].ConnectorId)
	assert.Equal(t, 18*hour, reports[3].UnknownSeconds)
	assert.Equal(t, 6*hour, reports[3].OfflineSeconds)
	assert.Equal(t, ptr(0.0), reports[3].AvailabilityPct)
	assert.Nil(t, reports[3].OccupancyPct)

	none, err := status.StationAvailability(context.Background(), h, orgA, stationKey, nil, day, day.AddDate(0, 0, 1), reportsAt)
	require.NoError(t, err)
	assert.Empty(t, none)
}

// unreadableHistory fails the reads of the history.
type unreadableHistory struct {
	store.StatusHistoryStore
	lastErr, rangeErr error
}

func (h unreadableHistory) LastStatusBefore(ctx context.Context, orgId, stationKey string, kind store.StatusHistoryKind, evseId, connectorId int, at time.Time) (*store.StatusHistoryEntry, error) {
	if h.lastErr != nil {
		return nil, h.lastErr
	}
	return h.StatusHistoryStore.LastStatusBefore(ctx, orgId, stationKey, kind, evseId, connectorId, at)
}

func (h unreadableHistory) ListStatusHistoryRange(context.Context, string, string, store.StatusHistoryKind, int, int, time.Time, time.Time) ([]*store.StatusHistoryEntry, error) {
	return nil, h.rangeErr
}

func TestAvailabilityReturnsTheErrorsOfTheHistory(t *testing.T) {
	errRead := errors.New("read failed")
	h := newHistory(t)

	for name, failing := range map[string]unreadableHistory{
		"the status before the period": {StatusHistoryStore: h, lastErr: errRead},
		"the changes of the period":    {StatusHistoryStore: h, rangeErr: errRead},
	} {
		_, err := status.ConnectorAvailability(context.Background(), failing, orgA, stationKey, 0, 1, day, day.AddDate(0, 0, 1), reportsAt)
		assert.ErrorIs(t, err, errRead, name)
	}

	// a store that keeps no history says so, also when no connector is asked for
	_, err := status.StationAvailability(context.Background(), unreadableHistory{StatusHistoryStore: h, lastErr: store.ErrNotImplemented},
		orgA, stationKey, nil, day, day.AddDate(0, 0, 1), reportsAt)
	assert.ErrorIs(t, err, store.ErrNotImplemented)
}

func TestConnectorRefs(t *testing.T) {
	refs := status.ConnectorRefs([]*store.ConnectorStatus{
		{ConnectorId: 3}, {ConnectorId: 0}, nil, {ConnectorId: 1}, {ConnectorId: 3}, {ConnectorId: -1},
	})
	assert.Equal(t, []status.ConnectorRef{{ConnectorId: 1}, {ConnectorId: 3}}, refs)
	assert.Empty(t, status.ConnectorRefs(nil))
}
