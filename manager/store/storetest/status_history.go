// SPDX-License-Identifier: Apache-2.0

package storetest

import (
	"context"
	"math"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thoughtworks/maeve-csms/manager/store"
)

const (
	historyStation      = "k7f2.cs001"
	historyOtherStation = "k7f2.cs002"
)

// historyDay is the day of the status history tests.
var historyDay = time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)

// historyAt is a time on the day of the tests.
func historyAt(hour, minute, second int) time.Time {
	return historyDay.Add(time.Duration(hour)*time.Hour + time.Duration(minute)*time.Minute + time.Duration(second)*time.Second)
}

// connectorEntry is a status that connector connectorId of orgA's station historyStation
// reported at at.
func connectorEntry(at time.Time, connectorId int, status store.ConnectorStatusType) *store.StatusHistoryEntry {
	return &store.StatusHistoryEntry{
		OrgId:       orgA,
		StationKey:  historyStation,
		ConnectorId: connectorId,
		Kind:        store.StatusHistoryKindConnector,
		Status:      string(status),
		ErrorCode:   ptr(string(store.ConnectorErrorCodeNoError)),
		EffectiveAt: at,
		RecordedAt:  at.Add(time.Second),
	}
}

// connectivityEntry is the connection of orgA's station historyStation that opened or
// closed at at.
func connectivityEntry(at time.Time, connected bool) *store.StatusHistoryEntry {
	status := store.ConnectivityDisconnected
	if connected {
		status = store.ConnectivityConnected
	}
	return &store.StatusHistoryEntry{
		OrgId:       orgA,
		StationKey:  historyStation,
		Kind:        store.StatusHistoryKindConnectivity,
		Status:      status,
		EffectiveAt: at,
		RecordedAt:  at.Add(time.Second),
	}
}

// historyQuery is a query of every entry of orgA's station historyStation on the day of
// the tests.
func historyQuery() store.StatusHistoryQuery {
	return store.StatusHistoryQuery{
		OrgId:      orgA,
		StationKey: historyStation,
		From:       historyDay,
		To:         historyDay.AddDate(0, 0, 1),
		Limit:      store.MaxStatusHistoryQueryLimit,
	}
}

// historyLine is an entry as "kind evse/connector status".
func historyLine(e *store.StatusHistoryEntry) string {
	return string(e.Kind) + " " + strconv.Itoa(e.EvseId) + "/" + strconv.Itoa(e.ConnectorId) + " " + e.Status
}

func historyLines(entries []*store.StatusHistoryEntry) []string {
	lines := make([]string, len(entries))
	for i, e := range entries {
		lines[i] = historyLine(e)
	}
	return lines
}

// TestStatusHistoryStore is the contract of store.StatusHistoryStore for the backends that
// keep a status history.
func TestStatusHistoryStore(t *testing.T, newStore func(t *testing.T) store.Engine) {
	ctx := context.Background()

	appendAll := func(t *testing.T, s store.Engine, entries ...*store.StatusHistoryEntry) {
		t.Helper()
		for _, e := range entries {
			require.NoError(t, s.AppendStatusHistory(ctx, e))
		}
	}
	list := func(t *testing.T, s store.Engine, q store.StatusHistoryQuery) *store.StatusHistoryPage {
		t.Helper()
		page, err := s.ListStatusHistory(ctx, q)
		require.NoError(t, err)
		require.NotNil(t, page)
		require.NotNil(t, page.Entries, "the entries are a list, also when there are none")
		return page
	}

	// a morning of the station: it connects, its connectors report, connector 1 charges,
	// the connection drops and comes back
	morning := func(t *testing.T, s store.Engine) {
		t.Helper()
		evse2 := connectorEntry(historyAt(8, 0, 4), 1, store.ConnectorStatusAvailable)
		evse2.EvseId = 2
		appendAll(t, s,
			connectivityEntry(historyAt(8, 0, 0), true),
			connectorEntry(historyAt(8, 0, 1), 0, store.ConnectorStatusAvailable),
			connectorEntry(historyAt(8, 0, 2), 1, store.ConnectorStatusAvailable),
			connectorEntry(historyAt(8, 0, 3), 2, store.ConnectorStatusAvailable),
			evse2,
			connectorEntry(historyAt(9, 0, 0), 1, store.ConnectorStatusPreparing),
			connectorEntry(historyAt(9, 1, 0), 1, store.ConnectorStatusCharging),
			connectivityEntry(historyAt(9, 30, 0), false),
			connectivityEntry(historyAt(9, 31, 0), true),
			connectorEntry(historyAt(10, 0, 0), 1, store.ConnectorStatusFinishing),
		)
	}
	morningNewestFirst := []string{
		"connector 0/1 Finishing",
		"connectivity 0/0 Connected",
		"connectivity 0/0 Disconnected",
		"connector 0/1 Charging",
		"connector 0/1 Preparing",
		"connector 2/1 Available",
		"connector 0/2 Available",
		"connector 0/1 Available",
		"connector 0/0 Available",
		"connectivity 0/0 Connected",
	}

	t.Run("an entry is stored and read back", func(t *testing.T) {
		s := newStore(t)
		paris := time.FixedZone("CET", 3600)
		entry := &store.StatusHistoryEntry{
			OrgId:            strings.ToUpper(orgA),
			StationKey:       historyStation,
			EvseId:           3,
			ConnectorId:      2,
			Kind:             store.StatusHistoryKindConnector,
			Status:           string(store.ConnectorStatusFaulted),
			ErrorCode:        ptr(string(store.ConnectorErrorCodeGroundFailure)),
			Info:             ptr("door open"),
			VendorId:         ptr("Acme"),
			VendorErrorCode:  ptr("E42"),
			StationTimestamp: ptr(time.Date(2026, 12, 1, 9, 15, 0, 123456789, paris)),
			EffectiveAt:      time.Date(2026, 12, 1, 9, 15, 0, 123456789, paris),
			RecordedAt:       time.Date(2026, 12, 1, 9, 15, 2, 987654321, paris),
		}
		require.NoError(t, s.AppendStatusHistory(ctx, entry))

		// the entry is told its id and the times as they are stored: UTC, to the microsecond
		assert.Positive(t, entry.Id)
		wantAt := time.Date(2026, 12, 1, 8, 15, 0, 123456000, time.UTC)
		assert.Equal(t, wantAt, entry.EffectiveAt)
		require.NotNil(t, entry.StationTimestamp)
		assert.Equal(t, wantAt, *entry.StationTimestamp)
		assert.Equal(t, time.Date(2026, 12, 1, 8, 15, 2, 987654000, time.UTC), entry.RecordedAt)
		assert.Equal(t, strings.ToUpper(orgA), entry.OrgId, "the other fields of the entry are left as they were given")

		page := list(t, s, historyQuery())
		require.Len(t, page.Entries, 1)
		assert.Nil(t, page.Next)
		assert.Equal(t, &store.StatusHistoryEntry{
			Id:               entry.Id,
			OrgId:            orgA,
			StationKey:       historyStation,
			EvseId:           3,
			ConnectorId:      2,
			Kind:             store.StatusHistoryKindConnector,
			Status:           "Faulted",
			ErrorCode:        ptr("GroundFailure"),
			Info:             ptr("door open"),
			VendorId:         ptr("Acme"),
			VendorErrorCode:  ptr("E42"),
			StationTimestamp: ptr(wantAt),
			EffectiveAt:      wantAt,
			RecordedAt:       time.Date(2026, 12, 1, 8, 15, 2, 987654000, time.UTC),
		}, page.Entries[0])

		// what is read is a copy
		*page.Entries[0].Info = "changed"
		assert.Equal(t, "door open", *list(t, s, historyQuery()).Entries[0].Info)
	})

	t.Run("an entry without optional fields", func(t *testing.T) {
		s := newStore(t)
		entry := connectivityEntry(historyAt(8, 0, 0), true)
		entry.RecordedAt = time.Time{}
		require.NoError(t, s.AppendStatusHistory(ctx, entry))
		// without a time of its own the entry is recorded now (by the clock of the store)
		assert.False(t, entry.RecordedAt.IsZero())

		got := list(t, s, historyQuery()).Entries
		require.Len(t, got, 1)
		assert.Nil(t, got[0].ErrorCode)
		assert.Nil(t, got[0].Info)
		assert.Nil(t, got[0].VendorId)
		assert.Nil(t, got[0].VendorErrorCode)
		assert.Nil(t, got[0].StationTimestamp)
		assert.Equal(t, entry.RecordedAt, got[0].RecordedAt)
		assert.Equal(t, time.UTC, got[0].RecordedAt.Location())
	})

	t.Run("ids grow in the order of the appends", func(t *testing.T) {
		s := newStore(t)
		first := connectorEntry(historyAt(9, 0, 0), 1, store.ConnectorStatusAvailable)
		second := connectorEntry(historyAt(8, 0, 0), 1, store.ConnectorStatusCharging)
		appendAll(t, s, first, second)
		assert.Greater(t, second.Id, first.Id)
	})

	t.Run("what a charge station sends is made storable", func(t *testing.T) {
		s := newStore(t)
		entry := connectorEntry(historyAt(8, 0, 0), 1, store.ConnectorStatusFaulted)
		entry.ErrorCode = ptr(strings.Repeat("E", 70))
		entry.Info = ptr("zero\x00inside and \xff not UTF-8")
		entry.VendorId = ptr("")
		entry.VendorErrorCode = ptr(strings.Repeat("v", 300))
		require.NoError(t, s.AppendStatusHistory(ctx, entry))

		got := list(t, s, historyQuery()).Entries
		require.Len(t, got, 1)
		require.NotNil(t, got[0].ErrorCode)
		assert.Equal(t, strings.Repeat("E", store.MaxStatusHistoryErrorCodeLength), *got[0].ErrorCode)
		require.NotNil(t, got[0].Info)
		assert.Equal(t, "zero�inside and � not UTF-8", *got[0].Info)
		assert.Nil(t, got[0].VendorId, "an empty text is no text")
		require.NotNil(t, got[0].VendorErrorCode)
		assert.Equal(t, strings.Repeat("v", 300), *got[0].VendorErrorCode)
	})

	t.Run("an entry that the manager set wrong is refused", func(t *testing.T) {
		s := newStore(t)
		for name, change := range map[string]func(e *store.StatusHistoryEntry){
			"no org":                         func(e *store.StatusHistoryEntry) { e.OrgId = "" },
			"an org that is no UUID":         func(e *store.StatusHistoryEntry) { e.OrgId = "tenant-a" },
			"no station key":                 func(e *store.StatusHistoryEntry) { e.StationKey = "" },
			"a station key too long":         func(e *store.StatusHistoryEntry) { e.StationKey = strings.Repeat("k", 81) },
			"no kind":                        func(e *store.StatusHistoryEntry) { e.Kind = "" },
			"an unknown kind":                func(e *store.StatusHistoryEntry) { e.Kind = "firmware" },
			"no status":                      func(e *store.StatusHistoryEntry) { e.Status = "" },
			"a status too long":              func(e *store.StatusHistoryEntry) { e.Status = strings.Repeat("s", 33) },
			"a negative EVSE id":             func(e *store.StatusHistoryEntry) { e.EvseId = -1 },
			"a negative connector id":        func(e *store.StatusHistoryEntry) { e.ConnectorId = -1 },
			"a connector id over the column": func(e *store.StatusHistoryEntry) { e.ConnectorId = math.MaxInt32 + 1 },
			"no effective time":              func(e *store.StatusHistoryEntry) { e.EffectiveAt = time.Time{} },
			"connectivity of a connector": func(e *store.StatusHistoryEntry) {
				e.Kind, e.Status = store.StatusHistoryKindConnectivity, store.ConnectivityConnected
			},
			"connectivity with a connector status": func(e *store.StatusHistoryEntry) {
				e.Kind, e.ConnectorId = store.StatusHistoryKindConnectivity, 0
			},
		} {
			entry := connectorEntry(historyAt(8, 0, 0), 1, store.ConnectorStatusAvailable)
			change(entry)
			assert.Error(t, s.AppendStatusHistory(ctx, entry), name)
			assert.Zero(t, entry.Id, name)
		}
		assert.Error(t, s.AppendStatusHistory(ctx, nil))
		assert.Empty(t, list(t, s, historyQuery()).Entries, "nothing was stored")

		// the widths themselves are accepted
		widest := connectorEntry(historyAt(8, 0, 0), math.MaxInt32, store.ConnectorStatusAvailable)
		widest.StationKey = strings.Repeat("k", 80)
		widest.Status = strings.Repeat("s", 32)
		widest.EvseId = math.MaxInt32
		require.NoError(t, s.AppendStatusHistory(ctx, widest))
	})

	t.Run("the entries of a station, the newest first", func(t *testing.T) {
		s := newStore(t)
		morning(t, s)
		// another station of the org, and the same station while another org owned it
		other := connectorEntry(historyAt(9, 0, 0), 1, store.ConnectorStatusFaulted)
		other.StationKey = historyOtherStation
		formerOwner := connectorEntry(historyAt(9, 0, 0), 1, store.ConnectorStatusUnavailable)
		formerOwner.OrgId = orgB
		appendAll(t, s, other, formerOwner)

		page := list(t, s, historyQuery())
		assert.Equal(t, morningNewestFirst, historyLines(page.Entries))
		assert.Nil(t, page.Next)

		byOrg := historyQuery()
		byOrg.OrgId = orgB
		assert.Equal(t, []string{"connector 0/1 Unavailable"}, historyLines(list(t, s, byOrg).Entries))
		byOrg.OrgId = orgC
		assert.Empty(t, list(t, s, byOrg).Entries)

		inCapitals := historyQuery()
		inCapitals.OrgId = strings.ToUpper(orgA)
		assert.Len(t, list(t, s, inCapitals).Entries, 10, "an org id is a UUID in any case")

		otherStation := historyQuery()
		otherStation.StationKey = historyOtherStation
		assert.Equal(t, []string{"connector 0/1 Faulted"}, historyLines(list(t, s, otherStation).Entries))
	})

	t.Run("filters", func(t *testing.T) {
		s := newStore(t)
		morning(t, s)
		connector, connectivity := store.StatusHistoryKindConnector, store.StatusHistoryKindConnectivity

		for name, tc := range map[string]struct {
			change func(q *store.StatusHistoryQuery)
			want   []string
		}{
			"the connectivity": {
				func(q *store.StatusHistoryQuery) { q.Kind = &connectivity },
				[]string{"connectivity 0/0 Connected", "connectivity 0/0 Disconnected", "connectivity 0/0 Connected"},
			},
			"the statuses": {
				func(q *store.StatusHistoryQuery) { q.Kind = &connector },
				[]string{"connector 0/1 Finishing", "connector 0/1 Charging", "connector 0/1 Preparing", "connector 2/1 Available",
					"connector 0/2 Available", "connector 0/1 Available", "connector 0/0 Available"},
			},
			"a connector id, on every EVSE": {
				func(q *store.StatusHistoryQuery) { q.ConnectorId = ptr(1) },
				[]string{"connector 0/1 Finishing", "connector 0/1 Charging", "connector 0/1 Preparing", "connector 2/1 Available",
					"connector 0/1 Available"},
			},
			"connector 0 with the connectivity": {
				func(q *store.StatusHistoryQuery) { q.ConnectorId = ptr(0) },
				[]string{"connectivity 0/0 Connected", "connectivity 0/0 Disconnected", "connector 0/0 Available", "connectivity 0/0 Connected"},
			},
			"the station as a whole": {
				func(q *store.StatusHistoryQuery) { q.Kind, q.ConnectorId = &connector, ptr(0) },
				[]string{"connector 0/0 Available"},
			},
			"an EVSE": {
				func(q *store.StatusHistoryQuery) { q.EvseId = ptr(2) },
				[]string{"connector 2/1 Available"},
			},
			"an EVSE and a connector": {
				func(q *store.StatusHistoryQuery) { q.EvseId, q.ConnectorId = ptr(0), ptr(2) },
				[]string{"connector 0/2 Available"},
			},
			"a connector that never reported": {
				func(q *store.StatusHistoryQuery) { q.ConnectorId = ptr(7) },
				[]string{},
			},
			"a period: from is included, to is not": {
				func(q *store.StatusHistoryQuery) { q.From, q.To = historyAt(9, 0, 0), historyAt(9, 30, 0) },
				[]string{"connector 0/1 Charging", "connector 0/1 Preparing"},
			},
			"a period and a kind": {
				func(q *store.StatusHistoryQuery) {
					q.From, q.To, q.Kind = historyAt(9, 30, 0), historyAt(11, 0, 0), &connectivity
				},
				[]string{"connectivity 0/0 Connected", "connectivity 0/0 Disconnected"},
			},
			"a period with nothing in it": {
				func(q *store.StatusHistoryQuery) { q.From, q.To = historyAt(11, 0, 0), historyAt(12, 0, 0) },
				[]string{},
			},
		} {
			q := historyQuery()
			tc.change(&q)
			page := list(t, s, q)
			assert.Equal(t, tc.want, historyLines(page.Entries), name)
			assert.Nil(t, page.Next, name)
		}
	})

	t.Run("page by page", func(t *testing.T) {
		s := newStore(t)
		morning(t, s)
		// entries of the same microsecond are ordered by their ids
		same := historyAt(10, 30, 0)
		for i := 0; i < 5; i++ {
			appendAll(t, s, connectorEntry(same.Add(time.Duration(i)*100*time.Nanosecond), 1, store.ConnectorStatusType("Same"+strconv.Itoa(i))))
		}
		whole := list(t, s, historyQuery())
		require.Len(t, whole.Entries, 15)
		assert.Equal(t, []string{"connector 0/1 Same4", "connector 0/1 Same3", "connector 0/1 Same2", "connector 0/1 Same1", "connector 0/1 Same0"},
			historyLines(whole.Entries[:5]))

		for _, limit := range []int{1, 2, 4, 7, 14, 15} {
			var got []*store.StatusHistoryEntry
			q := historyQuery()
			q.Limit = limit
			for pages := 0; ; pages++ {
				require.Less(t, pages, 16, "the pages come to an end")
				page := list(t, s, q)
				require.LessOrEqual(t, len(page.Entries), limit)
				got = append(got, page.Entries...)
				if page.Next == nil {
					break
				}
				require.Len(t, page.Entries, limit, "a page before the last one is full")
				last := page.Entries[len(page.Entries)-1]
				assert.Equal(t, &store.StatusHistoryCursor{EffectiveAt: last.EffectiveAt, Id: last.Id}, page.Next)
				q.After = page.Next
			}
			assert.Equal(t, whole.Entries, got, "limit %d: every entry once, in the order of the whole list", limit)
		}

		// the cursor keeps its place with a filter, and survives its encoding
		connectivity := store.StatusHistoryKindConnectivity
		q := historyQuery()
		q.Kind, q.Limit = &connectivity, 2
		first := list(t, s, q)
		require.NotNil(t, first.Next)
		decoded, err := store.DecodeStatusHistoryCursor(store.EncodeStatusHistoryCursor(*first.Next))
		require.NoError(t, err)
		q.After = decoded
		second := list(t, s, q)
		assert.Equal(t, []string{"connectivity 0/0 Connected"}, historyLines(second.Entries))
		assert.Nil(t, second.Next)
	})

	t.Run("a query that cannot be answered is refused", func(t *testing.T) {
		s := newStore(t)
		unknown := store.StatusHistoryKind("firmware")
		for name, change := range map[string]func(q *store.StatusHistoryQuery){
			"no org":                 func(q *store.StatusHistoryQuery) { q.OrgId = "" },
			"an org that is no UUID": func(q *store.StatusHistoryQuery) { q.OrgId = "tenant-a" },
			"no station key":         func(q *store.StatusHistoryQuery) { q.StationKey = "" },
			"no from":                func(q *store.StatusHistoryQuery) { q.From = time.Time{} },
			"no to":                  func(q *store.StatusHistoryQuery) { q.To = time.Time{} },
			"limit 0":                func(q *store.StatusHistoryQuery) { q.Limit = 0 },
			"limit over the maximum": func(q *store.StatusHistoryQuery) { q.Limit = store.MaxStatusHistoryQueryLimit + 1 },
			"an unknown kind":        func(q *store.StatusHistoryQuery) { q.Kind = &unknown },
			"a negative EVSE":        func(q *store.StatusHistoryQuery) { q.EvseId = ptr(-1) },
			"a negative connector":   func(q *store.StatusHistoryQuery) { q.ConnectorId = ptr(-1) },
		} {
			q := historyQuery()
			change(&q)
			_, err := s.ListStatusHistory(ctx, q)
			assert.Error(t, err, name)
		}
	})

	t.Run("the last status of a timeline before a time", func(t *testing.T) {
		s := newStore(t)
		morning(t, s)
		formerOwner := connectorEntry(historyAt(9, 0, 30), 1, store.ConnectorStatusUnavailable)
		formerOwner.OrgId = orgB
		appendAll(t, s, formerOwner)
		connector, connectivity := store.StatusHistoryKindConnector, store.StatusHistoryKindConnectivity

		last := func(orgId string, kind store.StatusHistoryKind, evseId, connectorId int, at time.Time) string {
			t.Helper()
			entry, err := s.LastStatusBefore(ctx, orgId, historyStation, kind, evseId, connectorId, at)
			require.NoError(t, err)
			if entry == nil {
				return ""
			}
			return historyLine(entry) + " at " + entry.EffectiveAt.Format("15:04:05")
		}

		assert.Equal(t, "connector 0/1 Charging at 09:01:00", last(orgA, connector, 0, 1, historyAt(9, 30, 0)))
		assert.Equal(t, "connector 0/1 Charging at 09:01:00", last(strings.ToUpper(orgA), connector, 0, 1, historyAt(9, 30, 0)))
		// an entry at the time itself is not before it
		assert.Equal(t, "connector 0/1 Preparing at 09:00:00", last(orgA, connector, 0, 1, historyAt(9, 1, 0)))
		assert.Equal(t, "connector 0/1 Charging at 09:01:00", last(orgA, connector, 0, 1, historyAt(9, 1, 0).Add(time.Microsecond)))
		assert.Equal(t, "connector 0/1 Available at 08:00:02", last(orgA, connector, 0, 1, historyAt(9, 0, 0)))
		assert.Equal(t, "", last(orgA, connector, 0, 1, historyAt(8, 0, 2)), "nothing before the first entry")
		// each timeline has its own
		assert.Equal(t, "connector 0/0 Available at 08:00:01", last(orgA, connector, 0, 0, historyAt(12, 0, 0)))
		assert.Equal(t, "connector 0/2 Available at 08:00:03", last(orgA, connector, 0, 2, historyAt(12, 0, 0)))
		assert.Equal(t, "connector 2/1 Available at 08:00:04", last(orgA, connector, 2, 1, historyAt(12, 0, 0)))
		assert.Equal(t, "connectivity 0/0 Disconnected at 09:30:00", last(orgA, connectivity, 0, 0, historyAt(9, 31, 0)))
		assert.Equal(t, "connectivity 0/0 Connected at 09:31:00", last(orgA, connectivity, 0, 0, historyAt(12, 0, 0)))
		assert.Equal(t, "", last(orgA, connector, 0, 9, historyAt(12, 0, 0)), "a connector that never reported")
		// the entries that were recorded while another org owned the station are its own
		assert.Equal(t, "connector 0/1 Unavailable at 09:00:30", last(orgB, connector, 0, 1, historyAt(12, 0, 0)))
		assert.Equal(t, "", last(orgC, connector, 0, 1, historyAt(12, 0, 0)))

		// of two entries at the same time, the one that was stored last
		appendAll(t, s,
			connectorEntry(historyAt(11, 0, 0), 2, store.ConnectorStatusPreparing),
			connectorEntry(historyAt(11, 0, 0), 2, store.ConnectorStatusCharging),
		)
		assert.Equal(t, "connector 0/2 Charging at 11:00:00", last(orgA, connector, 0, 2, historyAt(12, 0, 0)))

		_, err := s.LastStatusBefore(ctx, "tenant-a", historyStation, connector, 0, 1, historyAt(12, 0, 0))
		assert.Error(t, err)
		_, err = s.LastStatusBefore(ctx, orgA, historyStation, "firmware", 0, 1, historyAt(12, 0, 0))
		assert.Error(t, err)
		_, err = s.LastStatusBefore(ctx, orgA, historyStation, connector, 0, -1, historyAt(12, 0, 0))
		assert.Error(t, err)
	})

	t.Run("the changes of a timeline in a period, the oldest first", func(t *testing.T) {
		s := newStore(t)
		morning(t, s)
		formerOwner := connectorEntry(historyAt(9, 0, 30), 1, store.ConnectorStatusUnavailable)
		formerOwner.OrgId = orgB
		// stored out of order: an entry that arrives late is in its place all the same
		late := connectorEntry(historyAt(9, 0, 45), 1, store.ConnectorStatusSuspendedEV)
		appendAll(t, s, formerOwner, late,
			connectorEntry(historyAt(10, 0, 0), 1, store.ConnectorStatusAvailable))
		connector, connectivity := store.StatusHistoryKindConnector, store.StatusHistoryKindConnectivity

		rangeOf := func(orgId string, kind store.StatusHistoryKind, evseId, connectorId int, from, to time.Time) []string {
			t.Helper()
			entries, err := s.ListStatusHistoryRange(ctx, orgId, historyStation, kind, evseId, connectorId, from, to)
			require.NoError(t, err)
			require.NotNil(t, entries)
			lines := make([]string, len(entries))
			for i, e := range entries {
				lines[i] = e.Status + " at " + e.EffectiveAt.Format("15:04:05")
			}
			return lines
		}

		assert.Equal(t, []string{
			"Available at 08:00:02", "Preparing at 09:00:00", "SuspendedEV at 09:00:45", "Charging at 09:01:00",
			"Finishing at 10:00:00", "Available at 10:00:00",
		}, rangeOf(orgA, connector, 0, 1, historyDay, historyDay.AddDate(0, 0, 1)))
		// from is included, to is not
		assert.Equal(t, []string{"Preparing at 09:00:00", "SuspendedEV at 09:00:45"},
			rangeOf(orgA, connector, 0, 1, historyAt(9, 0, 0), historyAt(9, 1, 0)))
		assert.Equal(t, []string{"Connected at 08:00:00", "Disconnected at 09:30:00", "Connected at 09:31:00"},
			rangeOf(orgA, connectivity, 0, 0, historyDay, historyDay.AddDate(0, 0, 1)))
		assert.Equal(t, []string{"Available at 08:00:04"}, rangeOf(strings.ToUpper(orgA), connector, 2, 1, historyDay, historyDay.AddDate(0, 0, 1)))
		assert.Equal(t, []string{"Unavailable at 09:00:30"}, rangeOf(orgB, connector, 0, 1, historyDay, historyDay.AddDate(0, 0, 1)))
		assert.Empty(t, rangeOf(orgA, connector, 0, 9, historyDay, historyDay.AddDate(0, 0, 1)))
		assert.Empty(t, rangeOf(orgA, connector, 0, 1, historyAt(12, 0, 0), historyAt(13, 0, 0)))
		assert.Empty(t, rangeOf(orgA, connector, 0, 1, historyAt(10, 0, 0), historyAt(9, 0, 0)), "a period that ends before it starts")

		_, err := s.ListStatusHistoryRange(ctx, "", historyStation, connector, 0, 1, historyDay, historyDay.AddDate(0, 0, 1))
		assert.Error(t, err)
		_, err = s.ListStatusHistoryRange(ctx, orgA, "", connector, 0, 1, historyDay, historyDay.AddDate(0, 0, 1))
		assert.Error(t, err)
	})

	t.Run("prune removes the entries before a time, of every org and station", func(t *testing.T) {
		s := newStore(t)
		morning(t, s)
		other := connectorEntry(historyAt(8, 30, 0), 1, store.ConnectorStatusFaulted)
		other.StationKey = historyOtherStation
		formerOwner := connectorEntry(historyAt(8, 45, 0), 1, store.ConnectorStatusUnavailable)
		formerOwner.OrgId = orgB
		appendAll(t, s, other, formerOwner)

		removed, err := s.PruneStatusHistory(ctx, historyAt(9, 1, 0))
		require.NoError(t, err)
		assert.Equal(t, int64(8), removed, "the 6 entries of the station before 09:01, and the two of the other station and org")

		// the entry at the time itself is kept
		assert.Equal(t, []string{"connector 0/1 Finishing", "connectivity 0/0 Connected", "connectivity 0/0 Disconnected", "connector 0/1 Charging"},
			historyLines(list(t, s, historyQuery()).Entries))
		otherStation := historyQuery()
		otherStation.StationKey = historyOtherStation
		assert.Empty(t, list(t, s, otherStation).Entries)

		removed, err = s.PruneStatusHistory(ctx, historyAt(9, 1, 0))
		require.NoError(t, err)
		assert.Zero(t, removed, "a second run finds nothing")

		_, err = s.PruneStatusHistory(ctx, time.Time{})
		assert.Error(t, err, "a prune without a time would remove everything")
	})

	t.Run("the entries of an org are deleted with it", func(t *testing.T) {
		s := newStore(t)
		morning(t, s)
		formerOwner := connectorEntry(historyAt(9, 0, 30), 1, store.ConnectorStatusUnavailable)
		formerOwner.OrgId = orgB
		otherOfB := connectivityEntry(historyAt(9, 0, 0), true)
		otherOfB.OrgId, otherOfB.StationKey = orgB, "bbbb.cs001"
		appendAll(t, s, formerOwner, otherOfB)

		removed, err := s.DeleteStatusHistoryForOrg(ctx, strings.ToUpper(orgB))
		require.NoError(t, err)
		assert.Equal(t, int64(2), removed)

		ofB := historyQuery()
		ofB.OrgId = orgB
		assert.Empty(t, list(t, s, ofB).Entries)
		assert.Len(t, list(t, s, historyQuery()).Entries, 10, "the entries of the other org stay")

		removed, err = s.DeleteStatusHistoryForOrg(ctx, orgC)
		require.NoError(t, err)
		assert.Zero(t, removed)
		_, err = s.DeleteStatusHistoryForOrg(ctx, "tenant-b")
		assert.Error(t, err)
	})
}
