// SPDX-License-Identifier: Apache-2.0

package controlplane_test

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thoughtworks/maeve-csms/manager/store"
)

// failingParties is an OCPI party store whose sync fails.
type failingParties struct {
	store.OcpiPartyStore
	err error
}

func (f failingParties) SyncOcpiTenantParties(context.Context, string, []*store.OcpiTenantParty) error {
	return f.err
}

func TestPutTenantSyncsTheOcpiParties(t *testing.T) {
	ctx := context.Background()
	parties := func(t *testing.T, f *fixture, orgId string) map[string]*store.OcpiTenantParty {
		t.Helper()
		list, err := f.engine.ListOcpiTenantParties(ctx, orgId)
		require.NoError(t, err)
		byId := map[string]*store.OcpiTenantParty{}
		for _, p := range list {
			byId[p.Id] = p
		}
		return byId
	}

	t.Run("the CPO parties of the document become the OCPI parties of the tenant", func(t *testing.T) {
		f := newFixture(t)
		f.server.OcpiParties = f.engine
		rr := f.put(orgA, tenantDocument(t, orgA, map[string]any{"parties": []map[string]any{
			{"id": "party-1", "role": "CPO", "country_code": "DE", "party_id": "ACM"},
			{"id": "party-2", "role": "CPO", "country_code": "XX", "party_id": "IN1", "name": "Internal", "status": "draft"},
			{"id": "party-3", "role": "EMSP", "country_code": "DE", "party_id": "EMS"},
			{"id": "party-4", "role": "CPO", "country_code": "DE", "party_id": "WEB", "name": "Acme Web",
				"website": "https://acme.example.com", "logo_url": "https://acme.example.com/logo.png", "status": "active"},
		}}))
		require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())

		// the tenant document keeps the fields as they were sent
		assert.Equal(t, []store.TenantParty{
			{Id: "party-1", Role: "CPO", CountryCode: "DE", PartyId: "ACM"},
			{Id: "party-2", Role: "CPO", CountryCode: "XX", PartyId: "IN1", Name: "Internal", Status: "draft"},
			{Id: "party-3", Role: "EMSP", CountryCode: "DE", PartyId: "EMS"},
			{Id: "party-4", Role: "CPO", CountryCode: "DE", PartyId: "WEB", Name: "Acme Web",
				Website: "https://acme.example.com", LogoUrl: "https://acme.example.com/logo.png", Status: "active"},
		}, f.tenant(t, orgA).Parties)

		got := parties(t, f, orgA)
		require.Len(t, got, 3, "the EMSP party is not an OCPI party of ours")
		assert.Equal(t, store.OcpiTenantPartyStatusActive, got["party-1"].Status, "without a status a party is active")
		assert.Equal(t, "DEACM", got["party-1"].BusinessDetails.Name, "without a name a party is named by its code")
		assert.False(t, got["party-1"].Internal)
		assert.True(t, got["party-2"].Internal)
		assert.Equal(t, store.OcpiTenantPartyStatusDraft, got["party-2"].Status)
		assert.Equal(t, "Internal", got["party-2"].BusinessDetails.Name)
		require.NotNil(t, got["party-4"].BusinessDetails.Website)
		assert.Equal(t, "https://acme.example.com", *got["party-4"].BusinessDetails.Website)
		require.NotNil(t, got["party-4"].BusinessDetails.LogoUrl)
		assert.Equal(t, "https://acme.example.com/logo.png", *got["party-4"].BusinessDetails.LogoUrl)

		t.Run("a party that is no longer listed is retired", func(t *testing.T) {
			rr := f.put(orgA, tenantDocument(t, orgA, map[string]any{"parties": []map[string]any{
				{"id": "party-1", "role": "CPO", "country_code": "DE", "party_id": "ACM"},
			}}))
			require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
			got := parties(t, f, orgA)
			assert.Equal(t, store.OcpiTenantPartyStatusActive, got["party-1"].Status)
			assert.Equal(t, store.OcpiTenantPartyStatusRetired, got["party-2"].Status)
			assert.Equal(t, store.OcpiTenantPartyStatusRetired, got["party-4"].Status)
		})

		t.Run("a party of the org may take the code of a retired party of the org", func(t *testing.T) {
			rr := f.put(orgA, tenantDocument(t, orgA, map[string]any{"parties": []map[string]any{
				{"id": "party-1", "role": "CPO", "country_code": "DE", "party_id": "ACM"},
				{"id": "party-5", "role": "CPO", "country_code": "DE", "party_id": "WEB"},
			}}))
			require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
			got := parties(t, f, orgA)
			assert.Equal(t, store.OcpiTenantPartyStatusActive, got["party-5"].Status)
			assert.Equal(t, store.OcpiTenantPartyStatusRetired, got["party-4"].Status)
		})
	})

	t.Run("a code of a party of another org is a conflict, and the tenant is stored", func(t *testing.T) {
		f := newFixture(t)
		f.server.OcpiParties = f.engine
		rr := f.put(orgB, tenantDocument(t, orgB, map[string]any{"slug": "other", "org_key": "other", "hostnames": []string{"other.example.com"},
			"parties": []map[string]any{{"id": "party-b", "role": "CPO", "country_code": "DE", "party_id": "ACM"}}}))
		require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())

		rr = f.put(orgA, tenantDocument(t, orgA, map[string]any{"parties": []map[string]any{
			{"id": "party-1", "role": "CPO", "country_code": "DE", "party_id": "ACM"},
		}}))
		require.Equal(t, http.StatusConflict, rr.Code, rr.Body.String())
		answer := decode(t, rr)
		assert.Equal(t, "party_code_taken", answer["error"])
		assert.Equal(t, "parties", answer["field"])
		assert.Contains(t, answer["message"], "DEACM")
		assert.Contains(t, answer["message"], "party-1")

		tenant := f.tenant(t, orgA)
		require.NotNil(t, tenant, "the tenant is stored as before")
		assert.Equal(t, []store.TenantParty{{Id: "party-1", Role: "CPO", CountryCode: "DE", PartyId: "ACM"}}, tenant.Parties)
		assert.Empty(t, parties(t, f, orgA), "its OCPI parties are not changed")

		// an EMSP party with the code is not an OCPI party of ours
		rr = f.put(orgA, tenantDocument(t, orgA, map[string]any{"parties": []map[string]any{
			{"id": "party-1", "role": "EMSP", "country_code": "DE", "party_id": "ACM"},
		}}))
		require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	})

	t.Run("the id of a party of another org is a conflict", func(t *testing.T) {
		f := newFixture(t)
		f.server.OcpiParties = f.engine
		rr := f.put(orgB, tenantDocument(t, orgB, map[string]any{"slug": "other", "org_key": "other", "hostnames": []string{"other.example.com"},
			"parties": []map[string]any{{"id": "party-1", "role": "CPO", "country_code": "DE", "party_id": "OTH"}}}))
		require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
		rr = f.put(orgA, tenantDocument(t, orgA, map[string]any{"parties": []map[string]any{
			{"id": "party-1", "role": "CPO", "country_code": "DE", "party_id": "ACM"},
		}}))
		require.Equal(t, http.StatusConflict, rr.Code, rr.Body.String())
		assert.Equal(t, "conflict", decode(t, rr)["error"])
	})

	t.Run("a storage without OCPI parties syncs none", func(t *testing.T) {
		f := newFixture(t)
		f.server.OcpiParties = failingParties{err: store.ErrNotImplemented}
		rr := f.put(orgA, tenantDocument(t, orgA, map[string]any{"parties": []map[string]any{
			{"id": "party-1", "role": "CPO", "country_code": "DE", "party_id": "ACM"},
		}}))
		require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	})

	t.Run("a sync that fails is an internal error, and the tenant is stored", func(t *testing.T) {
		f := newFixture(t)
		f.server.OcpiParties = failingParties{err: errors.New(`pq: relation "ocpi_tenant_parties" does not exist`)}
		rr := f.put(orgA, tenantDocument(t, orgA, nil))
		require.Equal(t, http.StatusInternalServerError, rr.Code)
		assert.JSONEq(t, `{"status":"Internal Server Error","error":"internal_error"}`, rr.Body.String())
		assert.NotNil(t, f.tenant(t, orgA))
	})

	t.Run("without a party store nothing is synced", func(t *testing.T) {
		f := newFixture(t)
		rr := f.put(orgA, tenantDocument(t, orgA, map[string]any{"parties": []map[string]any{
			{"id": "party-1", "role": "CPO", "country_code": "DE", "party_id": "ACM"},
		}}))
		require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
		assert.Empty(t, parties(t, f, orgA))
	})
}
