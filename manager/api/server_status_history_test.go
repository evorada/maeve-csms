// SPDX-License-Identifier: Apache-2.0

package api_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thoughtworks/maeve-csms/manager/api"
	"github.com/thoughtworks/maeve-csms/manager/ocpi"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/store/inmemory"
	"github.com/thoughtworks/maeve-csms/manager/tenancy"
)

// statusHistoryFixture is a multi mode manager whose status history holds a day of the
// charge station of tenant A, with its two connectors, and one status of the charge
// station of tenant B.
type statusHistoryFixture struct {
	*multiTenant
	router *chi.Mux
	now    time.Time
}

func historyEntry(orgId, stationKey string, connectorId int, at time.Time, status store.ConnectorStatusType) *store.StatusHistoryEntry {
	noError := string(store.ConnectorErrorCodeNoError)
	return &store.StatusHistoryEntry{
		OrgId: orgId, StationKey: stationKey, ConnectorId: connectorId, Kind: store.StatusHistoryKindConnector,
		Status: string(status), ErrorCode: &noError, EffectiveAt: at, RecordedAt: at.Add(time.Second),
	}
}

func connectionEntry(orgId, stationKey string, at time.Time, connected bool) *store.StatusHistoryEntry {
	status := store.ConnectivityDisconnected
	if connected {
		status = store.ConnectivityConnected
	}
	return &store.StatusHistoryEntry{
		OrgId: orgId, StationKey: stationKey, Kind: store.StatusHistoryKindConnectivity,
		Status: status, EffectiveAt: at, RecordedAt: at,
	}
}

func newStatusHistoryFixture(t *testing.T) *statusHistoryFixture {
	t.Helper()
	m := newMultiTenant(t)
	ctx := context.Background()
	now := m.clock.Now()
	ago := func(d time.Duration) time.Time { return now.Add(-d) }

	groundFailure, info, vendorId, vendorErrorCode := "GroundFailure", "earth leakage", "Acme", "E42"
	stationTime := ago(3*time.Hour + 2*time.Second)
	faulted := historyEntry(orgA, stationOfA, 2, ago(3*time.Hour), store.ConnectorStatusFaulted)
	faulted.ErrorCode, faulted.Info, faulted.VendorId, faulted.VendorErrorCode = &groundFailure, &info, &vendorId, &vendorErrorCode
	faulted.StationTimestamp = &stationTime

	for _, entry := range []*store.StatusHistoryEntry{
		// the station connects and reports its connectors
		connectionEntry(orgA, stationOfA, ago(26*time.Hour), true),
		historyEntry(orgA, stationOfA, 0, ago(26*time.Hour-time.Second), store.ConnectorStatusAvailable),
		historyEntry(orgA, stationOfA, 1, ago(26*time.Hour-2*time.Second), store.ConnectorStatusAvailable),
		historyEntry(orgA, stationOfA, 2, ago(26*time.Hour-3*time.Second), store.ConnectorStatusAvailable),
		// a session on connector 1
		historyEntry(orgA, stationOfA, 1, ago(4*time.Hour), store.ConnectorStatusPreparing),
		historyEntry(orgA, stationOfA, 1, ago(4*time.Hour-time.Minute), store.ConnectorStatusCharging),
		historyEntry(orgA, stationOfA, 1, ago(2*time.Hour), store.ConnectorStatusFinishing),
		historyEntry(orgA, stationOfA, 1, ago(2*time.Hour-5*time.Minute), store.ConnectorStatusAvailable),
		// connector 2 breaks
		faulted,
		// the connection drops for half an hour
		connectionEntry(orgA, stationOfA, ago(time.Hour), false),
		connectionEntry(orgA, stationOfA, ago(30*time.Minute), true),
		// what was recorded while the station belonged to another tenant stays with it
		historyEntry(orgB, stationOfA, 1, ago(10*time.Hour), store.ConnectorStatusUnavailable),
		// the charge station of another tenant
		historyEntry(orgB, stationOfB, 1, ago(time.Hour), store.ConnectorStatusCharging),
	} {
		require.NoError(t, m.engine.AppendStatusHistory(ctx, entry))
	}
	// the connectors that the stations have now
	for _, connectorId := range []int{0, 1, 2} {
		require.NoError(t, m.engine.SetConnectorStatus(ctx, stationOfA, connectorId, &store.ConnectorStatus{
			ChargeStationId: stationOfA, ConnectorId: connectorId, Status: store.ConnectorStatusAvailable, ErrorCode: store.ConnectorErrorCodeNoError,
		}))
	}
	require.NoError(t, m.engine.SetConnectorStatus(ctx, stationOfB, 1, &store.ConnectorStatus{
		ChargeStationId: stationOfB, ConnectorId: 1, Status: store.ConnectorStatusCharging, ErrorCode: store.ConnectorErrorCodeNoError,
	}))
	return &statusHistoryFixture{multiTenant: m, router: m.router(t), now: now}
}

func (f *statusHistoryFixture) list(t *testing.T, p *tenancy.Principal, csId, query string) api.StatusHistoryPage {
	t.Helper()
	rr := serve(f.router, as(p, http.MethodGet, "/cs/"+csId+"/status-history"+query, ""))
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	var page api.StatusHistoryPage
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &page))
	require.NotNil(t, page.Items, "items is an array, also when it is empty")
	return page
}

func (f *statusHistoryFixture) availability(t *testing.T, p *tenancy.Principal, csId, query string) []api.AvailabilityReport {
	t.Helper()
	rr := serve(f.router, as(p, http.MethodGet, "/cs/"+csId+"/availability"+query, ""))
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	var reports api.AvailabilityReports
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &reports))
	require.NotNil(t, reports.Reports, "reports is an array, also when it is empty")
	return reports.Reports
}

// changes is the entries as "kind connector status".
func changes(entries []api.StatusHistoryEntry) []string {
	lines := []string{}
	for _, e := range entries {
		lines = append(lines, string(e.Kind)+" "+strconv.Itoa(e.ConnectorId)+" "+e.Status)
	}
	return lines
}

var historyOfA = []string{
	"connectivity 0 Connected",
	"connectivity 0 Disconnected",
	"connector 1 Available",
	"connector 1 Finishing",
	"connector 2 Faulted",
	"connector 1 Charging",
	"connector 1 Preparing",
	"connector 2 Available",
	"connector 1 Available",
	"connector 0 Available",
	"connectivity 0 Connected",
}

func TestListStatusHistory(t *testing.T) {
	f := newStatusHistoryFixture(t)
	hoursAgo := func(hours float64) string { return rfc3339(f.now.Add(-time.Duration(hours * float64(time.Hour)))) }

	t.Run("the last 7 days, the newest first", func(t *testing.T) {
		page := f.list(t, stationReader(), stationOfA, "")
		assert.Equal(t, historyOfA, changes(page.Items))
		assert.Nil(t, page.NextCursor)

		faulted := page.Items[4]
		_, err := strconv.ParseInt(faulted.Id, 10, 64)
		assert.NoError(t, err, "the id is a whole number in a string")
		assert.Equal(t, api.StatusHistoryEntry{
			Id:               faulted.Id,
			Kind:             api.StatusHistoryKindConnector,
			EvseId:           0,
			ConnectorId:      2,
			Status:           "Faulted",
			ErrorCode:        ptr("GroundFailure"),
			Info:             ptr("earth leakage"),
			VendorId:         ptr("Acme"),
			VendorErrorCode:  ptr("E42"),
			StationTimestamp: ptr(f.now.Add(-3*time.Hour - 2*time.Second)),
			EffectiveAt:      f.now.Add(-3 * time.Hour),
			RecordedAt:       f.now.Add(-3*time.Hour + time.Second),
		}, faulted)
	})

	t.Run("what an entry does not have is left out", func(t *testing.T) {
		rr := serve(f.router, as(stationReader(), http.MethodGet, "/cs/"+stationOfA+"/status-history?kind=connectivity&limit=1", ""))
		require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
		var page struct {
			Items      []map[string]any `json:"items"`
			NextCursor *string          `json:"nextCursor"`
		}
		require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &page))
		require.Len(t, page.Items, 1)
		assert.Equal(t, map[string]any{
			"id":          page.Items[0]["id"],
			"kind":        "connectivity",
			"evseId":      float64(0),
			"connectorId": float64(0),
			"status":      "Connected",
			"effectiveAt": "2026-01-02T02:34:05Z",
			"recordedAt":  "2026-01-02T02:34:05Z",
		}, page.Items[0])
		assert.IsType(t, "", page.Items[0]["id"])
		assert.NotNil(t, page.NextCursor)

		// and the cursor of the last page is null, not left out
		rr = serve(f.router, as(stationReader(), http.MethodGet, "/cs/"+stationOfA+"/status-history?connectorId=7", ""))
		assert.JSONEq(t, `{"items":[],"nextCursor":null}`, rr.Body.String())
	})

	for name, tc := range map[string]struct {
		query string
		want  []string
	}{
		"the connections": {"?kind=connectivity",
			[]string{"connectivity 0 Connected", "connectivity 0 Disconnected", "connectivity 0 Connected"}},
		"the statuses of a connector": {"?kind=connector&connectorId=2",
			[]string{"connector 2 Faulted", "connector 2 Available"}},
		"connector 0 with the connections": {"?connectorId=0",
			[]string{"connectivity 0 Connected", "connectivity 0 Disconnected", "connector 0 Available", "connectivity 0 Connected"}},
		"the station as a whole":         {"?kind=connector&connectorId=0", []string{"connector 0 Available"}},
		"EVSE 0 is every entry of 1.6":   {"?evseId=0&connectorId=1&limit=2", []string{"connector 1 Available", "connector 1 Finishing"}},
		"an EVSE that the station lacks": {"?evseId=3", []string{}},
		"a period: from is included, to is not": {"?from=" + hoursAgo(4) + "&to=" + hoursAgo(2),
			[]string{"connector 2 Faulted", "connector 1 Charging", "connector 1 Preparing"}},
		"from alone ends now": {"?from=" + hoursAgo(1), []string{"connectivity 0 Connected", "connectivity 0 Disconnected"}},
		"to alone ends a period of 7 days": {"?to=" + hoursAgo(25),
			[]string{"connector 2 Available", "connector 1 Available", "connector 0 Available", "connectivity 0 Connected"}},
		"from a time that is still to come": {"?from=" + hoursAgo(-1), []string{}},
	} {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tc.want, changes(f.list(t, stationReader(), stationOfA, tc.query).Items))
		})
	}

	t.Run("older than 7 days: with a period", func(t *testing.T) {
		old := historyEntry(orgA, stationOfA, 1, f.now.AddDate(0, 0, -100), store.ConnectorStatusReserved)
		require.NoError(t, f.engine.AppendStatusHistory(context.Background(), old))
		assert.Len(t, f.list(t, stationReader(), stationOfA, "").Items, 11)
		page := f.list(t, stationReader(), stationOfA, "?from="+rfc3339(f.now.AddDate(0, 0, -366))+"&connectorId=1&kind=connector")
		assert.Equal(t, "connector 1 Reserved", changes(page.Items)[5])
	})
}

func TestListStatusHistoryPageByPage(t *testing.T) {
	f := newStatusHistoryFixture(t)

	for _, limit := range []int{1, 3, 10, 11} {
		var got []string
		query := "?limit=" + strconv.Itoa(limit)
		for pages := 0; ; pages++ {
			require.Less(t, pages, 12)
			page := f.list(t, stationReader(), stationOfA, query)
			require.LessOrEqual(t, len(page.Items), limit)
			got = append(got, changes(page.Items)...)
			if page.NextCursor == nil {
				break
			}
			query = "?limit=" + strconv.Itoa(limit) + "&cursor=" + *page.NextCursor
		}
		assert.Equal(t, historyOfA, got, "limit %d", limit)
	}

	// the cursor keeps its place with a filter
	first := f.list(t, stationReader(), stationOfA, "?kind=connector&connectorId=1&limit=3")
	require.NotNil(t, first.NextCursor)
	second := f.list(t, stationReader(), stationOfA, "?kind=connector&connectorId=1&limit=3&cursor="+*first.NextCursor)
	assert.Equal(t, []string{"connector 1 Preparing", "connector 1 Available"}, changes(second.Items))
	assert.Nil(t, second.NextCursor)
}

func TestStatusHistoryOperationsRefuseWhatTheyCannotAnswer(t *testing.T) {
	f := newStatusHistoryFixture(t)
	now := f.now
	const tooLong = "the period from from to to must not be longer than 366 days"

	type refusal struct {
		query string
		// want is the error of the answer; "" for a parameter that the spec refuses
		want string
	}
	both := map[string]refusal{
		"to at from":             {"?from=" + rfc3339(now) + "&to=" + rfc3339(now), "to must be after from"},
		"to before from":         {"?from=" + rfc3339(now) + "&to=" + rfc3339(now.Add(-time.Hour)), "to must be after from"},
		"more than 366 days":     {"?from=" + rfc3339(now.Add(-366*24*time.Hour-time.Second)) + "&to=" + rfc3339(now), tooLong},
		"from long ago alone":    {"?from=" + rfc3339(now.Add(-367*24*time.Hour)), tooLong},
		"from that is no time":   {"?from=yesterday", ""},
		"to that is no time":     {"?to=2026-01-02", ""},
		"a negative connector":   {"?connectorId=-1", ""},
		"a connector too large":  {"?connectorId=2147483648", ""},
		"a connector, no number": {"?connectorId=left", ""},
		"a negative EVSE":        {"?evseId=-1", ""},
	}
	historyOnly := map[string]refusal{
		"not a cursor":               {"?cursor=nonsense", "cursor is not the nextCursor of a page"},
		"the cursor of another list": {"?cursor=" + store.EncodeCdrCursor(now, orgA), "cursor is not the nextCursor of a page"},
		"limit 0":                    {"?limit=0", ""},
		"limit 1001":                 {"?limit=1001", ""},
		"limit that is no number":    {"?limit=many", ""},
		"an unknown kind":            {"?kind=firmware", ""},
	}
	check := func(t *testing.T, path string, tc refusal) {
		t.Helper()
		rr := serve(f.router, as(stationReader(), http.MethodGet, "/cs/"+stationOfA+path+tc.query, ""))
		require.Equal(t, http.StatusBadRequest, rr.Code, rr.Body.String())
		if tc.want != "" {
			assert.JSONEq(t, `{"status":"Bad Request","error":"`+tc.want+`"}`, rr.Body.String())
		}
	}
	for name, tc := range both {
		t.Run("history: "+name, func(t *testing.T) { check(t, "/status-history", tc) })
		t.Run("availability: "+name, func(t *testing.T) { check(t, "/availability", tc) })
	}
	for name, tc := range historyOnly {
		t.Run("history: "+name, func(t *testing.T) { check(t, "/status-history", tc) })
	}

	t.Run("the limits themselves are accepted", func(t *testing.T) {
		year := "?from=" + rfc3339(now.Add(-366*24*time.Hour)) + "&to=" + rfc3339(now)
		for _, path := range []string{
			"/status-history?limit=1", "/status-history?limit=1000", "/status-history" + year,
			"/status-history?connectorId=2147483647&evseId=2147483647",
			"/availability" + year, "/availability?connectorId=2147483647&evseId=2147483647",
		} {
			rr := serve(f.router, as(stationReader(), http.MethodGet, "/cs/"+stationOfA+path, ""))
			assert.Equal(t, http.StatusOK, rr.Code, "%s: %s", path, rr.Body.String())
		}
	})
}

func TestGetChargeStationAvailability(t *testing.T) {
	f := newStatusHistoryFixture(t)
	lastDay := "from=" + rfc3339(f.now.Add(-24*time.Hour)) + "&to=" + rfc3339(f.now)
	const hour = int64(3600)

	t.Run("of a connector", func(t *testing.T) {
		reports := f.availability(t, stationReader(), stationOfA, "?connectorId=1&"+lastDay)
		require.Len(t, reports, 1)
		assert.Equal(t, api.AvailabilityReport{
			EvseId:         0,
			ConnectorId:    1,
			From:           f.now.Add(-24 * time.Hour),
			To:             f.now,
			TotalSeconds:   24 * hour,
			UnknownSeconds: 0,
			OfflineSeconds: 1800,
			StatusSeconds: map[string]int64{
				"Available": 21*hour + 25*60, "Preparing": 60, "Charging": 2*hour - 60, "Finishing": 300,
			},
			AvailableSeconds: 23*hour + 30*60,
			OccupiedSeconds:  2*hour + 5*60,
			AvailabilityPct:  ptr(97.92),
			OccupancyPct:     ptr(8.87),
		}, reports[0])
	})

	t.Run("as JSON", func(t *testing.T) {
		rr := serve(f.router, as(stationReader(), http.MethodGet, "/cs/"+stationOfA+"/availability?connectorId=2&"+lastDay, ""))
		require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
		assert.JSONEq(t, `{"reports":[{
			"evseId": 0, "connectorId": 2,
			"from": "2026-01-01T03:04:05Z", "to": "2026-01-02T03:04:05Z",
			"totalSeconds": 86400, "unknownSeconds": 0, "offlineSeconds": 1800,
			"statusSeconds": {"Available": 75600, "Faulted": 9000},
			"availableSeconds": 75600, "occupiedSeconds": 0,
			"availabilityPct": 87.5, "occupancyPct": 0
		}]}`, rr.Body.String())
	})

	t.Run("of every connector that has a status, without the station as a whole", func(t *testing.T) {
		reports := f.availability(t, stationReader(), stationOfA, "?"+lastDay)
		require.Len(t, reports, 2)
		assert.Equal(t, 1, reports[0].ConnectorId)
		assert.Equal(t, ptr(97.92), reports[0].AvailabilityPct)
		assert.Equal(t, 2, reports[1].ConnectorId)
		assert.Equal(t, ptr(87.5), reports[1].AvailabilityPct)

		// EVSE 0 is where the connectors of an OCPP 1.6 station are
		assert.Len(t, f.availability(t, stationReader(), stationOfA, "?evseId=0&"+lastDay), 2)
		assert.Empty(t, f.availability(t, stationReader(), stationOfA, "?evseId=1&"+lastDay))
	})

	t.Run("the last 30 days without a period", func(t *testing.T) {
		reports := f.availability(t, stationReader(), stationOfA, "?connectorId=1")
		require.Len(t, reports, 1)
		assert.Equal(t, f.now.AddDate(0, 0, -30), reports[0].From)
		assert.Equal(t, f.now, reports[0].To)
		assert.Equal(t, 30*24*hour, reports[0].TotalSeconds)
		// the history of the connector starts 26 hours ago, less 2 seconds
		assert.Equal(t, 30*24*hour-26*hour+2, reports[0].UnknownSeconds)
		assert.Equal(t, ptr(98.08), reports[0].AvailabilityPct)
		assert.Equal(t, ptr(8.17), reports[0].OccupancyPct)
	})

	t.Run("the station as a whole", func(t *testing.T) {
		reports := f.availability(t, stationReader(), stationOfA, "?connectorId=0&"+lastDay)
		require.Len(t, reports, 1)
		assert.Equal(t, map[string]int64{"Available": 23*hour + 30*60}, reports[0].StatusSeconds)
		assert.Equal(t, int64(1800), reports[0].OfflineSeconds)
	})

	t.Run("a connector that never reported", func(t *testing.T) {
		reports := f.availability(t, stationReader(), stationOfA, "?connectorId=9&"+lastDay)
		require.Len(t, reports, 1)
		assert.Equal(t, 9, reports[0].ConnectorId)
		assert.Equal(t, 24*hour-1800, reports[0].UnknownSeconds)
		assert.Equal(t, int64(1800), reports[0].OfflineSeconds)
		assert.Empty(t, reports[0].StatusSeconds)
		assert.Equal(t, ptr(0.0), reports[0].AvailabilityPct)
		assert.Nil(t, reports[0].OccupancyPct)

		rr := serve(f.router, as(stationReader(), http.MethodGet, "/cs/"+stationOfA+"/availability?evseId=4&connectorId=9&"+lastDay, ""))
		require.Equal(t, http.StatusOK, rr.Code)
		assert.Contains(t, rr.Body.String(), `"statusSeconds":{}`)
		assert.Contains(t, rr.Body.String(), `"occupancyPct":null`)
		assert.Contains(t, rr.Body.String(), `"evseId":4`)
	})

	t.Run("a period that reaches beyond now ends now", func(t *testing.T) {
		reports := f.availability(t, stationReader(), stationOfA, "?connectorId=1&from="+rfc3339(f.now.Add(-24*time.Hour))+"&to="+rfc3339(f.now.AddDate(0, 0, 7)))
		require.Len(t, reports, 1)
		assert.Equal(t, f.now, reports[0].To)
		assert.Equal(t, 24*hour, reports[0].TotalSeconds)

		// and one that is still to come is empty
		reports = f.availability(t, stationReader(), stationOfA, "?connectorId=1&from="+rfc3339(f.now.Add(time.Hour)))
		require.Len(t, reports, 1)
		assert.Zero(t, reports[0].TotalSeconds)
		assert.Nil(t, reports[0].AvailabilityPct)
	})

	t.Run("a period in parts of a second is cut to whole seconds", func(t *testing.T) {
		reports := f.availability(t, stationReader(), stationOfA,
			"?connectorId=1&from="+rfc3339(f.now.Add(-10*time.Second+300*time.Millisecond))+"&to="+rfc3339(f.now.Add(-200*time.Millisecond)))
		require.Len(t, reports, 1)
		assert.Equal(t, f.now.Add(-10*time.Second), reports[0].From)
		assert.Equal(t, f.now.Add(-time.Second), reports[0].To)
		assert.Equal(t, int64(9), reports[0].TotalSeconds)
	})

	t.Run("a station without connectors", func(t *testing.T) {
		require.NoError(t, f.engine.SetChargeStationAuth(context.Background(), "aaaa.EMPTY",
			&store.ChargeStationAuth{SecurityProfile: store.TLSWithBasicAuth, OrgId: orgA}))
		assert.Empty(t, f.availability(t, stationReader(), "aaaa.EMPTY", ""))
	})
}

func TestStatusHistoryIsScopedToTheOrgOfTheChargeStation(t *testing.T) {
	f := newStatusHistoryFixture(t)
	paths := func(csId string) []string {
		return []string{"/cs/" + csId + "/status-history", "/cs/" + csId + "/availability", "/cs/" + csId + "/availability?connectorId=1"}
	}

	t.Run("the charge station of another tenant is not found", func(t *testing.T) {
		for _, path := range paths(stationOfA) {
			rr := serve(f.router, as(callerOf(orgB, tenancy.OrgScopeSelf), http.MethodGet, path, ""))
			assert.Equal(t, http.StatusNotFound, rr.Code, "%s: %s", path, rr.Body.String())
			assert.JSONEq(t, notFoundBody, rr.Body.String(), path)
		}
		for _, path := range paths(stationOfB) {
			rr := serve(f.router, as(stationReader(), http.MethodGet, path, ""))
			assert.Equal(t, http.StatusNotFound, rr.Code, "%s: %s", path, rr.Body.String())
			assert.JSONEq(t, notFoundBody, rr.Body.String(), path)
		}
	})

	t.Run("nor is a charge station that is not registered", func(t *testing.T) {
		// its connections are recorded under the tenant of its station key all the same
		require.NoError(t, f.engine.AppendStatusHistory(context.Background(), connectionEntry(orgA, "aaaa.NEW", f.now.Add(-time.Minute), true)))
		for _, path := range append(paths("aaaa.NEW"), paths("zzzz.CP404")...) {
			rr := serve(f.router, as(stationReader(), http.MethodGet, path, ""))
			assert.Equal(t, http.StatusNotFound, rr.Code, "%s: %s", path, rr.Body.String())
			assert.JSONEq(t, notFoundBody, rr.Body.String(), path)
		}

		// until it is registered
		require.NoError(t, f.engine.SetChargeStationAuth(context.Background(), "aaaa.NEW",
			&store.ChargeStationAuth{SecurityProfile: store.TLSWithBasicAuth, OrgId: orgA}))
		assert.Equal(t, []string{"connectivity 0 Connected"}, changes(f.list(t, stationReader(), "aaaa.NEW", "").Items))
	})

	t.Run("each tenant reads the history of its own station", func(t *testing.T) {
		ofB := callerOf(orgB, tenancy.OrgScopeSelf)
		assert.Equal(t, []string{"connector 1 Charging"}, changes(f.list(t, ofB, stationOfB, "").Items))
		reports := f.availability(t, ofB, stationOfB, "")
		require.Len(t, reports, 1)
		assert.Equal(t, map[string]int64{"Charging": 3600}, reports[0].StatusSeconds)
	})

	t.Run("what was recorded while another tenant owned the station is not shown", func(t *testing.T) {
		// tenant B owned the station of A ten hours ago: its entry is neither in the
		// history that A reads nor in the availability that A is given
		page := f.list(t, stationReader(), stationOfA, "?kind=connector&connectorId=1")
		assert.NotContains(t, changes(page.Items), "connector 1 Unavailable")
		reports := f.availability(t, stationReader(), stationOfA, "?connectorId=1&from="+rfc3339(f.now.Add(-24*time.Hour)))
		assert.NotContains(t, reports[0].StatusSeconds, "Unavailable")
	})

	t.Run("a caller above the tenants reads both", func(t *testing.T) {
		partner := callerOf(orgPartner, tenancy.OrgScopeSubtree)
		assert.Len(t, f.list(t, partner, stationOfA, "").Items, 11)
		assert.Len(t, f.list(t, partner, stationOfB, "").Items, 1)
		assert.Len(t, f.availability(t, partner, stationOfA, ""), 2)
	})

	t.Run("without the permission to read charge stations", func(t *testing.T) {
		p := &tenancy.Principal{Subject: "user:finance", OrgId: orgA, OrgScope: tenancy.OrgScopeSelf, Perms: []string{tenancy.PermSessionRead}}
		for _, path := range paths(stationOfA) {
			rr := serve(f.router, as(p, http.MethodGet, path, ""))
			assert.Equal(t, http.StatusForbidden, rr.Code, "%s: %s", path, rr.Body.String())
		}
	})

	t.Run("without a caller", func(t *testing.T) {
		for _, path := range paths(stationOfA) {
			rr := serve(f.router, as(nil, http.MethodGet, path, ""))
			assert.Equal(t, http.StatusUnauthorized, rr.Code, "%s: %s", path, rr.Body.String())
		}
	})
}

func TestStatusHistoryOfASuspendedTenant(t *testing.T) {
	// reading never depends on the status of a tenant
	f := newStatusHistoryFixture(t)
	f.setTenantStatus(t, orgA, store.TenantStatusSuspended)

	assert.Len(t, f.list(t, stationReader(), stationOfA, "").Items, 11)
	assert.Len(t, f.availability(t, stationReader(), stationOfA, ""), 2)
}

// notKeepingAStatusHistory is a store that keeps no status history, like the Firestore
// store.
type notKeepingAStatusHistory struct {
	*inmemory.Store
}

func (notKeepingAStatusHistory) ListStatusHistory(context.Context, store.StatusHistoryQuery) (*store.StatusHistoryPage, error) {
	return nil, store.ErrNotImplemented
}

func (notKeepingAStatusHistory) LastStatusBefore(context.Context, string, string, store.StatusHistoryKind, int, int, time.Time) (*store.StatusHistoryEntry, error) {
	return nil, store.ErrNotImplemented
}

func (notKeepingAStatusHistory) ListStatusHistoryRange(context.Context, string, string, store.StatusHistoryKind, int, int, time.Time, time.Time) ([]*store.StatusHistoryEntry, error) {
	return nil, store.ErrNotImplemented
}

func TestStatusHistoryOperationsOnAStoreThatKeepsNoStatusHistory(t *testing.T) {
	m := newMultiTenant(t)
	engine := notKeepingAStatusHistory{m.engine}
	r := newRouter(t, engine, m.clock, ocpi.NewOCPI(engine, nil, "GB", "TWK", testOrgId), m.scoper, func(r *http.Request) *tenancy.Principal {
		p, _ := tenancy.FromContext(r.Context())
		return p
	})
	const notImplementedBody = `{"status":"Not Implemented","error":"the storage engine of the manager does not keep a status history"}`

	for _, path := range []string{
		"/cs/" + stationOfA + "/status-history",
		"/cs/" + stationOfA + "/status-history?kind=connectivity&limit=1",
		"/cs/" + stationOfA + "/status-history?from=2030-01-01T00:00:00Z",
		// a station that has no connector yet is answered the same
		"/cs/" + stationOfA + "/availability",
		"/cs/" + stationOfA + "/availability?connectorId=1",
		"/cs/" + stationOfA + "/availability?from=2030-01-01T00:00:00Z",
	} {
		rr := serve(r, as(stationReader(), http.MethodGet, path, ""))
		require.Equal(t, http.StatusNotImplemented, rr.Code, "%s: %s", path, rr.Body.String())
		assert.JSONEq(t, notImplementedBody, rr.Body.String(), path)
	}

	// what the request itself gets wrong is still said, and the charge station of another
	// tenant is still not found
	rr := serve(r, as(stationReader(), http.MethodGet, "/cs/"+stationOfA+"/status-history?cursor=nonsense", ""))
	assert.Equal(t, http.StatusBadRequest, rr.Code)
	rr = serve(r, as(stationReader(), http.MethodGet, "/cs/"+stationOfB+"/availability", ""))
	assert.Equal(t, http.StatusNotFound, rr.Code)
}

func TestStatusHistoryInSingleMode(t *testing.T) {
	_, r, engine, c := setupServer(t)
	registerStation(t, engine, "CP001")
	ctx := context.Background()
	now := c.Now()
	for _, entry := range []*store.StatusHistoryEntry{
		historyEntry(testOrgId, "CP001", 1, now.Add(-2*time.Hour), store.ConnectorStatusAvailable),
		historyEntry(testOrgId, "CP001", 1, now.Add(-time.Hour), store.ConnectorStatusCharging),
	} {
		require.NoError(t, engine.AppendStatusHistory(ctx, entry))
	}
	require.NoError(t, engine.SetConnectorStatus(ctx, "CP001", 1, &store.ConnectorStatus{
		ChargeStationId: "CP001", ConnectorId: 1, Status: store.ConnectorStatusCharging, ErrorCode: store.ConnectorErrorCodeNoError,
	}))

	var page api.StatusHistoryPage
	getJson(t, r, "/cs/CP001/status-history", &page)
	assert.Equal(t, []string{"connector 1 Charging", "connector 1 Available"}, changes(page.Items))

	var reports api.AvailabilityReports
	getJson(t, r, "/cs/CP001/availability?from="+rfc3339(now.Add(-2*time.Hour)), &reports)
	require.Len(t, reports.Reports, 1)
	assert.Equal(t, map[string]int64{"Available": 3600, "Charging": 3600}, reports.Reports[0].StatusSeconds)
	assert.Equal(t, ptr(50.0), reports.Reports[0].OccupancyPct)

	for _, path := range []string{"/cs/CP404/status-history", "/cs/CP404/availability"} {
		rr := serve(r, httptest.NewRequest(http.MethodGet, path, nil))
		assert.Equal(t, http.StatusNotFound, rr.Code, path)
	}
}
