// SPDX-License-Identifier: Apache-2.0

package controlplane_test

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/utils/clock"

	"github.com/thoughtworks/maeve-csms/manager/events/eventstest"
	"github.com/thoughtworks/maeve-csms/manager/store"
)

// tariffSyncs records the orgs whose charge stations are configured with their tariffs.
type tariffSyncs struct {
	mu   sync.Mutex
	orgs []string
}

func (s *tariffSyncs) SyncOrgInBackground(_ context.Context, orgId string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.orgs = append(s.orgs, orgId)
}

func (s *tariffSyncs) synced() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.orgs...)
}

// The charge stations of a tenant whose default tariff changed are configured with their
// tariffs again, whatever the status of the tenant is.
func TestPutTenantConfiguresTheStationsWhenTheDefaultTariffChanges(t *testing.T) {
	const (
		tariff1 = "0193b2d8-0000-7000-8000-0000000000f1"
		tariff2 = "0193b2d8-0000-7000-8000-0000000000f2"
	)
	f := newFixture(t)
	syncs := &tariffSyncs{}
	f.server.TariffSync = syncs
	put := func(t *testing.T, config map[string]any) {
		t.Helper()
		changes := map[string]any{}
		if config != nil {
			changes["config"] = config
		}
		rr := f.put(orgA, tenantDocument(t, orgA, changes))
		require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	}

	put(t, nil)
	put(t, map[string]any{"version": 1, "default_security_profile": "SP2"})
	assert.Empty(t, syncs.synced(), "no default tariff")

	put(t, map[string]any{"version": 2, "default_tariff_ref": tariff1})
	assert.Equal(t, []string{orgA}, syncs.synced())

	put(t, map[string]any{"version": 2, "default_tariff_ref": tariff1})
	put(t, map[string]any{"version": 1, "default_tariff_ref": tariff2})
	assert.Len(t, syncs.synced(), 1, "the same default tariff, and an older config that is not stored")

	put(t, map[string]any{"version": 3, "default_tariff_ref": tariff2})
	assert.Len(t, syncs.synced(), 2)

	rr := f.do(http.MethodPost, "/tenants/"+orgA+":suspend", f.provisioner(), "")
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	put(t, map[string]any{"version": 4})
	assert.Equal(t, []string{orgA, orgA, orgA}, syncs.synced(), "a suspended tenant without its default tariff")
}

// Another default tariff is an event of the transaction that stores the tenant, so that
// the peers of the tenant hear of it; the event fails the request when it cannot be
// stored, and the platform sends the tenant again.
func TestPutTenantEmitsTheChangeOfTheDefaultTariff(t *testing.T) {
	const (
		tariff1 = "0193b2d8-0000-7000-8000-0000000000f1"
		tariff2 = "0193b2d8-0000-7000-8000-0000000000f2"
	)
	f := newFixture(t)
	emitted := eventstest.New(f.engine, "", clock.RealClock{})
	f.server.Events = emitted.Events
	f.server.Stations = emitted.Engine(f.engine)
	put := func(t *testing.T, config map[string]any) []*store.OutboxEvent {
		t.Helper()
		rr := f.put(orgA, tenantDocument(t, orgA, map[string]any{"config": config}))
		require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
		return emitted.Take(t)
	}

	assert.Empty(t, put(t, map[string]any{"version": 1}), "a new tenant without a default tariff")
	for _, change := range []struct {
		config map[string]any
		want   string
	}{
		{map[string]any{"version": 2, "default_tariff_ref": tariff1}, `{"tariff_id":"` + tariff1 + `","previous_tariff_id":null}`},
		{map[string]any{"version": 2, "default_tariff_ref": tariff1}, ""},
		{map[string]any{"version": 1, "default_tariff_ref": tariff2}, ""},
		{map[string]any{"version": 3, "default_tariff_ref": tariff2}, `{"tariff_id":"` + tariff2 + `","previous_tariff_id":"` + tariff1 + `"}`},
		{map[string]any{"version": 4}, `{"tariff_id":null,"previous_tariff_id":"` + tariff2 + `"}`},
	} {
		evs := put(t, change.config)
		if change.want == "" {
			assert.Empty(t, evs, change.config)
			continue
		}
		require.Equal(t, []string{"tenant.default_tariff_changed"}, eventstest.Types(evs))
		assert.Equal(t, orgA, evs[0].OrgId)
		assert.Equal(t, "urn:cpms:"+orgA+":tenant/"+orgA, evs[0].Subject)
		assert.JSONEq(t, change.want, string(evs[0].Data))
	}
	assert.Zero(t, emitted.Events.OutsideTx())

	emitted.Events.Err = errors.New("the outbox cannot be written")
	rr := f.put(orgA, tenantDocument(t, orgA, map[string]any{"config": map[string]any{"version": 5, "default_tariff_ref": tariff1}}))
	assert.Equal(t, http.StatusInternalServerError, rr.Code, rr.Body.String())
}
