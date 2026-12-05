// SPDX-License-Identifier: Apache-2.0

package store_test

import (
	"math"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thoughtworks/maeve-csms/manager/store"
)

const presenceOrg = "0193b2c4-0000-7000-8000-0000000000a1"

func TestCheckConnectorPresence(t *testing.T) {
	at := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	good := []store.ConnectorRef{
		{EvseId: 1, ConnectorId: 1, SubjectKey: "k7f2.CS001#1"},
		{EvseId: 2, ConnectorId: 2, SubjectKey: "k7f2.CS001#2.2"},
	}
	require.NoError(t, store.CheckConnectorPresence(presenceOrg, "k7f2.CS001", good, at))
	require.NoError(t, store.CheckConnectorPresence(strings.ToUpper(presenceOrg), "k7f2.CS001", nil, at), "no connector is nothing to write")
	// EVSE 0 and connector 0 are ids that the table holds
	require.NoError(t, store.CheckConnectorPresence(presenceOrg, "k7f2.CS001", []store.ConnectorRef{{SubjectKey: "k7f2.CS001#0"}}, at))
	// the widest keys and ids
	require.NoError(t, store.CheckConnectorPresence(presenceOrg, strings.Repeat("é", 80), []store.ConnectorRef{
		{EvseId: math.MaxInt32, ConnectorId: math.MaxInt32, SubjectKey: strings.Repeat("é", 120)},
	}, at))

	connector := func(c store.ConnectorRef) []store.ConnectorRef { return []store.ConnectorRef{good[0], c} }
	for name, c := range map[string]struct {
		orgId      string
		stationKey string
		connectors []store.ConnectorRef
		at         time.Time
		want       string
	}{
		"org":                   {"tenant-a", "k7f2.CS001", good, at, `org id "tenant-a" is not a UUID`},
		"no org":                {"", "k7f2.CS001", good, at, `org id "" is not a UUID`},
		"station key":           {presenceOrg, "", good, at, `station key "" is not 1 to 80 characters`},
		"long station key":      {presenceOrg, strings.Repeat("x", 81), good, at, "is not 1 to 80 characters"},
		"station key \xff":      {presenceOrg, "cs\xff", good, at, "is not 1 to 80 characters"},
		"station key with zero": {presenceOrg, "cs\x00001", good, at, "is not 1 to 80 characters"},
		"time":                  {presenceOrg, "k7f2.CS001", good, time.Time{}, "no time"},
		"EVSE":                  {presenceOrg, "k7f2.CS001", connector(store.ConnectorRef{EvseId: -1, ConnectorId: 1, SubjectKey: "k"}), at, "EVSE id -1 is not 0 to 2147483647"},
		"large EVSE":            {presenceOrg, "k7f2.CS001", connector(store.ConnectorRef{EvseId: math.MaxInt32 + 1, ConnectorId: 1, SubjectKey: "k"}), at, "EVSE id 2147483648 is not 0 to 2147483647"},
		"connector":             {presenceOrg, "k7f2.CS001", connector(store.ConnectorRef{EvseId: 1, ConnectorId: -2, SubjectKey: "k"}), at, "connector id -2 is not 0 to 2147483647"},
		"subject key":           {presenceOrg, "k7f2.CS001", connector(store.ConnectorRef{EvseId: 3, ConnectorId: 1}), at, `subject key "" of connector 3/1 is not 1 to 120 characters`},
		"long subject key":      {presenceOrg, "k7f2.CS001", connector(store.ConnectorRef{EvseId: 3, ConnectorId: 1, SubjectKey: strings.Repeat("x", 121)}), at, "of connector 3/1 is not 1 to 120 characters"},
		"subject key with zero": {presenceOrg, "k7f2.CS001", connector(store.ConnectorRef{EvseId: 3, ConnectorId: 1, SubjectKey: "k\x00"}), at, "of connector 3/1 is not 1 to 120 characters"},
	} {
		assert.ErrorContains(t, store.CheckConnectorPresence(c.orgId, c.stationKey, c.connectors, c.at), c.want, name)
	}

	// every problem is named
	err := store.CheckConnectorPresence("", "", []store.ConnectorRef{{EvseId: -1, ConnectorId: -1}}, time.Time{})
	for _, want := range []string{"org id", "; station key", "; no time", "; EVSE id", "; connector id", "; subject key"} {
		assert.ErrorContains(t, err, want)
	}
}

func TestStorableConnectorRefs(t *testing.T) {
	assert.Empty(t, store.StorableConnectorRefs(nil))
	assert.NotNil(t, store.StorableConnectorRefs(nil))

	given := []store.ConnectorRef{
		{EvseId: 2, ConnectorId: 2, SubjectKey: "cs#2.2"},
		{EvseId: 10, ConnectorId: 1, SubjectKey: "cs#10"},
		{EvseId: 1, ConnectorId: 1, SubjectKey: "cs#1.1"},
		{EvseId: 2, ConnectorId: 1, SubjectKey: "cs#2.1"},
		// named again: its last subject key is kept
		{EvseId: 1, ConnectorId: 1, SubjectKey: "cs#1"},
	}
	before := append([]store.ConnectorRef(nil), given...)
	assert.Equal(t, []store.ConnectorRef{
		{EvseId: 1, ConnectorId: 1, SubjectKey: "cs#1"},
		{EvseId: 2, ConnectorId: 1, SubjectKey: "cs#2.1"},
		{EvseId: 2, ConnectorId: 2, SubjectKey: "cs#2.2"},
		{EvseId: 10, ConnectorId: 1, SubjectKey: "cs#10"},
	}, store.StorableConnectorRefs(given))
	assert.Equal(t, before, given, "what it was given is not changed")
}

func TestPresenceDayAndTimestamp(t *testing.T) {
	day := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	tokyo := time.FixedZone("JST", 9*3600)
	honolulu := time.FixedZone("HST", -10*3600)

	for name, at := range map[string]time.Time{
		"midnight":                day,
		"the last nanosecond":     day.Add(24*time.Hour - time.Nanosecond),
		"the morning in Tokyo":    time.Date(2026, 12, 1, 9, 0, 0, 0, tokyo),
		"the next day in Tokyo":   time.Date(2026, 12, 2, 8, 59, 59, 0, tokyo),
		"the evening in Honolulu": time.Date(2026, 11, 30, 14, 0, 0, 0, honolulu),
	} {
		got := store.PresenceDay(at)
		assert.True(t, got.Equal(day), "%s: %s", name, got)
		assert.Equal(t, time.UTC, got.Location(), name)
	}
	assert.Equal(t, day.AddDate(0, 0, 1), store.PresenceDay(day.Add(24*time.Hour)))
	assert.Equal(t, day.AddDate(0, 0, -1), store.PresenceDay(day.Add(-time.Nanosecond)))

	got := store.PresenceTimestamp(time.Date(2026, 12, 1, 18, 30, 0, 123456789, tokyo))
	assert.Equal(t, time.Date(2026, 12, 1, 9, 30, 0, 123456000, time.UTC), got)
	assert.Equal(t, time.UTC, got.Location())
}
