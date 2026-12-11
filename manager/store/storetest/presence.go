// SPDX-License-Identifier: Apache-2.0

package storetest

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thoughtworks/maeve-csms/manager/store"
)

const (
	presenceStation      = "k7f2.CS001"
	presenceOtherStation = "k7f2.CS002"
)

// presenceDay is the day of the presence tests.
var presenceDay = time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)

// presenceAt is a time on the day of the tests.
func presenceAt(hour, minute, second int) time.Time {
	return presenceDay.Add(time.Duration(hour)*time.Hour + time.Duration(minute)*time.Minute + time.Duration(second)*time.Second)
}

// connectorRef is the connector of an EVSE that has no other connector.
func connectorRef(stationKey string, evseId int) store.ConnectorRef {
	return store.ConnectorRef{EvseId: evseId, ConnectorId: 1, SubjectKey: store.ConnectorSubjectKey(stationKey, evseId, 1, 1)}
}

// presenceLine is a row as "subject key evse/connector first seen-last seen", with the
// times of the day.
func presenceLine(d *store.ConnectorPresenceDay) string {
	return fmt.Sprintf("%s %d/%d %s-%s", d.SubjectKey, d.EvseId, d.ConnectorId,
		d.FirstSeen.Format("15:04:05"), d.LastSeen.Format("15:04:05"))
}

func presenceLines(days []*store.ConnectorPresenceDay) []string {
	lines := make([]string, len(days))
	for i, d := range days {
		lines[i] = presenceLine(d)
	}
	return lines
}

// TestPresenceStore is the contract of store.PresenceStore for the backends that keep a
// presence ledger.
func TestPresenceStore(t *testing.T, newStore func(t *testing.T) store.Engine) {
	ctx := context.Background()

	touch := func(t *testing.T, s store.Engine, orgId, stationKey string, at time.Time, connectors ...store.ConnectorRef) {
		t.Helper()
		require.NoError(t, s.TouchConnectorPresence(ctx, orgId, stationKey, connectors, at))
	}
	list := func(t *testing.T, s store.Engine, orgId string, day time.Time) []*store.ConnectorPresenceDay {
		t.Helper()
		days, err := s.ListConnectorPresence(ctx, orgId, day)
		require.NoError(t, err)
		require.NotNil(t, days, "the rows are a list, also when there are none")
		return days
	}

	t.Run("the first touch of a day writes a row for each connector", func(t *testing.T) {
		s := newStore(t)
		at := presenceAt(9, 0, 0).Add(123456789 * time.Nanosecond)
		touch(t, s, orgA, presenceStation, at, connectorRef(presenceStation, 1), connectorRef(presenceStation, 2))

		days := list(t, s, orgA, presenceDay)
		require.Len(t, days, 2)
		// to the microsecond, in UTC
		seen := presenceAt(9, 0, 0).Add(123456 * time.Microsecond)
		assert.Equal(t, &store.ConnectorPresenceDay{
			OrgId: orgA, StationKey: presenceStation, EvseId: 1, ConnectorId: 1, SubjectKey: "k7f2.CS001#1",
			Day: presenceDay, FirstSeen: seen, LastSeen: seen,
		}, days[0])
		assert.Equal(t, &store.ConnectorPresenceDay{
			OrgId: orgA, StationKey: presenceStation, EvseId: 2, ConnectorId: 1, SubjectKey: "k7f2.CS001#2",
			Day: presenceDay, FirstSeen: seen, LastSeen: seen,
		}, days[1])
		for _, d := range days {
			assert.Equal(t, time.UTC, d.Day.Location())
			assert.Equal(t, time.UTC, d.FirstSeen.Location())
			assert.Equal(t, time.UTC, d.LastSeen.Location())
		}

		// any time of the day names the day, in any time zone
		assert.Len(t, list(t, s, orgA, presenceAt(23, 59, 59)), 2)
		tokyo := time.FixedZone("JST", 9*3600)
		assert.Len(t, list(t, s, orgA, presenceAt(12, 0, 0).In(tokyo)), 2)
		// 08:00 in Tokyo on the day after is 23:00 UTC of the day
		assert.Len(t, list(t, s, orgA, time.Date(2026, 12, 2, 8, 0, 0, 0, tokyo)), 2)
		assert.Empty(t, list(t, s, orgA, presenceDay.AddDate(0, 0, 1)))
		assert.Empty(t, list(t, s, orgA, presenceDay.AddDate(0, 0, -1)))
		assert.Empty(t, list(t, s, orgB, presenceDay))
	})

	t.Run("a later touch moves the last time, an earlier one the first", func(t *testing.T) {
		s := newStore(t)
		c := connectorRef(presenceStation, 1)
		touch(t, s, orgA, presenceStation, presenceAt(9, 0, 0), c)
		touch(t, s, orgA, presenceStation, presenceAt(9, 15, 0), c)
		assert.Equal(t, []string{"k7f2.CS001#1 1/1 09:00:00-09:15:00"}, presenceLines(list(t, s, orgA, presenceDay)))

		// between the two: nothing moves
		touch(t, s, orgA, presenceStation, presenceAt(9, 10, 0), c)
		assert.Equal(t, []string{"k7f2.CS001#1 1/1 09:00:00-09:15:00"}, presenceLines(list(t, s, orgA, presenceDay)))

		// another instance wrote what it saw before
		touch(t, s, orgA, presenceStation, presenceAt(8, 59, 30), c)
		assert.Equal(t, []string{"k7f2.CS001#1 1/1 08:59:30-09:15:00"}, presenceLines(list(t, s, orgA, presenceDay)))

		touch(t, s, orgA, presenceStation, presenceAt(23, 59, 59), c)
		assert.Equal(t, []string{"k7f2.CS001#1 1/1 08:59:30-23:59:59"}, presenceLines(list(t, s, orgA, presenceDay)))
	})

	t.Run("touching again with the same values changes nothing", func(t *testing.T) {
		s := newStore(t)
		connectors := []store.ConnectorRef{connectorRef(presenceStation, 1), connectorRef(presenceStation, 2)}
		touch(t, s, orgA, presenceStation, presenceAt(9, 0, 0), connectors...)
		touch(t, s, orgA, presenceStation, presenceAt(9, 30, 0), connectors...)
		want := list(t, s, orgA, presenceDay)

		// the same touches again, in the other order
		touch(t, s, orgA, presenceStation, presenceAt(9, 30, 0), connectors...)
		touch(t, s, orgA, presenceStation, presenceAt(9, 0, 0), connectors...)
		touch(t, s, orgA, presenceStation, presenceAt(9, 0, 0), connectors[1], connectors[0])
		assert.Equal(t, want, list(t, s, orgA, presenceDay))
		assert.Equal(t, []string{"k7f2.CS001#1 1/1 09:00:00-09:30:00", "k7f2.CS001#2 2/1 09:00:00-09:30:00"}, presenceLines(want))
	})

	t.Run("each day has its own rows", func(t *testing.T) {
		s := newStore(t)
		c := connectorRef(presenceStation, 1)
		nextDay := presenceDay.AddDate(0, 0, 1)
		// the last microsecond of the day and the first of the next one
		touch(t, s, orgA, presenceStation, nextDay.Add(-time.Microsecond), c)
		touch(t, s, orgA, presenceStation, nextDay, c)
		touch(t, s, orgA, presenceStation, nextDay.Add(time.Hour), c)

		today := list(t, s, orgA, presenceDay)
		require.Len(t, today, 1)
		assert.Equal(t, presenceDay, today[0].Day)
		assert.Equal(t, nextDay.Add(-time.Microsecond), today[0].FirstSeen)
		assert.Equal(t, nextDay.Add(-time.Microsecond), today[0].LastSeen)

		tomorrow := list(t, s, orgA, nextDay)
		require.Len(t, tomorrow, 1)
		assert.Equal(t, nextDay, tomorrow[0].Day)
		assert.Equal(t, nextDay, tomorrow[0].FirstSeen)
		assert.Equal(t, nextDay.Add(time.Hour), tomorrow[0].LastSeen)
	})

	t.Run("the day of a touch is the UTC day, whatever the time zone of the time", func(t *testing.T) {
		s := newStore(t)
		honolulu := time.FixedZone("HST", -10*3600)
		// 20:00 on 30 November in Honolulu is 06:00 UTC on the day
		touch(t, s, orgA, presenceStation, time.Date(2026, 11, 30, 20, 0, 0, 0, honolulu), connectorRef(presenceStation, 1))
		assert.Equal(t, []string{"k7f2.CS001#1 1/1 06:00:00-06:00:00"}, presenceLines(list(t, s, orgA, presenceDay)))
		assert.Empty(t, list(t, s, orgA, presenceDay.AddDate(0, 0, -1)))
	})

	t.Run("the rows of an org are ordered byte by byte by subject key", func(t *testing.T) {
		s := newStore(t)
		at := presenceAt(9, 0, 0)
		// EVSE 2 has two connectors; EVSE 10 sorts before EVSE 2, as a text does
		touch(t, s, orgA, presenceStation, at,
			store.ConnectorRef{EvseId: 10, ConnectorId: 1, SubjectKey: "k7f2.CS001#10"},
			store.ConnectorRef{EvseId: 2, ConnectorId: 2, SubjectKey: "k7f2.CS001#2.2"},
			store.ConnectorRef{EvseId: 2, ConnectorId: 1, SubjectKey: "k7f2.CS001#2.1"},
			store.ConnectorRef{EvseId: 1, ConnectorId: 1, SubjectKey: "k7f2.CS001#1"},
		)
		// an upper case letter sorts before a lower case one
		touch(t, s, orgA, "k7f2.cs001", at, connectorRef("k7f2.cs001", 1))
		touch(t, s, orgA, "a1b2.CS9", at, connectorRef("a1b2.CS9", 1))
		touch(t, s, orgA, presenceOtherStation, at, connectorRef(presenceOtherStation, 1))
		// another org, and another day
		touch(t, s, orgB, "b2b2.CS001", at, connectorRef("b2b2.CS001", 1))
		touch(t, s, orgA, presenceOtherStation, at.AddDate(0, 0, 1), connectorRef(presenceOtherStation, 2))

		var keys []string
		for _, d := range list(t, s, orgA, presenceDay) {
			keys = append(keys, d.SubjectKey)
		}
		assert.Equal(t, []string{
			"a1b2.CS9#1",
			"k7f2.CS001#1",
			"k7f2.CS001#10",
			"k7f2.CS001#2.1",
			"k7f2.CS001#2.2",
			"k7f2.CS002#1",
			"k7f2.cs001#1",
		}, keys)
		assert.Equal(t, []string{"b2b2.CS001#1 1/1 09:00:00-09:00:00"}, presenceLines(list(t, s, orgB, presenceDay)))
	})

	t.Run("rows with one subject key are ordered by station, EVSE and connector", func(t *testing.T) {
		s := newStore(t)
		at := presenceAt(9, 0, 0)
		// the connector of an EVSE was replaced by another one during the day: both were
		// the only connector of the EVSE when the station was seen
		touch(t, s, orgA, presenceStation, at, store.ConnectorRef{EvseId: 1, ConnectorId: 2, SubjectKey: "k7f2.CS001#1"})
		touch(t, s, orgA, presenceStation, at, store.ConnectorRef{EvseId: 1, ConnectorId: 1, SubjectKey: "k7f2.CS001#1"})
		assert.Equal(t, []string{"k7f2.CS001#1 1/1 09:00:00-09:00:00", "k7f2.CS001#1 1/2 09:00:00-09:00:00"},
			presenceLines(list(t, s, orgA, presenceDay)))
	})

	t.Run("a row has the subject key of the latest touch", func(t *testing.T) {
		s := newStore(t)
		touch(t, s, orgA, presenceStation, presenceAt(9, 0, 0), store.ConnectorRef{EvseId: 1, ConnectorId: 1, SubjectKey: "k7f2.CS001#1"})
		// the EVSE got a second connector
		touch(t, s, orgA, presenceStation, presenceAt(10, 0, 0),
			store.ConnectorRef{EvseId: 1, ConnectorId: 1, SubjectKey: "k7f2.CS001#1.1"},
			store.ConnectorRef{EvseId: 1, ConnectorId: 2, SubjectKey: "k7f2.CS001#1.2"})
		assert.Equal(t, []string{"k7f2.CS001#1.1 1/1 09:00:00-10:00:00", "k7f2.CS001#1.2 1/2 10:00:00-10:00:00"},
			presenceLines(list(t, s, orgA, presenceDay)))

		// a touch from before that arrives late does not bring the old key back
		touch(t, s, orgA, presenceStation, presenceAt(9, 30, 0), store.ConnectorRef{EvseId: 1, ConnectorId: 1, SubjectKey: "k7f2.CS001#1"})
		assert.Equal(t, []string{"k7f2.CS001#1.1 1/1 09:00:00-10:00:00", "k7f2.CS001#1.2 1/2 10:00:00-10:00:00"},
			presenceLines(list(t, s, orgA, presenceDay)))
	})

	t.Run("a connector that is named twice is written once", func(t *testing.T) {
		s := newStore(t)
		touch(t, s, orgA, presenceStation, presenceAt(9, 0, 0),
			store.ConnectorRef{EvseId: 1, ConnectorId: 1, SubjectKey: "k7f2.CS001#1.1"},
			store.ConnectorRef{EvseId: 2, ConnectorId: 1, SubjectKey: "k7f2.CS001#2"},
			store.ConnectorRef{EvseId: 1, ConnectorId: 1, SubjectKey: "k7f2.CS001#1"})
		assert.Equal(t, []string{"k7f2.CS001#1 1/1 09:00:00-09:00:00", "k7f2.CS001#2 2/1 09:00:00-09:00:00"},
			presenceLines(list(t, s, orgA, presenceDay)))
	})

	t.Run("no connector writes nothing", func(t *testing.T) {
		s := newStore(t)
		require.NoError(t, s.TouchConnectorPresence(ctx, orgA, presenceStation, nil, presenceAt(9, 0, 0)))
		require.NoError(t, s.TouchConnectorPresence(ctx, orgA, presenceStation, []store.ConnectorRef{}, presenceAt(9, 0, 0)))
		assert.Empty(t, list(t, s, orgA, presenceDay))
	})

	t.Run("a station that moved to another org has a row with each org", func(t *testing.T) {
		s := newStore(t)
		c := connectorRef(presenceStation, 1)
		touch(t, s, orgA, presenceStation, presenceAt(9, 0, 0), c)
		touch(t, s, orgB, presenceStation, presenceAt(15, 0, 0), c)
		touch(t, s, orgB, presenceStation, presenceAt(16, 0, 0), c)
		assert.Equal(t, []string{"k7f2.CS001#1 1/1 09:00:00-09:00:00"}, presenceLines(list(t, s, orgA, presenceDay)))
		assert.Equal(t, []string{"k7f2.CS001#1 1/1 15:00:00-16:00:00"}, presenceLines(list(t, s, orgB, presenceDay)))
	})

	t.Run("an org id is read in any form of the UUID", func(t *testing.T) {
		s := newStore(t)
		touch(t, s, strings.ToUpper(orgA), presenceStation, presenceAt(9, 0, 0), connectorRef(presenceStation, 1))
		touch(t, s, orgA, presenceStation, presenceAt(10, 0, 0), connectorRef(presenceStation, 1))
		days := list(t, s, strings.ToUpper(orgA), presenceDay)
		require.Len(t, days, 1)
		assert.Equal(t, orgA, days[0].OrgId)
		assert.Equal(t, "k7f2.CS001#1 1/1 09:00:00-10:00:00", presenceLine(days[0]))
	})

	t.Run("the widest keys are kept as they are", func(t *testing.T) {
		s := newStore(t)
		stationKey := "k7f2." + strings.Repeat("x", store.MaxPresenceStationKeyLength-5)
		subjectKey := stationKey + "#" + strings.Repeat("9", store.MaxPresenceSubjectKeyLength-len(stationKey)-1)
		touch(t, s, orgA, stationKey, presenceAt(9, 0, 0), store.ConnectorRef{EvseId: 2147483647, ConnectorId: 2147483647, SubjectKey: subjectKey})
		days := list(t, s, orgA, presenceDay)
		require.Len(t, days, 1)
		assert.Equal(t, stationKey, days[0].StationKey)
		assert.Equal(t, subjectKey, days[0].SubjectKey)
		assert.Equal(t, 2147483647, days[0].EvseId)
		assert.Equal(t, 2147483647, days[0].ConnectorId)
	})

	t.Run("what the manager set wrong is refused and nothing of it is written", func(t *testing.T) {
		s := newStore(t)
		good := connectorRef(presenceStation, 1)
		at := presenceAt(9, 0, 0)
		for name, c := range map[string]struct {
			orgId      string
			stationKey string
			connectors []store.ConnectorRef
			at         time.Time
			want       string
		}{
			"no org":                 {"", presenceStation, []store.ConnectorRef{good}, at, "org id"},
			"an org that is no UUID": {"tenant-a", presenceStation, []store.ConnectorRef{good}, at, "org id"},
			"no station":             {orgA, "", []store.ConnectorRef{good}, at, "station key"},
			"a long station key":     {orgA, strings.Repeat("x", store.MaxPresenceStationKeyLength+1), []store.ConnectorRef{good}, at, "station key"},
			"no time":                {orgA, presenceStation, []store.ConnectorRef{good}, time.Time{}, "no time"},
			"no time, no connector":  {orgA, presenceStation, nil, time.Time{}, "no time"},
			"a negative EVSE":        {orgA, presenceStation, []store.ConnectorRef{good, {EvseId: -1, ConnectorId: 1, SubjectKey: "k7f2.CS001#-1"}}, at, "EVSE id -1"},
			"a negative connector":   {orgA, presenceStation, []store.ConnectorRef{good, {EvseId: 2, ConnectorId: -1, SubjectKey: "k7f2.CS001#2"}}, at, "connector id -1"},
			"no subject key":         {orgA, presenceStation, []store.ConnectorRef{good, {EvseId: 2, ConnectorId: 1}}, at, "subject key"},
			"a long subject key":     {orgA, presenceStation, []store.ConnectorRef{good, {EvseId: 2, ConnectorId: 1, SubjectKey: strings.Repeat("x", store.MaxPresenceSubjectKeyLength+1)}}, at, "subject key"},
		} {
			err := s.TouchConnectorPresence(ctx, c.orgId, c.stationKey, c.connectors, c.at)
			if assert.Error(t, err, name) {
				assert.ErrorContains(t, err, c.want, name)
			}
		}
		assert.Empty(t, list(t, s, orgA, presenceDay), "the connector that was right is not written either")

		_, err := s.ListConnectorPresence(ctx, "tenant-a", presenceDay)
		assert.Error(t, err)
		_, err = s.ListConnectorPresence(ctx, orgA, time.Time{})
		assert.Error(t, err)
		_, err = s.DeleteConnectorPresenceForOrg(ctx, "tenant-a")
		assert.Error(t, err)
		_, err = s.PruneConnectorPresence(ctx, time.Time{})
		assert.Error(t, err)
	})

	t.Run("prune removes the days before a day, of every org", func(t *testing.T) {
		s := newStore(t)
		c := connectorRef(presenceStation, 1)
		for offset := -3; offset <= 0; offset++ {
			touch(t, s, orgA, presenceStation, presenceAt(9, 0, 0).AddDate(0, 0, offset), c, connectorRef(presenceStation, 2))
			touch(t, s, orgB, "b2b2.CS001", presenceAt(23, 59, 59).AddDate(0, 0, offset), connectorRef("b2b2.CS001", 1))
		}

		// a time on a day: the days before that day go, the day stays whole
		removed, err := s.PruneConnectorPresence(ctx, presenceAt(15, 0, 0).AddDate(0, 0, -1))
		require.NoError(t, err)
		assert.Equal(t, int64(6), removed, "two days of three rows")
		for offset, want := range map[int]int{-3: 0, -2: 0, -1: 2, 0: 2} {
			assert.Len(t, list(t, s, orgA, presenceDay.AddDate(0, 0, offset)), want, "org A, day %d", offset)
		}
		assert.Empty(t, list(t, s, orgB, presenceDay.AddDate(0, 0, -2)))
		assert.Len(t, list(t, s, orgB, presenceDay.AddDate(0, 0, -1)), 1)

		removed, err = s.PruneConnectorPresence(ctx, presenceAt(15, 0, 0).AddDate(0, 0, -1))
		require.NoError(t, err)
		assert.Zero(t, removed, "nothing is left to remove")

		// the day of a time in another time zone is its UTC day: 01:00 in Tokyo on the
		// day is still the day before in UTC
		tokyo := time.FixedZone("JST", 9*3600)
		removed, err = s.PruneConnectorPresence(ctx, time.Date(2026, 12, 1, 1, 0, 0, 0, tokyo))
		require.NoError(t, err)
		assert.Zero(t, removed)
		assert.Len(t, list(t, s, orgA, presenceDay.AddDate(0, 0, -1)), 2)

		removed, err = s.PruneConnectorPresence(ctx, presenceDay.AddDate(0, 0, 1))
		require.NoError(t, err)
		assert.Equal(t, int64(6), removed)
		assert.Empty(t, list(t, s, orgA, presenceDay))
		assert.Empty(t, list(t, s, orgB, presenceDay))
	})

	t.Run("delete for an org removes its rows of every day and no others", func(t *testing.T) {
		s := newStore(t)
		touch(t, s, orgA, presenceStation, presenceAt(9, 0, 0), connectorRef(presenceStation, 1), connectorRef(presenceStation, 2))
		touch(t, s, orgA, presenceOtherStation, presenceAt(9, 0, 0).AddDate(0, 0, 1), connectorRef(presenceOtherStation, 1))
		touch(t, s, orgB, presenceStation, presenceAt(9, 0, 0), connectorRef(presenceStation, 1))

		removed, err := s.DeleteConnectorPresenceForOrg(ctx, strings.ToUpper(orgA))
		require.NoError(t, err)
		assert.Equal(t, int64(3), removed)
		assert.Empty(t, list(t, s, orgA, presenceDay))
		assert.Empty(t, list(t, s, orgA, presenceDay.AddDate(0, 0, 1)))
		assert.Equal(t, []string{"k7f2.CS001#1 1/1 09:00:00-09:00:00"}, presenceLines(list(t, s, orgB, presenceDay)))

		removed, err = s.DeleteConnectorPresenceForOrg(ctx, orgA)
		require.NoError(t, err)
		assert.Zero(t, removed)
	})

	t.Run("touches of one station at the same time leave one row for each connector", func(t *testing.T) {
		s := newStore(t)
		const writers = 8
		const touches = 25
		connectors := []store.ConnectorRef{connectorRef(presenceStation, 1), connectorRef(presenceStation, 2), connectorRef(presenceStation, 3)}

		// every writer sees the station at its own times, and names the connectors in its
		// own order
		var wg sync.WaitGroup
		for w := range writers {
			wg.Add(1)
			go func() {
				defer wg.Done()
				refs := connectors
				if w%2 == 1 {
					refs = []store.ConnectorRef{connectors[2], connectors[1], connectors[0]}
				}
				for i := range touches {
					at := presenceAt(9, 0, 0).Add(time.Duration(i*writers+w) * time.Second)
					assert.NoError(t, s.TouchConnectorPresence(ctx, orgA, presenceStation, refs, at))
				}
			}()
		}
		wg.Wait()

		last := presenceAt(9, 0, 0).Add(time.Duration(touches*writers-1) * time.Second)
		days := list(t, s, orgA, presenceDay)
		require.Len(t, days, len(connectors))
		for i, d := range days {
			assert.Equal(t, connectors[i].SubjectKey, d.SubjectKey)
			assert.Equal(t, presenceAt(9, 0, 0), d.FirstSeen, d.SubjectKey)
			assert.Equal(t, last, d.LastSeen, d.SubjectKey)
		}
	})
}
