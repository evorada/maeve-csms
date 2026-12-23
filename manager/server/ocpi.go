// SPDX-License-Identifier: Apache-2.0

package server

import (
	"net/http"
	"os"
	"regexp"

	oapimiddleware "github.com/deepmap/oapi-codegen/pkg/chi-middleware"
	"github.com/getkin/kin-openapi/openapi3filter"
	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
	"github.com/rs/cors"
	"github.com/thoughtworks/maeve-csms/manager/handlers/ocpp16"
	"github.com/thoughtworks/maeve-csms/manager/ocpi"
	"github.com/thoughtworks/maeve-csms/manager/ocpi/cpo"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/transport"
	"github.com/unrolled/secure"
	"k8s.io/utils/clock"
)

// NewOcpiCpoHandler creates the handler of the OCPI listener in multi_party mode: the
// server of the CPO parties of the tenants, behind the security headers and the request
// logger. It has no CORS and no OpenAPI validation: peers are servers, not browsers, and
// the server checks what it is sent.
func NewOcpiCpoHandler(srv *cpo.Server) http.Handler {
	r := chi.NewRouter()
	r.Use(middleware.Recoverer, securityHeaders(), middleware.RequestLogger(ocpiLogFormatter{}))
	r.Mount("/", srv.Handler())
	return r
}

// ocpiLogFormatter is logFormatter without the uid of the token of a driver, which ends
// the paths of the tokens module.
type ocpiLogFormatter struct{}

var tokenUidPath = regexp.MustCompile(`(/tokens/[^/]*/[^/]*/).+`)

func (ocpiLogFormatter) NewLogEntry(r *http.Request) middleware.LogEntry {
	return &logEntry{method: r.Method, path: tokenUidPath.ReplaceAllString(r.URL.Path, "$1..."), remoteAddr: r.RemoteAddr}
}

// NewOcpiHandler creates the handler of the OCPI listener. The options set up the OCPI
// server (ocpi.WithCommands has the commands to the charge stations queued).
func NewOcpiHandler(engine store.Engine, clock clock.PassiveClock, ocpiApi ocpi.Api, emitter transport.Emitter, opts ...ocpi.ServerOption) http.Handler {
	v16CallMaker := ocpp16.NewCallMaker(emitter)
	ocpiServer, err := ocpi.NewServer(ocpiApi, clock, v16CallMaker, opts...)
	if err != nil {
		panic(err)
	}

	var isDevelopment bool
	if os.Getenv("ENVIRONMENT") == "dev" {
		isDevelopment = true
	}
	secureMiddleware := secure.New(secure.Options{
		IsDevelopment:         isDevelopment,
		BrowserXssFilter:      true,
		ContentTypeNosniff:    true,
		FrameDeny:             true,
		ContentSecurityPolicy: "frame-ancestors: 'none'",
	})

	r := chi.NewRouter()

	logger := middleware.RequestLogger(logFormatter{})

	swagger, err := ocpi.GetSwagger()
	if err != nil {
		panic(err)
	}
	swagger.Servers = nil
	r.Use(middleware.Recoverer, secureMiddleware.Handler, cors.Default().Handler, logger)
	r.Get("/openapi.json", getOcpiSwaggerJson)
	r.With(oapimiddleware.OapiRequestValidatorWithOptions(swagger, &oapimiddleware.Options{
		Options: openapi3filter.Options{
			AuthenticationFunc: ocpi.NewTokenAuthenticationFunc(engine),
		},
	})).Mount("/", ocpi.Handler(ocpiServer))

	return r
}

func getOcpiSwaggerJson(w http.ResponseWriter, r *http.Request) {
	swagger, err := ocpi.GetSwagger()
	if err != nil {
		http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
		return
	}
	json, err := swagger.MarshalJSON()
	if err != nil {
		http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
		return
	}
	_, _ = w.Write(json)
}
