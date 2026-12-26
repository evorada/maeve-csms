// SPDX-License-Identifier: Apache-2.0

package controlplane_test

import (
	"context"
	"net/http"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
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
