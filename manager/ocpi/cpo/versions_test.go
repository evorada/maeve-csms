// SPDX-License-Identifier: Apache-2.0

package cpo

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestGetVersions(t *testing.T) {
	f := newFixture(t)
	rec := f.call(t, http.MethodGet, versionsURL, tokenA, nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.JSONEq(t, `{
		"data": [{"version": "2.2.1", "url": "https://acme.ocpi.example.com/DEACM/cpo/2.2.1"}],
		"status_code": 1000,
		"timestamp": "2026-12-22T09:00:00Z"
	}`, rec.Body.String())

	f.server.deps.Config.PublicURLTemplate = "http://localhost:9411/{slug}"
	rec = f.call(t, http.MethodGet, "http://"+testHost+"/DEBCM/cpo/versions", tokenB, nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), `"url":"http://localhost:9411/acme/DEBCM/cpo/2.2.1"`, "the URL is built from the template")
}
