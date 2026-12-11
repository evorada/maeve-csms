// SPDX-License-Identifier: Apache-2.0

package usage_test

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	clockTest "k8s.io/utils/clock/testing"

	"github.com/thoughtworks/maeve-csms/manager/presence"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/store/inmemory"
	"github.com/thoughtworks/maeve-csms/manager/usage"
)

const (
	orgA = "0193b2c4-0000-7000-8000-0000000000a1"
	orgB = "0193b2c4-0000-7000-8000-0000000000b2"

	meter = usage.MeterActiveConnectors
)

var (
	// day is the UTC day that the tests ask for, and dayAfter the one after it.
	day      = time.Date(2026, 12, 4, 0, 0, 0, 0, time.UTC)
	dayAfter = day.AddDate(0, 0, 1)
	// morning and evening are two times of day.
	morning = day.Add(8 * time.Hour)
	evening = day.Add(20*time.Hour + 15*time.Minute + 123456*time.Microsecond)
)

// fixture is a usage service over the presence ledger of an in-memory store, with a
// clock that the test sets. It starts ten minutes after the end of day.
type fixture struct {
	engine  *inmemory.Store
	clock   *clockTest.FakePassiveClock
	service *usage.Service
}

func newFixture() *fixture {
	clk := clockTest.NewFakePassiveClock(dayAfter.Add(10 * time.Minute))
	engine := inmemory.NewStore(clk)
	return &fixture{
		engine: engine,
		clock:  clk,
		service: &usage.Service{
			Presence:        engine,
			Clock:           clk,
			CompletenessLag: 10 * time.Minute,
			RetentionDays:   400,
		},
	}
}

// connector is a connector as the asset model names it, under its subject key.
func connector(evseId, connectorId int, subjectKey string) store.ConnectorRef {
	return store.ConnectorRef{EvseId: evseId, ConnectorId: connectorId, SubjectKey: subjectKey}
}

// touch says that the charge station of the org was seen at the time with the connectors.
func (f *fixture) touch(t *testing.T, orgId, stationKey string, at time.Time, connectors ...store.ConnectorRef) {
	t.Helper()
	require.NoError(t, f.engine.TouchConnectorPresence(context.Background(), orgId, stationKey, connectors, at))
}

// usage asks for the active connectors of the org on the day, which must be answered.
func (f *fixture) usage(t *testing.T, orgId string, of time.Time) *usage.Report {
	t.Helper()
	report, err := f.service.Usage(context.Background(), orgId, meter, of)
	require.NoError(t, err)
	require.NotNil(t, report)
	require.NotNil(t, report.Rows, "a list, not nil")
	return report
}

func subjectKeys(report *usage.Report) []string {
	keys := make([]string, len(report.Rows))
	for i, row := range report.Rows {
		keys[i] = row.SubjectKey
	}
	return keys
}

func marshal(t *testing.T, report *usage.Report) string {
	t.Helper()
	payload, err := json.Marshal(report)
	require.NoError(t, err)
	return string(payload)
}

func TestUsageAnswersOneFactForEachConnectorOfTheDay(t *testing.T) {
	f := newFixture()
	// an OCPP 1.6 station (each connector is an EVSE with one connector) and an OCPP
	// 2.0.1 station whose EVSE 2 has two connectors
	f.touch(t, orgA, "k7f2.CS16", morning, connector(1, 1, "k7f2.CS16#1"), connector(2, 1, "k7f2.CS16#2"))
	f.touch(t, orgA, "k7f2.CS201", morning, connector(1, 1, "k7f2.CS201#1"), connector(2, 1, "k7f2.CS201#2.1"), connector(2, 2, "k7f2.CS201#2.2"))
	f.touch(t, orgA, "k7f2.CS201", evening, connector(1, 1, "k7f2.CS201#1"), connector(2, 1, "k7f2.CS201#2.1"), connector(2, 2, "k7f2.CS201#2.2"))

	report := f.usage(t, orgA, day)
	assert.Equal(t, "cpms.active_connectors", report.Meter)
	assert.Equal(t, "2026-12-04", report.Date)
	assert.True(t, report.Complete)
	assert.Equal(t, dayAfter.Add(10*time.Minute), report.AsOf)
	assert.Equal(t, time.UTC, report.AsOf.Location())

	fact := func(subjectKey, station, stationKey string, evseId, connectorId int, firstSeen, lastSeen string) usage.Row {
		return usage.Row{OrgId: orgA, SubjectKey: subjectKey, Quantity: 1, Attrs: map[string]any{
			"station": station, "station_key": stationKey, "evse_id": evseId, "connector_id": connectorId,
			"first_seen": firstSeen, "last_seen": lastSeen,
		}}
	}
	const first, last = "2026-12-04T08:00:00Z", "2026-12-04T20:15:00.123456Z"
	assert.Equal(t, []usage.Row{
		fact("k7f2.CS16#1", "CS16", "k7f2.CS16", 1, 1, first, first),
		fact("k7f2.CS16#2", "CS16", "k7f2.CS16", 2, 1, first, first),
		fact("k7f2.CS201#1", "CS201", "k7f2.CS201", 1, 1, first, last),
		fact("k7f2.CS201#2.1", "CS201", "k7f2.CS201", 2, 1, first, last),
		fact("k7f2.CS201#2.2", "CS201", "k7f2.CS201", 2, 2, first, last),
	}, report.Rows)

	// the payload that billing reads and hashes
	assert.Equal(t, `{"meter":"cpms.active_connectors","date":"2026-12-04","complete":true,"as_of":"2026-12-05T00:10:00Z","rows":[`+
		`{"org_id":"`+orgA+`","subject_key":"k7f2.CS16#1","quantity":1,"attrs":{"connector_id":1,"evse_id":1,"first_seen":"2026-12-04T08:00:00Z","last_seen":"2026-12-04T08:00:00Z","station":"CS16","station_key":"k7f2.CS16"}},`+
		`{"org_id":"`+orgA+`","subject_key":"k7f2.CS16#2","quantity":1,"attrs":{"connector_id":1,"evse_id":2,"first_seen":"2026-12-04T08:00:00Z","last_seen":"2026-12-04T08:00:00Z","station":"CS16","station_key":"k7f2.CS16"}},`+
		`{"org_id":"`+orgA+`","subject_key":"k7f2.CS201#1","quantity":1,"attrs":{"connector_id":1,"evse_id":1,"first_seen":"2026-12-04T08:00:00Z","last_seen":"2026-12-04T20:15:00.123456Z","station":"CS201","station_key":"k7f2.CS201"}},`+
		`{"org_id":"`+orgA+`","subject_key":"k7f2.CS201#2.1","quantity":1,"attrs":{"connector_id":1,"evse_id":2,"first_seen":"2026-12-04T08:00:00Z","last_seen":"2026-12-04T20:15:00.123456Z","station":"CS201","station_key":"k7f2.CS201"}},`+
		`{"org_id":"`+orgA+`","subject_key":"k7f2.CS201#2.2","quantity":1,"attrs":{"connector_id":2,"evse_id":2,"first_seen":"2026-12-04T08:00:00Z","last_seen":"2026-12-04T20:15:00.123456Z","station":"CS201","station_key":"k7f2.CS201"}}`+
		`]}`, marshal(t, report))
}

func TestUsageOfAStationWithoutAnOrgKey(t *testing.T) {
	// single tenancy mode: the station key is the id of the station
	f := newFixture()
	f.touch(t, orgA, "CP001", morning, connector(1, 1, "CP001#1"))

	report := f.usage(t, orgA, day)
	require.Len(t, report.Rows, 1)
	assert.Equal(t, "CP001#1", report.Rows[0].SubjectKey)
	assert.Equal(t, "CP001", report.Rows[0].Attrs["station"])
	assert.Equal(t, "CP001", report.Rows[0].Attrs["station_key"])
}

// The facts have the subject keys that the inventory of the org gives to the connectors:
// the platform reconciles the two.
func TestUsageHasTheSubjectKeysOfTheInventory(t *testing.T) {
	ctx := context.Background()
	f := newFixture()
	const stationKey = "k7f2.CP001"
	require.NoError(t, f.engine.SetChargeStationAuth(ctx, stationKey, &store.ChargeStationAuth{SecurityProfile: store.TLSWithBasicAuth, OrgId: orgA}))
	location := &store.AssetLocation{
		OrgId: orgA, PartyRef: "cpo-a", OcpiId: "PLAZA", Address: "Calle Mayor 1", City: "Madrid", Country: "ESP",
		Latitude: "40.416775", Longitude: "-3.703790", TimeZone: "Europe/Madrid", Publish: true,
	}
	require.NoError(t, f.engine.CreateAssetLocation(ctx, location))
	// EVSE 1 with one connector, EVSE 2 with two
	for ocppEvseId, connectorIds := range map[int][]int{1: {1}, 2: {1, 2}} {
		evse := &store.AssetEvse{OrgId: orgA, LocationId: location.Id, StationKey: stationKey, OcppEvseId: ocppEvseId}
		for _, id := range connectorIds {
			evse.Connectors = append(evse.Connectors, &store.AssetConnector{
				OcppConnectorId: id, Standard: "IEC_62196_T2", Format: "SOCKET", PowerType: "AC_3_PHASE", MaxVoltage: 400, MaxAmperage: 32,
			})
		}
		require.NoError(t, f.engine.CreateAssetEvse(ctx, evse))
	}

	// the station is sighted as the manager sights it, on the day
	f.clock.SetTime(morning)
	resolver := &presence.AssetResolver{Registry: f.engine, Assets: f.engine, Status: f.engine}
	tracker := presence.NewTracker(f.engine, f.engine, resolver, f.clock, presence.TrackerConfig{})
	tracker.Sight(stationKey)
	require.NoError(t, tracker.Close(ctx))
	f.clock.SetTime(dayAfter.Add(10 * time.Minute))

	inventory, next, err := f.engine.ListInventory(ctx, orgA, store.InventoryConnector, false, store.PageRequest{})
	require.NoError(t, err)
	require.Empty(t, next)
	ids := make([]string, len(inventory))
	for i, item := range inventory {
		ids[i] = item.Id
	}
	require.Equal(t, []string{"k7f2.CP001#1", "k7f2.CP001#2.1", "k7f2.CP001#2.2"}, ids)

	assert.Equal(t, ids, subjectKeys(f.usage(t, orgA, day)), "the same ids, in the same order")
}

func TestUsageIsCompleteOnceTheDayCanNoLongerChange(t *testing.T) {
	f := newFixture()
	f.touch(t, orgA, "k7f2.CS", morning, connector(1, 1, "k7f2.CS#1"))

	for name, tc := range map[string]struct {
		now      time.Time
		complete bool
	}{
		"during the day":                         {evening, false},
		"at the last moment of the day":          {dayAfter.Add(-time.Nanosecond), false},
		"when the day has ended":                 {dayAfter, false},
		"five minutes after the day":             {dayAfter.Add(5 * time.Minute), false},
		"just before the lag has passed":         {dayAfter.Add(10*time.Minute - time.Nanosecond), false},
		"when the lag has passed":                {dayAfter.Add(10 * time.Minute), true},
		"a week later":                           {dayAfter.AddDate(0, 0, 7), true},
		"in another time zone, before the lag":   {dayAfter.Add(9 * time.Minute).In(time.FixedZone("east", 14*3600)), false},
		"in another time zone, after the lag":    {dayAfter.Add(11 * time.Minute).In(time.FixedZone("west", -11*3600)), true},
		"with a clock that has a monotonic part": {time.Now().Add(time.Until(dayAfter.Add(time.Hour))), true},
	} {
		t.Run(name, func(t *testing.T) {
			f.clock.SetTime(tc.now)
			report := f.usage(t, orgA, day)
			assert.Equal(t, tc.complete, report.Complete)
			assert.True(t, report.AsOf.Equal(tc.now), "as of the time of the clock")
			assert.Equal(t, time.UTC, report.AsOf.Location())
			assert.Equal(t, []string{"k7f2.CS#1"}, subjectKeys(report))
		})
	}

	t.Run("today is never complete", func(t *testing.T) {
		f.clock.SetTime(evening)
		assert.False(t, f.usage(t, orgA, day).Complete)
		// nor an empty day
		assert.False(t, f.usage(t, orgB, day).Complete)
	})

	t.Run("with a longer lag", func(t *testing.T) {
		f.service.CompletenessLag = time.Hour
		defer func() { f.service.CompletenessLag = 10 * time.Minute }()
		f.clock.SetTime(dayAfter.Add(59 * time.Minute))
		assert.False(t, f.usage(t, orgA, day).Complete)
		f.clock.SetTime(dayAfter.Add(time.Hour))
		assert.True(t, f.usage(t, orgA, day).Complete)
	})
}

func TestUsageRefusesAMeterOrADayThatItCannotAnswer(t *testing.T) {
	f := newFixture()
	ctx := context.Background()
	// the clock says 2026-12-05 00:10 UTC, and the ledger keeps 400 days besides today
	today := dayAfter
	oldest := today.AddDate(0, 0, -400)

	for name, tc := range map[string]struct {
		meter string
		day   time.Time
		err   error
	}{
		"a meter that is not known":          {"cpms.sessions", day, usage.ErrUnknownMeter},
		"no meter":                           {"", day, usage.ErrUnknownMeter},
		"the meter without the product":      {"active_connectors", day, usage.ErrUnknownMeter},
		"the meter in upper case":            {"CPMS.ACTIVE_CONNECTORS", day, usage.ErrUnknownMeter},
		"an unknown meter of a day to come":  {"cpms.sessions", today.AddDate(0, 0, 1), usage.ErrUnknownMeter},
		"tomorrow":                           {meter, today.AddDate(0, 0, 1).Add(12 * time.Hour), usage.ErrFutureDate},
		"the first moment of tomorrow":       {meter, today.AddDate(0, 0, 1), usage.ErrFutureDate},
		"a day far ahead":                    {meter, today.AddDate(10, 0, 0), usage.ErrFutureDate},
		"the day before the oldest one kept": {meter, oldest.AddDate(0, 0, -1), usage.ErrExpiredDate},
		"the last moment of that day":        {meter, oldest.Add(-time.Nanosecond), usage.ErrExpiredDate},
		"a day long ago":                     {meter, time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC), usage.ErrExpiredDate},
		"no day":                             {meter, time.Time{}, usage.ErrExpiredDate},
		// 2026-12-05 14:00 at UTC-11 is 2026-12-06 01:00 UTC
		"a time of today whose UTC day is tomorrow": {meter, today.AddDate(0, 0, 1).Add(time.Hour).In(time.FixedZone("west", -11*3600)), usage.ErrFutureDate},
	} {
		t.Run(name, func(t *testing.T) {
			report, err := f.service.Usage(ctx, orgA, tc.meter, tc.day)
			require.ErrorIs(t, err, tc.err)
			assert.Nil(t, report)
		})
	}

	t.Run("today and the oldest day that is kept are answered", func(t *testing.T) {
		assert.Equal(t, "2026-12-05", f.usage(t, orgA, today).Date)
		assert.Equal(t, "2026-12-05", f.usage(t, orgA, today.Add(24*time.Hour-time.Nanosecond)).Date, "the last moment of today")
		report := f.usage(t, orgA, oldest)
		assert.Equal(t, "2025-10-31", report.Date)
		assert.True(t, report.Complete)
	})

	t.Run("the days that are kept follow the retention", func(t *testing.T) {
		f.service.RetentionDays = 1
		defer func() { f.service.RetentionDays = 400 }()
		assert.Equal(t, "2026-12-04", f.usage(t, orgA, day).Date)
		_, err := f.service.Usage(ctx, orgA, meter, day.AddDate(0, 0, -1))
		assert.ErrorIs(t, err, usage.ErrExpiredDate)
	})

	t.Run("the day is the UTC day of the time that is asked for", func(t *testing.T) {
		f.touch(t, orgA, "k7f2.CS", evening, connector(1, 1, "k7f2.CS#1"))
		// 2026-12-05 09:00 at UTC+14 is 2026-12-04 19:00 UTC
		east := time.Date(2026, 12, 5, 9, 0, 0, 0, time.FixedZone("east", 14*3600))
		report := f.usage(t, orgA, east)
		assert.Equal(t, "2026-12-04", report.Date)
		assert.Equal(t, []string{"k7f2.CS#1"}, subjectKeys(report))
	})
}

func TestUsageWithoutFactsIsAnEmptyList(t *testing.T) {
	f := newFixture()
	f.touch(t, orgA, "k7f2.CS", morning, connector(1, 1, "k7f2.CS#1"))

	for name, report := range map[string]*usage.Report{
		"an org without rows":      f.usage(t, orgB, day),
		"a day without rows":       f.usage(t, orgA, day.AddDate(0, 0, -1)),
		"an org that is not known": f.usage(t, "0193b2c4-0000-7000-8000-0000000000d4", day),
	} {
		assert.Empty(t, report.Rows, name)
		assert.Contains(t, marshal(t, report), `"rows":[]`, name)
	}
	assert.Equal(t, `{"meter":"cpms.active_connectors","date":"2026-12-04","complete":true,"as_of":"2026-12-05T00:10:00Z","rows":[]}`,
		marshal(t, f.usage(t, orgB, day)))
}

func TestUsageOnlyHasTheRowsOfTheOrgAndTheDay(t *testing.T) {
	f := newFixture()
	f.touch(t, orgA, "k7f2.CS", morning, connector(1, 1, "k7f2.CS#1"))
	f.touch(t, orgB, "bbbb.CS", morning, connector(1, 1, "bbbb.CS#1"))
	f.touch(t, orgA, "k7f2.OLD", morning.AddDate(0, 0, -1), connector(1, 1, "k7f2.OLD#1"))
	f.touch(t, orgA, "k7f2.NEW", dayAfter.Add(time.Minute), connector(1, 1, "k7f2.NEW#1"))
	// a station that moved from org A to org B during the day counts for both
	f.touch(t, orgA, "k7f2.MOVED", morning, connector(1, 1, "k7f2.MOVED#1"))
	f.touch(t, orgB, "k7f2.MOVED", evening, connector(1, 1, "k7f2.MOVED#1"))

	assert.Equal(t, []string{"k7f2.CS#1", "k7f2.MOVED#1"}, subjectKeys(f.usage(t, orgA, day)))
	ofB := f.usage(t, orgB, day)
	assert.Equal(t, []string{"bbbb.CS#1", "k7f2.MOVED#1"}, subjectKeys(ofB))
	for _, row := range ofB.Rows {
		assert.Equal(t, orgB, row.OrgId)
	}
	assert.Equal(t, []string{"k7f2.OLD#1"}, subjectKeys(f.usage(t, orgA, day.AddDate(0, 0, -1))))
	assert.Equal(t, []string{"k7f2.NEW#1"}, subjectKeys(f.usage(t, orgA, dayAfter)))

	// the org id in any case
	assert.Equal(t, []string{"k7f2.CS#1", "k7f2.MOVED#1"}, subjectKeys(f.usage(t, "0193B2C4-0000-7000-8000-0000000000A1", day)))
}

// The one connector of an EVSE that is replaced by a connector with another id keeps the
// subject key of the EVSE: the ledger has two rows of that day, and billing one fact.
func TestUsageCountsAReplacedConnectorOnce(t *testing.T) {
	noon := day.Add(12 * time.Hour)

	t.Run("the fact spans both rows and has the ids of the one seen last", func(t *testing.T) {
		f := newFixture()
		f.touch(t, orgA, "k7f2.CS", morning, connector(1, 1, "k7f2.CS#1"), connector(2, 1, "k7f2.CS#2"))
		f.touch(t, orgA, "k7f2.CS", noon, connector(1, 1, "k7f2.CS#1"), connector(2, 1, "k7f2.CS#2"))
		// connector 1 of EVSE 1 is replaced by connector 2
		f.touch(t, orgA, "k7f2.CS", evening, connector(1, 2, "k7f2.CS#1"), connector(2, 1, "k7f2.CS#2"))
		ledger, err := f.engine.ListConnectorPresence(context.Background(), orgA, day)
		require.NoError(t, err)
		require.Len(t, ledger, 3, "two rows of the ledger have the subject key of EVSE 1")

		report := f.usage(t, orgA, day)
		require.Equal(t, []string{"k7f2.CS#1", "k7f2.CS#2"}, subjectKeys(report))
		assert.Equal(t, map[string]any{
			"station": "CS", "station_key": "k7f2.CS", "evse_id": 1, "connector_id": 2,
			"first_seen": "2026-12-04T08:00:00Z", "last_seen": "2026-12-04T20:15:00.123456Z",
		}, report.Rows[0].Attrs)
		assert.Equal(t, int64(1), report.Rows[0].Quantity)
		assert.Equal(t, map[string]any{
			"station": "CS", "station_key": "k7f2.CS", "evse_id": 2, "connector_id": 1,
			"first_seen": "2026-12-04T08:00:00Z", "last_seen": "2026-12-04T20:15:00.123456Z",
		}, report.Rows[1].Attrs)
	})

	t.Run("whichever of the two has the higher id", func(t *testing.T) {
		f := newFixture()
		// connector 2 was there first and is replaced by connector 1
		f.touch(t, orgA, "k7f2.CS", morning, connector(1, 2, "k7f2.CS#1"))
		f.touch(t, orgA, "k7f2.CS", evening, connector(1, 1, "k7f2.CS#1"))

		report := f.usage(t, orgA, day)
		require.Len(t, report.Rows, 1)
		assert.Equal(t, 1, report.Rows[0].Attrs["connector_id"])
		assert.Equal(t, "2026-12-04T08:00:00Z", report.Rows[0].Attrs["first_seen"])
		assert.Equal(t, "2026-12-04T20:15:00.123456Z", report.Rows[0].Attrs["last_seen"])
	})

	t.Run("a row that lies within the other one changes nothing but the count", func(t *testing.T) {
		f := newFixture()
		f.touch(t, orgA, "k7f2.CS", morning, connector(1, 1, "k7f2.CS#1"))
		f.touch(t, orgA, "k7f2.CS", evening, connector(1, 1, "k7f2.CS#1"))
		f.touch(t, orgA, "k7f2.CS", noon, connector(1, 2, "k7f2.CS#1"))

		report := f.usage(t, orgA, day)
		require.Len(t, report.Rows, 1)
		assert.Equal(t, 1, report.Rows[0].Attrs["connector_id"])
		assert.Equal(t, "2026-12-04T08:00:00Z", report.Rows[0].Attrs["first_seen"])
		assert.Equal(t, "2026-12-04T20:15:00.123456Z", report.Rows[0].Attrs["last_seen"])
	})

	t.Run("two that were seen last at the same time: the later one of the ledger", func(t *testing.T) {
		f := newFixture()
		f.touch(t, orgA, "k7f2.CS", noon, connector(1, 3, "k7f2.CS#1"))
		f.touch(t, orgA, "k7f2.CS", noon, connector(1, 2, "k7f2.CS#1"))
		f.touch(t, orgA, "k7f2.CS", morning, connector(1, 2, "k7f2.CS#1"))

		report := f.usage(t, orgA, day)
		require.Len(t, report.Rows, 1)
		assert.Equal(t, 3, report.Rows[0].Attrs["connector_id"])
		assert.Equal(t, "2026-12-04T08:00:00Z", report.Rows[0].Attrs["first_seen"])
		assert.Equal(t, "2026-12-04T12:00:00Z", report.Rows[0].Attrs["last_seen"])
	})

	t.Run("three connectors in a day", func(t *testing.T) {
		f := newFixture()
		f.touch(t, orgA, "k7f2.CS", evening, connector(1, 7, "k7f2.CS#1"))
		f.touch(t, orgA, "k7f2.CS", morning, connector(1, 9, "k7f2.CS#1"))
		f.touch(t, orgA, "k7f2.CS", noon, connector(1, 8, "k7f2.CS#1"))

		report := f.usage(t, orgA, day)
		require.Len(t, report.Rows, 1)
		assert.Equal(t, 7, report.Rows[0].Attrs["connector_id"])
		assert.Equal(t, "2026-12-04T08:00:00Z", report.Rows[0].Attrs["first_seen"])
		assert.Equal(t, "2026-12-04T20:15:00.123456Z", report.Rows[0].Attrs["last_seen"])
	})

	t.Run("an EVSE that got a second connector has two facts", func(t *testing.T) {
		f := newFixture()
		f.touch(t, orgA, "k7f2.CS", morning, connector(1, 1, "k7f2.CS#1"))
		f.touch(t, orgA, "k7f2.CS", evening, connector(1, 1, "k7f2.CS#1.1"), connector(1, 2, "k7f2.CS#1.2"))
		assert.Equal(t, []string{"k7f2.CS#1.1", "k7f2.CS#1.2"}, subjectKeys(f.usage(t, orgA, day)))
	})
}

// The platform pulls a day again and compares the hashes of the payloads: the same rows
// are the same bytes, however and in whichever order they were written.
func TestUsageIsTheSameBytesForTheSameData(t *testing.T) {
	type sighting struct {
		stationKey string
		at         time.Time
		connectors []store.ConnectorRef
	}
	sightings := []sighting{
		{"k7f2.CS10", morning, []store.ConnectorRef{connector(1, 1, "k7f2.CS10#1"), connector(2, 1, "k7f2.CS10#2")}},
		{"k7f2.CS10", evening, []store.ConnectorRef{connector(2, 1, "k7f2.CS10#2"), connector(1, 1, "k7f2.CS10#1")}},
		{"k7f2.CS2", morning, []store.ConnectorRef{connector(1, 1, "k7f2.CS2#1.1"), connector(1, 2, "k7f2.CS2#1.2"), connector(10, 1, "k7f2.CS2#10")}},
		{"k7f2.CS2", day.Add(12 * time.Hour), []store.ConnectorRef{connector(1, 1, "k7f2.CS2#1.1"), connector(1, 2, "k7f2.CS2#1.2"), connector(10, 1, "k7f2.CS2#10")}},
		{"k7f2.Cs2", evening, []store.ConnectorRef{connector(1, 1, "k7f2.Cs2#1")}},
		{"k7f2.CSÄ", morning, []store.ConnectorRef{connector(1, 1, "k7f2.CSÄ#1")}},
		// a connector that was replaced
		{"k7f2.CS3", morning, []store.ConnectorRef{connector(1, 1, "k7f2.CS3#1")}},
		{"k7f2.CS3", evening, []store.ConnectorRef{connector(1, 2, "k7f2.CS3#1")}},
	}
	payload := func(order []int) string {
		f := newFixture()
		for _, i := range order {
			f.touch(t, orgA, sightings[i].stationKey, sightings[i].at, sightings[i].connectors...)
		}
		first := marshal(t, f.usage(t, orgA, day))
		// asked again, at the same time
		assert.Equal(t, first, marshal(t, f.usage(t, orgA, day)))
		return first
	}

	want := payload([]int{0, 1, 2, 3, 4, 5, 6, 7})
	assert.Equal(t, want, payload([]int{7, 6, 5, 4, 3, 2, 1, 0}))
	assert.Equal(t, want, payload([]int{3, 7, 0, 5, 2, 6, 1, 4}))
	// a sighting that is written again changes nothing
	assert.Equal(t, want, payload([]int{0, 1, 2, 3, 4, 5, 6, 7, 0, 3, 6}))

	// the order is the order of the bytes of the subject keys: "CS10" before "CS2", "#1.2"
	// before "#10", a letter that is not ASCII after the digits, upper case before lower
	// case
	var report usage.Report
	require.NoError(t, json.Unmarshal([]byte(want), &report))
	assert.Equal(t, []string{
		"k7f2.CS10#1", "k7f2.CS10#2", "k7f2.CS2#1.1", "k7f2.CS2#1.2", "k7f2.CS2#10", "k7f2.CS3#1", "k7f2.CSÄ#1", "k7f2.Cs2#1",
	}, subjectKeys(&report))

	t.Run("a later time of asking only changes as_of", func(t *testing.T) {
		f := newFixture()
		for _, s := range sightings {
			f.touch(t, orgA, s.stationKey, s.at, s.connectors...)
		}
		f.clock.SetTime(dayAfter.AddDate(0, 0, 3))
		later := f.usage(t, orgA, day)
		assert.Equal(t, report.Rows, roundTrip(t, later).Rows)
		assert.NotEqual(t, want, marshal(t, later))
	})
}

// roundTrip returns the report as a reader of its JSON gets it.
func roundTrip(t *testing.T, report *usage.Report) *usage.Report {
	t.Helper()
	var read usage.Report
	require.NoError(t, json.Unmarshal([]byte(marshal(t, report)), &read))
	return &read
}

// transactor is a storage whose transactions the test sees: a store call is in one when
// its ctx carries the mark.
type transactor struct {
	runs int
	err  error
}

type inTx struct{}

func (tx *transactor) RunInTx(ctx context.Context, fn func(ctx context.Context) error) error {
	tx.runs++
	if tx.err != nil {
		return tx.err
	}
	return fn(context.WithValue(ctx, inTx{}, true))
}

// ledger is a presence ledger that notes how it was read, and can fail.
type ledger struct {
	store.PresenceStore
	clock *clockTest.FakePassiveClock
	// took is how long a read takes, on the clock
	took  time.Duration
	err   error
	reads int
	// inTx says whether the last read was made in a transaction
	inTx bool
}

func (l *ledger) ListConnectorPresence(ctx context.Context, orgId string, day time.Time) ([]*store.ConnectorPresenceDay, error) {
	l.reads++
	l.inTx, _ = ctx.Value(inTx{}).(bool)
	if l.clock != nil {
		l.clock.SetTime(l.clock.Now().Add(l.took))
	}
	if l.err != nil {
		return nil, l.err
	}
	return l.PresenceStore.ListConnectorPresence(ctx, orgId, day)
}

// A store with read replicas reads the ledger where it is written, in a transaction: a
// day that is answered as complete must not miss a row that a replica does not have yet.
func TestUsageReadsTheLedgerInATransaction(t *testing.T) {
	f := newFixture()
	f.touch(t, orgA, "k7f2.CS", morning, connector(1, 1, "k7f2.CS#1"))
	read := &ledger{PresenceStore: f.engine}
	f.service.Presence = read

	t.Run("without a transactor the ledger is read as it is", func(t *testing.T) {
		assert.Equal(t, []string{"k7f2.CS#1"}, subjectKeys(f.usage(t, orgA, day)))
		assert.False(t, read.inTx)
	})

	tx := &transactor{}
	f.service.Tx = tx
	t.Run("with a transactor it is read in one transaction", func(t *testing.T) {
		assert.Equal(t, []string{"k7f2.CS#1"}, subjectKeys(f.usage(t, orgA, day)))
		assert.True(t, read.inTx)
		assert.Equal(t, 1, tx.runs)
	})

	t.Run("a transaction that cannot start is an error", func(t *testing.T) {
		tx.err = errors.New("begin transaction: too many connections")
		defer func() { tx.err = nil }()
		reads := read.reads
		report, err := f.service.Usage(context.Background(), orgA, meter, day)
		require.ErrorIs(t, err, tx.err)
		assert.Nil(t, report)
		assert.Equal(t, reads, read.reads)
	})

	t.Run("nothing is read for a request that is refused", func(t *testing.T) {
		reads, runs := read.reads, tx.runs
		for _, refused := range []struct {
			meter string
			day   time.Time
		}{{"cpms.sessions", day}, {meter, dayAfter.AddDate(0, 0, 1)}, {meter, day.AddDate(-3, 0, 0)}} {
			_, err := f.service.Usage(context.Background(), orgA, refused.meter, refused.day)
			require.Error(t, err)
		}
		assert.Equal(t, reads, read.reads)
		assert.Equal(t, runs, tx.runs)
	})

	t.Run("the transactions of the in-memory store", func(t *testing.T) {
		f.service.Tx = f.engine
		assert.Equal(t, []string{"k7f2.CS#1"}, subjectKeys(f.usage(t, orgA, day)))
	})
}

// The time of the answer is taken before the ledger is read: a day that is complete by it
// was complete before the read, and a row that is written while the ledger is read is
// never taken for part of an earlier state.
func TestUsageTakesTheTimeBeforeItReadsTheLedger(t *testing.T) {
	f := newFixture()
	f.touch(t, orgA, "k7f2.CS", morning, connector(1, 1, "k7f2.CS#1"))
	f.service.Presence = &ledger{PresenceStore: f.engine, clock: f.clock, took: 2 * time.Second}

	// the read starts a second before the lag has passed and ends a second after it
	asked := dayAfter.Add(10*time.Minute - time.Second)
	f.clock.SetTime(asked)
	report := f.usage(t, orgA, day)
	assert.Equal(t, asked, report.AsOf)
	assert.False(t, report.Complete)
	assert.Equal(t, asked.Add(2*time.Second), f.clock.Now(), "the read took its time")
}

func TestUsageWhenTheLedgerCannotBeRead(t *testing.T) {
	f := newFixture()
	read := &ledger{PresenceStore: f.engine}
	f.service.Presence = read

	t.Run("a store without a presence ledger", func(t *testing.T) {
		read.err = store.ErrNotImplemented
		for _, tx := range []store.Transactor{nil, f.engine} {
			f.service.Tx = tx
			report, err := f.service.Usage(context.Background(), orgA, meter, day)
			require.ErrorIs(t, err, store.ErrNotImplemented)
			assert.Nil(t, report)
		}
	})

	t.Run("a store that fails", func(t *testing.T) {
		read.err = errors.New("connection refused")
		report, err := f.service.Usage(context.Background(), orgA, meter, day)
		require.ErrorIs(t, err, read.err)
		assert.Nil(t, report)
		for _, known := range []error{usage.ErrUnknownMeter, usage.ErrFutureDate, usage.ErrExpiredDate, store.ErrNotImplemented} {
			assert.NotErrorIs(t, err, known)
		}
	})

	t.Run("an org id that is not a UUID", func(t *testing.T) {
		read.err = nil
		report, err := f.service.Usage(context.Background(), "acme", meter, day)
		require.Error(t, err)
		assert.Nil(t, report)
	})
}

// A service that is not set up as the ledger works answers nothing: it would call a day
// complete while the ledger can still write a row of it, or answer days that are gone.
func TestUsageOfAServiceThatIsNotSetUpRight(t *testing.T) {
	for name, change := range map[string]func(s *usage.Service){
		"no completeness lag":                          func(s *usage.Service) { s.CompletenessLag = 0 },
		"a lag as long as the latest write of a day":   func(s *usage.Service) { s.CompletenessLag = presence.MaxWriteDelay },
		"a lag shorter than the latest write of a day": func(s *usage.Service) { s.CompletenessLag = time.Minute },
		"a negative lag":                               func(s *usage.Service) { s.CompletenessLag = -time.Hour },
		"no retention":                                 func(s *usage.Service) { s.RetentionDays = 0 },
		"a negative retention":                         func(s *usage.Service) { s.RetentionDays = -1 },
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture()
			f.touch(t, orgA, "k7f2.CS", morning, connector(1, 1, "k7f2.CS#1"))
			read := &ledger{PresenceStore: f.engine}
			f.service.Presence = read
			change(f.service)

			report, err := f.service.Usage(context.Background(), orgA, meter, day)
			require.Error(t, err)
			assert.Nil(t, report)
			assert.Zero(t, read.reads)
			for _, known := range []error{usage.ErrUnknownMeter, usage.ErrFutureDate, usage.ErrExpiredDate, store.ErrNotImplemented} {
				assert.NotErrorIs(t, err, known)
			}
		})
	}

	t.Run("the shortest lag that is long enough", func(t *testing.T) {
		f := newFixture()
		f.service.CompletenessLag = presence.MaxWriteDelay + time.Nanosecond
		f.clock.SetTime(dayAfter.Add(presence.MaxWriteDelay))
		assert.False(t, f.usage(t, orgA, day).Complete)
		f.clock.SetTime(dayAfter.Add(presence.MaxWriteDelay + time.Nanosecond))
		assert.True(t, f.usage(t, orgA, day).Complete)
	})

	t.Run("the real clock when none is given", func(t *testing.T) {
		f := newFixture()
		f.service.Clock = nil
		before := time.Now()
		report := f.usage(t, orgA, before)
		assert.False(t, report.Complete)
		assert.False(t, report.AsOf.Before(before.Truncate(time.Second)))
		assert.False(t, report.AsOf.After(time.Now()))
	})
}

func TestCheckCompletenessLag(t *testing.T) {
	require.NoError(t, usage.CheckCompletenessLag(usage.DefaultCompletenessLag), "the default")
	assert.Equal(t, 10*time.Minute, usage.DefaultCompletenessLag)
	assert.NoError(t, usage.CheckCompletenessLag(presence.MaxWriteDelay+time.Nanosecond))
	assert.NoError(t, usage.CheckCompletenessLag(24*time.Hour))

	for _, lag := range []time.Duration{presence.MaxWriteDelay, presence.MaxSightingAge, time.Minute, 0, -time.Minute} {
		err := usage.CheckCompletenessLag(lag)
		require.Error(t, err, lag)
		assert.ErrorContains(t, err, "must be longer than "+presence.MaxWriteDelay.String(), lag)
		assert.ErrorContains(t, err, lag.String(), lag)
	}
	assert.EqualError(t, usage.CheckCompletenessLag(5*time.Minute),
		"must be longer than 5m10s, the time that a row of a finished day can still be written to the presence ledger: 5m0s")
}

func TestMeters(t *testing.T) {
	assert.Equal(t, []usage.Meter{{Key: "cpms.active_connectors", Unit: "connector-day", Aggregation: "subject_days"}}, usage.Meters())
	assert.Equal(t, "cpms.active_connectors", usage.MeterActiveConnectors)

	// every meter that is listed is answered, and no other
	f := newFixture()
	for _, m := range usage.Meters() {
		assert.True(t, usage.IsMeter(m.Key), m.Key)
		report, err := f.service.Usage(context.Background(), orgA, m.Key, day)
		require.NoError(t, err, m.Key)
		assert.Equal(t, m.Key, report.Meter)
	}
	for _, key := range []string{"", "cpms", "active_connectors", "cpms.active_connectors ", "cpms.sessions"} {
		assert.False(t, usage.IsMeter(key), key)
	}

	// the list is not shared with its callers
	usage.Meters()[0].Key = "changed"
	assert.Equal(t, "cpms.active_connectors", usage.Meters()[0].Key)
}
