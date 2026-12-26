// SPDX-License-Identifier: Apache-2.0

package api

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"

	"github.com/getkin/kin-openapi/openapi3"
	"github.com/getkin/kin-openapi/openapi3filter"
	"github.com/getkin/kin-openapi/routers"
	"github.com/go-chi/chi/v5"
	"github.com/go-chi/render"
	"golang.org/x/exp/slog"
)

// MaxRequestBodyBytes is the largest body of a request that the API reads. A request
// with a larger body is answered with 413.
const MaxRequestBodyBytes = 1 << 20

// Spec returns the OpenAPI document of the API, parsed once and shared by every caller:
// nobody may change it. A caller that has to change it parses its own copy (GetSwagger).
var Spec = sync.OnceValues(GetSwagger)

// pathParamPattern finds the path parameters of a path of the spec.
var pathParamPattern = regexp.MustCompile(`\{([^}]+)\}`)

// validatedOperation is an operation of the spec, as the validation needs it.
type validatedOperation struct {
	route      *routers.Route
	pathParams []string
}

// ValidationMiddleware checks a request against the API spec before its operation
// sees it: the path parameters, the query parameters, the headers and the body. A
// request that breaks the spec is answered with 400 and the reason, and changes
// nothing. A request that is accepted reaches the operation as it was sent: no default
// of the spec is filled in. basePath is where the API is mounted ("/api/v0", or ""
// when it is mounted at the root).
//
// It is meant for ChiServerOptions.Middlewares, like AuthzMiddleware: the operation is
// the one that the router chose for the request, so the mount prefix, the query string
// and the encoding of a path segment cannot make the two disagree, and the path
// parameters have the values that the operation gets. It belongs behind
// AuthzMiddleware, which means before it in ChiServerOptions.Middlewares (the last
// middleware of that list runs first): a caller that may not call the operation, or
// may not reach its charge station, is refused before the request is looked at, and so
// learns nothing from the reason of a 400.
//
// A request that was not routed to an operation of the spec is not let through
// unchecked: it is answered with 500.
func ValidationMiddleware(basePath string) MiddlewareFunc {
	swagger, err := Spec()
	if err != nil {
		panic(err)
	}
	operations := validatedOperations(swagger)

	options := &openapi3filter.Options{
		// callers are authenticated before this middleware, by the token verifier of
		// the server: the security requirements of the spec are not checked a second
		// time here
		AuthenticationFunc: openapi3filter.NoopAuthenticationFunc,
		// the operation gets the request that the caller sent
		SkipSettingDefaults: true,
	}
	options.WithCustomSchemaErrorFunc(schemaErrorMessage)

	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			key, ok := routeOperation(r, basePath)
			operation, known := operations[key]
			if !ok || !known {
				slog.Error("validating request: no operation of the api spec", "method", r.Method, "path", r.URL.Path, "operation", key)
				_ = render.Render(w, r, errInternal)
				return
			}

			pathParams := make(map[string]string, len(operation.pathParams))
			for _, name := range operation.pathParams {
				// the same value that the operation gets: the generated code unescapes
				// the path parameter in this way
				value, err := url.PathUnescape(chi.URLParam(r, name))
				if err != nil {
					_ = render.Render(w, r, ErrInvalidRequest(fmt.Errorf("parameter %q in path has an error: %w", name, err)))
					return
				}
				pathParams[name] = value
			}

			if !bufferBody(w, r) {
				return
			}

			err := openapi3filter.ValidateRequest(r.Context(), &openapi3filter.RequestValidationInput{
				Request:    r,
				PathParams: pathParams,
				Route:      operation.route,
				Options:    options,
			})
			if err != nil {
				_ = render.Render(w, r, ErrInvalidRequest(err))
				return
			}

			next.ServeHTTP(w, r)
		})
	}
}

// validatedOperations returns every operation of the spec, by "METHOD /spec/path" as
// routeOperation names it.
func validatedOperations(swagger *openapi3.T) map[string]validatedOperation {
	operations := make(map[string]validatedOperation)
	for path, item := range swagger.Paths.Map() {
		var pathParams []string
		for _, match := range pathParamPattern.FindAllStringSubmatch(path, -1) {
			pathParams = append(pathParams, match[1])
		}
		for method, operation := range item.Operations() {
			operations[method+" "+path] = validatedOperation{
				route: &routers.Route{
					Spec:      swagger,
					Path:      path,
					PathItem:  item,
					Method:    method,
					Operation: operation,
				},
				pathParams: pathParams,
			}
		}
	}
	return operations
}

// bufferBody reads the body of the request, so that it can be validated and then read
// again by the operation. It reports false when it answered the request: with 413 for
// a body of more than MaxRequestBodyBytes and with 400 for a body that cannot be read.
func bufferBody(w http.ResponseWriter, r *http.Request) bool {
	if r.Body == nil || r.Body == http.NoBody {
		return true
	}

	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, MaxRequestBodyBytes))
	_ = r.Body.Close()
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			_ = render.Render(w, r, ErrRequestTooLarge(MaxRequestBodyBytes))
			return false
		}
		// the reason is of no use to the caller
		_ = render.Render(w, r, ErrInvalidRequest(errors.New("request body could not be read")))
		return false
	}

	r.GetBody = func() (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(body)), nil
	}
	r.Body, _ = r.GetBody()
	return true
}

// schemaErrorMessage is the message of a value that does not match its schema: where
// the value is and what is wrong with it, as kin-openapi words it, without the schema
// and without the value.
func schemaErrorMessage(err *openapi3.SchemaError) string {
	var message strings.Builder
	if pointer := err.JSONPointer(); len(pointer) > 0 {
		message.WriteString(`Error at "/` + strings.Join(pointer, "/") + `": `)
	}
	switch {
	case err.Origin != nil:
		message.WriteString(err.Origin.Error())
	case err.Reason != "":
		message.WriteString(err.Reason)
	default:
		message.WriteString(`Doesn't match schema "` + err.SchemaField + `"`)
	}
	return message.String()
}
