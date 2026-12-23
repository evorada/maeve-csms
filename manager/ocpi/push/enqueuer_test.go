// SPDX-License-Identifier: Apache-2.0

package push_test

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thoughtworks/maeve-csms/manager/events"
	"github.com/thoughtworks/maeve-csms/manager/ocpi/internal/ocpitest"
	"github.com/thoughtworks/maeve-csms/manager/ocpi/push"
	"github.com/thoughtworks/maeve-csms/manager/ocpi/v221"
	"github.com/thoughtworks/maeve-csms/manager/store"
)

// keys are the object keys and operations of the pending pushes of the connection.
func keys(t *testing.T, f *fixture, conn *store.OcpiConnection) []string {
	t.Helper()
	var out []string
	for _, item := range f.pushes(t, conn, store.OcpiPushPending) {
		out = append(out, string(item.Operation)+" "+item.ObjectKey)
	}
	return out
}

func TestLocationUpdatedIsPushed(t *testing.T) {
	f := newFixture(t)
	direct := f.connection(t, store.OcpiConnectionKindDirect)
	internal := f.connection(t, store.OcpiConnectionKindInternal)
	suspended := f.connection(t, store.OcpiConnectionKindDirect)
	f.update(t, suspended, func(c *store.OcpiConnection) { c.Status = store.OcpiConnectionStatusSuspended })
	closed := f.connection(t, store.OcpiConnectionKindDirect)
	f.update(t, closed, func(c *store.OcpiConnection) { c.Status = store.OcpiConnectionStatusClosed })
	disabled := f.connection(t, store.OcpiConnectionKindDirect)
	f.update(t, disabled, func(c *store.OcpiConnection) { c.DisabledModules = []string{"locations"} })
	noReceiver := f.connection(t, store.OcpiConnectionKindDirect)
	f.update(t, noReceiver, func(c *store.OcpiConnection) { c.PeerEndpoints = nil })

	targets, err := f.enqueuer.Targets(context.Background(), testOrg, "party-a", v221.ModuleLocations)
	require.NoError(t, err)
	var ids []string
	for _, c := range targets {
		ids = append(ids, c.Id)
	}
	assert.Equal(t, []string{direct.Id, internal.Id, suspended.Id}, ids)

	published, _ := f.location(t, "LOC1", true)
	unpublished, _ := f.location(t, "LOC2", false)
	for _, loc := range []*store.AssetLocation{published, unpublished} {
		f.handle(t, events.TypeLocationUpdated, events.LocationUpdatedData{LocationId: loc.Id, OcpiId: loc.OcpiId,
			PartyRef: loc.PartyRef, Change: events.LocationChangeCreated, Publish: loc.Publish})
	}
	assert.Equal(t, []string{"PUT " + published.Id}, keys(t, f, direct))
	assert.Equal(t, []string{"PUT " + published.Id, "PUT " + unpublished.Id}, keys(t, f, internal), "an internal connection sees what is not published")
	assert.Equal(t, []string{"PUT " + published.Id}, keys(t, f, suspended), "it waits for the connection")
	for _, c := range []*store.OcpiConnection{closed, disabled, noReceiver} {
		assert.Empty(t, keys(t, f, c))
	}
	entry, err := f.store.GetOcpiLocationIndex(context.Background(), unpublished.Id)
	require.NoError(t, err)
	assert.Equal(t, &store.OcpiLocationIndexEntry{LocationId: unpublished.Id, OrgId: testOrg, PartyRef: "party-a", Publish: false,
		LastUpdated: testNow.Add(44 * time.Second)}, entry, "four updates of connections stepped the clock")

	t.Run("a location that is unpublished is pushed to all connections once more", func(t *testing.T) {
		f.process(t)
		published.Publish = false
		require.NoError(t, f.store.UpdateAssetLocation(context.Background(), published))
		f.handle(t, events.TypeLocationUpdated, events.LocationUpdatedData{LocationId: published.Id, OcpiId: published.OcpiId,
			PartyRef: published.PartyRef, Change: events.LocationChangeUpdated, Publish: false, PublishChanged: true})
		assert.Equal(t, []string{"PUT " + published.Id}, keys(t, f, direct))
		f.process(t)
		var puts []ocpitest.Request
		for _, r := range f.emsp.RequestsTo(http.MethodPut, locationsPath+"LOC1") {
			if r.Token == "token-of-connection-1" {
				puts = append(puts, r)
			}
		}
		require.Len(t, puts, 2, "the direct connection")
		assert.True(t, decodeBody[v221.Location](t, puts[0]).Publish)
		assert.False(t, decodeBody[v221.Location](t, puts[1]).Publish, "the peer learns that it is no longer published")

		f.handle(t, events.TypeLocationUpdated, events.LocationUpdatedData{LocationId: published.Id, OcpiId: published.OcpiId,
			PartyRef: published.PartyRef, Change: events.LocationChangeUpdated, Publish: false})
		assert.Empty(t, keys(t, f, direct), "after that only internal connections get it")
	})

	t.Run("an event of a location of a party without OCPI is ignored", func(t *testing.T) {
		f.handle(t, events.TypeLocationUpdated, events.LocationUpdatedData{LocationId: "0193b2c4-0000-7000-8000-00000000ffff"})
	})
}

func TestStatusChangesArePatched(t *testing.T) {
	f := newFixture(t)
	conn := f.connection(t, store.OcpiConnectionKindDirect)
	loc, evse := f.location(t, "LOC1", true)
	_, other := f.location(t, "LOC2", true)
	at := testNow.Add(-time.Minute)

	for range 20 {
		f.handle(t, events.TypeConnectorStatusChanged, events.ConnectorStatusChangedData{StationKey: testStation,
			EvseId: evse.OcppEvseId, ConnectorId: evse.OcppEvseId, Status: "Charging", Timestamp: at})
	}
	assert.Equal(t, []string{"PATCH " + loc.Id + "/" + evse.Id}, keys(t, f, conn), "the changes of an EVSE make one push")
	entry, err := f.store.GetOcpiLocationIndex(context.Background(), loc.Id)
	require.NoError(t, err)
	assert.Equal(t, at, entry.LastUpdated)

	f.handle(t, events.TypeConnectorStatusChanged, events.ConnectorStatusChangedData{StationKey: testStation, EvseId: 99, ConnectorId: 99})
	f.handle(t, events.TypeConnectorStatusChanged, events.ConnectorStatusChangedData{StationKey: "acme01.UNKNOWN", EvseId: 1, ConnectorId: 1})
	assert.Len(t, keys(t, f, conn), 1, "a connector without an EVSE is ignored")

	f.handle(t, events.TypeConnectorStatusChanged, events.ConnectorStatusChangedData{StationKey: testStation, Status: "Unavailable"})
	assert.ElementsMatch(t, []string{"PATCH " + loc.Id + "/" + evse.Id, "PATCH " + other.LocationId + "/" + other.Id}, keys(t, f, conn),
		"connector 0 of OCPP 1.6 is every EVSE of the station")
}

func TestStationConnectivityIsPatched(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	conn := f.connection(t, store.OcpiConnectionKindDirect)
	loc, evse := f.location(t, "LOC1", true)
	_, other := f.location(t, "LOC2", true)
	require.NoError(t, f.store.SetChargeStationStatus(ctx, testStation, &store.ChargeStationStatus{Connected: true}))
	for _, e := range []*store.AssetEvse{evse, other} {
		require.NoError(t, f.store.SetConnectorStatus(ctx, testStation, e.OcppEvseId,
			&store.ConnectorStatus{EvseId: e.OcppEvseId, ConnectorId: e.OcppEvseId, Status: "Available"}))
	}

	f.handle(t, events.TypeStationConnected, events.StationConnectedData{StationKey: testStation, ConnectedAt: testNow})
	assert.Len(t, keys(t, f, conn), 2)
	f.process(t)
	patches := f.emsp.RequestsTo(http.MethodPatch, locationsPath+"LOC1/"+evse.Id)
	require.Len(t, patches, 1)
	assert.Equal(t, v221.StatusAvailable, decodeBody[v221.EVSEStatusPatch](t, patches[0]).Status)

	require.NoError(t, f.store.SetChargeStationStatus(ctx, testStation, &store.ChargeStationStatus{Connected: false}))
	f.handle(t, events.TypeStationDisconnected, events.StationDisconnectedData{StationKey: testStation, DisconnectedAt: testNow})
	assert.ElementsMatch(t, []string{"PATCH " + loc.Id + "/" + evse.Id, "PATCH " + other.LocationId + "/" + other.Id}, keys(t, f, conn))
	f.process(t)
	patches = f.emsp.RequestsTo(http.MethodPatch, locationsPath+"LOC1/"+evse.Id)
	require.Len(t, patches, 2)
	assert.Equal(t, v221.StatusUnknown, decodeBody[v221.EVSEStatusPatch](t, patches[1]).Status, "a station that is not connected is UNKNOWN")
}

func TestStatusOfAnUnpublishedLocation(t *testing.T) {
	f := newFixture(t)
	direct := f.connection(t, store.OcpiConnectionKindDirect)
	internal := f.connection(t, store.OcpiConnectionKindInternal)
	loc, evse := f.location(t, "LOC1", false)
	f.handle(t, events.TypeConnectorStatusChanged, events.ConnectorStatusChangedData{StationKey: testStation,
		EvseId: evse.OcppEvseId, ConnectorId: evse.OcppEvseId, Status: "Charging", Timestamp: testNow})
	assert.Empty(t, keys(t, f, direct))
	assert.Equal(t, []string{"PATCH " + loc.Id + "/" + evse.Id}, keys(t, f, internal))

	t.Run("the status of a location that is no longer visible is not sent", func(t *testing.T) {
		f.enqueue(t, direct, loc.Id+"/"+evse.Id, store.OcpiPushPatch)
		f.process(t)
		assert.Len(t, f.emsp.Requests(), 1, "only the internal connection")
		assert.Empty(t, f.pushes(t, direct, ""))
	})
}

func TestLocationSync(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	direct := f.connection(t, store.OcpiConnectionKindDirect)
	internal := f.connection(t, store.OcpiConnectionKindInternal)
	published, _ := f.location(t, "LOC1", true)
	unpublished, _ := f.location(t, "LOC2", false)
	deleted, deletedEvse := f.location(t, "LOC3", true)
	require.NoError(t, f.store.DeleteAssetEvse(ctx, deletedEvse.Id))
	require.NoError(t, f.store.DeleteAssetLocation(ctx, deleted.Id))
	syncer := &push.LocationSyncer{Assets: f.store, Index: f.store, Pushes: f.store}

	n, err := syncer.Sync(ctx, direct)
	require.NoError(t, err)
	assert.Equal(t, 2, n)
	assert.ElementsMatch(t, []string{"PUT " + published.Id, "PUT " + deleted.Id}, keys(t, f, direct))
	n, err = syncer.Sync(ctx, internal)
	require.NoError(t, err)
	assert.Equal(t, 3, n)
	entry, err := f.store.GetOcpiLocationIndex(ctx, unpublished.Id)
	require.NoError(t, err)
	require.NotNil(t, entry, "a location that was not indexed is indexed")
	assert.Equal(t, unpublished.UpdatedAt, entry.LastUpdated)

	f.process(t)
	puts := f.emsp.RequestsTo(http.MethodPut, locationsPath+"LOC3")
	require.Len(t, puts, 2)
	for _, e := range decodeBody[v221.Location](t, puts[0]).Evses {
		assert.Equal(t, v221.StatusRemoved, e.Status, "a deleted location has all its EVSEs REMOVED")
	}
}

// projectorCalls records what the enqueuer hands to the session projector.
type projectorCalls struct{ calls []string }

func (p *projectorCalls) OnSessionEvent(_ context.Context, orgId, stationKey, transactionId, kind string) error {
	p.calls = append(p.calls, kind+" "+orgId+" "+stationKey+" "+transactionId)
	return nil
}

func (p *projectorCalls) OnCdrCreated(_ context.Context, orgId, cdrId string) error {
	p.calls = append(p.calls, "cdr "+orgId+" "+cdrId)
	return nil
}

func TestSessionEventsGoToTheProjector(t *testing.T) {
	f := newFixture(t)
	f.handle(t, events.TypeSessionStarted, events.SessionStartedData{StationKey: testStation, TransactionId: "tx-1"})
	f.handle(t, events.TypeCdrCreated, events.CdrCreatedData{CdrId: "cdr-1"})

	p := &projectorCalls{}
	f.enqueuer.Sessions = p
	f.handle(t, events.TypeSessionStarted, events.SessionStartedData{StationKey: testStation, TransactionId: "tx-1"})
	f.handle(t, events.TypeSessionUpdated, events.SessionUpdatedData{StationKey: testStation, TransactionId: "tx-1"})
	f.handle(t, events.TypeSessionCompleted, events.SessionCompletedData{StationKey: testStation, TransactionId: "tx-1"})
	f.handle(t, events.TypeCdrCreated, events.CdrCreatedData{CdrId: "cdr-1"})
	assert.Equal(t, []string{
		"started " + testOrg + " " + testStation + " tx-1",
		"updated " + testOrg + " " + testStation + " tx-1",
		"completed " + testOrg + " " + testStation + " tx-1",
		"cdr " + testOrg + " cdr-1",
	}, p.calls)
}
