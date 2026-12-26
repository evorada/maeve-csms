// SPDX-License-Identifier: Apache-2.0

package cpo

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/santhosh-tekuri/jsonschema"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thoughtworks/maeve-csms/manager/ocpi/internal/ocpitest"
	"github.com/thoughtworks/maeve-csms/manager/ocpi/v221"
	"github.com/thoughtworks/maeve-csms/manager/store"
)

const credentialsURL = "http://" + testHost + "/DEACM/cpo/2.2.1/credentials"

// withPeer gives the fixture a fake eMSP and room for the bodies of the credentials module.
func withPeer(t *testing.T, f *fixture) *ocpitest.FakeEMSP {
	t.Helper()
	f.server.deps.Config.MaxRequestBytes = 64 << 10
	emsp := ocpitest.NewFakeEMSP()
	t.Cleanup(emsp.Close)
	return emsp
}

func jsonBody(t *testing.T, v any) *bytes.Reader {
	t.Helper()
	payload, err := json.Marshal(v)
	require.NoError(t, err)
	return bytes.NewReader(payload)
}

// validate checks the JSON against a schema of ocpi/v221/testdata/schemas.
func validate(t *testing.T, schemaFile string, doc []byte) {
	t.Helper()
	assert.NoError(t, schemaError(t, schemaFile, doc), "%s", doc)
}

func schemaError(t *testing.T, schemaFile string, doc []byte) error {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "v221", "testdata", "schemas", schemaFile))
	require.NoError(t, err)
	compiler := jsonschema.NewCompiler()
	compiler.Draft = jsonschema.Draft7
	require.NoError(t, compiler.AddResource(schemaFile, bytes.NewReader(raw)))
	schema, err := compiler.Compile(schemaFile)
	require.NoError(t, err)
	value, err := jsonschema.DecodeJSON(bytes.NewReader(doc))
	require.NoError(t, err)
	return schema.ValidateInterface(value)
}

func TestSchemasRefuseWhatOCPIRefuses(t *testing.T) {
	role := `{"role": "CPO", "country_code": "DE", "party_id": "ACM", "business_details": {"name": "n"}}`
	for _, doc := range []string{
		`{"token": "", "url": "https://a.example.com/versions", "roles": [` + role + `]}`,
		`{"token": "` + strings.Repeat("t", 65) + `", "url": "https://a.example.com/versions", "roles": [` + role + `]}`,
		`{"token": "t", "url": "a.example.com/versions", "roles": [` + role + `]}`,
		`{"token": "t", "url": "https://a.example.com/versions", "roles": []}`,
		`{"token": "t", "url": "https://a.example.com/versions", "roles": [{"role": "CPO", "country_code": "DEU", "party_id": "ACM", "business_details": {"name": "n"}}]}`,
		`{"token": "t", "url": "https://a.example.com/versions", "roles": [{"role": "CPO", "country_code": "DE", "party_id": "ACM", "business_details": {"name": "n", "logo": {"url": "https://a.example.com/l.png", "category": "LOGO", "type": "png"}}}]}`,
	} {
		assert.Error(t, schemaError(t, "credentials.schema.json", []byte(doc)), doc)
	}
	assert.NoError(t, schemaError(t, "credentials.schema.json", []byte(`{"token": "t", "url": "https://a.example.com/versions", "roles": [`+role+`]}`)))
	assert.Error(t, schemaError(t, "version_detail.schema.json", []byte(`{"version": "2.2.1", "endpoints": [{"identifier": "credentials", "role": "BOTH", "url": "https://a.example.com/c"}]}`)))
	assert.Error(t, schemaError(t, "version_detail.schema.json", []byte(`{"version": "2.2.1", "endpoints": []}`)))
}

func TestGetCredentials(t *testing.T) {
	f := newFixture(t)
	rec := f.call(t, http.MethodGet, credentialsURL, tokenA, nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Empty(t, rec.Header().Get("OCPI-from-country-code"), "a configuration module has no routing headers")
	env := decodeEnvelope(t, rec)
	assert.Equal(t, v221.StatusSuccess, env.StatusCode)
	assert.JSONEq(t, `{
		"token": "connected-token-of-party-a",
		"url": "https://acme.ocpi.example.com/DEACM/cpo/versions",
		"roles": [{"role": "CPO", "country_code": "DE", "party_id": "ACM", "business_details": {
			"name": "Acme Charging", "website": "https://acme.example.com",
			"logo": {"url": "https://acme.example.com/logo.png", "category": "OPERATOR", "type": "png"}}}]
	}`, string(env.Data), "the token is the one presented")
	validate(t, "credentials.schema.json", env.Data)

	rec = f.call(t, http.MethodGet, "http://"+testHost+"/DEBCM/cpo/2.2.1/credentials", tokenB, nil)
	require.Equal(t, http.StatusOK, rec.Code)
	data := decodeEnvelope(t, rec).Data
	assert.Contains(t, string(data), `"business_details":{"name":"DEBCM"}`, "a party without a name has its code, and no logo")
	validate(t, "credentials.schema.json", data)

	rec = f.call(t, http.MethodGet, credentialsURL, "", nil)
	assert.Equal(t, http.StatusUnauthorized, rec.Code)
	assert.Equal(t, v221.StatusClientError, decodeEnvelope(t, rec).StatusCode)
}

func TestPostCredentials(t *testing.T) {
	t.Run("token A registers and gets token C", func(t *testing.T) {
		f := newFixture(t)
		f.closeConnections(t)
		emsp := withPeer(t, f)
		mine := emsp.IssueTokenA()
		rec := f.call(t, http.MethodPost, credentialsURL, tokenPending, jsonBody(t, emsp.Credentials(mine)))
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		assert.Empty(t, rec.Header().Get("OCPI-from-country-code"))
		env := decodeEnvelope(t, rec)
		require.Equal(t, v221.StatusSuccess, env.StatusCode)
		validate(t, "credentials.schema.json", env.Data)
		var ours v221.Credentials
		require.NoError(t, json.Unmarshal(env.Data, &ours))
		assert.NotEqual(t, tokenPending, ours.Token)

		assert.Equal(t, http.StatusUnauthorized, f.call(t, http.MethodGet, versionsURL, tokenPending, nil).Code)
		assert.Equal(t, http.StatusOK, f.call(t, http.MethodGet, versionsURL, ours.Token, nil).Code)

		rec = f.call(t, http.MethodPost, credentialsURL, ours.Token, jsonBody(t, emsp.Credentials(mine)))
		assert.Equal(t, http.StatusMethodNotAllowed, rec.Code, "a second POST")
		assert.Equal(t, v221.StatusClientError, decodeEnvelope(t, rec).StatusCode)
	})

	for _, c := range []struct {
		name   string
		setup  func(f *ocpitest.FakeEMSP)
		status int
		code   int
	}{
		{"versions that cannot be read", func(f *ocpitest.FakeEMSP) {
			f.Script(http.MethodGet, "/versions", ocpitest.Scripted{HTTPStatus: http.StatusNotFound, StatusCode: 2000})
		}, http.StatusOK, v221.StatusUnableToUseClient},
		{"no 2.2.1", func(f *ocpitest.FakeEMSP) {
			f.Versions = []v221.Version{{Version: "2.1.1", Url: f.Server.URL + "/ocpi/2.1.1"}}
		}, http.StatusOK, v221.StatusUnsupportedVersion},
		{"no credentials endpoint", func(f *ocpitest.FakeEMSP) {
			f.Endpoints = []v221.Endpoint{{Identifier: v221.ModuleTokens, Role: v221.InterfaceRoleSender, Url: f.ModuleURL(v221.ModuleTokens)}}
		}, http.StatusOK, v221.StatusNoMatchingEndpoints},
		{"no role", func(f *ocpitest.FakeEMSP) { f.Roles = []v221.CredentialsRole{} }, http.StatusOK, v221.StatusInvalidParameters},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newFixture(t)
			emsp := withPeer(t, f)
			c.setup(emsp)
			rec := f.call(t, http.MethodPost, credentialsURL, tokenPending, jsonBody(t, emsp.Credentials(emsp.IssueTokenA())))
			assert.Equal(t, c.status, rec.Code, rec.Body.String())
			env := decodeEnvelope(t, rec)
			assert.Equal(t, c.code, env.StatusCode)
			assert.NotEmpty(t, env.StatusMessage)
			assert.Equal(t, http.StatusOK, f.call(t, http.MethodGet, versionsURL, tokenPending, nil).Code, "token A still works")
		})
	}

	t.Run("a body that is not JSON is 2001", func(t *testing.T) {
		f := newFixture(t)
		withPeer(t, f)
		rec := f.call(t, http.MethodPost, credentialsURL, tokenPending, strings.NewReader("{"))
		assert.Equal(t, http.StatusBadRequest, rec.Code)
		assert.Equal(t, v221.StatusInvalidParameters, decodeEnvelope(t, rec).StatusCode)
	})
}

// emspCredentialDto mirrors the credentials DTO of a typical eMSP: every field is
// required, so each must decode to non-nil.
type emspCredentialDto struct {
	Token *string `json:"token"`
	Url   *string `json:"url"`
	Roles *[]struct {
		Role            *string `json:"role"`
		PartyId         *string `json:"party_id"`
		CountryCode     *string `json:"country_code"`
		BusinessDetails *struct {
			Name    *string `json:"name"`
			Website *string `json:"website"`
			Logo    *struct {
				Url      *string `json:"url"`
				Category *string `json:"category"`
				Type     *string `json:"type"`
			} `json:"logo"`
		} `json:"business_details"`
	} `json:"roles"`
}

// closeConnections closes the registered connections of party-a, whose eMSP then comes back.
func (f *fixture) closeConnections(t *testing.T) {
	t.Helper()
	party := "party-a"
	conns, err := f.store.ListOcpiConnections(context.Background(), store.OcpiConnectionFilter{OrgId: testOrg, PartyRef: &party,
		Statuses: []store.OcpiConnectionStatus{store.OcpiConnectionStatusConnected, store.OcpiConnectionStatusSuspended}})
	require.NoError(t, err)
	for _, conn := range conns {
		conn.Status = store.OcpiConnectionStatusClosed
		require.NoError(t, f.store.UpdateOcpiConnection(context.Background(), conn))
	}
}

func TestCredentialsOfATypicalEMSP(t *testing.T) {
	f := newFixture(t)
	f.closeConnections(t)
	emsp := withPeer(t, f)
	post, err := os.ReadFile(filepath.Join("testdata", "emsp", "credentials_post.json"))
	require.NoError(t, err)
	var body map[string]any
	require.NoError(t, json.Unmarshal(post, &body))
	body["url"] = emsp.VersionsURL() // the fixture's host is not reachable
	emsp.Accept(body["token"].(string))

	rec := f.call(t, http.MethodPost, credentialsURL, tokenPending, jsonBody(t, body))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	env := decodeEnvelope(t, rec)
	require.Equal(t, v221.StatusSuccess, env.StatusCode, env.StatusMessage)

	var got emspCredentialDto
	require.NoError(t, json.Unmarshal(env.Data, &got))
	require.NotNil(t, got.Token)
	require.NotNil(t, got.Url)
	require.NotNil(t, got.Roles)
	require.Len(t, *got.Roles, 1)
	role := (*got.Roles)[0]
	require.NotNil(t, role.Role)
	require.NotNil(t, role.PartyId)
	require.NotNil(t, role.CountryCode)
	require.NotNil(t, role.BusinessDetails)
	require.NotNil(t, role.BusinessDetails.Name)
	require.NotNil(t, role.BusinessDetails.Website)
	require.NotNil(t, role.BusinessDetails.Logo)
	require.NotNil(t, role.BusinessDetails.Logo.Url)
	require.NotNil(t, role.BusinessDetails.Logo.Category)
	require.NotNil(t, role.BusinessDetails.Logo.Type)

	want, err := os.ReadFile(filepath.Join("testdata", "emsp", "credentials_response.json"))
	require.NoError(t, err)
	assert.JSONEq(t, strings.Replace(string(want), "TOKEN_C", *got.Token, 1), string(env.Data))

	conn, err := f.store.GetOcpiConnection(context.Background(), "00000000-0000-4000-8000-000000000003")
	require.NoError(t, err)
	require.Len(t, conn.PeerRoles, 1)
	assert.Equal(t, "https://emsp.example.com/static/logo.png", *conn.PeerRoles[0].BusinessDetails.LogoUrl)

	// a PUT of the same body is taken as well
	rec = f.call(t, http.MethodPut, credentialsURL, *got.Token, jsonBody(t, body))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Equal(t, v221.StatusSuccess, decodeEnvelope(t, rec).StatusCode)
}

func TestCredentialsOfASuspendedConnection(t *testing.T) {
	f := withStubModule(newFixture(t))
	emsp := withPeer(t, f)
	ctx := context.Background()

	rec := f.call(t, http.MethodPut, credentialsURL, tokenSuspended, jsonBody(t, emsp.Credentials(emsp.IssueTokenA())))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var ours v221.Credentials
	require.NoError(t, json.Unmarshal(decodeEnvelope(t, rec).Data, &ours))
	conn, err := f.store.GetOcpiConnection(ctx, "00000000-0000-4000-8000-000000000005")
	require.NoError(t, err)
	assert.Equal(t, store.OcpiConnectionStatusSuspended, conn.Status, "a PUT does not resume it")
	assert.Equal(t, http.StatusUnauthorized, f.call(t, http.MethodGet, locationsURL, ours.Token, nil).Code, "a functional module stays 401")
	assert.Equal(t, http.StatusUnauthorized, f.call(t, http.MethodGet, credentialsURL, tokenSuspended, nil).Code, "the old token is gone")

	rec = f.call(t, http.MethodDelete, credentialsURL, ours.Token, nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Equal(t, v221.StatusSuccess, decodeEnvelope(t, rec).StatusCode)
	conn, err = f.store.GetOcpiConnection(ctx, conn.Id)
	require.NoError(t, err)
	assert.Equal(t, store.OcpiConnectionStatusClosed, conn.Status)
	assert.Equal(t, http.StatusUnauthorized, f.call(t, http.MethodGet, credentialsURL, ours.Token, nil).Code)
}

func TestDeleteCredentials(t *testing.T) {
	f := newFixture(t)
	rec := f.call(t, http.MethodDelete, credentialsURL, tokenA, nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	env := decodeEnvelope(t, rec)
	assert.Equal(t, v221.StatusSuccess, env.StatusCode)
	assert.Equal(t, "", string(env.Data), "no data")
	assert.Equal(t, http.StatusUnauthorized, f.call(t, http.MethodDelete, credentialsURL, tokenA, nil).Code)
}
