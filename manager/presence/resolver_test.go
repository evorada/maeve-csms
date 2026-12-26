// SPDX-License-Identifier: Apache-2.0

package presence_test

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	clockTest "k8s.io/utils/clock/testing"

	"github.com/thoughtworks/maeve-csms/manager/assets"
	"github.com/thoughtworks/maeve-csms/manager/presence"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/store/inmemory"
)

const resolvedStation = "k.CS"

// registry is a registry of charge stations over a map.
type registry struct {
	store.ChargeStationRegistryStore
	records map[string]*store.ChargeStation
	err     error
}

func (r *registry) LookupChargeStation(_ context.Context, stationKey string) (*store.ChargeStation, error) {
	if r.err != nil {
		return nil, r.err
	}
	return r.records[stationKey], nil
}

// activeStation is a registry with the station of the tests, active and owned by org A.
func activeStation() *registry {
	return &registry{records: map[string]*store.ChargeStation{
		resolvedStation: {StationKey: resolvedStation, OrgId: orgA, State: store.StationStateActive},
	}}
}

// evseList is the asset model of the station of the tests; it counts its reads.
type evseList struct {
	evses []*store.AssetEvse
	err   error
	reads int
}

func (l *evseList) ListAssetEvsesForStation(_ context.Context, stationKey string) ([]*store.AssetEvse, error) {
	l.reads++
	if l.err != nil {
		return nil, l.err
	}
	if stationKey != resolvedStation {
		return nil, nil
	}
	return l.evses, nil
}

// statusList has the connectors of the station of the tests that reported a status; it
// counts its reads.
type statusList struct {
	connectorIds []int
	err          error
	reads        int
}

func (l *statusList) ListConnectorStatuses(_ context.Context, chargeStationId string) ([]*store.ConnectorStatus, error) {
	l.reads++
	if l.err != nil {
		return nil, l.err
	}
	statuses := make([]*store.ConnectorStatus, 0, len(l.connectorIds))
	for _, id := range l.connectorIds {
		statuses = append(statuses, &store.ConnectorStatus{ChargeStationId: chargeStationId, ConnectorId: id})
	}
	return statuses, nil
}

// evseStatusList has the connectors of EVSEs (EVSE id, connector id) of a 2.0.1 station
// that reported a status.
type evseStatusList struct {
	connectors [][2]int
}

func (l *evseStatusList) ListConnectorStatuses(_ context.Context, chargeStationId string) ([]*store.ConnectorStatus, error) {
	statuses := make([]*store.ConnectorStatus, 0, len(l.connectors))
	for _, c := range l.connectors {
		statuses = append(statuses, &store.ConnectorStatus{ChargeStationId: chargeStationId, EvseId: c[0], ConnectorId: c[1]})
	}
	return statuses, nil
}

// evse is an EVSE of the station of the tests with the connectors.
func evse(ocppEvseId int, status store.AssetEvseStatus, connectorIds ...int) *store.AssetEvse {
	e := &store.AssetEvse{OrgId: orgA, StationKey: resolvedStation, OcppEvseId: ocppEvseId, Status: status, Connectors: []*store.AssetConnector{}}
	for _, id := range connectorIds {
		e.Connectors = append(e.Connectors, &store.AssetConnector{OcppConnectorId: id})
	}
	return e
}

func ref(evseId, connectorId int, subjectKey string) store.ConnectorRef {
	return store.ConnectorRef{EvseId: evseId, ConnectorId: connectorId, SubjectKey: subjectKey}
}

func TestAssetResolverConnectors(t *testing.T) {
	tests := map[string]struct {
		evses []*store.AssetEvse
		want  []store.ConnectorRef
	}{
		"an OCPP 1.6 station: each connector is an EVSE with one connector": {
			evses: []*store.AssetEvse{
				evse(1, store.AssetEvseStatusActive, 1),
				evse(2, store.AssetEvseStatusActive, 1),
			},
			want: []store.ConnectorRef{ref(1, 1, "k.CS#1"), ref(2, 1, "k.CS#2")},
		},
		"an OCPP 2.0.1 station: an EVSE with two connectors and one with one": {
			evses: []*store.AssetEvse{
				evse(1, store.AssetEvseStatusActive, 1, 2),
				evse(2, store.AssetEvseStatusActive, 1),
			},
			want: []store.ConnectorRef{ref(1, 1, "k.CS#1.1"), ref(1, 2, "k.CS#1.2"), ref(2, 1, "k.CS#2")},
		},
		"a removed EVSE is left out, a planned one is not": {
			evses: []*store.AssetEvse{
				evse(1, store.AssetEvseStatusRemoved, 1, 2),
				evse(2, store.AssetEvseStatusPlanned, 1),
				evse(3, "", 1),
			},
			want: []store.ConnectorRef{ref(2, 1, "k.CS#2"), ref(3, 1, "k.CS#3")},
		},
		"an EVSE without a connector has none": {
			evses: []*store.AssetEvse{evse(1, store.AssetEvseStatusActive), evse(2, store.AssetEvseStatusActive, 1)},
			want:  []store.ConnectorRef{ref(2, 1, "k.CS#2")},
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			statuses := &statusList{connectorIds: []int{1, 2, 3, 4}}
			resolver := &presence.AssetResolver{Registry: activeStation(), Assets: &evseList{evses: tc.evses}, Status: statuses}

			orgId, connectors, ok, err := resolver.Resolve(context.Background(), resolvedStation)
			require.NoError(t, err)
			assert.True(t, ok)
			assert.Equal(t, orgA, orgId)
			assert.Equal(t, tc.want, connectors)
			assert.Zero(t, statuses.reads, "the asset model has the EVSEs of the station: what reported a status is not asked")

			// the keys are the ones of the inventory
			var want []string
			for _, e := range tc.evses {
				if e.Status == store.AssetEvseStatusRemoved {
					continue
				}
				for _, c := range e.Connectors {
					want = append(want, assets.ConnectorSubjectKey(e, c))
				}
			}
			var got []string
			for _, c := range connectors {
				got = append(got, c.SubjectKey)
			}
			assert.Equal(t, want, got)
		})
	}
}

func TestAssetResolverStationWhoseEvsesAreAllRemovedHasNoConnector(t *testing.T) {
	statuses := &statusList{connectorIds: []int{1, 2}}
	resolver := &presence.AssetResolver{
		Registry: activeStation(),
		Assets:   &evseList{evses: []*store.AssetEvse{evse(1, store.AssetEvseStatusRemoved, 1)}},
		Status:   statuses,
	}
	orgId, connectors, ok, err := resolver.Resolve(context.Background(), resolvedStation)
	require.NoError(t, err)
	assert.True(t, ok)
	assert.Equal(t, orgA, orgId)
	assert.Empty(t, connectors)
	assert.Zero(t, statuses.reads, "what was removed does not come back because it reports a status")
}

func TestAssetResolverFallsBackToTheConnectorsThatReportedAStatus(t *testing.T) {
	// the station as a whole (connector 0) is no connector
	statuses := &statusList{connectorIds: []int{2, 0, 1}}
	resolver := &presence.AssetResolver{Registry: activeStation(), Assets: &evseList{}, Status: statuses}

	orgId, connectors, ok, err := resolver.Resolve(context.Background(), resolvedStation)
	require.NoError(t, err)
	assert.True(t, ok)
	assert.Equal(t, orgA, orgId)
	assert.Equal(t, []store.ConnectorRef{ref(1, 1, "k.CS#1"), ref(2, 1, "k.CS#2")}, connectors,
		"as the asset model would have them: connector N is EVSE N with its one connector")
	for _, c := range connectors {
		modelled := evse(c.EvseId, store.AssetEvseStatusActive, 1)
		assert.Equal(t, assets.ConnectorSubjectKey(modelled, modelled.Connectors[0]), c.SubjectKey)
	}

	t.Run("the connectors of a 2.0.1 station keep their EVSE", func(t *testing.T) {
		// EVSE 1 with connectors 1 and 2, EVSE 2 with connector 1, and EVSE 2 as a whole
		statuses := &evseStatusList{connectors: [][2]int{{2, 1}, {1, 2}, {2, 0}, {1, 1}}}
		resolver := &presence.AssetResolver{Registry: activeStation(), Assets: &evseList{}, Status: statuses}

		_, connectors, ok, err := resolver.Resolve(context.Background(), resolvedStation)
		require.NoError(t, err)
		assert.True(t, ok)
		assert.Equal(t, []store.ConnectorRef{ref(1, 1, "k.CS#1.1"), ref(1, 2, "k.CS#1.2"), ref(2, 1, "k.CS#2")}, connectors)
		// as the asset model would have them
		modelled := []*store.AssetEvse{evse(1, store.AssetEvseStatusActive, 1, 2), evse(2, store.AssetEvseStatusActive, 1)}
		assert.Equal(t, assets.ConnectorSubjectKey(modelled[0], modelled[0].Connectors[0]), connectors[0].SubjectKey)
		assert.Equal(t, assets.ConnectorSubjectKey(modelled[0], modelled[0].Connectors[1]), connectors[1].SubjectKey)
		assert.Equal(t, assets.ConnectorSubjectKey(modelled[1], modelled[1].Connectors[0]), connectors[2].SubjectKey)
	})

	t.Run("no connector reported a status", func(t *testing.T) {
		resolver := &presence.AssetResolver{Registry: activeStation(), Assets: &evseList{}, Status: &statusList{connectorIds: []int{0}}}
		_, connectors, ok, err := resolver.Resolve(context.Background(), resolvedStation)
		require.NoError(t, err)
		assert.True(t, ok)
		assert.Empty(t, connectors)
	})

	t.Run("without a status store", func(t *testing.T) {
		resolver := &presence.AssetResolver{Registry: activeStation(), Assets: &evseList{}}
		_, connectors, ok, err := resolver.Resolve(context.Background(), resolvedStation)
		require.NoError(t, err)
		assert.True(t, ok)
		assert.Empty(t, connectors)
	})
}

func TestAssetResolverStationsThatDoNotCount(t *testing.T) {
	tests := map[string]*registry{
		"a pending station": {records: map[string]*store.ChargeStation{
			resolvedStation: {StationKey: resolvedStation, OrgId: orgA, State: store.StationStatePending},
		}},
		"a decommissioned station": {records: map[string]*store.ChargeStation{
			resolvedStation: {StationKey: resolvedStation, OrgId: orgA, State: store.StationStateDecommissioned},
		}},
		"a station without a record":   {records: map[string]*store.ChargeStation{}},
		"a station that no org owns":   {records: map[string]*store.ChargeStation{resolvedStation: {StationKey: resolvedStation, State: store.StationStateActive}}},
		"a storage without a registry": {err: fmt.Errorf("LookupChargeStation: %w", store.ErrNotImplemented)},
	}
	for name, stations := range tests {
		t.Run(name, func(t *testing.T) {
			evses := &evseList{evses: []*store.AssetEvse{evse(1, store.AssetEvseStatusActive, 1)}}
			statuses := &statusList{connectorIds: []int{1}}
			resolver := &presence.AssetResolver{Registry: stations, Assets: evses, Status: statuses}

			orgId, connectors, ok, err := resolver.Resolve(context.Background(), resolvedStation)
			require.NoError(t, err)
			assert.False(t, ok)
			assert.Empty(t, orgId)
			assert.Empty(t, connectors)
			assert.Zero(t, evses.reads+statuses.reads, "its connectors are not looked up")
		})
	}
}

func TestAssetResolverReturnsTheErrorsOfTheStores(t *testing.T) {
	down := errors.New("the database is down")
	tests := map[string]*presence.AssetResolver{
		"the registry":    {Registry: &registry{err: down}, Assets: &evseList{}, Status: &statusList{}},
		"the asset model": {Registry: activeStation(), Assets: &evseList{err: down}, Status: &statusList{}},
		"the statuses":    {Registry: activeStation(), Assets: &evseList{}, Status: &statusList{err: down}},
	}
	for name, resolver := range tests {
		t.Run(name, func(t *testing.T) {
			orgId, connectors, ok, err := resolver.Resolve(context.Background(), resolvedStation)
			require.ErrorIs(t, err, down)
			assert.ErrorContains(t, err, resolvedStation)
			assert.False(t, ok)
			assert.Empty(t, orgId)
			assert.Empty(t, connectors)
		})
	}

	t.Run("a storage without an asset model keeps no ledger", func(t *testing.T) {
		resolver := &presence.AssetResolver{
			Registry: activeStation(),
			Assets:   &evseList{err: fmt.Errorf("ListAssetEvsesForStation: %w", store.ErrNotImplemented)},
		}
		_, _, _, err := resolver.Resolve(context.Background(), resolvedStation)
		require.ErrorIs(t, err, store.ErrNotImplemented)
	})
}

// With the stores of the manager: a station, its EVSEs in the asset model and the
// statuses that its connectors reported.
func TestAssetResolverWithTheStore(t *testing.T) {
	ctx := context.Background()
	clk := clockTest.NewFakeClock(noon)
	engine := inmemory.NewStore(clk)
	resolver := &presence.AssetResolver{Registry: engine, Assets: engine, Status: engine}
	const modelled, reporting, unknown = "k.MODELLED", "k.REPORTING", "k.UNKNOWN"

	require.NoError(t, engine.SetChargeStationAuth(ctx, modelled, &store.ChargeStationAuth{OrgId: orgA}))
	require.NoError(t, engine.SetChargeStationAuth(ctx, reporting, &store.ChargeStationAuth{OrgId: orgB}))
	location := &store.AssetLocation{
		OrgId: orgA, PartyRef: "ES*AAA", OcpiId: "LOC-1", Address: "Calle Mayor 1", City: "Madrid", Country: "ESP",
		Latitude: "40.416775", Longitude: "-3.703790", TimeZone: "Europe/Madrid",
	}
	require.NoError(t, engine.CreateAssetLocation(ctx, location))
	connector := func(id int) *store.AssetConnector {
		return &store.AssetConnector{OcppConnectorId: id, Standard: "IEC_62196_T2", Format: "SOCKET", PowerType: "AC_3_PHASE", MaxVoltage: 400, MaxAmperage: 32}
	}
	for _, e := range []*store.AssetEvse{
		{OrgId: orgA, LocationId: location.Id, StationKey: modelled, OcppEvseId: 1, Connectors: []*store.AssetConnector{connector(1), connector(2)}},
		{OrgId: orgA, LocationId: location.Id, StationKey: modelled, OcppEvseId: 2, Connectors: []*store.AssetConnector{connector(1)}},
		{OrgId: orgA, LocationId: location.Id, StationKey: modelled, OcppEvseId: 3, Status: store.AssetEvseStatusRemoved, Connectors: []*store.AssetConnector{connector(1)}},
	} {
		require.NoError(t, engine.CreateAssetEvse(ctx, e))
	}
	for _, id := range []int{0, 1, 2} {
		for _, stationKey := range []string{modelled, reporting, unknown} {
			require.NoError(t, engine.SetConnectorStatus(ctx, stationKey, id, &store.ConnectorStatus{
				ChargeStationId: stationKey, ConnectorId: id, Status: store.ConnectorStatusAvailable,
			}))
		}
	}

	orgId, connectors, ok, err := resolver.Resolve(ctx, modelled)
	require.NoError(t, err)
	assert.True(t, ok)
	assert.Equal(t, orgA, orgId)
	assert.Equal(t, []store.ConnectorRef{
		ref(1, 1, modelled+"#1.1"), ref(1, 2, modelled+"#1.2"), ref(2, 1, modelled+"#2"),
	}, connectors)

	orgId, connectors, ok, err = resolver.Resolve(ctx, reporting)
	require.NoError(t, err)
	assert.True(t, ok)
	assert.Equal(t, orgB, orgId)
	assert.Equal(t, []store.ConnectorRef{ref(1, 1, reporting+"#1"), ref(2, 1, reporting+"#2")}, connectors)

	_, connectors, ok, err = resolver.Resolve(ctx, unknown)
	require.NoError(t, err)
	assert.False(t, ok, "a station that is not registered")
	assert.Empty(t, connectors)

	reason := "replaced"
	require.NoError(t, engine.SetChargeStationState(ctx, modelled, store.StationStateDecommissioned, &reason))
	_, _, ok, err = resolver.Resolve(ctx, modelled)
	require.NoError(t, err)
	assert.False(t, ok, "a station that was decommissioned")
}
