// SPDX-License-Identifier: Apache-2.0

package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"strings"
	"time"

	"github.com/google/uuid"
)

type TenantStatus string

const (
	TenantStatusActive    TenantStatus = "active"
	TenantStatusSuspended TenantStatus = "suspended"
	TenantStatusCancelled TenantStatus = "cancelled"
	// TenantStatusPurging is the status of a tenant whose data is being deleted. Only a
	// cancelled tenant gets it, and only the purge takes it back, before it has deleted
	// anything.
	TenantStatusPurging TenantStatus = "purging"
	// TenantStatusPurged is the status of a tenant whose data was deleted. The row that
	// is left keeps the org id, the place in the tree, the slug and the org key: nothing
	// else. It is never changed again.
	TenantStatusPurged TenantStatus = "purged"
)

// Purged reports whether the data of the tenant is being deleted or was deleted. Such a
// tenant is refused everywhere: its charge stations, the callers of the API and every job
// that would write a row for it. The statuses active, suspended and cancelled never
// refuse a charge station.
func (s TenantStatus) Purged() bool {
	return s == TenantStatusPurging || s == TenantStatusPurged
}

// LegacyOrgId owns the rows that existed before tenancy.
const LegacyOrgId = "00000000-0000-0000-0000-000000000000"

var (
	// ErrTenantConflict is returned when the slug, the org key or a hostname of a tenant
	// is already used by another tenant.
	ErrTenantConflict = errors.New("tenant conflict: slug, org_key or hostname used by another tenant")
	// ErrTenantImmutable is returned when a put tries to change the slug or the org key
	// of an existing tenant.
	ErrTenantImmutable = errors.New("tenant slug and org_key are immutable")
	// ErrTenantPurged is returned when a put names a tenant that is being purged or is
	// purged: such a tenant is never changed again.
	ErrTenantPurged = errors.New("tenant is being purged or is purged")
)

// TenantParty is an OCPI party of a tenant. Name, Website, LogoUrl and Status are
// optional: "" when the platform did not send them.
type TenantParty struct {
	Id          string `json:"id"`
	Role        string `json:"role"`         // CPO | EMSP
	CountryCode string `json:"country_code"` // ISO 3166 alpha-2, or XX for internal identities
	PartyId     string `json:"party_id"`     // 3 chars
	Name        string `json:"name,omitempty"`
	Website     string `json:"website,omitempty"`
	LogoUrl     string `json:"logo_url,omitempty"`
	Status      string `json:"status,omitempty"` // active | draft | retired; "" is active
}

// Tenant is the local copy of an organisation that is provisioned by the platform.
type Tenant struct {
	OrgId               string  // UUID
	ParentId            *string // UUID, nil for the root
	Path                string  // ltree text, e.g. "0193b2c4...ab.0193b2c5...cd"
	Slug                string
	OrgKey              string
	Hostnames           []string // lowercase, no port, sorted on write
	Parties             []TenantParty
	EntitlementsVersion int64
	Entitlements        json.RawMessage // full entitlement document as received
	ConfigVersion       int64
	Config              json.RawMessage // full tenant config object as received
	Status              TenantStatus
	CreatedAt           time.Time
	UpdatedAt           time.Time
}

// OrgPathLabel returns the ltree label for an org: lowercase hex UUID without hyphens.
func OrgPathLabel(orgId string) string {
	return strings.ToLower(strings.ReplaceAll(orgId, "-", ""))
}

// OrgIdFromPathLabel is the inverse of OrgPathLabel: it returns the org id of an ltree
// label, as a UUID in its canonical form. A label that OrgPathLabel does not make of a
// UUID (not 32 lowercase hex digits) is an error.
func OrgIdFromPathLabel(label string) (string, error) {
	if len(label) != 32 {
		return "", fmt.Errorf("path label %q is not the label of an org: not 32 hex digits", label)
	}
	for _, c := range []byte(label) {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return "", fmt.Errorf("path label %q is not the label of an org: not lowercase hex", label)
		}
	}
	id, err := uuid.Parse(label)
	if err != nil {
		return "", fmt.Errorf("path label %q is not the label of an org: %w", label, err)
	}
	return id.String(), nil
}

// NormalizeHost lowercases, strips a ":port" suffix and a trailing dot.
func NormalizeHost(host string) string {
	host = strings.TrimSuffix(strings.ToLower(host), ".")
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	return strings.TrimSuffix(host, ".")
}

// TenantStore holds the tenants that the platform provisions. Org ids are UUIDs: they are
// accepted in any case and returned in the canonical lowercase form, and a value that is
// not a UUID is an error. Lookups return (nil, nil) when there is no such tenant.
type TenantStore interface {
	// PutTenant inserts or updates by OrgId. On insert Status is set to active; on update
	// Status is left unchanged. Entitlements/Config are replaced only when the incoming
	// version is >= the stored version (stale documents are ignored, not an error); an
	// empty document is stored as {}. Hostnames are normalized and replaced as a set.
	// Returns ErrTenantImmutable if Slug or OrgKey differ from the stored values,
	// ErrTenantConflict on a uniqueness clash with another tenant. The tenant passed in
	// is not modified. A tenant that is being purged or is purged is not changed:
	// ErrTenantPurged.
	PutTenant(ctx context.Context, tenant *Tenant) error
	GetTenant(ctx context.Context, orgId string) (*Tenant, error)
	// GetTenantByHost normalizes host before the lookup.
	GetTenantByHost(ctx context.Context, host string) (*Tenant, error)
	GetTenantByOrgKey(ctx context.Context, orgKey string) (*Tenant, error)
	// ListTenants pages by OrgId ascending; afterOrgId "" starts at the beginning.
	ListTenants(ctx context.Context, afterOrgId string, limit int) ([]*Tenant, error)
	// ListSubtreeOrgIds returns orgId itself (if provisioned) and every provisioned tenant
	// whose path contains OrgPathLabel(orgId), ordered by org id. Works even if orgId
	// itself is not provisioned here (for example a partner org without cpms), because
	// labels are globally unique. A tenant that is being purged or is purged is left out:
	// it is not a tenant that a caller can reach any more.
	ListSubtreeOrgIds(ctx context.Context, orgId string) ([]string, error)
	// SetTenantStatus sets the status of the tenant and returns (false, nil) if the tenant
	// does not exist. A cancelled tenant is not suspended: asked to be, it stays cancelled
	// and the call returns (true, nil); only setting it active takes a cancellation back.
	// The store decides that and writes in one step, so that a suspension that comes
	// together with a cancellation never undoes it. A call that leaves the status as it
	// is leaves UpdatedAt too.
	//
	// Only active, suspended and cancelled can be set. A tenant that is being purged or is
	// purged is not changed and is answered like one that does not exist: (false, nil).
	SetTenantStatus(ctx context.Context, orgId string, status TenantStatus) (bool, error)
	// BeginTenantPurge makes a cancelled tenant purging, in one step that looks at the
	// status and writes it: a tenant that was resumed a moment ago is not purged.
	// ErrNotFound for an org that is not a tenant, ErrInvalidState for a tenant with any
	// other status than cancelled.
	BeginTenantPurge(ctx context.Context, orgId string) error
	// RevertTenantPurge makes a purging tenant cancelled again. It is for the purge that
	// found, before it deleted anything, that it must not go on: the store refuses it
	// (ErrInvalidState) once a purge job of the org has recorded its first delete
	// (TenantPurgeProgress.CdrsDeleted), and for a tenant that is not purging.
	// ErrNotFound for an org that is not a tenant.
	RevertTenantPurge(ctx context.Context, orgId string) error
	// FinishTenantPurge makes a purging tenant purged and leaves of its row what a purged
	// tenant keeps: the org id, the place in the tree, the slug and the org key. The
	// parties, the entitlements and the config are cleared, and so are the hostnames,
	// unless a charge station whose key starts with the org key of the tenant is in
	// another org now: such a station was transferred, still connects through a hostname
	// of this tenant, and must not lose it. A tenant that is purged already is left as it
	// is. ErrNotFound for an org that is not a tenant, ErrInvalidState for a tenant with
	// any other status.
	FinishTenantPurge(ctx context.Context, orgId string) error
}
