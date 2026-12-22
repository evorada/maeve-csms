// SPDX-License-Identifier: Apache-2.0

package server

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"k8s.io/utils/clock"

	"github.com/thoughtworks/maeve-csms/manager/ocpi/cpo"
	"github.com/thoughtworks/maeve-csms/manager/store/inmemory"
)

func TestOcpiCpoHandler(t *testing.T) {
	engine := inmemory.NewStore(clock.RealClock{})
	handler := NewOcpiCpoHandler(cpo.NewServer(cpo.Deps{
		Tenants: engine, Parties: engine, Connections: engine,
		Config: cpo.Config{PublicURLTemplate: "https://{slug}.ocpi.example.com", MaxRequestBytes: 1024, DefaultLimit: 10, MaxLimit: 10},
	}))

	req := httptest.NewRequest(http.MethodGet, "https://unknown.ocpi.example.com/DEACM/cpo/versions", nil)
	req.Header.Set("X-Request-ID", "req-1")
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)

	assert.Equal(t, http.StatusNotFound, w.Code, "no tenant has the host")
	assert.Equal(t, "nosniff", w.Header().Get("X-Content-Type-Options"), "the security headers are set")
	assert.Equal(t, "req-1", w.Header().Get("X-Request-ID"))
	assert.Empty(t, w.Header().Get("Access-Control-Allow-Origin"), "no CORS")
}
