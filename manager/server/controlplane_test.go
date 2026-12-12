// SPDX-License-Identifier: Apache-2.0

package server_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/thoughtworks/maeve-csms/manager/controlplane"
	"github.com/thoughtworks/maeve-csms/manager/entitlements"
	"github.com/thoughtworks/maeve-csms/manager/events"
	"github.com/thoughtworks/maeve-csms/manager/files"
	"github.com/thoughtworks/maeve-csms/manager/internalapi"
	"github.com/thoughtworks/maeve-csms/manager/presence"
	"github.com/thoughtworks/maeve-csms/manager/server"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/store/inmemory"
	"github.com/thoughtworks/maeve-csms/manager/tenancy"
	"github.com/thoughtworks/maeve-csms/manager/tenantdata"
	"github.com/thoughtworks/maeve-csms/manager/testutil"
	"github.com/thoughtworks/maeve-csms/manager/usage"
	"k8s.io/utils/clock"
)

// controlPlaneRoute is an operation of the control plane.
type controlPlaneRoute struct {
	method string
	target string
}

// resourceActionRoute is the route that the control plane registers besides those of its
// spec: it reads the URN of a resource whose ":" or "/" are not encoded, which does not
// fit the route of the transfer in the spec.
const resourceActionRoute = "POST /resources/*"

// controlPlaneRoutes returns every route that the handler of the control plane
// registers, as a request for the given org, after checking that they are the
// operations of the spec of the control plane, no more and no less.
func controlPlaneRoutes(t *testing.T, orgId string) []controlPlaneRoute {
	t.Helper()

	var registered []string
	routes, ok := controlplane.NewHandler(&controlplane.Server{}).(chi.Routes)
	require.True(t, ok)
	require.NoError(t, chi.Walk(routes, func(method, route string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
		registered = append(registered, method+" "+route)
		return nil
	}))
	require.Contains(t, registered, resourceActionRoute)
	registered = slices.DeleteFunc(registered, func(route string) bool { return route == resourceActionRoute })
	sort.Strings(registered)

	swagger, err := controlplane.GetSwagger()
	require.NoError(t, err)
	var specified []string
	for path, item := range swagger.Paths.Map() {
		for method := range item.Operations() {
			specified = append(specified, method+" "+path)
		}
	}
	sort.Strings(specified)
	require.Equal(t, specified, registered)
	require.Len(t, registered, 15, "a new operation: check that the tests of the control plane cover it")

	result := make([]controlPlaneRoute, 0, len(registered)+1)
	for _, route := range registered {
		method, path, _ := strings.Cut(route, " ")
		target := controlplane.BasePath + strings.ReplaceAll(path, "{orgId}", orgId)
		// a job that the org does not have
		target = strings.ReplaceAll(target, "{jobId}", unknownJobId)
		// the route of the spec: the whole URN is encoded
		target = strings.ReplaceAll(target, "{urn}", strings.ReplaceAll(url.PathEscape("urn:cpms:"+orgId+":station/aaaa.CP001"), ":", "%3A"))
		require.NotContains(t, target, "{", "a parameter that this test does not know")
		// the inventory needs the type of the resources
		if strings.HasSuffix(target, "/inventory") {
			target += "?type=station"
		}
		// the usage needs the meter and the day
		if strings.HasSuffix(target, "/usage") {
			target += "?meter=" + usage.MeterActiveConnectors + "&date=" + time.Now().UTC().Format(time.DateOnly)
		}
		// the purge needs its mode
		if method == http.MethodDelete {
			target += "?mode=purge"
		}
		result = append(result, controlPlaneRoute{method: method, target: target})
	}
	// the same transfer through the route that reads the path itself
	result = append(result, controlPlaneRoute{method: http.MethodPost, target: transferTarget("urn:cpms:" + orgId + ":station/aaaa.CP001")})
	return result
}

// transferTarget is the path of the transfer of the resource, with every character of
// the URN that is not allowed in a path segment percent-encoded, as Go encodes it: its
// "/" is encoded, its ":" are not.
func transferTarget(urn string) string {
	return controlplane.BasePath + "/resources/" + url.PathEscape(urn) + ":transfer"
}

// unknownJobId is the id of a job on the data of a tenant that no tenant has.
const unknownJobId = "0193b2c4-0000-7000-8000-00000000f0f0"

// isExport reports whether the route asks for the export of the data of a tenant, which is
// accepted and done later.
func isExport(route controlPlaneRoute) bool {
	return strings.HasSuffix(route.target, ":export")
}

// isArchive reports whether the route asks for the legal archive of a tenant, which is
// only written for a tenant that is cancelled.
func isArchive(route controlPlaneRoute) bool {
	return strings.HasSuffix(route.target, ":archive")
}

// isPurge reports whether the route asks for the purge of the data of a tenant, which is
// only done for a tenant that is cancelled.
func isPurge(route controlPlaneRoute) bool {
	return route.method == http.MethodDelete
}

// isJob reports whether the route reads a job on the data of a tenant.
func isJob(route controlPlaneRoute) bool {
	return strings.Contains(route.target, "/jobs/")
}

// isTransfer reports whether the route is the transfer of a resource, which needs the
// permission to write charge stations besides the one to manage tenants.
func isTransfer(route controlPlaneRoute) bool {
	return strings.HasSuffix(route.target, ":transfer")
}

// isInventory reports whether the route is the inventory of a tenant, which needs the
// permission to read charge stations besides the one to manage tenants.
func isInventory(route controlPlaneRoute) bool {
	return strings.Contains(route.target, "/inventory?")
}

// serviceToken returns a token of the platform for one of its services.
func serviceToken(platform *testutil.Platform, subject string, perms ...string) string {
	claims := platform.Claims(time.Now())
	claims["sub"] = subject
	claims["perms"] = append([]string{}, perms...)
	return platform.Sign(claims)
}

// tenantDocumentOfA is a valid document for the tenant A of the multi-tenant tests,
// with another hostname than the one that the tests give it.
var tenantDocumentOfA = `{"path":"` + store.OrgPathLabel(orgA) + `","slug":"tenant-aaaa","org_key":"aaaa","hostnames":["changed.example.com"]}`

// newMultiTenantInternalHandler creates the handler of the internal listener of a
// multi-tenant manager with the tenant A (org key aaaa, host a.example.com), and the
// platform that mints the tokens of its callers.
func newMultiTenantInternalHandler(t *testing.T) (http.Handler, *testutil.Platform, *inmemory.Store) {
	t.Helper()
	engine := inmemory.NewStore(clock.RealClock{})
	require.NoError(t, engine.PutTenant(context.Background(), &store.Tenant{
		OrgId: orgA, Path: store.OrgPathLabel(orgA), Slug: "tenant-aaaa", OrgKey: "aaaa", Hostnames: []string{"a.example.com"},
	}))

	platform, verifier := newPlatformVerifier(t)
	resolver := &tenancy.Resolver{Mode: tenancy.ModeMulti, Tenants: engine, Stations: engine, DefaultOrgId: store.LegacyOrgId}
	handler := server.NewInternalHandler(server.InternalDeps{
		Resolver: resolver,
		Engine:   engine,
		Verifier: verifier,
		Scoper:   scoperOf(resolver),
		Usage: &usage.Service{
			Presence:        engine,
			Tx:              engine,
			CompletenessLag: usage.DefaultCompletenessLag,
			RetentionDays:   presence.DefaultRetentionDays,
		},
		TenantData: newTenantDataService(t, engine),
	})
	return handler, platform, engine
}

// newTenantDataService returns the service for the exports and the legal archives of the
// data of the tenants of the store, with a file store and a legal archive in memory.
func newTenantDataService(t *testing.T, engine *inmemory.Store) *tenantdata.Service {
	t.Helper()
	fileService, err := files.NewService(engine, files.NewMemoryObjectStore(), engine, clock.RealClock{}, files.Config{
		PublicBaseURL:         "https://files.example.com",
		SigningKey:            files.Secret(strings.Repeat("k", files.MinSigningKeyLength)),
		MaxFirmwareBytes:      1 << 20,
		MaxStationUploadBytes: 1 << 20,
		DownloadMode:          files.URLModeEndpoint,
		OperatorUploadMode:    files.URLModeEndpoint,
		OperatorURLTTL:        15 * time.Minute,
		Retention:             files.Retention{Export: 720 * time.Hour, Pending: 48 * time.Hour},
	})
	require.NoError(t, err)
	provider, err := files.NewProvider(fileService)
	require.NoError(t, err)
	service, err := tenantdata.NewService(engine, provider, events.NopEmitter{}, clock.RealClock{}, tenantdata.Config{})
	require.NoError(t, err)
	service.Archive, err = files.NewArchiveProvider(files.NewMemoryArchiveStore())
	require.NoError(t, err)
	return service
}

func send(handler http.Handler, route controlPlaneRoute, token string) *httptest.ResponseRecorder {
	body := ""
	if route.method == http.MethodPut {
		body = tenantDocumentOfA
	}
	req := httptest.NewRequest(route.method, route.target, strings.NewReader(body))
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rr := httptest.NewRecorder()
	handler.ServeHTTP(rr, req)
	return rr
}

func TestControlPlaneRefusesEveryCallerButAPlatformServiceThatMayManageTenants(t *testing.T) {
	handler, platform, engine := newMultiTenantInternalHandler(t)
	routes := controlPlaneRoutes(t, orgA)

	everyPermission := append([]string{}, tenancy.AllPermissions...)
	expired := platform.Claims(time.Now().Add(-time.Hour))
	expired["sub"] = "svc:provisioner"
	expired["perms"] = everyPermission
	otherPlatform := testutil.NewPlatform(t)

	callers := []struct {
		name   string
		token  string
		status int
	}{
		{"no token", "", http.StatusUnauthorized},
		{"an expired token of a service with the permission", platform.Sign(expired), http.StatusUnauthorized},
		{"a token of another platform", serviceToken(otherPlatform, "svc:provisioner", everyPermission...), http.StatusUnauthorized},
		{"a person with every permission", serviceToken(platform, "user:alice", everyPermission...), http.StatusForbidden},
		{"a machine with every permission", serviceToken(platform, "machine:ci", everyPermission...), http.StatusForbidden},
		{"a service with every permission but the one to manage tenants", serviceToken(platform, "svc:provisioner", tenancy.ManifestPermissions...), http.StatusForbidden},
		{"a service without permissions", serviceToken(platform, "svc:provisioner"), http.StatusForbidden},
	}
	for _, caller := range callers {
		t.Run(caller.name, func(t *testing.T) {
			for _, route := range routes {
				rr := send(handler, route, caller.token)
				assert.Equal(t, caller.status, rr.Code, "%s %s", route.method, route.target)
			}

			// also where the control plane serves nothing
			for _, target := range []string{"", "/", "/no-such-path", "/tenants", "/tenants/" + orgA + ":purge", "/manifest/"} {
				for _, method := range []string{http.MethodGet, http.MethodPost, http.MethodPut, http.MethodDelete} {
					rr := send(handler, controlPlaneRoute{method: method, target: controlplane.BasePath + target}, caller.token)
					assert.Equal(t, caller.status, rr.Code, "%s %s", method, target)
				}
			}
		})
	}

	// none of these requests changed the tenant
	tenant, err := engine.GetTenant(context.Background(), orgA)
	require.NoError(t, err)
	assert.Equal(t, store.TenantStatusActive, tenant.Status)
	assert.Equal(t, []string{"a.example.com"}, tenant.Hostnames)

	t.Run("a service that may manage tenants", func(t *testing.T) {
		token := serviceToken(platform, "svc:provisioner", tenancy.PermTenantManage)
		for _, route := range routes {
			rr := send(handler, route, token)
			if isTransfer(route) || isInventory(route) {
				assert.Equal(t, http.StatusForbidden, rr.Code, "%s %s: %s", route.method, route.target, rr.Body.String())
				assert.JSONEq(t, `{"status":"Forbidden","error":"forbidden"}`, rr.Body.String())
				continue
			}
			if isJob(route) {
				// let through: the tenant has no such job
				assert.Equal(t, http.StatusNotFound, rr.Code, "%s %s: %s", route.method, route.target, rr.Body.String())
				assert.JSONEq(t, `{"status":"Not Found","error":"job_not_found"}`, rr.Body.String())
				continue
			}
			if isExport(route) {
				assert.Equal(t, http.StatusAccepted, rr.Code, "%s %s: %s", route.method, route.target, rr.Body.String())
				continue
			}
			if isArchive(route) || isPurge(route) {
				// let through: the tenant is not cancelled, and only a cancelled tenant is
				// archived or purged
				assert.Equal(t, http.StatusConflict, rr.Code, "%s %s: %s", route.method, route.target, rr.Body.String())
				assert.Contains(t, rr.Body.String(), `"error":"tenant_not_cancelled"`)
				continue
			}
			assert.Equal(t, http.StatusOK, rr.Code, "%s %s: %s", route.method, route.target, rr.Body.String())
		}

		tenant, err := engine.GetTenant(context.Background(), orgA)
		require.NoError(t, err)
		assert.Equal(t, []string{"changed.example.com"}, tenant.Hostnames)

		rr := send(handler, controlPlaneRoute{http.MethodGet, controlplane.BasePath + "/health"}, token)
		assert.JSONEq(t, `{"status":"ok","mode":"multi","checks":{}}`, rr.Body.String())
		rr = send(handler, controlPlaneRoute{http.MethodGet, controlplane.BasePath + "/no-such-path"}, token)
		assert.Equal(t, http.StatusNotFound, rr.Code)
	})
}

func TestControlPlaneServesTheInventoryOfTheOrgOfTheToken(t *testing.T) {
	handler, platform, engine := newMultiTenantInternalHandler(t)
	require.NoError(t, engine.SetChargeStationAuth(context.Background(), "aaaa.CP001", &store.ChargeStationAuth{
		SecurityProfile: store.TLSWithBasicAuth,
		OrgId:           orgA,
	}))
	reader := func(orgId string) string {
		claims := platform.Claims(time.Now())
		claims["sub"] = "svc:inventory"
		claims["org"] = orgId
		claims["org_scope"] = string(tenancy.OrgScopeSelf)
		claims["perms"] = []string{tenancy.PermTenantManage, tenancy.PermStationRead}
		return platform.Sign(claims)
	}
	route := controlPlaneRoute{http.MethodGet, controlplane.BasePath + "/tenants/" + orgA + "/inventory?type=station"}

	rr := send(handler, route, reader(orgA))
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	var answer controlplane.Inventory
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &answer))
	assert.Equal(t, 1, answer.Count)
	assert.Equal(t, []controlplane.InventoryItem{{
		Id: "aaaa.CP001", Urn: "urn:cpms:" + orgA + ":station/aaaa.CP001", Attrs: map[string]string{"state": "active"},
	}}, answer.Items)

	rr = send(handler, route, reader(testutil.PlatformOrgId))
	assert.Equal(t, http.StatusNotFound, rr.Code, "an org that the token does not reach")
}

// The usage of a tenant on the internal listener: what the presence ledger of the storage
// engine has for the org, read by a platform service that may manage tenants.
func TestControlPlaneServesTheUsageOfATenant(t *testing.T) {
	handler, platform, engine := newMultiTenantInternalHandler(t)
	token := serviceToken(platform, "svc:billing", tenancy.PermTenantManage)
	// a station of the tenant that is seen now, with its two connectors
	seen := time.Now()
	require.NoError(t, engine.TouchConnectorPresence(context.Background(), orgA, "aaaa.CP001", []store.ConnectorRef{
		{EvseId: 1, ConnectorId: 1, SubjectKey: "aaaa.CP001#1"},
		{EvseId: 2, ConnectorId: 1, SubjectKey: "aaaa.CP001#2"},
	}, seen))
	usageOf := func(orgId string, day time.Time) *httptest.ResponseRecorder {
		return send(handler, controlPlaneRoute{http.MethodGet, controlplane.BasePath + "/tenants/" + orgId +
			"/usage?meter=cpms.active_connectors&date=" + day.UTC().Format(time.DateOnly)}, token)
	}

	rr := usageOf(orgA, seen)
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	var report usage.Report
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &report))
	assert.Equal(t, "cpms.active_connectors", report.Meter)
	assert.Equal(t, seen.UTC().Format(time.DateOnly), report.Date)
	assert.False(t, report.Complete, "the day has not ended, or only just")
	assert.False(t, report.AsOf.Before(seen.Truncate(time.Second)))
	require.Len(t, report.Rows, 2)
	assert.Equal(t, "aaaa.CP001#1", report.Rows[0].SubjectKey)
	assert.Equal(t, "aaaa.CP001#2", report.Rows[1].SubjectKey)
	for _, row := range report.Rows {
		assert.Equal(t, orgA, row.OrgId)
		assert.EqualValues(t, 1, row.Quantity)
		assert.Equal(t, "CP001", row.Attrs["station"])
	}

	// a day of last week is complete, and has no facts
	rr = usageOf(orgA, seen.AddDate(0, 0, -7))
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	report = usage.Report{}
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &report))
	assert.True(t, report.Complete)
	assert.Empty(t, report.Rows)
	assert.Contains(t, rr.Body.String(), `"rows":[]`)

	assert.Equal(t, http.StatusNotFound, usageOf(testutil.PlatformOrgId, seen).Code, "an org that is not a tenant")
	assert.Equal(t, http.StatusBadRequest, usageOf(orgA, seen.AddDate(0, 0, 2)).Code, "a day to come")
	assert.Equal(t, http.StatusGone, usageOf(orgA, seen.AddDate(-2, 0, 0)).Code, "a day that is no longer kept")

	// a manager whose storage engine keeps no presence ledger is not given what answers
	// the usage
	t.Run("a manager without usage facts", func(t *testing.T) {
		platform, verifier := newPlatformVerifier(t)
		resolver := &tenancy.Resolver{Mode: tenancy.ModeMulti, Tenants: engine, Stations: engine, DefaultOrgId: store.LegacyOrgId}
		without := server.NewInternalHandler(server.InternalDeps{Resolver: resolver, Engine: engine, Verifier: verifier, Scoper: scoperOf(resolver)})
		rr := send(without, controlPlaneRoute{http.MethodGet, controlplane.BasePath + "/tenants/" + orgA +
			"/usage?meter=cpms.active_connectors&date=" + seen.UTC().Format(time.DateOnly)},
			serviceToken(platform, "svc:billing", tenancy.PermTenantManage))
		assert.Equal(t, http.StatusNotImplemented, rr.Code)
		assert.JSONEq(t, `{"status":"Not Implemented","error":"not_implemented"}`, rr.Body.String())
	})
}

func TestControlPlaneChangesWhatTheGatewayLookupsAnswer(t *testing.T) {
	handler, platform, _ := newMultiTenantInternalHandler(t)
	token := serviceToken(platform, "svc:provisioner", tenancy.PermTenantManage)
	// the answer for a charge station that is not registered says whether its host
	// belongs to a tenant: such a tenant onboards the station (the default), otherwise
	// the host is not known
	const onboarding = "onboarding"
	lookup := func(host string) string {
		rr := get(handler, "/_internal/v1/station-auth?host="+host+"&stationId=CP001", "")
		if rr.Code == http.StatusOK {
			var answer internalapi.StationAuthResponse
			require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &answer))
			require.NotNil(t, answer.Onboarding)
			return onboarding
		}
		require.Equal(t, http.StatusNotFound, rr.Code)
		var answer internalapi.StatusResponse
		require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &answer))
		return answer.Error
	}

	// the lookup keeps the tenant of the host from now on
	require.Equal(t, onboarding, lookup("a.example.com"))
	require.Equal(t, internalapi.ErrorUnknownHost, lookup("changed.example.com"))

	rr := send(handler, controlPlaneRoute{http.MethodPut, controlplane.BasePath + "/tenants/" + orgA}, token)
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())

	assert.Equal(t, onboarding, lookup("changed.example.com"))
	assert.Equal(t, internalapi.ErrorUnknownHost, lookup("a.example.com"), "the host that the tenant gave up must not be answered from the cache")
}

func TestTenantConfigFromTheControlPlaneReachesTheGatewayLookupAtOnce(t *testing.T) {
	handler, platform, engine := newMultiTenantInternalHandler(t)
	token := serviceToken(platform, "svc:provisioner", tenancy.PermTenantManage)
	require.NoError(t, engine.SetChargeStationAuth(context.Background(), "aaaa.CP001", &store.ChargeStationAuth{
		SecurityProfile: store.TLSWithClientSideCertificates,
		OrgId:           orgA,
	}))

	putConfig := func(config string) *httptest.ResponseRecorder {
		body := `{"path":"` + store.OrgPathLabel(orgA) + `","slug":"tenant-aaaa","org_key":"aaaa","hostnames":["a.example.com"],"config":` + config + `}`
		req := httptest.NewRequest(http.MethodPut, controlplane.BasePath+"/tenants/"+orgA, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+token)
		rr := httptest.NewRecorder()
		handler.ServeHTTP(rr, req)
		return rr
	}
	// the organisation names that the gateway is told to accept in a client certificate
	names := func() []string {
		rr := get(handler, "/_internal/v1/station-auth?host=a.example.com&stationId=CP001", "")
		require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
		var answer internalapi.StationAuthResponse
		require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &answer))
		require.NotNil(t, answer.AcceptedCertOrgNames, rr.Body.String())
		return *answer.AcceptedCertOrgNames
	}

	// the lookup keeps the tenant and its config from now on
	require.Empty(t, names())

	rr := putConfig(`{"version":1,"accepted_cert_org_names":["Charge Co"]}`)
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	assert.Equal(t, []string{"Charge Co"}, names())

	// a config that is refused changes nothing: not the stored names, and never to no check
	for _, config := range []string{
		`{"version":2,"accepted_cert_org_names":[""]}`,
		`{"version":2,"accepted_cert_org_names":[],"session_rules":{}}`,
		`{"version":2,"accepted_cert_org_names":null}`,
	} {
		rr = putConfig(config)
		require.Equal(t, http.StatusBadRequest, rr.Code, config)
		assert.Contains(t, rr.Body.String(), `"error":"invalid_config"`, config)
		assert.Equal(t, []string{"Charge Co"}, names(), config)
	}
}

func TestInternalListenerOnlyAuthenticatesTheControlPlane(t *testing.T) {
	handler, platform, engine := newMultiTenantInternalHandler(t)
	require.NoError(t, engine.SetChargeStationAuth(context.Background(), "aaaa.CP001", &store.ChargeStationAuth{
		SecurityProfile: store.TLSWithBasicAuth,
		OrgId:           orgA,
	}))

	open := map[string]int{
		"/_internal/v1/station-auth?host=a.example.com&stationId=CP001": http.StatusOK,
		"/_internal/v1/certificates/unknown":                            http.StatusNotFound,
		"/health":                                                       http.StatusOK,
		"/metrics":                                                      http.StatusOK,
		"/api/openapi.json":                                             http.StatusOK,
		"/_internal/v1/tenants/" + orgA + "/trust":                      http.StatusOK,
	}
	check := func(t *testing.T, handler http.Handler, controlPlaneStatus int) {
		t.Helper()
		for target, status := range open {
			rr := get(handler, target, "")
			assert.Equal(t, status, rr.Code, target)
			assert.Empty(t, rr.Header().Get("WWW-Authenticate"), target)
		}
		for _, route := range controlPlaneRoutes(t, orgA) {
			assert.Equal(t, controlPlaneStatus, send(handler, route, "").Code, "%s %s", route.method, route.target)
		}
	}

	t.Run("the gateway, the probes and the scraper need no token", func(t *testing.T) {
		check(t, handler, http.StatusUnauthorized)
	})

	t.Run("and do not need the platform to be there", func(t *testing.T) {
		platform.SetDown(true)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		verifier, err := tenancy.NewJWKSVerifier(ctx, tenancy.JWKSVerifierConfig{
			JWKSURL:  platform.JWKSURL(),
			Issuer:   testutil.PlatformIssuer,
			Audience: testutil.PlatformAudience,
		})
		require.NoError(t, err)
		resolver := &tenancy.Resolver{Mode: tenancy.ModeMulti, Tenants: engine, Stations: engine}
		withoutKeys := server.NewInternalHandler(server.InternalDeps{
			Resolver: resolver,
			Engine:   engine,
			Verifier: verifier,
			Scoper:   scoperOf(resolver),
		})
		check(t, withoutKeys, http.StatusUnauthorized)

		// a token cannot be verified without the keys of the platform
		token := serviceToken(platform, "svc:provisioner", tenancy.PermTenantManage)
		rr := send(withoutKeys, controlPlaneRoute{http.MethodGet, controlplane.BasePath + "/manifest"}, token)
		assert.Equal(t, http.StatusServiceUnavailable, rr.Code)
	})
}

func TestControlPlaneIsClosedInDevMode(t *testing.T) {
	// dev mode accepts every request, as a person with every permission
	engine := inmemory.NewStore(clock.RealClock{})
	resolver := &tenancy.Resolver{Mode: tenancy.ModeMulti, Tenants: engine, Stations: engine}
	handler := server.NewInternalHandler(server.InternalDeps{
		Resolver: resolver,
		Engine:   engine,
		Verifier: devVerifier,
		Scoper:   scoperOf(resolver),
	})

	for _, route := range controlPlaneRoutes(t, orgA) {
		for _, token := range []string{"", "anything"} {
			rr := send(handler, route, token)
			assert.Equal(t, http.StatusForbidden, rr.Code, "%s %s", route.method, route.target)
		}
	}
	tenant, err := engine.GetTenant(context.Background(), orgA)
	require.NoError(t, err)
	assert.Nil(t, tenant)
}

func TestApiHandlerDoesNotServeTheControlPlane(t *testing.T) {
	platform, verifier := newPlatformVerifier(t)
	engine := inmemory.NewStore(clock.RealClock{})
	handler := newApiHandler(engine, verifier)
	token := serviceToken(platform, "svc:provisioner", tenancy.AllPermissions...)

	routes := append(controlPlaneRoutes(t, orgA),
		controlPlaneRoute{http.MethodGet, controlplane.BasePath},
		controlPlaneRoute{http.MethodGet, controlplane.BasePath + "/"},
		controlPlaneRoute{http.MethodGet, "/api/v0" + controlplane.BasePath + "/manifest"},
	)
	for _, route := range routes {
		for _, token := range []string{"", token} {
			rr := send(handler, route, token)
			if strings.HasPrefix(route.target, "/api/v0") && token == "" {
				assert.Equal(t, http.StatusUnauthorized, rr.Code, "%s %s", route.method, route.target)
				continue
			}
			assert.Equal(t, http.StatusNotFound, rr.Code, "%s %s", route.method, route.target)
		}
	}
	tenant, err := engine.GetTenant(context.Background(), orgA)
	require.NoError(t, err)
	assert.Nil(t, tenant)
}

func TestInternalHandlerNeedsAVerifier(t *testing.T) {
	engine := inmemory.NewStore(clock.RealClock{})
	assert.PanicsWithValue(t, "server: the internal handler needs a verifier", func() {
		server.NewInternalHandler(server.InternalDeps{Resolver: &tenancy.Resolver{Stations: engine}, Engine: engine})
	})
}

// engineWithHealth is a storage engine that can say whether it works, like the
// PostgreSQL one.
type engineWithHealth struct {
	store.Engine
	err error
}

func (e engineWithHealth) Health(context.Context) error {
	return e.err
}

func TestControlPlaneHealthChecksAStorageEngineThatHasAHealthCheck(t *testing.T) {
	platform, verifier := newPlatformVerifier(t)
	token := serviceToken(platform, "svc:provisioner", tenancy.PermTenantManage)

	for _, tc := range []struct {
		name   string
		err    error
		status int
		health string
	}{
		{"up", nil, http.StatusOK, "ok"},
		{"down", context.DeadlineExceeded, http.StatusServiceUnavailable, "down"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			engine := engineWithHealth{Engine: inmemory.NewStore(clock.RealClock{}), err: tc.err}
			resolver := &tenancy.Resolver{Stations: engine}
			handler := server.NewInternalHandler(server.InternalDeps{
				Resolver: resolver,
				Engine:   engine,
				Verifier: verifier,
				Scoper:   scoperOf(resolver),
			})

			rr := send(handler, controlPlaneRoute{http.MethodGet, controlplane.BasePath + "/health"}, token)
			require.Equal(t, tc.status, rr.Code)
			var health struct {
				Status string `json:"status"`
				Mode   string `json:"mode"`
				Checks map[string]struct {
					Status string `json:"status"`
				} `json:"checks"`
			}
			require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &health))
			assert.Equal(t, tc.health, health.Status)
			assert.Equal(t, "single", health.Mode)
			assert.Equal(t, tc.health, health.Checks["store"].Status)

			// the health check of the probes does not look at the storage engine
			assert.Equal(t, http.StatusOK, get(handler, "/health", "").Code)
		})
	}
}

// A tenant that the platform suspends cannot create or change anything through the API
// from that moment on, and can again from the moment it is resumed: the API does not
// wait until the resolver forgets what it knows about the tenant.
func TestSuspendingATenantStopsItsWritesThroughTheApiAtOnce(t *testing.T) {
	ctx := context.Background()
	engine := inmemory.NewStore(clock.RealClock{})
	require.NoError(t, engine.PutTenant(ctx, &store.Tenant{
		OrgId: orgA, Path: store.OrgPathLabel(orgA), Slug: "tenant-aaaa", OrgKey: "aaaa", Hostnames: []string{"a.example.com"},
	}))
	require.NoError(t, engine.SetChargeStationAuth(ctx, stationOfA, &store.ChargeStationAuth{SecurityProfile: store.TLSWithBasicAuth, OrgId: orgA}))

	// one resolver behind both listeners, as in the manager. It keeps a tenant for an
	// hour: only the control plane makes it read the tenant again.
	resolver := &tenancy.Resolver{Mode: tenancy.ModeMulti, Tenants: engine, Stations: engine, DefaultOrgId: store.LegacyOrgId, CacheTTL: time.Hour}
	platform, verifier := newPlatformVerifier(t)
	internal := server.NewInternalHandler(server.InternalDeps{Resolver: resolver, Engine: engine, Verifier: verifier, Scoper: scoperOf(resolver)})
	apiHandler := server.NewApiHandler(server.ApiDeps{
		Engine:   engine,
		Verifier: verifier,
		Scoper:   scoperOf(resolver),
		Events:   eventsOf(engine, resolver),
	})

	provisioner := serviceToken(platform, "svc:provisioner", tenancy.PermTenantManage)
	claims := platform.Claims(time.Now())
	claims["org"] = orgA
	claims["org_scope"] = "self"
	claims["perms"] = tenancy.ManifestPermissions
	operator := platform.Sign(claims)

	call := func(method, path, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, "/api/v0"+path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+operator)
		rr := httptest.NewRecorder()
		apiHandler.ServeHTTP(rr, req)
		return rr
	}
	setToken := func(uid string) *httptest.ResponseRecorder {
		return call(http.MethodPost, "/token", `{"countryCode":"GB","partyId":"TWK","type":"RFID","uid":"`+uid+
			`","contractId":"GBTWK012345678V","issuer":"TWK","valid":true,"cacheMode":"ALWAYS"}`)
	}
	register := func() *httptest.ResponseRecorder {
		return call(http.MethodPost, "/cs/"+stationOfA, `{"securityProfile":2}`)
	}
	setStatus := func(action string, want controlplane.TenantStateStatus) {
		t.Helper()
		rr := send(internal, controlPlaneRoute{http.MethodPost, controlplane.BasePath + "/tenants/" + orgA + ":" + action}, provisioner)
		require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
		var state controlplane.TenantState
		require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &state))
		require.Equal(t, want, state.Status)
	}
	const suspended = `{"status":"Forbidden","error":"tenant_suspended"}`

	// the resolver knows the tenant as active from now on
	require.Equal(t, http.StatusCreated, setToken("BEFORE").Code)
	require.Equal(t, http.StatusCreated, register().Code)

	setStatus("suspend", controlplane.TenantStateStatusSuspended)

	for name, rr := range map[string]*httptest.ResponseRecorder{"a token": setToken("WHILE"), "a charge station": register()} {
		require.Equal(t, http.StatusForbidden, rr.Code, name)
		assert.JSONEq(t, suspended, rr.Body.String(), name)
	}
	token, err := engine.LookupTokenForOrg(ctx, orgA, "WHILE")
	require.NoError(t, err)
	assert.Nil(t, token)

	// reading and commands go on, and the gateway still lets the charge station in
	assert.Equal(t, http.StatusOK, call(http.MethodGet, "/token", "").Code)
	assert.Equal(t, http.StatusOK, call(http.MethodGet, "/cs/"+stationOfA+"/auth", "").Code)
	assert.Equal(t, http.StatusAccepted, call(http.MethodPost, "/cs/"+stationOfA+"/reset", `{"type":"Soft"}`).Code)
	assert.Equal(t, http.StatusOK, get(internal, "/_internal/v1/station-auth?host=a.example.com&stationId=CP001", "").Code)

	// suspending again changes nothing
	setStatus("suspend", controlplane.TenantStateStatusSuspended)
	require.Equal(t, http.StatusForbidden, setToken("WHILE").Code)

	setStatus("resume", controlplane.TenantStateStatusActive)

	require.Equal(t, http.StatusCreated, setToken("AFTER").Code)
	require.Equal(t, http.StatusCreated, register().Code)
}

// A hard limit on the connectors that the platform sends with the entitlements of a
// tenant stops new charge stations of that tenant from the next request on, and a
// higher limit lets them in again: the API reads the entitlements that are stored, not
// what the resolver keeps of the tenant.
func TestAConnectorLimitFromThePlatformAppliesToTheApiAtOnce(t *testing.T) {
	ctx := context.Background()
	engine := inmemory.NewStore(clock.RealClock{})
	// one resolver behind both listeners, as in the manager. It keeps a tenant for an
	// hour.
	resolver := &tenancy.Resolver{Mode: tenancy.ModeMulti, Tenants: engine, Stations: engine, DefaultOrgId: store.LegacyOrgId, CacheTTL: time.Hour}
	platform, verifier := newPlatformVerifier(t)
	internal := server.NewInternalHandler(server.InternalDeps{Resolver: resolver, Engine: engine, Verifier: verifier, Scoper: scoperOf(resolver)})
	apiHandler := server.NewApiHandler(server.ApiDeps{
		Engine:       engine,
		Verifier:     verifier,
		Scoper:       scoperOf(resolver),
		Entitlements: &entitlements.Enforcer{Tenants: engine, Counter: engine, Mode: tenancy.ModeMulti},
		Events:       eventsOf(engine, resolver),
	})

	provisioner := serviceToken(platform, "svc:provisioner", tenancy.PermTenantManage)
	claims := platform.Claims(time.Now())
	claims["org"] = orgA
	claims["org_scope"] = "self"
	claims["perms"] = tenancy.ManifestPermissions
	operator := platform.Sign(claims)

	putEntitlements := func(document string) {
		t.Helper()
		body := `{"path":"` + store.OrgPathLabel(orgA) + `","slug":"tenant-aaaa","org_key":"aaaa","hostnames":["a.example.com"],"entitlements":` + document + `}`
		req := httptest.NewRequest(http.MethodPut, controlplane.BasePath+"/tenants/"+orgA, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+provisioner)
		rr := httptest.NewRecorder()
		internal.ServeHTTP(rr, req)
		require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	}
	register := func(csId string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/api/v0/cs/"+csId, strings.NewReader(`{"securityProfile":2}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+operator)
		rr := httptest.NewRecorder()
		apiHandler.ServeHTTP(rr, req)
		return rr
	}

	putEntitlements(`{"version":1,"status":"active","features":{"cpms":true},"limits":{"cpms.connectors.max":{"value":2,"enforcement":"hard","scope":"org"}}}`)
	require.Equal(t, http.StatusCreated, register(stationOfA).Code)
	// the charge station reports its two connectors
	for connectorId := 0; connectorId <= 2; connectorId++ {
		require.NoError(t, engine.SetConnectorStatus(ctx, stationOfA, connectorId, &store.ConnectorStatus{
			ChargeStationId: stationOfA, ConnectorId: connectorId, Status: store.ConnectorStatusAvailable,
		}))
	}

	rr := register("aaaa.CP002")
	require.Equal(t, http.StatusForbidden, rr.Code, rr.Body.String())
	assert.JSONEq(t, `{"status":"Forbidden","error":"entitlement_limit_exceeded: cpms.connectors.max (limit 2, current 2, requested 1)"}`, rr.Body.String())
	auth, err := engine.LookupChargeStationAuth(ctx, "aaaa.CP002")
	require.NoError(t, err)
	assert.Nil(t, auth)
	// the charge station that is registered can be registered again, and the gateway
	// still lets it in
	assert.Equal(t, http.StatusCreated, register(stationOfA).Code)
	assert.Equal(t, http.StatusOK, get(internal, "/_internal/v1/station-auth?host=a.example.com&stationId=CP001", "").Code)

	// the same limit, only billed
	putEntitlements(`{"version":2,"limits":{"cpms.connectors.max":{"value":2,"enforcement":"soft","scope":"org"}}}`)
	require.Equal(t, http.StatusCreated, register("aaaa.CP002").Code)

	putEntitlements(`{"version":3,"limits":{"cpms.connectors.max":{"value":2,"enforcement":"hard","scope":"org"}}}`)
	require.Equal(t, http.StatusForbidden, register("aaaa.CP003").Code)

	putEntitlements(`{"version":4,"limits":{"cpms.connectors.max":{"value":3,"enforcement":"hard","scope":"org"}}}`)
	require.Equal(t, http.StatusCreated, register("aaaa.CP003").Code)
}
