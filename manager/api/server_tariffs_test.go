// SPDX-License-Identifier: Apache-2.0

package api_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thoughtworks/maeve-csms/manager/api"
	"github.com/thoughtworks/maeve-csms/manager/events"
	"github.com/thoughtworks/maeve-csms/manager/events/eventstest"
	"github.com/thoughtworks/maeve-csms/manager/money"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/tenancy"
)

// unknownTariffId is a UUID that no tariff of the tests has.
const unknownTariffId = "0193b2c7-ffff-7000-8000-000000000000"

// parkingTariff is the content of a tariff: 0.30 per kWh, and 0.50 per 15 minutes of
// parking after 30 free minutes, with 21% VAT.
const parkingTariff = `{
	"currency": "EUR",
	"elements": [{"priceComponents": [
		{"type": "ENERGY", "price": 0.3, "vat": 21, "stepSize": 1},
		{"type": "PARKING_TIME", "vat": 21, "stepSize": 900, "gracePeriodS": 1800, "pricePerStep": 0.5}
	]}]
}`

// tariffDoc returns the content of parkingTariff as the body of a request, with the
// fields of a new tariff of the party when it has a name, after the changes.
func tariffDoc(t *testing.T, partyRef, name string, changes ...func(doc map[string]any)) string {
	t.Helper()
	doc := map[string]any{}
	require.NoError(t, json.Unmarshal([]byte(parkingTariff), &doc))
	if name != "" {
		doc["partyRef"], doc["name"] = partyRef, name
	}
	for _, change := range changes {
		change(doc)
	}
	return jsonBody(t, doc)
}

// set sets a field of a tariff document.
func set(field string, value any) func(doc map[string]any) {
	return func(doc map[string]any) { doc[field] = value }
}

// elements replaces the elements of a tariff document by the JSON.
func elements(t *testing.T, document string) func(doc map[string]any) {
	t.Helper()
	var value any
	require.NoError(t, json.Unmarshal([]byte(document), &value), document)
	return set("elements", value)
}

// ifMatch sets the If-Match header of a request.
func ifMatch(req *http.Request, tag string) *http.Request {
	req.Header.Set("If-Match", tag)
	return req
}

// createTariffThroughApi creates a tariff of the party of the caller's tenant and returns
// it.
func createTariffThroughApi(t *testing.T, r http.Handler, caller *tenancy.Principal, partyRef, name string, changes ...func(doc map[string]any)) api.Tariff {
	t.Helper()
	rr := inSpec(t, r, as(caller, http.MethodPost, "/tariffs", tariffDoc(t, partyRef, name, changes...)))
	require.Equal(t, http.StatusCreated, rr.Code, rr.Body.String())
	return decode[api.Tariff](t, rr)
}

func (m *multiTenant) storedTariff(t *testing.T, id string) *store.Tariff {
	t.Helper()
	tariff, err := m.engine.LookupTariff(context.Background(), id)
	require.NoError(t, err)
	return tariff
}

func tariffNames(page api.TariffPage) []string {
	names := make([]string, len(page.Items))
	for i, tariff := range page.Items {
		names[i] = tariff.Name
	}
	return names
}

// A tariff through its life: it is created with its first version, gets a new version
// and a new name, and is deleted. Every change is answered with the tariff and its
// current version, and stores a tariff.updated event.
func TestTariffLifecycle(t *testing.T) {
	ctx := context.Background()
	m := newMultiTenant(t)
	r, fixture := m.withEvents(t)
	callerOfA := &tenancy.Principal{Subject: "user:alice", Actor: "svc:support", OrgId: orgA, OrgScope: tenancy.OrgScopeSelf, Perms: tenancy.AllPermissions}
	now := m.clock.Now().UTC().Format("2006-01-02T15:04:05Z")

	body := tariffDoc(t, partyOfA, "Parking",
		set("type", "REGULAR"),
		set("tariffAltText", []map[string]string{{"language": "nl", "text": "Laden en parkeren"}}),
		set("tariffAltUrl", "https://example.com/tariffs/parking"),
		set("minPrice", map[string]any{"exclVat": 0.5, "inclVat": 0.61}),
		set("maxPrice", map[string]any{"exclVat": 50, "inclVat": 60.5}),
		set("startDateTime", "2026-01-01T00:00:00+01:00"),
		set("endDateTime", "2027-01-01T00:00:00+01:00"),
		set("energyMix", map[string]any{"is_green_energy": true, "supplier_name": "Green"}),
		set("idleDetection", map[string]any{"chargingPowerShare": 0.02, "minChargingPowerW": 150}),
		elements(t, `[
			{"priceComponents": [
				{"type": "FLAT", "price": 1, "vat": 21},
				{"type": "ENERGY", "price": 0.3, "vat": 21, "stepSize": 1},
				{"type": "PARKING_TIME", "vat": 21, "stepSize": 900, "gracePeriodS": 1800, "pricePerStep": 0.5}
			], "restrictions": {
				"startTime": "08:00", "endTime": "20:00", "startDate": "2026-03-01", "endDate": "2026-10-01",
				"minKwh": 1.5, "maxKwh": 80, "minCurrent": 6, "maxCurrent": 32, "minPower": 3.7, "maxPower": 22,
				"minDuration": 600, "maxDuration": 14400, "dayOfWeek": ["MONDAY", "SUNDAY"], "reservation": "RESERVATION"
			}},
			{"priceComponents": [{"type": "ENERGY", "price": 0.25}]}
		]`))
	rr := inSpec(t, r, as(callerOfA, http.MethodPost, "/tariffs", body))
	require.Equal(t, http.StatusCreated, rr.Code, rr.Body.String())
	created := decode[api.Tariff](t, rr)
	assert.Equal(t, "/api/v0/tariffs/"+created.Id, rr.Header().Get("Location"))
	assert.Equal(t, `"1"`, rr.Header().Get("ETag"))
	// the version as it is stored: the step sizes are filled in, and the price of the
	// parking time is the price per hour that follows from its price per step
	firstVersion := `{
		"tariffId": "` + created.Id + `",
		"version": 1,
		"currency": "EUR",
		"type": "REGULAR",
		"tariffAltText": [{"language": "nl", "text": "Laden en parkeren"}],
		"tariffAltUrl": "https://example.com/tariffs/parking",
		"minPrice": {"exclVat": 0.5, "inclVat": 0.61},
		"maxPrice": {"exclVat": 50, "inclVat": 60.5},
		"startDateTime": "2025-12-31T23:00:00Z",
		"endDateTime": "2026-12-31T23:00:00Z",
		"elements": [
			{"priceComponents": [
				{"type": "FLAT", "price": 1, "vat": 21, "stepSize": 0},
				{"type": "ENERGY", "price": 0.3, "vat": 21, "stepSize": 1},
				{"type": "PARKING_TIME", "price": 2, "vat": 21, "stepSize": 900, "gracePeriodS": 1800, "pricePerStep": 0.5}
			], "restrictions": {
				"startTime": "08:00", "endTime": "20:00", "startDate": "2026-03-01", "endDate": "2026-10-01",
				"minKwh": 1.5, "maxKwh": 80, "minCurrent": 6, "maxCurrent": 32, "minPower": 3.7, "maxPower": 22,
				"minDuration": 600, "maxDuration": 14400, "dayOfWeek": ["MONDAY", "SUNDAY"], "reservation": "RESERVATION"
			}},
			{"priceComponents": [{"type": "ENERGY", "price": 0.25, "stepSize": 1}]}
		],
		"energyMix": {"is_green_energy": true, "supplier_name": "Green"},
		"idleDetection": {"chargingPowerShare": 0.02, "minChargingPowerW": 150},
		"createdAt": "` + now + `",
		"createdBy": "user:alice;act=svc:support"
	}`
	assert.JSONEq(t, `{
		"id": "`+created.Id+`",
		"orgId": "`+orgA+`",
		"partyRef": "cpo-a",
		"ocpiId": "`+created.Id+`",
		"name": "Parking",
		"currentVersion": 1,
		"current": `+firstVersion+`,
		"createdAt": "`+now+`",
		"updatedAt": "`+now+`"
	}`, rr.Body.String())
	path := "/tariffs/" + created.Id

	t.Run("read", func(t *testing.T) {
		rr := inSpec(t, r, as(callerOfA, http.MethodGet, path, ""))
		require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
		assert.Equal(t, `"1"`, rr.Header().Get("ETag"))
		assert.Equal(t, created, decode[api.Tariff](t, rr))

		rr = inSpec(t, r, as(callerOfA, http.MethodGet, "/tariffs", ""))
		require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
		page := decode[api.TariffPage](t, rr)
		assert.Equal(t, []api.Tariff{created}, page.Items)
		assert.Nil(t, page.NextCursor)
	})

	t.Run("a new version", func(t *testing.T) {
		m.clock.SetTime(m.clock.Now().Add(time.Hour))
		later := m.clock.Now().UTC().Format("2006-01-02T15:04:05Z")
		version := tariffDoc(t, "", "", elements(t, `[{"priceComponents": [{"type": "ENERGY", "price": 0.35, "vat": 21, "stepSize": 1}]}]`))
		rr := inSpec(t, r, ifMatch(as(callerOfA, http.MethodPut, path, version), `"1"`))
		require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
		assert.Equal(t, `"2"`, rr.Header().Get("ETag"))
		secondVersion := `{
			"tariffId": "` + created.Id + `", "version": 2, "currency": "EUR",
			"elements": [{"priceComponents": [{"type": "ENERGY", "price": 0.35, "vat": 21, "stepSize": 1}]}],
			"createdAt": "` + later + `", "createdBy": "user:alice;act=svc:support"
		}`
		assert.JSONEq(t, `{
			"id": "`+created.Id+`", "orgId": "`+orgA+`", "partyRef": "cpo-a", "ocpiId": "`+created.Id+`", "name": "Parking",
			"currentVersion": 2, "current": `+secondVersion+`, "createdAt": "`+now+`", "updatedAt": "`+later+`"
		}`, rr.Body.String())

		// the version that the tariff had is as it was
		rr = inSpec(t, r, as(callerOfA, http.MethodGet, path+"/versions/1", ""))
		require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
		assert.JSONEq(t, firstVersion, rr.Body.String())
		rr = inSpec(t, r, as(callerOfA, http.MethodGet, path+"/versions/2", ""))
		require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
		assert.JSONEq(t, secondVersion, rr.Body.String())
		rr = inSpec(t, r, as(callerOfA, http.MethodGet, path+"/versions", ""))
		require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
		assert.JSONEq(t, `[`+secondVersion+`,`+firstVersion+`]`, rr.Body.String(), "the newest first")
		rr = inSpec(t, r, as(callerOfA, http.MethodGet, path+"/versions/3", ""))
		require.Equal(t, http.StatusNotFound, rr.Code, rr.Body.String())
		assert.JSONEq(t, notFoundBody, rr.Body.String())
	})

	t.Run("a new name", func(t *testing.T) {
		rr := inSpec(t, r, as(callerOfA, http.MethodPatch, path, `{"name":"Parking 2026"}`))
		require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
		assert.Equal(t, `"2"`, rr.Header().Get("ETag"), "a name is not a version")
		renamed := decode[api.Tariff](t, rr)
		assert.Equal(t, "Parking 2026", renamed.Name)
		assert.Equal(t, 2, renamed.CurrentVersion)
		assert.Equal(t, 2, renamed.Current.Version)
		assert.Equal(t, "Parking 2026", m.storedTariff(t, created.Id).Name)
		versions, err := m.engine.ListTariffVersions(ctx, created.Id)
		require.NoError(t, err)
		assert.Len(t, versions, 2)
	})

	t.Run("deleted", func(t *testing.T) {
		rr := inSpec(t, r, as(callerOfA, http.MethodDelete, path, ""))
		require.Equal(t, http.StatusNoContent, rr.Code, rr.Body.String())
		assert.Empty(t, rr.Body.String())
		assert.NotNil(t, m.storedTariff(t, created.Id).DeletedAt)

		// it can still be read, with its versions, and is left out of the list
		rr = inSpec(t, r, as(callerOfA, http.MethodGet, path, ""))
		require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
		deleted := decode[api.Tariff](t, rr)
		require.NotNil(t, deleted.DeletedAt)
		assert.Equal(t, m.clock.Now().UTC(), deleted.DeletedAt.UTC())
		rr = inSpec(t, r, as(callerOfA, http.MethodGet, path+"/versions/1", ""))
		require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
		rr = inSpec(t, r, as(callerOfA, http.MethodGet, path+"/versions", ""))
		require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
		assert.Len(t, decode[[]api.TariffVersion](t, rr), 2)
		rr = inSpec(t, r, as(callerOfA, http.MethodGet, "/tariffs", ""))
		require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
		assert.Empty(t, decode[api.TariffPage](t, rr).Items)
		rr = inSpec(t, r, as(callerOfA, http.MethodGet, "/tariffs?includeDeleted=true", ""))
		require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
		assert.Equal(t, []string{"Parking 2026"}, tariffNames(decode[api.TariffPage](t, rr)))

		// it takes no new version and no new name, and deleting it again changes nothing
		rr = inSpec(t, r, ifMatch(as(callerOfA, http.MethodPut, path, tariffDoc(t, "", "")), `"2"`))
		require.Equal(t, http.StatusNotFound, rr.Code, rr.Body.String())
		assert.JSONEq(t, notFoundBody, rr.Body.String())
		rr = inSpec(t, r, as(callerOfA, http.MethodPatch, path, `{"name":"Back again"}`))
		require.Equal(t, http.StatusNotFound, rr.Code, rr.Body.String())
		assert.JSONEq(t, notFoundBody, rr.Body.String())
		rr = inSpec(t, r, as(callerOfA, http.MethodDelete, path, ""))
		require.Equal(t, http.StatusNoContent, rr.Code, rr.Body.String())
		stored := m.storedTariff(t, created.Id)
		assert.Equal(t, "Parking 2026", stored.Name)
		assert.Equal(t, 2, stored.CurrentVersion)
	})

	t.Run("the events", func(t *testing.T) {
		evs := fixture.Take(t)
		require.Equal(t, []string{"tariff.updated", "tariff.updated", "tariff.updated", "tariff.updated", "tariff.deleted"}, eventstest.Types(evs))
		deleted := evs[4]
		assert.Equal(t, "urn:cpms:"+orgA+":tariff/"+created.Id, deleted.Subject)
		assert.Equal(t, "user:alice", deleted.Actor)
		assert.JSONEq(t, `{"tariff_id":"`+created.Id+`","ocpi_id":"`+created.Id+`","party_ref":"cpo-a"}`, string(deleted.Data))
		evs = evs[:4]
		var changes []events.TariffUpdatedData
		for _, ev := range evs {
			assert.Equal(t, orgA, ev.OrgId)
			assert.Equal(t, "urn:cpms:"+orgA+":tariff/"+created.Id, ev.Subject)
			assert.Equal(t, "user:alice", ev.Actor)
			changes = append(changes, eventstest.Data[events.TariffUpdatedData](t, ev))
		}
		data := func(version int, change string) events.TariffUpdatedData {
			return events.TariffUpdatedData{TariffId: created.Id, OcpiId: created.Id, PartyRef: partyOfA, Version: version, Change: change}
		}
		assert.Equal(t, []events.TariffUpdatedData{
			data(1, "created"), data(2, "versioned"), data(2, "renamed"), data(2, "deleted"),
		}, changes)
		assert.JSONEq(t, `{"tariff_id":"`+created.Id+`","ocpi_id":"`+created.Id+`","party_ref":"cpo-a","version":1,"change":"created"}`,
			string(evs[0].Data))
	})
}

// A new version must name the current version of the tariff: without If-Match it is
// refused, and a version that is not the current one any more changes nothing.
func TestTariffVersionNeedsIfMatch(t *testing.T) {
	m := newMultiTenant(t)
	r, fixture := m.withEvents(t)
	callerOfA := callerOf(orgA, tenancy.OrgScopeSelf)
	created := createTariffThroughApi(t, r, callerOfA, partyOfA, "Parking")
	path := "/tariffs/" + created.Id
	version := tariffDoc(t, "", "")
	fixture.Take(t)

	rr := inSpec(t, r, as(callerOfA, http.MethodPut, path, version))
	require.Equal(t, http.StatusPreconditionRequired, rr.Code, rr.Body.String())
	assert.JSONEq(t, `{"status":"Precondition Required","error":"precondition_required: If-Match must name the current version of the tariff, as \"1\", or be *"}`,
		rr.Body.String())

	for name, tag := range map[string]string{
		"a version that it never had":     `"2"`,
		"a weak tag":                      `W/"1"`,
		"versions that it does not have":  `"0", "7"`,
		"the id of the tariff as the tag": `"` + created.Id + `"`,
		"a version with a sign":           `"+1"`,
		"a version with a leading zero":   `"01"`,
	} {
		rr := inSpec(t, r, ifMatch(as(callerOfA, http.MethodPut, path, version), tag))
		require.Equal(t, http.StatusPreconditionFailed, rr.Code, "%s: %s", name, rr.Body.String())
		assert.JSONEq(t, `{"status":"Precondition Failed","error":"version_conflict: the tariff has version 1"}`, rr.Body.String(), name)
	}
	rr = inSpec(t, r, ifMatch(as(callerOfA, http.MethodPut, path, version), `1`))
	require.Equal(t, http.StatusBadRequest, rr.Code, rr.Body.String())
	assert.Equal(t, 1, m.storedTariff(t, created.Id).CurrentVersion, "a refused version is not stored")
	assert.Empty(t, fixture.Take(t), "and has no event")

	// the current version, one of several tags, and any version
	for i, tag := range []string{`"1"`, `"1", "2"`, `*`} {
		rr := inSpec(t, r, ifMatch(as(callerOfA, http.MethodPut, path, version), tag))
		require.Equal(t, http.StatusOK, rr.Code, "%s: %s", tag, rr.Body.String())
		assert.Equal(t, fmt.Sprintf(`"%d"`, i+2), rr.Header().Get("ETag"))
	}
	assert.Equal(t, 4, m.storedTariff(t, created.Id).CurrentVersion)

	// a caller that read the tariff before the last version cannot add one
	rr = inSpec(t, r, ifMatch(as(callerOfA, http.MethodPut, path, version), `"3"`))
	require.Equal(t, http.StatusPreconditionFailed, rr.Code, rr.Body.String())
	assert.JSONEq(t, `{"status":"Precondition Failed","error":"version_conflict: the tariff has version 4"}`, rr.Body.String())
	assert.Len(t, fixture.Take(t), 3)
}

// versionStolen is a store in which another request gives the tariff a version between
// the read and the write of the request of the test.
type versionStolen struct {
	store.Engine
}

func (s versionStolen) AddTariffVersion(ctx context.Context, tariffId string, expectedCurrent int, v *store.TariffVersion) error {
	other := *v
	if err := s.Engine.AddTariffVersion(ctx, tariffId, expectedCurrent, &other); err != nil {
		return err
	}
	return s.Engine.AddTariffVersion(ctx, tariffId, expectedCurrent, v)
}

// A version that another request stored since the tariff was read is a version conflict,
// also for a request that named the version that it read.
func TestTariffVersionAtTheSameTime(t *testing.T) {
	m := newMultiTenant(t)
	created := m.createTariff(t, orgA, "")
	fixture := eventstest.New(m.engine, "", m.clock)
	srv, err := api.NewServer(versionStolen{fixture.Engine(m.engine)}, m.clock, nil, fixture.Events, api.WithScoper(m.scoper))
	require.NoError(t, err)
	r := routerOf(t, srv, m.scoper, func(r *http.Request) *tenancy.Principal {
		p, _ := tenancy.FromContext(r.Context())
		return p
	})

	rr := inSpec(t, r, ifMatch(as(callerOf(orgA, tenancy.OrgScopeSelf), http.MethodPut, "/tariffs/"+created, tariffDoc(t, "", "")), `"1"`))
	require.Equal(t, http.StatusPreconditionFailed, rr.Code, rr.Body.String())
	assert.JSONEq(t, `{"status":"Precondition Failed","error":"version_conflict: the tariff was changed at the same time"}`, rr.Body.String())
	assert.Empty(t, fixture.Take(t), "a version that is refused has no event")
}

// The fields of a tariff that break a rule are answered with their names in the API. A
// request that the specification does not allow may be refused before the operation.
func TestTariffValidation(t *testing.T) {
	m := newMultiTenant(t)
	m.addParties(t)
	r := m.router(t)
	callerOfA := callerOf(orgA, tenancy.OrgScopeSelf)
	existing := createTariffThroughApi(t, r, callerOfA, partyOfA, "Existing")

	oneComponent := func(component string) func(doc map[string]any) {
		return elements(t, `[{"priceComponents": [`+component+`]}]`)
	}
	restricted := func(restrictions string) func(doc map[string]any) {
		return elements(t, `[{"priceComponents": [{"type": "ENERGY", "price": 0.3}], "restrictions": `+restrictions+`}]`)
	}
	type testCase struct {
		change func(doc map[string]any)
		want   map[string]string
		// inVersion says that the field is a field of a version: a new version with it
		// is refused like a new tariff
		inVersion bool
	}
	version := func(change func(doc map[string]any), field, reason string) testCase {
		return testCase{change: change, want: map[string]string{field: reason}, inVersion: true}
	}
	identity := func(change func(doc map[string]any), field, reason string) testCase {
		return testCase{change: change, want: map[string]string{field: reason}}
	}
	for name, tc := range map[string]testCase{
		// what identifies the tariff
		"no name":                      identity(set("name", "  "), "name", "is required"),
		"a name that is too long":      identity(set("name", strings.Repeat("n", 256)), "name", "must not be longer than 255 characters"),
		"a party that is not there":    identity(set("partyRef", "cpo-x"), "partyRef", "is not a CPO party of the tenant of the org"),
		"a party of another tenant":    identity(set("partyRef", partyOfB), "partyRef", "is not a CPO party of the tenant of the org"),
		"a party that is no CPO":       identity(set("partyRef", "emsp-a"), "partyRef", "is not a CPO party of the tenant of the org"),
		"an OCPI id that is too long":  identity(set("ocpiId", strings.Repeat("i", 37)), "ocpiId", "must have 1 to 36 printable ASCII characters"),
		"an OCPI id that is not ASCII": identity(set("ocpiId", "tarif-é"), "ocpiId", "must have 1 to 36 printable ASCII characters"),
		// the tariff
		"a currency that is no code": version(set("currency", "euro"), "currency", "must be an ISO 4217 currency code of 3 capital letters"),
		"a type that is not known":   version(set("type", "SPECIAL"), "type", `"SPECIAL" is not a known value`),
		"a type in small letters":    version(set("type", "ad_hoc_payment"), "type", `"ad_hoc_payment" is not a known value`),
		"a negative minimum price": version(set("minPrice", map[string]any{"exclVat": -1, "inclVat": 1}),
			"minPrice.exclVat", "must not be negative"),
		"a maximum below the minimum price": {change: func(doc map[string]any) {
			doc["minPrice"] = map[string]any{"exclVat": 5, "inclVat": 6.05}
			doc["maxPrice"] = map[string]any{"exclVat": 4, "inclVat": 4.84}
		}, want: map[string]string{"maxPrice.exclVat": "must not be less than minPrice.exclVat"}, inVersion: true},
		"a maximum price that cannot be stored": version(set("maxPrice", map[string]any{"exclVat": 10000000000, "inclVat": 1}),
			"maxPrice.exclVat", "must be below 10000000000"),
		"an end before the start": {change: func(doc map[string]any) {
			doc["startDateTime"], doc["endDateTime"] = "2026-06-01T00:00:00Z", "2026-06-01T00:00:00Z"
		}, want: map[string]string{"endDateTime": "must be after startDateTime"}, inVersion: true},
		"an energy mix that is no document": version(set("energyMix", "green"), "energyMix", "must be a JSON object"),
		"an idle share that is no share": version(set("idleDetection", map[string]any{"chargingPowerShare": 1.5}),
			"idleDetection.chargingPowerShare", "must be above 0 and at most 1"),
		"an idle share of zero": version(set("idleDetection", map[string]any{"chargingPowerShare": 0}),
			"idleDetection.chargingPowerShare", "must be above 0 and at most 1"),
		"a negative idle power": version(set("idleDetection", map[string]any{"minChargingPowerW": -1}),
			"idleDetection.minChargingPowerW", "must not be negative"),
		// the elements and their price components
		"no element":         version(set("elements", []any{}), "elements", "must have at least one element"),
		"no price component": version(elements(t, `[{"priceComponents": []}]`), "elements[0].priceComponents", "must have at least one price component"),
		"a type of component that is not known": version(oneComponent(`{"type": "RESERVATION", "price": 1}`),
			"elements[0].priceComponents[0].type", `"RESERVATION" is not a known value`),
		"two components of a type": version(oneComponent(`{"type": "ENERGY", "price": 0.3}, {"type": "ENERGY", "price": 0.4}`),
			"elements[0].priceComponents[1].type", "the element already has a ENERGY price component"),
		"no price": version(oneComponent(`{"type": "ENERGY"}`),
			"elements[0].priceComponents[0].price", "is required, unless the component has a pricePerStep"),
		"a negative price": version(oneComponent(`{"type": "ENERGY", "price": -0.3}`),
			"elements[0].priceComponents[0].price", "must not be negative"),
		"a VAT above 100": version(oneComponent(`{"type": "ENERGY", "price": 0.3, "vat": 100.5}`),
			"elements[0].priceComponents[0].vat", "must be from 0 to 100"),
		"a negative step size": version(oneComponent(`{"type": "ENERGY", "price": 0.3, "stepSize": -1}`),
			"elements[0].priceComponents[0].stepSize", "must be at least 1"),
		"a grace period of the energy": version(oneComponent(`{"type": "ENERGY", "price": 0.3, "gracePeriodS": 60}`),
			"elements[0].priceComponents[0].gracePeriodS", "is only for TIME and PARKING_TIME price components"),
		"a negative grace period": version(oneComponent(`{"type": "TIME", "price": 1, "stepSize": 60, "gracePeriodS": -1}`),
			"elements[0].priceComponents[0].gracePeriodS", "must not be negative"),
		"two grace periods of a dimension": version(elements(t, `[
				{"priceComponents": [{"type": "PARKING_TIME", "price": 1, "stepSize": 60, "gracePeriodS": 600}], "restrictions": {"startTime": "08:00", "endTime": "20:00"}},
				{"priceComponents": [{"type": "PARKING_TIME", "price": 2, "stepSize": 60, "gracePeriodS": 900}]}
			]`), "elements[1].priceComponents[0].gracePeriodS", "must be the same for every PARKING_TIME price component of the tariff (600)"),
		"a price per step of the start fee": version(oneComponent(`{"type": "FLAT", "price": 1, "pricePerStep": 1}`),
			"elements[0].priceComponents[0].pricePerStep", "is only for TIME and PARKING_TIME price components"),
		"a negative price per step": version(oneComponent(`{"type": "TIME", "stepSize": 60, "pricePerStep": -0.1}`),
			"elements[0].priceComponents[0].pricePerStep", "must not be negative"),
		"a price that does not follow from the price per step": version(oneComponent(`{"type": "TIME", "price": 3, "stepSize": 900, "pricePerStep": 0.5}`),
			"elements[0].priceComponents[0].price", "must be the price per hour that follows from pricePerStep (2.0000), or left out"),
		// the restrictions
		"a start time that is no time":         version(restricted(`{"startTime": "8 o'clock"}`), "elements[0].restrictions.startTime", "must be a time of day as HH:MM, from 00:00 to 23:59"),
		"an end time after the day":            version(restricted(`{"endTime": "24:00"}`), "elements[0].restrictions.endTime", "must be a time of day as HH:MM, from 00:00 to 23:59"),
		"a start date that is no date":         version(restricted(`{"startDate": "2026-02-30"}`), "elements[0].restrictions.startDate", "must be a date as YYYY-MM-DD"),
		"an end date before the start":         version(restricted(`{"startDate": "2026-03-01", "endDate": "2026-02-01"}`), "elements[0].restrictions.endDate", "must not be before startDate"),
		"less energy at most than at least":    version(restricted(`{"minKwh": 10, "maxKwh": 5}`), "elements[0].restrictions.maxKwh", "must not be less than minKwh"),
		"less current at most than at least":   version(restricted(`{"minCurrent": 16, "maxCurrent": 6}`), "elements[0].restrictions.maxCurrent", "must not be less than minCurrent"),
		"less power at most than at least":     version(restricted(`{"minPower": 11, "maxPower": 3.7}`), "elements[0].restrictions.maxPower", "must not be less than minPower"),
		"a shorter time at most than at least": version(restricted(`{"minDuration": 600, "maxDuration": 300}`), "elements[0].restrictions.maxDuration", "must not be less than minDuration"),
		"a day that is not known":              version(restricted(`{"dayOfWeek": ["MONDAY", "FUNDAY"]}`), "elements[0].restrictions.dayOfWeek[1]", `"FUNDAY" is not a known value`),
		"a day twice":                          version(restricted(`{"dayOfWeek": ["MONDAY", "MONDAY"]}`), "elements[0].restrictions.dayOfWeek[1]", "MONDAY is listed twice"),
		"a reservation that is not known":      version(restricted(`{"reservation": "MAYBE"}`), "elements[0].restrictions.reservation", `"MAYBE" is not a known value`),
	} {
		t.Run(name, func(t *testing.T) {
			if fields := refusedFields(t, r, as(callerOfA, http.MethodPost, "/tariffs", tariffDoc(t, partyOfA, "New", tc.change))); fields != nil {
				assert.Equal(t, tc.want, fields)
			}
			if !tc.inVersion {
				return
			}
			req := ifMatch(as(callerOfA, http.MethodPut, "/tariffs/"+existing.Id, tariffDoc(t, "", "", tc.change)), `"1"`)
			if fields := refusedFields(t, r, req); fields != nil {
				assert.Equal(t, tc.want, fields)
			}
		})
	}

	t.Run("every field that breaks a rule is named", func(t *testing.T) {
		body := tariffDoc(t, "cpo-x", " ", set("currency", "EURO"), set("ocpiId", strings.Repeat("i", 40)),
			elements(t, `[{"priceComponents": [{"type": "ENERGY"}, {"type": "TIME", "price": 1, "stepSize": 60, "gracePeriodS": -5}]}]`))
		fields := refusedFields(t, r, as(callerOfA, http.MethodPost, "/tariffs", body))
		if fields != nil {
			assert.Equal(t, map[string]string{
				"name":                                 "is required",
				"partyRef":                             "is not a CPO party of the tenant of the org",
				"ocpiId":                               "must have 1 to 36 printable ASCII characters",
				"currency":                             "must be an ISO 4217 currency code of 3 capital letters",
				"elements[0].priceComponents[0].price": "is required, unless the component has a pricePerStep",
				"elements[0].priceComponents[1].gracePeriodS": "must not be negative",
			}, fields)
		}
	})

	t.Run("a new name that breaks a rule", func(t *testing.T) {
		for name, tc := range map[string]struct{ name, reason string }{
			"no name":                 {"", "is required"},
			"a name of blanks":        {" \t", "is required"},
			"a name that is too long": {strings.Repeat("n", 256), "must not be longer than 255 characters"},
		} {
			fields := refusedFields(t, r, as(callerOfA, http.MethodPatch, "/tariffs/"+existing.Id, jsonBody(t, map[string]string{"name": tc.name})))
			if fields != nil {
				assert.Equal(t, map[string]string{"name": tc.reason}, fields, name)
			}
		}
	})

	t.Run("a body that is no JSON document of the operation", func(t *testing.T) {
		for _, body := range []string{`{"partyRef":`, `[]`, `{"partyRef":"cpo-a","name":"N","currency":"EUR","elements":"none"}`,
			tariffDoc(t, partyOfA, "Five decimals", elements(t, `[{"priceComponents": [{"type": "ENERGY", "price": 0.30001}]}]`))} {
			rr := serve(r, as(callerOfA, http.MethodPost, "/tariffs", body))
			require.Equal(t, http.StatusBadRequest, rr.Code, "%s: %s", body, rr.Body.String())
		}
		for _, target := range []struct{ method, body string }{{http.MethodPut, `{"currency":`}, {http.MethodPatch, `{"name":7}`}} {
			rr := serve(r, ifMatch(as(callerOfA, target.method, "/tariffs/"+existing.Id, target.body), `"1"`))
			require.Equal(t, http.StatusBadRequest, rr.Code, "%s: %s", target.method, rr.Body.String())
		}
	})

	t.Run("nothing was stored", func(t *testing.T) {
		tariffs, _, err := m.engine.ListTariffs(context.Background(), store.TariffFilter{OrgIds: []string{orgA, orgB}, IncludeDeleted: true})
		require.NoError(t, err)
		require.Len(t, tariffs, 1)
		assert.Equal(t, 1, tariffs[0].CurrentVersion)
		assert.Equal(t, "Existing", tariffs[0].Name)
	})

	t.Run("what is at the edge of a rule is stored", func(t *testing.T) {
		for name, change := range map[string]func(doc map[string]any){
			"a name of 255 characters":        set("name", strings.Repeat("n", 255)),
			"an OCPI id of 36 characters":     set("ocpiId", strings.Repeat("i", 36)),
			"an internal identity":            set("partyRef", "internal-a"),
			"a second CPO party":              set("partyRef", secondPartyOfA),
			"a VAT of 100 and of 0":           oneComponent(`{"type": "ENERGY", "price": 0.3, "vat": 100}, {"type": "FLAT", "price": 0, "vat": 0}`),
			"a price with 4 decimals":         oneComponent(`{"type": "ENERGY", "price": 0.3456}`),
			"an idle share of 1":              set("idleDetection", map[string]any{"chargingPowerShare": 1, "minChargingPowerW": 0}),
			"no energy mix":                   set("energyMix", nil),
			"a price near the price per step": oneComponent(`{"type": "TIME", "price": 0.8571, "stepSize": 420, "pricePerStep": 0.1}`),
			"the same minimum and maximum": func(doc map[string]any) {
				doc["minPrice"] = map[string]any{"exclVat": 5, "inclVat": 6.05}
				doc["maxPrice"] = map[string]any{"exclVat": 5, "inclVat": 6.05}
			},
		} {
			rr := serve(r, as(callerOfA, http.MethodPost, "/tariffs", tariffDoc(t, partyOfA, name, change)))
			require.Equal(t, http.StatusCreated, rr.Code, "%s: %s", name, rr.Body.String())
		}
	})
}

// The price of a time component with a price per step is worked out, and the step sizes
// are filled in: the answer shows the version as it is stored.
func TestTariffVersionIsNormalized(t *testing.T) {
	m := newMultiTenant(t)
	r := m.router(t)
	callerOfA := callerOf(orgA, tenancy.OrgScopeSelf)

	created := createTariffThroughApi(t, r, callerOfA, partyOfA, "Per step", elements(t, `[{"priceComponents": [
		{"type": "FLAT", "price": 0.5},
		{"type": "ENERGY", "price": 0.3, "stepSize": 0},
		{"type": "TIME", "stepSize": 420, "pricePerStep": 0.1},
		{"type": "PARKING_TIME", "price": 2, "stepSize": 900, "pricePerStep": 0.5, "gracePeriodS": 0}
	]}]`))
	components := created.Current.Elements[0].PriceComponents
	require.Len(t, components, 4)
	amount := func(a money.Amount) *money.Amount { return &a }
	assert.Equal(t, amount(5000), components[0].Price)
	assert.Equal(t, ptr(int32(1)), components[1].StepSize)
	assert.Equal(t, amount(8571), components[2].Price, "0.10 per 7 minutes is 0.8571 per hour")
	assert.Equal(t, amount(1000), components[2].PricePerStep)
	assert.Equal(t, amount(2_0000), components[3].Price)
	assert.Equal(t, ptr(int32(0)), components[3].GracePeriodS)

	stored := m.storedTariff(t, created.Id)
	assert.Equal(t, money.Amount(8571), stored.Current.Elements[0].PriceComponents[2].Price)
	assert.Equal(t, "user:test", stored.Current.CreatedBy)
}

// The OCPI id of a tariff is unique for its party, also after the tariff was deleted.
func TestTariffOcpiIdIsUniqueForItsParty(t *testing.T) {
	m := newMultiTenant(t)
	m.addParties(t)
	r := m.router(t)
	callerOfA := callerOf(orgA, tenancy.OrgScopeSelf)
	const conflict = `{"status":"Conflict","error":"already_exists: the party already has a tariff with this ocpiId"}`

	first := createTariffThroughApi(t, r, callerOfA, partyOfA, "First", set("ocpiId", "STANDARD"))
	assert.Equal(t, "STANDARD", first.OcpiId)

	rr := inSpec(t, r, as(callerOfA, http.MethodPost, "/tariffs", tariffDoc(t, partyOfA, "Second", set("ocpiId", "STANDARD"))))
	require.Equal(t, http.StatusConflict, rr.Code, rr.Body.String())
	assert.JSONEq(t, conflict, rr.Body.String())

	// another party of the tenant, and another tenant, can have the id
	createTariffThroughApi(t, r, callerOfA, secondPartyOfA, "Of the second party", set("ocpiId", "STANDARD"))
	createTariffThroughApi(t, r, callerOf(orgB, tenancy.OrgScopeSelf), partyOfB, "Of B", set("ocpiId", "STANDARD"))

	rr = inSpec(t, r, as(callerOfA, http.MethodDelete, "/tariffs/"+first.Id, ""))
	require.Equal(t, http.StatusNoContent, rr.Code, rr.Body.String())
	rr = inSpec(t, r, as(callerOfA, http.MethodPost, "/tariffs", tariffDoc(t, partyOfA, "Second", set("ocpiId", "STANDARD"))))
	require.Equal(t, http.StatusConflict, rr.Code, rr.Body.String())
	assert.JSONEq(t, conflict, rr.Body.String())

	tariffs, _, err := m.engine.ListTariffs(context.Background(), store.TariffFilter{OrgIds: []string{orgA}, IncludeDeleted: true})
	require.NoError(t, err)
	assert.Len(t, tariffs, 2, "a tariff that is refused is not stored")
}

// A tariff that something refers to is not deleted: a connector, a location, a token
// group, or the config of the tenant, which names its default tariff.
func TestDeleteTariffInUse(t *testing.T) {
	ctx := context.Background()
	m := newMultiTenant(t)
	r, fixture := m.withEvents(t)
	callerOfA := callerOf(orgA, tenancy.OrgScopeSelf)
	ofA := m.assetsOf(t, orgA, stationOfA)
	const inUse = `{"status":"Conflict","error":"in_use: a connector, a location, a token group or the default tariff of the tenant refers to the tariff"}`

	for name, refer := range map[string]func(t *testing.T, tariffId string) (free func()){
		"the tariff of a connector": func(t *testing.T, tariffId string) func() {
			connector := *ofA.evse.Connectors[0]
			connector.TariffRef = &tariffId
			require.NoError(t, m.engine.UpdateAssetConnector(ctx, &connector))
			return func() {
				connector.TariffRef = nil
				require.NoError(t, m.engine.UpdateAssetConnector(ctx, &connector))
			}
		},
		"the ad hoc tariff of a connector": func(t *testing.T, tariffId string) func() {
			connector := *ofA.evse.Connectors[1]
			connector.AdhocTariffRef = &tariffId
			require.NoError(t, m.engine.UpdateAssetConnector(ctx, &connector))
			return func() {
				connector.AdhocTariffRef = nil
				require.NoError(t, m.engine.UpdateAssetConnector(ctx, &connector))
			}
		},
		"the default tariff of a location": func(t *testing.T, tariffId string) func() {
			loc, err := m.engine.LookupAssetLocation(ctx, ofA.location.Id)
			require.NoError(t, err)
			loc.DefaultTariffRef = &tariffId
			require.NoError(t, m.engine.UpdateAssetLocation(ctx, loc))
			return func() {
				loc.DefaultTariffRef = nil
				require.NoError(t, m.engine.UpdateAssetLocation(ctx, loc))
			}
		},
		"the override tariff of a token group": func(t *testing.T, tariffId string) func() {
			group := &store.TokenGroup{OrgId: orgA, Name: "Staff of " + tariffId, OverrideTariffRef: &tariffId}
			require.NoError(t, m.engine.CreateTokenGroup(ctx, group))
			return func() { require.NoError(t, m.engine.DeleteTokenGroup(ctx, group.Id)) }
		},
		"the default tariff of the tenant": func(t *testing.T, tariffId string) func() {
			m.setTenantConfig(t, orgA, `{"default_tariff_ref":"`+strings.ToUpper(tariffId)+`"}`)
			return func() { m.setTenantConfig(t, orgA, `{}`) }
		},
	} {
		t.Run(name, func(t *testing.T) {
			tariff := createTariffThroughApi(t, r, callerOfA, partyOfA, name)
			fixture.Take(t)
			free := refer(t, tariff.Id)

			rr := inSpec(t, r, as(callerOfA, http.MethodDelete, "/tariffs/"+tariff.Id, ""))
			require.Equal(t, http.StatusConflict, rr.Code, rr.Body.String())
			assert.JSONEq(t, inUse, rr.Body.String())
			assert.Nil(t, m.storedTariff(t, tariff.Id).DeletedAt)
			assert.Empty(t, fixture.Take(t), "a tariff that stays has no event")

			free()
			rr = inSpec(t, r, as(callerOfA, http.MethodDelete, "/tariffs/"+tariff.Id, ""))
			require.Equal(t, http.StatusNoContent, rr.Code, rr.Body.String())
			assert.NotNil(t, m.storedTariff(t, tariff.Id).DeletedAt)
			assert.Equal(t, []string{"tariff.updated", "tariff.deleted"}, eventstest.Types(fixture.Take(t)))
		})
	}
}

// A tariff of an org that the caller may not reach is answered, for every operation,
// exactly like a tariff that does not exist.
func TestTariffOfAnotherOrgIsNotFound(t *testing.T) {
	m := newMultiTenant(t)
	r, fixture := m.withEvents(t)
	callerOfA := callerOf(orgA, tenancy.OrgScopeSelf)
	createTariffThroughApi(t, r, callerOfA, partyOfA, "Of A")
	ofB := createTariffThroughApi(t, r, callerOf(orgB, tenancy.OrgScopeSelf), partyOfB, "Of B")
	fixture.Take(t)

	operations := func(tariffId string) map[string]*http.Request {
		path := "/tariffs/" + tariffId
		return map[string]*http.Request{
			"read":            as(nil, http.MethodGet, path, ""),
			"new version":     ifMatch(as(nil, http.MethodPut, path, tariffDoc(t, "", "")), `"1"`),
			"rename":          as(nil, http.MethodPatch, path, `{"name":"Taken over"}`),
			"delete":          as(nil, http.MethodDelete, path, ""),
			"versions":        as(nil, http.MethodGet, path+"/versions", ""),
			"a version":       as(nil, http.MethodGet, path+"/versions/1", ""),
			"as OCPI":         as(nil, http.MethodGet, path+"/ocpi", ""),
			"without a match": as(nil, http.MethodPut, path, tariffDoc(t, "", "")),
		}
	}
	for callerName, caller := range map[string]*tenancy.Principal{
		"a caller of another tenant":           callerOfA,
		"a caller of a tenant on its own":      callerOf(orgC, tenancy.OrgScopeSubtree),
		"a caller of the partner without tree": callerOf(orgPartner, tenancy.OrgScopeSelf),
	} {
		for _, tariffId := range []string{ofB.Id, unknownTariffId} {
			for name, req := range operations(tariffId) {
				rr := inSpec(t, r, req.WithContext(tenancy.WithPrincipal(req.Context(), caller)))
				require.Equal(t, http.StatusNotFound, rr.Code, "%s, %s of %s: %s", callerName, name, tariffId, rr.Body.String())
				assert.JSONEq(t, notFoundBody, rr.Body.String(), "%s, %s of %s", callerName, name, tariffId)
			}
		}
	}
	stored := m.storedTariff(t, ofB.Id)
	assert.Equal(t, "Of B", stored.Name)
	assert.Equal(t, 1, stored.CurrentVersion)
	assert.Nil(t, stored.DeletedAt)
	assert.Empty(t, fixture.Take(t))

	t.Run("a list has the tariffs of the orgs of the caller", func(t *testing.T) {
		for name, tc := range map[string]struct {
			caller *tenancy.Principal
			want   []string
		}{
			"tenant A":              {callerOfA, []string{"Of A"}},
			"tenant B":              {callerOf(orgB, tenancy.OrgScopeSelf), []string{"Of B"}},
			"tenant C":              {callerOf(orgC, tenancy.OrgScopeSubtree), []string{}},
			"the partner":           {callerOf(orgPartner, tenancy.OrgScopeSubtree), []string{"Of A", "Of B"}},
			"the partner on itself": {callerOf(orgPartner, tenancy.OrgScopeSelf), []string{}},
		} {
			rr := inSpec(t, r, as(tc.caller, http.MethodGet, "/tariffs", ""))
			require.Equal(t, http.StatusOK, rr.Code, "%s: %s", name, rr.Body.String())
			assert.ElementsMatch(t, tc.want, tariffNames(decode[api.TariffPage](t, rr)), name)
			assert.Contains(t, rr.Body.String(), `"items":[`, "a list, not null")
		}
	})

	t.Run("a tariff is created in an org that the caller may reach", func(t *testing.T) {
		rr := inSpec(t, r, as(callerOfA, http.MethodPost, "/tariffs", tariffDoc(t, partyOfB, "For B", set("orgId", orgB))))
		require.Equal(t, http.StatusNotFound, rr.Code, rr.Body.String())
		assert.JSONEq(t, notFoundBody, rr.Body.String())

		// the partner above the tenants creates one for a tenant, and has to say for which
		partner := callerOf(orgPartner, tenancy.OrgScopeSubtree)
		rr = inSpec(t, r, as(partner, http.MethodPost, "/tariffs", tariffDoc(t, partyOfB, "For B")))
		require.Equal(t, http.StatusBadRequest, rr.Code, rr.Body.String())
		rr = inSpec(t, r, as(partner, http.MethodPost, "/tariffs", tariffDoc(t, partyOfB, "For B", set("orgId", strings.ToUpper(orgB)))))
		require.Equal(t, http.StatusCreated, rr.Code, rr.Body.String())
		created := decode[api.Tariff](t, rr)
		assert.Equal(t, orgB, created.OrgId)
		// and reaches the tariffs of the tenants below it
		rr = inSpec(t, r, as(partner, http.MethodPatch, "/tariffs/"+ofB.Id, `{"name":"Renamed by the partner"}`))
		require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
		evs := fixture.Take(t)
		require.Len(t, evs, 2)
		assert.Equal(t, []string{orgB, orgB}, []string{evs[0].OrgId, evs[1].OrgId}, "the events are those of the org of the tariff")
	})
}

// The tariffs are written with cpms.tariff.write and read with cpms.station.read.
func TestTariffNeedsThePermission(t *testing.T) {
	m := newMultiTenant(t)
	r := m.router(t)
	created := createTariffThroughApi(t, r, callerOf(orgA, tenancy.OrgScopeSelf), partyOfA, "Parking")
	path := "/tariffs/" + created.Id
	without := func(permission string) *tenancy.Principal {
		var perms []string
		for _, p := range tenancy.AllPermissions {
			if p != permission {
				perms = append(perms, p)
			}
		}
		return &tenancy.Principal{Subject: "user:test", OrgId: orgA, OrgScope: tenancy.OrgScopeSelf, Perms: perms}
	}

	writes := map[string]func(p *tenancy.Principal) *http.Request{
		"create": func(p *tenancy.Principal) *http.Request {
			return as(p, http.MethodPost, "/tariffs", tariffDoc(t, partyOfA, "Another"))
		},
		"new version": func(p *tenancy.Principal) *http.Request {
			return ifMatch(as(p, http.MethodPut, path, tariffDoc(t, "", "")), `"1"`)
		},
		"rename": func(p *tenancy.Principal) *http.Request { return as(p, http.MethodPatch, path, `{"name":"Renamed"}`) },
		"delete": func(p *tenancy.Principal) *http.Request { return as(p, http.MethodDelete, path, "") },
	}
	reads := map[string]string{"list": "/tariffs", "read": path, "versions": path + "/versions", "a version": path + "/versions/1", "as OCPI": path + "/ocpi"}

	for name, request := range writes {
		rr := inSpec(t, r, request(without(tenancy.PermTariffWrite)))
		require.Equal(t, http.StatusForbidden, rr.Code, "%s: %s", name, rr.Body.String())
		assert.JSONEq(t, `{"status":"Forbidden","error":"missing permission cpms.tariff.write"}`, rr.Body.String(), name)
		rr = inSpec(t, r, request(nil))
		require.Equal(t, http.StatusUnauthorized, rr.Code, "%s: %s", name, rr.Body.String())
	}
	for name, target := range reads {
		rr := inSpec(t, r, as(without(tenancy.PermStationRead), http.MethodGet, target, ""))
		require.Equal(t, http.StatusForbidden, rr.Code, "%s: %s", name, rr.Body.String())
		assert.JSONEq(t, `{"status":"Forbidden","error":"missing permission cpms.station.read"}`, rr.Body.String(), name)
		rr = inSpec(t, r, as(nil, http.MethodGet, target, ""))
		require.Equal(t, http.StatusUnauthorized, rr.Code, "%s: %s", name, rr.Body.String())
		// reading needs nothing but its own permission
		rr = inSpec(t, r, as(&tenancy.Principal{Subject: "user:test", OrgId: orgA, OrgScope: tenancy.OrgScopeSelf, Perms: []string{tenancy.PermStationRead}},
			http.MethodGet, target, ""))
		require.Equal(t, http.StatusOK, rr.Code, "%s: %s", name, rr.Body.String())
	}
	stored := m.storedTariff(t, created.Id)
	assert.Equal(t, "Parking", stored.Name)
	assert.Equal(t, 1, stored.CurrentVersion)
	assert.Nil(t, stored.DeletedAt)

	// writing needs nothing but its own permission
	writer := &tenancy.Principal{Subject: "user:test", OrgId: orgA, OrgScope: tenancy.OrgScopeSelf, Perms: []string{tenancy.PermTariffWrite}}
	for _, name := range []string{"create", "new version", "rename", "delete"} {
		rr := inSpec(t, r, writes[name](writer))
		assert.Less(t, rr.Code, 300, "%s: %s", name, rr.Body.String())
	}
}

// The tariffs of a suspended tenant can be read, and not be changed.
func TestTariffOfASuspendedTenant(t *testing.T) {
	m := newMultiTenant(t)
	r, fixture := m.withEvents(t)
	callerOfA := callerOf(orgA, tenancy.OrgScopeSelf)
	created := createTariffThroughApi(t, r, callerOfA, partyOfA, "Parking")
	path := "/tariffs/" + created.Id
	fixture.Take(t)
	m.setTenantStatus(t, orgA, store.TenantStatusSuspended)

	for name, req := range map[string]*http.Request{
		"create":                  as(callerOfA, http.MethodPost, "/tariffs", tariffDoc(t, partyOfA, "Another")),
		"new version":             ifMatch(as(callerOfA, http.MethodPut, path, tariffDoc(t, "", "")), `"1"`),
		"new version, no match":   as(callerOfA, http.MethodPut, path, tariffDoc(t, "", "")),
		"rename":                  as(callerOfA, http.MethodPatch, path, `{"name":"Renamed"}`),
		"delete":                  as(callerOfA, http.MethodDelete, path, ""),
		"by the partner above it": as(callerOf(orgPartner, tenancy.OrgScopeSubtree), http.MethodDelete, path, ""),
	} {
		rr := inSpec(t, r, req)
		require.Equal(t, http.StatusForbidden, rr.Code, "%s: %s", name, rr.Body.String())
		assert.JSONEq(t, suspendedBody, rr.Body.String(), name)
	}
	// a caller that may not reach the tenant does not learn that it is suspended
	rr := inSpec(t, r, as(callerOf(orgB, tenancy.OrgScopeSelf), http.MethodDelete, path, ""))
	require.Equal(t, http.StatusNotFound, rr.Code, rr.Body.String())

	for _, target := range []string{"/tariffs", path, path + "/versions", path + "/versions/1", path + "/ocpi"} {
		rr := inSpec(t, r, as(callerOfA, http.MethodGet, target, ""))
		require.Equal(t, http.StatusOK, rr.Code, "%s: %s", target, rr.Body.String())
	}
	stored := m.storedTariff(t, created.Id)
	assert.Equal(t, "Parking", stored.Name)
	assert.Equal(t, 1, stored.CurrentVersion)
	assert.Nil(t, stored.DeletedAt)
	assert.Empty(t, fixture.Take(t))
}

// The list of the tariffs: its filters and its pages.
func TestListTariffs(t *testing.T) {
	m := newMultiTenant(t)
	m.addParties(t)
	r := m.router(t)
	callerOfA := callerOf(orgA, tenancy.OrgScopeSelf)

	createTariffThroughApi(t, r, callerOfA, partyOfA, "Day", set("ocpiId", "DAY-1"), set("type", "REGULAR"))
	createTariffThroughApi(t, r, callerOfA, partyOfA, "Night", set("ocpiId", "NIGHT-1"), set("type", "REGULAR"))
	createTariffThroughApi(t, r, callerOfA, partyOfA, "Card payment", set("ocpiId", "ADHOC-1"), set("type", "AD_HOC_PAYMENT"))
	createTariffThroughApi(t, r, callerOfA, secondPartyOfA, "Daylight 100%_off", set("ocpiId", "FREE"))
	gone := createTariffThroughApi(t, r, callerOfA, partyOfA, "Day of the past", set("type", "REGULAR"))
	rr := inSpec(t, r, as(callerOfA, http.MethodDelete, "/tariffs/"+gone.Id, ""))
	require.Equal(t, http.StatusNoContent, rr.Code, rr.Body.String())
	createTariffThroughApi(t, r, callerOf(orgB, tenancy.OrgScopeSelf), partyOfB, "Day of B", set("type", "REGULAR"))

	list := func(t *testing.T, query string) api.TariffPage {
		t.Helper()
		rr := inSpec(t, r, as(callerOfA, http.MethodGet, "/tariffs"+query, ""))
		require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
		return decode[api.TariffPage](t, rr)
	}
	for query, want := range map[string][]string{
		"":                                   {"Day", "Night", "Card payment", "Daylight 100%_off"},
		"?includeDeleted=true":               {"Day", "Night", "Card payment", "Daylight 100%_off", "Day of the past"},
		"?includeDeleted=false":              {"Day", "Night", "Card payment", "Daylight 100%_off"},
		"?partyRef=cpo-a":                    {"Day", "Night", "Card payment"},
		"?partyRef=cpo-a2":                   {"Daylight 100%_off"},
		"?partyRef=cpo-b":                    {},
		"?type=REGULAR":                      {"Day", "Night"},
		"?type=AD_HOC_PAYMENT":               {"Card payment"},
		"?type=PROFILE_GREEN":                {},
		"?q=day":                             {"Day", "Daylight 100%_off"},
		"?q=DAY&includeDeleted=true":         {"Day", "Daylight 100%_off", "Day of the past"},
		"?q=adhoc":                           {"Card payment"},
		"?q=night-1":                         {"Night"},
		"?q=100%25_":                         {"Daylight 100%_off"},
		"?q=%25":                             {"Daylight 100%_off"},
		"?q=_":                               {"Daylight 100%_off"},
		"?q=day&type=REGULAR&partyRef=cpo-a": {"Day"},
		"?q=nothing":                         {},
	} {
		assert.ElementsMatch(t, want, tariffNames(list(t, query)), "query %q", query)
	}

	t.Run("pages", func(t *testing.T) {
		var names []string
		query := "?limit=2&includeDeleted=true"
		for pages := 1; ; pages++ {
			page := list(t, query)
			names = append(names, tariffNames(page)...)
			if page.NextCursor == nil {
				assert.Equal(t, 3, pages)
				break
			}
			assert.Len(t, page.Items, 2)
			query = "?limit=2&includeDeleted=true&cursor=" + *page.NextCursor
		}
		assert.Equal(t, []string{"Day", "Night", "Card payment", "Daylight 100%_off", "Day of the past"}, names, "ordered by id, which is the order of creation")
		assert.Len(t, list(t, "?limit=200").Items, 4)
	})

	t.Run("parameters that cannot be", func(t *testing.T) {
		for _, query := range []string{"?limit=0", "?limit=201", "?limit=many", "?cursor=not-a-cursor", "?type=SPECIAL", "?includeDeleted=perhaps"} {
			rr := serve(r, as(callerOfA, http.MethodGet, "/tariffs"+query, ""))
			require.Equal(t, http.StatusBadRequest, rr.Code, "%s: %s", query, rr.Body.String())
		}
	})
}

// The OCPI Tariff of a tariff: its current version, with the grace periods as OCPI can
// say them.
func TestTariffOcpi(t *testing.T) {
	m := newMultiTenant(t)
	r := m.router(t)
	callerOfA := callerOf(orgA, tenancy.OrgScopeSelf)
	created := createTariffThroughApi(t, r, callerOfA, partyOfA, "Parking", set("ocpiId", "PARKING-1"), set("type", "REGULAR"),
		elements(t, `[{"priceComponents": [
			{"type": "ENERGY", "price": 0.3, "vat": 21, "stepSize": 1},
			{"type": "TIME", "vat": 21, "stepSize": 300, "gracePeriodS": 600, "pricePerStep": 0.1},
			{"type": "PARKING_TIME", "vat": 21, "stepSize": 900, "gracePeriodS": 1800, "pricePerStep": 0.5}
		]}]`))
	path := "/tariffs/" + created.Id + "/ocpi"
	lastUpdated := m.clock.Now().UTC().Format(time.RFC3339)

	rr := inSpec(t, r, as(callerOfA, http.MethodGet, path, ""))
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	assert.JSONEq(t, `{
		"country_code": "BE",
		"party_id": "AAA",
		"id": "PARKING-1",
		"currency": "EUR",
		"type": "REGULAR",
		"tariff_alt_text": [{"language": "en", "text": "The first 30 minutes of idle time after charging are free."}],
		"elements": [
			{"price_components": [
				{"type": "ENERGY", "price": 0.3, "vat": 21, "step_size": 1},
				{"type": "PARKING_TIME", "price": 2, "vat": 21, "step_size": 900}
			]},
			{"price_components": [{"type": "TIME", "price": 1.2, "vat": 21, "step_size": 300}], "restrictions": {"min_duration": 600}}
		],
		"last_updated": "`+lastUpdated+`"
	}`, rr.Body.String())

	t.Run("the current version", func(t *testing.T) {
		m.clock.SetTime(m.clock.Now().Add(time.Hour))
		version := tariffDoc(t, "", "", elements(t, `[{"priceComponents": [{"type": "ENERGY", "price": 0.35}]}]`))
		rr := inSpec(t, r, ifMatch(as(callerOfA, http.MethodPut, "/tariffs/"+created.Id, version), `"1"`))
		require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())

		rr = inSpec(t, r, as(callerOfA, http.MethodGet, path, ""))
		require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
		assert.JSONEq(t, `{
			"country_code": "BE", "party_id": "AAA", "id": "PARKING-1", "currency": "EUR",
			"elements": [{"price_components": [{"type": "ENERGY", "price": 0.35, "step_size": 1}]}],
			"last_updated": "`+m.clock.Now().UTC().Format(time.RFC3339)+`"
		}`, rr.Body.String())
	})

	t.Run("a party that the tenant does not have any more", func(t *testing.T) {
		ctx := context.Background()
		tenant, err := m.engine.GetTenant(ctx, orgA)
		require.NoError(t, err)
		tenant.Parties = nil
		require.NoError(t, m.engine.PutTenant(ctx, tenant))

		rr := inSpec(t, r, as(callerOfA, http.MethodGet, path, ""))
		require.Equal(t, http.StatusConflict, rr.Code, rr.Body.String())
		assert.JSONEq(t, `{"status":"Conflict","error":"unknown_party: the party of the tariff is not a party of its tenant"}`, rr.Body.String())
	})
}

// The connectors of the OCPI Location of a location name the OCPI ids of their tariffs:
// the tariff of the connector, then its ad hoc tariff.
func TestAssetLocationOcpiNamesTheTariffs(t *testing.T) {
	ctx := context.Background()
	m := newMultiTenant(t)
	r := m.router(t)
	callerOfA := callerOf(orgA, tenancy.OrgScopeSelf)
	ofA := m.assetsOf(t, orgA, stationOfA)
	regular := createTariffThroughApi(t, r, callerOfA, partyOfA, "Regular", set("ocpiId", "REGULAR-1"))
	adHoc := createTariffThroughApi(t, r, callerOfA, partyOfA, "Ad hoc", set("ocpiId", "ADHOC-1"), set("type", "AD_HOC_PAYMENT"))

	tariffIds := func(t *testing.T) [][]string {
		t.Helper()
		rr := inSpec(t, r, as(callerOfA, http.MethodGet, ofA.locationPath()+"/ocpi", ""))
		require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
		var rendered struct {
			Evses []struct {
				Connectors []struct {
					TariffIds []string `json:"tariff_ids"`
				} `json:"connectors"`
			} `json:"evses"`
		}
		require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &rendered))
		require.Len(t, rendered.Evses, 1)
		var ids [][]string
		for _, connector := range rendered.Evses[0].Connectors {
			ids = append(ids, connector.TariffIds)
		}
		return ids
	}
	assert.Equal(t, [][]string{nil, nil}, tariffIds(t), "connectors without tariffs have no tariff_ids")

	first := connectorInput(1)
	first.TariffRef, first.AdhocTariffRef = &regular.Id, &adHoc.Id
	rr := inSpec(t, r, as(callerOfA, http.MethodPut, ofA.evsePath()+"/connectors/"+ofA.evse.Connectors[0].Id, jsonBody(t, first)))
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	second := connectorInput(2)
	second.AdhocTariffRef = &adHoc.Id
	rr = inSpec(t, r, as(callerOfA, http.MethodPut, ofA.connectorPath(), jsonBody(t, second)))
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	assert.Equal(t, [][]string{{"REGULAR-1", "ADHOC-1"}, {"ADHOC-1"}}, tariffIds(t))

	// the default tariff of the location is not a tariff of a connector
	loc, err := m.engine.LookupAssetLocation(ctx, ofA.location.Id)
	require.NoError(t, err)
	loc.DefaultTariffRef = &regular.Id
	require.NoError(t, m.engine.UpdateAssetLocation(ctx, loc))
	assert.Equal(t, [][]string{{"REGULAR-1", "ADHOC-1"}, {"ADHOC-1"}}, tariffIds(t))
}

// noTariffs is a store that keeps no tariffs and no token groups, like the Firestore
// store.
type noTariffs struct {
	store.Engine
}

func (noTariffs) CreateTariff(context.Context, *store.Tariff, *store.TariffVersion) error {
	return store.ErrNotImplemented
}

func (noTariffs) LookupTariff(context.Context, string) (*store.Tariff, error) {
	return nil, store.ErrNotImplemented
}

func (noTariffs) ListTariffs(context.Context, store.TariffFilter) ([]*store.Tariff, string, error) {
	return nil, "", store.ErrNotImplemented
}

func (noTariffs) CreateTokenGroup(context.Context, *store.TokenGroup) error {
	return store.ErrNotImplemented
}

func (noTariffs) LookupTokenGroup(context.Context, string) (*store.TokenGroup, error) {
	return nil, store.ErrNotImplemented
}

func (noTariffs) ListTokenGroups(context.Context, []string, store.PageRequest) ([]*store.TokenGroup, string, error) {
	return nil, "", store.ErrNotImplemented
}

// withoutTariffs returns the router of the API server of m on a store that keeps no
// tariffs and no token groups.
func (m *multiTenant) withoutTariffs(t *testing.T) http.Handler {
	t.Helper()
	domainEvents := &events.OutboxEmitter{Store: m.engine, Orgs: m.scoper.Resolver, Clock: m.clock, Product: events.Product}
	srv, err := api.NewServer(noTariffs{m.engine}, m.clock, nil, domainEvents, api.WithScoper(m.scoper))
	require.NoError(t, err)
	return routerOf(t, srv, m.scoper, func(r *http.Request) *tenancy.Principal {
		p, _ := tenancy.FromContext(r.Context())
		return p
	})
}

// A manager whose storage engine keeps no tariffs says so.
func TestTariffsWithoutATariffStore(t *testing.T) {
	m := newMultiTenant(t)
	r := m.withoutTariffs(t)
	callerOfA := callerOf(orgA, tenancy.OrgScopeSelf)
	path := "/tariffs/" + unknownTariffId

	for name, req := range map[string]*http.Request{
		"list":        as(callerOfA, http.MethodGet, "/tariffs", ""),
		"create":      as(callerOfA, http.MethodPost, "/tariffs", tariffDoc(t, partyOfA, "Parking")),
		"read":        as(callerOfA, http.MethodGet, path, ""),
		"new version": ifMatch(as(callerOfA, http.MethodPut, path, tariffDoc(t, "", "")), `"1"`),
		"rename":      as(callerOfA, http.MethodPatch, path, `{"name":"Renamed"}`),
		"delete":      as(callerOfA, http.MethodDelete, path, ""),
		"versions":    as(callerOfA, http.MethodGet, path+"/versions", ""),
		"a version":   as(callerOfA, http.MethodGet, path+"/versions/1", ""),
		"as OCPI":     as(callerOfA, http.MethodGet, path+"/ocpi", ""),
	} {
		rr := inSpec(t, r, req)
		require.Equal(t, http.StatusNotImplemented, rr.Code, "%s: %s", name, rr.Body.String())
		assert.JSONEq(t, `{"status":"Not Implemented","error":"the storage engine of the manager does not keep tariffs"}`, rr.Body.String(), name)
	}
}

// The requests of the tariff operations as the specification describes them: a request
// that it allows passes the validation of the requests, and one that it does not allow
// is refused before the operation runs.
func TestTariffRequestsMatchTheSpec(t *testing.T) {
	m := newMultiTenant(t)
	caller := callerOf(orgA, tenancy.OrgScopeSelf)
	domainEvents := &events.OutboxEmitter{Store: m.engine, Orgs: m.scoper.Resolver, Clock: m.clock, Product: events.Product}
	srv, err := api.NewServer(m.engine, m.clock, nil, domainEvents, api.WithScoper(m.scoper))
	require.NoError(t, err)
	r := routerOf(t, srv, m.scoper, func(*http.Request) *tenancy.Principal { return caller })

	rr := inSpec(t, r, as(nil, http.MethodPost, "/tariffs", tariffDoc(t, partyOfA, "Parking")))
	require.Equal(t, http.StatusCreated, rr.Code, rr.Body.String())
	path := "/tariffs/" + decode[api.Tariff](t, rr).Id

	for name, req := range map[string]*http.Request{
		"no elements":            as(nil, http.MethodPost, "/tariffs", tariffDoc(t, partyOfA, "N", set("elements", []any{}))),
		"no currency":            as(nil, http.MethodPost, "/tariffs", tariffDoc(t, partyOfA, "N", func(doc map[string]any) { delete(doc, "currency") })),
		"no name":                as(nil, http.MethodPost, "/tariffs", tariffDoc(t, partyOfA, "N", func(doc map[string]any) { delete(doc, "name") })),
		"no party":               as(nil, http.MethodPost, "/tariffs", tariffDoc(t, partyOfA, "N", func(doc map[string]any) { delete(doc, "partyRef") })),
		"a currency in letters":  as(nil, http.MethodPost, "/tariffs", tariffDoc(t, partyOfA, "N", set("currency", "eur"))),
		"an unknown type":        as(nil, http.MethodPost, "/tariffs", tariffDoc(t, partyOfA, "N", set("type", "SPECIAL"))),
		"a negative price":       as(nil, http.MethodPost, "/tariffs", tariffDoc(t, partyOfA, "N", elements(t, `[{"priceComponents": [{"type": "ENERGY", "price": -1}]}]`))),
		"a price as text":        as(nil, http.MethodPost, "/tariffs", tariffDoc(t, partyOfA, "N", elements(t, `[{"priceComponents": [{"type": "ENERGY", "price": "0.30"}]}]`))),
		"a component of no type": as(nil, http.MethodPost, "/tariffs", tariffDoc(t, partyOfA, "N", elements(t, `[{"priceComponents": [{"price": 1}]}]`))),
		"a time of 25 hours":     as(nil, http.MethodPost, "/tariffs", tariffDoc(t, partyOfA, "N", elements(t, `[{"priceComponents": [{"type": "ENERGY", "price": 1}], "restrictions": {"startTime": "25:00"}}]`))),
		"half a minimum price":   as(nil, http.MethodPost, "/tariffs", tariffDoc(t, partyOfA, "N", set("minPrice", map[string]any{"exclVat": 1}))),
		"a version of nothing":   ifMatch(as(nil, http.MethodPut, path, `{}`), `"1"`),
		"a name that is no text": as(nil, http.MethodPatch, path, `{"name":7}`),
		"an empty name":          as(nil, http.MethodPatch, path, `{"name":""}`),
	} {
		assert.True(t, breaksSpec(t, req), name)
		rr := serve(r, req)
		require.Equal(t, http.StatusBadRequest, rr.Code, "%s: %s", name, rr.Body.String())
	}

	rr = inSpec(t, r, ifMatch(as(nil, http.MethodPut, path, tariffDoc(t, "", "")), `"1"`))
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	rr = inSpec(t, r, as(nil, http.MethodPut, path, tariffDoc(t, "", "")))
	require.Equal(t, http.StatusPreconditionRequired, rr.Code, "the specification lets a request without If-Match through to the operation: %s", rr.Body.String())
	rr = inSpec(t, r, as(nil, http.MethodPatch, path, `{"name":"Renamed"}`))
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	for _, target := range []string{"/tariffs", path, path + "/versions", path + "/versions/2", path + "/ocpi"} {
		rr = inSpec(t, r, as(nil, http.MethodGet, target, ""))
		require.Equal(t, http.StatusOK, rr.Code, "%s: %s", target, rr.Body.String())
	}
	rr = inSpec(t, r, as(nil, http.MethodDelete, path, ""))
	require.Equal(t, http.StatusNoContent, rr.Code, rr.Body.String())
}
