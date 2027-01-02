// SPDX-License-Identifier: Apache-2.0

package config

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"slices"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/subnova/slog-exporter/slogtrace"
	"github.com/thoughtworks/maeve-csms/manager/cdrs"
	"github.com/thoughtworks/maeve-csms/manager/commands"
	"github.com/thoughtworks/maeve-csms/manager/connectivity"
	"github.com/thoughtworks/maeve-csms/manager/entitlements"
	"github.com/thoughtworks/maeve-csms/manager/events"
	"github.com/thoughtworks/maeve-csms/manager/files"
	"github.com/thoughtworks/maeve-csms/manager/handlers/ocpp16"
	"github.com/thoughtworks/maeve-csms/manager/handlers/ocpp201"
	"github.com/thoughtworks/maeve-csms/manager/jobs"
	"github.com/thoughtworks/maeve-csms/manager/msglog"
	"github.com/thoughtworks/maeve-csms/manager/ocpi"
	ocpicommands "github.com/thoughtworks/maeve-csms/manager/ocpi/commands"
	"github.com/thoughtworks/maeve-csms/manager/ocpi/connections"
	"github.com/thoughtworks/maeve-csms/manager/ocpi/cpo"
	"github.com/thoughtworks/maeve-csms/manager/ocpi/hubs"
	"github.com/thoughtworks/maeve-csms/manager/ocpi/peer"
	"github.com/thoughtworks/maeve-csms/manager/ocpi/push"
	"github.com/thoughtworks/maeve-csms/manager/ocpi/render"
	ocpisessions "github.com/thoughtworks/maeve-csms/manager/ocpi/sessions"
	ocpitokens "github.com/thoughtworks/maeve-csms/manager/ocpi/tokens"
	"github.com/thoughtworks/maeve-csms/manager/ocpi/v221"
	"github.com/thoughtworks/maeve-csms/manager/presence"
	"github.com/thoughtworks/maeve-csms/manager/rating"
	"github.com/thoughtworks/maeve-csms/manager/schemas"
	"github.com/thoughtworks/maeve-csms/manager/services"
	"github.com/thoughtworks/maeve-csms/manager/sessionrules"
	"github.com/thoughtworks/maeve-csms/manager/sessions"
	"github.com/thoughtworks/maeve-csms/manager/status"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/store/firestore"
	"github.com/thoughtworks/maeve-csms/manager/store/inmemory"
	"github.com/thoughtworks/maeve-csms/manager/store/postgres"
	"github.com/thoughtworks/maeve-csms/manager/tariffdisplay"
	"github.com/thoughtworks/maeve-csms/manager/tariffs"
	"github.com/thoughtworks/maeve-csms/manager/tenancy"
	"github.com/thoughtworks/maeve-csms/manager/tenantdata"
	"github.com/thoughtworks/maeve-csms/manager/transport"
	mqtt2 "github.com/thoughtworks/maeve-csms/manager/transport/mqtt"
	natstransport "github.com/thoughtworks/maeve-csms/manager/transport/nats"
	"github.com/thoughtworks/maeve-csms/manager/transport/tap"
	"github.com/thoughtworks/maeve-csms/manager/usage"
	"go.opentelemetry.io/contrib/detectors/gcp"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracegrpc"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/sdk/resource"
	"go.opentelemetry.io/otel/sdk/trace"
	semconv "go.opentelemetry.io/otel/semconv/v1.19.0"
	oteltrace "go.opentelemetry.io/otel/trace"
	"golang.org/x/exp/slog"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"k8s.io/utils/clock"
)

type ApiSettings struct {
	Addr    string
	Host    string
	WsPort  int
	WssPort int
	OrgName string
	// EnableTransactionsPage and EnableAdminUI switch on the legacy pages, which are
	// served on the internal listener without authentication.
	EnableTransactionsPage bool
	EnableAdminUI          bool
	// InternalTLS serves the internal listener over TLS and lets only the gateway use
	// the internal API. Nil serves the internal listener without TLS.
	InternalTLS *InternalTLSSettings
}

type Config struct {
	Api                              ApiSettings
	Tracer                           oteltrace.Tracer
	TracerProvider                   *trace.TracerProvider
	Storage                          store.Engine
	MsgEmitter                       transport.Emitter
	MsgListener                      transport.Listener
	Ocpp16Handler                    transport.MessageHandler
	Ocpp201Handler                   transport.MessageHandler
	ContractCertValidationService    services.CertificateValidationService
	ContractCertProviderService      services.ContractCertificateProvider
	ChargeStationCertProviderService services.ChargeStationCertificateProvider
	// Sessions works out what the transactions cost and stores it with them.
	Sessions *sessions.Service
	// CdrGenerator makes the CDR of a transaction when it has ended, and corrects the
	// CDRs for the API. It is nil when the storage has no CDR store (Firestore).
	CdrGenerator *cdrs.Generator
	// CdrSweeper makes the CDRs of the ended transactions that have none. It is nil when
	// CdrGenerator is.
	CdrSweeper *cdrs.Sweeper
	// OcpiApi is the legacy OCPI server (ocpi.mode "legacy"); nil in multi_party mode.
	OcpiApi ocpi.Api
	// OcpiMode is the mode of the OCPI server, "" when OCPI is off.
	OcpiMode string
	// OcpiCpo, OcpiTokenSealer and OcpiPeer are the settings of the multi-party OCPI
	// server, the sealer of the tokens that we call the peers with and the client of the
	// peers: set in multi_party mode only.
	OcpiCpo         cpo.Config
	OcpiTokenSealer *peer.TokenSealer
	OcpiPeer        *peer.Client
	// OcpiConnections runs the OCPI connections: the credentials module of the OCPI server
	// and the connection operations of the API. Set in multi_party mode only.
	OcpiConnections *connections.Service
	// OcpiLocations renders the locations of the OCPI locations module. Set in multi_party
	// mode only.
	OcpiLocations *render.LocationRenderer
	// OcpiPushWorker sends the pushes of the OCPI push queue to the peers and
	// OcpiPushEnqueuer enqueues them from the domain events that OcpiPushConsumer (the
	// durable name of the NATS consumer) reads. Set in multi_party mode with [ocpi.push]
	// enabled only.
	OcpiPushWorker   *push.Worker
	OcpiPushEnqueuer *push.Enqueuer
	OcpiPushConsumer string
	// OcpiSyncers are what the sync operation of the API runs, one per module: they
	// enqueue the objects of a module that is pushed (with [ocpi.push] enabled only), or
	// pull the tokens or the parties of a hub. Set in multi_party mode only.
	OcpiSyncers []push.Syncer
	// OcpiTokenPuller pulls the tokens of the eMSPs: after a registration, by a sync and,
	// when its interval is not 0, in a job. Set in multi_party mode only.
	OcpiTokenPuller *ocpitokens.Puller
	// OcpiHubs keeps the parties of the OCPI hubs: it pulls their lists after a
	// registration, by a sync and in a job. Set in multi_party mode only.
	OcpiHubs *hubs.Parties
	// OcpiTokenAuthorizer authorizes the tokens of the eMSPs at the charge stations. Set in
	// multi_party mode only.
	OcpiTokenAuthorizer *ocpitokens.Authorizer
	// OcpiCommands takes the commands of the eMSPs. Set in multi_party mode only.
	OcpiCommands *ocpicommands.Service
	// JobRunner runs the background jobs: on one replica at a time with leases in NATS KV
	// (jobs runner "nats_kv"), or all of them in this process ("local").
	JobRunner                 jobs.Runner
	ReservationExpiryInterval time.Duration
	// SyncInterval is the pause between two runs of each sync job (settings, certificates
	// and trigger messages sent to the charge stations).
	SyncInterval time.Duration
	// SyncRetryAfter is how long the sync jobs wait for an answer before they send a
	// setting, certificate or trigger message again.
	SyncRetryAfter time.Duration
	// DefaultOrgId is the org that owns the rows from before orgs and everything that
	// is created without a tenant.
	DefaultOrgId string
	// Tenancy says how charge stations are mapped to orgs.
	Tenancy tenancy.Mode
	// TenantResolver gives the identity of a charge station inside the manager and the
	// org that owns it.
	TenantResolver *tenancy.Resolver
	// TenantScoper says which orgs a caller of the API may reach.
	TenantScoper *tenancy.Scoper
	// TenantConfig gives the config of a tenant to the code that applies it.
	TenantConfig *tenancy.ConfigProvider
	// Entitlements enforces the hard limits of the entitlements of a tenant when
	// something is created.
	Entitlements *entitlements.Enforcer
	// AuthVerifier says who the caller of an API request is.
	AuthVerifier tenancy.Verifier
	// Events stores the domain events in the outbox of the storage, in the transaction of
	// the change they describe.
	Events events.Emitter
	// NatsConn is the one connection to NATS, nil when nothing uses NATS. Whoever stops
	// the manager drains it after the listeners have disconnected.
	NatsConn *nats.Conn
	// Connectivity records whether the websockets of the charge stations are open, from
	// the connection events of the gateways and the OCPP messages. It is nil when the
	// storage does not track connectivity (Firestore).
	Connectivity *connectivity.Tracker
	// ConnectivitySweepInterval is the pause between two runs of the job that marks the
	// stations without a sign of life disconnected.
	ConnectivitySweepInterval time.Duration
	// EventRelay publishes the events of the outbox to JetStream. It is nil when the
	// events or the relay are disabled and with Firestore storage.
	EventRelay *events.Relay
	// EventRelayInterval is the pause between two runs of the relay job.
	EventRelayInterval time.Duration
	// OutboxPurge says when the published events are deleted from the outbox. It is nil
	// when the storage has no outbox (Firestore).
	OutboxPurge *OutboxPurgeSettings
	// Commands queues the commands to the charge stations and has them sent. It is nil
	// when the storage has no command store (Firestore).
	Commands *commands.Service
	// CommandDispatcher sends the queued commands and records the answers of the
	// stations. It is nil when Commands is.
	CommandDispatcher *commands.Dispatcher
	// CommandTracker follows the commands that the stations accepted to their effect.
	// It is nil when Commands is.
	CommandTracker *commands.Tracker
	// TariffDisplay gives the drivers at the OCPP 2.0.1 charge stations the texts of
	// their tariffs and costs, and configures the TariffCostCtrlr of the stations when
	// their tariffs change (not without Commands).
	TariffDisplay *tariffdisplay.Service
	// SessionRules applies the session rules of the orgs: at authorization, at a remote
	// start and to the OCPP 1.6 sessions that run. It is nil when the rules are disabled
	// and with Firestore storage.
	SessionRules *sessionrules.Evaluator
	// SessionLimitStackLevel is the stack level of the TxProfile that limits a session
	// ([charging_profiles] session_limit_stack_level).
	SessionLimitStackLevel int
	// MessageLog keeps the log of the OCPP messages: the partitions of the days ahead and
	// the retention. It is nil with Firestore storage, which has no message log.
	MessageLog *msglog.Maintenance
	// MessageLogRecorder records the OCPP frames in the message log: it sees every frame
	// that MsgEmitter sends and that Ocpp16Handler and Ocpp201Handler handle. Whoever
	// starts the manager runs it and closes it. It is nil when the recording is disabled
	// and with Firestore storage.
	MessageLogRecorder *msglog.Recorder
	// StatusRecorder stores the statuses that the connectors report, emits their events
	// and keeps the history of the statuses and of the connections of the stations (no
	// history with Firestore storage).
	StatusRecorder *status.Recorder
	// StatusHistory removes the entries of the status history that are older than its
	// retention. It is nil with Firestore storage, which has no status history.
	StatusHistory *status.Retention
	// Presence keeps the presence ledger, which the usage of an org is counted from: it
	// sees every frame that Ocpp16Handler and Ocpp201Handler handle, whether the message
	// log records or not, and Connectivity tells it about the stations that the gateways
	// report connected. Whoever starts the manager runs it and closes it. It is nil with
	// Firestore storage, which has no presence ledger.
	Presence *presence.Tracker
	// PresenceRollover gives the charge stations that are connected their rows of a new
	// day. It is nil when Presence is.
	PresenceRollover *presence.Rollover
	// PresenceRetention removes the days of the presence ledger that are older than its
	// retention. It is nil with Firestore storage.
	PresenceRetention *presence.Retention
	// Usage answers the usage facts of the orgs, which are counted from the presence
	// ledger, to the control plane. It is nil with Firestore storage.
	Usage *usage.Service
	// PKI has the key management of the station PKI: what turns the key references of the
	// CAs into signers and creates the keys of new tenant CAs, and the connection to
	// Vault, which whoever starts the manager runs when there is one.
	PKI *PKI
	// Files hands out the file service, which keeps the firmware images of the operators
	// and the uploads of the charge stations, and deletes those whose time is over. It
	// is nil unless [files] is enabled. Enabled, the service can still be missing for a
	// while (files.ErrNotReady) when Vault did not give a secret while the manager
	// started: whoever starts the manager runs the provider, which tries again.
	Files *files.Provider
	// LegalArchive hands out the object store of the legal archive, where the archives of
	// cancelled tenants are written and locked. It is nil unless [legal_archive] is
	// enabled. Enabled, the store can still be missing for a while
	// (files.ErrArchiveNotReady) when its access key could not be read while the manager
	// started: whoever starts the manager runs the provider, which tries again.
	LegalArchive *files.ArchiveProvider
	// TenantData asks for and writes the exports and the legal archives of the data of
	// the tenants that the control plane asks for. It is nil with Firestore storage.
	// Without [files] it refuses every export, without [legal_archive] every archive.
	TenantData *tenantdata.Service
}

// devSubject is the caller of every API request in dev mode.
const devSubject = "user:dev"

// getAuthVerifier creates what authenticates the callers of the API: the verifier of
// the tokens of the platform, or in dev mode one that accepts every request.
func getAuthVerifier(ctx context.Context, cfg *AuthConfig, defaultOrgId string) (tenancy.Verifier, error) {
	switch cfg.Mode {
	case "jwt":
		minRefreshInterval, err := time.ParseDuration(cfg.MinRefreshInterval)
		if err != nil {
			return nil, fmt.Errorf("failed to parse api auth min refresh interval: %s", err)
		}
		if minRefreshInterval <= 0 {
			return nil, fmt.Errorf("api auth min refresh interval must be positive: %s", cfg.MinRefreshInterval)
		}
		clockSkew, err := time.ParseDuration(cfg.ClockSkew)
		if err != nil {
			return nil, fmt.Errorf("failed to parse api auth clock skew: %s", err)
		}
		if clockSkew < 0 {
			return nil, fmt.Errorf("api auth clock skew must not be negative: %s", cfg.ClockSkew)
		}
		maxTokenLifetime, err := time.ParseDuration(cfg.MaxTokenLifetime)
		if err != nil {
			return nil, fmt.Errorf("failed to parse api auth max token lifetime: %s", err)
		}
		if maxTokenLifetime <= 0 {
			return nil, fmt.Errorf("api auth max token lifetime must be positive: %s", cfg.MaxTokenLifetime)
		}

		verifier, err := tenancy.NewJWKSVerifier(ctx, tenancy.JWKSVerifierConfig{
			JWKSURL:            cfg.JWKSURL,
			Issuer:             cfg.Issuer,
			Audience:           cfg.Audience,
			MinRefreshInterval: minRefreshInterval,
			ClockSkew:          clockSkew,
			MaxLifetime:        maxTokenLifetime,
		})
		if err != nil {
			return nil, fmt.Errorf("failed to create the api token verifier: %w", err)
		}
		return verifier, nil
	case "dev":
		if os.Getenv("ENVIRONMENT") != "dev" {
			return nil, errors.New(`api auth mode "dev" needs the ENVIRONMENT environment variable to be "dev"`)
		}

		principal := tenancy.Principal{
			Subject:  devSubject,
			OrgId:    cfg.Dev.OrgId,
			OrgScope: tenancy.OrgScope(cfg.Dev.OrgScope),
			Perms:    cfg.Dev.Perms,
		}
		if principal.OrgId == "" {
			principal.OrgId = defaultOrgId
		}
		if principal.Perms == nil {
			principal.Perms = slices.Clone(tenancy.AllPermissions)
		}

		slog.Warn("API authentication disabled (dev mode)",
			"sub", principal.Subject, "org", principal.OrgId, "org_scope", string(principal.OrgScope))
		return tenancy.DevVerifier{Principal: principal}, nil
	default:
		return nil, fmt.Errorf("unknown api auth mode: %s", cfg.Mode)
	}
}

// legacyOrgAssigner is implemented by the storage engines that store the org of a row.
type legacyOrgAssigner interface {
	AssignLegacyOrg(ctx context.Context, orgId string) (int64, error)
}

// assignLegacyOrg gives the rows of the legacy org to the default org, when another org
// than the legacy one is configured and the storage engine stores the org of a row.
func assignLegacyOrg(ctx context.Context, engine store.Engine, defaultOrgId string) error {
	if defaultOrgId == store.LegacyOrgId {
		return nil
	}
	assigner, ok := engine.(legacyOrgAssigner)
	if !ok {
		return nil
	}
	rows, err := assigner.AssignLegacyOrg(ctx, defaultOrgId)
	if err != nil {
		return fmt.Errorf("failed to assign the legacy org rows to the default org: %w", err)
	}
	slog.Info("assigned the rows of the legacy org to the default org", "org_id", defaultOrgId, "rows", rows)
	return nil
}

// configureTenants checks that the storage engine can serve the tenancy mode and, in
// multi mode, puts the configured bootstrap tenants in the tenant store.
func configureTenants(ctx context.Context, cfg *TenancyConfig, storageType string, engine store.Engine) error {
	switch tenancy.Mode(cfg.Mode) {
	case tenancy.ModeSingle:
		// the host of a station is ignored in single mode: tenants that are configured
		// here would not be isolated from each other
		if len(cfg.BootstrapTenants) > 0 {
			return fmt.Errorf("tenancy bootstrap tenants need tenancy mode %q", tenancy.ModeMulti)
		}
		return nil
	case tenancy.ModeMulti:
		_, err := engine.GetTenant(ctx, store.LegacyOrgId)
		if errors.Is(err, store.ErrNotImplemented) {
			return fmt.Errorf("tenancy mode %q is not supported by the %s storage", tenancy.ModeMulti, storageType)
		}
		if err != nil {
			return fmt.Errorf("failed to read the tenant store: %w", err)
		}

		bootstrapTenants := make([]tenancy.BootstrapTenant, 0, len(cfg.BootstrapTenants))
		for _, t := range cfg.BootstrapTenants {
			bootstrapTenants = append(bootstrapTenants, tenancy.BootstrapTenant{
				OrgId:     t.OrgId,
				Slug:      t.Slug,
				OrgKey:    t.OrgKey,
				Hostnames: t.Hostnames,
			})
		}
		err = tenancy.Bootstrap(ctx, engine, bootstrapTenants)
		if err != nil {
			return fmt.Errorf("failed to bootstrap tenants: %w", err)
		}
		if len(bootstrapTenants) > 0 {
			slog.Info("bootstrapped tenants", "count", len(bootstrapTenants))
		}
		return nil
	default:
		return fmt.Errorf("unknown tenancy mode: %s", cfg.Mode)
	}
}

func Configure(ctx context.Context, cfg *BaseConfig) (c *Config, err error) {
	err = cfg.Validate()
	if err != nil {
		return nil, err
	}

	// the NATS connection of a configuration that fails is closed again
	var natsConn *nats.Conn
	defer func() {
		if err != nil && natsConn != nil {
			natsConn.Close()
		}
	}()

	heartbeatInterval, err := time.ParseDuration(cfg.Ocpp.HeartbeatInterval)
	if err != nil {
		return nil, fmt.Errorf("failed to parse heartbeat interval: %s", err)
	}

	jobSettings, err := parseJobsConfig(&cfg.Jobs)
	if err != nil {
		return nil, err
	}

	tenantCacheTTL, err := time.ParseDuration(cfg.Tenancy.CacheTTL)
	if err != nil {
		return nil, fmt.Errorf("failed to parse tenancy cache ttl: %s", err)
	}
	if tenantCacheTTL <= 0 {
		return nil, fmt.Errorf("tenancy cache ttl must be positive: %s", cfg.Tenancy.CacheTTL)
	}

	c = &Config{
		Api: ApiSettings{
			Addr:    cfg.Api.Addr,
			Host:    cfg.Api.Host,
			WsPort:  cfg.Api.WsPort,
			WssPort: cfg.Api.WssPort,
			OrgName: cfg.Api.OrgName,

			EnableTransactionsPage: cfg.Api.EnableTransactionsPage,
			EnableAdminUI:          cfg.Api.EnableAdminUI,
		},
		ReservationExpiryInterval: jobSettings.reservationExpiryInterval,
		SyncInterval:              jobSettings.syncInterval,
		SyncRetryAfter:            jobSettings.syncRetryAfter,
		DefaultOrgId:              cfg.Tenancy.DefaultOrgId,
		Tenancy:                   tenancy.Mode(cfg.Tenancy.Mode),
	}

	switch cfg.Observability.LogFormat {
	case "json":
		slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stdout, nil)))
	case "text":
		slog.SetDefault(slog.New(slog.NewTextHandler(os.Stdout, nil)))
	default:
		return nil, fmt.Errorf("unknown log format: %s", cfg.Observability.LogFormat)
	}

	// after the log format: it may warn
	c.Api.InternalTLS, err = parseInternalTLSConfig(cfg.Api.InternalTLS, c.Tenancy)
	if err != nil {
		return nil, err
	}

	// after the log format: it may warn
	connSettings, err := parseConnectivityConfig(&cfg.Connectivity)
	if err != nil {
		return nil, err
	}
	c.ConnectivitySweepInterval = connSettings.sweepInterval

	evSettings, err := parseEventsConfig(&cfg.Events)
	if err != nil {
		return nil, err
	}
	c.EventRelayInterval = evSettings.relayInterval

	commandSettings, err := parseCommandsConfig(&cfg.Commands)
	if err != nil {
		return nil, err
	}

	sessionRuleSettings, err := parseSessionRulesConfig(&cfg.SessionRules, commandSettings)
	if err != nil {
		return nil, err
	}

	ocpp201Options, err := parseOcpp201Config(&cfg.Ocpp201)
	if err != nil {
		return nil, err
	}

	recorderSettings, err := parseMessageLogConfig(&cfg.MessageLog)
	if err != nil {
		return nil, err
	}

	err = parseStatusHistoryConfig(&cfg.StatusHistory)
	if err != nil {
		return nil, err
	}

	presenceThrottle, err := parsePresenceConfig(&cfg.Presence)
	if err != nil {
		return nil, err
	}

	usageCompletenessLag, err := parseUsageConfig(&cfg.Usage)
	if err != nil {
		return nil, err
	}

	if cfg.ChargingProfiles.SessionLimitStackLevel < 0 {
		return nil, fmt.Errorf("charging_profiles.session_limit_stack_level must not be negative: %d",
			cfg.ChargingProfiles.SessionLimitStackLevel)
	}
	c.SessionLimitStackLevel = cfg.ChargingProfiles.SessionLimitStackLevel

	// checked whether the file store is on or not: what is wrong is said at the start
	tenantData, err := parseTenantDataConfig(&cfg.TenantData)
	if err != nil {
		return nil, err
	}

	// nothing is asked of Vault here: a Vault that cannot be reached does not stop the
	// manager
	c.PKI, err = ConfigurePKI(cfg)
	if err != nil {
		return nil, err
	}

	// checked whether the legal archive is on or not; nothing is read and nothing
	// connects
	legalArchive, err := parseLegalArchiveConfig(&cfg.LegalArchive, &cfg.Files.S3, c.PKI.Vault)
	if err != nil {
		return nil, err
	}

	// the token keys are read later, once the rest is known to be right
	var multiParty *ocpiSettings
	if cfg.Ocpi != nil {
		if multiParty, err = parseOcpiConfig(cfg.Ocpi, cfg.Storage.Type, c.PKI.Vault); err != nil {
			return nil, err
		}
		if multiParty != nil && multiParty.commands.ResultTimeout > commandSettings.MaxTTL {
			return nil, fmt.Errorf("ocpi.commands.result_timeout (%s) must not be longer than commands.max_ttl (%s)",
				cfg.Ocpi.Commands.ResultTimeout, cfg.Commands.MaxTTL)
		}
	}

	idleSettings, err := parseIdleDetectionConfig(&cfg.TariffService.IdleDetection)
	if err != nil {
		return nil, err
	}

	tariffSettings, err := parseTariffServiceConfig(&cfg.TariffService)
	if err != nil {
		return nil, err
	}

	cdrSettings, err := parseCdrConfig(&cfg.Cdr, &cfg.TariffService)
	if err != nil {
		return nil, err
	}

	c.AuthVerifier, err = getAuthVerifier(ctx, &cfg.Api.Auth, c.DefaultOrgId)
	if err != nil {
		return nil, err
	}

	httpClient, err := getHttpClient(cfg.Observability.TlsKeylogFile)
	if err != nil {
		return nil, err
	}

	c.TracerProvider, err = getTracerProvider(ctx, cfg.Observability.OtelCollectorAddr)
	if err != nil {
		return nil, err
	}

	c.Tracer = c.TracerProvider.Tracer("manager")

	c.Storage, err = getStorage(ctx, &cfg.Storage, &cfg.MessageLog)
	if err != nil {
		return nil, err
	}

	// the partitions of the message log exist before the first message arrives
	c.MessageLog = getMessageLogMaintenance(&cfg.MessageLog, cfg.Storage.Type, c.Storage)
	err = startMessageLog(ctx, cfg.Storage.Type, c.MessageLog)
	if err != nil {
		return nil, err
	}

	err = assignLegacyOrg(ctx, c.Storage, c.DefaultOrgId)
	if err != nil {
		return nil, err
	}

	err = configureTenants(ctx, &cfg.Tenancy, cfg.Storage.Type, c.Storage)
	if err != nil {
		return nil, err
	}

	c.TenantResolver = &tenancy.Resolver{
		Mode:         c.Tenancy,
		Tenants:      c.Storage,
		Stations:     c.Storage,
		DefaultOrgId: c.DefaultOrgId,
		Clock:        clock.RealClock{},
		CacheTTL:     tenantCacheTTL,
	}
	c.Events = getEventEmitter(&cfg.Events, cfg.Storage.Type, c.Storage, c.TenantResolver)
	c.PKI.ConfigureTenantCAs(c.Storage, c.Events, tenantCADefaultOrg(c.Tenancy, c.DefaultOrgId))
	c.OutboxPurge = getOutboxPurge(evSettings, cfg.Storage.Type)
	c.Connectivity = getConnectivityTracker(connSettings, cfg.Storage.Type, c.Storage, c.Events)
	c.TenantConfig = &tenancy.ConfigProvider{Resolver: c.TenantResolver}
	c.TenantScoper = &tenancy.Scoper{
		Mode:         c.Tenancy,
		Tenants:      c.Storage,
		Resolver:     c.TenantResolver,
		DefaultOrgId: c.DefaultOrgId,
	}
	c.Entitlements = &entitlements.Enforcer{
		Tenants: c.Storage,
		Counter: c.Storage,
		Mode:    c.Tenancy,
	}
	// what is recorded about a charge station (the frames of the message log, the status
	// history) is stored under the org that owns the station when it is recorded
	stationOrgs := getStationOrgs(c.TenantScoper)
	// a status that a connector reports is stored with its history and its event, and so
	// is every change of the connectivity of a station
	c.StatusRecorder = getStatusRecorder(cfg.Storage.Type, c.Storage, c.Events, stationOrgs)
	if c.Connectivity != nil {
		c.Connectivity.History = c.StatusRecorder
	}
	c.StatusHistory = getStatusHistoryRetention(&cfg.StatusHistory, cfg.Storage.Type, c.Storage)

	c.ContractCertValidationService, err = getContractCertValidator(&cfg.ContractCertValidator, httpClient)
	if err != nil {
		return nil, err
	}

	c.ContractCertProviderService, err = getContractCertProvider(&cfg.ContractCertProvider, httpClient)
	if err != nil {
		return nil, err
	}

	// tenant_local gives the CAs of the tenants the validity of the certificates that they
	// sign, before anything uses them
	c.ChargeStationCertProviderService, err = getChargeStationCertProvider(ctx, &cfg.ChargeStationCertProvider, &stationCertDeps{
		storageType:  cfg.Storage.Type,
		engine:       c.Storage,
		httpClient:   httpClient,
		pki:          c.PKI,
		resolver:     c.TenantResolver,
		tenantConfig: c.TenantConfig,
		events:       c.Events,
		orgName:      cfg.Api.OrgName,
	}, false)
	if err != nil {
		return nil, err
	}

	if cfg.usesNats() {
		natsConn, err = getNatsConn(cfg.Nats)
		if err != nil {
			return nil, err
		}
		c.NatsConn = natsConn
	}

	c.JobRunner, err = getJobRunner(ctx, &cfg.Jobs, jobSettings, c.NatsConn, c.Tracer)
	if err != nil {
		return nil, err
	}

	if cfg.relaysEvents() {
		c.EventRelay, err = getEventRelay(ctx, &cfg.Events, evSettings, c.Storage, c.NatsConn, c.Tracer)
		if err != nil {
			return nil, err
		}
	} else if cfg.Events.Enabled && cfg.Storage.Type != "firestore" {
		slog.Warn("the relay of the domain events is disabled: the events stay in the outbox")
	}

	c.MsgEmitter, err = getMsgEmitter(&cfg.Transport, c.Tracer, c.NatsConn)
	if err != nil {
		return nil, err
	}

	c.MsgListener, err = getMsgListener(&cfg.Transport, c.Tracer, c.NatsConn)
	if err != nil {
		return nil, err
	}

	// every OCPP frame is shown to the observers of the tap, whatever the transport: what
	// is sent goes through the one emitter, which is wrapped here before anything gets it
	// (the routers for their answers, the call makers, the sync jobs, OCPI, the command
	// queue), and what is received through the routers, which are wrapped below
	c.MessageLogRecorder = getMessageLogRecorder(recorderSettings, cfg.Storage.Type, c.Storage, stationOrgs)
	// the presence ledger is kept from the frames that the stations send, whether the
	// message log records or not, and from the stations that the gateways report connected
	c.Presence = getPresenceTracker(presenceThrottle, cfg.Storage.Type, c.Storage)
	if c.Presence != nil && c.Connectivity != nil {
		c.Connectivity.Sightings = c.Presence
	}
	c.PresenceRollover = getPresenceRollover(c.Presence, c.Storage)
	c.PresenceRetention = getPresenceRetention(&cfg.Presence, cfg.Storage.Type, c.Storage)
	c.Usage = getUsageService(usageCompletenessLag, &cfg.Presence, cfg.Storage.Type, c.Storage)
	sentObservers, receivedObservers := frameObservers(c.MessageLogRecorder, c.Presence)
	c.MsgEmitter = tap.WrapEmitter(c.MsgEmitter, clock.RealClock{}, sentObservers...)

	c.Commands, c.CommandDispatcher, c.CommandTracker = getCommandService(commandSettings, cfg.Storage.Type, c.Storage, c.Events, c.MsgEmitter)
	if c.CommandDispatcher != nil && c.Connectivity != nil {
		// a station that connects gets its queued commands
		c.Connectivity.OnConnected = c.CommandDispatcher
	}
	// off by default: nothing is read then, no secret either. An upload that a command
	// asked for completes the command
	c.Files, err = getFilesService(ctx, &cfg.Files, tenantData.exportRetention, cfg.Storage.Type, c.Storage, c.PKI.Vault, uploadListener(c.CommandTracker))
	if err != nil {
		return nil, err
	}
	if c.Files != nil && c.Commands != nil {
		// the commands that move a file name it by a reference, which becomes a URL only
		// when the command is sent; the status reports of the uploads settle their files
		hooks := &files.CommandHooks{Files: c.Files}
		c.Commands.Preprocessors = append(c.Commands.Preprocessors, hooks)
		c.CommandDispatcher.Resolvers = append(c.CommandDispatcher.Resolvers, hooks)
		c.CommandTracker.Files = hooks
	}
	// off by default: nothing is read then, no secret either. On, nothing about it stops
	// the manager
	c.LegalArchive, err = getLegalArchive(ctx, &cfg.LegalArchive, cfg.Storage.Type, c.PKI.Vault)
	if err != nil {
		return nil, err
	}
	// nothing runs until the control plane asks for an export or an archive
	c.TenantData, err = getTenantDataService(tenantData, legalArchive, cfg.Storage.Type, c.Storage, c.Files, c.LegalArchive, c.Events, c.TenantResolver)
	if err != nil {
		return nil, err
	}
	// the tokens of the eMSPs of multi-party OCPI: the routers have them authorized, and what
	// looks at the token of a session must know them
	var roaming services.RoamingAuthorizer
	if multiParty != nil {
		c.OcpiTokenSealer, c.OcpiPeer, err = getOcpiPeer(ctx, cfg.Ocpi, multiParty, c.PKI.Vault)
		if err != nil {
			return nil, err
		}
		c.OcpiTokenAuthorizer = &ocpitokens.Authorizer{Client: c.OcpiPeer, Store: c.Storage, Clock: clock.RealClock{},
			TTL: multiParty.authorization.ttl, RealtimeTimeout: multiParty.authorization.realtimeTimeout,
			HubFallback: multiParty.authorization.hubFallback}
		roaming = c.OcpiTokenAuthorizer
	}

	// a transaction that ends is analysed: how long it charged and how long it was idle;
	// while it runs, the time limits that do not count idle time ask how long it has been
	// idle
	analyzer := &rating.Analyzer{
		Transactions: c.Storage,
		MeterValues:  c.Storage,
		Assets:       c.Storage,
		Registry:     c.Storage,
		Tariffs:      c.Storage,
		Defaults:     idleSettings,
		Clock:        clock.RealClock{},
	}
	// the session rules refuse the tokens over their energy limits and stop the sessions
	// that cross them or that run longer than their time limits, through the command queue
	c.SessionRules = getSessionRules(sessionRuleSettings, cfg.Storage.Type, c.Storage, c.Events, c.Commands, analyzer)
	if c.SessionRules != nil {
		c.SessionRules.Roaming = roaming
	}

	// a new transaction is charged with the tariff that applies where and for whom it
	// starts. The fallback price of the tariff service, when there is one, is what a
	// session without a tariff costs.
	tariffSelector := &tariffs.Selector{
		Assets:   c.Storage,
		Registry: c.Storage,
		Tariffs:  c.Storage,
		Groups:   c.Storage,
		Tokens:   c.Storage,
		Tenants:  c.TenantConfig,
		Fallback: tariffSettings.fallback != nil,
		Roaming:  roaming,
	}
	c.TariffDisplay = getTariffDisplay(ocpp201Options, tariffSelector, c.Storage, c.TenantResolver, c.Commands)
	c.TariffDisplay.Roaming = roaming
	// a transaction is rated with its tariff: its cost so far while it runs, its final
	// cost when it ends
	c.Sessions = getSessionService(tariffSettings, c.Storage, analyzer)
	// a transaction whose final cost was worked out gets its CDR, and a job makes the CDRs
	// that are missing; the same generator corrects a CDR when the API asks for it
	c.CdrGenerator, c.CdrSweeper = getCdrGenerator(cdrSettings, cfg.Storage.Type, c.Storage, c.Sessions, c.Events, c.TenantResolver, c.TenantConfig)
	if c.CdrGenerator != nil {
		c.CdrGenerator.Roaming = roaming
		c.Sessions.Cdrs = c.CdrGenerator
	}

	if cfg.Ocpp.Ocpp16Enabled {
		c.Ocpp16Handler = ocpp16.NewRouter(c.MsgEmitter,
			clock.RealClock{},
			c.Storage,
			c.Events,
			c.TenantResolver,
			c.TenantConfig,
			c.ContractCertValidationService,
			c.ChargeStationCertProviderService,
			c.ContractCertProviderService,
			heartbeatInterval,
			schemas.OcppSchemas,
			commandObserver(c.CommandDispatcher),
			commandTracker(c.CommandTracker),
			tariffSelector,
			analyzer,
			c.Sessions,
			c.SessionRules,
			c.StatusRecorder,
			commandEnqueuer(c.Commands),
			roaming)
		c.Ocpp16Handler = tap.WrapHandler(c.Ocpp16Handler, transport.OcppVersion16, clock.RealClock{}, receivedObservers...)
	}
	if cfg.Ocpp.Ocpp201Enabled {
		c.Ocpp201Handler = ocpp201.NewRouter(c.MsgEmitter,
			clock.RealClock{},
			c.Storage,
			c.TenantResolver,
			c.TenantConfig,
			c.ContractCertValidationService,
			c.ChargeStationCertProviderService,
			c.ContractCertProviderService,
			heartbeatInterval,
			schemas.OcppSchemas,
			commandObserver(c.CommandDispatcher),
			tariffSelector,
			analyzer,
			c.Sessions,
			c.StatusRecorder,
			c.Events,
			c.SessionRules,
			getCostUpdates(ocpp201Options, c.Commands, c.Storage),
			getBaseReports(ocpp201Options, c.Commands, c.Storage, c.TenantResolver),
			c.TariffDisplay,
			commandTracker201(c.CommandTracker),
			nil, // no vendor routes of DataTransfer
			nil,
			roaming)
		c.Ocpp201Handler = tap.WrapHandler(c.Ocpp201Handler, transport.OcppVersion201, clock.RealClock{}, receivedObservers...)
	}

	if cfg.Ocpi != nil {
		c.OcpiMode = cfg.Ocpi.Mode
		if multiParty == nil {
			c.OcpiApi, err = getOcpiApi(cfg.Ocpi, c.Storage, httpClient, c.DefaultOrgId)
		} else {
			c.OcpiCpo = multiParty.cpo
			c.OcpiConnections = getOcpiConnections(c, cfg.Ocpi)
			c.OcpiLocations = &render.LocationRenderer{Assets: c.Storage, Index: c.Storage, Status: c.Storage, Stations: c.Storage,
				Tariffs: &tariffs.Selector{Tariffs: c.Storage, Tenants: render.TenantConfigs{Tenants: c.Storage}}, Clock: clock.RealClock{}}
			if multiParty.push != nil {
				getOcpiPush(c, multiParty)
			}
			multiParty.commands.ResponseTimeout = commandSettings.ResponseTimeout
			c.OcpiHubs = &hubs.Parties{Client: c.OcpiPeer, Connections: c.Storage, Tenants: c.Storage, Clock: clock.RealClock{}}
			c.OcpiCommands = &ocpicommands.Service{Store: c.Storage, Queue: c.Commands, Client: c.OcpiPeer, Hubs: c.OcpiHubs,
				Clock: clock.RealClock{}, Config: multiParty.commands}
			c.CommandDispatcher.AfterCompletion = append(c.CommandDispatcher.AfterCompletion, c.OcpiCommands)
			c.CommandDispatcher.AfterSweep = append(c.CommandDispatcher.AfterSweep, c.OcpiCommands)
			c.OcpiTokenPuller = &ocpitokens.Puller{Client: c.OcpiPeer, Tokens: c.Storage, Connections: c.Storage, Parties: c.Storage,
				Tenants: c.Storage, Clock: clock.RealClock{}, Interval: multiParty.authorization.tokenPullInterval}
			c.OcpiSyncers = append(c.OcpiSyncers, c.OcpiTokenPuller, c.OcpiHubs)
			// the short list of the parties of a hub does not wait for that of its tokens
			c.OcpiConnections.OnConnected = append(c.OcpiConnections.OnConnected,
				connections.ConnectedHook{Module: string(v221.ModuleHubClientInfo), Direction: store.OcpiSyncPull, Run: c.OcpiHubs.OnConnected},
				connections.ConnectedHook{Module: string(v221.ModuleTokens), Direction: store.OcpiSyncPull, Run: c.OcpiTokenPuller.OnConnected})
		}
		if err != nil {
			return nil, err
		}
	}

	return
}

// tenantCADefaultOrg returns the org that gets a tenant CA without a tenant record: the
// default org of a manager that runs for one tenant, and none where the tenants are
// provisioned.
func tenantCADefaultOrg(mode tenancy.Mode, defaultOrgId string) string {
	if mode == tenancy.ModeMulti {
		return ""
	}
	return defaultOrgId
}

// getEventEmitter creates what business code gives its domain events to: the outbox of
// the storage, with the org of an event's charge station given by the tenant resolver.
// Events are off when they are disabled and with Firestore storage, which has no outbox.
func getEventEmitter(cfg *EventsConfig, storageType string, engine store.Engine, orgs events.OrgResolver) events.Emitter {
	if !cfg.Enabled {
		slog.Info("domain events disabled")
		return events.NopEmitter{}
	}
	if storageType == "firestore" {
		slog.Warn("domain events disabled: the firestore storage has no outbox")
		return events.NopEmitter{}
	}
	return &events.OutboxEmitter{
		Store:   engine,
		Orgs:    orgs,
		Clock:   clock.RealClock{},
		Product: events.Product,
	}
}

// getOcpiConnections makes the service of the OCPI connections of multi-party OCPI. Its
// events go to the outbox with the change of the connection; none are written when the
// domain events are disabled.
func getOcpiConnections(c *Config, o *OcpiConfig) *connections.Service {
	var builder connections.EventBuilder
	if emitter, ok := c.Events.(*events.OutboxEmitter); ok {
		builder = emitter
	}
	return &connections.Service{
		Tenants: c.Storage, Parties: c.Storage, Connections: c.Storage, Pushes: c.Storage, Tokens: c.Storage, Tx: c.Storage,
		Events: builder, Peer: c.OcpiPeer, Sealer: c.OcpiTokenSealer, Clock: clock.RealClock{},
		Config: connections.Config{PublicURLTemplate: c.OcpiCpo.PublicURLTemplate, InternalHostSuffix: o.Peer.InternalHostSuffix},
	}
}

// getOcpiPush makes the push worker of multi-party OCPI, the enqueuer of its pushes with
// the projector of the sessions and the CDRs, and the syncers of the modules that are
// pushed.
func getOcpiPush(c *Config, settings *ocpiSettings) {
	p := settings.push
	renderers := map[v221.ModuleID]push.Renderer{
		v221.ModuleLocations: &push.LocationsRenderer{Assets: c.Storage, Locations: c.OcpiLocations, Pushes: c.Storage, Retry: p.retry},
		v221.ModuleSessions:  &push.SessionsRenderer{Sessions: c.Storage, Clock: clock.RealClock{}, Retry: p.retry},
		// a CDR is never given up on while the peer can be reached
		v221.ModuleCdrs:    &push.CdrsRenderer{Cdrs: c.Storage, Clock: clock.RealClock{}, Retry: push.RetryPolicy{SyncFailedAfter: p.retry.SyncFailedAfter}},
		v221.ModuleTariffs: &push.TariffsRenderer{Tariffs: c.Storage, Retry: p.retry},
		v221.ModuleCommands: &push.CommandsRenderer{Commands: c.Storage, Tx: c.Storage, Client: c.OcpiPeer, Clock: clock.RealClock{},
			Retry: push.RetryPolicy{MaxAge: settings.callbackMaxAge, SyncFailedAfter: p.retry.SyncFailedAfter, Answer: true}},
	}
	c.OcpiPushWorker = &push.Worker{
		Pushes: c.Storage, Connections: c.Storage, Parties: c.Storage, Tenants: c.Storage,
		Client: c.OcpiPeer, Renderers: renderers, Authorizations: c.Storage, Commands: c.Storage,
		Events: c.Events, Clock: clock.RealClock{}, Config: p.worker,
	}
	projector := &ocpisessions.Projector{
		Tx: c.Storage, Tenants: c.Storage, Transactions: c.Storage, Assets: c.Storage, Parties: c.Storage, Cdrs: c.Storage,
		Sessions: c.Storage, OcpiCdrs: c.Storage, Pushes: c.Storage, Tariffs: c.Storage,
		Attributor: &ocpisessions.Attributor{Sessions: c.Storage, Connections: c.Storage, Tokens: c.OcpiTokenAuthorizer},
		Clock:      clock.RealClock{}, Config: settings.sessions,
	}
	if c.Sessions != nil {
		projector.Rater = c.Sessions
	}
	c.OcpiPushEnqueuer = &push.Enqueuer{Pushes: c.Storage, Connections: c.Storage, Index: c.Storage, Assets: c.Storage,
		Clock: clock.RealClock{}, Sessions: projector, Tariffs: c.OcpiLocations.Tariffs, Events: c.Events}
	c.OcpiPushConsumer = p.consumer
	c.OcpiSyncers = []push.Syncer{
		&push.LocationSyncer{Assets: c.Storage, Index: c.Storage, Pushes: c.Storage},
		&push.CdrSyncer{Cdrs: c.Storage, Pushes: c.Storage},
		&push.TariffSyncer{Tariffs: c.Storage, Pushes: c.Storage},
	}
}

func getOcpiApi(o *OcpiConfig, engine store.Engine, httpClient *http.Client, defaultOrgId string) (ocpi.Api, error) {
	api := ocpi.NewOCPI(engine, httpClient, o.CountryCode, o.PartyId, defaultOrgId)
	api.SetExternalUrl(o.ExternalURL)
	return api, nil
}

func getHttpClient(keylogFile string) (*http.Client, error) {
	var httpTransport http.RoundTripper

	if keylogFile != "" {
		slog.Warn("***** TLS key logging enabled *****")

		//#nosec G304 - only files specified by the person running the application will be used
		keyLog, err := os.OpenFile(keylogFile, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0600)
		if err != nil {
			return nil, fmt.Errorf("opening key log file: %v", err)
		}

		baseTransport := http.DefaultTransport.(*http.Transport).Clone()
		baseTransport.TLSClientConfig = &tls.Config{
			KeyLogWriter: keyLog,
			MinVersion:   tls.VersionTLS12,
		}

		httpTransport = otelhttp.NewTransport(baseTransport)
	} else {
		httpTransport = otelhttp.NewTransport(http.DefaultTransport)
	}

	return &http.Client{Transport: httpTransport}, nil
}

func getStorage(ctx context.Context, cfg *StorageConfig, messageLog *MessageLogConfig) (engine store.Engine, err error) {
	switch cfg.Type {
	case "firestore":
		engine, err = firestore.NewStore(ctx, cfg.FirestoreStorage.ProjectId, clock.RealClock{})
		if err != nil {
			return nil, fmt.Errorf("create firestore storage: %w", err)
		}
	case "postgres":
		// Import added at the top of the file
		connStr := fmt.Sprintf(
			"host=%s port=%d user=%s password=%s dbname=%s sslmode=%s",
			cfg.PostgresStorage.Host,
			cfg.PostgresStorage.Port,
			cfg.PostgresStorage.User,
			cfg.PostgresStorage.Password,
			cfg.PostgresStorage.Database,
			cfg.PostgresStorage.SSLMode,
		)

		// Run migrations if configured
		if cfg.PostgresStorage.RunMigrations {
			// Build postgres:// URL for migrations (golang-migrate format)
			migrateConnStr := fmt.Sprintf(
				"postgres://%s:%s@%s:%d/%s?sslmode=%s",
				cfg.PostgresStorage.User,
				cfg.PostgresStorage.Password,
				cfg.PostgresStorage.Host,
				cfg.PostgresStorage.Port,
				cfg.PostgresStorage.Database,
				cfg.PostgresStorage.SSLMode,
			)
			slog.Info("running database migrations", "migrations_path", cfg.PostgresStorage.MigrationsPath)
			if err := postgres.RunMigrations(migrateConnStr, cfg.PostgresStorage.MigrationsPath); err != nil {
				return nil, fmt.Errorf("failed to run migrations: %w", err)
			}
			slog.Info("database migrations completed successfully")
		}

		// Build read-only connection string if configured
		if cfg.PostgresReadOnlyStorage != nil && cfg.PostgresReadOnlyStorage.Host != "" {
			readHost := cfg.PostgresReadOnlyStorage.Host
			readPort := cfg.PostgresReadOnlyStorage.Port
			if readPort == 0 {
				readPort = cfg.PostgresStorage.Port // Default to primary port
			}

			readConnStr := fmt.Sprintf(
				"host=%s port=%d user=%s password=%s dbname=%s sslmode=%s",
				readHost,
				readPort,
				cfg.PostgresStorage.User,
				cfg.PostgresStorage.Password,
				cfg.PostgresStorage.Database,
				cfg.PostgresStorage.SSLMode,
			)

			slog.Info("read replica configured",
				"read_host", readHost,
				"read_port", readPort)

			engine, err = postgres.NewStore(ctx, connStr, readConnStr)
		} else {
			engine, err = postgres.NewStore(ctx, connStr)
		}

		if err != nil {
			return nil, fmt.Errorf("create postgres storage: %w", err)
		}
	case "in_memory":
		engine = inmemory.NewStore(clock.RealClock{}, inmemory.WithMessageLogCapacity(messageLog.MemoryCapacity))
	default:
		return nil, fmt.Errorf("unknown storage type: %s", cfg.Type)
	}

	return
}

func getContractCertValidator(cfg *ContractCertValidatorConfig, httpClient *http.Client) (contractCertValidator services.CertificateValidationService, err error) {
	switch cfg.Type {
	case "ocsp":
		var rootCertificateProvider services.RootCertificateProviderService
		rootCertificateProvider, err = getRootCertProvider(&cfg.Ocsp.RootCertProvider, httpClient)
		if err != nil {
			return nil, fmt.Errorf("create root certificate provider: %w", err)
		}

		contractCertValidator, err = &services.OnlineCertificateValidationService{
			RootCertificateProvider: rootCertificateProvider,
			MaxOCSPAttempts:         cfg.Ocsp.MaxAttempts,
			HttpClient:              httpClient,
		}, nil
	default:
		return nil, fmt.Errorf("unknown contract certificate validator type: %s", cfg.Type)
	}

	return
}

func getRootCertProvider(cfg *RootCertProviderConfig, httpClient *http.Client) (rootCertificateProvider services.RootCertificateProviderService, err error) {
	switch cfg.Type {
	case "file":
		rootCertificateProvider = services.FileRootCertificateProviderService{
			FilePaths: cfg.File.FileNames,
		}
	case "opcp":
		ttl := 24 * time.Hour

		if cfg.Opcp.Ttl != "" {
			ttl, err = time.ParseDuration(cfg.Opcp.Ttl)
			if err != nil {
				return nil, fmt.Errorf("failed to parse root certificate provider TTL: %w", err)
			}
		}

		httpTokenService, err := getHttpTokenService(&cfg.Opcp.HttpAuth, httpClient)
		if err != nil {
			return nil, fmt.Errorf("create http auth service: %w", err)
		}

		rootCertificateProvider = services.NewCachingRootCertificateProviderService(
			services.OpcpRootCertificateProviderService{
				BaseURL:      cfg.Opcp.Url,
				TokenService: httpTokenService,
				HttpClient:   httpClient,
			}, ttl, clock.RealClock{})
	case "composite":
		providers := make([]services.RootCertificateProviderService, len(cfg.Composite.Providers))
		for index, providerCfg := range cfg.Composite.Providers {
			providerCfg := providerCfg
			providers[index], err = getRootCertProvider(&providerCfg, httpClient)
			if err != nil {
				return nil, fmt.Errorf("creating composite root certificate provider %d: %v", index, err)
			}
		}

		rootCertificateProvider = services.CompositeRootCertificateProviderService{
			Providers: providers,
		}

	default:
		return nil, fmt.Errorf("unknown root certificate provider type: %s", cfg.Type)
	}

	return
}

func getContractCertProvider(cfg *ContractCertProviderConfig, httpClient *http.Client) (evCertificateProvider services.ContractCertificateProvider, err error) {
	switch cfg.Type {
	case "opcp":
		httpTokenService, err := getHttpTokenService(&cfg.Opcp.HttpAuth, httpClient)
		if err != nil {
			return nil, fmt.Errorf("create http auth service: %w", err)
		}

		evCertificateProvider = &services.OpcpContractCertificateProvider{
			BaseURL:          cfg.Opcp.Url,
			HttpTokenService: httpTokenService,
			HttpClient:       httpClient,
		}
	case "default":
		evCertificateProvider = &services.DefaultContractCertificateProvider{}
	default:
		return nil, fmt.Errorf("unknown contract certificate provider type: %s", cfg.Type)
	}

	return
}

// stationCertDeps is what the charge station certificate providers are created with.
type stationCertDeps struct {
	storageType string
	engine      store.Engine
	httpClient  *http.Client
	// what tenant_local signs with, and checks a request against
	pki          *PKI
	resolver     *tenancy.Resolver
	tenantConfig *tenancy.ConfigProvider
	events       events.Emitter
	// orgName is [api] org_name: the organization of the certificates of the charge
	// stations whose tenant accepts no names of its own
	orgName string
}

// getChargeStationCertProvider creates the charge station certificate provider of cfg.
// v2g is true for the provider of the V2G certificates of "delegating".
func getChargeStationCertProvider(ctx context.Context, cfg *ChargeStationCertProviderConfig, deps *stationCertDeps, v2g bool) (chargeStationCertProvider services.ChargeStationCertificateProvider, err error) {
	engine, httpClient := deps.engine, deps.httpClient
	switch cfg.Type {
	case "opcp":
		httpTokenService, err := getHttpTokenService(&cfg.Opcp.HttpAuth, httpClient)
		if err != nil {
			return nil, fmt.Errorf("create http auth service: %w", err)
		}

		chargeStationCertProvider = &services.OpcpChargeStationCertificateProvider{
			BaseURL:          cfg.Opcp.Url,
			ISOVersion:       services.ISO15118V2,
			HttpTokenService: httpTokenService,
			HttpClient:       httpClient,
		}
	case "local":
		certificateSource, err := getLocalSource(cfg.Local.CertificateSource)
		if err != nil {
			return nil, fmt.Errorf("create local source: %w", err)
		}
		privateKeySource, err := getLocalSource(cfg.Local.PrivateKeySource)
		if err != nil {
			return nil, fmt.Errorf("create private key source: %w", err)
		}

		chargeStationCertProvider = &services.LocalChargeStationCertificateProvider{
			Store:             engine,
			Orgs:              deps.resolver,
			CertificateReader: certificateSource,
			PrivateKeyReader:  privateKeySource,
		}
	case "delegating":
		var v2gChargeStationCertProvider services.ChargeStationCertificateProvider
		v2gChargeStationCertProvider, err = getChargeStationCertProvider(ctx, cfg.Delegating.V2G, deps, true)
		if err != nil {
			return
		}
		var csoChargeStationCertProvider services.ChargeStationCertificateProvider
		csoChargeStationCertProvider, err = getChargeStationCertProvider(ctx, cfg.Delegating.CSO, deps, v2g)
		if err != nil {
			return
		}

		chargeStationCertProvider = &services.DelegatingChargeStationCertificateProvider{
			V2GChargeStationCertificateProvider: v2gChargeStationCertProvider,
			CSOChargeStationCertificateProvider: csoChargeStationCertProvider,
		}
	case "tenant_local":
		if v2g {
			return nil, errors.New(`charge station certificate provider "tenant_local" signs the certificates of the charge stations only: it cannot be the v2g provider of "delegating"`)
		}
		chargeStationCertProvider, err = getTenantLocalProvider(cfg.TenantLocal, deps)
		if err != nil {
			return nil, err
		}
	case "default":
		chargeStationCertProvider = &services.DefaultChargeStationCertificateProvider{}
	default:
		return nil, fmt.Errorf("unknown charge station certificate provider type: %s", cfg.Type)
	}

	return
}

// defaultTenantLocalValidity is the validity of the certificates that tenant_local signs
// when its section does not name one.
const defaultTenantLocalValidity = "8760h"

// getTenantLocalProvider creates the tenant_local provider, which signs the certificates
// of the charge stations with the CAs of the tenants, and gives these CAs the validity of
// the certificates that they sign. What it needs must be configured, or the manager does
// not start: a storage that keeps the station PKI and a key backend that creates the keys
// of the tenant CAs. Vault is not asked: a Vault that cannot be reached makes the
// certificate requests fail, not the start.
func getTenantLocalProvider(cfg *TenantLocalChargeStationCertProviderConfig, deps *stationCertDeps) (services.ChargeStationCertificateProvider, error) {
	if deps.storageType == "firestore" {
		return nil, errors.New(`charge station certificate provider "tenant_local" needs a storage that keeps the station PKI: the firestore storage keeps none`)
	}
	if !deps.pki.Keys.CanCreateSigningKeys() {
		return nil, errors.New(`charge station certificate provider "tenant_local" needs a key backend that creates the keys of the tenant CAs: ` +
			`[pki] key_backend "vault-transit" with a [vault] address, or "file" for development`)
	}
	validity, err := tenantLocalValidity(cfg, deps.pki)
	if err != nil {
		return nil, err
	}
	deps.pki.Provisioner.Config.LeafValidity = validity

	var fallbackOrgNames []string
	if deps.orgName != "" {
		fallbackOrgNames = []string{deps.orgName}
	}
	return &services.TenantLocalChargeStationCertificateProvider{
		Trust:            deps.engine,
		Certs:            deps.engine,
		Tx:               deps.engine,
		Events:           deps.events,
		Stations:         deps.resolver,
		OrgNames:         deps.tenantConfig,
		FallbackOrgNames: fallbackOrgNames,
		CAs:              deps.pki.Provisioner,
		Keys:             deps.pki.Keys,
		Validity:         validity,
		Clock:            clock.RealClock{},
	}, nil
}

// tenantLocalValidity returns how long a certificate that tenant_local signs is valid. It
// must be shorter than the validity of the tenant CAs: a tenant CA outlives every
// certificate that it signs on its first day.
func tenantLocalValidity(cfg *TenantLocalChargeStationCertProviderConfig, p *PKI) (time.Duration, error) {
	value := defaultTenantLocalValidity
	if cfg != nil && cfg.Validity != "" {
		value = cfg.Validity
	}
	validity, err := parsePositiveDuration("charge_station_cert_provider tenant_local validity", value, false)
	if err != nil {
		return 0, err
	}
	if validity >= p.IntermediateValidity {
		return 0, fmt.Errorf("charge_station_cert_provider tenant_local validity (%s) must be shorter than pki intermediate_validity (%s): "+
			"a tenant CA outlives the certificates that it signs", value, p.IntermediateValidity)
	}
	return validity, nil
}

// signingTenantLocal returns the config of the tenant_local provider that signs the
// certificates of the charge stations: the provider itself, or the cso provider of
// "delegating"; nil when another provider signs them.
func signingTenantLocal(cfg *ChargeStationCertProviderConfig) *ChargeStationCertProviderConfig {
	for cfg != nil {
		switch cfg.Type {
		case "tenant_local":
			return cfg
		case "delegating":
			if cfg.Delegating == nil {
				return nil
			}
			cfg = cfg.Delegating.CSO
		default:
			return nil
		}
	}
	return nil
}

func getHttpTokenService(cfg *HttpAuthConfig, httpClient *http.Client) (httpTokenService services.HttpTokenService, err error) {
	switch cfg.Type {
	case "env_token":
		httpTokenService, err = services.NewEnvHttpTokenService(cfg.EnvToken.EnvVar)
	case "fixed_token":
		httpTokenService = services.NewFixedHttpTokenService(cfg.FixedToken.Token)
	case "oauth2_token":
		var clientSecret string
		if cfg.OAuth2Token.ClientSecret != nil {
			clientSecret = *cfg.OAuth2Token.ClientSecret
		} else if cfg.OAuth2Token.ClientSecretEnvVar != nil {
			clientSecret = os.Getenv(*cfg.OAuth2Token.ClientSecretEnvVar)
		} else {
			return nil, fmt.Errorf("client_secret or client_secret_env_var must be provided")
		}
		httpTokenService = services.NewOAuth2HttpTokenService(cfg.OAuth2Token.Url, cfg.OAuth2Token.ClientId, clientSecret, httpClient, clock.RealClock{})
	case "hubject_test_token":
		ttl := 24 * time.Hour
		if cfg.HubjectTestToken.Ttl != "" {
			ttl, err = time.ParseDuration(cfg.HubjectTestToken.Ttl)
			if err != nil {
				return nil, fmt.Errorf("parse hubject test token ttl: %w", err)
			}
		}
		httpTokenService = services.NewCachingHttpTokenService(
			services.NewHubjectTestHttpTokenService(cfg.HubjectTestToken.Url, httpClient), ttl, clock.RealClock{})
	default:
		return nil, fmt.Errorf("unknown http auth service type: %s", cfg.Type)
	}

	return
}

func getLocalSource(cfg *LocalSourceConfig) (source services.LocalSource, err error) {
	switch cfg.Type {
	case "file":
		source = services.FileSource{
			FileName: cfg.File,
		}
	case "google_cloud_secret":
		source = services.GoogleSecretSource{
			SecretName: cfg.GoogleCloudSecret,
		}
	default:
		return nil, fmt.Errorf("unknown local source type: %s", cfg.Type)
	}

	return
}

// getSessionService creates what rates the transactions of the storage: with the tariff
// version that a transaction was given when it started or, for a transaction without a
// tariff, with the fallback price of [tariff_service] when there is one.
func getSessionService(settings tariffServiceSettings, engine store.Engine, analyzer *rating.Analyzer) *sessions.Service {
	return &sessions.Service{
		Rater:        rating.Rater{Rounding: settings.rounding},
		Analyzer:     analyzer,
		Transactions: engine,
		MeterValues:  engine,
		Tariffs:      engine,
		Assets:       engine,
		Registry:     engine,
		Tx:           engine,
		Clock:        clock.RealClock{},
		Fallback:     settings.fallback,
		RunningEvery: settings.runningCostInterval,
	}
}

// getNatsConn opens the connection to NATS that [nats] describes.
func getNatsConn(cfg *NatsConfig) (*nats.Conn, error) {
	connCfg := natstransport.ConnConfig{
		Urls:           cfg.Urls,
		Name:           cfg.Name,
		CredsFile:      cfg.CredsFile,
		NkeySeedFile:   cfg.NkeySeedFile,
		User:           cfg.User,
		Password:       cfg.Password,
		Token:          cfg.Token,
		TlsCaFile:      cfg.TlsCaFile,
		TlsCertFile:    cfg.TlsCertFile,
		TlsKeyFile:     cfg.TlsKeyFile,
		ConnectTimeout: natstransport.DefaultConnectTimeout,
		ReconnectWait:  natstransport.DefaultReconnectWait,
		MaxReconnects:  natstransport.DefaultMaxReconnects,
	}
	if cfg.ConnectTimeout != "" {
		connectTimeout, err := time.ParseDuration(cfg.ConnectTimeout)
		if err != nil {
			return nil, fmt.Errorf("failed to parse nats connect timeout: %w", err)
		}
		if connectTimeout <= 0 {
			return nil, fmt.Errorf("nats connect timeout must be positive: %s", cfg.ConnectTimeout)
		}
		connCfg.ConnectTimeout = connectTimeout
	}
	if cfg.ReconnectWait != "" {
		reconnectWait, err := time.ParseDuration(cfg.ReconnectWait)
		if err != nil {
			return nil, fmt.Errorf("failed to parse nats reconnect wait: %w", err)
		}
		if reconnectWait <= 0 {
			return nil, fmt.Errorf("nats reconnect wait must be positive: %s", cfg.ReconnectWait)
		}
		connCfg.ReconnectWait = reconnectWait
	}
	if cfg.MaxReconnects != nil {
		connCfg.MaxReconnects = *cfg.MaxReconnects
	}

	conn, err := natstransport.Connect(connCfg)
	if err != nil {
		return nil, fmt.Errorf("failed to connect to nats: %w", err)
	}
	return conn, nil
}

// natsTransportSettings returns [transport.nats], which may be left out.
func natsTransportSettings(cfg *TransportConfig) (*NatsTransportConfig, error) {
	settings := cfg.Nats
	if settings == nil {
		settings = &NatsTransportConfig{}
	}
	if settings.SubjectPrefix != "" {
		if err := natstransport.ValidatePrefix(settings.SubjectPrefix); err != nil {
			return nil, fmt.Errorf("transport nats subject_prefix: %w", err)
		}
	}
	return settings, nil
}

func getMsgEmitter(cfg *TransportConfig, tracer oteltrace.Tracer, natsConn *nats.Conn) (transport.Emitter, error) {
	switch cfg.Type {
	case "nats":
		settings, err := natsTransportSettings(cfg)
		if err != nil {
			return nil, err
		}
		return natstransport.NewEmitter(natsConn,
			natstransport.WithSubjectPrefix[natstransport.Emitter](settings.SubjectPrefix),
			natstransport.WithOtelTracer[natstransport.Emitter](tracer)), nil
	case "mqtt":
		var mqttUrls []*url.URL
		for _, urlStr := range cfg.Mqtt.Urls {
			u, err := url.Parse(urlStr)
			if err != nil {
				return nil, fmt.Errorf("failed to parse mqtt url: %w", err)
			}
			mqttUrls = append(mqttUrls, u)
		}

		mqttConnectTimeout, err := time.ParseDuration(cfg.Mqtt.ConnectTimeout)
		if err != nil {
			return nil, fmt.Errorf("failed to parse mqtt connect timeout: %w", err)
		}

		mqttConnectRetryDelay, err := time.ParseDuration(cfg.Mqtt.ConnectRetryDelay)
		if err != nil {
			return nil, fmt.Errorf("failed to parse mqtt connect retry delay: %w", err)
		}

		mqttKeepAliveInterval, err := time.ParseDuration(cfg.Mqtt.KeepAliveInterval)
		if err != nil {
			return nil, fmt.Errorf("failed to parse mqtt keep alive interval: %w", err)
		}

		mqttEmitter := mqtt2.NewEmitter(
			mqtt2.WithMqttBrokerUrls[mqtt2.Emitter](mqttUrls),
			mqtt2.WithMqttPrefix[mqtt2.Emitter](cfg.Mqtt.Prefix),
			mqtt2.WithMqttConnectSettings[mqtt2.Emitter](mqttConnectTimeout, mqttConnectRetryDelay, mqttKeepAliveInterval),
			mqtt2.WithOtelTracer[mqtt2.Emitter](tracer))

		return mqttEmitter, nil
	default:
		return nil, fmt.Errorf("unknown transport type: %s", cfg.Type)
	}
}

func getMsgListener(cfg *TransportConfig, tracer oteltrace.Tracer, natsConn *nats.Conn) (transport.Listener, error) {
	switch cfg.Type {
	case "nats":
		settings, err := natsTransportSettings(cfg)
		if err != nil {
			return nil, err
		}
		return natstransport.NewListener(natsConn,
			natstransport.WithSubjectPrefix[natstransport.Listener](settings.SubjectPrefix),
			natstransport.WithQueueGroup(settings.QueueGroup),
			natstransport.WithWorkers(settings.Workers),
			natstransport.WithOtelTracer[natstransport.Listener](tracer)), nil
	case "mqtt":
		var mqttUrls []*url.URL
		for _, urlStr := range cfg.Mqtt.Urls {
			u, err := url.Parse(urlStr)
			if err != nil {
				return nil, fmt.Errorf("failed to parse mqtt url: %w", err)
			}
			mqttUrls = append(mqttUrls, u)
		}

		mqttConnectTimeout, err := time.ParseDuration(cfg.Mqtt.ConnectTimeout)
		if err != nil {
			return nil, fmt.Errorf("failed to parse mqtt connect timeout: %w", err)
		}

		mqttConnectRetryDelay, err := time.ParseDuration(cfg.Mqtt.ConnectRetryDelay)
		if err != nil {
			return nil, fmt.Errorf("failed to parse mqtt connect retry delay: %w", err)
		}

		mqttKeepAliveInterval, err := time.ParseDuration(cfg.Mqtt.KeepAliveInterval)
		if err != nil {
			return nil, fmt.Errorf("failed to parse mqtt keep alive interval: %w", err)
		}

		opts := []mqtt2.Opt[mqtt2.Listener]{
			mqtt2.WithMqttBrokerUrls[mqtt2.Listener](mqttUrls),
			mqtt2.WithMqttPrefix[mqtt2.Listener](cfg.Mqtt.Prefix),
			mqtt2.WithMqttConnectSettings[mqtt2.Listener](mqttConnectTimeout, mqttConnectRetryDelay, mqttKeepAliveInterval),
			mqtt2.WithMqttGroup[mqtt2.Listener](cfg.Mqtt.Group),
			mqtt2.WithOtelTracer[mqtt2.Listener](tracer),
		}

		return mqtt2.NewListener(opts...), nil
	default:
		return nil, fmt.Errorf("unknown transport type: %s", cfg.Type)
	}
}

func getTracerProvider(ctx context.Context, collectorAddr string) (*trace.TracerProvider, error) {
	var err error
	var res *resource.Resource
	var traceExporter trace.SpanExporter

	if collectorAddr != "" {
		res, err = resource.New(ctx,
			resource.WithDetectors(gcp.NewDetector()),
			resource.WithTelemetrySDK(),
			resource.WithAttributes(
				// the service name used to display traces in backends
				semconv.ServiceName("maeve-csms-manager"),
			),
		)
		if err != nil {
			return nil, fmt.Errorf("failed to create resource: %w", err)
		}

		// Note the use of insecure transport here. TLS is recommended in production.
		conn, err := grpc.NewClient(collectorAddr,
			grpc.WithTransportCredentials(insecure.NewCredentials()),
		)
		if err != nil {
			return nil, fmt.Errorf("failed to create gRPC connection to collector: %w", err)
		}

		// Set up a trace exporter
		traceExporter, err = otlptracegrpc.New(ctx, otlptracegrpc.WithGRPCConn(conn))
		if err != nil {
			return nil, fmt.Errorf("failed to create trace exporter: %w", err)
		}
	} else {
		res, err = resource.New(ctx)
		if err != nil {
			return nil, fmt.Errorf("failed to create resource: %w", err)
		}

		traceExporter, err = slogtrace.New()
		if err != nil {
			return nil, err
		}
	}

	// Register the trace exporter with a TracerProvider, using a batch
	// span processor to aggregate spans before export.
	bsp := trace.NewBatchSpanProcessor(traceExporter)
	tracerProvider := trace.NewTracerProvider(
		trace.WithSampler(trace.AlwaysSample()),
		trace.WithResource(res),
		trace.WithSpanProcessor(bsp),
	)
	otel.SetTracerProvider(tracerProvider)

	// set global propagator to tracecontext (the default is no-op).
	otel.SetTextMapPropagator(propagation.TraceContext{})

	return tracerProvider, nil
}
