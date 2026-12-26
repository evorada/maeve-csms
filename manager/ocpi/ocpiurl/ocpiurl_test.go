// SPDX-License-Identifier: Apache-2.0

package ocpiurl_test

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/thoughtworks/maeve-csms/manager/ocpi/ocpiurl"
	"github.com/thoughtworks/maeve-csms/manager/ocpi/v221"
	"github.com/thoughtworks/maeve-csms/manager/store"
)

func TestURLsOfAParty(t *testing.T) {
	tenant := &store.Tenant{Slug: "acme"}
	party := &store.OcpiTenantParty{CountryCode: "DE", PartyId: "ACM"}
	base := ocpiurl.BaseURL("https://{slug}.ocpi.example.com/", tenant, party)
	assert.Equal(t, "https://acme.ocpi.example.com/DEACM/cpo", base)
	assert.Equal(t, "https://acme.ocpi.example.com/DEACM/cpo/versions", ocpiurl.VersionsURL(base))
	assert.Equal(t, "https://acme.ocpi.example.com/DEACM/cpo/2.2.1", ocpiurl.VersionURL(base))
	assert.Equal(t, "https://acme.ocpi.example.com/DEACM/cpo/2.2.1/locations", ocpiurl.ModuleURL(base, v221.ModuleLocations))
}
