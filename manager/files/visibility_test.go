// SPDX-License-Identifier: Apache-2.0

package files_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thoughtworks/maeve-csms/manager/files"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/tenancy"
)

// countingTenants counts the lookups of tenants, and fails them when it has an error.
type countingTenants struct {
	store.TenantStore
	lookups int
	err     error
}

func (c *countingTenants) GetTenant(ctx context.Context, orgId string) (*store.Tenant, error) {
	c.lookups++
	if c.err != nil {
		return nil, c.err
	}
	return c.TenantStore.GetTenant(ctx, orgId)
}

func (c *countingTenants) ListSubtreeOrgIds(ctx context.Context, orgId string) ([]string, error) {
	if c.err != nil {
		return nil, c.err
	}
	return c.TenantStore.ListSubtreeOrgIds(ctx, orgId)
}

// oneTenant answers every lookup with the same tenant.
type oneTenant struct {
	store.TenantStore
	tenant *store.Tenant
}

func (o oneTenant) GetTenant(context.Context, string) (*store.Tenant, error) { return o.tenant, nil }

func fileOf(orgId string, kind store.FileKind) *store.FileRecord {
	return &store.FileRecord{Id: "0193b2d4-0000-7000-8000-000000000001", OrgId: orgId, Kind: kind, Status: store.FileStatusAvailable}
}

func TestUsableBy(t *testing.T) {
	ctx := context.Background()
	tenants := newTenants(t)
	all := []string{orgP, orgC1, orgC2, orgG, orgX, orgNone}

	for name, tc := range map[string]struct {
		file     *store.FileRecord
		usableBy []string
	}{
		"firmware of the top org: by itself and all below it":             {fileOf(orgP, store.FileKindFirmware), []string{orgP, orgC1, orgC2, orgG}},
		"firmware of a child: by itself and its child, not by its parent": {fileOf(orgC1, store.FileKindFirmware), []string{orgC1, orgG}},
		"firmware of the other child: by itself only":                     {fileOf(orgC2, store.FileKindFirmware), []string{orgC2}},
		"firmware of the grandchild: by itself only":                      {fileOf(orgG, store.FileKindFirmware), []string{orgG}},
		"firmware of a tenant on its own":                                 {fileOf(orgX, store.FileKindFirmware), []string{orgX}},
		"firmware of an org that is no tenant":                            {fileOf(orgNone, store.FileKindFirmware), []string{orgNone}},
		"diagnostics of the top org: by itself only":                      {fileOf(orgP, store.FileKindDiagnostics), []string{orgP}},
		"a log of the top org: by itself only":                            {fileOf(orgP, store.FileKindLog), []string{orgP}},
		"diagnostics of a child: not by its child, not by its parent":     {fileOf(orgC1, store.FileKindDiagnostics), []string{orgC1}},
		"a log of the grandchild":                                         {fileOf(orgG, store.FileKindLog), []string{orgG}},
		"a kind that is not known: by its owner only":                     {fileOf(orgP, "export"), []string{orgP}},
	} {
		t.Run(name, func(t *testing.T) {
			for _, orgId := range all {
				usable, err := files.UsableBy(ctx, tenants, tc.file, orgId)
				// an org that is no tenant gets nothing that would come from above, and
				// is told why
				if orgId == orgNone && tc.file.OrgId != orgNone && tc.file.Kind.Inherited() {
					require.ErrorIs(t, err, files.ErrUnknownOrg, "asked by %s", orgId)
					assert.False(t, usable)
					continue
				}
				require.NoError(t, err)
				assert.Equal(t, strings.Contains(strings.Join(tc.usableBy, " "), orgId), usable, "asked by %s", orgId)
			}
		})
	}

	t.Run("the ids are compared whatever their case", func(t *testing.T) {
		usable, err := files.UsableBy(ctx, tenants, fileOf(strings.ToUpper(orgP), store.FileKindFirmware), strings.ToUpper(orgG))
		require.NoError(t, err)
		assert.True(t, usable)
		usable, err = files.UsableBy(ctx, tenants, fileOf(strings.ToUpper(orgP), store.FileKindLog), orgP)
		require.NoError(t, err)
		assert.True(t, usable)
	})

	t.Run("the owner needs no tenant store", func(t *testing.T) {
		counting := &countingTenants{TenantStore: tenants, err: errors.New("store is down")}
		for _, kind := range store.FileKinds() {
			usable, err := files.UsableBy(ctx, counting, fileOf(orgC1, kind), orgC1)
			require.NoError(t, err)
			assert.True(t, usable)
		}
		usable, err := files.UsableBy(ctx, nil, fileOf(orgC1, store.FileKindLog), orgC1)
		require.NoError(t, err)
		assert.True(t, usable)
		assert.Zero(t, counting.lookups)
	})

	t.Run("what never leaves its org needs no tenant store either", func(t *testing.T) {
		counting := &countingTenants{TenantStore: tenants, err: errors.New("store is down")}
		usable, err := files.UsableBy(ctx, counting, fileOf(orgP, store.FileKindDiagnostics), orgC1)
		require.NoError(t, err)
		assert.False(t, usable)
		assert.Zero(t, counting.lookups)
	})

	t.Run("a tenant store that fails answers no, with the error", func(t *testing.T) {
		failure := errors.New("store is down")
		usable, err := files.UsableBy(ctx, &countingTenants{TenantStore: tenants, err: failure}, fileOf(orgP, store.FileKindFirmware), orgC1)
		require.ErrorIs(t, err, failure)
		assert.False(t, usable)

		usable, err = files.UsableBy(ctx, nil, fileOf(orgP, store.FileKindFirmware), orgC1)
		require.Error(t, err)
		assert.False(t, usable)
	})

	t.Run("a path that cannot be read answers no, with the error", func(t *testing.T) {
		for name, path := range map[string]string{
			"a label that is no org":          "not-an-org." + store.OrgPathLabel(orgC1),
			"a path that ends with another":   orgPath(orgP, orgC1, orgG),
			"a path that names the org twice": orgPath(orgC1, orgP, orgC1),
			"no path":                         "",
			"an empty label":                  store.OrgPathLabel(orgP) + ".." + store.OrgPathLabel(orgC1),
		} {
			broken := oneTenant{tenant: &store.Tenant{OrgId: orgC1, Path: path}}
			usable, err := files.UsableBy(ctx, broken, fileOf(orgP, store.FileKindFirmware), orgC1)
			require.Error(t, err, name)
			assert.False(t, usable, name)
		}
	})

	t.Run("ids that are none answer no, with an error", func(t *testing.T) {
		for _, orgId := range []string{"", "p", "*", orgP + "/", "%"} {
			usable, err := files.UsableBy(ctx, tenants, fileOf(orgP, store.FileKindFirmware), orgId)
			require.Error(t, err, "%q", orgId)
			assert.False(t, usable)
		}
		usable, err := files.UsableBy(ctx, tenants, fileOf("", store.FileKindFirmware), orgP)
		require.Error(t, err)
		assert.False(t, usable)
		// an owner and an asking org that are both no ids are not "the same org"
		usable, err = files.UsableBy(ctx, tenants, fileOf("", store.FileKindFirmware), "")
		require.Error(t, err)
		assert.False(t, usable)
		usable, err = files.UsableBy(ctx, tenants, nil, orgP)
		require.Error(t, err)
		assert.False(t, usable)
	})
}

func TestManageable(t *testing.T) {
	ctx := context.Background()
	tenants := newTenants(t)
	scoper := &tenancy.Scoper{Mode: tenancy.ModeMulti, Tenants: tenants}
	principal := func(orgId string, scope tenancy.OrgScope) *tenancy.Principal {
		return &tenancy.Principal{Subject: "user:test", OrgId: orgId, OrgScope: scope}
	}

	for name, tc := range map[string]struct {
		caller *tenancy.Principal
		owner  string
		want   bool
	}{
		"its own file, scope self":                              {principal(orgC1, tenancy.OrgScopeSelf), orgC1, true},
		"its own file, scope subtree":                           {principal(orgC1, tenancy.OrgScopeSubtree), orgC1, true},
		"a child on the file of its parent, scope self":         {principal(orgC1, tenancy.OrgScopeSelf), orgP, false},
		"a child on the file of its parent, scope subtree":      {principal(orgC1, tenancy.OrgScopeSubtree), orgP, false},
		"a grandchild on the file of the top org":               {principal(orgG, tenancy.OrgScopeSubtree), orgP, false},
		"the parent on the file of a child, scope subtree":      {principal(orgP, tenancy.OrgScopeSubtree), orgC1, true},
		"the parent on the file of a grandchild, scope subtree": {principal(orgP, tenancy.OrgScopeSubtree), orgG, true},
		"the parent on the file of a child, scope self":         {principal(orgP, tenancy.OrgScopeSelf), orgC1, false},
		"a child on the file of the other child":                {principal(orgC1, tenancy.OrgScopeSubtree), orgC2, false},
		"a child on the file of its own child":                  {principal(orgC1, tenancy.OrgScopeSubtree), orgG, true},
		"a tenant on its own on the file of another":            {principal(orgX, tenancy.OrgScopeSubtree), orgP, false},
		"a scope that is not known":                             {principal(orgP, "all"), orgP, false},
		"a caller without an org":                               {principal("", tenancy.OrgScopeSubtree), orgP, false},
		"a file without an org":                                 {principal(orgP, tenancy.OrgScopeSubtree), "", false},
	} {
		t.Run(name, func(t *testing.T) {
			// that the caller may use firmware of an org above it changes nothing
			for _, kind := range store.FileKinds() {
				manageable, err := files.Manageable(ctx, scoper, tc.caller, fileOf(tc.owner, kind))
				require.NoError(t, err)
				assert.Equal(t, tc.want, manageable, kind)
			}
		})
	}

	t.Run("nothing to decide on answers no", func(t *testing.T) {
		file := fileOf(orgP, store.FileKindFirmware)
		caller := principal(orgP, tenancy.OrgScopeSubtree)
		for _, tc := range []struct {
			scoper *tenancy.Scoper
			caller *tenancy.Principal
			file   *store.FileRecord
		}{{nil, caller, file}, {scoper, nil, file}, {scoper, caller, nil}} {
			manageable, err := files.Manageable(ctx, tc.scoper, tc.caller, tc.file)
			require.NoError(t, err)
			assert.False(t, manageable)
		}
	})

	t.Run("a tenant store that fails answers no, with the error", func(t *testing.T) {
		failure := errors.New("store is down")
		failing := &tenancy.Scoper{Mode: tenancy.ModeMulti, Tenants: &countingTenants{TenantStore: tenants, err: failure}}
		manageable, err := files.Manageable(ctx, failing, principal(orgP, tenancy.OrgScopeSubtree), fileOf(orgC1, store.FileKindFirmware))
		require.ErrorIs(t, err, failure)
		assert.False(t, manageable)
	})

	t.Run("single mode: the files of the one org", func(t *testing.T) {
		single := &tenancy.Scoper{Mode: tenancy.ModeSingle, DefaultOrgId: orgP}
		manageable, err := files.Manageable(ctx, single, principal(orgP, tenancy.OrgScopeSelf), fileOf(orgP, store.FileKindLog))
		require.NoError(t, err)
		assert.True(t, manageable)
		manageable, err = files.Manageable(ctx, single, principal(orgP, tenancy.OrgScopeSelf), fileOf(orgC1, store.FileKindLog))
		require.NoError(t, err)
		assert.False(t, manageable)
		manageable, err = files.Manageable(ctx, single, principal(orgC1, tenancy.OrgScopeSelf), fileOf(orgP, store.FileKindLog))
		require.NoError(t, err)
		assert.False(t, manageable)
	})
}
