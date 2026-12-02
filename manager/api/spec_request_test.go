// SPDX-License-Identifier: Apache-2.0

package api_test

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"

	"github.com/getkin/kin-openapi/openapi3filter"
	"github.com/getkin/kin-openapi/routers"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/thoughtworks/maeve-csms/manager/api"
	"github.com/thoughtworks/maeve-csms/manager/tenancy"
)

// The requests of the tests are checked against the API specification here, whatever
// stands in front of the operations in the router of a test: a request that the
// specification does not allow is refused (400) before its operation runs wherever the
// requests are validated against the specification. So a test sends requests that the
// specification allows (inSpec), unless it is about a request that breaks a rule
// (refusedFields).

var loadSpec = sync.OnceValues(api.GetSwagger)

// specRoute returns the operation of the specification that the request is for, with its
// path parameters. The path of the request is the path of the specification: the tests
// mount the API at the root.
func specRoute(t *testing.T, req *http.Request) (*routers.Route, map[string]string) {
	t.Helper()
	swagger, err := loadSpec()
	require.NoError(t, err)

	segments := strings.Split(req.URL.EscapedPath(), "/")
	for _, path := range swagger.Paths.InMatchingOrder() {
		specSegments := strings.Split(path, "/")
		if len(specSegments) != len(segments) {
			continue
		}
		params := map[string]string{}
		matches := true
		for i, specSegment := range specSegments {
			if strings.HasPrefix(specSegment, "{") && strings.HasSuffix(specSegment, "}") {
				value, err := url.PathUnescape(segments[i])
				require.NoError(t, err)
				params[strings.Trim(specSegment, "{}")] = value
				continue
			}
			if specSegment != segments[i] {
				matches = false
				break
			}
		}
		if !matches {
			continue
		}
		item := swagger.Paths.Find(path)
		operation := item.GetOperation(req.Method)
		require.NotNil(t, operation, "the specification has no %s %s", req.Method, path)
		return &routers.Route{Spec: swagger, Path: path, PathItem: item, Method: req.Method, Operation: operation}, params
	}
	require.Fail(t, "the specification has no path for the request", "%s %s", req.Method, req.URL.Path)
	return nil, nil
}

// specProblem returns what the API specification has against the request: nil for a
// request that it allows. The body of the request can still be read afterwards.
func specProblem(t *testing.T, req *http.Request) error {
	t.Helper()
	route, params := specRoute(t, req)

	var body []byte
	if req.Body != nil {
		var err error
		body, err = io.ReadAll(req.Body)
		require.NoError(t, err)
		req.Body = io.NopCloser(bytes.NewReader(body))
	}
	checked := req.Clone(req.Context())
	checked.Body = io.NopCloser(bytes.NewReader(body))
	return openapi3filter.ValidateRequest(req.Context(), &openapi3filter.RequestValidationInput{
		Request:    checked,
		PathParams: params,
		Route:      route,
		// the caller of a request is verified before the request is validated
		Options: &openapi3filter.Options{AuthenticationFunc: openapi3filter.NoopAuthenticationFunc},
	})
}

// inSpec serves a request that the API specification allows: a request that it does not
// allow fails the test.
func inSpec(t *testing.T, handler http.Handler, req *http.Request) *httptest.ResponseRecorder {
	t.Helper()
	require.NoError(t, specProblem(t, req), "%s %s is not a request of the specification", req.Method, req.URL.RequestURI())
	return serve(handler, req)
}

// refusedFields serves a request that breaks a rule and returns the fields that the
// answer names, with their reasons.
//
// A request that the specification allows must be refused by its operation, with 422 and
// the fields: that is what the specification cannot say. A request that the specification
// does not allow is refused with 422 by the operation or with 400 before it, depending on
// whether the requests are validated against the specification in front of it: the test
// accepts both, and gets nil for the fields of a 400.
func refusedFields(t *testing.T, handler http.Handler, req *http.Request) map[string]string {
	t.Helper()
	problem := specProblem(t, req)
	rr := serve(handler, req)
	if problem != nil && rr.Code == http.StatusBadRequest {
		return nil
	}
	require.Equal(t, http.StatusUnprocessableEntity, rr.Code, rr.Body.String())
	answer := decode[api.ValidationErrors](t, rr)
	assert.Equal(t, api.Invalid, answer.Status)
	fields := map[string]string{}
	for _, e := range answer.Errors {
		fields[e.Field] = e.Reason
	}
	require.NotEmpty(t, fields)
	return fields
}

// by returns a copy of the request as a request of the caller; nil is a request without a
// caller. The copy has a body of its own, so that a test can send a request that it
// built once for several callers.
func by(req *http.Request, p *tenancy.Principal) *http.Request {
	var body []byte
	if req.Body != nil {
		body, _ = io.ReadAll(req.Body)
		req.Body = io.NopCloser(bytes.NewReader(body))
	}
	ctx := req.Context()
	if p != nil {
		ctx = tenancy.WithPrincipal(ctx, p)
	}
	sent := req.Clone(ctx)
	sent.Body = io.NopCloser(bytes.NewReader(body))
	return sent
}

// breaksSpec reports whether the API specification does not allow the request.
func breaksSpec(t *testing.T, req *http.Request) bool {
	t.Helper()
	return specProblem(t, req) != nil
}

// The helpers tell a request of the specification from one that breaks it.
func TestSpecProblem(t *testing.T) {
	valid := as(nil, http.MethodPost, "/cdrs/0193b2c6-0000-7000-8000-0000000000c1/corrections?dryRun=true", `{"mode":"credit_only","reason":"r"}`)
	assert.NoError(t, specProblem(t, valid))
	body, err := io.ReadAll(valid.Body)
	require.NoError(t, err)
	assert.Equal(t, `{"mode":"credit_only","reason":"r"}`, string(body), "the body can still be read")

	for name, req := range map[string]*http.Request{
		"a body that breaks the schema": as(nil, http.MethodPost, "/cdrs/0193b2c6-0000-7000-8000-0000000000c1/corrections", `{"mode":"refund","reason":"r"}`),
		"a query parameter of another type": as(nil, http.MethodPost, "/cdrs/0193b2c6-0000-7000-8000-0000000000c1/corrections?dryRun=perhaps",
			`{"mode":"credit_only","reason":"r"}`),
		"a limit that is out of range": as(nil, http.MethodGet, "/locations?limit=0", ""),
	} {
		assert.Error(t, specProblem(t, req), name)
	}
}
