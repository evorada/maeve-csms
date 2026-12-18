// SPDX-License-Identifier: Apache-2.0

package tenancy

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/thoughtworks/maeve-csms/manager/store"
)

// AncestorOrgIds returns the orgs above an org in the tenant tree, the root first, as
// UUIDs in lower case: the labels of the path of its tenant without the last one, which
// is the org itself. It is empty for an org that is not a tenant here, and so in single
// mode, where nothing is above the only org.
//
// What an org may take from the orgs above it is decided with this list, so it only
// answers when it is sure: a tenant store that fails, an org id that is not a UUID and a
// path that is not the path of the org (a label that is no org, a path that does not end
// with the org or names it twice) are errors, never a shorter list.
func AncestorOrgIds(ctx context.Context, tenants store.TenantStore, orgId string) ([]string, error) {
	if tenants == nil {
		return nil, errors.New("ancestors of an org: no tenant store")
	}
	tenant, err := tenants.GetTenant(ctx, orgId)
	if err != nil {
		return nil, fmt.Errorf("ancestors of org %s: %w", orgId, err)
	}
	if tenant == nil {
		return []string{}, nil
	}
	return TenantAncestorOrgIds(tenant)
}

// TenantAncestorOrgIds returns the orgs above a tenant, as AncestorOrgIds does, from the
// path of the tenant: for a caller that has looked the tenant up and must tell an org
// without orgs above it from an org that is not a tenant.
func TenantAncestorOrgIds(tenant *store.Tenant) ([]string, error) {
	if tenant == nil {
		return nil, errors.New("ancestors of an org: no tenant")
	}
	var err error
	labels := strings.Split(tenant.Path, ".")
	orgIds := make([]string, len(labels))
	for i, label := range labels {
		if orgIds[i], err = store.OrgIdFromPathLabel(label); err != nil {
			return nil, fmt.Errorf("ancestors of org %s: %w", tenant.OrgId, err)
		}
	}
	own := normalizeOrgId(tenant.OrgId)
	ancestors := orgIds[:len(orgIds)-1]
	if orgIds[len(orgIds)-1] != own || slices.Contains(ancestors, own) {
		return nil, fmt.Errorf("ancestors of org %s: the path of the tenant is not a path to the org", tenant.OrgId)
	}
	return ancestors, nil
}
