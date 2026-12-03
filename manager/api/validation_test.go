// SPDX-License-Identifier: Apache-2.0

package api_test

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/getkin/kin-openapi/openapi3"
	"github.com/go-chi/chi/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/thoughtworks/maeve-csms/manager/api"
	"github.com/thoughtworks/maeve-csms/manager/store/inmemory"
	"k8s.io/utils/clock"
	clockTest "k8s.io/utils/clock/testing"
)

// assertBreaksSpec checks that a request was refused because it breaks the API spec:
// with 400 and an error that has the part, which names what is wrong.
func assertBreaksSpec(t *testing.T, rr *httptest.ResponseRecorder, part string) {
	t.Helper()
	require.Equal(t, http.StatusBadRequest, rr.Code, rr.Body.String())
	var status api.Status
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &status), rr.Body.String())
	assert.Equal(t, "Bad Request", status.Status)
	require.NotNil(t, status.Error, rr.Body.String())
	assert.Contains(t, *status.Error, part)
}

func TestValidationMiddlewareWithInvalidRequest(t *testing.T) {
	engine := inmemory.NewStore(clock.RealClock{})

	now := time.Now()
	r := newSingleTenantRouter(t, engine, clockTest.NewFakePassiveClock(now), nil)
	server := httptest.NewServer(r)
	defer server.Close()

	req := httptest.NewRequest(http.MethodPost, "/cs/cs001", strings.NewReader(""))
	req.Header.Set("content-type", "application/json")
	rr := httptest.NewRecorder()
	r.ServeHTTP(rr, req)

	assert.Equal(t, http.StatusBadRequest, rr.Result().StatusCode)
	b, err := io.ReadAll(rr.Result().Body)
	require.NoError(t, err)
	assert.JSONEq(t, `{"status":"Bad Request","error":"request body has an error: value is required but missing"}`, string(b))
}

func TestValidationMiddlewareWithValidRequest(t *testing.T) {
	engine := inmemory.NewStore(clock.RealClock{})

	now := time.Now()
	r := newSingleTenantRouter(t, engine, clockTest.NewFakePassiveClock(now), nil)
	server := httptest.NewServer(r)
	defer server.Close()

	req := httptest.NewRequest(http.MethodPost, "/cs/cs001", strings.NewReader(`{"securityProfile":0}`))
	req.Header.Set("content-type", "application/json")
	rr := httptest.NewRecorder()
	r.ServeHTTP(rr, req)

	assert.Equal(t, http.StatusCreated, rr.Result().StatusCode)
	b, err := io.ReadAll(rr.Result().Body)
	require.NoError(t, err)
	assert.Equal(t, "", string(b))
}

// The validation never lets a request through unchecked: one that was not routed to an
// operation of the spec, here because the middleware is on the router and not on the
// operations, is answered with 500.
func TestValidationMiddlewareRefusesARequestWithoutAnOperation(t *testing.T) {
	called := false
	r := chi.NewRouter()
	r.Use(api.ValidationMiddleware(""))
	r.Get("/health", func(w http.ResponseWriter, r *http.Request) {
		called = true
		_, _ = w.Write([]byte(`{"status":"OK"}`))
	})

	rr := serve(r, httptest.NewRequest(http.MethodGet, "/health", nil))

	assert.Equal(t, http.StatusInternalServerError, rr.Code)
	assert.JSONEq(t, `{"status":"Internal Server Error"}`, rr.Body.String())
	assert.False(t, called)
}

func TestValidationMiddlewareWithUnknownMethod(t *testing.T) {
	engine := inmemory.NewStore(clock.RealClock{})

	now := time.Now()
	r := newSingleTenantRouter(t, engine, clockTest.NewFakePassiveClock(now), nil)
	server := httptest.NewServer(r)
	defer server.Close()

	req := httptest.NewRequest(http.MethodDelete, "/cs/cs001", strings.NewReader(""))
	req.Header.Set("content-type", "application/json")
	rr := httptest.NewRecorder()
	r.ServeHTTP(rr, req)

	assert.Equal(t, http.StatusMethodNotAllowed, rr.Result().StatusCode)
}

// validatedOperations mounts the operations of server where the manager mounts the
// API, behind the validation and nothing else.
func validatedOperations(server api.ServerInterface) http.Handler {
	r := chi.NewRouter()
	r.Mount(api.BasePath, api.HandlerWithOptions(server, api.ChiServerOptions{
		Middlewares: []api.MiddlewareFunc{api.ValidationMiddleware(api.BasePath)},
	}))
	return r
}

// sampleOf returns a value that a parameter with the schema accepts.
func sampleOf(schema *openapi3.Schema) string {
	switch {
	case len(schema.Enum) > 0:
		return schema.Enum[0].(string)
	case schema.Format == "uuid":
		return "0193b2c4-0000-7000-8000-000000000001"
	case schema.Format == "date-time":
		return "2025-01-01T00:00:00Z"
	case schema.Format == "date":
		return "2025-01-01"
	case schema.Type.Is("integer"):
		return "1"
	case schema.Type.Is("boolean"):
		return "true"
	default:
		return "a1"
	}
}

// The validation finds the operation of every request to the API: for every operation
// of the spec, a request to its path below the mount prefix of the manager, with a
// query string, is checked against that operation. A request without a body is refused
// when the operation needs one and reaches the operation otherwise (501 from the
// server of the test); a request whose operation is not found would be answered with
// 500, and went through unchecked before.
func TestValidationFindsTheOperationOfEveryRequest(t *testing.T) {
	swagger, err := api.GetSwagger()
	require.NoError(t, err)
	permissions, err := api.BuildPermissionIndex(swagger)
	require.NoError(t, err)
	handler := validatedOperations(api.Unimplemented{})
	pathParam := regexp.MustCompile(`\{([^}]+)\}`)

	// the charge station ids of the requests: plain, and with an encoded dot and slash,
	// which the router and the operation read as "aaaa.CP/001"
	for _, csId := range []string{"cs001", "aaaa%2ECP%2F001"} {
		walked := 0
		for path, item := range swagger.Paths.Map() {
			for method, operation := range item.Operations() {
				name := method + " " + path
				parameters := append(openapi3.Parameters{}, item.Parameters...)
				parameters = append(parameters, operation.Parameters...)

				target := api.BasePath + pathParam.ReplaceAllStringFunc(path, func(segment string) string {
					paramName := segment[1 : len(segment)-1]
					if paramName == "csId" {
						return csId
					}
					parameter := parameters.GetByInAndName(openapi3.ParameterInPath, paramName)
					require.NotNil(t, parameter, "%s: no path parameter %s", name, paramName)
					return sampleOf(parameter.Schema.Value)
				})
				// a query string on every request, with the parameters that the
				// operation requires
				target += "?x=1"
				for _, parameter := range parameters {
					if parameter.Value.In == openapi3.ParameterInQuery && parameter.Value.Required {
						target += "&" + parameter.Value.Name + "=" + sampleOf(parameter.Value.Schema.Value)
					}
				}

				rr := serve(handler, httptest.NewRequest(method, target, nil))

				if operation.RequestBody != nil && operation.RequestBody.Value.Required {
					require.Equal(t, http.StatusBadRequest, rr.Code, "%s %s: %s", method, target, rr.Body.String())
					assert.JSONEq(t, `{"status":"Bad Request","error":"request body has an error: value is required but missing"}`, rr.Body.String(), name)
				} else {
					require.Equal(t, http.StatusNotImplemented, rr.Code, "%s %s: %s", method, target, rr.Body.String())
				}
				walked++
			}
		}
		assert.Equal(t, len(permissions), walked)
		assert.Greater(t, walked, 80)
	}
}

// bodySpy is an API server that records what its operations get.
type bodySpy struct {
	api.Unimplemented
	calls  int
	csId   string
	body   string
	query  string
	params api.ListTransactionsParams
}

func (s *bodySpy) ChangeAvailability(w http.ResponseWriter, r *http.Request, csId string) {
	s.record(w, r, csId)
}

func (s *bodySpy) UploadCertificate(w http.ResponseWriter, r *http.Request) {
	s.record(w, r, "")
}

func (s *bodySpy) ListTransactions(w http.ResponseWriter, r *http.Request, csId string, params api.ListTransactionsParams) {
	s.params = params
	s.record(w, r, csId)
}

func (s *bodySpy) record(w http.ResponseWriter, r *http.Request, csId string) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	s.calls++
	s.csId, s.body, s.query = csId, string(body), r.URL.RawQuery
	w.WriteHeader(http.StatusNoContent)
}

// The operation gets the request as it was sent: the body that the validation read,
// byte for byte, and no default of the spec in the body or in the query.
func TestValidationPassesTheRequestOnAsItWasSent(t *testing.T) {
	spy := &bodySpy{}
	handler := validatedOperations(spy)
	post := func(target string, body io.Reader) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, api.BasePath+target, body)
		req.Header.Set("Content-Type", "application/json")
		return serve(handler, req)
	}

	// connectorId has the default 0 in the spec
	const body = `{ "type" : "Operative",
		"unknown": [1.0, 2e0] }`
	rr := post("/cs/aaaa%2ECP%2F001/availability?x=1", strings.NewReader(body))
	require.Equal(t, http.StatusNoContent, rr.Code, rr.Body.String())
	assert.Equal(t, body, spy.body)
	assert.Equal(t, "aaaa.CP/001", spy.csId)
	assert.Equal(t, "x=1", spy.query)

	// a path parameter is checked as the operation gets it: this charge station id has
	// the 80 characters that the spec allows, and 82 before it is unescaped
	longest := strings.Repeat("c", 79) + "%2F"
	rr = post("/cs/"+longest+"/availability", strings.NewReader(body))
	require.Equal(t, http.StatusNoContent, rr.Code, rr.Body.String())
	assert.Equal(t, strings.Repeat("c", 79)+"/", spy.csId)
	rr = post("/cs/c"+longest+"/availability", strings.NewReader(body))
	assertBreaksSpec(t, rr, `parameter "csId" in path has an error: maximum string length is 80`)

	// the same body without a Content-Length
	req := httptest.NewRequest(http.MethodPost, api.BasePath+"/cs/cs001/availability", io.NopCloser(strings.NewReader(body)))
	req.Header.Set("Content-Type", "application/json")
	require.EqualValues(t, -1, req.ContentLength)
	rr = serve(handler, req)
	require.Equal(t, http.StatusNoContent, rr.Code, rr.Body.String())
	assert.Equal(t, body, spy.body)
	assert.Equal(t, "cs001", spy.csId)

	// status, limit and offset have defaults in the spec
	rr = serve(handler, httptest.NewRequest(http.MethodGet, api.BasePath+"/cs/cs001/transactions?offset=3", nil))
	require.Equal(t, http.StatusNoContent, rr.Code, rr.Body.String())
	assert.Equal(t, "offset=3", spy.query)
	assert.Equal(t, api.ListTransactionsParams{Offset: ptr(3)}, spy.params)
	assert.Empty(t, spy.body)
	assert.Equal(t, 4, spy.calls)
}

// The reason of a 400 is where the request breaks the spec and how, in the words of
// kin-openapi: not the schema of the operation and not the value that was sent.
func TestValidationErrorNamesWhatIsWrongAndNothingElse(t *testing.T) {
	spy := &bodySpy{}
	handler := validatedOperations(spy)

	for name, tc := range map[string]struct{ method, target, contentType, body, want string }{
		"a value that is not in the enum": {http.MethodPost, "/cs/cs001/availability", "application/json", `{"type":"Broken","secret":"s3cr3t"}`,
			`request body has an error: doesn't match schema #/components/schemas/ChangeAvailabilityRequest: Error at "/type": value is not one of the allowed values ["Operative","Inoperative"]`},
		"a property that is missing": {http.MethodPost, "/cs/cs001/availability", "application/json", `{"secret":"s3cr3t"}`,
			`request body has an error: doesn't match schema #/components/schemas/ChangeAvailabilityRequest: Error at "/type": property "type" is missing`},
		"a property of the wrong type": {http.MethodPost, "/cs/cs001/availability", "application/json", `{"type":"Operative","connectorId":"one"}`,
			`request body has an error: doesn't match schema #/components/schemas/ChangeAvailabilityRequest: Error at "/connectorId": value must be an integer`},
		"a body that is not JSON": {http.MethodPost, "/cs/cs001/availability", "application/json", `{"type":`,
			`request body has an error: failed to decode request body: unexpected EOF`},
		"another content type": {http.MethodPost, "/cs/cs001/availability", "text/plain", `type=Operative`,
			`request body has an error: header Content-Type has unexpected value "text/plain"`},
		"no content type": {http.MethodPost, "/cs/cs001/availability", "", `{"type":"Operative"}`,
			`request body has an error: header Content-Type has unexpected value ""`},
		"a query parameter below its minimum": {http.MethodGet, "/cs/cs001/transactions?limit=0", "", ``,
			`parameter "limit" in query has an error: number must be at least 1`},
	} {
		t.Run(name, func(t *testing.T) {
			req := httptest.NewRequest(tc.method, api.BasePath+tc.target, strings.NewReader(tc.body))
			if tc.contentType != "" {
				req.Header.Set("Content-Type", tc.contentType)
			}
			rr := serve(handler, req)

			require.Equal(t, http.StatusBadRequest, rr.Code, rr.Body.String())
			var status api.Status
			require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &status), rr.Body.String())
			require.NotNil(t, status.Error)
			assert.Equal(t, tc.want, *status.Error)
			assert.Equal(t, "Bad Request", status.Status)
			assert.NotContains(t, rr.Body.String(), "s3cr3t")
		})
	}
	assert.Zero(t, spy.calls)

	// the schema of a nested value is not in the answer either
	req := httptest.NewRequest(http.MethodPost, api.BasePath+"/cs/cs001/local-list",
		strings.NewReader(`{"listVersion":1,"updateType":"Full","localAuthorizationList":[{"idTag":"A","idTagInfo":{"status":"Lost"}}]}`))
	req.Header.Set("Content-Type", "application/json")
	rr := serve(handler, req)
	assertBreaksSpec(t, rr, `Error at "/localAuthorizationList/0/idTagInfo/status": value is not one of the allowed values`)
	assert.NotContains(t, rr.Body.String(), "Schema:")
	assert.NotContains(t, rr.Body.String(), "Value:")
	assert.NotContains(t, rr.Body.String(), `\n`)
}

// failingBody is a request body whose reading fails.
type failingBody struct{}

func (failingBody) Read([]byte) (int, error) { return 0, errors.New("connection reset by peer") }
func (failingBody) Close() error             { return nil }

func TestValidationAnswersABodyThatIsTooLargeOrCannotBeRead(t *testing.T) {
	spy := &bodySpy{}
	handler := validatedOperations(spy)
	upload := func(body io.Reader) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, api.BasePath+"/certificate", body)
		req.Header.Set("Content-Type", "application/json")
		return serve(handler, req)
	}
	// a body of n bytes that the spec accepts
	certificate := func(n int) string {
		const open, end = `{"certificate":"`, `"}`
		return open + strings.Repeat("x", n-len(open)-len(end)) + end
	}

	t.Run("the largest body", func(t *testing.T) {
		body := certificate(api.MaxRequestBodyBytes)
		rr := upload(strings.NewReader(body))
		require.Equal(t, http.StatusNoContent, rr.Code, rr.Body.String())
		assert.Equal(t, body, spy.body)
	})

	t.Run("one byte more", func(t *testing.T) {
		rr := upload(strings.NewReader(certificate(api.MaxRequestBodyBytes + 1)))
		require.Equal(t, http.StatusRequestEntityTooLarge, rr.Code, rr.Body.String())
		assert.JSONEq(t, `{"status":"Request Entity Too Large","error":"request body is larger than 1048576 bytes"}`, rr.Body.String())
	})

	t.Run("more, without a Content-Length", func(t *testing.T) {
		rr := upload(io.NopCloser(strings.NewReader(certificate(2 * api.MaxRequestBodyBytes))))
		require.Equal(t, http.StatusRequestEntityTooLarge, rr.Code, rr.Body.String())
	})

	t.Run("a body that cannot be read", func(t *testing.T) {
		rr := upload(failingBody{})
		require.Equal(t, http.StatusBadRequest, rr.Code, rr.Body.String())
		// the reason of the failure is not for the caller
		assert.JSONEq(t, `{"status":"Bad Request","error":"request body could not be read"}`, rr.Body.String())
	})

	assert.Equal(t, 1, spy.calls, "only the largest body reached the operation")
}

// What the tools and the documents of the repository send to the API matches the spec:
// the Makefile of the end-to-end tests, the driver of the end-to-end tests, and the
// examples of the README files.
func TestRequestsOfTheRepositoryMatchTheSpec(t *testing.T) {
	handler := validatedOperations(api.Unimplemented{})

	for name, tc := range map[string]struct{ method, target, body string }{
		"e2e_tests/Makefile setup-rfid": {http.MethodPost, "/token",
			`{"countryCode": "GB","partyId": "TWK","type": "RFID","uid": "DEADBEEF","contractId": "GBTWK012345678V","issuer": "Thoughtworks","valid": true,"cacheMode": "ALWAYS"}`},
		"e2e_tests/Makefile setup-contract": {http.MethodPost, "/token",
			`{"countryCode": "GB","partyId": "TWK","type": "RFID","uid": "EMP77TWTW99999","contractId": "GBTWK012345678V","issuer": "Thoughtworks","valid": true,"cacheMode": "ALWAYS"}`},
		"e2e_tests/Makefile register-cs, README.md": {http.MethodPost, "/cs/cs001",
			`{"securityProfile":2}`},
		"README.md token": {http.MethodPost, "/token", `{
  "countryCode": "GB",
  "partyId": "TWK",
  "type": "RFID",
  "uid": "DEADBEEF",
  "contractId": "GBTWK012345678V",
  "issuer": "Thoughtworks",
  "valid": true,
  "cacheMode": "ALWAYS"
}`},
		"loadtests/README.md charge station": {http.MethodPost, "/cs/cs1",
			`{"securityProfile":0,"base64SHA256Password":"BASE64_SHA256_PASSWORD"}`},
		"loadtests/README.md token": {http.MethodPost, "/token",
			`{"countryCode": "GB","partyId": "TWK","type": "RFID","uid": "UID","contractId": "GBTWK012345678V","issuer": "Thoughtworks","valid": true,"cacheMode": "ALWAYS"}`},
		"e2e test driver remote start": {http.MethodPost, "/cs/cs001/start-transaction",
			`{"connectorId":1,"idTag":"DEADBEEF"}`},
		"e2e test driver remote stop": {http.MethodPost, "/cs/cs001/stop-transaction",
			`{"transactionId":"0193b2c4-0000-7000-8000-000000000001"}`},
		"e2e test driver command": {http.MethodGet, "/commands/0193b2c4-0000-7000-8000-000000000001", ``},
	} {
		t.Run(name, func(t *testing.T) {
			var req *http.Request
			if tc.body == "" {
				req = httptest.NewRequest(tc.method, api.BasePath+tc.target, nil)
			} else {
				// curl -d and http.Post of the driver send a Content-Length
				req = httptest.NewRequest(tc.method, api.BasePath+tc.target, strings.NewReader(tc.body))
				req.Header.Set("Content-Type", "application/json")
			}
			rr := serve(handler, req)
			// the request reached the operation
			assert.Equal(t, http.StatusNotImplemented, rr.Code, rr.Body.String())
		})
	}
}
