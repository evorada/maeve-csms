// SPDX-License-Identifier: Apache-2.0

package api_test

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/thoughtworks/maeve-csms/manager/api"
	"github.com/thoughtworks/maeve-csms/manager/assets"
	"github.com/thoughtworks/maeve-csms/manager/cdrs"
	"github.com/thoughtworks/maeve-csms/manager/entitlements"
	"github.com/thoughtworks/maeve-csms/manager/events"
	"github.com/thoughtworks/maeve-csms/manager/handlers/ocpp16"
	"github.com/thoughtworks/maeve-csms/manager/money"
	"github.com/thoughtworks/maeve-csms/manager/ocpi"
	types "github.com/thoughtworks/maeve-csms/manager/ocpp/ocpp16"
	"github.com/thoughtworks/maeve-csms/manager/rating"
	"github.com/thoughtworks/maeve-csms/manager/sessions"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/store/inmemory"
	"github.com/thoughtworks/maeve-csms/manager/tenancy"
	"k8s.io/utils/clock"
	clockTest "k8s.io/utils/clock/testing"
)

func TestRegisterChargeStation(t *testing.T) {
	server, r, engine, _ := setupServer(t)
	defer server.Close()

	req := httptest.NewRequest(http.MethodPost, "/cs/cs001", strings.NewReader(`{"securityProfile":0}`))
	req.Header.Set("content-type", "application/json")
	rr := httptest.NewRecorder()
	r.ServeHTTP(rr, req)

	assert.Equal(t, http.StatusCreated, rr.Result().StatusCode)
	b, err := io.ReadAll(rr.Result().Body)
	require.NoError(t, err)
	assert.Equal(t, "", string(b))

	// the charge station belongs to the default org of the server
	got, err := engine.LookupChargeStationAuth(context.Background(), "cs001")
	require.NoError(t, err)
	assert.Equal(t, &store.ChargeStationAuth{
		SecurityProfile: store.UnsecuredTransportWithBasicAuth,
		OrgId:           testOrgId,
	}, got)
}

// A charge station id is a station key: "{org_key}.{station id}" with up to 80 characters.
func TestRegisterChargeStationWithStationKey(t *testing.T) {
	register := func(t *testing.T, csId string) (int, store.Engine) {
		t.Helper()
		server, r, engine, _ := setupServer(t)
		defer server.Close()

		req := httptest.NewRequest(http.MethodPost, "/cs/"+csId, strings.NewReader(`{"securityProfile":0}`))
		req.Header.Set("content-type", "application/json")
		rr := httptest.NewRecorder()
		r.ServeHTTP(rr, req)
		return rr.Result().StatusCode, engine
	}

	t.Run("org key and a station id of 48 characters", func(t *testing.T) {
		csId := "abcd1234." + strings.Repeat("A", 48)
		require.Len(t, csId, 57)

		status, engine := register(t, csId)
		assert.Equal(t, http.StatusCreated, status)
		got, err := engine.LookupChargeStationAuth(context.Background(), csId)
		require.NoError(t, err)
		assert.NotNil(t, got)
	})

	t.Run("80 characters", func(t *testing.T) {
		status, _ := register(t, strings.Repeat("A", 80))
		assert.Equal(t, http.StatusCreated, status)
	})

	t.Run("81 characters", func(t *testing.T) {
		csId := strings.Repeat("A", 81)
		status, engine := register(t, csId)
		assert.Equal(t, http.StatusBadRequest, status)
		got, err := engine.LookupChargeStationAuth(context.Background(), csId)
		require.NoError(t, err)
		assert.Nil(t, got)
	})
}

func TestLookupChargeStationAuth(t *testing.T) {
	server, r, engine, _ := setupServer(t)
	defer server.Close()

	err := engine.SetChargeStationAuth(context.Background(), "cs001", &store.ChargeStationAuth{
		SecurityProfile: 1,
	})
	require.NoError(t, err)

	req := httptest.NewRequest(http.MethodGet, "/cs/cs001/auth", strings.NewReader("{}"))
	req.Header.Set("accept", "application/json")
	rr := httptest.NewRecorder()
	r.ServeHTTP(rr, req)

	assert.Equal(t, http.StatusOK, rr.Result().StatusCode)
	b, err := io.ReadAll(rr.Result().Body)
	require.NoError(t, err)

	invalidUsernameAllowed := false
	securityProfile := 1
	want := &api.ChargeStationAuth{
		SecurityProfile:        &securityProfile,
		InvalidUsernameAllowed: &invalidUsernameAllowed,
	}

	got := new(api.ChargeStationAuth)
	err = json.Unmarshal(b, &got)
	require.NoError(t, err)

	assert.Equal(t, want, got)
}

func TestLookupChargeStationAuthThatDoesNotExist(t *testing.T) {
	server, r, _, _ := setupServer(t)
	defer server.Close()

	req := httptest.NewRequest(http.MethodGet, "/cs/unknown/auth", strings.NewReader("{}"))
	req.Header.Set("accept", "application/json")
	rr := httptest.NewRecorder()
	r.ServeHTTP(rr, req)

	assert.Equal(t, http.StatusNotFound, rr.Result().StatusCode)
}

func TestSetToken(t *testing.T) {
	server, r, engine, _ := setupServer(t)
	defer server.Close()

	token := api.Token{
		CacheMode:   "ALWAYS",
		ContractId:  "GB-TWK-012345678-V",
		CountryCode: "GB",
		Issuer:      "Thoughtworks",
		PartyId:     "TWK",
		Type:        "RFID",
		Uid:         "012345678",
		Valid:       true,
	}
	tokenPayload, err := json.Marshal(token)
	require.NoError(t, err)

	req := httptest.NewRequest(http.MethodPost, "/token", bytes.NewReader(tokenPayload))
	req.Header.Set("content-type", "application/json")
	rr := httptest.NewRecorder()
	r.ServeHTTP(rr, req)

	assert.Equal(t, http.StatusCreated, rr.Result().StatusCode)
	b, err := io.ReadAll(rr.Result().Body)
	require.NoError(t, err)
	assert.Equal(t, "", string(b))

	want := &store.Token{
		OrgId:       testOrgId, // the default org of the server
		CountryCode: "GB",
		PartyId:     "TWK",
		Type:        "RFID",
		Uid:         "012345678",
		ContractId:  "GBTWK012345678V",
		Issuer:      "Thoughtworks",
		Valid:       true,
		CacheMode:   "ALWAYS",
	}

	got, err := engine.LookupToken(context.Background(), "012345678")

	assert.Regexp(t, `^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}Z`, got.LastUpdated)
	got.LastUpdated = ""

	require.NoError(t, err)
	assert.Equal(t, want, got)
}

func TestLookupToken(t *testing.T) {
	server, r, engine, c := setupServer(t)
	now := c.Now()
	defer server.Close()

	err := engine.SetToken(context.Background(), &store.Token{
		CountryCode: "GB",
		PartyId:     "TWK",
		Type:        "RFID",
		Uid:         "012345678",
		ContractId:  "GBTWK012345678V",
		Issuer:      "Thoughtworks",
		Valid:       true,
		CacheMode:   "ALWAYS",
		LastUpdated: now.Format(time.RFC3339),
		OrgId:       testOrgId,
	})
	require.NoError(t, err)

	req := httptest.NewRequest(http.MethodGet, "/token/012345678", nil)
	req.Header.Set("accept", "application/json")
	rr := httptest.NewRecorder()
	r.ServeHTTP(rr, req)

	assert.Equal(t, http.StatusOK, rr.Result().StatusCode)
	decoder := json.NewDecoder(rr.Result().Body)
	var got api.Token
	err = decoder.Decode(&got)
	require.NoError(t, err)

	lastUpdatedStr := now.Format(time.RFC3339)
	lastUpdated, err := time.Parse(time.RFC3339, lastUpdatedStr)
	require.NoError(t, err)
	orgId := uuid.MustParse(testOrgId)
	want := api.Token{
		CacheMode:   "ALWAYS",
		ContractId:  "GBTWK012345678V",
		CountryCode: "GB",
		Issuer:      "Thoughtworks",
		LastUpdated: &lastUpdated,
		OrgId:       &orgId,
		PartyId:     "TWK",
		Type:        "RFID",
		Uid:         "012345678",
		Valid:       true,
	}

	assert.Equal(t, want, got)
}

func TestSetAndLookupTokenWithExpiryTime(t *testing.T) {
	server, r, engine, _ := setupServer(t)
	defer server.Close()

	post := func(payload string) {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "/token", strings.NewReader(payload))
		req.Header.Set("content-type", "application/json")
		rr := httptest.NewRecorder()
		r.ServeHTTP(rr, req)
		require.Equal(t, http.StatusCreated, rr.Result().StatusCode)
	}
	get := func() map[string]any {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/token/012345678", nil)
		req.Header.Set("accept", "application/json")
		rr := httptest.NewRecorder()
		r.ServeHTTP(rr, req)
		require.Equal(t, http.StatusOK, rr.Result().StatusCode)
		var got map[string]any
		require.NoError(t, json.NewDecoder(rr.Result().Body).Decode(&got))
		return got
	}

	post(`{
		"cacheMode": "ALWAYS",
		"contractId": "GB-TWK-012345678-V",
		"countryCode": "GB",
		"issuer": "Thoughtworks",
		"partyId": "TWK",
		"type": "RFID",
		"uid": "012345678",
		"valid": true,
		"expiresAt": "2027-01-31T09:30:00+01:00"
	}`)

	expiresAt := time.Date(2027, 1, 31, 8, 30, 0, 0, time.UTC)
	stored, err := engine.LookupToken(context.Background(), "012345678")
	require.NoError(t, err)
	require.NotNil(t, stored)
	require.NotNil(t, stored.ExpiresAt)
	assert.True(t, expiresAt.Equal(*stored.ExpiresAt), "stored expiry time %s, want %s", stored.ExpiresAt, expiresAt)

	got := get()
	require.Contains(t, got, "expiresAt")
	gotExpiresAt, err := time.Parse(time.RFC3339, got["expiresAt"].(string))
	require.NoError(t, err)
	assert.True(t, expiresAt.Equal(gotExpiresAt), "expiresAt %s, want %s", gotExpiresAt, expiresAt)

	// setting the token without expiresAt removes the expiry time
	post(`{
		"cacheMode": "ALWAYS",
		"contractId": "GB-TWK-012345678-V",
		"countryCode": "GB",
		"issuer": "Thoughtworks",
		"partyId": "TWK",
		"type": "RFID",
		"uid": "012345678",
		"valid": true
	}`)

	stored, err = engine.LookupToken(context.Background(), "012345678")
	require.NoError(t, err)
	require.NotNil(t, stored)
	assert.Nil(t, stored.ExpiresAt)
	assert.NotContains(t, get(), "expiresAt")
}

func TestListTokens(t *testing.T) {
	ctx := context.Background()
	server, r, engine, _ := setupServer(t)
	defer server.Close()

	tokens := make([]*store.Token, 20)
	for i := 0; i < 20; i++ {
		tokens[i] = &store.Token{
			OrgId:       testOrgId,
			CountryCode: "GB",
			PartyId:     "TWK",
			Type:        "RFID",
			Uid:         fmt.Sprintf("123456%02d", i),
			ContractId:  "GBTWK012345678V",
			Issuer:      "TWK",
			Valid:       true,
			CacheMode:   store.CacheModeAllowed,
		}
	}

	for _, token := range tokens {
		err := engine.SetToken(ctx, token)
		require.NoError(t, err)
	}

	req := httptest.NewRequest(http.MethodGet, "/token", nil)
	req.Header.Set("accept", "application/json")
	rr := httptest.NewRecorder()
	r.ServeHTTP(rr, req)

	assert.Equal(t, http.StatusOK, rr.Result().StatusCode)
	decoder := json.NewDecoder(rr.Result().Body)
	var got []api.Token
	err := decoder.Decode(&got)
	require.NoError(t, err)

	// the first page of the tokens of the org of the caller
	assert.Len(t, got, 20)
}

func TestSetCertificate(t *testing.T) {
	server, r, engine, _ := setupServer(t)
	defer server.Close()

	cert := generateCertificate(t)
	pemCert := pem.EncodeToMemory(&pem.Block{
		Type:  "CERTIFICATE",
		Bytes: cert.Raw,
	})
	encodedPemCert := strings.Replace(string(pemCert), "\n", "\\n", -1)

	req := httptest.NewRequest(http.MethodPost, "/certificate", strings.NewReader(fmt.Sprintf(`{"certificate":"%s"}`, encodedPemCert)))
	req.Header.Set("content-type", "application/json")
	rr := httptest.NewRecorder()
	r.ServeHTTP(rr, req)

	assert.Equal(t, http.StatusCreated, rr.Result().StatusCode)
	b, err := io.ReadAll(rr.Result().Body)
	require.NoError(t, err)
	assert.Equal(t, "", string(b))

	b64Hash := getCertificateHash(cert)

	got, err := engine.LookupCertificate(context.Background(), b64Hash)
	require.NoError(t, err)

	assert.Equal(t, string(pemCert), got)
}

func TestDeleteCertificate(t *testing.T) {
	server, r, engine, _ := setupServer(t)
	defer server.Close()

	cert := generateCertificate(t)
	pemCert := pem.EncodeToMemory(&pem.Block{
		Type:  "CERTIFICATE",
		Bytes: cert.Raw,
	})

	err := engine.SetCertificate(context.Background(), string(pemCert))
	require.NoError(t, err)

	b64Hash := getCertificateHash(cert)
	req := httptest.NewRequest(http.MethodDelete, fmt.Sprintf("/certificate/%s", b64Hash), nil)
	req.Header.Set("content-type", "application/json")
	rr := httptest.NewRecorder()
	r.ServeHTTP(rr, req)

	assert.Equal(t, http.StatusNoContent, rr.Result().StatusCode)
	b, err := io.ReadAll(rr.Result().Body)
	require.NoError(t, err)
	assert.Equal(t, "", string(b))

	got, err := engine.LookupCertificate(context.Background(), b64Hash)
	require.NoError(t, err)

	assert.Equal(t, "", got)
}

func TestLookupCertificate(t *testing.T) {
	server, r, engine, _ := setupServer(t)
	defer server.Close()

	cert := generateCertificate(t)
	pemCert := pem.EncodeToMemory(&pem.Block{
		Type:  "CERTIFICATE",
		Bytes: cert.Raw,
	})

	err := engine.SetCertificate(context.Background(), string(pemCert))
	require.NoError(t, err)

	b64Hash := getCertificateHash(cert)
	req := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/certificate/%s", b64Hash), nil)
	req.Header.Set("content-type", "application/json")
	rr := httptest.NewRecorder()
	r.ServeHTTP(rr, req)

	assert.Equal(t, http.StatusOK, rr.Result().StatusCode)
	b, err := io.ReadAll(rr.Result().Body)
	require.NoError(t, err)
	assert.JSONEq(t, fmt.Sprintf(`{"certificate":"%s"}`, strings.Replace(string(pemCert), "\n", "\\n", -1)), string(b))
}

func TestRegisterLocation(t *testing.T) {
	server, r, engine, _ := setupServer(t)
	defer server.Close()

	req := httptest.NewRequest(http.MethodPost, "/location/loc001", strings.NewReader(`{
  "name": "Gent Zuid",
  "address": "F.Rooseveltlaan 3A",
  "city": "Gent",
  "party_id": "TWK",
  "postal_code": "9000",
  "country": "BEL",
  "country_code": "BEL",
  "coordinates": {
    "latitude": "51.047599",
    "longitude": "3.729944"
  },
  "parking_type": "ON_STREET"
}`))
	req.Header.Set("content-type", "application/json")
	rr := httptest.NewRecorder()
	r.ServeHTTP(rr, req)

	assert.Equal(t, http.StatusCreated, rr.Result().StatusCode)
	b, err := io.ReadAll(rr.Result().Body)
	require.NoError(t, err)
	assert.Equal(t, "", string(b))

	want := &store.Location{
		OrgId:   testOrgId, // the default org of the server
		Address: "F.Rooseveltlaan 3A",
		City:    "Gent",
		Coordinates: store.GeoLocation{
			Latitude:  "51.047599",
			Longitude: "3.729944",
		},
		Country:     "BEL",
		Evses:       &[]store.Evse{},
		Id:          "loc001",
		Name:        "Gent Zuid",
		ParkingType: "ON_STREET",
		PostalCode:  "9000",
	}
	got, err := engine.LookupLocation(context.Background(), "loc001")
	require.NoError(t, err)
	assert.Equal(t, want, got)
}

func TestRegisterPartyStoresRegistrationInDefaultOrg(t *testing.T) {
	server, r, engine, _ := setupServer(t)
	defer server.Close()

	req := httptest.NewRequest(http.MethodPost, "/register", strings.NewReader(`{"token":"abcdef123456","status":"REGISTERED"}`))
	req.Header.Set("content-type", "application/json")
	rr := httptest.NewRecorder()
	r.ServeHTTP(rr, req)

	require.Equal(t, http.StatusCreated, rr.Result().StatusCode)

	got, err := engine.GetRegistrationDetails(context.Background(), "abcdef123456")
	require.NoError(t, err)
	assert.Equal(t, &store.OcpiRegistration{
		Status: store.OcpiRegistrationStatusRegistered,
		OrgId:  testOrgId,
	}, got)
}

// testOrgId is the default org of the API server under test, and the org of the caller
// of its requests: the org that owns what is created through the API.
const testOrgId = "0193b2c4-0000-7000-8000-00000000000a"

// setupServer creates a single-tenant API server on an in-memory store. Every request
// is made by a caller of the default org with every permission.
func setupServer(t *testing.T) (*httptest.Server, *chi.Mux, store.Engine, clock.PassiveClock) {
	now := time.Now().UTC()
	c := clockTest.NewFakePassiveClock(now)
	engine := inmemory.NewStore(c)
	ocpiApi := ocpi.NewOCPI(engine, nil, "GB", "TWK", testOrgId)

	r := newSingleTenantRouter(t, engine, c, ocpiApi)
	server := httptest.NewServer(r)

	return server, r, engine, c
}

// registerStation registers a charge station of the default org of the server: the API
// answers 404 for a charge station that is not registered.
func registerStation(t *testing.T, engine store.Engine, csId string) {
	t.Helper()
	require.NoError(t, engine.SetChargeStationAuth(context.Background(), csId, &store.ChargeStationAuth{
		SecurityProfile: store.TLSWithBasicAuth,
		OrgId:           testOrgId,
	}))
}

// newSingleTenantRouter creates the router of a single-tenant API server: the default
// org is testOrgId and every request is made by a caller of that org with every
// permission.
func newSingleTenantRouter(t *testing.T, engine store.Engine, c clock.PassiveClock, ocpiApi ocpi.Api) *chi.Mux {
	t.Helper()

	scoper := &tenancy.Scoper{
		Mode:         tenancy.ModeSingle,
		Resolver:     &tenancy.Resolver{Stations: engine, DefaultOrgId: testOrgId},
		DefaultOrgId: testOrgId,
	}
	caller := &tenancy.Principal{
		Subject:  "user:test",
		OrgId:    testOrgId,
		OrgScope: tenancy.OrgScopeSelf,
		Perms:    tenancy.AllPermissions,
	}
	return newRouter(t, engine, c, ocpiApi, scoper, func(*http.Request) *tenancy.Principal { return caller }, api.ValidationMiddleware)
}

// newRouter creates the router of an API server as the manager mounts it: behind the
// authorisation of every operation, with the limits of the entitlements of the tenants
// in the store, and with the domain events in the outbox of the store. callerOf gives
// the caller of a request, in place of the token verification of the manager; nil is a
// request without a caller. The middlewares run after the caller is known and before
// the operation is.
func newRouter(t *testing.T, engine store.Engine, c clock.PassiveClock, ocpiApi ocpi.Api, scoper *tenancy.Scoper, callerOf func(*http.Request) *tenancy.Principal, middlewares ...func(http.Handler) http.Handler) *chi.Mux {
	t.Helper()

	domainEvents := &events.OutboxEmitter{Store: engine, Orgs: scoper.Resolver, Clock: c, Product: events.Product}
	enforcer := &entitlements.Enforcer{Tenants: engine, Counter: engine, Mode: scoper.Mode}
	srv, err := api.NewServer(engine, c, ocpiApi, domainEvents, api.WithScoper(scoper), api.WithEntitlements(enforcer),
		api.WithCdrs(newCdrGenerator(engine, c, domainEvents, scoper)))
	require.NoError(t, err)
	return routerOf(t, srv, scoper, callerOf, middlewares...)
}

// newCdrGenerator creates what makes and corrects the CDRs, as the manager sets it up on
// a storage engine that keeps CDRs.
func newCdrGenerator(engine store.Engine, c clock.PassiveClock, domainEvents events.Emitter, scoper *tenancy.Scoper) *cdrs.Generator {
	service := &sessions.Service{
		Analyzer: &rating.Analyzer{
			Transactions: engine, MeterValues: engine, Assets: engine, Registry: engine, Tariffs: engine,
			Defaults: rating.DefaultIdleSettings(), Clock: c,
		},
		Transactions: engine, MeterValues: engine, Tariffs: engine, Assets: engine, Registry: engine, Tx: engine, Clock: c,
	}
	return &cdrs.Generator{
		Sessions: service, Cdrs: engine, Tokens: engine, Groups: engine, Assets: engine, Registry: engine, Commands: engine,
		Parties: assets.TenantParties{Tenants: engine}, Orgs: scoper.Resolver, Tx: engine, Events: domainEvents, Currency: "EUR",
		Tenants: &tenancy.ConfigProvider{Resolver: scoper.Resolver}, Clock: c,
	}
}

// routerOf mounts an API server as newRouter does.
func routerOf(t *testing.T, srv *api.Server, scoper *tenancy.Scoper, callerOf func(*http.Request) *tenancy.Principal, middlewares ...func(http.Handler) http.Handler) *chi.Mux {
	t.Helper()

	swagger, err := api.GetSwagger()
	require.NoError(t, err)
	permissions, err := api.BuildPermissionIndex(swagger)
	require.NoError(t, err)

	r := chi.NewRouter()
	r.Use(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			if p := callerOf(req); p != nil {
				req = req.WithContext(tenancy.WithPrincipal(req.Context(), p))
			}
			next.ServeHTTP(w, req)
		})
	})
	r.Use(api.ActorMiddleware)
	r.Use(middlewares...)
	r.Mount("/", api.HandlerWithOptions(srv, api.ChiServerOptions{
		Middlewares: []api.MiddlewareFunc{api.AuthzMiddleware(scoper, permissions, "")},
	}))
	return r
}

func generateCertificate(t *testing.T) *x509.Certificate {
	keyPair, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)

	notBefore := time.Now()
	notAfter := notBefore.Add(24 * time.Hour)

	serialNumberLimit := new(big.Int).Lsh(big.NewInt(1), 128)
	serialNumber, err := rand.Int(rand.Reader, serialNumberLimit)
	require.NoError(t, err)

	template := x509.Certificate{
		SerialNumber: serialNumber,
		Subject: pkix.Name{
			Organization: []string{"Thoughtworks"},
		},
		NotBefore: notBefore,
		NotAfter:  notAfter,

		KeyUsage:              x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
		BasicConstraintsValid: true,
	}

	derBytes, err := x509.CreateCertificate(rand.Reader, &template, &template, &keyPair.PublicKey, keyPair)
	require.NoError(t, err)

	cert, err := x509.ParseCertificate(derBytes)
	require.NoError(t, err)

	return cert
}

func getCertificateHash(cert *x509.Certificate) string {
	hash := sha256.Sum256(cert.Raw)
	b64Hash := base64.RawURLEncoding.EncodeToString(hash[:])
	return b64Hash
}

func TestCreateReservation(t *testing.T) {
	server, r, engine, _ := setupServer(t)
	defer server.Close()
	registerStation(t, engine, "cs001")

	expiryTime := time.Now().Add(1 * time.Hour).Format(time.RFC3339)
	body := fmt.Sprintf(`{
		"reservationId": 12345,
		"connectorId": 1,
		"idTag": "USER001",
		"expiryDate": "%s"
	}`, expiryTime)

	req := httptest.NewRequest(http.MethodPost, "/cs/cs001/reservation", strings.NewReader(body))
	req.Header.Set("content-type", "application/json")
	rr := httptest.NewRecorder()
	r.ServeHTTP(rr, req)

	assert.Equal(t, http.StatusAccepted, rr.Result().StatusCode)
}

func TestCreateReservationWithParentIdTag(t *testing.T) {
	server, r, engine, _ := setupServer(t)
	defer server.Close()
	registerStation(t, engine, "cs001")

	expiryTime := time.Now().Add(1 * time.Hour).Format(time.RFC3339)
	body := fmt.Sprintf(`{
		"reservationId": 12346,
		"connectorId": 2,
		"idTag": "USER002",
		"parentIdTag": "PARENT001",
		"expiryDate": "%s"
	}`, expiryTime)

	req := httptest.NewRequest(http.MethodPost, "/cs/cs001/reservation", strings.NewReader(body))
	req.Header.Set("content-type", "application/json")
	rr := httptest.NewRecorder()
	r.ServeHTTP(rr, req)

	assert.Equal(t, http.StatusAccepted, rr.Result().StatusCode)
}

func TestCancelReservation(t *testing.T) {
	server, r, engine, c := setupServer(t)
	defer server.Close()
	registerStation(t, engine, "cs001")

	// First create a reservation
	ctx := context.Background()
	parentTag := "PARENT001"
	err := engine.CreateReservation(ctx, &store.Reservation{
		ReservationId:   12345,
		ChargeStationId: "cs001",
		ConnectorId:     1,
		IdTag:           "USER001",
		ParentIdTag:     &parentTag,
		ExpiryDate:      c.Now().Add(1 * time.Hour),
		Status:          store.ReservationStatusAccepted,
		CreatedAt:       c.Now(),
	})
	require.NoError(t, err)

	// Now cancel it
	req := httptest.NewRequest(http.MethodDelete, "/cs/cs001/reservation/12345", nil)
	rr := httptest.NewRecorder()
	r.ServeHTTP(rr, req)

	assert.Equal(t, http.StatusAccepted, rr.Result().StatusCode)

	// Verify it was cancelled
	reservation, err := engine.GetReservation(ctx, 12345)
	require.NoError(t, err)
	assert.Equal(t, store.ReservationStatusCancelled, reservation.Status)
}

func TestCancelReservationNotFound(t *testing.T) {
	server, r, _, _ := setupServer(t)
	defer server.Close()

	req := httptest.NewRequest(http.MethodDelete, "/cs/cs001/reservation/99999", nil)
	rr := httptest.NewRecorder()
	r.ServeHTTP(rr, req)

	assert.Equal(t, http.StatusNotFound, rr.Result().StatusCode)
}

func TestCancelReservationWrongChargeStation(t *testing.T) {
	server, r, engine, c := setupServer(t)
	defer server.Close()

	// Create a reservation for cs001
	ctx := context.Background()
	err := engine.CreateReservation(ctx, &store.Reservation{
		ReservationId:   12345,
		ChargeStationId: "cs001",
		ConnectorId:     1,
		IdTag:           "USER001",
		ExpiryDate:      c.Now().Add(1 * time.Hour),
		Status:          store.ReservationStatusAccepted,
		CreatedAt:       c.Now(),
	})
	require.NoError(t, err)

	// Try to cancel it from cs002
	req := httptest.NewRequest(http.MethodDelete, "/cs/cs002/reservation/12345", nil)
	rr := httptest.NewRecorder()
	r.ServeHTTP(rr, req)

	assert.Equal(t, http.StatusNotFound, rr.Result().StatusCode)
}

func TestListReservations(t *testing.T) {
	server, r, engine, c := setupServer(t)
	defer server.Close()
	registerStation(t, engine, "cs001")

	// Create some reservations
	ctx := context.Background()
	err := engine.CreateReservation(ctx, &store.Reservation{
		ReservationId:   12345,
		ChargeStationId: "cs001",
		ConnectorId:     1,
		IdTag:           "USER001",
		ExpiryDate:      c.Now().Add(1 * time.Hour),
		Status:          store.ReservationStatusAccepted,
		CreatedAt:       c.Now(),
	})
	require.NoError(t, err)

	err = engine.CreateReservation(ctx, &store.Reservation{
		ReservationId:   12346,
		ChargeStationId: "cs001",
		ConnectorId:     2,
		IdTag:           "USER002",
		ExpiryDate:      c.Now().Add(2 * time.Hour),
		Status:          store.ReservationStatusAccepted,
		CreatedAt:       c.Now(),
	})
	require.NoError(t, err)

	// Create a cancelled reservation (should not appear in active list)
	err = engine.CreateReservation(ctx, &store.Reservation{
		ReservationId:   12347,
		ChargeStationId: "cs001",
		ConnectorId:     3,
		IdTag:           "USER003",
		ExpiryDate:      c.Now().Add(1 * time.Hour),
		Status:          store.ReservationStatusCancelled,
		CreatedAt:       c.Now(),
	})
	require.NoError(t, err)

	// List active reservations
	req := httptest.NewRequest(http.MethodGet, "/cs/cs001/reservations?status=active", nil)
	rr := httptest.NewRecorder()
	r.ServeHTTP(rr, req)

	assert.Equal(t, http.StatusOK, rr.Result().StatusCode)

	var response api.ReservationList
	err = json.NewDecoder(rr.Result().Body).Decode(&response)
	require.NoError(t, err)

	// Should only have 2 active reservations
	assert.Len(t, response.Reservations, 2)
	assert.Equal(t, int32(12345), response.Reservations[0].ReservationId)
	assert.Equal(t, int32(12346), response.Reservations[1].ReservationId)
}

func TestListReservationsEmpty(t *testing.T) {
	server, r, engine, _ := setupServer(t)
	defer server.Close()
	registerStation(t, engine, "cs001")

	req := httptest.NewRequest(http.MethodGet, "/cs/cs001/reservations", nil)
	rr := httptest.NewRecorder()
	r.ServeHTTP(rr, req)

	assert.Equal(t, http.StatusOK, rr.Result().StatusCode)

	var response api.ReservationList
	err := json.NewDecoder(rr.Result().Body).Decode(&response)
	require.NoError(t, err)

	assert.Empty(t, response.Reservations)
}

func TestGetLocalListVersion(t *testing.T) {
	server, r, engine, _ := setupServer(t)
	defer server.Close()
	registerStation(t, engine, "cs001")

	// Set up some data
	err := engine.UpdateLocalAuthList(context.Background(), "cs001", 5, store.LocalAuthListUpdateTypeFull, nil)
	require.NoError(t, err)

	req := httptest.NewRequest(http.MethodGet, "/cs/cs001/local-list/version", nil)
	req.Header.Set("accept", "application/json")
	rr := httptest.NewRecorder()
	r.ServeHTTP(rr, req)

	assert.Equal(t, http.StatusOK, rr.Result().StatusCode)
	b, err := io.ReadAll(rr.Result().Body)
	require.NoError(t, err)

	var got api.LocalListVersionResponse
	err = json.Unmarshal(b, &got)
	require.NoError(t, err)

	assert.Equal(t, int32(5), got.ListVersion)
}

func TestGetLocalListVersionForNewChargeStation(t *testing.T) {
	server, r, engine, _ := setupServer(t)
	defer server.Close()
	registerStation(t, engine, "new-cs")

	req := httptest.NewRequest(http.MethodGet, "/cs/new-cs/local-list/version", nil)
	req.Header.Set("accept", "application/json")
	rr := httptest.NewRecorder()
	r.ServeHTTP(rr, req)

	assert.Equal(t, http.StatusOK, rr.Result().StatusCode)
	b, err := io.ReadAll(rr.Result().Body)
	require.NoError(t, err)

	var got api.LocalListVersionResponse
	err = json.Unmarshal(b, &got)
	require.NoError(t, err)

	assert.Equal(t, int32(0), got.ListVersion)
}

func TestGetLocalAuthorizationList(t *testing.T) {
	server, r, engine, _ := setupServer(t)
	defer server.Close()
	registerStation(t, engine, "cs001")

	// Set up test data
	expiryDate := time.Now().Add(24 * time.Hour).Format(time.RFC3339)
	parentIdTag := "PARENT001"
	entries := []*store.LocalAuthListEntry{
		{
			IdTag: "USER001",
			IdTagInfo: &store.IdTagInfo{
				Status:      store.IdTagStatusAccepted,
				ExpiryDate:  &expiryDate,
				ParentIdTag: &parentIdTag,
			},
		},
		{
			IdTag: "USER002",
			IdTagInfo: &store.IdTagInfo{
				Status: store.IdTagStatusBlocked,
			},
		},
	}

	err := engine.UpdateLocalAuthList(context.Background(), "cs001", 3, store.LocalAuthListUpdateTypeFull, entries)
	require.NoError(t, err)

	req := httptest.NewRequest(http.MethodGet, "/cs/cs001/local-list", nil)
	req.Header.Set("accept", "application/json")
	rr := httptest.NewRecorder()
	r.ServeHTTP(rr, req)

	assert.Equal(t, http.StatusOK, rr.Result().StatusCode)
	b, err := io.ReadAll(rr.Result().Body)
	require.NoError(t, err)

	var got api.LocalAuthorizationListResponse
	err = json.Unmarshal(b, &got)
	require.NoError(t, err)

	assert.Equal(t, int32(3), got.ListVersion)
	assert.Len(t, got.LocalAuthorizationList, 2)
	assert.Equal(t, "USER001", got.LocalAuthorizationList[0].IdTag)
	assert.Equal(t, api.IdTagInfoStatusAccepted, got.LocalAuthorizationList[0].IdTagInfo.Status)
	assert.NotNil(t, got.LocalAuthorizationList[0].IdTagInfo.ExpiryDate)
	assert.NotNil(t, got.LocalAuthorizationList[0].IdTagInfo.ParentIdTag)
	assert.Equal(t, parentIdTag, *got.LocalAuthorizationList[0].IdTagInfo.ParentIdTag)

	assert.Equal(t, "USER002", got.LocalAuthorizationList[1].IdTag)
	assert.Equal(t, api.IdTagInfoStatusBlocked, got.LocalAuthorizationList[1].IdTagInfo.Status)
}

func TestUpdateLocalAuthorizationListFull(t *testing.T) {
	server, r, engine, _ := setupServer(t)
	defer server.Close()
	registerStation(t, engine, "cs001")

	expiryDate := time.Now().Add(48 * time.Hour)
	parentIdTag := "PARENT002"
	reqBody := api.UpdateLocalListRequest{
		ListVersion: 10,
		UpdateType:  api.Full,
		LocalAuthorizationList: &[]api.LocalAuthorizationEntry{
			{
				IdTag: "USER003",
				IdTagInfo: api.IdTagInfo{
					Status:      api.IdTagInfoStatusAccepted,
					ExpiryDate:  &expiryDate,
					ParentIdTag: &parentIdTag,
				},
			},
		},
	}

	body, err := json.Marshal(reqBody)
	require.NoError(t, err)

	req := httptest.NewRequest(http.MethodPost, "/cs/cs001/local-list", bytes.NewReader(body))
	req.Header.Set("content-type", "application/json")
	rr := httptest.NewRecorder()
	r.ServeHTTP(rr, req)

	assert.Equal(t, http.StatusAccepted, rr.Result().StatusCode)

	// Verify the update was stored
	version, err := engine.GetLocalListVersion(context.Background(), "cs001")
	require.NoError(t, err)
	assert.Equal(t, 10, version)

	entries, err := engine.GetLocalAuthList(context.Background(), "cs001")
	require.NoError(t, err)
	assert.Len(t, entries, 1)
	assert.Equal(t, "USER003", entries[0].IdTag)
}

func TestUpdateLocalAuthorizationListDifferential(t *testing.T) {
	server, r, engine, _ := setupServer(t)
	defer server.Close()
	registerStation(t, engine, "cs001")

	// Set up initial list
	initialEntries := []*store.LocalAuthListEntry{
		{
			IdTag: "USER001",
			IdTagInfo: &store.IdTagInfo{
				Status: store.IdTagStatusAccepted,
			},
		},
	}
	err := engine.UpdateLocalAuthList(context.Background(), "cs001", 5, store.LocalAuthListUpdateTypeFull, initialEntries)
	require.NoError(t, err)

	// Add new entry via differential update
	reqBody := api.UpdateLocalListRequest{
		ListVersion: 6,
		UpdateType:  api.Differential,
		LocalAuthorizationList: &[]api.LocalAuthorizationEntry{
			{
				IdTag: "USER002",
				IdTagInfo: api.IdTagInfo{
					Status: api.IdTagInfoStatusBlocked,
				},
			},
		},
	}

	body, err := json.Marshal(reqBody)
	require.NoError(t, err)

	req := httptest.NewRequest(http.MethodPost, "/cs/cs001/local-list", bytes.NewReader(body))
	req.Header.Set("content-type", "application/json")
	rr := httptest.NewRecorder()
	r.ServeHTTP(rr, req)

	assert.Equal(t, http.StatusAccepted, rr.Result().StatusCode)

	// Verify the update
	version, err := engine.GetLocalListVersion(context.Background(), "cs001")
	require.NoError(t, err)
	assert.Equal(t, 6, version)

	entries, err := engine.GetLocalAuthList(context.Background(), "cs001")
	require.NoError(t, err)
	assert.Len(t, entries, 2)
}

func TestUpdateLocalAuthorizationListInvalidUpdateType(t *testing.T) {
	server, r, _, _ := setupServer(t)
	defer server.Close()

	reqBody := map[string]interface{}{
		"listVersion": 1,
		"updateType":  "Invalid",
	}

	body, err := json.Marshal(reqBody)
	require.NoError(t, err)

	req := httptest.NewRequest(http.MethodPost, "/cs/cs001/local-list", bytes.NewReader(body))
	req.Header.Set("content-type", "application/json")
	rr := httptest.NewRecorder()
	r.ServeHTTP(rr, req)

	assert.Equal(t, http.StatusBadRequest, rr.Result().StatusCode)
}

func TestGetChargeStationConfiguration(t *testing.T) {
	server, r, engine, _ := setupServer(t)
	defer server.Close()
	registerStation(t, engine, "cs001")

	// Setup test data
	err := engine.UpdateChargeStationSettings(context.Background(), "cs001", &store.ChargeStationSettings{
		ChargeStationId: "cs001",
		Settings: map[string]*store.ChargeStationSetting{
			"HeartbeatInterval": {
				Value:  "300",
				Status: store.ChargeStationSettingStatusAccepted,
			},
			"MeterValueSampleInterval": {
				Value:  "60",
				Status: store.ChargeStationSettingStatusAccepted,
			},
		},
	})
	require.NoError(t, err)

	req := httptest.NewRequest(http.MethodGet, "/cs/cs001/configuration", nil)
	req.Header.Set("accept", "application/json")
	rr := httptest.NewRecorder()
	r.ServeHTTP(rr, req)

	assert.Equal(t, http.StatusOK, rr.Result().StatusCode)
	b, err := io.ReadAll(rr.Result().Body)
	require.NoError(t, err)

	var got api.ConfigurationResponse
	err = json.Unmarshal(b, &got)
	require.NoError(t, err)

	assert.Len(t, got.ConfigurationKey, 2)
	// Check that both keys are present (order may vary)
	keys := make(map[string]string)
	for _, kv := range got.ConfigurationKey {
		if kv.Value != nil {
			keys[kv.Key] = *kv.Value
		}
	}
	assert.Equal(t, "300", keys["HeartbeatInterval"])
	assert.Equal(t, "60", keys["MeterValueSampleInterval"])
}

func TestGetChargeStationConfigurationWithFilter(t *testing.T) {
	server, r, engine, _ := setupServer(t)
	defer server.Close()
	registerStation(t, engine, "cs001")

	// Setup test data
	err := engine.UpdateChargeStationSettings(context.Background(), "cs001", &store.ChargeStationSettings{
		ChargeStationId: "cs001",
		Settings: map[string]*store.ChargeStationSetting{
			"HeartbeatInterval": {
				Value:  "300",
				Status: store.ChargeStationSettingStatusAccepted,
			},
			"MeterValueSampleInterval": {
				Value:  "60",
				Status: store.ChargeStationSettingStatusAccepted,
			},
		},
	})
	require.NoError(t, err)

	req := httptest.NewRequest(http.MethodGet, "/cs/cs001/configuration?key=HeartbeatInterval", nil)
	req.Header.Set("accept", "application/json")
	rr := httptest.NewRecorder()
	r.ServeHTTP(rr, req)

	assert.Equal(t, http.StatusOK, rr.Result().StatusCode)
	b, err := io.ReadAll(rr.Result().Body)
	require.NoError(t, err)

	var got api.ConfigurationResponse
	err = json.Unmarshal(b, &got)
	require.NoError(t, err)

	assert.Len(t, got.ConfigurationKey, 1)
	assert.Equal(t, "HeartbeatInterval", got.ConfigurationKey[0].Key)
	assert.NotNil(t, got.ConfigurationKey[0].Value)
	assert.Equal(t, "300", *got.ConfigurationKey[0].Value)
}

func TestChangeChargeStationConfiguration(t *testing.T) {
	server, r, engine, _ := setupServer(t)
	defer server.Close()
	registerStation(t, engine, "cs001")

	reqBody := `{"HeartbeatInterval": "600", "MeterValueSampleInterval": "120"}`
	req := httptest.NewRequest(http.MethodPatch, "/cs/cs001/configuration", strings.NewReader(reqBody))
	req.Header.Set("content-type", "application/json")
	rr := httptest.NewRecorder()
	r.ServeHTTP(rr, req)

	assert.Equal(t, http.StatusAccepted, rr.Result().StatusCode)
	b, err := io.ReadAll(rr.Result().Body)
	require.NoError(t, err)

	var got api.ConfigurationChangeResponse
	err = json.Unmarshal(b, &got)
	require.NoError(t, err)

	assert.Len(t, got.Results, 2)

	// Verify settings were stored
	settings, err := engine.LookupChargeStationSettings(context.Background(), "cs001")
	require.NoError(t, err)
	assert.NotNil(t, settings)
	assert.Equal(t, "600", settings.Settings["HeartbeatInterval"].Value)
	assert.Equal(t, store.ChargeStationSettingStatusPending, settings.Settings["HeartbeatInterval"].Status)
	assert.Equal(t, "120", settings.Settings["MeterValueSampleInterval"].Value)
	assert.Equal(t, store.ChargeStationSettingStatusPending, settings.Settings["MeterValueSampleInterval"].Status)
}

func TestGetChargeStationVariables(t *testing.T) {
	server, r, engine, _ := setupServer(t)
	defer server.Close()
	registerStation(t, engine, "cs001")

	req := httptest.NewRequest(http.MethodGet, "/cs/cs001/variables", nil)
	req.Header.Set("accept", "application/json")
	rr := httptest.NewRecorder()
	r.ServeHTTP(rr, req)

	assert.Equal(t, http.StatusOK, rr.Result().StatusCode)
	b, err := io.ReadAll(rr.Result().Body)
	require.NoError(t, err)

	var got api.VariablesResponse
	err = json.Unmarshal(b, &got)
	require.NoError(t, err)

	// Should return empty array for now (not implemented)
	assert.Empty(t, got.Variables)
}

func TestSetChargeStationVariables(t *testing.T) {
	server, r, engine, _ := setupServer(t)
	defer server.Close()
	registerStation(t, engine, "cs001")

	reqBody := `{"variables": [{"component": {"name": "OCPPCommCtrlr"}, "variable": {"name": "HeartbeatInterval"}, "attributeValue": "600"}]}`
	req := httptest.NewRequest(http.MethodPatch, "/cs/cs001/variables", strings.NewReader(reqBody))
	req.Header.Set("content-type", "application/json")
	rr := httptest.NewRecorder()
	r.ServeHTTP(rr, req)

	assert.Equal(t, http.StatusAccepted, rr.Result().StatusCode)
	b, err := io.ReadAll(rr.Result().Body)
	require.NoError(t, err)

	var got api.VariablesChangeResponse
	err = json.Unmarshal(b, &got)
	require.NoError(t, err)

	assert.Len(t, got.Results, 1)
	assert.Equal(t, "Accepted", string(got.Results[0].AttributeStatus))
	assert.Equal(t, "OCPPCommCtrlr", got.Results[0].Component.Name)
	assert.Equal(t, "HeartbeatInterval", got.Results[0].Variable.Name)
}

// getJson sends a GET request and decodes the body of the 200 response into got.
func getJson(t *testing.T, r *chi.Mux, url string, got any) {
	t.Helper()

	req := httptest.NewRequest(http.MethodGet, url, nil)
	req.Header.Set("accept", "application/json")
	rr := httptest.NewRecorder()
	r.ServeHTTP(rr, req)

	b, err := io.ReadAll(rr.Result().Body)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, rr.Result().StatusCode, string(b))
	require.NoError(t, json.Unmarshal(b, got), string(b))
}

func transactionSample(sampleContext, measurand string, value float64) store.SampledValue {
	location := "Outlet"
	return store.SampledValue{
		Context:       &sampleContext,
		Location:      &location,
		Measurand:     &measurand,
		UnitOfMeasure: &store.UnitOfMeasure{Unit: "Wh"},
		Value:         value,
	}
}

// TestTransactionsReturnOcpp16Transaction checks that what the OCPP 1.6 StartTransaction
// and StopTransaction handlers store is returned by the list and by the detail.
func TestTransactionsReturnOcpp16Transaction(t *testing.T) {
	server, r, engine, c := setupServer(t)
	defer server.Close()
	registerStation(t, engine, "cs001")
	ctx := context.Background()

	require.NoError(t, engine.SetToken(ctx, &store.Token{
		OrgId:       store.LegacyOrgId,
		CountryCode: "GB",
		PartyId:     "TWK",
		Type:        "RFID",
		Uid:         "MYRFIDTAG",
		ContractId:  "GBTWK012345678V",
		Issuer:      "Thoughtworks",
		Valid:       true,
		CacheMode:   "NEVER",
	}))

	startHandler := ocpp16.StartTransactionHandler{
		Clock:            c,
		TokenStore:       engine,
		OrgResolver:      &tenancy.Resolver{Stations: engine},
		TransactionStore: engine,
		ReservationStore: engine,
		Tx:               engine,
		Events:           events.NopEmitter{},
	}
	startResponse, err := startHandler.HandleCall(ctx, "cs001", &types.StartTransactionJson{
		ConnectorId: 2,
		IdTag:       "MYRFIDTAG",
		MeterStart:  1000,
		Timestamp:   "2026-11-26T10:00:00Z",
	})
	require.NoError(t, err)
	transactionId := startResponse.(*types.StartTransactionResponseJson).TransactionId
	wantTransactionId := ocpp16.ConvertToUUID(transactionId)

	startTime := time.Date(2026, 11, 26, 10, 0, 0, 0, time.UTC)
	stopTime := time.Date(2026, 11, 26, 10, 30, 0, 0, time.UTC)
	connectorId := 2
	tokenType := "ISO14443"
	outlet := "Outlet"
	energyRegister := "Energy.Active.Import.Register"
	wattHours := "Wh"
	transactionBegin := "Transaction.Begin"
	transactionEnd := "Transaction.End"
	beginMeterValue := api.MeterValue{
		Timestamp: startTime,
		SampledValue: []api.MeterValuesSampledValue{
			{Value: "1000", Context: &transactionBegin, Location: &outlet, Measurand: &energyRegister, Unit: &wattHours},
		},
	}

	// while the transaction is active
	gotList := new(api.TransactionList)
	getJson(t, r, "/cs/cs001/transactions", gotList)
	wantList := &api.TransactionList{
		Total:  1,
		Limit:  50,
		Offset: 0,
		Transactions: []api.TransactionSummary{
			{
				TransactionId: wantTransactionId,
				IdTag:         "MYRFIDTAG",
				StartTime:     startTime,
				MeterStart:    1000,
				Status:        api.TransactionSummaryStatusActive,
				ConnectorId:   &connectorId,
				EvseId:        &connectorId,
			},
		},
	}
	assert.Equal(t, wantList, gotList)

	gotDetail := new(api.TransactionDetail)
	getJson(t, r, "/cs/cs001/transaction/"+wantTransactionId, gotDetail)
	wantDetail := &api.TransactionDetail{
		TransactionId: wantTransactionId,
		IdTag:         "MYRFIDTAG",
		TokenType:     &tokenType,
		StartTime:     startTime,
		MeterStart:    1000,
		Status:        api.TransactionDetailStatusActive,
		ConnectorId:   &connectorId,
		EvseId:        &connectorId,
		MeterValues:   []api.MeterValue{beginMeterValue},
	}
	assert.Equal(t, wantDetail, gotDetail)

	// after the stop
	stopHandler := ocpp16.StopTransactionHandler{
		Clock:            c,
		TokenStore:       engine,
		OrgResolver:      &tenancy.Resolver{Stations: engine},
		TransactionStore: engine,
		Tx:               engine,
		Events:           events.NopEmitter{},
	}
	reason := types.StopTransactionJsonReasonEVDisconnected
	_, err = stopHandler.HandleCall(ctx, "cs001", &types.StopTransactionJson{
		TransactionId: transactionId,
		MeterStop:     2500,
		Reason:        &reason,
		Timestamp:     "2026-11-26T10:30:00Z",
	})
	require.NoError(t, err)

	meterStop := 2500
	energy := int64(1500)
	stopReason := "EVDisconnected"

	gotList = new(api.TransactionList)
	getJson(t, r, "/cs/cs001/transactions", gotList)
	wantList.Transactions[0].Status = api.TransactionSummaryStatusCompleted
	wantList.Transactions[0].StopTime = &stopTime
	wantList.Transactions[0].MeterStop = &meterStop
	wantList.Transactions[0].StopReason = &stopReason
	wantList.Transactions[0].EnergyWh = &energy
	assert.Equal(t, wantList, gotList)

	gotDetail = new(api.TransactionDetail)
	getJson(t, r, "/cs/cs001/transaction/"+wantTransactionId, gotDetail)
	wantDetail.Status = api.TransactionDetailStatusCompleted
	wantDetail.StopTime = &stopTime
	wantDetail.MeterStop = &meterStop
	wantDetail.StopReason = &stopReason
	wantDetail.EnergyWh = &energy
	wantDetail.MeterValues = []api.MeterValue{
		beginMeterValue,
		{
			Timestamp: stopTime,
			SampledValue: []api.MeterValuesSampledValue{
				{Value: "2500", Context: &transactionEnd, Location: &outlet, Measurand: &energyRegister, Unit: &wattHours},
			},
		},
	}
	assert.Equal(t, wantDetail, gotDetail)
}

// TestTransactionsPreferStoredDetailsOverSamples checks that the times and the meter
// readings that are stored with the transaction win over the ones of its samples.
func TestTransactionsPreferStoredDetailsOverSamples(t *testing.T) {
	server, r, engine, _ := setupServer(t)
	defer server.Close()
	registerStation(t, engine, "cs001")
	ctx := context.Background()

	err := engine.CreateTransaction(ctx, "cs001", "tx001", "MYRFIDTAG", "ISO14443", []store.MeterValue{
		{
			Timestamp:     "2026-11-26T10:00:07Z",
			SampledValues: []store.SampledValue{transactionSample("Sample.Periodic", "Energy.Active.Import.Register", 1010)},
		},
	}, 0, false)
	require.NoError(t, err)
	err = engine.EndTransaction(ctx, "cs001", "tx001", "MYRFIDTAG", "ISO14443", []store.MeterValue{
		{
			Timestamp:     "2026-11-26T10:29:55Z",
			SampledValues: []store.SampledValue{transactionSample("Sample.Periodic", "Energy.Active.Import.Register", 2490)},
		},
	}, 1)
	require.NoError(t, err)

	startTime := time.Date(2026, 11, 26, 10, 0, 0, 0, time.UTC)
	stopTime := time.Date(2026, 11, 26, 10, 30, 0, 0, time.UTC)
	connectorId := 1
	evseId := 3
	meterStartWh := int64(1000)
	meterStopWh := int64(2500)
	energy := int64(1500)
	stopReason := "Remote"
	err = engine.UpdateTransactionDetails(ctx, "cs001", "tx001", &store.TransactionDetails{
		ConnectorId:  &connectorId,
		EvseId:       &evseId,
		StartedAt:    &startTime,
		StoppedAt:    &stopTime,
		MeterStartWh: &meterStartWh,
		MeterStopWh:  &meterStopWh,
		EnergyWh:     &energy,
		StopReason:   &stopReason,
	})
	require.NoError(t, err)

	meterStop := 2500
	want := api.TransactionSummary{
		TransactionId: "tx001",
		IdTag:         "MYRFIDTAG",
		StartTime:     startTime,
		StopTime:      &stopTime,
		MeterStart:    1000,
		MeterStop:     &meterStop,
		Status:        api.TransactionSummaryStatusCompleted,
		ConnectorId:   &connectorId,
		EvseId:        &evseId,
		StopReason:    &stopReason,
		EnergyWh:      &energy,
	}

	gotList := new(api.TransactionList)
	getJson(t, r, "/cs/cs001/transactions", gotList)
	assert.Equal(t, []api.TransactionSummary{want}, gotList.Transactions)

	gotDetail := new(api.TransactionDetail)
	getJson(t, r, "/cs/cs001/transaction/tx001", gotDetail)
	assert.Equal(t, want.StartTime, gotDetail.StartTime)
	assert.Equal(t, want.StopTime, gotDetail.StopTime)
	assert.Equal(t, want.MeterStart, gotDetail.MeterStart)
	assert.Equal(t, want.MeterStop, gotDetail.MeterStop)
	assert.Equal(t, want.ConnectorId, gotDetail.ConnectorId)
	assert.Equal(t, want.EvseId, gotDetail.EvseId)
	assert.Equal(t, want.StopReason, gotDetail.StopReason)
	assert.Equal(t, want.EnergyWh, gotDetail.EnergyWh)
	assert.Len(t, gotDetail.MeterValues, 2)
}

// TestTransactionsReturnTheAnalysis checks that the list and the detail of the
// transactions carry the analysis of an ended transaction (its idle time, its charging
// time and its average power), and nothing of it for a transaction that has none.
func TestTransactionsReturnTheAnalysis(t *testing.T) {
	server, r, engine, _ := setupServer(t)
	defer server.Close()
	registerStation(t, engine, "cs001")
	ctx := context.Background()

	startTime := time.Date(2026, 11, 26, 10, 0, 0, 0, time.UTC)
	idleStartedAt := time.Date(2026, 11, 26, 11, 0, 0, 0, time.UTC)
	stopTime := time.Date(2026, 11, 26, 12, 30, 0, 0, time.UTC)
	for _, transactionId := range []string{"tx-analysed", "tx-not-analysed", "tx-without-readings"} {
		require.NoError(t, engine.CreateTransaction(ctx, "cs001", transactionId, "MYRFIDTAG", "ISO14443", nil, 0, false))
		require.NoError(t, engine.EndTransaction(ctx, "cs001", transactionId, "MYRFIDTAG", "ISO14443", nil, 1))
		require.NoError(t, engine.UpdateTransactionDetails(ctx, "cs001", transactionId, &store.TransactionDetails{
			StartedAt: &startTime, StoppedAt: &stopTime,
		}))
	}
	require.NoError(t, engine.CreateTransaction(ctx, "cs001", "tx-running", "MYRFIDTAG", "ISO14443", nil, 0, false))
	require.NoError(t, engine.SetTransactionAnalysis(ctx, "cs001", "tx-analysed", store.TransactionAnalysis{
		IdleStartedAt: &idleStartedAt, IdleS: 5400, ChargingS: 3600, AveragePowerW: ptr(11000.5), AnalysedAt: stopTime,
	}))
	// an analysis of a transaction without meter readings: times, but nothing to tell from
	require.NoError(t, engine.SetTransactionAnalysis(ctx, "cs001", "tx-without-readings", store.TransactionAnalysis{
		ChargingS: 9000, AnalysedAt: stopTime,
	}))

	gotDetail := new(api.TransactionDetail)
	getJson(t, r, "/cs/cs001/transaction/tx-analysed", gotDetail)
	assert.Equal(t, &idleStartedAt, gotDetail.IdleStartedAt)
	assert.Equal(t, ptr(int64(5400)), gotDetail.IdleS)
	assert.Equal(t, ptr(int64(3600)), gotDetail.ChargingS)
	assert.Equal(t, ptr(11000.5), gotDetail.AveragePowerW)

	gotDetail = new(api.TransactionDetail)
	getJson(t, r, "/cs/cs001/transaction/tx-without-readings", gotDetail)
	assert.Nil(t, gotDetail.IdleStartedAt)
	assert.Equal(t, ptr(int64(0)), gotDetail.IdleS, "analysed: no idle time")
	assert.Equal(t, ptr(int64(9000)), gotDetail.ChargingS)
	assert.Nil(t, gotDetail.AveragePowerW)

	for _, transactionId := range []string{"tx-not-analysed", "tx-running"} {
		fields := map[string]any{}
		getJson(t, r, "/cs/cs001/transaction/"+transactionId, &fields)
		require.Equal(t, transactionId, fields["transactionId"])
		for _, field := range []string{"idleStartedAt", "idleS", "chargingS", "averagePowerW"} {
			assert.NotContains(t, fields, field, transactionId)
		}
	}

	gotList := new(api.TransactionList)
	getJson(t, r, "/cs/cs001/transactions", gotList)
	require.Len(t, gotList.Transactions, 4)
	listed := map[string]api.TransactionSummary{}
	for _, summary := range gotList.Transactions {
		listed[summary.TransactionId] = summary
	}
	analysed := listed["tx-analysed"]
	assert.Equal(t, &idleStartedAt, analysed.IdleStartedAt)
	assert.Equal(t, ptr(int64(5400)), analysed.IdleS)
	assert.Equal(t, ptr(int64(3600)), analysed.ChargingS)
	assert.Equal(t, ptr(11000.5), analysed.AveragePowerW)
	withoutReadings := listed["tx-without-readings"]
	assert.Nil(t, withoutReadings.IdleStartedAt)
	assert.Equal(t, ptr(int64(0)), withoutReadings.IdleS)
	assert.Equal(t, ptr(int64(9000)), withoutReadings.ChargingS)
	assert.Nil(t, withoutReadings.AveragePowerW)
	for _, transactionId := range []string{"tx-not-analysed", "tx-running"} {
		summary := listed[transactionId]
		assert.Nil(t, summary.IdleStartedAt, transactionId)
		assert.Nil(t, summary.IdleS, transactionId)
		assert.Nil(t, summary.ChargingS, transactionId)
		assert.Nil(t, summary.AveragePowerW, transactionId)
	}
}

// TestTransactionsReturnTheCost checks that the list and the detail of the transactions
// carry the tariff version and the cost of a transaction, and nothing of them for a
// transaction that has none.
func TestTransactionsReturnTheCost(t *testing.T) {
	server, r, engine, _ := setupServer(t)
	defer server.Close()
	registerStation(t, engine, "cs001")
	ctx := context.Background()

	const tariffId = "0193b2c5-0000-7000-8000-000000000021"
	ratedAt := time.Date(2026, 11, 26, 12, 30, 0, 0, time.UTC)
	for _, transactionId := range []string{"tx-ended", "tx-running", "tx-fallback", "tx-unpriced", "tx-not-rated"} {
		require.NoError(t, engine.CreateTransaction(ctx, "cs001", transactionId, "MYRFIDTAG", "ISO14443", nil, 0, false))
	}
	require.NoError(t, engine.EndTransaction(ctx, "cs001", "tx-ended", "MYRFIDTAG", "ISO14443", nil, 1))
	// the final cost of an ended transaction and the cost so far of a running one, with
	// version 3 of a tariff
	require.NoError(t, engine.SetTransactionTariff(ctx, "cs001", "tx-ended", ptr(tariffId), ptr(3), "connector"))
	require.NoError(t, engine.SetTransactionCost(ctx, "cs001", "tx-ended", store.TransactionCost{
		Currency: "EUR", Total: money.Price{ExclVat: 5_8000, InclVat: 7_0200}, Final: true, RatedAt: ratedAt,
	}))
	require.NoError(t, engine.SetTransactionTariff(ctx, "cs001", "tx-running", ptr(tariffId), ptr(3), "connector"))
	require.NoError(t, engine.SetTransactionCost(ctx, "cs001", "tx-running", store.TransactionCost{
		Currency: "EUR", Total: money.Price{ExclVat: 3_8000, InclVat: 4_6050}, RatedAt: ratedAt,
	}))
	// a transaction without a tariff, with the price of the manager for such transactions
	require.NoError(t, engine.SetTransactionTariff(ctx, "cs001", "tx-fallback", nil, nil, "fallback"))
	require.NoError(t, engine.SetTransactionCost(ctx, "cs001", "tx-fallback", store.TransactionCost{Currency: "PLN", RatedAt: ratedAt}))
	// a transaction without a tariff and without a price, and one whose tariff was never
	// chosen
	require.NoError(t, engine.SetTransactionTariff(ctx, "cs001", "tx-unpriced", nil, nil, "none"))

	want := map[string]struct {
		tariffId *string
		version  *int
		cost     *api.TransactionCost
	}{
		"tx-ended":     {ptr(tariffId), ptr(3), &api.TransactionCost{Currency: "EUR", ExclVat: 5.8, InclVat: 7.02, Final: true}},
		"tx-running":   {ptr(tariffId), ptr(3), &api.TransactionCost{Currency: "EUR", ExclVat: 3.8, InclVat: 4.605}},
		"tx-fallback":  {nil, nil, &api.TransactionCost{Currency: "PLN"}},
		"tx-unpriced":  {},
		"tx-not-rated": {},
	}

	for transactionId, tc := range want {
		gotDetail := new(api.TransactionDetail)
		getJson(t, r, "/cs/cs001/transaction/"+transactionId, gotDetail)
		assert.Equal(t, tc.tariffId, gotDetail.TariffId, transactionId)
		assert.Equal(t, tc.version, gotDetail.TariffVersion, transactionId)
		assert.Equal(t, tc.cost, gotDetail.Cost, transactionId)
	}

	gotList := new(api.TransactionList)
	getJson(t, r, "/cs/cs001/transactions", gotList)
	require.Len(t, gotList.Transactions, len(want))
	for _, summary := range gotList.Transactions {
		tc := want[summary.TransactionId]
		assert.Equal(t, tc.tariffId, summary.TariffId, summary.TransactionId)
		assert.Equal(t, tc.version, summary.TariffVersion, summary.TransactionId)
		assert.Equal(t, tc.cost, summary.Cost, summary.TransactionId)
	}

	// the fields as they are sent: amounts as numbers, a cost of nothing in full, and no
	// field for what a transaction does not have
	fields := map[string]any{}
	getJson(t, r, "/cs/cs001/transaction/tx-ended", &fields)
	assert.Equal(t, map[string]any{"currency": "EUR", "exclVat": 5.8, "inclVat": 7.02, "final": true}, fields["cost"])
	assert.Equal(t, tariffId, fields["tariffId"])
	assert.Equal(t, float64(3), fields["tariffVersion"])
	fields = map[string]any{}
	getJson(t, r, "/cs/cs001/transaction/tx-fallback", &fields)
	assert.Equal(t, map[string]any{"currency": "PLN", "exclVat": 0.0, "inclVat": 0.0, "final": false}, fields["cost"])
	assert.NotContains(t, fields, "tariffId")
	assert.NotContains(t, fields, "tariffVersion")
	for _, transactionId := range []string{"tx-unpriced", "tx-not-rated"} {
		fields := map[string]any{}
		getJson(t, r, "/cs/cs001/transaction/"+transactionId, &fields)
		require.Equal(t, transactionId, fields["transactionId"])
		for _, field := range []string{"cost", "tariffId", "tariffVersion"} {
			assert.NotContains(t, fields, field, transactionId)
		}
	}
}

// TestTransactionsFallBackToSamples covers transactions that have no stored details
// (written before the details existed, or by a store that does not keep them): the
// times and the meter readings are derived from the samples.
func TestTransactionsFallBackToSamples(t *testing.T) {
	firstTime := time.Date(2026, 11, 26, 10, 0, 0, 0, time.UTC)
	lastTime := time.Date(2026, 11, 26, 10, 30, 0, 0, time.UTC)

	// the energy register is not in the first and not in the last meter value
	meterValues := []store.MeterValue{
		{
			Timestamp:     "2026-11-26T10:00:00Z",
			SampledValues: []store.SampledValue{transactionSample("Transaction.Begin", "MeterValue", 990)},
		},
		{
			Timestamp: "2026-11-26T10:10:00Z",
			SampledValues: []store.SampledValue{
				transactionSample("Sample.Periodic", "Power.Active.Import", 7400),
				transactionSample("Sample.Periodic", "Energy.Active.Import.Register", 1200),
				transactionSample("Sample.Periodic", "Energy.Active.Import.Register", 1201),
			},
		},
		{
			Timestamp: "2026-11-26T10:20:00Z",
			SampledValues: []store.SampledValue{
				transactionSample("Sample.Periodic", "Energy.Active.Import.Register", 2399),
				transactionSample("Sample.Periodic", "Energy.Active.Import.Register", 2400),
				transactionSample("Sample.Periodic", "Power.Active.Import", 7300),
			},
		},
		{
			Timestamp:     "2026-11-26T10:30:00Z",
			SampledValues: []store.SampledValue{transactionSample("Transaction.End", "Power.Active.Import", 0)},
		},
	}
	noRegister := []store.MeterValue{meterValues[0], meterValues[3]}

	tests := []struct {
		name           string
		meterValues    []store.MeterValue
		ended          bool
		wantStart      time.Time
		wantStop       *time.Time
		wantMeterStart int
		wantMeterStop  *int
	}{
		{
			name:           "active transaction has no stop time and no meter stop",
			meterValues:    meterValues,
			ended:          false,
			wantStart:      firstTime,
			wantMeterStart: 1200,
		},
		{
			name:           "completed transaction",
			meterValues:    meterValues,
			ended:          true,
			wantStart:      firstTime,
			wantStop:       &lastTime,
			wantMeterStart: 1200,
			wantMeterStop:  intRef(2400),
		},
		{
			name:           "completed transaction without energy register samples",
			meterValues:    noRegister,
			ended:          true,
			wantStart:      firstTime,
			wantStop:       &lastTime,
			wantMeterStart: 0,
		},
		{
			name:      "active transaction without meter values",
			ended:     false,
			wantStart: time.Time{},
		},
		{
			name:      "completed transaction without meter values",
			ended:     true,
			wantStart: time.Time{},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server, r, engine, _ := setupServer(t)
			defer server.Close()
			registerStation(t, engine, "cs001")
			ctx := context.Background()

			require.NoError(t, engine.CreateTransaction(ctx, "cs001", "tx001", "MYRFIDTAG", "ISO14443", tt.meterValues, 0, false))
			wantStatus := api.TransactionSummaryStatusActive
			if tt.ended {
				require.NoError(t, engine.EndTransaction(ctx, "cs001", "tx001", "MYRFIDTAG", "ISO14443", nil, 1))
				wantStatus = api.TransactionSummaryStatusCompleted
			}

			gotList := new(api.TransactionList)
			getJson(t, r, "/cs/cs001/transactions", gotList)
			want := api.TransactionSummary{
				TransactionId: "tx001",
				IdTag:         "MYRFIDTAG",
				StartTime:     tt.wantStart,
				StopTime:      tt.wantStop,
				MeterStart:    tt.wantMeterStart,
				MeterStop:     tt.wantMeterStop,
				Status:        wantStatus,
			}
			assert.Equal(t, []api.TransactionSummary{want}, gotList.Transactions)

			gotDetail := new(api.TransactionDetail)
			getJson(t, r, "/cs/cs001/transaction/tx001", gotDetail)
			assert.Equal(t, tt.wantStart, gotDetail.StartTime)
			assert.Equal(t, tt.wantStop, gotDetail.StopTime)
			assert.Equal(t, tt.wantMeterStart, gotDetail.MeterStart)
			assert.Equal(t, tt.wantMeterStop, gotDetail.MeterStop)
			assert.Equal(t, api.TransactionDetailStatus(wantStatus), gotDetail.Status)
			assert.Len(t, gotDetail.MeterValues, len(tt.meterValues))
			assert.Nil(t, gotDetail.ConnectorId)
			assert.Nil(t, gotDetail.EvseId)
			assert.Nil(t, gotDetail.StopReason)
			assert.Nil(t, gotDetail.EnergyWh)
		})
	}
}

// TestTransactionsReadTheEnergyRegisterInWh covers the meter start and the meter stop of
// a transaction without stored details when the charge station does not report its
// register in plain Wh at the outlet: they are in Wh, read with the rule of
// store.SampledValue.EnergyRegisterWh.
func TestTransactionsReadTheEnergyRegisterInWh(t *testing.T) {
	register := func(value float64, unit string, multiplier int) store.SampledValue {
		return store.SampledValue{
			Measurand:     ptr("Energy.Active.Import.Register"),
			UnitOfMeasure: &store.UnitOfMeasure{Unit: unit, Multipler: multiplier},
			Value:         value,
		}
	}
	ofPhase := func(sv store.SampledValue, phase string) store.SampledValue {
		sv.Phase = &phase
		return sv
	}
	at := func(sv store.SampledValue, location string) store.SampledValue {
		sv.Location = &location
		return sv
	}

	tests := []struct {
		name           string
		first, last    []store.SampledValue
		wantMeterStart int
		wantMeterStop  *int
	}{
		{
			name:           "kWh",
			first:          []store.SampledValue{register(12.5, "kWh", 0)},
			last:           []store.SampledValue{register(23.5, "kWh", 0)},
			wantMeterStart: 12_500,
			wantMeterStop:  intRef(23_500),
		},
		{
			name:           "a multiplier",
			first:          []store.SampledValue{register(12.5, "Wh", 3)},
			last:           []store.SampledValue{register(2350, "Wh", 1)},
			wantMeterStart: 12_500,
			wantMeterStop:  intRef(23_500),
		},
		{
			name:           "no measurand",
			first:          []store.SampledValue{{UnitOfMeasure: &store.UnitOfMeasure{Unit: "kWh"}, Value: 12.5}},
			last:           []store.SampledValue{{Value: 23_500}},
			wantMeterStart: 12_500,
			wantMeterStop:  intRef(23_500),
		},
		{
			// the readings of the phases and of the inlet are not the register of the outlet
			name: "the phases and the inlet next to the outlet",
			first: []store.SampledValue{
				ofPhase(register(4.1, "kWh", 0), "L1"), at(register(98_765.4, "kWh", 0), "Inlet"), at(register(12.5, "kWh", 0), "Outlet"),
			},
			last: []store.SampledValue{
				at(register(23.5, "kWh", 0), "Outlet"), at(register(98_776.4, "kWh", 0), "Inlet"), ofPhase(register(7.8, "kWh", 0), "L3"),
			},
			wantMeterStart: 12_500,
			wantMeterStop:  intRef(23_500),
		},
		{
			name:           "rounded to the nearest Wh",
			first:          []store.SampledValue{register(0.9995, "kWh", 0)},
			last:           []store.SampledValue{register(2.01, "kWh", 0)},
			wantMeterStart: 1000,
			wantMeterStop:  intRef(2010),
		},
		{
			name:  "only the phases and the inlet: no register of the connector",
			first: []store.SampledValue{ofPhase(register(4.1, "kWh", 0), "L1"), at(register(98_765.4, "kWh", 0), "Inlet")},
			last:  []store.SampledValue{ofPhase(register(7.8, "kWh", 0), "L1"), at(register(98_776.4, "kWh", 0), "Inlet")},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server, r, engine, _ := setupServer(t)
			defer server.Close()
			registerStation(t, engine, "cs001")
			ctx := context.Background()

			require.NoError(t, engine.CreateTransaction(ctx, "cs001", "tx001", "MYRFIDTAG", "ISO14443",
				[]store.MeterValue{{Timestamp: "2026-11-28T10:00:00Z", SampledValues: tt.first}}, 0, false))
			require.NoError(t, engine.EndTransaction(ctx, "cs001", "tx001", "MYRFIDTAG", "ISO14443",
				[]store.MeterValue{{Timestamp: "2026-11-28T11:00:00Z", SampledValues: tt.last}}, 1))

			gotList := new(api.TransactionList)
			getJson(t, r, "/cs/cs001/transactions", gotList)
			require.Len(t, gotList.Transactions, 1)
			assert.Equal(t, tt.wantMeterStart, gotList.Transactions[0].MeterStart)
			assert.Equal(t, tt.wantMeterStop, gotList.Transactions[0].MeterStop)

			gotDetail := new(api.TransactionDetail)
			getJson(t, r, "/cs/cs001/transaction/tx001", gotDetail)
			assert.Equal(t, tt.wantMeterStart, gotDetail.MeterStart)
			assert.Equal(t, tt.wantMeterStop, gotDetail.MeterStop)
		})
	}
}

func intRef(v int) *int {
	return &v
}

// listedReservationsStore lists its reservations whatever their status. The stores only
// list the reservations that are still active, and the API has no other way to read one.
type listedReservationsStore struct {
	store.Engine
	reservations []*store.Reservation
}

func (s listedReservationsStore) GetActiveReservations(context.Context, string) ([]*store.Reservation, error) {
	return s.reservations, nil
}

func TestListReservationsRendersEveryReservationStatus(t *testing.T) {
	statuses := []store.ReservationStatus{
		store.ReservationStatusAccepted,
		store.ReservationStatusFaulted,
		store.ReservationStatusOccupied,
		store.ReservationStatusRejected,
		store.ReservationStatusUnavailable,
		store.ReservationStatusCancelled,
		store.ReservationStatusExpired,
		store.ReservationStatusUsed,
	}

	now := time.Now().UTC()
	c := clockTest.NewFakePassiveClock(now)
	engine := listedReservationsStore{Engine: inmemory.NewStore(c)}
	for i, status := range statuses {
		engine.reservations = append(engine.reservations, &store.Reservation{
			ReservationId:   i + 1,
			ChargeStationId: "cs001",
			ConnectorId:     1,
			IdTag:           "USER001",
			ExpiryDate:      now.Add(time.Hour),
			Status:          status,
			CreatedAt:       now,
		})
	}

	r := newSingleTenantRouter(t, engine, c, ocpi.NewOCPI(engine, nil, "GB", "TWK", testOrgId))
	registerStation(t, engine, "cs001")

	response := new(api.ReservationList)
	getJson(t, r, "/cs/cs001/reservations", response)

	got := make([]store.ReservationStatus, 0, len(response.Reservations))
	for _, reservation := range response.Reservations {
		got = append(got, store.ReservationStatus(reservation.Status))
	}
	assert.Equal(t, statuses, got)
	assert.Equal(t, api.ReservationResponseStatusUsed, response.Reservations[len(statuses)-1].Status)

	// every status that is rendered is a value of the schema of the response
	swagger, err := api.GetSwagger()
	require.NoError(t, err)
	statusSchema := swagger.Components.Schemas["ReservationResponse"].Value.Properties["status"].Value
	for _, status := range statuses {
		assert.Containsf(t, statusSchema.Enum, string(status), "reservation status %s is not in the API schema", status)
	}
}

func TestChargeStationEventsReturnCategory(t *testing.T) {
	server, r, engine, c := setupServer(t)
	defer server.Close()
	ctx := context.Background()

	require.NoError(t, engine.SetChargeStationAuth(ctx, "cs001", &store.ChargeStationAuth{
		SecurityProfile: store.TLSWithBasicAuth,
	}))

	// a security event and a log status change, as the station reports them
	techInfo := "wrong password"
	_, err := ocpp16.SecurityEventNotificationHandler{Clock: c, EventStore: engine}.HandleCall(ctx, "cs001",
		&types.SecurityEventNotificationJson{
			Timestamp: "2026-11-27T08:15:30Z",
			Type:      "FailedToAuthenticateAtCentralSystem",
			TechInfo:  &techInfo,
		})
	require.NoError(t, err)
	requestId := 7
	_, err = ocpp16.LogStatusNotificationHandler{Clock: c, FirmwareStore: engine, EventStore: engine}.HandleCall(ctx, "cs001",
		&types.LogStatusNotificationJson{
			Status:    types.UploadLogStatusEnumTypeUploading,
			RequestId: &requestId,
		})
	require.NoError(t, err)
	// an event that is stored without a category
	require.NoError(t, engine.AddChargeStationEvent(ctx, "cs001", &store.ChargeStationEvent{
		Timestamp: c.Now(),
		EventType: "Threshold",
	}))

	got := new(api.EventsResponse)
	getJson(t, r, "/cs/cs001/events", got)
	assert.Equal(t, 3, got.Total)
	require.Len(t, got.Events, 3)
	events := map[string]api.ChargeStationEvent{}
	for _, event := range got.Events {
		events[event.EventType] = event
	}

	security := api.ChargeStationEventCategorySecurity
	logStatus := api.ChargeStationEventCategoryLogStatus
	device := api.ChargeStationEventCategoryDevice
	logStatusData := `{"status":"Uploading","requestId":7}`
	assert.Equal(t, map[string]api.ChargeStationEvent{
		"FailedToAuthenticateAtCentralSystem": {
			Timestamp: time.Date(2026, 11, 27, 8, 15, 30, 0, time.UTC),
			EventType: "FailedToAuthenticateAtCentralSystem",
			TechInfo:  &techInfo,
			Category:  &security,
		},
		"LogStatusNotification": {
			Timestamp: c.Now(),
			EventType: "LogStatusNotification",
			EventData: &logStatusData,
			Category:  &logStatus,
		},
		"Threshold": {
			Timestamp: c.Now(),
			EventType: "Threshold",
			Category:  &device,
		},
	}, events)

	// the log status change is also the current log status of the station
	gotLogStatus := new(api.LogStatus)
	getJson(t, r, "/cs/cs001/logs/status", gotLogStatus)
	lastUpdate := c.Now()
	assert.Equal(t, &api.LogStatus{
		Status:     api.LogStatusStatusUploading,
		RequestId:  &requestId,
		LastUpdate: &lastUpdate,
	}, gotLogStatus)
}

// uncategorisedEventStore lists events the way a backend that does not store the
// category of an event does.
type uncategorisedEventStore struct {
	store.Engine
}

func (s uncategorisedEventStore) ListChargeStationEvents(ctx context.Context, chargeStationId string, offset int, limit int) ([]*store.ChargeStationEvent, int, error) {
	events, total, err := s.Engine.ListChargeStationEvents(ctx, chargeStationId, offset, limit)
	uncategorised := make([]*store.ChargeStationEvent, 0, len(events))
	for _, event := range events {
		eventCopy := *event
		eventCopy.Category = ""
		uncategorised = append(uncategorised, &eventCopy)
	}
	return uncategorised, total, err
}

func TestChargeStationEventsLeaveOutUnknownCategory(t *testing.T) {
	c := clockTest.NewFakePassiveClock(time.Now().UTC())
	engine := uncategorisedEventStore{Engine: inmemory.NewStore(c)}
	r := newSingleTenantRouter(t, engine, c, ocpi.NewOCPI(engine, nil, "GB", "TWK", testOrgId))
	ctx := context.Background()

	require.NoError(t, engine.SetChargeStationAuth(ctx, "cs001", &store.ChargeStationAuth{
		SecurityProfile: store.TLSWithBasicAuth,
	}))
	require.NoError(t, engine.AddChargeStationEvent(ctx, "cs001", &store.ChargeStationEvent{
		Timestamp: c.Now(),
		EventType: "SecurityLogWasCleared",
		Category:  store.ChargeStationEventCategorySecurity,
	}))

	got := map[string]any{}
	getJson(t, r, "/cs/cs001/events", &got)
	events, ok := got["events"].([]any)
	require.True(t, ok, "events: %v", got["events"])
	require.Len(t, events, 1)
	event, ok := events[0].(map[string]any)
	require.True(t, ok)
	assert.Equal(t, "SecurityLogWasCleared", event["eventType"])
	assert.NotContains(t, event, "category")
}
