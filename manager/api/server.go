// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"errors"

	"github.com/getkin/kin-openapi/openapi3"
	"github.com/thoughtworks/maeve-csms/manager/cdrs"
	"github.com/thoughtworks/maeve-csms/manager/commands"
	"github.com/thoughtworks/maeve-csms/manager/entitlements"
	"github.com/thoughtworks/maeve-csms/manager/events"
	"github.com/thoughtworks/maeve-csms/manager/files"
	"github.com/thoughtworks/maeve-csms/manager/ocpi"
	"github.com/thoughtworks/maeve-csms/manager/ocpi/connections"
	"github.com/thoughtworks/maeve-csms/manager/ocpi/push"
	"github.com/thoughtworks/maeve-csms/manager/sessionrules"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/tenancy"
	"k8s.io/utils/clock"
)

type Server struct {
	store   store.Engine
	clock   clock.PassiveClock
	swagger *openapi3.T
	ocpi    ocpi.Api
	// scoper says which orgs the caller of a request may reach
	scoper *tenancy.Scoper
	// tenantConfig gives the config of the tenant that something is created for
	tenantConfig *tenancy.ConfigProvider
	// limits refuses what goes beyond a hard limit of the entitlements of a tenant; nil
	// limits nothing
	limits *entitlements.Enforcer
	// events stores the domain events of the changes that the API makes, in the store
	// transaction of each change
	events events.Emitter
	// commands queues the commands to the charge stations; nil when the storage engine
	// does not keep commands
	commands *commands.Service
	// cdrs corrects the CDRs; nil when the storage engine does not keep CDRs
	cdrs *cdrs.Generator
	// sessionRules refuses a remote start of a token over its energy limit; nil
	// refuses nothing
	sessionRules RemoteStartChecker
	// tenantCAs is asked for the CA of an org when one of its charge stations is
	// registered with the certificate security profile; nil asks for nothing
	tenantCAs TenantCARequester
	// files hands out the file service of the file operations; nil when the manager
	// keeps no files
	files *files.Provider
	// sessionLimitStackLevel is the stack level of the TxProfile of a session limit
	sessionLimitStackLevel int
	// tariffSync configures the OCPP 2.0.1 charge stations whose tariffs a change made;
	// nil configures none
	tariffSync TariffSyncer
	// ocpiConnections runs the OCPI connections of multi-party OCPI; nil when OCPI is not
	// multi-party (the operations answer 404)
	ocpiConnections *connections.Service
	// ocpiSyncers enqueue the objects of a module for the sync of a connection, by module;
	// empty when the pushes are off (the sync answers 409)
	ocpiSyncers map[string]push.Syncer
}

// TariffSyncer configures the TariffCostCtrlr of the OCPP 2.0.1 charge stations with
// their tariffs in the background (*tariffdisplay.Service): the answer never waits for
// it, and nothing of it fails the request.
type TariffSyncer interface {
	// SyncStationInBackground configures a charge station.
	SyncStationInBackground(ctx context.Context, stationKey string)
	// SyncOrgInBackground configures the charge stations of an org.
	SyncOrgInBackground(ctx context.Context, orgId string)
}

// TenantCARequester has the CA of an org created in the background when the org has
// none (*pki.AutoProvisioner). RequestTenantCA never blocks and never fails: whether the
// CA is created says nothing about the request that asked for it.
type TenantCARequester interface {
	RequestTenantCA(orgId string)
}

// RemoteStartChecker applies the session rules of an org to a remote start
// (*sessionrules.Evaluator).
type RemoteStartChecker interface {
	// CheckRemoteStart says whether the session rules allow a remote start of the
	// token at the charge station. When the rules cannot be evaluated it returns the
	// error with the decision of its policy, and has logged the error already.
	CheckRemoteStart(ctx context.Context, orgId, stationKey, tokenUid string, connectorId *int) (sessionrules.AuthDecision, error)
}

// ServerOption changes how NewServer sets up the API server.
type ServerOption func(*Server)

// WithScoper sets what decides which orgs a caller may reach. It should be the scoper
// of the AuthzMiddleware in front of the server.
func WithScoper(scoper *tenancy.Scoper) ServerOption {
	return func(s *Server) {
		if scoper != nil {
			s.scoper = scoper
		}
	}
}

// WithEntitlements sets what enforces the hard limits of the entitlements of a tenant
// when something is created through the API. Without it nothing is limited.
func WithEntitlements(enforcer *entitlements.Enforcer) ServerOption {
	return func(s *Server) {
		s.limits = enforcer
	}
}

// WithCommands sets the queue of the commands to the charge stations. Without it, or
// with nil (a storage engine that does not keep commands), the command operations
// answer 501.
func WithCommands(service *commands.Service) ServerOption {
	return func(s *Server) {
		s.commands = service
	}
}

// WithCdrs sets what corrects the CDRs: the generator that makes them. Without it, or
// with nil (a storage engine that does not keep CDRs), the CDR operations answer 501.
func WithCdrs(generator *cdrs.Generator) ServerOption {
	return func(s *Server) {
		s.cdrs = generator
	}
}

// WithSessionRules sets what applies the session rules of the orgs to a remote start.
// Without it, or with nil (the rules are disabled), no remote start is refused by a
// rule.
func WithSessionRules(evaluator *sessionrules.Evaluator) ServerOption {
	return func(s *Server) {
		// a nil evaluator is no checker at all, not a checker that is nil
		if evaluator != nil {
			s.sessionRules = evaluator
		}
	}
}

// WithTenantCAs sets what creates the CA of an org in the background as soon as one of
// its charge stations is registered with the certificate security profile. Without it,
// or with nil (a manager that creates no tenant CAs by itself), nothing is asked for.
func WithTenantCAs(requester TenantCARequester) ServerOption {
	return func(s *Server) {
		s.tenantCAs = requester
	}
}

// WithTariffSync sets what configures the OCPP 2.0.1 charge stations after a change of
// their tariffs: of the tariffs of their connectors, of the default tariff of their
// location, or a new version of a tariff. Without it, or with nil, none is configured.
func WithTariffSync(syncer TariffSyncer) ServerOption {
	return func(s *Server) {
		s.tariffSync = syncer
	}
}

// syncStation configures the charge station after a change of its tariffs.
func (s *Server) syncStation(ctx context.Context, stationKey string) {
	if s.tariffSync != nil && stationKey != "" {
		s.tariffSync.SyncStationInBackground(ctx, stationKey)
	}
}

// syncOrg configures the charge stations of the org after a change of their tariffs.
func (s *Server) syncOrg(ctx context.Context, orgId string) {
	if s.tariffSync != nil && orgId != "" {
		s.tariffSync.SyncOrgInBackground(ctx, orgId)
	}
}

// WithSessionLimitStackLevel sets the stack level of the TxProfile that limits a session
// ([charging_profiles] session_limit_stack_level). Without it the level is 0.
func WithSessionLimitStackLevel(level int) ServerOption {
	return func(s *Server) {
		s.sessionLimitStackLevel = level
	}
}

// NewServer creates the API server. Its operations expect a verified caller in the
// context of a request (tenancy.FromContext) and the AuthzMiddleware in front of them.
// The domain events of the changes go to domainEvents; ActorMiddleware in front of the
// server names the caller as their actor.
//
// What is created through the API belongs to an org that the caller may reach.
// Without WithScoper the server is single-tenant: the only org is the legacy org
// (store.LegacyOrgId).
func NewServer(engine store.Engine, clock clock.PassiveClock, ocpi ocpi.Api, domainEvents events.Emitter, opts ...ServerOption) (*Server, error) {
	if domainEvents == nil {
		return nil, errors.New("the api server needs an emitter of domain events")
	}
	swagger, err := GetSwagger()
	if err != nil {
		return nil, err
	}
	s := &Server{
		store:   engine,
		clock:   clock,
		ocpi:    ocpi,
		swagger: swagger,
		events:  domainEvents,
		scoper: &tenancy.Scoper{
			Mode:         tenancy.ModeSingle,
			Resolver:     &tenancy.Resolver{Mode: tenancy.ModeSingle, Stations: engine, DefaultOrgId: store.LegacyOrgId},
			DefaultOrgId: store.LegacyOrgId,
		},
	}
	for _, opt := range opts {
		opt(s)
	}
	// the tenants of the scoper, so that both agree on which org is a tenant
	s.tenantConfig = &tenancy.ConfigProvider{Resolver: s.scoper.Resolver}
	return s, nil
}
