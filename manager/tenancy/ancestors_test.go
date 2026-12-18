// SPDX-License-Identifier: Apache-2.0

package tenancy_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/store/inmemory"
	"github.com/thoughtworks/maeve-csms/manager/tenancy"
	"k8s.io/utils/clock"
)

const (
	ancestorRoot       = "0193b2c8-0000-7000-8000-00000000000a"
	ancestorParent     = "0193b2c8-0000-7000-8000-00000000000b"
	ancestorChild      = "0193b2c8-0000-7000-8000-00000000000c"
	ancestorGrandchild = "0193b2c8-0000-7000-8000-00000000000d"
	ancestorUnknown    = "0193b2c8-0000-7000-8000-0000000000ff"
)

func ancestorPath(orgIds ...string) string {
	labels := make([]string, len(orgIds))
	for i, orgId := range orgIds {
		labels[i] = store.OrgPathLabel(orgId)
	}
	return strings.Join(labels, ".")
}

// failingTenants is a tenant store that cannot be read.
type failingTenants struct {
	store.TenantStore
	err error
}

func (f failingTenants) GetTenant(context.Context, string) (*store.Tenant, error) {
	return nil, f.err
}

// fixedTenants answers every lookup with one tenant, whatever is stored.
type fixedTenants struct {
	store.TenantStore
	tenant *store.Tenant
}

func (f fixedTenants) GetTenant(context.Context, string) (*store.Tenant, error) {
	return f.tenant, nil
}

func TestAncestorOrgIds(t *testing.T) {
	ctx := context.Background()
	tenants := inmemory.NewStore(clock.RealClock{})
	// the root is above the others but is not a tenant here
	for i, tenant := range []*store.Tenant{
		{OrgId: ancestorParent, Path: ancestorPath(ancestorRoot, ancestorParent)},
		{OrgId: ancestorChild, Path: ancestorPath(ancestorRoot, ancestorParent, ancestorChild)},
		{OrgId: ancestorGrandchild, Path: ancestorPath(ancestorRoot, ancestorParent, ancestorChild, ancestorGrandchild)},
		{OrgId: orgC, Path: ancestorPath(orgC)},
	} {
		tenant.Slug = "tenant-" + string(rune('a'+i))
		tenant.OrgKey = strings.Repeat(string(rune('a'+i)), 4)
		require.NoError(t, tenants.PutTenant(ctx, tenant))
	}

	for name, tc := range map[string]struct {
		orgId string
		want  []string
	}{
		"the root first":               {ancestorGrandchild, []string{ancestorRoot, ancestorParent, ancestorChild}},
		"a tenant in the middle":       {ancestorChild, []string{ancestorRoot, ancestorParent}},
		"below an org without tenant":  {ancestorParent, []string{ancestorRoot}},
		"a tenant on its own":          {orgC, []string{}},
		"an org id in upper case":      {strings.ToUpper(ancestorChild), []string{ancestorRoot, ancestorParent}},
		"an org that is no tenant":     {ancestorUnknown, []string{}},
		"the root, which is no tenant": {ancestorRoot, []string{}},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := tenancy.AncestorOrgIds(ctx, tenants, tc.orgId)
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}

	t.Run("the org itself and the orgs below it are never among them", func(t *testing.T) {
		for _, orgId := range []string{ancestorParent, ancestorChild, ancestorGrandchild} {
			got, err := tenancy.AncestorOrgIds(ctx, tenants, orgId)
			require.NoError(t, err)
			assert.NotContains(t, got, orgId)
		}
		got, err := tenancy.AncestorOrgIds(ctx, tenants, ancestorParent)
		require.NoError(t, err)
		assert.NotContains(t, got, ancestorChild)
		assert.NotContains(t, got, ancestorGrandchild)
	})
}

func TestAncestorOrgIdsFailsInsteadOfGuessing(t *testing.T) {
	ctx := context.Background()
	tenants := inmemory.NewStore(clock.RealClock{})

	t.Run("an org id that is not a UUID", func(t *testing.T) {
		for _, orgId := range []string{"", "org001", "*", store.OrgPathLabel(ancestorChild) + ".*"} {
			got, err := tenancy.AncestorOrgIds(ctx, tenants, orgId)
			assert.Error(t, err, "org id %q", orgId)
			assert.Nil(t, got, "org id %q", orgId)
		}
	})

	t.Run("a tenant store that fails", func(t *testing.T) {
		down := errors.New("database is down")
		got, err := tenancy.AncestorOrgIds(ctx, failingTenants{err: down}, ancestorChild)
		assert.ErrorIs(t, err, down)
		assert.Nil(t, got)
	})

	t.Run("no tenant store", func(t *testing.T) {
		got, err := tenancy.AncestorOrgIds(ctx, nil, ancestorChild)
		assert.Error(t, err)
		assert.Nil(t, got)
	})

	t.Run("a path that is not the path of the org", func(t *testing.T) {
		for name, path := range map[string]string{
			"empty":                     "",
			"a label that is no org":    "partner." + store.OrgPathLabel(ancestorChild),
			"a label in upper case":     strings.ToUpper(store.OrgPathLabel(ancestorParent)) + "." + store.OrgPathLabel(ancestorChild),
			"an empty label":            store.OrgPathLabel(ancestorParent) + ".." + store.OrgPathLabel(ancestorChild),
			"ends with another org":     ancestorPath(ancestorParent, ancestorChild, ancestorGrandchild),
			"does not name the org":     ancestorPath(ancestorRoot, ancestorParent),
			"names the org twice":       ancestorPath(ancestorChild, ancestorParent, ancestorChild),
			"a wildcard":                "*." + store.OrgPathLabel(ancestorChild),
			"hyphenated ids as labels":  ancestorParent + "." + ancestorChild,
			"white space around a path": " " + ancestorPath(ancestorParent, ancestorChild),
		} {
			tenant := &store.Tenant{OrgId: ancestorChild, Path: path}
			got, err := tenancy.AncestorOrgIds(ctx, fixedTenants{tenant: tenant}, ancestorChild)
			assert.Error(t, err, name)
			assert.Nil(t, got, name)
		}
	})
}

func TestTenantAncestorOrgIds(t *testing.T) {
	got, err := tenancy.TenantAncestorOrgIds(&store.Tenant{
		OrgId: ancestorChild, Path: ancestorPath(ancestorRoot, ancestorParent, ancestorChild),
	})
	require.NoError(t, err)
	assert.Equal(t, []string{ancestorRoot, ancestorParent}, got)

	got, err = tenancy.TenantAncestorOrgIds(&store.Tenant{OrgId: ancestorChild, Path: ancestorPath(ancestorChild)})
	require.NoError(t, err)
	assert.Empty(t, got)

	// no tenant and a path of another org are errors, never an empty list
	for _, tenant := range []*store.Tenant{nil, {OrgId: ancestorChild, Path: ancestorPath(ancestorRoot, ancestorParent)}, {OrgId: ancestorChild}} {
		got, err = tenancy.TenantAncestorOrgIds(tenant)
		require.Error(t, err)
		assert.Nil(t, got)
	}
}
