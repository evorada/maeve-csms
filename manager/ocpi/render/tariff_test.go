// SPDX-License-Identifier: Apache-2.0

package render_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thoughtworks/maeve-csms/manager/ocpi/render"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/tariffs"
)

// tariff adds a tariff of the party with a price of 0.30 per kWh.
func (f *fixture) tariff(t *testing.T, partyRef, ocpiId string, change func(v *store.TariffVersion)) *store.Tariff {
	t.Helper()
	v := &store.TariffVersion{Currency: "EUR", CreatedBy: "user:alice",
		Elements: []store.TariffElement{{PriceComponents: []store.PriceComponent{{Type: store.PriceComponentEnergy, Price: 3000, StepSize: 1}}}}}
	if change != nil {
		change(v)
	}
	tariff := &store.Tariff{OrgId: orgId, PartyRef: partyRef, OcpiId: ocpiId, Name: ocpiId}
	require.NoError(t, f.store.CreateTariff(context.Background(), tariff, v))
	return tariff
}

func adhocPayment(v *store.TariffVersion) { v.Type = ptr(store.TariffTypeAdHocPayment) }

// setDefaultTariff stores the tenant with the tariff as its default one; nil for none.
func (f *fixture) setDefaultTariff(t *testing.T, tariff *store.Tariff) {
	t.Helper()
	config := `{"version": 1}`
	if tariff != nil {
		config = `{"version": 1, "default_tariff_ref": "` + tariff.Id + `"}`
	}
	require.NoError(t, f.store.PutTenant(context.Background(), &store.Tenant{OrgId: orgId, Path: store.OrgPathLabel(orgId),
		Slug: "acme", OrgKey: "acme01", Config: json.RawMessage(config)}))
}

// tariffIds are the tariff_ids of the first connector of the location as the connection
// gets it.
func (f *fixture) tariffIds(t *testing.T, conn *store.OcpiConnection, loc *store.AssetLocation) []string {
	t.Helper()
	out, err := f.renderer.Location(context.Background(), f.party, conn, loc)
	require.NoError(t, err)
	validate(t, "Location", out)
	return out.Evses[0].Connectors[0].TariffIds
}

func TestVisibleTariff(t *testing.T) {
	regular := &store.Tariff{OrgId: orgId, PartyRef: "party-a", Current: &store.TariffVersion{}}
	payment := &store.Tariff{OrgId: orgId, PartyRef: "party-a", Current: &store.TariffVersion{Type: ptr(store.TariffTypeAdHocPayment)}}
	deleted := &store.Tariff{OrgId: orgId, PartyRef: "party-a", Current: &store.TariffVersion{}, DeletedAt: ptr(now)}
	ofAnotherParty := &store.Tariff{OrgId: orgId, PartyRef: "party-b", Current: &store.TariffVersion{}}
	conn := func(kind store.OcpiConnectionKind, purpose store.OcpiConnectionPurpose) *store.OcpiConnection {
		return &store.OcpiConnection{OrgId: orgId, PartyRef: "party-a", Kind: kind, Purpose: purpose}
	}
	for name, tc := range map[string]struct {
		conn  *store.OcpiConnection
		adhoc bool
	}{
		"direct":                 {conn(store.OcpiConnectionKindDirect, store.OcpiConnectionPurposeRoaming), false},
		"hub":                    {conn(store.OcpiConnectionKindHub, store.OcpiConnectionPurposeRoaming), false},
		"internal":               {conn(store.OcpiConnectionKindInternal, store.OcpiConnectionPurposeRoaming), false},
		"internal ad hoc":        {conn(store.OcpiConnectionKindInternal, store.OcpiConnectionPurposeAdhoc), true},
		"direct that says adhoc": {conn(store.OcpiConnectionKindDirect, store.OcpiConnectionPurposeAdhoc), false},
	} {
		assert.True(t, render.VisibleTariff(tc.conn, regular), name)
		assert.Equal(t, tc.adhoc, render.VisibleTariff(tc.conn, payment), name)
		assert.False(t, render.VisibleTariff(tc.conn, deleted), name)
		assert.False(t, render.VisibleTariff(tc.conn, ofAnotherParty), name)
	}
}

func TestTariffIds(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	regular := f.tariff(t, "party-a", "REGULAR", nil)
	payment := f.tariff(t, "party-a", "PAYMENT", adhocPayment)
	ofLocation := f.tariff(t, "party-a", "LOCATION", nil)
	ofTenant := f.tariff(t, "party-a", "TENANT", nil)
	ofAnotherParty := f.tariff(t, "party-b", "OTHER", nil)
	loc := f.location(t, nil)
	evse := f.evse(t, loc, 1, 1)
	adhoc := &store.OcpiConnection{OrgId: orgId, PartyRef: "party-a", Kind: store.OcpiConnectionKindInternal, Purpose: store.OcpiConnectionPurposeAdhoc}

	assign := func(connector, connectorAdhoc, location, tenant *store.Tariff) {
		t.Helper()
		ref := func(tariff *store.Tariff) *string {
			if tariff == nil {
				return nil
			}
			return &tariff.Id
		}
		c, err := f.store.LookupAssetConnectorByOcpp(ctx, stationKey, 1, 1)
		require.NoError(t, err)
		c.TariffRef, c.AdhocTariffRef = ref(connector), ref(connectorAdhoc)
		require.NoError(t, f.store.UpdateAssetConnector(ctx, c))
		loc.DefaultTariffRef = ref(location)
		require.NoError(t, f.store.UpdateAssetLocation(ctx, loc))
		f.setDefaultTariff(t, tenant)
	}
	for name, tc := range map[string]struct {
		connector, connectorAdhoc, location, tenant *store.Tariff
		external, adhoc                             []string
	}{
		"nothing assigned":                      {},
		"every place":                           {regular, payment, ofLocation, ofTenant, []string{"REGULAR"}, []string{"PAYMENT"}},
		"no ad hoc tariff":                      {regular, nil, ofLocation, ofTenant, []string{"REGULAR"}, []string{"REGULAR"}},
		"only an ad hoc tariff":                 {nil, payment, nil, nil, nil, []string{"PAYMENT"}},
		"the default of the location":           {nil, nil, ofLocation, ofTenant, []string{"LOCATION"}, []string{"LOCATION"}},
		"the default of the tenant":             {nil, nil, nil, ofTenant, []string{"TENANT"}, []string{"TENANT"}},
		"a chosen tariff that a peer never saw": {payment, nil, ofLocation, ofTenant, nil, []string{"PAYMENT"}},
		"the tariff of another party":           {nil, nil, nil, ofAnotherParty, nil, nil},
	} {
		t.Run(name, func(t *testing.T) {
			assign(tc.connector, tc.connectorAdhoc, tc.location, tc.tenant)
			for conn, want := range map[*store.OcpiConnection][]string{f.conn: tc.external, adhoc: tc.adhoc} {
				ids := f.tariffIds(t, conn, loc)
				assert.Equal(t, want, ids, conn.Kind)

				visible, err := render.VisibleTariffs(ctx, f.store, conn)
				require.NoError(t, err)
				listed := map[string]bool{}
				for _, tariff := range visible {
					listed[tariff.OcpiId] = true
				}
				for _, id := range ids {
					assert.True(t, listed[id], "the connection can read %s", id)
				}
			}
		})
	}

	t.Run("a tariff that is deleted disappears", func(t *testing.T) {
		assign(nil, nil, nil, nil)
		require.NoError(t, f.store.DeleteTariff(ctx, ofTenant.Id))
		// it cannot be deleted while it is assigned, so the assignment comes after
		assign(nil, nil, nil, ofTenant)
		assert.Nil(t, f.tariffIds(t, f.conn, loc))
		assign(nil, nil, ofTenant, regular)
		assert.Equal(t, []string{"REGULAR"}, f.tariffIds(t, f.conn, loc), "the next one applies")
	})

	t.Run("the connector alone", func(t *testing.T) {
		assign(regular, nil, nil, nil)
		c, err := f.store.LookupAssetConnectorByOcpp(ctx, stationKey, evse.OcppEvseId, 1)
		require.NoError(t, err)
		out, err := f.renderer.Connector(ctx, f.conn, loc, c)
		require.NoError(t, err)
		assert.Equal(t, []string{"REGULAR"}, out.TariffIds)
	})
}

func TestTariffIdsOfATariffThatStartsAndEnds(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	starts, ends := now.Add(24*time.Hour), now.Add(48*time.Hour)
	limited := f.tariff(t, "party-a", "LIMITED", func(v *store.TariffVersion) { v.StartDateTime, v.EndDateTime = &starts, &ends })
	f.setDefaultTariff(t, limited)
	loc := f.location(t, nil)
	f.evse(t, loc, 1, 1)

	next, err := f.renderer.NextTariffChange(ctx, f.conn, loc)
	require.NoError(t, err)
	assert.Nil(t, f.tariffIds(t, f.conn, loc))
	assert.Equal(t, starts, next)

	f.clock.SetTime(starts.Add(time.Hour))
	out, err := f.renderer.Location(ctx, f.party, f.conn, loc)
	require.NoError(t, err)
	connector := out.Evses[0].Connectors[0]
	assert.Equal(t, []string{"LIMITED"}, connector.TariffIds)
	assert.Equal(t, starts, connector.LastUpdated.Time, "the start of the tariff changed the connector")
	assert.Equal(t, starts, out.LastUpdated.Time, "and with it the location")
	next, err = f.renderer.NextTariffChange(ctx, f.conn, loc)
	require.NoError(t, err)
	assert.Equal(t, ends, next)

	f.clock.SetTime(ends)
	assert.Nil(t, f.tariffIds(t, f.conn, loc))
	next, err = f.renderer.NextTariffChange(ctx, f.conn, loc)
	require.NoError(t, err)
	assert.Zero(t, next)
}

// Every tariff shape of the platform is one that OCPI takes; the values are tested where
// the tariffs are rendered.
func TestRenderedTariffsAreValid(t *testing.T) {
	files, err := filepath.Glob(filepath.Join("..", "..", "tariffs", "testdata", "simple", "*.json"))
	require.NoError(t, err)
	require.NotEmpty(t, files)
	for _, file := range files {
		t.Run(filepath.Base(file), func(t *testing.T) {
			document, err := os.ReadFile(file) // #nosec G304 -- a file of the test data
			require.NoError(t, err)
			var fixture struct {
				Simple tariffs.SimpleTariff `json:"simple"`
			}
			require.NoError(t, json.Unmarshal(document, &fixture))
			v, err := tariffs.FromSimple(fixture.Simple)
			require.NoError(t, err)
			v.CreatedAt = now
			out, err := tariffs.RenderOcpiTariff(&store.Tariff{Id: "TARIFF-1", OcpiId: "REGULAR"}, v, "ES", "XMP")
			require.NoError(t, err)
			validateIn(t, "tariff.schema.json", "Tariff", out)
		})
	}
}
