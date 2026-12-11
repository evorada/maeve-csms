// SPDX-License-Identifier: Apache-2.0

package controlplane_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/thoughtworks/maeve-csms/manager/controlplane"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/tenancy"
	"github.com/thoughtworks/maeve-csms/manager/usage"
	clocktesting "k8s.io/utils/clock/testing"
)

const usageMeter = "cpms.active_connectors"

var (
	// usageDay is the UTC day that the tests of the usage ask for, and usageTime when
	// they ask: ten minutes after the end of that day, when the day is complete.
	usageDay  = time.Date(2026, 12, 4, 0, 0, 0, 0, time.UTC)
	usageTime = usageDay.AddDate(0, 0, 1).Add(10 * time.Minute)
)

// usageFixture is a control plane that answers the usage of the tenants of addTenants
// at usageTime, from a presence ledger with these rows of usageDay:
//   - orgA: the station aaaa.CP001 with EVSE 1 (one connector) and EVSE 2 (two
//     connectors), seen at 08:00 and at 20:15:00.123456
//   - orgB: the station bbbb.CP001 with one connector, seen at 08:00
type usageFixture struct {
	*fixture
	clock *clocktesting.FakePassiveClock
}

func newUsageFixture(t *testing.T) *usageFixture {
	t.Helper()
	ctx := context.Background()
	f := &usageFixture{fixture: newFixture(t), clock: clocktesting.NewFakePassiveClock(usageTime)}
	f.addTenants(t)
	f.server.Usage = &usage.Service{
		Presence:        f.engine,
		Tx:              f.engine,
		Clock:           f.clock,
		CompletenessLag: 10 * time.Minute,
		RetentionDays:   400,
	}

	ofA := []store.ConnectorRef{
		{EvseId: 1, ConnectorId: 1, SubjectKey: "aaaa.CP001#1"},
		{EvseId: 2, ConnectorId: 1, SubjectKey: "aaaa.CP001#2.1"},
		{EvseId: 2, ConnectorId: 2, SubjectKey: "aaaa.CP001#2.2"},
	}
	morning := usageDay.Add(8 * time.Hour)
	evening := usageDay.Add(20*time.Hour + 15*time.Minute + 123456*time.Microsecond)
	require.NoError(t, f.engine.TouchConnectorPresence(ctx, orgA, "aaaa.CP001", ofA, morning))
	require.NoError(t, f.engine.TouchConnectorPresence(ctx, orgA, "aaaa.CP001", ofA, evening))
	require.NoError(t, f.engine.TouchConnectorPresence(ctx, orgB, "bbbb.CP001", []store.ConnectorRef{{EvseId: 1, ConnectorId: 1, SubjectKey: "bbbb.CP001#1"}}, morning))
	return f
}

func usageQuery(meter, date string) url.Values {
	return url.Values{"meter": {meter}, "date": {date}}
}

func (f *fixture) getUsage(token, orgId string, query url.Values) *httptest.ResponseRecorder {
	target := "/tenants/" + orgId + "/usage"
	if len(query) > 0 {
		target += "?" + query.Encode()
	}
	return f.do(http.MethodGet, target, token, "")
}

type usageRow struct {
	OrgId      string         `json:"org_id"`
	SubjectKey string         `json:"subject_key"`
	Quantity   int64          `json:"quantity"`
	Attrs      map[string]any `json:"attrs"`
}

type usageAnswer struct {
	Meter    string     `json:"meter"`
	Date     string     `json:"date"`
	Complete bool       `json:"complete"`
	AsOf     time.Time  `json:"as_of"`
	Rows     []usageRow `json:"rows"`
}

// usage asks for the active connectors of the org on the date as the provisioner, checks
// that it is answered with 200, and returns the answer.
func (f *fixture) usage(t *testing.T, orgId, date string) usageAnswer {
	t.Helper()
	rr := f.getUsage(f.provisioner(), orgId, usageQuery(usageMeter, date))
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	assert.Equal(t, "application/json", rr.Header().Get("Content-Type"))
	var answer usageAnswer
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &answer))
	require.NotNil(t, answer.Rows, "a list, not null: %s", rr.Body.String())
	return answer
}

func usageSubjects(answer usageAnswer) []string {
	keys := make([]string, len(answer.Rows))
	for i, row := range answer.Rows {
		keys[i] = row.SubjectKey
	}
	return keys
}

func TestUsageOfATenant(t *testing.T) {
	f := newUsageFixture(t)

	rr := f.getUsage(f.provisioner(), orgA, usageQuery(usageMeter, "2026-12-04"))
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	assert.Equal(t, "application/json", rr.Header().Get("Content-Type"))
	// the facts as billing reads them: the meter, the day, whether the day is final, when
	// the facts were read, and one row for each connector
	assert.JSONEq(t, `{
		"meter": "cpms.active_connectors",
		"date": "2026-12-04",
		"complete": true,
		"as_of": "2026-12-05T00:10:00Z",
		"rows": [
			{"org_id": "`+orgA+`", "subject_key": "aaaa.CP001#1", "quantity": 1,
			 "attrs": {"station": "CP001", "station_key": "aaaa.CP001", "evse_id": 1, "connector_id": 1,
			           "first_seen": "2026-12-04T08:00:00Z", "last_seen": "2026-12-04T20:15:00.123456Z"}},
			{"org_id": "`+orgA+`", "subject_key": "aaaa.CP001#2.1", "quantity": 1,
			 "attrs": {"station": "CP001", "station_key": "aaaa.CP001", "evse_id": 2, "connector_id": 1,
			           "first_seen": "2026-12-04T08:00:00Z", "last_seen": "2026-12-04T20:15:00.123456Z"}},
			{"org_id": "`+orgA+`", "subject_key": "aaaa.CP001#2.2", "quantity": 1,
			 "attrs": {"station": "CP001", "station_key": "aaaa.CP001", "evse_id": 2, "connector_id": 2,
			           "first_seen": "2026-12-04T08:00:00Z", "last_seen": "2026-12-04T20:15:00.123456Z"}}
		]
	}`, rr.Body.String())

	// asked again, the same facts at the same time are the same bytes
	again := f.getUsage(f.provisioner(), orgA, usageQuery(usageMeter, "2026-12-04"))
	require.Equal(t, http.StatusOK, again.Code)
	assert.Equal(t, rr.Body.String(), again.Body.String())
	assert.Equal(t, `{"meter":"cpms.active_connectors","date":"2026-12-04","complete":true,"as_of":"2026-12-05T00:10:00Z","rows":[`+
		`{"org_id":"`+orgA+`","subject_key":"aaaa.CP001#1","quantity":1,"attrs":{"connector_id":1,"evse_id":1,"first_seen":"2026-12-04T08:00:00Z","last_seen":"2026-12-04T20:15:00.123456Z","station":"CP001","station_key":"aaaa.CP001"}},`+
		`{"org_id":"`+orgA+`","subject_key":"aaaa.CP001#2.1","quantity":1,"attrs":{"connector_id":1,"evse_id":2,"first_seen":"2026-12-04T08:00:00Z","last_seen":"2026-12-04T20:15:00.123456Z","station":"CP001","station_key":"aaaa.CP001"}},`+
		`{"org_id":"`+orgA+`","subject_key":"aaaa.CP001#2.2","quantity":1,"attrs":{"connector_id":2,"evse_id":2,"first_seen":"2026-12-04T08:00:00Z","last_seen":"2026-12-04T20:15:00.123456Z","station":"CP001","station_key":"aaaa.CP001"}}`+
		`]}`, rr.Body.String())

	t.Run("each tenant has its own facts, not those of the tenants below it", func(t *testing.T) {
		assert.Equal(t, []string{"bbbb.CP001#1"}, usageSubjects(f.usage(t, orgB, "2026-12-04")))
		top := f.usage(t, orgTop, "2026-12-04")
		assert.Empty(t, top.Rows)
		assert.True(t, top.Complete)
	})

	t.Run("a day without facts is an empty list", func(t *testing.T) {
		rr := f.getUsage(f.provisioner(), orgA, usageQuery(usageMeter, "2026-12-03"))
		require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
		assert.Equal(t, `{"meter":"cpms.active_connectors","date":"2026-12-03","complete":true,"as_of":"2026-12-05T00:10:00Z","rows":[]}`, rr.Body.String())
	})

	t.Run("the org id in any case", func(t *testing.T) {
		answer := f.usage(t, "0193B2C4-0000-7000-8000-0000000000A1", "2026-12-04")
		require.Len(t, answer.Rows, 3)
		assert.Equal(t, orgA, answer.Rows[0].OrgId)
	})
}

func TestUsageIsCompleteWhenTheDayCanNoLongerChange(t *testing.T) {
	f := newUsageFixture(t)
	for _, tc := range []struct {
		name     string
		now      time.Time
		date     string
		complete bool
	}{
		{"today", usageDay.Add(21 * time.Hour), "2026-12-04", false},
		{"five minutes after the day", usageDay.AddDate(0, 0, 1).Add(5 * time.Minute), "2026-12-04", false},
		{"just before the lag has passed", usageTime.Add(-time.Millisecond), "2026-12-04", false},
		{"when the lag has passed", usageTime, "2026-12-04", true},
		{"the new day at that time", usageTime, "2026-12-05", false},
		{"a pull of the day a week later", usageTime.AddDate(0, 0, 7), "2026-12-04", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f.clock.SetTime(tc.now)
			answer := f.usage(t, orgA, tc.date)
			assert.Equal(t, tc.complete, answer.Complete)
			assert.Equal(t, tc.date, answer.Date)
			assert.True(t, answer.AsOf.Equal(tc.now))
		})
	}

	// a day that is pulled again has what the ledger has by then
	f.clock.SetTime(usageDay.Add(21 * time.Hour))
	before := f.usage(t, orgA, "2026-12-04")
	require.NoError(t, f.engine.TouchConnectorPresence(context.Background(), orgA, "aaaa.CP002",
		[]store.ConnectorRef{{EvseId: 1, ConnectorId: 1, SubjectKey: "aaaa.CP002#1"}}, usageDay.Add(22*time.Hour)))
	f.clock.SetTime(usageTime)
	after := f.usage(t, orgA, "2026-12-04")
	assert.Len(t, before.Rows, 3)
	assert.Equal(t, []string{"aaaa.CP001#1", "aaaa.CP001#2.1", "aaaa.CP001#2.2", "aaaa.CP002#1"}, usageSubjects(after))
}

func TestUsageRefusesWhatItCannotAnswer(t *testing.T) {
	f := newUsageFixture(t)
	problem := func(status, code, field, message string) string {
		return `{"status":"` + status + `","error":"` + code + `","field":"` + field + `","message":"` + message + `"}`
	}
	invalid := func(field, message string) string {
		return problem("Bad Request", "invalid_field", field, message)
	}
	unknownMeter := problem("Bad Request", "unknown_meter", "meter", "must be a meter of the manifest")
	futureDate := problem("Bad Request", "future_date", "date", "must not be after today (UTC)")
	expiredDate := problem("Gone", "expired_date", "date", "is before the days that the manager keeps")
	notADay := invalid("date", "must be a day, YYYY-MM-DD")
	const unknownOrg = "0193b2c4-0000-7000-8000-0000000000d4"

	// the clock says 2026-12-05 00:10 UTC, and the ledger keeps 400 days besides today
	for name, test := range map[string]struct {
		orgId  string
		query  url.Values
		status int
		body   string
	}{
		"no meter":                          {orgA, url.Values{"date": {"2026-12-04"}}, http.StatusBadRequest, invalid("meter", "cannot be read")},
		"an empty meter":                    {orgA, usageQuery("", "2026-12-04"), http.StatusBadRequest, invalid("meter", "cannot be read")},
		"a meter that is not known":         {orgA, usageQuery("cpms.sessions", "2026-12-04"), http.StatusBadRequest, unknownMeter},
		"the meter without the product":     {orgA, usageQuery("active_connectors", "2026-12-04"), http.StatusBadRequest, unknownMeter},
		"the meter in upper case":           {orgA, usageQuery("CPMS.ACTIVE_CONNECTORS", "2026-12-04"), http.StatusBadRequest, unknownMeter},
		"an unknown meter, first":           {unknownOrg, usageQuery("cpms.sessions", "2027-01-01"), http.StatusBadRequest, unknownMeter},
		"no date":                           {orgA, url.Values{"meter": {usageMeter}}, http.StatusBadRequest, invalid("date", "cannot be read")},
		"an empty date":                     {orgA, usageQuery(usageMeter, ""), http.StatusBadRequest, invalid("date", "cannot be read")},
		"a date that is a time":             {orgA, usageQuery(usageMeter, "2026-12-04T00:00:00Z"), http.StatusBadRequest, notADay},
		"a date without zeros":              {orgA, usageQuery(usageMeter, "2026-12-4"), http.StatusBadRequest, notADay},
		"a date in another order":           {orgA, usageQuery(usageMeter, "04-12-2026"), http.StatusBadRequest, notADay},
		"a day that no month has":           {orgA, usageQuery(usageMeter, "2026-02-30"), http.StatusBadRequest, notADay},
		"a word":                            {orgA, usageQuery(usageMeter, "yesterday"), http.StatusBadRequest, notADay},
		"a date with a space":               {orgA, usageQuery(usageMeter, "2026-12-04 "), http.StatusBadRequest, notADay},
		"a date that is not a day, first":   {unknownOrg, usageQuery(usageMeter, "today"), http.StatusBadRequest, notADay},
		"tomorrow":                          {orgA, usageQuery(usageMeter, "2026-12-06"), http.StatusBadRequest, futureDate},
		"a day far ahead":                   {orgA, usageQuery(usageMeter, "2031-01-01"), http.StatusBadRequest, futureDate},
		"the day before the oldest one":     {orgA, usageQuery(usageMeter, "2025-10-30"), http.StatusGone, expiredDate},
		"a day long ago":                    {orgA, usageQuery(usageMeter, "2000-01-01"), http.StatusGone, expiredDate},
		"the first day of all":              {orgA, usageQuery(usageMeter, "0001-01-01"), http.StatusGone, expiredDate},
		"an org id that is not a UUID":      {"acme", usageQuery(usageMeter, "2026-12-04"), http.StatusBadRequest, invalid("org_id", "must be a UUID")},
		"an org id without hyphens":         {"0193b2c400007000800000000000000a1", usageQuery(usageMeter, "2026-12-04"), http.StatusBadRequest, invalid("org_id", "must be a UUID")},
		"an org id that is not valid first": {"acme", usageQuery("cpms.sessions", "soon"), http.StatusBadRequest, invalid("org_id", "must be a UUID")},
	} {
		rr := f.getUsage(f.provisioner(), test.orgId, test.query)
		assert.Equal(t, test.status, rr.Code, name)
		assert.JSONEq(t, test.body, rr.Body.String(), name)
		assert.Equal(t, "application/json", rr.Header().Get("Content-Type"), name)
	}

	// today and the oldest day that is kept are answered
	assert.Equal(t, "2026-12-05", f.usage(t, orgA, "2026-12-05").Date)
	assert.Equal(t, "2025-10-31", f.usage(t, orgA, "2025-10-31").Date)

	t.Run("a tenant that does not exist", func(t *testing.T) {
		notFound := `{"status":"Not Found","error":"tenant_not_found"}`
		for name, query := range map[string]url.Values{
			"a day that it could have": usageQuery(usageMeter, "2026-12-04"),
			"tomorrow":                 usageQuery(usageMeter, "2026-12-06"),
			"a day long ago":           usageQuery(usageMeter, "2000-01-01"),
		} {
			rr := f.getUsage(f.provisioner(), unknownOrg, query)
			assert.Equal(t, http.StatusNotFound, rr.Code, name)
			assert.JSONEq(t, notFound, rr.Body.String(), name)
		}
	})
}

// The facts of a tenant are what it is billed for the days on which it was served: its
// status takes none of them away.
func TestUsageOfATenantThatIsSuspendedOrCancelled(t *testing.T) {
	for _, status := range []store.TenantStatus{store.TenantStatusSuspended, store.TenantStatusCancelled} {
		t.Run(string(status), func(t *testing.T) {
			f := newUsageFixture(t)
			found, err := f.engine.SetTenantStatus(context.Background(), orgA, status)
			require.NoError(t, err)
			require.True(t, found)
			require.Equal(t, status, f.tenant(t, orgA).Status)

			answer := f.usage(t, orgA, "2026-12-04")
			assert.Equal(t, []string{"aaaa.CP001#1", "aaaa.CP001#2.1", "aaaa.CP001#2.2"}, usageSubjects(answer))
			assert.True(t, answer.Complete)
		})
	}
}

func TestUsageIsForThePlatformServicesThatMayManageTenants(t *testing.T) {
	f := newUsageFixture(t)
	query := usageQuery(usageMeter, "2026-12-04")
	ofOrg := func(subject, orgId string, scope tenancy.OrgScope, perms ...string) string {
		claims := f.platform.Claims(time.Now())
		claims["sub"] = subject
		claims["org"] = orgId
		claims["org_scope"] = string(scope)
		claims["perms"] = append([]string{}, perms...)
		return f.platform.Sign(claims)
	}

	for name, refused := range map[string]struct {
		token  string
		status int
	}{
		"no token":                              {"", http.StatusUnauthorized},
		"not a token":                           {"garbage", http.StatusUnauthorized},
		"a person of the org":                   {ofOrg("user:alice", orgA, tenancy.OrgScopeSelf, tenancy.AllPermissions...), http.StatusForbidden},
		"a machine of the org":                  {ofOrg("machine:ci", orgA, tenancy.OrgScopeSelf, tenancy.AllPermissions...), http.StatusForbidden},
		"a service without the permission":      {f.token("svc:billing"), http.StatusForbidden},
		"a service with every other permission": {ofOrg("svc:billing", orgA, tenancy.OrgScopeSubtree, tenancy.ManifestPermissions...), http.StatusForbidden},
	} {
		rr := f.getUsage(refused.token, orgA, query)
		assert.Equal(t, refused.status, rr.Code, name)
		if refused.status == http.StatusForbidden {
			assert.JSONEq(t, `{"status":"Forbidden","error":"forbidden"}`, rr.Body.String(), name)
		}
		// and it does not learn whether the tenant exists or the request is valid
		assert.Equal(t, refused.status, f.getUsage(refused.token, "acme", usageQuery("cpms.sessions", "soon")).Code, name)
	}

	// the permission to manage tenants is enough, and the org of the token does not
	// matter: the service that bills reads the facts of every tenant
	for name, token := range map[string]string{
		"a service of the platform":      f.provisioner(),
		"a service of another tenant":    ofOrg("svc:billing", orgB, tenancy.OrgScopeSelf, tenancy.PermTenantManage),
		"a service of the tenant itself": ofOrg("svc:billing", orgA, tenancy.OrgScopeSelf, tenancy.PermTenantManage),
	} {
		rr := f.getUsage(token, orgA, query)
		require.Equal(t, http.StatusOK, rr.Code, name)
		var answer usageAnswer
		require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &answer))
		assert.Len(t, answer.Rows, 3, name)
	}
}

// failingLedger is a presence ledger that cannot be read.
type failingLedger struct {
	store.PresenceStore
	err error
}

func (l failingLedger) ListConnectorPresence(context.Context, string, time.Time) ([]*store.ConnectorPresenceDay, error) {
	return nil, l.err
}

func TestUsageWhenTheStoreCannotServeIt(t *testing.T) {
	f := newUsageFixture(t)
	query := usageQuery(usageMeter, "2026-12-04")
	const notImplemented = `{"status":"Not Implemented","error":"not_implemented"}`
	const internal = `{"status":"Internal Server Error","error":"internal_error"}`
	service := f.server.Usage

	t.Run("a manager without usage facts", func(t *testing.T) {
		f.server.Usage = nil
		defer func() { f.server.Usage = service }()
		rr := f.getUsage(f.provisioner(), orgA, query)
		assert.Equal(t, http.StatusNotImplemented, rr.Code)
		assert.JSONEq(t, notImplemented, rr.Body.String())
		// a request that is not valid is still told so
		assert.Equal(t, http.StatusBadRequest, f.getUsage(f.provisioner(), orgA, usageQuery("cpms.sessions", "2026-12-04")).Code)
	})

	t.Run("a storage engine without a presence ledger", func(t *testing.T) {
		service.Presence = failingLedger{err: store.ErrNotImplemented}
		defer func() { service.Presence = f.engine }()
		rr := f.getUsage(f.provisioner(), orgA, query)
		assert.Equal(t, http.StatusNotImplemented, rr.Code)
		assert.JSONEq(t, notImplemented, rr.Body.String())
	})

	t.Run("a presence ledger that fails", func(t *testing.T) {
		service.Presence = failingLedger{err: errors.New("connection refused by db.internal:5432")}
		defer func() { service.Presence = f.engine }()
		rr := f.getUsage(f.provisioner(), orgA, query)
		assert.Equal(t, http.StatusInternalServerError, rr.Code)
		assert.JSONEq(t, internal, rr.Body.String(), "nothing of what the store said")
	})

	t.Run("a service that is not set up right", func(t *testing.T) {
		service.CompletenessLag = time.Minute
		defer func() { service.CompletenessLag = 10 * time.Minute }()
		rr := f.getUsage(f.provisioner(), orgA, query)
		assert.Equal(t, http.StatusInternalServerError, rr.Code, "never a day that is complete too early")
		assert.JSONEq(t, internal, rr.Body.String())
	})

	t.Run("a storage engine without tenants", func(t *testing.T) {
		tenants := f.server.Tenants
		defer func() { f.server.Tenants = tenants }()

		f.server.Tenants = failingTenants{err: store.ErrNotImplemented}
		rr := f.getUsage(f.provisioner(), orgA, query)
		assert.Equal(t, http.StatusNotImplemented, rr.Code)
		assert.JSONEq(t, notImplemented, rr.Body.String())

		f.server.Tenants = failingTenants{err: errors.New(`pq: relation "tenants" does not exist on db.internal`)}
		rr = f.getUsage(f.provisioner(), orgA, query)
		assert.Equal(t, http.StatusInternalServerError, rr.Code)
		assert.JSONEq(t, internal, rr.Body.String())

		f.server.Tenants = nil
		rr = f.getUsage(f.provisioner(), orgA, query)
		assert.Equal(t, http.StatusNotImplemented, rr.Code)
	})

	// and with everything back in place
	assert.Len(t, f.usage(t, orgA, "2026-12-04").Rows, 3)
}

// The meters of the manifest are the ones whose usage is answered.
func TestUsageAnswersEveryMeterOfTheManifest(t *testing.T) {
	f := newUsageFixture(t)
	meters := controlplane.BuildManifest().Meters
	require.NotEmpty(t, meters)
	for _, meter := range meters {
		key, ok := meter["key"].(string)
		require.True(t, ok, "%v", meter)
		assert.NotEmpty(t, meter["unit"], key)
		assert.NotEmpty(t, meter["aggregation"], key)

		rr := f.getUsage(f.provisioner(), orgA, usageQuery(key, "2026-12-04"))
		require.Equal(t, http.StatusOK, rr.Code, key)
		var answer usageAnswer
		require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &answer))
		assert.Equal(t, key, answer.Meter)
	}
}
