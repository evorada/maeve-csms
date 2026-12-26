// SPDX-License-Identifier: Apache-2.0

// Package cpo is the inbound multi-party OCPI 2.2.1 server of the CPO role
// ([ocpi] mode = "multi_party"). A request names its tenant by its host and its CPO party
// by the first segment of its path (/{cc}{partyId}/cpo/...), and its token must be the
// token of a connection of that party. The status of the tenant is only looked at to
// refuse a tenant whose data is being purged or was purged: roaming is charging, and
// charging never stops for the billing state of a tenant.
package cpo

import (
	"net/http"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
	"k8s.io/utils/clock"

	"github.com/thoughtworks/maeve-csms/manager/ocpi/commands"
	"github.com/thoughtworks/maeve-csms/manager/ocpi/connections"
	"github.com/thoughtworks/maeve-csms/manager/ocpi/hubs"
	"github.com/thoughtworks/maeve-csms/manager/ocpi/render"
	"github.com/thoughtworks/maeve-csms/manager/ocpi/v221"
	"github.com/thoughtworks/maeve-csms/manager/store"
)

// Config is what the server takes from [ocpi].
type Config struct {
	// PublicURLTemplate is the public URL of the parties of a tenant, with "{slug}" for
	// the slug of the tenant, e.g. "https://{slug}.ocpi.example.com".
	PublicURLTemplate string
	// MaxRequestBytes is the largest body of a request.
	MaxRequestBytes int64
	// DefaultLimit and MaxLimit are the limits of a page of a paginated GET.
	DefaultLimit, MaxLimit int
	// TokenALifetime is how long a token A works after its connection was created.
	TokenALifetime time.Duration
}

// Deps are the stores, the services and the clock of the server.
type Deps struct {
	Tenants     store.TenantStore
	Parties     store.OcpiPartyStore
	Connections store.OcpiConnectionStore
	// Credentials runs the credentials module.
	Credentials *connections.Service
	// Locations, with Assets and LocationIndex, serves the locations module (SENDER); the
	// module is not served without it.
	Locations     *render.LocationRenderer
	Assets        store.AssetStore
	LocationIndex store.OcpiLocationIndexStore
	// Sessions and Cdrs serve the sessions and the cdrs modules (SENDER); the modules are
	// not served without them.
	Sessions store.OcpiSessionStore
	Cdrs     store.OcpiCdrStore
	// Tariffs serves the tariffs module (SENDER); the module is not served without it.
	Tariffs store.TariffStore
	// Tokens serves the tokens module (RECEIVER) with Tx; the module is not served without it.
	Tokens store.OcpiTokenStore
	Tx     store.Transactor
	// Commands serves the commands module (RECEIVER); the module is not served without it.
	Commands *commands.Service
	// Hubs, with Connections, serves the hubclientinfo module (RECEIVER); the module is not
	// served without it. The senders of the requests through a hub are checked in any case.
	Hubs   *hubs.Parties
	Clock  clock.PassiveClock
	Config Config
}

// Server is the inbound server.
type Server struct {
	deps Deps
	hubs *hubs.Parties
	// functional mounts the routes of the functional modules below /{party}/cpo/2.2.1,
	// behind the routing headers
	functional []func(chi.Router)
	// modules are the endpoints of the version details, in their order
	modules []ModuleEndpoint
	// servedAt is when a list of a module was last recorded as a sync, by connection and
	// module
	servedMu sync.Mutex
	servedAt map[string]time.Time
}

// ModuleEndpoint is an endpoint of the version details.
type ModuleEndpoint struct {
	Identifier v221.ModuleID
	Role       v221.InterfaceRole
}

// NewServer makes the server. It serves the credentials module in both roles: peers
// differ in which one they look for.
func NewServer(deps Deps) *Server {
	if deps.Clock == nil {
		deps.Clock = clock.RealClock{}
	}
	s := &Server{deps: deps, hubs: deps.Hubs, servedAt: map[string]time.Time{}}
	s.RegisterModule(ModuleEndpoint{Identifier: v221.ModuleCredentials, Role: v221.InterfaceRoleSender})
	s.RegisterModule(ModuleEndpoint{Identifier: v221.ModuleCredentials, Role: v221.InterfaceRoleReceiver})
	if deps.Locations != nil {
		s.RegisterModule(ModuleEndpoint{Identifier: v221.ModuleLocations, Role: v221.InterfaceRoleSender})
		s.functional = append(s.functional, s.mountLocations)
	}
	if deps.Sessions != nil && deps.Cdrs != nil {
		s.RegisterModule(ModuleEndpoint{Identifier: v221.ModuleSessions, Role: v221.InterfaceRoleSender})
		s.RegisterModule(ModuleEndpoint{Identifier: v221.ModuleCdrs, Role: v221.InterfaceRoleSender})
		s.functional = append(s.functional, s.mountSessions)
	}
	if deps.Tariffs != nil {
		s.RegisterModule(ModuleEndpoint{Identifier: v221.ModuleTariffs, Role: v221.InterfaceRoleSender})
		s.functional = append(s.functional, func(r chi.Router) { r.Get("/"+string(v221.ModuleTariffs), s.listTariffs) })
	}
	if deps.Tokens != nil {
		s.RegisterModule(ModuleEndpoint{Identifier: v221.ModuleTokens, Role: v221.InterfaceRoleReceiver})
		s.functional = append(s.functional, s.mountTokens)
	}
	if deps.Commands != nil {
		s.RegisterModule(ModuleEndpoint{Identifier: v221.ModuleCommands, Role: v221.InterfaceRoleReceiver})
		s.functional = append(s.functional, func(r chi.Router) { r.Post("/"+string(v221.ModuleCommands)+"/{command}", s.postCommand) })
	}
	if deps.Hubs != nil {
		s.RegisterModule(ModuleEndpoint{Identifier: v221.ModuleHubClientInfo, Role: v221.InterfaceRoleReceiver})
	} else {
		s.hubs = &hubs.Parties{Connections: deps.Connections, Clock: deps.Clock}
	}
	return s
}

// RegisterModule adds an endpoint to the version details; called while the server is
// built, before Handler.
func (s *Server) RegisterModule(m ModuleEndpoint) {
	s.modules = append(s.modules, m)
}

// Handler is the router of the server.
func (s *Server) Handler() http.Handler {
	r := chi.NewRouter()
	r.Use(middleware.Recoverer, s.requestIDs, s.countRequests, s.bodyLimit)
	// set before the routes, so that the routers below have them too
	r.NotFound(func(w http.ResponseWriter, r *http.Request) {
		v221.WriteHTTPError(w, s.now(), http.StatusNotFound, v221.StatusClientError, "unknown endpoint")
	})
	r.MethodNotAllowed(func(w http.ResponseWriter, r *http.Request) {
		v221.WriteHTTPError(w, s.now(), http.StatusMethodNotAllowed, v221.StatusClientError, "method not allowed")
	})
	r.Route("/{partyCode}/cpo", func(r chi.Router) {
		r.Use(s.resolveParty, s.authenticate)
		r.Get("/versions", s.getVersions)
		r.Route("/"+v221.Version221, func(r chi.Router) {
			// the configuration modules (version details, credentials, hubclientinfo) carry no
			// routing headers
			r.Get("/", s.getVersionDetails)
			r.Get("/"+string(v221.ModuleCredentials), s.getCredentials)
			r.Post("/"+string(v221.ModuleCredentials), s.postCredentials)
			r.Put("/"+string(v221.ModuleCredentials), s.putCredentials)
			r.Delete("/"+string(v221.ModuleCredentials), s.deleteCredentials)
			if s.deps.Hubs != nil {
				s.mountHubClientInfo(r)
			}
			r.Group(func(r chi.Router) {
				r.Use(s.routingHeaders)
				for _, mount := range s.functional {
					mount(r)
				}
			})
		})
	})
	return r
}

func (s *Server) now() time.Time {
	return s.deps.Clock.Now()
}
