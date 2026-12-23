// SPDX-License-Identifier: Apache-2.0

package cpo

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	clockTest "k8s.io/utils/clock/testing"

	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/store/inmemory"
)

func TestSyncTenantParties(t *testing.T) {
	ctx := context.Background()
	newTenant := func(orgId string, parties ...store.TenantParty) *store.Tenant {
		return &store.Tenant{OrgId: orgId, Path: store.OrgPathLabel(orgId), Slug: orgId[len(orgId)-4:], OrgKey: orgId[len(orgId)-6:], Parties: parties}
	}

	t.Run("CPO parties are synced, other roles are ignored", func(t *testing.T) {
		s := inmemory.NewStore(clockTest.NewFakePassiveClock(time.Now()))
		tenant := newTenant(testOrg,
			store.TenantParty{Id: "party-a", Role: "CPO", CountryCode: "de", PartyId: "acm"},
			store.TenantParty{Id: "party-x", Role: "CPO", CountryCode: "XX", PartyId: "INT", Name: "Internal", Status: "draft"},
			store.TenantParty{Id: "party-e", Role: "EMSP", CountryCode: "DE", PartyId: "EMS"},
			store.TenantParty{Id: "party-w", Role: "CPO", CountryCode: "DE", PartyId: "WEB", Name: "Web", Website: "https://web.example.com",
				LogoUrl: "https://web.example.com/logo.png", Status: "something-new"},
		)
		require.NoError(t, SyncTenantParties(ctx, s, tenant))

		parties, err := s.ListOcpiTenantParties(ctx, testOrg)
		require.NoError(t, err)
		require.Len(t, parties, 3, "the EMSP party is not an OCPI party of ours")
		byId := map[string]*store.OcpiTenantParty{}
		for _, p := range parties {
			byId[p.Id] = p
		}

		a := byId["party-a"]
		require.NotNil(t, a)
		assert.Equal(t, "DE", a.CountryCode, "upper-cased")
		assert.Equal(t, "ACM", a.PartyId)
		assert.False(t, a.Internal)
		assert.Equal(t, store.OcpiTenantPartyStatusActive, a.Status, "a missing status is active")
		assert.Equal(t, "DEACM", a.BusinessDetails.Name, "a missing name is the code")
		assert.Nil(t, a.BusinessDetails.Website)
		assert.Nil(t, a.BusinessDetails.LogoUrl)

		x := byId["party-x"]
		require.NotNil(t, x)
		assert.True(t, x.Internal, "XX is an internal identity")
		assert.Equal(t, store.OcpiTenantPartyStatusDraft, x.Status)
		assert.Equal(t, "Internal", x.BusinessDetails.Name)

		w := byId["party-w"]
		require.NotNil(t, w)
		assert.Equal(t, store.OcpiTenantPartyStatusDraft, w.Status, "an unknown status is draft")
		require.NotNil(t, w.BusinessDetails.Website)
		assert.Equal(t, "https://web.example.com", *w.BusinessDetails.Website)
		require.NotNil(t, w.BusinessDetails.LogoUrl)
		assert.Equal(t, "https://web.example.com/logo.png", *w.BusinessDetails.LogoUrl)
	})

	t.Run("parties that are no longer listed are retired", func(t *testing.T) {
		s := inmemory.NewStore(clockTest.NewFakePassiveClock(time.Now()))
		require.NoError(t, SyncTenantParties(ctx, s, newTenant(testOrg,
			store.TenantParty{Id: "party-a", Role: "CPO", CountryCode: "DE", PartyId: "ACM"},
			store.TenantParty{Id: "party-b", Role: "CPO", CountryCode: "DE", PartyId: "BCM"})))
		require.NoError(t, SyncTenantParties(ctx, s, newTenant(testOrg,
			store.TenantParty{Id: "party-a", Role: "CPO", CountryCode: "DE", PartyId: "ACM"})))
		b, err := s.GetOcpiTenantParty(ctx, "party-b")
		require.NoError(t, err)
		require.NotNil(t, b)
		assert.Equal(t, store.OcpiTenantPartyStatusRetired, b.Status)
	})

	t.Run("a code of a party of another org is refused", func(t *testing.T) {
		s := inmemory.NewStore(clockTest.NewFakePassiveClock(time.Now()))
		require.NoError(t, SyncTenantParties(ctx, s, newTenant(testOtherOrg,
			store.TenantParty{Id: "party-o", Role: "CPO", CountryCode: "DE", PartyId: "ACM"})))
		err := SyncTenantParties(ctx, s, newTenant(testOrg,
			store.TenantParty{Id: "party-a", Role: "CPO", CountryCode: "de", PartyId: "acm"}))
		require.ErrorIs(t, err, store.ErrOcpiPartyCodeTaken)
		var taken *store.OcpiPartyCodeTakenError
		require.ErrorAs(t, err, &taken)
		assert.Equal(t, "DEACM", taken.Code)
		assert.Equal(t, "party-a", taken.PartyId)
	})
}
