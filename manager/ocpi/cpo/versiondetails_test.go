// SPDX-License-Identifier: Apache-2.0

package cpo

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thoughtworks/maeve-csms/manager/ocpi/v221"
)

func TestGetVersionDetails(t *testing.T) {
	f := newFixture(t)
	f.server.RegisterModule(ModuleEndpoint{Identifier: v221.ModuleLocations, Role: v221.InterfaceRoleSender})
	rec := f.call(t, http.MethodGet, "http://"+testHost+"/DEACM/cpo/2.2.1", tokenA, nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Empty(t, rec.Header().Get("OCPI-from-country-code"), "a configuration module has no routing headers")
	env := decodeEnvelope(t, rec)
	assert.Equal(t, v221.StatusSuccess, env.StatusCode)
	assert.JSONEq(t, `{"version": "2.2.1", "endpoints": [
		{"identifier": "credentials", "role": "SENDER", "url": "https://acme.ocpi.example.com/DEACM/cpo/2.2.1/credentials"},
		{"identifier": "credentials", "role": "RECEIVER", "url": "https://acme.ocpi.example.com/DEACM/cpo/2.2.1/credentials"},
		{"identifier": "locations", "role": "SENDER", "url": "https://acme.ocpi.example.com/DEACM/cpo/2.2.1/locations"}
	]}`, string(env.Data))
	validate(t, "version_detail.schema.json", env.Data)

	rec = f.call(t, http.MethodGet, "http://"+testHost+"/DEBCM/cpo/2.2.1", tokenB, nil)
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Contains(t, string(decodeEnvelope(t, rec).Data), `"url":"https://acme.ocpi.example.com/DEBCM/cpo/2.2.1/credentials"`,
		"the URLs are those of the party of the path")
}
