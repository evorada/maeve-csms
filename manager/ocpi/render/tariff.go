// SPDX-License-Identifier: Apache-2.0

package render

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/tariffs"
	"github.com/thoughtworks/maeve-csms/manager/tenancy"
)

// VisibleTariff reports whether a connection may see a tariff: one of the party of the
// connection that is not deleted, and only for the connection of the ad hoc payments of
// the platform one of the type AD_HOC_PAYMENT (row 12-5). It decides what GET /tariffs
// lists, what is pushed and which tariff_ids a connector has.
func VisibleTariff(conn *store.OcpiConnection, t *store.Tariff) bool {
	return t.DeletedAt == nil && t.Current != nil && strings.EqualFold(t.OrgId, conn.OrgId) && t.PartyRef == conn.PartyRef &&
		VisibleTariffVersion(conn, t.Current)
}

// VisibleTariffVersion reports whether a connection of the party of a tariff may see the
// tariff while it has the version.
func VisibleTariffVersion(conn *store.OcpiConnection, v *store.TariffVersion) bool {
	return v.Type == nil || *v.Type != store.TariffTypeAdHocPayment || adhoc(conn)
}

// adhoc reports whether the sessions of the peer are ad hoc payments of the platform.
func adhoc(conn *store.OcpiConnection) bool {
	return conn.Kind == store.OcpiConnectionKindInternal && conn.Purpose == store.OcpiConnectionPurposeAdhoc
}

// TenantConfigs reads the config of a tenant from the store. The configs that the rest of
// the manager uses are cached, so another replica could render a location without the
// change that the location is pushed for.
type TenantConfigs struct {
	Tenants store.TenantStore
}

// ConfigForOrg returns the config of the tenant of the org: the zero config, which has no
// default tariff, when there is no tenant or its config cannot be read.
func (c TenantConfigs) ConfigForOrg(ctx context.Context, orgId string) (*tenancy.TenantConfig, error) {
	tenant, err := c.Tenants.GetTenant(ctx, orgId)
	if err != nil {
		return nil, fmt.Errorf("read the tenant %s: %w", orgId, err)
	}
	if tenant == nil {
		return &tenancy.TenantConfig{}, nil
	}
	cfg, err := tenancy.ParseConfig(tenant.Config)
	if err != nil {
		return &tenancy.TenantConfig{}, nil
	}
	return cfg, nil
}

// connectorTariff is the tariff that the sessions of the peer at the connector start with
// now.
func (r *LocationRenderer) connectorTariff(ctx context.Context, conn *store.OcpiConnection, loc *store.AssetLocation, c *store.AssetConnector) (*tariffs.ConnectorTariff, error) {
	tariff, err := r.Tariffs.ForConnector(ctx, loc.OrgId, loc, c, adhoc(conn), r.Clock.Now())
	if err != nil {
		return nil, fmt.Errorf("tariff of the connector %s: %w", c.Id, err)
	}
	return tariff, nil
}

// NextTariffChange is the next time that the tariff_ids of the location change because a
// tariff starts or ends, which no event tells; zero when there is none.
func (r *LocationRenderer) NextTariffChange(ctx context.Context, conn *store.OcpiConnection, loc *store.AssetLocation) (time.Time, error) {
	var next time.Time
	if r.Tariffs == nil || loc.DeletedAt != nil {
		return next, nil
	}
	evses, err := r.Assets.ListAssetEvsesForLocation(ctx, loc.Id)
	if err != nil {
		return next, fmt.Errorf("EVSEs of location %s: %w", loc.Id, err)
	}
	for _, e := range evses {
		for _, c := range e.Connectors {
			tariff, err := r.connectorTariff(ctx, conn, loc, c)
			if err != nil {
				return next, err
			}
			if !tariff.Until.IsZero() && (next.IsZero() || tariff.Until.Before(next)) {
				next = tariff.Until
			}
		}
	}
	return next, nil
}

// VisibleTariffs returns the tariffs that the connection sees, ordered by id.
func VisibleTariffs(ctx context.Context, tariffs store.TariffStore, conn *store.OcpiConnection) ([]*store.Tariff, error) {
	visible := []*store.Tariff{}
	filter := store.TariffFilter{OrgIds: []string{conn.OrgId}, PartyRef: &conn.PartyRef, Page: store.PageRequest{Limit: store.MaxPageLimit}}
	for {
		page, next, err := tariffs.ListTariffs(ctx, filter)
		if err != nil {
			return nil, fmt.Errorf("list the tariffs of the party %s: %w", conn.PartyRef, err)
		}
		for _, t := range page {
			if VisibleTariff(conn, t) {
				visible = append(visible, t)
			}
		}
		if next == "" {
			return visible, nil
		}
		filter.Page.Cursor = next
	}
}
