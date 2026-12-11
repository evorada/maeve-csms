// SPDX-License-Identifier: Apache-2.0

package files_test

import (
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"k8s.io/utils/clock"

	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/store/inmemory"
)

// The orgs of the tests: the tenant P with the tenants C1 and C2 below it, the tenant G
// below C1, the tenant X on its own, and an org that is not a tenant.
const (
	orgP    = "0193b2d3-0000-7000-8000-0000000000a0"
	orgC1   = "0193b2d3-0000-7000-8000-0000000000a1"
	orgC2   = "0193b2d3-0000-7000-8000-0000000000a2"
	orgG    = "0193b2d3-0000-7000-8000-0000000000a3"
	orgX    = "0193b2d3-0000-7000-8000-0000000000b0"
	orgNone = "0193b2d3-0000-7000-8000-0000000000ff"
)

func orgPath(orgIds ...string) string {
	labels := make([]string, len(orgIds))
	for i, orgId := range orgIds {
		labels[i] = store.OrgPathLabel(orgId)
	}
	return strings.Join(labels, ".")
}

// putTenants stores the tenant tree of the tests.
func putTenants(t testing.TB, engine *inmemory.Store) {
	t.Helper()
	parentOf := func(orgId string) *string { return &orgId }
	for i, tenant := range []*store.Tenant{
		{OrgId: orgP, Path: orgPath(orgP)},
		{OrgId: orgC1, ParentId: parentOf(orgP), Path: orgPath(orgP, orgC1)},
		{OrgId: orgC2, ParentId: parentOf(orgP), Path: orgPath(orgP, orgC2)},
		{OrgId: orgG, ParentId: parentOf(orgC1), Path: orgPath(orgP, orgC1, orgG)},
		{OrgId: orgX, Path: orgPath(orgX)},
	} {
		tenant.Slug = "tenant-" + string(rune('a'+i))
		tenant.OrgKey = strings.Repeat(string(rune('a'+i)), 4)
		tenant.Status = store.TenantStatusActive
		require.NoError(t, engine.PutTenant(context.Background(), tenant))
	}
}

// newTenants returns an in-memory store with the tenant tree of the tests.
func newTenants(t testing.TB) *inmemory.Store {
	t.Helper()
	engine := inmemory.NewStore(clock.RealClock{})
	putTenants(t, engine)
	return engine
}
