// SPDX-License-Identifier: Apache-2.0

package server

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"net/http"
	"text/template"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"github.com/thoughtworks/maeve-csms/manager/adminui"
	"github.com/thoughtworks/maeve-csms/manager/api"
	"github.com/thoughtworks/maeve-csms/manager/commands"
	"github.com/thoughtworks/maeve-csms/manager/config"
	"github.com/thoughtworks/maeve-csms/manager/controlplane"
	"github.com/thoughtworks/maeve-csms/manager/entitlements"
	"github.com/thoughtworks/maeve-csms/manager/events"
	"github.com/thoughtworks/maeve-csms/manager/internalapi"
	"github.com/thoughtworks/maeve-csms/manager/services"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/tariffdisplay"
	"github.com/thoughtworks/maeve-csms/manager/templates"
	"github.com/thoughtworks/maeve-csms/manager/tenancy"
	"github.com/thoughtworks/maeve-csms/manager/tenantdata"
	"github.com/thoughtworks/maeve-csms/manager/usage"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
	"golang.org/x/exp/slog"
)

// InternalDeps is what the handler of the internal listener needs.
type InternalDeps struct {
	Resolver *tenancy.Resolver
	Engine   store.Engine
	// Verifier authenticates the callers of the control plane. It is required.
	Verifier tenancy.Verifier
	// Scoper says which orgs a caller of the control plane may read the domain events
	// of. It is required, and should be the scoper of the API.
	Scoper *tenancy.Scoper
	// Settings says which legacy pages are served, and has the addresses and the
	// organization name that the admin pages use.
	Settings config.ApiSettings
	// CSCertProvider issues the client certificates of the admin pages.
	CSCertProvider services.ChargeStationCertificateProvider
	// DefaultOrgId is the org of what is created through the admin pages.
	DefaultOrgId string
	// Events stores the domain events of the changes made through the control plane.
	// Without it the control plane cannot transfer charge stations (500).
	Events events.Emitter
	// Entitlements checks the limits of a tenant that gets a charge station through the
	// control plane. Nothing is limited without it.
	Entitlements *entitlements.Enforcer
	// Commands cancels the queued commands of a charge station that is transferred to
	// another org. Without it (a storage engine that keeps no commands) none are.
	Commands *commands.Service
	// Usage answers the usage facts of the tenants through the control plane. Without it
	// (a storage engine that keeps no presence ledger) a request for them is answered
	// with 501.
	Usage *usage.Service
	// TenantCAs creates the CA of a tenant in the background when the config that the
	// platform sends for it asks for certificates by default. Without it none is
	// created for that.
	TenantCAs controlplane.TenantCARequester
	// TenantData asks for the exports and the legal archives of the data of the tenants
	// through the control plane. Without it (a storage engine that keeps no jobs) a
	// request for one is answered with 501.
	TenantData *tenantdata.Service
	// TariffSync configures the OCPP 2.0.1 charge stations of a tenant whose default
	// tariff the platform changed. Without it none is configured.
	TariffSync *tariffdisplay.Service
}

// NewInternalHandler creates the handler of the internal listener. It serves the
// control plane of the platform at /_control/v1, the lookups of the gateway at
// /_internal/v1, the health check at /health, the metrics at /metrics and the OpenAPI
// document of the API at /api/openapi.json. The legacy pages /transactions and /adminui
// are only served when d.Settings enables them.
//
// The control plane is authenticated: every request to it must be accepted by
// d.Verifier and must come from a service of the platform that may manage tenants. With
// d.Settings.InternalTLS the internal API answers only a client certificate of the
// gateway (RequireClientIdentity); the listener must then be served with the TLS config
// of NewInternalTLSConfig. Everything else on the listener is open, so the listener must
// only be reachable from inside the deployment.
func NewInternalHandler(d InternalDeps) http.Handler {
	if d.Verifier == nil {
		panic("server: the internal handler needs a verifier")
	}
	if d.Scoper == nil {
		panic("server: the internal handler needs a scoper")
	}

	r := chi.NewRouter()

	logger := middleware.RequestLogger(logFormatter{})

	r.Use(middleware.Recoverer)
	internalApi := internalapi.NewHandler(d.Resolver, d.Engine)
	if tlsSettings := d.Settings.InternalTLS; tlsSettings != nil {
		// every path below /_internal/v1, also one that is not served, needs the client
		// certificate of the gateway
		r.With(logger, RequireClientIdentity(tlsSettings.GatewayClientNames)).Mount("/_internal/v1", internalApi)
	} else {
		r.With(logger).Mount("/_internal/v1", internalApi)
	}

	controlPlane := &controlplane.Server{
		Tenants:      d.Engine,
		Resolver:     d.Resolver,
		Outbox:       d.Engine,
		Scoper:       d.Scoper,
		Stations:     d.Engine,
		Events:       d.Events,
		Entitlements: d.Entitlements,
		Commands:     d.Commands,
		Inventory:    d.Engine,
		Usage:        d.Usage,
		TenantCAs:    d.TenantCAs,
		TenantData:   d.TenantData,
		OcpiParties:  d.Engine,
	}
	if d.Resolver != nil {
		controlPlane.Mode = d.Resolver.Mode
	}
	// a nil service is no syncer at all, not a syncer that is nil
	if d.TariffSync != nil {
		controlPlane.TariffSync = d.TariffSync
	}
	// not every storage engine can say whether it works
	if checker, ok := d.Engine.(controlplane.HealthChecker); ok {
		controlPlane.Store = checker
	}
	// a request is authenticated before anything else looks at it; the handler itself
	// refuses every caller that is not a platform service with the permission. The
	// caller is the actor of the domain events that a request causes.
	r.With(logger, tenancy.Middleware(d.Verifier), logPrincipal, api.ActorMiddleware).Mount(controlplane.BasePath, controlplane.NewHandler(controlPlane))

	// what a browser may open keeps its security headers; there are no CORS headers, so
	// that the page of another site cannot read anything from this listener
	r.Group(func(r chi.Router) {
		r.Use(securityHeaders())
		r.Get("/health", health)
		r.Handle("/metrics", promhttp.Handler())
		r.Get("/api/openapi.json", getApiSwaggerJson)
		if d.Settings.EnableTransactionsPage {
			slog.Warn("legacy route enabled on internal listener", "route", "/transactions")
			r.Get("/transactions", transactions(d.Engine))
		}
		if d.Settings.EnableAdminUI {
			slog.Warn("legacy route enabled on internal listener", "route", "/adminui")
			r.With(logger).Mount("/adminui", adminui.NewServer(d.Settings.Host, d.Settings.WsPort, d.Settings.WssPort,
				certOrgNameFor(&tenancy.ConfigProvider{Resolver: d.Resolver}, d.Settings.OrgName), d.Engine, d.CSCertProvider, d.DefaultOrgId))
		}
	})
	return r
}

// certOrgNameFor returns what gives the organisation name of the client certificate that
// the admin pages issue for a charge station: the first organisation name that the
// tenant of the charge station accepts in a certificate, and fallback for a charge
// station without such a tenant (always so in single mode).
func certOrgNameFor(tenantConfig *tenancy.ConfigProvider, fallback string) func(ctx context.Context, csId string) string {
	return func(ctx context.Context, csId string) string {
		cfg, err := tenantConfig.ConfigForStation(ctx, csId)
		if err != nil {
			slog.Warn("looking up the tenant config of a charge station, using the configured organisation name",
				"chargeStationId", csId, "err", err)
			return fallback
		}
		if len(cfg.AcceptedCertOrgNames) > 0 {
			return cfg.AcceptedCertOrgNames[0]
		}
		return fallback
	}
}

func getApiSwaggerJson(w http.ResponseWriter, r *http.Request) {
	swagger, err := api.GetSwagger()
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

func health(w http.ResponseWriter, r *http.Request) {
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(`{"status":"OK"}`))
}

func transactions(transactionStore store.Engine) func(w http.ResponseWriter, r *http.Request) {
	return func(w http.ResponseWriter, r *http.Request) {
		ts, err := transactionStore.Transactions(r.Context())
		if err != nil {
			http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
			return
		}

		t := template.Must(template.New("").Parse(templates.Transactions))
		err = t.Execute(w, ts)
		if err != nil {
			http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusOK)
	}
}

// clientCertificateRequiredBody is the answer to a request of the internal API without
// a client certificate of the gateway. It does not say which check failed.
const clientCertificateRequiredBody = `{"status":"Forbidden","error":"client certificate required"}`

// RequireClientIdentity lets a request through only when its client presented a
// certificate that the TLS handshake verified against the client CAs of the listener,
// and the identity of that certificate is one of allowed: one of its URI SANs (e.g.
// "spiffe://example.org/maeve-gateway"), one of its DNS SANs or its common name, compared
// exactly and looked at in this order. Any other request is answered with 403. The
// identity that matched is the attribute client.identity of the span of the request and
// is logged with the request; nothing else of the certificate is.
func RequireClientIdentity(allowed []string) func(http.Handler) http.Handler {
	names := make(map[string]struct{}, len(allowed))
	for _, name := range allowed {
		if name != "" {
			names[name] = struct{}{}
		}
	}
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			span := trace.SpanFromContext(r.Context())
			leaf, reason := verifiedClientCertificate(r.TLS)
			identity := ""
			if leaf != nil {
				identity = allowedIdentity(leaf, names)
				if identity == "" {
					reason = "identity_not_allowed"
				}
			}
			if identity == "" {
				span.SetAttributes(attribute.String("auth.failure_reason", reason))
				attrs := []any{"method", r.Method, "path", r.URL.Path, "remote_addr", r.RemoteAddr, "reason", reason}
				if leaf != nil {
					attrs = append(attrs, "client_identity", presentedIdentity(leaf))
				}
				slog.Warn("internal API request refused", attrs...)

				w.Header().Set("Content-Type", "application/json")
				w.Header().Set("Cache-Control", "no-store")
				w.WriteHeader(http.StatusForbidden)
				_, _ = w.Write([]byte(clientCertificateRequiredBody))
				return
			}

			span.SetAttributes(attribute.String("client.identity", identity))
			if entry, ok := middleware.GetLogEntry(r).(*logEntry); ok {
				entry.clientIdentity = identity
			}
			next.ServeHTTP(w, r)
		})
	}
}

// verifiedClientCertificate returns the client certificate of the connection when the
// TLS handshake verified its chain, or the reason why there is none.
func verifiedClientCertificate(state *tls.ConnectionState) (*x509.Certificate, string) {
	if state == nil {
		return nil, "no_tls"
	}
	if len(state.PeerCertificates) == 0 {
		return nil, "no_client_certificate"
	}
	// every verified chain starts with the certificate of the client
	if len(state.VerifiedChains) == 0 || len(state.VerifiedChains[0]) == 0 {
		return nil, "unverified_client_certificate"
	}
	return state.VerifiedChains[0][0], ""
}

// allowedIdentity returns the first identity of the certificate that is one of names:
// its URI SANs, then its DNS SANs, then its common name. It returns "" when none is.
func allowedIdentity(cert *x509.Certificate, names map[string]struct{}) string {
	for _, uri := range cert.URIs {
		if _, ok := names[uri.String()]; ok {
			return uri.String()
		}
	}
	for _, dns := range cert.DNSNames {
		if _, ok := names[dns]; ok {
			return dns
		}
	}
	if cn := cert.Subject.CommonName; cn != "" {
		if _, ok := names[cn]; ok {
			return cn
		}
	}
	return ""
}

// presentedIdentity returns what a certificate that is not allowed says it is, for the
// log: its first URI SAN, its first DNS SAN or its common name.
func presentedIdentity(cert *x509.Certificate) string {
	switch {
	case len(cert.URIs) > 0:
		return cert.URIs[0].String()
	case len(cert.DNSNames) > 0:
		return cert.DNSNames[0]
	default:
		return cert.Subject.CommonName
	}
}
