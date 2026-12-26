// SPDX-License-Identifier: Apache-2.0

package cpo

import (
	"context"
	"strings"

	"github.com/thoughtworks/maeve-csms/manager/store"
)

// SyncTenantParties makes the OCPI parties of the tenant equal to the CPO parties of its
// document, the real ones and the internal identities (country code "XX"): parties that
// are no longer listed are retired. Parties of other roles are ignored. An error wraps
// store.ErrOcpiPartyCodeTaken (an *store.OcpiPartyCodeTakenError) when a code is taken.
func SyncTenantParties(ctx context.Context, parties store.OcpiPartyStore, t *store.Tenant) error {
	return parties.SyncOcpiTenantParties(ctx, t.OrgId, TenantParties(t))
}

// TenantParties maps the CPO parties of the tenant document to OCPI parties: codes
// upper-cased, a missing status is active and an unknown one draft, a missing name is the
// code of the party.
func TenantParties(t *store.Tenant) []*store.OcpiTenantParty {
	var out []*store.OcpiTenantParty
	for _, p := range t.Parties {
		if !strings.EqualFold(p.Role, "CPO") {
			continue
		}
		party := &store.OcpiTenantParty{
			Id:          p.Id,
			OrgId:       t.OrgId,
			CountryCode: strings.ToUpper(p.CountryCode),
			PartyId:     strings.ToUpper(p.PartyId),
			Status:      partyStatus(p.Status),
		}
		party.Internal = party.CountryCode == "XX"
		party.BusinessDetails.Name = p.Name
		if party.BusinessDetails.Name == "" {
			party.BusinessDetails.Name = party.Code()
		}
		if p.Website != "" {
			party.BusinessDetails.Website = &p.Website
		}
		if p.LogoUrl != "" {
			party.BusinessDetails.LogoUrl = &p.LogoUrl
		}
		out = append(out, party)
	}
	return out
}

func partyStatus(status string) store.OcpiTenantPartyStatus {
	switch s := store.OcpiTenantPartyStatus(status); s {
	case "":
		return store.OcpiTenantPartyStatusActive
	case store.OcpiTenantPartyStatusActive, store.OcpiTenantPartyStatusDraft, store.OcpiTenantPartyStatusRetired:
		return s
	}
	return store.OcpiTenantPartyStatusDraft
}
