// SPDX-License-Identifier: Apache-2.0

package files

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/google/uuid"

	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/tenancy"
)

// UsableBy reports whether an org may use a file: read it, and name it in a command to
// one of its charge stations. The owner may. Of the other orgs only those below the owner
// in the tenant tree may, and only when the kind of the file is inherited
// (store.FileKind.Inherited: firmware). So an org next to the owner never may, an org
// above the owner never may use what an org below it owns, and diagnostics and logs never
// leave their org.
//
// It answers true only when it is sure. The owner uses its own files whether it is a
// tenant here or not (in single mode there are no tenants). An org that asks for the file
// of another org must be a tenant: for one that is not, the answer is false together with
// ErrUnknownOrg, and so it is, with the error, when the tenant store fails, when the path
// of the tenant is not a path to the org, or when an org id is not a UUID.
func UsableBy(ctx context.Context, tenants store.TenantStore, f *store.FileRecord, orgId string) (bool, error) {
	if f == nil {
		return false, errors.New("usable by: no file")
	}
	owner, err := uuid.Parse(f.OrgId)
	if err != nil {
		return false, fmt.Errorf("usable by: the org of file %s is not a UUID", f.Id)
	}
	asking, err := uuid.Parse(orgId)
	if err != nil {
		return false, errors.New("usable by: the org id is not a UUID")
	}
	if owner == asking {
		// no look at the tenants: in single mode there are none
		return true, nil
	}
	if !f.Kind.Inherited() {
		return false, nil
	}
	if tenants == nil {
		return false, errors.New("usable by: no tenant store")
	}
	tenant, err := tenants.GetTenant(ctx, asking.String())
	if err != nil {
		return false, fmt.Errorf("usable by: %w", err)
	}
	if tenant == nil {
		return false, fmt.Errorf("usable by: %w: %s", ErrUnknownOrg, asking)
	}
	ancestors, err := tenancy.TenantAncestorOrgIds(tenant)
	if err != nil {
		return false, fmt.Errorf("usable by: %w", err)
	}
	return slices.Contains(ancestors, owner.String()), nil
}

// Manageable reports whether a caller may change a file (complete its upload, delete it):
// the org that owns the file must be in the scope of the caller (tenancy.Scoper.InScope).
// That a caller may use a file of an org above it never makes the file manageable. When
// the scope cannot be read the answer is false together with the error.
func Manageable(ctx context.Context, scoper *tenancy.Scoper, p *tenancy.Principal, f *store.FileRecord) (bool, error) {
	if scoper == nil || p == nil || f == nil {
		return false, nil
	}
	inScope, err := scoper.InScope(ctx, p, f.OrgId)
	if err != nil {
		return false, fmt.Errorf("manageable: %w", err)
	}
	return inScope, nil
}
