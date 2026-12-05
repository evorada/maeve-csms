// SPDX-License-Identifier: Apache-2.0

package controlplane_test

import (
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/thoughtworks/maeve-csms/manager/pki"
	"github.com/thoughtworks/maeve-csms/manager/store"
)

// tenantCARequests records the orgs whose CA was asked for.
type tenantCARequests struct {
	orgs []string
}

func (r *tenantCARequests) RequestTenantCA(orgId string) {
	r.orgs = append(r.orgs, orgId)
}

// A tenant whose stored config registers its charge stations with certificates by
// default has its CA created in the background, whatever its status is. The answer to
// the platform is the same with and without it.
func TestPutTenantAsksForTheCAOfATenantThatWantsCertificates(t *testing.T) {
	f := newFixture(t)
	requests := &tenantCARequests{}
	f.server.TenantCAs = requests
	put := func(t *testing.T, config map[string]any) {
		t.Helper()
		changes := map[string]any{}
		if config != nil {
			changes["config"] = config
		}
		rr := f.put(orgA, tenantDocument(t, orgA, changes))
		require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	}

	t.Run("no config", func(t *testing.T) {
		put(t, nil)
		assert.Empty(t, requests.orgs)
	})

	t.Run("a config that asks for passwords", func(t *testing.T) {
		put(t, map[string]any{"version": 1, "default_security_profile": "SP2"})
		assert.Empty(t, requests.orgs)
	})

	t.Run("an older config that asks for certificates is not stored", func(t *testing.T) {
		put(t, map[string]any{"version": 0, "default_security_profile": "SP3"})
		assert.Empty(t, requests.orgs)
	})

	t.Run("a config that asks for certificates", func(t *testing.T) {
		put(t, map[string]any{"version": 2, "default_security_profile": "SP3"})
		assert.Equal(t, []string{orgA}, requests.orgs)
	})

	t.Run("every document that leaves it stored asks again", func(t *testing.T) {
		requests.orgs = nil
		// the same document, a document without a config and an older config
		put(t, map[string]any{"version": 2, "default_security_profile": "SP3"})
		put(t, nil)
		put(t, map[string]any{"version": 1, "default_security_profile": "SP2"})
		assert.Equal(t, []string{orgA, orgA, orgA}, requests.orgs)
	})

	t.Run("the org id in upper case is the same org", func(t *testing.T) {
		requests.orgs = nil
		rr := f.do(http.MethodPut, "/tenants/"+strings.ToUpper(orgA), f.provisioner(), tenantDocument(t, orgA, nil))
		require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
		assert.Equal(t, []string{orgA}, requests.orgs)
	})

	t.Run("a document that is refused asks for nothing", func(t *testing.T) {
		requests.orgs = nil
		rr := f.put(orgA, tenantDocument(t, orgA, map[string]any{"config": map[string]any{"version": 3, "default_security_profile": "SP4"}}))
		require.Equal(t, http.StatusBadRequest, rr.Code, rr.Body.String())
		rr = f.put(orgA, tenantDocument(t, orgA, map[string]any{"slug": "other"}))
		require.Equal(t, http.StatusConflict, rr.Code, rr.Body.String())
		assert.Empty(t, requests.orgs)
	})

	t.Run("the status of the tenant is not looked at", func(t *testing.T) {
		requests.orgs = nil
		rr := f.do(http.MethodPost, "/tenants/"+orgA+":suspend", f.provisioner(), "")
		require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
		// a change of the status is no change of the config
		assert.Empty(t, requests.orgs)

		put(t, map[string]any{"version": 3, "default_security_profile": "SP3"})
		assert.Equal(t, []string{orgA}, requests.orgs)
		assert.Equal(t, store.TenantStatusSuspended, f.tenant(t, orgA).Status)

		requests.orgs = nil
		rr = f.do(http.MethodPost, "/tenants/"+orgA+":resume", f.provisioner(), "")
		require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
		assert.Empty(t, requests.orgs)
	})

	t.Run("a config that asks for passwords again", func(t *testing.T) {
		requests.orgs = nil
		put(t, map[string]any{"version": 4, "default_security_profile": "SP2"})
		assert.Empty(t, requests.orgs)
	})

	// a manager that creates no tenant CAs by itself stores the tenant all the same
	t.Run("without a requester", func(t *testing.T) {
		f.server.TenantCAs = nil
		put(t, map[string]any{"version": 5, "default_security_profile": "SP3"})
		f.server.TenantCAs = (*pki.AutoProvisioner)(nil)
		put(t, map[string]any{"version": 6, "default_security_profile": "SP3"})
	})
}
