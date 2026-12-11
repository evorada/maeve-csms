// SPDX-License-Identifier: Apache-2.0

package store_test

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thoughtworks/maeve-csms/manager/store"
)

const statusHistoryOrg = "0193b2c4-0000-7000-8000-0000000000a1"

func statusHistoryEntry() *store.StatusHistoryEntry {
	return &store.StatusHistoryEntry{
		OrgId:       statusHistoryOrg,
		StationKey:  "k7f2.cs001",
		ConnectorId: 1,
		Kind:        store.StatusHistoryKindConnector,
		Status:      string(store.ConnectorStatusCharging),
		EffectiveAt: time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC),
	}
}

func TestCheckStatusHistoryEntry(t *testing.T) {
	require.NoError(t, store.CheckStatusHistoryEntry(statusHistoryEntry()))
	assert.EqualError(t, store.CheckStatusHistoryEntry(nil), "no entry")

	connectivity := statusHistoryEntry()
	connectivity.Kind, connectivity.ConnectorId, connectivity.Status = store.StatusHistoryKindConnectivity, 0, store.ConnectivityDisconnected
	require.NoError(t, store.CheckStatusHistoryEntry(connectivity))

	for name, c := range map[string]struct {
		change func(e *store.StatusHistoryEntry)
		want   string
	}{
		"org":              {func(e *store.StatusHistoryEntry) { e.OrgId = "tenant-a" }, `org id "tenant-a" is not a UUID`},
		"station key":      {func(e *store.StatusHistoryEntry) { e.StationKey = "" }, `station key "" is not 1 to 80 characters`},
		"station key \xff": {func(e *store.StatusHistoryEntry) { e.StationKey = "cs\xff" }, "is not 1 to 80 characters"},
		"kind":             {func(e *store.StatusHistoryEntry) { e.Kind = "firmware" }, `kind "firmware" is not "connector" or "connectivity"`},
		"status":           {func(e *store.StatusHistoryEntry) { e.Status = "" }, `status "" is not 1 to 32 characters`},
		"status with zero": {func(e *store.StatusHistoryEntry) { e.Status = "Avail\x00able" }, "is not 1 to 32 characters"},
		"EVSE":             {func(e *store.StatusHistoryEntry) { e.EvseId = -1 }, "EVSE id -1 is not 0 to 2147483647"},
		"connector":        {func(e *store.StatusHistoryEntry) { e.ConnectorId = -2 }, "connector id -2 is not 0 to 2147483647"},
		"time":             {func(e *store.StatusHistoryEntry) { e.EffectiveAt = time.Time{} }, "no effective time"},
		"connectivity of a connector": {
			func(e *store.StatusHistoryEntry) {
				e.Kind, e.Status = store.StatusHistoryKindConnectivity, store.ConnectivityConnected
			},
			"a connectivity entry is about the whole station: its EVSE id and its connector id must be 0",
		},
		"connectivity with a status of a connector": {
			func(e *store.StatusHistoryEntry) { e.Kind, e.ConnectorId = store.StatusHistoryKindConnectivity, 0 },
			`the status of a connectivity entry must be "Connected" or "Disconnected"`,
		},
	} {
		e := statusHistoryEntry()
		c.change(e)
		assert.ErrorContains(t, store.CheckStatusHistoryEntry(e), c.want, name)
	}

	// every problem of an entry is named
	wrong := statusHistoryEntry()
	wrong.OrgId, wrong.Status = "", ""
	err := store.CheckStatusHistoryEntry(wrong)
	assert.ErrorContains(t, err, "org id")
	assert.ErrorContains(t, err, "; status")
}

func TestStorableStatusHistoryEntry(t *testing.T) {
	paris := time.FixedZone("CET", 3600)
	stationTime := time.Date(2026, 12, 1, 10, 0, 0, 999999999, paris)
	entry := &store.StatusHistoryEntry{
		Id:               7,
		OrgId:            strings.ToUpper(statusHistoryOrg),
		StationKey:       "k7f2.cs001",
		ConnectorId:      1,
		Kind:             store.StatusHistoryKindConnector,
		Status:           "Faulted",
		ErrorCode:        ptr(strings.Repeat("é", 65)),
		Info:             ptr("a\x00b"),
		VendorId:         ptr(""),
		VendorErrorCode:  ptr("E\xff"),
		StationTimestamp: &stationTime,
		EffectiveAt:      stationTime,
		RecordedAt:       stationTime.Add(time.Second),
	}
	got := store.StorableStatusHistoryEntry(entry)

	wantAt := time.Date(2026, 12, 1, 9, 0, 0, 999999000, time.UTC)
	assert.Equal(t, &store.StatusHistoryEntry{
		OrgId:            statusHistoryOrg,
		StationKey:       "k7f2.cs001",
		ConnectorId:      1,
		Kind:             store.StatusHistoryKindConnector,
		Status:           "Faulted",
		ErrorCode:        ptr(strings.Repeat("é", 64)),
		Info:             ptr("a�b"),
		VendorErrorCode:  ptr("E�"),
		StationTimestamp: ptr(wantAt),
		EffectiveAt:      wantAt,
		RecordedAt:       wantAt.Add(time.Second),
	}, got)

	// the entry itself is not changed
	assert.Equal(t, int64(7), entry.Id)
	assert.Equal(t, strings.ToUpper(statusHistoryOrg), entry.OrgId)
	assert.Equal(t, "a\x00b", *entry.Info)
	assert.Same(t, &stationTime, entry.StationTimestamp)
	assert.NotSame(t, entry.StationTimestamp, got.StationTimestamp)

	// an entry without a time of its own keeps none: the store sets it
	entry.RecordedAt = time.Time{}
	entry.StationTimestamp = nil
	got = store.StorableStatusHistoryEntry(entry)
	assert.True(t, got.RecordedAt.IsZero())
	assert.Nil(t, got.StationTimestamp)
}

func TestCheckStatusHistoryQuery(t *testing.T) {
	query := func() store.StatusHistoryQuery {
		return store.StatusHistoryQuery{
			OrgId: statusHistoryOrg, StationKey: "k7f2.cs001",
			From: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC), To: time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC),
			Limit: 1,
		}
	}
	require.NoError(t, store.CheckStatusHistoryQuery(query()))
	widest := query()
	connectivity := store.StatusHistoryKindConnectivity
	widest.Kind, widest.EvseId, widest.ConnectorId, widest.Limit = &connectivity, ptr(0), ptr(0), store.MaxStatusHistoryQueryLimit
	require.NoError(t, store.CheckStatusHistoryQuery(widest))

	unknown := store.StatusHistoryKind("firmware")
	for name, c := range map[string]struct {
		change func(q *store.StatusHistoryQuery)
		want   string
	}{
		"org":       {func(q *store.StatusHistoryQuery) { q.OrgId = "" }, `org id "" is not a UUID`},
		"station":   {func(q *store.StatusHistoryQuery) { q.StationKey = "" }, "no station key"},
		"kind":      {func(q *store.StatusHistoryQuery) { q.Kind = &unknown }, `kind "firmware" is not "connector" or "connectivity"`},
		"EVSE":      {func(q *store.StatusHistoryQuery) { q.EvseId = ptr(-1) }, "EVSE id -1 is not 0 to 2147483647"},
		"connector": {func(q *store.StatusHistoryQuery) { q.ConnectorId = ptr(-1) }, "connector id -1 is not 0 to 2147483647"},
		"from":      {func(q *store.StatusHistoryQuery) { q.From = time.Time{} }, "no time range"},
		"to":        {func(q *store.StatusHistoryQuery) { q.To = time.Time{} }, "no time range"},
		"limit 0":   {func(q *store.StatusHistoryQuery) { q.Limit = 0 }, "limit 0 is not 1 to 1000"},
		"limit":     {func(q *store.StatusHistoryQuery) { q.Limit = 1001 }, "limit 1001 is not 1 to 1000"},
	} {
		q := query()
		c.change(&q)
		assert.ErrorContains(t, store.CheckStatusHistoryQuery(q), c.want, name)
	}
}

func TestCheckStatusHistorySubject(t *testing.T) {
	require.NoError(t, store.CheckStatusHistorySubject(statusHistoryOrg, "k7f2.cs001", store.StatusHistoryKindConnector, 0, 1))
	require.NoError(t, store.CheckStatusHistorySubject(statusHistoryOrg, "k7f2.cs001", store.StatusHistoryKindConnectivity, 0, 0))

	assert.ErrorContains(t, store.CheckStatusHistorySubject("tenant-a", "k7f2.cs001", store.StatusHistoryKindConnector, 0, 1), "is not a UUID")
	assert.ErrorContains(t, store.CheckStatusHistorySubject(statusHistoryOrg, "", store.StatusHistoryKindConnector, 0, 1), "no station key")
	assert.ErrorContains(t, store.CheckStatusHistorySubject(statusHistoryOrg, "k7f2.cs001", "", 0, 1), "kind")
	assert.ErrorContains(t, store.CheckStatusHistorySubject(statusHistoryOrg, "k7f2.cs001", store.StatusHistoryKindConnector, -1, 1), "EVSE id -1")
	assert.ErrorContains(t, store.CheckStatusHistorySubject(statusHistoryOrg, "k7f2.cs001", store.StatusHistoryKindConnector, 0, -1), "connector id -1")
}

func TestStatusHistoryCursor(t *testing.T) {
	at := store.StatusHistoryTimestamp(time.Date(2026, 12, 5, 11, 30, 15, 123456789, time.FixedZone("CET", 3600)))
	require.Equal(t, time.Date(2026, 12, 5, 10, 30, 15, 123456000, time.UTC), at)

	for _, c := range []store.StatusHistoryCursor{
		{EffectiveAt: at, Id: 42},
		{EffectiveAt: at.Truncate(time.Second), Id: 1},
		{EffectiveAt: at.In(time.FixedZone("CET", 3600)), Id: 9223372036854775807},
	} {
		cursor := store.EncodeStatusHistoryCursor(c)
		got, err := store.DecodeStatusHistoryCursor(cursor)
		require.NoError(t, err, cursor)
		require.NotNil(t, got)
		assert.True(t, got.EffectiveAt.Equal(c.EffectiveAt), cursor)
		assert.Equal(t, time.UTC, got.EffectiveAt.Location())
		assert.Equal(t, c.Id, got.Id)
		assert.NotContains(t, cursor, "=", "no padding: the cursor goes in a URL")
	}

	first, err := store.DecodeStatusHistoryCursor("")
	require.NoError(t, err)
	assert.Nil(t, first)

	for _, cursor := range []string{
		"not a cursor",
		store.EncodeKeyCursor("2026-12-05T10:30:15.123456Z"),
		store.EncodeKeyCursor("2026-12-05T10:30:15.123456Z|forty-two"),
		store.EncodeKeyCursor("2026-12-05T10:30:15.123456Z|-1"),
		store.EncodeKeyCursor("|42"),
		store.EncodeCdrCursor(at, statusHistoryOrg),
	} {
		got, err := store.DecodeStatusHistoryCursor(cursor)
		assert.ErrorIs(t, err, store.ErrInvalidCursor, cursor)
		assert.Nil(t, got, cursor)
	}
}
