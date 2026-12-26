// SPDX-License-Identifier: Apache-2.0

package push_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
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

// tariffsPath is the path of the tariffs of DE*ACM at the fake eMSP.
const tariffsPath = "/2.2.1/tariffs/DE/ACM/"

func tariffVersion(change func(v *store.TariffVersion)) *store.TariffVersion {
	v := &store.TariffVersion{Currency: "EUR", CreatedBy: "user:alice",
		Elements: []store.TariffElement{{PriceComponents: []store.PriceComponent{{Type: store.PriceComponentEnergy, Price: 3456, StepSize: 1}}}}}
	if change != nil {
		change(v)
	}
	return v
}

func adhocPayment(v *store.TariffVersion) {
	payment := store.TariffTypeAdHocPayment
	v.Type = &payment
}

func (f *fixture) tariff(t *testing.T, ocpiId string, change func(v *store.TariffVersion)) *store.Tariff {
	t.Helper()
	tariff := &store.Tariff{OrgId: testOrg, PartyRef: "party-a", OcpiId: ocpiId, Name: ocpiId}
	require.NoError(t, f.store.CreateTariff(context.Background(), tariff, tariffVersion(change)))
	return tariff
}

// addVersion adds version n of the tariff and handles its event.
func (f *fixture) addVersion(t *testing.T, tariff *store.Tariff, n int, change func(v *store.TariffVersion)) {
	t.Helper()
	require.NoError(t, f.store.AddTariffVersion(context.Background(), tariff.Id, n-1, tariffVersion(change)))
	f.handle(t, events.TypeTariffUpdated, updated(tariff, n, events.TariffChangeVersioned))
}

func updated(tariff *store.Tariff, version int, change string) events.TariffUpdatedData {
	return events.TariffUpdatedData{TariffId: tariff.Id, OcpiId: tariff.OcpiId, PartyRef: tariff.PartyRef, Version: version, Change: change}
}

// assign gives the connector of the EVSE the tariff.
func (f *fixture) assign(t *testing.T, evse *store.AssetEvse, tariff *store.Tariff) {
	t.Helper()
	c := evse.Connectors[0]
	c.TariffRef = &tariff.Id
	require.NoError(t, f.store.UpdateAssetConnector(context.Background(), c))
}

func (f *fixture) locationUpdated(t *testing.T, loc *store.AssetLocation) {
	t.Helper()
	f.handle(t, events.TypeLocationUpdated, events.LocationUpdatedData{LocationId: loc.Id, OcpiId: loc.OcpiId,
		PartyRef: loc.PartyRef, Change: events.LocationChangeUpdated, Publish: loc.Publish})
}

// changedLocations are the locations that location.updated was emitted for since the last
// call.
func (f *fixture) changedLocations(t *testing.T) []string {
	t.Helper()
	var ids []string
	for _, ev := range f.events.events() {
		require.Equal(t, events.TypeLocationUpdated, ev.Type)
		require.Equal(t, testOrg, ev.OrgId)
		ids = append(ids, ev.Data.(events.LocationUpdatedData).OcpiId)
	}
	f.events.evs = nil
	return ids
}

// sent are the methods and tokens of the requests for the tariff.
func (f *fixture) sent(ocpiId string) []string {
	var out []string
	for _, r := range f.emsp.Requests() {
		if r.Path == tariffsPath+ocpiId {
			out = append(out, r.Method+" "+r.Token)
		}
	}
	return out
}

func TestPushOfATariff(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	direct := f.connection(t, store.OcpiConnectionKindDirect) // token 1
	f.connection(t, store.OcpiConnectionKindInternal)         // token 2
	regular := f.tariff(t, "REGULAR 1", nil)
	payment := f.tariff(t, "PAYMENT", adhocPayment)

	f.handle(t, events.TypeTariffUpdated, updated(regular, 1, events.TariffChangeCreated))
	f.handle(t, events.TypeTariffUpdated, updated(payment, 1, events.TariffChangeCreated))
	f.process(t)
	puts := f.emsp.RequestsTo(http.MethodPut, tariffsPath+"REGULAR 1")
	require.Len(t, puts, 2)
	body := decodeBody[v221.Tariff](t, puts[0])
	assert.Equal(t, []string{"DE", "ACM", "REGULAR 1"}, []string{body.CountryCode, body.PartyId, body.Id})
	assert.Equal(t, 0.3456, body.Elements[0].PriceComponents[0].Price)
	assert.Equal(t, "NL", puts[0].Header.Get("OCPI-to-country-code"))
	assert.Equal(t, "EMS", puts[0].Header.Get("OCPI-to-party-id"))
	assert.Equal(t, []string{"PUT token-of-connection-2"}, f.sent("PAYMENT"), "only for the connection of the ad hoc payments")
	assert.Empty(t, f.pushes(t, direct, ""))

	t.Run("a new name is not published", func(t *testing.T) {
		f.handle(t, events.TypeTariffUpdated, updated(regular, 1, events.TariffChangeRenamed))
		assert.Empty(t, f.pushes(t, direct, ""))
	})

	t.Run("a tariff that becomes one of ad hoc payments is deleted at the other peers", func(t *testing.T) {
		f.addVersion(t, regular, 2, adhocPayment)
		f.process(t)
		assert.ElementsMatch(t, []string{"DELETE token-of-connection-1", "PUT token-of-connection-2"}, f.sent("REGULAR 1")[2:])
		deleted := f.emsp.RequestsTo(http.MethodDelete, tariffsPath+"REGULAR 1")
		assert.Empty(t, deleted[0].Body)

		f.addVersion(t, regular, 3, nil)
		f.process(t)
		assert.ElementsMatch(t, []string{"PUT token-of-connection-1", "PUT token-of-connection-2"}, f.sent("REGULAR 1")[4:], "and comes back")
	})

	t.Run("a deleted tariff is deleted at the peers that saw it", func(t *testing.T) {
		for _, tariff := range []*store.Tariff{regular, payment} {
			require.NoError(t, f.store.DeleteTariff(ctx, tariff.Id))
			f.handle(t, events.TypeTariffDeleted, events.TariffDeletedData{TariffId: tariff.Id, OcpiId: tariff.OcpiId, PartyRef: tariff.PartyRef})
		}
		// the first peer never got it
		f.emsp.Script(http.MethodDelete, tariffsPath+"REGULAR 1", ocpitest.Scripted{HTTPStatus: http.StatusNotFound, StatusCode: v221.StatusUnknownLocation, Times: 1})
		f.process(t)
		assert.ElementsMatch(t, []string{"DELETE token-of-connection-1", "DELETE token-of-connection-2"}, f.sent("REGULAR 1")[6:])
		assert.Equal(t, []string{"PUT token-of-connection-2", "DELETE token-of-connection-2"}, f.sent("PAYMENT"))
		assert.Empty(t, f.pushes(t, direct, ""), "a tariff that the peer does not have needs no DELETE")
		assert.Empty(t, f.events.events())
	})
}

func TestPushesOfTariffsOfATenant(t *testing.T) {
	for _, status := range []store.TenantStatus{store.TenantStatusSuspended, store.TenantStatusCancelled} {
		t.Run(string(status), func(t *testing.T) {
			f := newFixture(t)
			f.connection(t, store.OcpiConnectionKindDirect)
			tariff := f.tariff(t, "REGULAR", nil)
			_, err := f.store.SetTenantStatus(context.Background(), testOrg, status)
			require.NoError(t, err)
			f.handle(t, events.TypeTariffUpdated, updated(tariff, 1, events.TariffChangeCreated))
			f.process(t)
			assert.Len(t, f.sent("REGULAR"), 1, "a tenant that does not pay is pushed for")
		})
	}
}

func TestAnAssignedTariffIsPushedWithItsLocation(t *testing.T) {
	f := newFixture(t)
	f.connection(t, store.OcpiConnectionKindDirect)
	loc, evse := f.location(t, "LOC1", true)
	f.locationUpdated(t, loc)
	f.process(t)
	f.assign(t, evse, f.tariff(t, "REGULAR", nil))
	f.locationUpdated(t, loc)
	f.process(t)

	puts := f.emsp.RequestsTo(http.MethodPut, locationsPath+"LOC1")
	require.Len(t, puts, 2)
	assert.Nil(t, decodeBody[v221.Location](t, puts[0]).Evses[0].Connectors[0].TariffIds)
	assert.Equal(t, []string{"REGULAR"}, decodeBody[v221.Location](t, puts[1]).Evses[0].Connectors[0].TariffIds)
}

// No event tells that a tariff starts or ends, so the location is pushed again then.
func TestALocationIsPushedAgainWhenItsTariffStartsAndEnds(t *testing.T) {
	f := newFixture(t)
	conn := f.connection(t, store.OcpiConnectionKindDirect)
	starts, ends := testNow.Add(72*time.Hour), testNow.Add(144*time.Hour)
	loc, evse := f.location(t, "LOC1", true)
	f.assign(t, evse, f.tariff(t, "LATER", func(v *store.TariffVersion) { v.StartDateTime, v.EndDateTime = &starts, &ends }))
	last := func() []string {
		puts := f.emsp.RequestsTo(http.MethodPut, locationsPath+"LOC1")
		return decodeBody[v221.Location](t, puts[len(puts)-1]).Evses[0].Connectors[0].TariffIds
	}
	scheduled := func(at time.Time) {
		t.Helper()
		pending := f.pushes(t, conn, store.OcpiPushPending)
		require.Len(t, pending, 1)
		assert.Equal(t, "PUT "+loc.Id, string(pending[0].Operation)+" "+pending[0].ObjectKey)
		assert.Equal(t, at, pending[0].NextAttemptAt)
	}

	f.locationUpdated(t, loc)
	f.process(t)
	assert.Nil(t, last())
	scheduled(starts)
	f.process(t)
	assert.Len(t, f.emsp.Requests(), 1, "nothing before the start")

	// another change of the location takes the place of the push in the queue
	f.locationUpdated(t, loc)
	f.process(t)
	assert.Nil(t, last())
	scheduled(starts)

	// the push at the start fails once: its age counts from the start, not from when it
	// was enqueued three days before
	f.clock.SetTime(starts)
	f.emsp.Script(http.MethodPut, locationsPath+"LOC1", ocpitest.Scripted{HTTPStatus: http.StatusServiceUnavailable, Times: 1})
	f.process(t)
	pending := f.pushes(t, conn, store.OcpiPushPending)
	require.Len(t, pending, 1, "the retry took the place of the push for the end")
	assert.Equal(t, 1, pending[0].Attempts)
	assert.Empty(t, f.pushes(t, conn, store.OcpiPushFailed))
	f.clock.SetTime(pending[0].NextAttemptAt)
	f.process(t)
	assert.Equal(t, []string{"LATER"}, last())
	scheduled(ends)

	f.clock.SetTime(ends)
	f.process(t)
	assert.Nil(t, last())
	assert.Empty(t, f.pushes(t, conn, ""))
}

func TestANewVersionTellsTheLocationsWhoseTariffIdsItChanges(t *testing.T) {
	f := newFixture(t)
	conn := f.connection(t, store.OcpiConnectionKindDirect)
	tariff, other := f.tariff(t, "REGULAR", nil), f.tariff(t, "OTHER", nil)
	_, evse := f.location(t, "LOC1", true)
	f.assign(t, evse, tariff)
	_, evse = f.location(t, "LOC2", true)
	f.assign(t, evse, other)
	_, evse = f.location(t, "LOC3", true)
	evse.Connectors[0].TariffRef, evse.Connectors[0].AdhocTariffRef = &other.Id, &tariff.Id
	require.NoError(t, f.store.UpdateAssetConnector(context.Background(), evse.Connectors[0]))

	f.addVersion(t, tariff, 2, func(v *store.TariffVersion) { v.Elements[0].PriceComponents[0].Price = 4000 })
	assert.Empty(t, f.changedLocations(t), "another price changes no tariff_ids")
	assert.Equal(t, []string{"PUT " + tariff.Id}, keys(t, f, conn))

	ends := testNow.Add(time.Hour)
	f.addVersion(t, tariff, 3, func(v *store.TariffVersion) { v.EndDateTime = &ends })
	assert.ElementsMatch(t, []string{"LOC1", "LOC3"}, f.changedLocations(t))
	// the location has another tariff now, but it is told of the one before it
	f.clock.SetTime(ends)
	f.addVersion(t, tariff, 4, nil)
	assert.ElementsMatch(t, []string{"LOC1", "LOC3"}, f.changedLocations(t))
	f.addVersion(t, tariff, 5, adhocPayment)
	assert.ElementsMatch(t, []string{"LOC1", "LOC3"}, f.changedLocations(t))
	f.addVersion(t, tariff, 6, adhocPayment)
	assert.Empty(t, f.changedLocations(t))

	payload, err := json.Marshal(updated(tariff, 7, events.TariffChangeVersioned))
	require.NoError(t, err)
	assert.Error(t, f.enqueuer.Handle(context.Background(), events.TypeTariffUpdated, testOrg, payload),
		"a version that the read replica does not have yet: the event comes again")
}

func TestAnotherDefaultTariffOfTheTenant(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	tariff := f.tariff(t, "TENANT", nil)
	_, evse := f.location(t, "OWN", true)
	f.assign(t, evse, f.tariff(t, "REGULAR", nil))
	var want []string
	for i := range store.MaxPageLimit + 5 {
		f.location(t, fmt.Sprintf("L%03d", i), true)
		want = append(want, fmt.Sprintf("L%03d", i))
	}
	tenant, err := f.store.GetTenant(ctx, testOrg)
	require.NoError(t, err)
	tenant.ConfigVersion, tenant.Config = 1, json.RawMessage(`{"version": 1, "default_tariff_ref": "`+tariff.Id+`"}`)
	require.NoError(t, f.store.PutTenant(ctx, tenant))

	emitter := &pages{recorder: f.events}
	f.enqueuer.Events = emitter
	f.handle(t, events.TypeTenantDefaultTariffChanged, events.TenantDefaultTariffChangedData{TariffId: &tariff.Id})
	assert.ElementsMatch(t, want, f.changedLocations(t), "not the location with a tariff of its own")
	require.Len(t, emitter.sizes, 2)
	assert.LessOrEqual(t, emitter.sizes[0], store.MaxPageLimit, "a transaction has the events of one page of locations")

	t.Run("a page that fails makes the event come again", func(t *testing.T) {
		emitter.failAt = len(emitter.sizes) + 1
		payload, err := json.Marshal(events.TenantDefaultTariffChangedData{TariffId: &tariff.Id})
		require.NoError(t, err)
		require.Error(t, f.enqueuer.Handle(ctx, events.TypeTenantDefaultTariffChanged, testOrg, payload))
		f.changedLocations(t)
		require.NoError(t, f.enqueuer.Handle(ctx, events.TypeTenantDefaultTariffChanged, testOrg, payload))
		assert.ElementsMatch(t, want, f.changedLocations(t))
	})

	t.Run("no default tariff any more", func(t *testing.T) {
		tenant.ConfigVersion, tenant.Config = 2, json.RawMessage(`{"version": 2}`)
		require.NoError(t, f.store.PutTenant(ctx, tenant))
		f.handle(t, events.TypeTenantDefaultTariffChanged, events.TenantDefaultTariffChangedData{PreviousTariffId: &tariff.Id})
		assert.ElementsMatch(t, want, f.changedLocations(t))
	})
}

// pages is an emitter that notes how many events each call has, and fails the call with
// the number failAt.
type pages struct {
	*recorder
	sizes  []int
	failAt int
}

func (p *pages) Emit(ctx context.Context, evs ...events.Event) error {
	p.sizes = append(p.sizes, len(evs))
	if len(p.sizes) == p.failAt {
		return errors.New("the outbox failed")
	}
	return p.recorder.Emit(ctx, evs...)
}

// failingPushes is a queue that takes nothing of the connection.
type failingPushes struct {
	store.OcpiPushStore
	connectionId string
}

func (s *failingPushes) EnqueueOcpiPush(ctx context.Context, item *store.OcpiPushItem) error {
	if item.ConnectionId == s.connectionId {
		return errors.New("the queue failed")
	}
	return s.OcpiPushStore.EnqueueOcpiPush(ctx, item)
}

func TestATariffPushThatWasNotEnqueuedIsMadeUpFor(t *testing.T) {
	f := newFixture(t)
	first := f.connection(t, store.OcpiConnectionKindDirect)
	second := f.connection(t, store.OcpiConnectionKindDirect)
	tariff := f.tariff(t, "REGULAR", nil)
	payload, err := json.Marshal(updated(tariff, 1, events.TariffChangeCreated))
	require.NoError(t, err)
	handle := func() error {
		return f.enqueuer.Handle(context.Background(), events.TypeTariffUpdated, testOrg, payload)
	}

	f.enqueuer.Pushes = &failingPushes{OcpiPushStore: f.store, connectionId: second.Id}
	require.Error(t, handle(), "the event comes again")
	assert.Empty(t, keys(t, f, second))
	f.process(t)

	f.enqueuer.Pushes = f.store
	require.NoError(t, handle())
	assert.Equal(t, []string{"PUT " + tariff.Id}, keys(t, f, first), "once more is no harm")
	assert.Equal(t, []string{"PUT " + tariff.Id}, keys(t, f, second))
}

func TestTariffSync(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	direct := f.connection(t, store.OcpiConnectionKindDirect)
	internal := f.connection(t, store.OcpiConnectionKindInternal)
	regular, payment, gone := f.tariff(t, "REGULAR", nil), f.tariff(t, "PAYMENT", adhocPayment), f.tariff(t, "GONE", nil)
	require.NoError(t, f.store.DeleteTariff(ctx, gone.Id))
	syncer := &push.TariffSyncer{Tariffs: f.store, Pushes: f.store}
	assert.Equal(t, v221.ModuleTariffs, syncer.Module())

	n, err := syncer.Sync(ctx, direct)
	require.NoError(t, err)
	assert.Equal(t, 1, n)
	assert.Equal(t, []string{"PUT " + regular.Id}, keys(t, f, direct))
	n, err = syncer.Sync(ctx, internal)
	require.NoError(t, err)
	assert.Equal(t, 2, n)
	assert.ElementsMatch(t, []string{"PUT " + regular.Id, "PUT " + payment.Id}, keys(t, f, internal))
	f.process(t)
	assert.Len(t, f.sent("REGULAR"), 2)
	assert.Equal(t, []string{"PUT token-of-connection-2"}, f.sent("PAYMENT"))
}
