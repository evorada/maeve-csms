// SPDX-License-Identifier: Apache-2.0

// Package ocpiurl makes the public URLs of the CPO parties of the multi-party OCPI
// server. It depends on nothing of the server, so that every package can use it.
package ocpiurl

import (
	"strings"

	"github.com/thoughtworks/maeve-csms/manager/ocpi/v221"
	"github.com/thoughtworks/maeve-csms/manager/store"
)

// SlugPlaceholder is what the slug of the tenant replaces in the URL template.
const SlugPlaceholder = "{slug}"

// BaseURL renders the template ("https://{slug}.ocpi.example.com") for the tenant and
// appends "/{CC}{PID}/cpo".
func BaseURL(template string, t *store.Tenant, p *store.OcpiTenantParty) string {
	host := strings.ReplaceAll(strings.TrimSuffix(template, "/"), SlugPlaceholder, t.Slug)
	return host + "/" + p.CountryCode + p.PartyId + "/cpo"
}

// VersionsURL is the versions list of the party: base + "/versions".
func VersionsURL(base string) string { return base + "/versions" }

// VersionURL is the version details of OCPI 2.2.1: base + "/2.2.1".
func VersionURL(base string) string { return base + "/" + v221.Version221 }

// ModuleURL is the endpoint of a module: base + "/2.2.1/" + m.
func ModuleURL(base string, m v221.ModuleID) string { return VersionURL(base) + "/" + string(m) }
