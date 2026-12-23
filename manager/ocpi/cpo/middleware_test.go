// SPDX-License-Identifier: Apache-2.0

package cpo

import (
	"bytes"
	"context"
	"net/http"
	"path"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/exp/slog"

	"github.com/thoughtworks/maeve-csms/manager/ocpi/peer"
	"github.com/thoughtworks/maeve-csms/manager/ocpi/v221"
	"github.com/thoughtworks/maeve-csms/manager/store"
)

const versionsURL = "http://" + testHost + "/DEACM/cpo/versions"
const locationsURL = "http://" + testHost + "/DEACM/cpo/2.2.1/locations"

// withStubModule mounts a functional module "locations" that answers with what the
// middleware found out about the request.
func withStubModule(f *fixture) *fixture {
	f.server.functional = append(f.server.functional, func(r chi.Router) {
		r.Get("/locations", func(w http.ResponseWriter, r *http.Request) {
			cc, pid := PeerPartyFrom(r.Context())
			v221.WriteData(w, testNow, map[string]string{
				"connection": ConnectionFrom(r.Context()).Id, "party": PartyFrom(r.Context()).Id,
				"tenant": TenantFrom(r.Context()).Slug, "peer": cc + pid,
			})
		})
		r.Post("/locations", func(w http.ResponseWriter, r *http.Request) {
			var body map[string]any
			if f.server.decodeJSON(w, r, &body) {
				v221.WriteData(w, testNow, body)
			}
		})
	})
	return f
}

// tenantWithStatus answers GetTenantByHost with the tenant in another status.
type tenantWithStatus struct {
	store.TenantStore
	status store.TenantStatus
}

func (s tenantWithStatus) GetTenantByHost(ctx context.Context, host string) (*store.Tenant, error) {
	tenant, err := s.TenantStore.GetTenantByHost(ctx, host)
	if tenant != nil {
		tenant.Status = s.status
	}
	return tenant, err
}

func TestResolveParty(t *testing.T) {
	t.Run("unknown host is a plain 404", func(t *testing.T) {
		f := newFixture(t)
		rec := f.call(t, http.MethodGet, "http://unknown.ocpi.example.com/DEACM/cpo/versions", tokenA, nil)
		assert.True(t, isPlainNotFound(rec), "got %d %s", rec.Code, rec.Body.String())
	})

	t.Run("the host is matched without port and case", func(t *testing.T) {
		f := newFixture(t)
		rec := f.call(t, http.MethodGet, "http://ACME.ocpi.example.com:443/DEACM/cpo/versions", tokenA, nil)
		assert.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	})

	for _, status := range []store.TenantStatus{store.TenantStatusSuspended, store.TenantStatusCancelled} {
		t.Run(string(status)+" tenant is served", func(t *testing.T) {
			f := newFixture(t)
			found, err := f.store.SetTenantStatus(context.Background(), testOrg, status)
			require.NoError(t, err)
			require.True(t, found)
			rec := f.call(t, http.MethodGet, versionsURL, tokenA, nil)
			assert.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		})
	}

	t.Run("purging tenant is a plain 404", func(t *testing.T) {
		f := newFixture(t)
		ctx := context.Background()
		_, err := f.store.SetTenantStatus(ctx, testOrg, store.TenantStatusCancelled)
		require.NoError(t, err)
		require.NoError(t, f.store.BeginTenantPurge(ctx, testOrg))
		rec := f.call(t, http.MethodGet, versionsURL, tokenA, nil)
		assert.True(t, isPlainNotFound(rec), "got %d %s", rec.Code, rec.Body.String())
	})

	t.Run("purged tenant is a plain 404", func(t *testing.T) {
		f := newFixture(t)
		f.server.deps.Tenants = tenantWithStatus{TenantStore: f.store, status: store.TenantStatusPurged}
		rec := f.call(t, http.MethodGet, versionsURL, tokenA, nil)
		assert.True(t, isPlainNotFound(rec), "got %d %s", rec.Code, rec.Body.String())
	})

	for name, path := range map[string]string{
		"unknown party":            "/DEXYZ/cpo/versions",
		"draft party":              "/DEDRF/cpo/versions",
		"retired party":            "/DERET/cpo/versions",
		"party of another tenant":  "/DEOTH/cpo/versions",
		"malformed party code":     "/DE-ACM/cpo/versions",
		"party code too long":      "/DEACME/cpo/versions",
		"other role than cpo":      "/DEACM/emsp/versions",
		"path without a party":     "/cpo/versions",
		"nothing below the server": "/",
	} {
		t.Run(name+" is a plain 404", func(t *testing.T) {
			f := newFixture(t)
			rec := f.call(t, http.MethodGet, "http://"+testHost+path, tokenA, nil)
			assert.Equal(t, http.StatusNotFound, rec.Code, rec.Body.String())
			if name != "other role than cpo" && name != "path without a party" && name != "nothing below the server" {
				assert.True(t, isPlainNotFound(rec), "no OCPI body for a party that is not served: %s", rec.Body.String())
			}
		})
	}

	t.Run("lower-case party code resolves", func(t *testing.T) {
		f := newFixture(t)
		rec := f.call(t, http.MethodGet, "http://"+testHost+"/deacm/cpo/versions", tokenA, nil)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		assert.Contains(t, rec.Body.String(), `"url":"https://acme.ocpi.example.com/DEACM/cpo/2.2.1"`)
	})
}

func TestAuthenticate(t *testing.T) {
	t.Run("missing token is 401 with an envelope", func(t *testing.T) {
		f := newFixture(t)
		rec := f.call(t, http.MethodGet, versionsURL, "", nil)
		require.Equal(t, http.StatusUnauthorized, rec.Code)
		env := decodeEnvelope(t, rec)
		assert.Equal(t, v221.StatusClientError, env.StatusCode)
		assert.Equal(t, "Unauthorized", env.StatusMessage)
		assert.NotEmpty(t, env.Timestamp)
	})

	t.Run("unknown token is 401", func(t *testing.T) {
		f := newFixture(t)
		assert.Equal(t, http.StatusUnauthorized, f.call(t, http.MethodGet, versionsURL, "not-a-token", nil).Code)
	})

	t.Run("the token of party A is refused on the URL of party B", func(t *testing.T) {
		f := newFixture(t)
		rec := f.call(t, http.MethodGet, "http://"+testHost+"/DEBCM/cpo/versions", tokenA, nil)
		assert.Equal(t, http.StatusUnauthorized, rec.Code)
		rec = f.call(t, http.MethodGet, "http://"+testHost+"/DEBCM/cpo/versions", tokenB, nil)
		assert.Equal(t, http.StatusOK, rec.Code)
	})

	t.Run("the token of another org is refused", func(t *testing.T) {
		f := newFixture(t)
		assert.Equal(t, http.StatusUnauthorized, f.call(t, http.MethodGet, versionsURL, tokenOtherOrg, nil).Code)
		rec := f.call(t, http.MethodGet, "http://other.ocpi.example.com/DEOTH/cpo/versions", tokenOtherOrg, nil)
		assert.Equal(t, http.StatusOK, rec.Code, "on its own host it works")
	})

	t.Run("base64 and raw tokens are both accepted", func(t *testing.T) {
		f := newFixture(t)
		assert.Equal(t, http.StatusOK, f.call(t, http.MethodGet, versionsURL, tokenA, nil).Code)
		rec := f.call(t, http.MethodGet, versionsURL, "", nil, "Authorization", "Token "+tokenA)
		assert.Equal(t, http.StatusOK, rec.Code)
		rec = f.call(t, http.MethodGet, versionsURL, "", nil, "Authorization", "Bearer "+tokenA)
		assert.Equal(t, http.StatusUnauthorized, rec.Code, "only the Token scheme")
	})

	t.Run("token A works for the handshake only", func(t *testing.T) {
		f := withStubModule(newFixture(t))
		assert.Equal(t, http.StatusOK, f.call(t, http.MethodGet, versionsURL, tokenPending, nil).Code)
		assert.Equal(t, http.StatusUnauthorized, f.call(t, http.MethodGet, locationsURL, tokenPending, nil).Code)
		assert.Equal(t, http.StatusOK, f.call(t, http.MethodGet, "http://"+testHost+"/DEACM/cpo/2.2.1", tokenPending, nil).Code)
		// past the token check the credentials module answers by the state of the connection
		assertStatus(t, f.call(t, http.MethodPost, "http://"+testHost+"/DEACM/cpo/2.2.1/credentials", tokenPending, strings.NewReader("{}")),
			http.StatusOK, v221.StatusInvalidParameters)
		assert.Equal(t, http.StatusMethodNotAllowed,
			f.call(t, http.MethodPut, "http://"+testHost+"/DEACM/cpo/2.2.1/credentials", tokenPending, strings.NewReader("{}")).Code)
		assert.Equal(t, http.StatusMethodNotAllowed,
			f.call(t, http.MethodDelete, "http://"+testHost+"/DEACM/cpo/2.2.1/credentials", tokenPending, nil).Code)
	})

	t.Run("expired token A is 401", func(t *testing.T) {
		f := newFixture(t)
		assert.Equal(t, http.StatusUnauthorized, f.call(t, http.MethodGet, versionsURL, tokenExpired, nil).Code)
	})

	t.Run("suspended connection is 401 but for its credentials", func(t *testing.T) {
		f := withStubModule(newFixture(t))
		assert.Equal(t, http.StatusUnauthorized, f.call(t, http.MethodGet, versionsURL, tokenSuspended, nil).Code)
		assert.Equal(t, http.StatusUnauthorized, f.call(t, http.MethodGet, locationsURL, tokenSuspended, nil).Code)
		credentials := "http://" + testHost + "/DEACM/cpo/2.2.1/credentials"
		assert.Equal(t, http.StatusOK, f.call(t, http.MethodGet, credentials, tokenSuspended, nil).Code)
		assert.Equal(t, http.StatusUnauthorized, f.call(t, http.MethodPost, credentials, tokenSuspended, strings.NewReader("{}")).Code)
	})

	t.Run("during a rotation the old and the new token both work", func(t *testing.T) {
		f := withStubModule(newFixture(t))
		ctx := context.Background()
		conn, err := f.store.LookupOcpiConnectionByInboundToken(ctx, peer.HashToken(tokenA))
		require.NoError(t, err)
		const rotated = "the-new-token-of-a-rotation"
		conn.InboundTokenHash, conn.PreviousInboundTokenHash = peer.HashToken(rotated), peer.HashToken(tokenA)
		require.NoError(t, f.store.UpdateOcpiConnection(ctx, conn))
		credentials := "http://" + testHost + "/DEACM/cpo/2.2.1/credentials"
		for _, token := range []string{tokenA, rotated} {
			rec := f.call(t, http.MethodGet, locationsURL, token, nil)
			require.Equal(t, http.StatusOK, rec.Code, token)
			assert.Contains(t, string(decodeEnvelope(t, rec).Data), conn.Id)
			rec = f.call(t, http.MethodGet, credentials, token, nil)
			require.Equal(t, http.StatusOK, rec.Code, token)
			assert.Contains(t, string(decodeEnvelope(t, rec).Data), `"token":"`+token+`"`, "GET /credentials answers with the token presented")
		}
	})
}

func TestRequestIDs(t *testing.T) {
	f := newFixture(t)
	rec := f.call(t, http.MethodGet, versionsURL, tokenA, nil, "X-Request-ID", "req-1", "X-Correlation-ID", "corr-1")
	assert.Equal(t, "req-1", rec.Header().Get("X-Request-ID"))
	assert.Equal(t, "corr-1", rec.Header().Get("X-Correlation-ID"))

	rec = f.call(t, http.MethodGet, versionsURL, tokenA, nil)
	assert.Len(t, rec.Header().Get("X-Request-ID"), 36, "a UUID is generated")
	assert.Len(t, rec.Header().Get("X-Correlation-ID"), 36)
	assert.NotEqual(t, rec.Header().Get("X-Request-ID"), rec.Header().Get("X-Correlation-ID"))

	rec = f.call(t, http.MethodGet, "http://unknown.example.com/DEACM/cpo/versions", "", nil, "X-Request-ID", "req-2")
	assert.Equal(t, "req-2", rec.Header().Get("X-Request-ID"), "also on a plain 404")

	rec = f.call(t, http.MethodGet, versionsURL, tokenA, nil, "X-Request-ID", strings.Repeat("x", 300))
	assert.Len(t, rec.Header().Get("X-Request-ID"), 36, "a value that is too long is replaced")
}

func TestRoutingHeaders(t *testing.T) {
	t.Run("the answer is from our party to the party of the request", func(t *testing.T) {
		f := withStubModule(newFixture(t))
		rec := f.call(t, http.MethodGet, locationsURL, tokenA, nil, "OCPI-from-country-code", "nl", "OCPI-from-party-id", "em2",
			"OCPI-to-country-code", "DE", "OCPI-to-party-id", "acm")
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		assert.Equal(t, "DE", rec.Header().Get("OCPI-from-country-code"))
		assert.Equal(t, "ACM", rec.Header().Get("OCPI-from-party-id"))
		assert.Equal(t, "NL", rec.Header().Get("OCPI-to-country-code"))
		assert.Equal(t, "EM2", rec.Header().Get("OCPI-to-party-id"))
		assert.JSONEq(t, `{"connection":"00000000-0000-4000-8000-000000000001","party":"party-a","tenant":"acme","peer":"NLEM2"}`,
			string(decodeEnvelope(t, rec).Data))
	})

	t.Run("without OCPI-from the peer is the primary role of the connection", func(t *testing.T) {
		f := withStubModule(newFixture(t))
		rec := f.call(t, http.MethodGet, locationsURL, tokenA, nil)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		assert.Contains(t, string(decodeEnvelope(t, rec).Data), `"peer":"NLEMS"`)
		assert.Equal(t, "DE", rec.Header().Get("OCPI-from-country-code"))
		assert.Equal(t, "NL", rec.Header().Get("OCPI-to-country-code"))
	})

	t.Run("OCPI-to of another party is 2001", func(t *testing.T) {
		f := withStubModule(newFixture(t))
		rec := f.call(t, http.MethodGet, locationsURL, tokenA, nil, "OCPI-to-country-code", "DE", "OCPI-to-party-id", "BCM")
		require.Equal(t, http.StatusOK, rec.Code)
		env := decodeEnvelope(t, rec)
		assert.Equal(t, v221.StatusInvalidParameters, env.StatusCode)
		assert.Equal(t, "OCPI-to does not match this endpoint", env.StatusMessage)
	})

	t.Run("OCPI-from that is not a party of the connection is 2001", func(t *testing.T) {
		f := withStubModule(newFixture(t))
		rec := f.call(t, http.MethodGet, locationsURL, tokenA, nil, "OCPI-from-country-code", "FR", "OCPI-from-party-id", "XYZ")
		require.Equal(t, http.StatusOK, rec.Code)
		assert.Equal(t, v221.StatusInvalidParameters, decodeEnvelope(t, rec).StatusCode)
	})

	t.Run("half of a header pair is 2001", func(t *testing.T) {
		f := withStubModule(newFixture(t))
		rec := f.call(t, http.MethodGet, locationsURL, tokenA, nil, "OCPI-from-country-code", "NL")
		assertStatus(t, rec, http.StatusOK, v221.StatusInvalidParameters)
		rec = f.call(t, http.MethodGet, locationsURL, tokenA, nil, "OCPI-to-party-id", "ACM")
		assertStatus(t, rec, http.StatusOK, v221.StatusInvalidParameters)
	})

	t.Run("a hub without a list routes for any party and for itself, but not without a sender", func(t *testing.T) {
		f := withStubModule(newFixture(t))
		rec := f.call(t, http.MethodGet, locationsURL, tokenHub, nil, "OCPI-from-country-code", "FR", "OCPI-from-party-id", "XYZ")
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		assert.Contains(t, string(decodeEnvelope(t, rec).Data), `"peer":"FRXYZ"`)
		rec = f.call(t, http.MethodGet, locationsURL, tokenHub, nil, fromHub...)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		assert.Contains(t, string(decodeEnvelope(t, rec).Data), `"peer":"DEHUB"`)
		assertStatus(t, f.call(t, http.MethodGet, locationsURL, tokenHub, nil), http.StatusOK, v221.StatusInvalidParameters)
	})

	t.Run("the version information carries no routing headers", func(t *testing.T) {
		f := newFixture(t)
		rec := f.call(t, http.MethodGet, versionsURL, tokenA, nil, "OCPI-to-country-code", "DE", "OCPI-to-party-id", "BCM")
		require.Equal(t, http.StatusOK, rec.Code, "not checked outside the functional modules")
		assert.Empty(t, rec.Header().Get("OCPI-from-country-code"))
	})
}

// A refusal goes with HTTP 200, so the log of the requests does not show it.
func TestARefusalIsLogged(t *testing.T) {
	f := withTokens(t)
	logs := new(bytes.Buffer)
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })

	assertStatus(t, f.call(t, http.MethodPut, cardURL, tokenA, tokenBody(t, nil)), http.StatusOK, v221.StatusSuccess)
	assert.NotContains(t, logs.String(), "refused")
	assertStatus(t, f.call(t, http.MethodPut, cardURL, tokenA, strings.NewReader("[]"), "X-Request-ID", "req-1"), http.StatusOK, v221.StatusInvalidParameters)
	assert.Contains(t, logs.String(), `msg="ocpi: a request was refused" module=tokens method=PUT ocpi_status=2001 request_id=req-1`)
	assert.Contains(t, logs.String(), "connection_id=00000000-0000-4000-8000-000000000001")
	assert.NotContains(t, logs.String(), path.Base(cardURL), "the uid of the card")
}

func TestBodyLimit(t *testing.T) {
	f := withStubModule(newFixture(t))
	rec := f.call(t, http.MethodPost, locationsURL, tokenA, strings.NewReader(`{"id":"`+strings.Repeat("x", 100)+`"}`))
	require.Equal(t, http.StatusRequestEntityTooLarge, rec.Code)
	assert.Equal(t, v221.StatusClientError, decodeEnvelope(t, rec).StatusCode)

	rec = f.call(t, http.MethodPost, locationsURL, tokenA, strings.NewReader(`{"id":`))
	require.Equal(t, http.StatusBadRequest, rec.Code)
	assert.Equal(t, v221.StatusInvalidParameters, decodeEnvelope(t, rec).StatusCode)

	assertStatus(t, f.call(t, http.MethodPost, locationsURL, tokenA, strings.NewReader(`[]`)), http.StatusOK, v221.StatusInvalidParameters, "JSON of another shape")

	rec = f.call(t, http.MethodPost, locationsURL, tokenA, strings.NewReader(`{"id":"LOC1"}`))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.JSONEq(t, `{"id":"LOC1"}`, string(decodeEnvelope(t, rec).Data))
}

func TestUnknownEndpoints(t *testing.T) {
	f := withStubModule(newFixture(t))
	rec := f.call(t, http.MethodGet, "http://"+testHost+"/DEACM/cpo/2.2.1/unknown", tokenA, nil)
	require.Equal(t, http.StatusNotFound, rec.Code)
	env := decodeEnvelope(t, rec)
	assert.Equal(t, v221.StatusClientError, env.StatusCode)
	assert.Equal(t, "unknown endpoint", env.StatusMessage)

	rec = f.call(t, http.MethodDelete, locationsURL, tokenA, nil)
	require.Equal(t, http.StatusMethodNotAllowed, rec.Code)
	assert.Equal(t, v221.StatusClientError, decodeEnvelope(t, rec).StatusCode)
}

func TestMetrics(t *testing.T) {
	f := withStubModule(newFixture(t))
	before := requestCount(t, "locations", "GET", "1000")
	f.call(t, http.MethodGet, locationsURL, tokenA, nil)
	assert.Equal(t, before+1, requestCount(t, "locations", "GET", "1000"))

	before = requestCount(t, "versions", "GET", "2000")
	f.call(t, http.MethodGet, versionsURL, "", nil)
	assert.Equal(t, before+1, requestCount(t, "versions", "GET", "2000"))

	before = requestCount(t, "unknown", "OTHER", "2000")
	f.call(t, "BREW", "http://"+testHost+"/x/y", "", nil)
	assert.Equal(t, before+1, requestCount(t, "unknown", "OTHER", "2000"), "a method of its own is not a label of its own")

	before = requestCount(t, "versions", "GET", "none")
	f.call(t, http.MethodGet, "http://unknown.example.com/DEACM/cpo/versions", "", nil)
	assert.Equal(t, before+1, requestCount(t, "versions", "GET", "none"), "a plain 404 has no OCPI status code")

	for path, want := range map[string]string{
		"/DEACM/cpo/versions":          "versions",
		"/DEACM/cpo/2.2.1":             "versions",
		"/DEACM/cpo/2.2.1/":            "versions",
		"/DEACM/cpo/2.2.1/credentials": "credentials",
		"/DEACM/cpo/2.2.1/tokens/NL/x": "tokens",
		"/DEACM/cpo/2.2.1/made-up":     "unknown",
		"/DEACM/cpo/2.1.1/locations":   "unknown",
		"/DEACM/emsp/versions":         "unknown",
		"/versions":                    "unknown",
	} {
		assert.Equal(t, want, moduleLabel(path), path)
	}
}

// requestCount reads maeve_ocpi_requests_total for the labels from the default registry.
func requestCount(t *testing.T, module, method, statusCode string) float64 {
	t.Helper()
	families, err := prometheus.DefaultGatherer.Gather()
	require.NoError(t, err)
	for _, family := range families {
		if family.GetName() != "maeve_ocpi_requests_total" {
			continue
		}
		for _, metric := range family.GetMetric() {
			labels := map[string]string{}
			for _, label := range metric.GetLabel() {
				labels[label.GetName()] = label.GetValue()
			}
			if labels["module"] == module && labels["method"] == method && labels["status_code"] == statusCode {
				return metric.GetCounter().GetValue()
			}
		}
	}
	return 0
}
