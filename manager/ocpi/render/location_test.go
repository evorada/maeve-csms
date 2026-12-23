// SPDX-License-Identifier: Apache-2.0

package render_test

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/santhosh-tekuri/jsonschema"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	clockTest "k8s.io/utils/clock/testing"

	"github.com/thoughtworks/maeve-csms/manager/ocpi/render"
	"github.com/thoughtworks/maeve-csms/manager/ocpi/v221"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/store/inmemory"
)

const (
	orgId      = "0193b2c4-0000-7000-8000-000000000001"
	stationKey = "acme01.CP001"
)

var now = time.Date(2026, 12, 22, 9, 0, 0, 0, time.UTC)

func ptr[T any](v T) *T { return &v }

func latest(a, b time.Time) time.Time {
	if b.After(a) {
		return b
	}
	return a
}

// validate checks a rendered object against a definition of the location schema.
func validate(t *testing.T, definition string, v any) {
	t.Helper()
	validateIn(t, "location.schema.json", definition, v)
}

// validateIn checks a rendered object against a definition of a schema of
// ../v221/testdata/schemas.
func validateIn(t *testing.T, file, definition string, v any) {
	t.Helper()
	doc, err := json.Marshal(v)
	require.NoError(t, err)
	raw, err := os.ReadFile(filepath.Join("..", "v221", "testdata", "schemas", file))
	require.NoError(t, err)
	compiler := jsonschema.NewCompiler()
	compiler.Draft = jsonschema.Draft7
	require.NoError(t, compiler.AddResource(file, bytes.NewReader(raw)))
	schema, err := compiler.Compile(file + "#/definitions/" + definition)
	require.NoError(t, err)
	value, err := jsonschema.DecodeJSON(bytes.NewReader(doc))
	require.NoError(t, err)
	assert.NoError(t, schema.ValidateInterface(value), "%s", doc)
}

type fixture struct {
	store    *inmemory.Store
	clock    *clockTest.FakePassiveClock
	renderer *render.LocationRenderer
	party    *store.OcpiTenantParty
	conn     *store.OcpiConnection
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	clk := clockTest.NewFakePassiveClock(now)
	s := inmemory.NewStore(clk)
	require.NoError(t, s.SetChargeStationAuth(context.Background(), stationKey,
		&store.ChargeStationAuth{SecurityProfile: store.TLSWithBasicAuth, OrgId: orgId}))
	party := &store.OcpiTenantParty{Id: "party-a", OrgId: orgId, CountryCode: "ES", PartyId: "XMP",
		BusinessDetails: store.OcpiBusinessDetails{Name: "Example Charging", Website: ptr("https://cpo.example.com")},
		Status:          store.OcpiTenantPartyStatusActive}
	require.NoError(t, s.SyncOcpiTenantParties(context.Background(), orgId, []*store.OcpiTenantParty{party}))
	return &fixture{
		store:    s,
		clock:    clk,
		renderer: &render.LocationRenderer{Assets: s, Index: s, Status: s, Stations: s},
		party:    party,
		conn:     &store.OcpiConnection{Id: "00000000-0000-4000-8000-000000000001", Kind: store.OcpiConnectionKindDirect},
	}
}

// statusUpdatedAt is when the store took the status of the connector, to the second.
func (f *fixture) statusUpdatedAt(t *testing.T, ocppEvseId, connectorId int) time.Time {
	t.Helper()
	status, err := f.store.GetEvseConnectorStatus(context.Background(), stationKey, ocppEvseId, connectorId)
	require.NoError(t, err)
	return status.UpdatedAt.UTC().Truncate(time.Second)
}

func (f *fixture) location(t *testing.T, change func(*store.AssetLocation)) *store.AssetLocation {
	t.Helper()
	loc := &store.AssetLocation{OrgId: orgId, PartyRef: "party-a", OcpiId: "LOC-1", Name: ptr("Depot North"),
		Address: "Example Street 12", City: "Exampletown", PostalCode: ptr("12345"), State: ptr("Example State"),
		Country: "ESP", Latitude: "40.4167", Longitude: "-3.70379", TimeZone: "Europe/Madrid",
		ParkingType: ptr("PARKING_LOT"), Publish: true, Facilities: []string{"CAFE", "WIFI"}, ChargingWhenClosed: ptr(true),
		OpeningTimes: &store.OpeningTimes{
			RegularHours:        []store.RegularHours{{Weekday: 1, PeriodBegin: "07:00", PeriodEnd: "22:00"}},
			ExceptionalClosings: []store.ExceptionalPeriod{{PeriodBegin: now, PeriodEnd: now.Add(24 * time.Hour)}},
		}}
	if change != nil {
		change(loc)
	}
	require.NoError(t, f.store.CreateAssetLocation(context.Background(), loc))
	return loc
}

func (f *fixture) evse(t *testing.T, loc *store.AssetLocation, ocppEvseId int, connectors ...int) *store.AssetEvse {
	t.Helper()
	evse := &store.AssetEvse{OrgId: orgId, LocationId: loc.Id, StationKey: stationKey, OcppEvseId: ocppEvseId,
		EvseId: ptr("ES*XMP*E1*" + string(rune('0'+ocppEvseId))), PhysicalReference: ptr("P1")}
	for _, id := range connectors {
		evse.Connectors = append(evse.Connectors, &store.AssetConnector{OcppConnectorId: id, Standard: "IEC_62196_T2",
			Format: "SOCKET", PowerType: "AC_3_PHASE", MaxVoltage: 400, MaxAmperage: 32, MaxElectricPower: ptr(int32(22000))})
	}
	require.NoError(t, f.store.CreateAssetEvse(context.Background(), evse))
	return evse
}

func (f *fixture) status(t *testing.T, ocppEvseId, connectorId int, status store.ConnectorStatusType, at time.Time) {
	t.Helper()
	f.clock.SetTime(at)
	require.NoError(t, f.store.SetConnectorStatus(context.Background(), stationKey, connectorId,
		&store.ConnectorStatus{EvseId: ocppEvseId, ConnectorId: connectorId, Status: status, Timestamp: &at}))
	f.clock.SetTime(now)
}

func (f *fixture) connected(t *testing.T, connected bool) {
	t.Helper()
	require.NoError(t, f.store.SetChargeStationStatus(context.Background(), stationKey, &store.ChargeStationStatus{Connected: connected}))
}

func TestLocationMapping(t *testing.T) {
	f := newFixture(t)
	loc := f.location(t, nil)
	evse := f.evse(t, loc, 1, 1, 2)
	f.connected(t, true)
	f.status(t, 1, 1, store.ConnectorStatusAvailable, now.Add(time.Minute))

	out, err := f.renderer.Location(context.Background(), f.party, f.conn, loc)
	require.NoError(t, err)
	validate(t, "Location", out)

	assert.Equal(t, "ES", out.CountryCode)
	assert.Equal(t, "XMP", out.PartyId)
	assert.Equal(t, "LOC-1", out.Id, "the OCPI id of the location")
	assert.True(t, out.Publish)
	assert.Equal(t, "Depot North", *out.Name)
	assert.Equal(t, "ESP", out.Country)
	assert.Equal(t, v221.GeoLocation{Latitude: "40.416700", Longitude: "-3.703790"}, out.Coordinates, "6 decimals")
	assert.Equal(t, v221.ParkingType("PARKING_LOT"), *out.ParkingType)
	assert.Equal(t, []v221.Facility{"CAFE", "WIFI"}, out.Facilities)
	assert.Equal(t, "Europe/Madrid", out.TimeZone)
	assert.Equal(t, &v221.Hours{
		RegularHours:        []v221.RegularHours{{Weekday: 1, PeriodBegin: "07:00", PeriodEnd: "22:00"}},
		ExceptionalClosings: []v221.ExceptionalPeriod{{PeriodBegin: v221.DateTime{Time: now}, PeriodEnd: v221.DateTime{Time: now.Add(24 * time.Hour)}}},
	}, out.OpeningTimes)
	assert.Equal(t, ptr(true), out.ChargingWhenClosed)
	assert.Equal(t, &v221.BusinessDetails{Name: "Example Charging", Website: "https://cpo.example.com"}, out.Operator)

	require.Len(t, out.Evses, 1)
	e := out.Evses[0]
	assert.Equal(t, evse.Id, e.Uid)
	assert.Equal(t, evse.EvseId, e.EvseId)
	assert.Equal(t, v221.StatusAvailable, e.Status)
	assert.Equal(t, []v221.Capability{"REMOTE_START_STOP_CAPABLE", "UNLOCK_CAPABLE"}, e.Capabilities)
	assert.Equal(t, ptr("P1"), e.PhysicalReference)
	require.Len(t, e.Connectors, 2)
	assert.Equal(t, v221.Connector{Id: "1", Standard: "IEC_62196_T2", Format: "SOCKET", PowerType: "AC_3_PHASE",
		MaxVoltage: 400, MaxAmperage: 32, MaxElectricPower: ptr(22000), LastUpdated: v221.DateTime{Time: now}}, e.Connectors[0])
	assert.Nil(t, e.Connectors[0].TariffIds, "no tariff ids before Task 12.5")
	assert.Equal(t, f.statusUpdatedAt(t, 1, 1), e.LastUpdated.Time, "the status is the latest change of the EVSE")
	assert.Equal(t, e.LastUpdated, out.LastUpdated, "and of the location")
}

func TestLocationLastUpdatedIsTheLatestChange(t *testing.T) {
	f := newFixture(t)
	loc := f.location(t, nil)
	f.evse(t, loc, 1, 1)
	ctx := context.Background()

	out, err := f.renderer.Location(ctx, f.party, f.conn, loc)
	require.NoError(t, err)
	assert.Equal(t, now, out.LastUpdated.Time)

	require.NoError(t, f.store.TouchOcpiLocation(ctx, &store.OcpiLocationIndexEntry{LocationId: loc.Id, OrgId: orgId,
		PartyRef: "party-a", Publish: true, LastUpdated: now.Add(2 * time.Hour)}))
	out, err = f.renderer.Location(ctx, f.party, f.conn, loc)
	require.NoError(t, err)
	assert.Equal(t, now.Add(2*time.Hour), out.LastUpdated.Time, "the index entry")

	f.status(t, 1, 1, store.ConnectorStatusCharging, now.Add(3*time.Hour))
	out, err = f.renderer.Location(ctx, f.party, f.conn, loc)
	require.NoError(t, err)
	assert.Equal(t, latest(now.Add(2*time.Hour), f.statusUpdatedAt(t, 1, 1)), out.LastUpdated.Time, "a status of a connector")
}

func TestLocationWithoutTimeZoneOrOpeningTimes(t *testing.T) {
	f := newFixture(t)
	loc := f.location(t, func(loc *store.AssetLocation) {
		loc.TimeZone, loc.OpeningTimes, loc.Name, loc.ParkingType = "", nil, nil, nil
	})
	out, err := f.renderer.Location(context.Background(), f.party, f.conn, loc)
	require.NoError(t, err)
	validate(t, "Location", out)
	assert.Equal(t, "UTC", out.TimeZone)
	assert.Equal(t, &v221.Hours{TwentyFourSeven: true}, out.OpeningTimes)
	assert.Equal(t, []v221.EVSE{}, out.Evses)
}

func TestDeletedEvsesAreRemoved(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	loc := f.location(t, nil)
	gone := f.evse(t, loc, 1, 1)
	kept := f.evse(t, loc, 2, 1)
	empty := f.evse(t, loc, 3) // without a connector: OCPI needs one
	f.connected(t, true)
	f.status(t, 2, 1, store.ConnectorStatusAvailable, now)
	require.NoError(t, f.store.DeleteAssetEvse(ctx, gone.Id))

	out, err := f.renderer.Location(ctx, f.party, f.conn, loc)
	require.NoError(t, err)
	validate(t, "Location", out)
	require.Len(t, out.Evses, 2)
	assert.Equal(t, gone.Id, out.Evses[0].Uid)
	assert.Equal(t, v221.StatusRemoved, out.Evses[0].Status)
	assert.Equal(t, v221.StatusAvailable, out.Evses[1].Status)

	require.NoError(t, f.store.DeleteAssetEvse(ctx, kept.Id))
	require.NoError(t, f.store.DeleteAssetEvse(ctx, empty.Id))
	require.NoError(t, f.store.DeleteAssetLocation(ctx, loc.Id))
	deleted, err := f.store.GetAssetLocation(ctx, loc.Id)
	require.NoError(t, err)
	out, err = f.renderer.Location(ctx, f.party, f.conn, deleted)
	require.NoError(t, err)
	for _, e := range out.Evses {
		assert.Equal(t, v221.StatusRemoved, e.Status)
	}
}

func TestEvseStatus(t *testing.T) {
	statuses := func(types ...store.ConnectorStatusType) []*store.ConnectorStatus {
		var out []*store.ConnectorStatus
		for i, s := range types {
			out = append(out, &store.ConnectorStatus{ConnectorId: i + 1, Status: s})
		}
		return out
	}
	for _, c := range []struct {
		name      string
		statuses  []*store.ConnectorStatus
		connected bool
		state     store.StationState
		deleted   bool
		want      v221.Status
	}{
		{"deleted", statuses(store.ConnectorStatusAvailable), true, store.StationStateActive, true, v221.StatusRemoved},
		{"decommissioned", statuses(store.ConnectorStatusAvailable), true, store.StationStateDecommissioned, false, v221.StatusRemoved},
		{"pending", statuses(store.ConnectorStatusAvailable), true, store.StationStatePending, false, v221.StatusPlanned},
		{"not connected", statuses(store.ConnectorStatusAvailable), false, store.StationStateActive, false, v221.StatusUnknown},
		{"no status", nil, true, store.StationStateActive, false, v221.StatusUnknown},
		{"preparing", statuses(store.ConnectorStatusPreparing), true, store.StationStateActive, false, v221.StatusCharging},
		{"charging", statuses(store.ConnectorStatusCharging), true, store.StationStateActive, false, v221.StatusCharging},
		{"suspended EV", statuses(store.ConnectorStatusSuspendedEV), true, store.StationStateActive, false, v221.StatusCharging},
		{"suspended EVSE", statuses(store.ConnectorStatusSuspendedEVSE), true, store.StationStateActive, false, v221.StatusCharging},
		{"finishing", statuses(store.ConnectorStatusFinishing), true, store.StationStateActive, false, v221.StatusCharging},
		{"occupied", statuses(store.ConnectorStatusOccupied), true, store.StationStateActive, false, v221.StatusCharging},
		{"reserved", statuses(store.ConnectorStatusReserved), true, store.StationStateActive, false, v221.StatusReserved},
		{"available", statuses(store.ConnectorStatusAvailable), true, store.StationStateActive, false, v221.StatusAvailable},
		{"faulted", statuses(store.ConnectorStatusFaulted), true, store.StationStateActive, false, v221.StatusOutOfOrder},
		{"unavailable", statuses(store.ConnectorStatusUnavailable), true, store.StationStateActive, false, v221.StatusInoperative},
		{"one in use wins", statuses(store.ConnectorStatusUnavailable, store.ConnectorStatusOccupied), true, store.StationStateActive, false, v221.StatusCharging},
		{"reserved before available", statuses(store.ConnectorStatusAvailable, store.ConnectorStatusReserved), true, store.StationStateActive, false, v221.StatusReserved},
		{"one available", statuses(store.ConnectorStatusFaulted, store.ConnectorStatusAvailable), true, store.StationStateActive, false, v221.StatusAvailable},
		{"all faulted", statuses(store.ConnectorStatusFaulted, store.ConnectorStatusFaulted), true, store.StationStateActive, false, v221.StatusOutOfOrder},
		{"mixed faults", statuses(store.ConnectorStatusFaulted, store.ConnectorStatusUnavailable), true, store.StationStateActive, false, v221.StatusInoperative},
	} {
		assert.Equal(t, c.want, render.EvseStatus(c.statuses, c.connected, c.state, c.deleted), c.name)
	}
}

func TestEvseOfAStation(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	loc := f.location(t, nil)
	evse := f.evse(t, loc, 1, 1, 2)

	render1 := func() *v221.EVSE {
		t.Helper()
		out, err := f.renderer.Evse(ctx, f.conn, loc, evse)
		require.NoError(t, err)
		validate(t, "EVSE", out)
		return out
	}
	assert.Equal(t, v221.StatusUnknown, render1().Status, "no status and not connected")
	f.connected(t, true)
	f.status(t, 1, 1, store.ConnectorStatusUnavailable, now)
	f.status(t, 1, 2, store.ConnectorStatusCharging, now)
	f.status(t, 2, 1, store.ConnectorStatusFaulted, now) // another EVSE of the station
	assert.Equal(t, v221.StatusCharging, render1().Status, "the connectors of the EVSE together")
	f.connected(t, false)
	assert.Equal(t, v221.StatusUnknown, render1().Status, "a station that is not connected")

	evse.Status = store.AssetEvseStatusPlanned
	f.connected(t, true)
	assert.Equal(t, v221.StatusPlanned, render1().Status, "an EVSE that is planned")
	require.NoError(t, f.store.DecommissionChargeStation(ctx, stationKey, nil))
	assert.Equal(t, v221.StatusRemoved, render1().Status, "a decommissioned station")
}

func TestVisible(t *testing.T) {
	published := &store.AssetLocation{Publish: true}
	unpublished := &store.AssetLocation{Publish: false}
	for _, kind := range []store.OcpiConnectionKind{store.OcpiConnectionKindDirect, store.OcpiConnectionKindHub} {
		conn := &store.OcpiConnection{Kind: kind}
		assert.True(t, render.Visible(conn, published), kind)
		assert.False(t, render.Visible(conn, unpublished), kind)
	}
	internal := &store.OcpiConnection{Kind: store.OcpiConnectionKindInternal}
	assert.True(t, render.Visible(internal, published))
	assert.True(t, render.Visible(internal, unpublished))
}

func TestTariffIdsComeFromTheHook(t *testing.T) {
	f := newFixture(t)
	f.renderer.TariffIDs = func(_ context.Context, conn *store.OcpiConnection, c *store.AssetConnector) []string {
		return []string{conn.Id[:8] + "-" + c.OcpiId}
	}
	out := f.renderer.Connector(context.Background(), f.conn, &store.AssetConnector{OcpiId: "1", UpdatedAt: now})
	assert.Equal(t, []string{"00000000-1"}, out.TariffIds)
}

// emspLocation is the location DTO of a typical eMSP: the fields that such a receiver
// requires, as pointers, so that a missing one shows.
type emspLocation struct {
	CountryCode *string `json:"country_code"`
	PartyId     *string `json:"party_id"`
	Id          *string `json:"id"`
	Address     *string `json:"address"`
	City        *string `json:"city"`
	Country     *string `json:"country"`
	Coordinates *struct {
		Latitude  *string `json:"latitude"`
		Longitude *string `json:"longitude"`
	} `json:"coordinates"`
	TimeZone *string `json:"time_zone"`
	Evses    []struct {
		Uid        *string `json:"uid"`
		Status     *string `json:"status"`
		Connectors []struct {
			Id        *string `json:"id"`
			Standard  *string `json:"standard"`
			Format    *string `json:"format"`
			PowerType *string `json:"power_type"`
		} `json:"connectors"`
	} `json:"evses"`
	LastUpdated *time.Time `json:"last_updated"`
}

func TestRenderedLocationHasWhatATypicalEmspNeeds(t *testing.T) {
	f := newFixture(t)
	loc := f.location(t, nil)
	f.evse(t, loc, 1, 1)
	out, err := f.renderer.Location(context.Background(), f.party, f.conn, loc)
	require.NoError(t, err)
	body, err := json.Marshal(out)
	require.NoError(t, err)

	var dto emspLocation
	require.NoError(t, json.Unmarshal(body, &dto))
	for name, field := range map[string]any{"country_code": dto.CountryCode, "party_id": dto.PartyId, "id": dto.Id,
		"address": dto.Address, "city": dto.City, "country": dto.Country, "coordinates": dto.Coordinates,
		"time_zone": dto.TimeZone, "last_updated": dto.LastUpdated} {
		assert.NotNil(t, field, name)
	}
	require.NotNil(t, dto.Coordinates)
	assert.NotNil(t, dto.Coordinates.Latitude)
	assert.NotNil(t, dto.Coordinates.Longitude)
	require.Len(t, dto.Evses, 1)
	assert.NotNil(t, dto.Evses[0].Uid)
	assert.NotNil(t, dto.Evses[0].Status)
	require.Len(t, dto.Evses[0].Connectors, 1)
	c := dto.Evses[0].Connectors[0]
	for name, field := range map[string]*string{"id": c.Id, "standard": c.Standard, "format": c.Format, "power_type": c.PowerType} {
		assert.NotNil(t, field, name)
	}
}
