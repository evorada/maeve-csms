// SPDX-License-Identifier: Apache-2.0

package cmd

import (
	"context"
	"crypto/tls"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/spf13/cobra"
	"github.com/thoughtworks/maeve-csms/manager/config"
	"github.com/thoughtworks/maeve-csms/manager/controlplane"
	"github.com/thoughtworks/maeve-csms/manager/events"
	"github.com/thoughtworks/maeve-csms/manager/jobs"
	"github.com/thoughtworks/maeve-csms/manager/msglog"
	"github.com/thoughtworks/maeve-csms/manager/ocpi"
	"github.com/thoughtworks/maeve-csms/manager/ocpi/cpo"
	"github.com/thoughtworks/maeve-csms/manager/ocpi/push"
	"github.com/thoughtworks/maeve-csms/manager/pki"
	"github.com/thoughtworks/maeve-csms/manager/presence"
	"github.com/thoughtworks/maeve-csms/manager/server"
	"github.com/thoughtworks/maeve-csms/manager/sync"
	"github.com/thoughtworks/maeve-csms/manager/tenancy"
	"github.com/thoughtworks/maeve-csms/manager/transport"
	natstransport "github.com/thoughtworks/maeve-csms/manager/transport/nats"
	"golang.org/x/exp/slog"
	"k8s.io/utils/clock"
)

var (
	configFile string
)

// natsDrainTimeout bounds the wait for the NATS connection to send what is pending
// when the manager stops.
const natsDrainTimeout = 10 * time.Second

// jobsStopTimeout bounds the wait for the background jobs to return when the manager
// stops.
const jobsStopTimeout = 10 * time.Second

// messageLogCloseTimeout bounds the wait for the frames that are still buffered to be
// written to the message log when the manager stops.
const messageLogCloseTimeout = 5 * time.Second

// tenantCAStopTimeout bounds the wait for the tenant CAs that are being created in the
// background when the manager stops. One that is not finished then is created by the
// next request for it, with the same key.
const tenantCAStopTimeout = 10 * time.Second

// presenceCloseTimeout bounds the wait for the sightings that are still buffered to be
// written to the presence ledger when the manager stops.
const presenceCloseTimeout = 5 * time.Second

// serveCmd represents the serve command
var serveCmd = &cobra.Command{
	Use:   "serve",
	Short: "Start the server",
	Long: `Starts the server which will subscribe to messages from
the gateway and send appropriate responses.`,
	RunE: func(cmd *cobra.Command, args []string) error {
		// cancelled when the manager stops (and when the command returns): stops the background jobs
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		cfg := config.DefaultConfig
		if configFile != "" {
			err := cfg.LoadFromFile(configFile)
			if err != nil {
				return err
			}
		}

		settings, err := config.Configure(context.Background(), &cfg)
		if err != nil {
			return err
		}
		defer func() {
			err := settings.TracerProvider.Shutdown(context.Background())
			if err != nil {
				slog.Warn("shutting down tracer provider", "error", err)
			}
		}()

		// the files of [api.internal_tls] are read before anything listens: one that
		// cannot be used stops the manager here
		var internalTLS *tls.Config
		if settings.Api.InternalTLS != nil {
			internalTLS, err = server.NewInternalTLSConfig(*settings.Api.InternalTLS)
			if err != nil {
				return err
			}
			slog.Info("the internal listener uses TLS: the internal API answers only a client certificate of the gateway",
				"gateway_client_names", settings.Api.InternalTLS.GatewayClientNames)
		}

		// what creates the CA of a tenant in the background as soon as the tenant needs
		// one; nil, which asks for nothing, when the manager does not create them
		tenantCAs := tenantCAProvisioner(settings)
		if settings.OcpiTokenPuller != nil {
			settings.OcpiTokenPuller.Background = ctx
		}
		if settings.OcpiHubs != nil {
			settings.OcpiHubs.Background = ctx
		}
		apiDeps := server.ApiDeps{
			Engine:       settings.Storage,
			Ocpi:         settings.OcpiApi,
			Verifier:     settings.AuthVerifier,
			Scoper:       settings.TenantScoper,
			Entitlements: settings.Entitlements,
			Events:       settings.Events,
			Commands:     settings.Commands,
			Cdrs:         settings.CdrGenerator,
			SessionRules: settings.SessionRules,
			Files:        settings.Files,
			TariffSync:   settings.TariffDisplay,
			Connections:  settings.OcpiConnections,
			Syncers:      settings.OcpiSyncers,

			SessionLimitStackLevel: settings.SessionLimitStackLevel,
		}
		if settings.TenantData != nil {
			// the manifest of an export names the version that the control plane names
			settings.TenantData.Version = controlplane.ManagerVersion()
		}
		internalDeps := server.InternalDeps{
			Resolver:       settings.TenantResolver,
			Engine:         settings.Storage,
			Verifier:       settings.AuthVerifier,
			Scoper:         settings.TenantScoper,
			Settings:       settings.Api,
			CSCertProvider: settings.ChargeStationCertProviderService,
			DefaultOrgId:   settings.DefaultOrgId,
			Events:         settings.Events,
			Entitlements:   settings.Entitlements,
			Commands:       settings.Commands,
			Usage:          settings.Usage,
			TenantData:     settings.TenantData,
			TariffSync:     settings.TariffDisplay,
		}
		if tenantCAs != nil {
			apiDeps.TenantCAs = tenantCAs
			internalDeps.TenantCAs = tenantCAs
		}

		apiServer := server.New("api", cfg.Api.Addr, nil, server.NewApiHandler(apiDeps))
		internalServer := server.New("internal", cfg.Api.InternalAddr, internalTLS, server.NewInternalHandler(internalDeps))
		// the file endpoints of the charge stations listen also while the file service
		// waits for a secret: they answer 503 meanwhile
		var filesServer *server.Server
		if settings.Files != nil && cfg.Files.HttpAddr != "" {
			filesServer = server.New("files", cfg.Files.HttpAddr, nil, server.NewFilesHandler(settings.Files))
		}

		ocpp16Handler, ocpp201Handler, connectionEventHandler := stationHandlers(settings)

		// the frames that are observed from now on are written to the message log, in the
		// background; it is closed after everything that sends or handles frames has
		// stopped
		if settings.MessageLogRecorder != nil {
			go settings.MessageLogRecorder.Run(context.Background())
		}
		// and so are the sightings of the stations to the presence ledger
		if settings.Presence != nil {
			go settings.Presence.Run(context.Background())
		}
		// the login to Vault (when the manager has one) is kept alive until the manager
		// stops. A Vault that cannot be reached is logged and tried again: only the keys in
		// Vault cannot be used meanwhile
		if settings.PKI != nil && settings.PKI.Vault != nil {
			go settings.PKI.Vault.Run(ctx)
		}
		// a file service that could not be made because Vault did not give a secret is
		// tried again until it is made; with the service there, this returns at once
		if settings.Files != nil {
			go settings.Files.Run(ctx)
		}
		// the same for the store of the legal archive, whose access key could not be
		// read: an archive that is asked for meanwhile waits
		if settings.LegalArchive != nil {
			go settings.LegalArchive.Run(ctx)
		}

		// the CAs of the tenants that are asked for are created in the background until
		// the manager stops
		tenantCAsDone := make(chan struct{})
		go func() {
			defer close(tenantCAsDone)
			tenantCAs.Run(ctx)
		}()

		jobList := backgroundJobs(settings)
		jobsDone := make(chan struct{})
		go func() {
			defer close(jobsDone)
			pushDone := runOcpiPush(ctx, settings, &cfg.Events)
			if err := settings.JobRunner.Run(ctx, jobList); err != nil {
				slog.Error("running background jobs", "err", err)
			}
			<-pushDone
		}()

		// one slot for each sender below, so that none of them blocks when more than one fails
		errCh := make(chan error, 7)
		apiServer.Start(errCh)
		internalServer.Start(errCh)
		if filesServer != nil {
			filesServer.Start(errCh)
		}
		var ocpp16Connection transport.Connection
		if ocpp16Handler != nil {
			ocpp16Connection, err = settings.MsgListener.Connect(context.Background(), transport.OcppVersion16, nil, ocpp16Handler)
			if err != nil {
				errCh <- err
			}
		}

		var ocpp201Connection transport.Connection
		if ocpp201Handler != nil {
			ocpp201Connection, err = settings.MsgListener.Connect(context.Background(), transport.OcppVersion201, nil, ocpp201Handler)
			if err != nil {
				errCh <- err
			}
		}

		// the connection events of the gateways, when the transport carries them
		var connectionEvents transport.Connection
		if listener, ok := settings.MsgListener.(transport.ConnectionEventListener); ok && connectionEventHandler != nil {
			connectionEvents, err = listener.ListenConnectionEvents(context.Background(), connectionEventHandler)
			if err != nil {
				errCh <- err
			}
		}

		switch {
		case settings.OcpiApi != nil:
			ocpiServer := server.New("ocpi", cfg.Ocpi.Addr, nil, server.NewOcpiHandler(settings.Storage, clock.RealClock{}, settings.OcpiApi, settings.MsgEmitter,
				ocpi.WithCommands(settings.Commands, settings.TenantResolver),
				ocpi.WithSessionRules(settings.SessionRules, settings.TenantResolver)))
			ocpiServer.Start(errCh)
		case settings.OcpiMode == config.OcpiModeMultiParty:
			ocpiServer := server.New("ocpi", cfg.Ocpi.Addr, nil, server.NewOcpiCpoHandler(cpo.NewServer(cpo.Deps{
				Tenants:       settings.Storage,
				Parties:       settings.Storage,
				Connections:   settings.Storage,
				Credentials:   settings.OcpiConnections,
				Locations:     settings.OcpiLocations,
				Assets:        settings.Storage,
				LocationIndex: settings.Storage,
				Sessions:      settings.Storage,
				Cdrs:          settings.Storage,
				Tariffs:       settings.Storage,
				Tokens:        settings.Storage,
				Tx:            settings.Storage,
				Commands:      settings.OcpiCommands,
				Hubs:          settings.OcpiHubs,
				Clock:         clock.RealClock{},
				Config:        settings.OcpiCpo,
			})))
			ocpiServer.Start(errCh)
		}

		// SIGTERM is how Kubernetes stops a pod. Until it arrives, a second signal would be
		// swallowed too, so the handler is removed as soon as the first one is seen: a second
		// signal then ends the process at once.
		signals, stopSignals := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		err = waitForStop(signals, errCh)
		stopSignals()

		if ocpp16Connection != nil {
			err := ocpp16Connection.Disconnect(context.Background())
			if err != nil {
				slog.Warn("disconnecting from broker", "err", err)
			}
		}
		if ocpp201Connection != nil {
			err := ocpp201Connection.Disconnect(context.Background())
			if err != nil {
				slog.Warn("disconnecting from broker", "err", err)
			}
		}
		if connectionEvents != nil {
			err := connectionEvents.Disconnect(context.Background())
			if err != nil {
				slog.Warn("disconnecting the connection events from broker", "err", err)
			}
		}

		// after the listeners: what their handlers published is still sent
		stopJobsAndDrainNats(cancel, jobsDone, settings.NatsConn, jobsStopTimeout, natsDrainTimeout)
		// stopped with the jobs: the tenant CA that was being created is stored or given up
		waitForTenantCAs(tenantCAsDone, tenantCAStopTimeout)
		// after the listeners and the jobs: the frames that they handled and sent are
		// written, and the stations that they sighted are in the presence ledger. The two
		// are closed at the same time, so that the manager does not stop later for it
		presenceClosed := make(chan struct{})
		go func() {
			defer close(presenceClosed)
			closePresence(settings.Presence, presenceCloseTimeout)
		}()
		closeMessageLog(settings.MessageLogRecorder, messageLogCloseTimeout)
		<-presenceClosed

		return err
	},
}

// stationHandlers returns what handles the OCPP messages of the charge stations and the
// connection events of the gateways; a handler is nil when there is nothing to handle.
//
// Every OCPP message is a sign of life of its station (Connectivity is nil when the
// storage does not track connectivity). In front of everything stands the gate of the
// tenants that are being purged: what a charge station of such a tenant still sends is
// dropped before anything handles, records or counts it.
func stationHandlers(settings *config.Config) (ocpp16, ocpp201 transport.MessageHandler, connectionEvents transport.ConnectionEventHandler) {
	gate := tenancy.NewStationGate(settings.TenantResolver)
	wrap := func(handler transport.MessageHandler) transport.MessageHandler {
		if handler == nil {
			return nil
		}
		if settings.Connectivity != nil {
			handler = settings.Connectivity.WrapHandler(handler)
		}
		return gate.WrapHandler(handler)
	}
	if settings.Connectivity != nil {
		connectionEvents = gate.WrapConnectionEvents(settings.Connectivity)
	}
	return wrap(settings.Ocpp16Handler), wrap(settings.Ocpp201Handler), connectionEvents
}

// closeMessageLog has the recorder of the message log (when there is one) write the
// frames that it still holds, and waits for it at most timeout.
func closeMessageLog(recorder *msglog.Recorder, timeout time.Duration) {
	if recorder == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	if err := recorder.Close(ctx); err != nil {
		slog.Warn("the message log did not write its last frames in time", "timeout", timeout, "err", err)
	}
}

// closePresence has the tracker of the presence ledger (when there is one) write the
// sightings that it still holds, and waits for it at most timeout.
func closePresence(tracker *presence.Tracker, timeout time.Duration) {
	if tracker == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	if err := tracker.Close(ctx); err != nil {
		slog.Warn("the presence ledger did not write its last sightings in time", "timeout", timeout, "err", err)
	}
}

// tenantCAProvisioner returns what creates the CAs of the tenants in the background, or
// nil for a manager that does not create them by itself (no station PKI, no key backend
// that creates keys, or [pki] auto_provision turned off).
func tenantCAProvisioner(settings *config.Config) *pki.AutoProvisioner {
	if settings.PKI == nil {
		return nil
	}
	return settings.PKI.AutoProvisioner
}

// waitForTenantCAs waits, at most timeout, until the creation of tenant CAs in the
// background has stopped (done is closed). Whoever calls it has stopped it before.
func waitForTenantCAs(done <-chan struct{}, timeout time.Duration) {
	select {
	case <-done:
	case <-time.After(timeout):
		slog.Warn("the creation of tenant CAs in the background did not stop in time", "timeout", timeout)
	}
}

// waitForStop waits until a server fails (its error is returned) or until signals is
// done because the manager was asked to stop (nil is returned). Either way the caller
// then disconnects the listeners, stops the background jobs, which releases their leases,
// and drains NATS.
func waitForStop(signals context.Context, errCh <-chan error) error {
	select {
	case err := <-errCh:
		return err
	case <-signals.Done():
		slog.Info("stop signal received, shutting down")
		return nil
	}
}

// backgroundJobs returns the periodic jobs of the manager. The connectivity sweep, the
// relay and the purge of the outbox, the sweep and purge of the command queue, the sweep
// of the CDRs, the time limits and purge of the session rules, the maintenance of the
// message log, the prune of the status history, the rollover and prune of the presence
// ledger, the renewal of the tenant CAs, the retention of the files and the pulls of the
// OCPI tokens and of the parties of the OCPI hubs are left out when the storage or the
// configuration has no use for them.
func backgroundJobs(settings *config.Config) []jobs.Job {
	jobList := sync.Jobs(settings.Storage, clock.RealClock{}, settings.Tracer, settings.MsgEmitter,
		settings.SyncInterval, settings.SyncRetryAfter)
	jobList = append(jobList, jobs.ReservationExpiryJob(settings.Storage, settings.ReservationExpiryInterval))
	if settings.Connectivity != nil {
		jobList = append(jobList, settings.Connectivity.SweepJob(settings.ConnectivitySweepInterval))
	}
	// the domain events go from the outbox to JetStream, and are deleted after the
	// retention period
	if settings.EventRelay != nil {
		jobList = append(jobList, settings.EventRelay.Job(settings.EventRelayInterval))
	}
	if settings.OutboxPurge != nil {
		jobList = append(jobList, events.PurgeJob(settings.Storage, clock.RealClock{},
			settings.OutboxPurge.Retention, settings.OutboxPurge.Interval))
	}
	// the commands that expired or got no answer, and those whose send failed
	if settings.CommandDispatcher != nil {
		jobList = append(jobList, settings.CommandDispatcher.SweepJob(), settings.CommandDispatcher.PurgeJob())
	}
	// the CDRs of the ended transactions that have none
	if settings.CdrSweeper != nil {
		jobList = append(jobList, settings.CdrSweeper.Job())
	}
	// the sessions that run longer than their time limits, and the old events of the
	// session rules
	if settings.SessionRules != nil {
		jobList = append(jobList, settings.SessionRules.TimeLimitsJob(), settings.SessionRules.PurgeJob())
	}
	// the partitions of the message log ahead, and the days older than its retention
	if settings.MessageLog != nil {
		jobList = append(jobList, settings.MessageLog.Job())
	}
	// the entries of the status history that are older than its retention
	if settings.StatusHistory != nil {
		jobList = append(jobList, settings.StatusHistory.Job())
	}
	// the rows of a new day for the stations that are connected, and the days of the
	// presence ledger that are older than its retention
	if settings.PresenceRollover != nil {
		jobList = append(jobList, settings.PresenceRollover.Job())
	}
	if settings.PresenceRetention != nil {
		jobList = append(jobList, settings.PresenceRetention.Job())
	}
	// the CAs of the tenants that end soon, that hang below an issuing CA that was
	// replaced or that were revoked; only where the manager can create their keys
	if job, ok := settings.PKI.RotateJob(); ok {
		jobList = append(jobList, job)
	}
	// the uploads of the charge stations that are older than their retention, and the
	// files whose upload never came; only when the file service is on (a run does
	// nothing while the service waits for a secret from Vault)
	if settings.Files != nil {
		jobList = append(jobList, settings.Files.Job())
	}
	// the exports, the legal archives and the purges of the data of a tenant that the
	// control plane asked for. An export is a file of the file service and an archive is
	// written to the legal archive: the job takes only the kinds whose store is there. A
	// purge needs neither, so the job is always there, and a run without a queued job
	// does nothing
	if settings.TenantData != nil {
		jobList = append(jobList, settings.TenantData.Job())
	}
	// the tokens of the eMSPs whose connection was not pulled for the interval, or never
	if settings.OcpiTokenPuller != nil && settings.OcpiTokenPuller.Interval > 0 {
		jobList = append(jobList, settings.OcpiTokenPuller.Job())
	}
	// the parties of the OCPI hubs whose list was not pulled for a day, or never
	if settings.OcpiHubs != nil {
		jobList = append(jobList, settings.OcpiHubs.Job())
	}
	return jobList
}

// runOcpiPush runs the OCPI push worker and the consumer of the events that enqueue its
// pushes until ctx is done; the returned channel is closed when both stopped. Without
// NATS or domain events nothing enqueues the pushes of the changes: the worker still
// sends the pushes of the sync operation of the API.
func runOcpiPush(ctx context.Context, settings *config.Config, eventsCfg *config.EventsConfig) <-chan struct{} {
	done := make(chan struct{})
	if settings.OcpiPushWorker == nil {
		close(done)
		return done
	}
	workerDone := make(chan struct{})
	go func() {
		defer close(workerDone)
		if err := settings.OcpiPushWorker.Run(ctx); err != nil {
			slog.Error("running the ocpi push worker", "err", err)
		}
	}()
	_, noEvents := settings.Events.(events.NopEmitter)
	if settings.NatsConn == nil || noEvents {
		slog.Warn("ocpi push: the changes of the locations are not pushed to the peers: they need NATS and the domain events")
		go func() {
			defer close(done)
			<-workerDone
		}()
		return done
	}
	go func() {
		defer close(done)
		consumeOcpiPushEvents(ctx, settings, eventsCfg)
		<-workerDone
	}()
	return done
}

// consumeOcpiPushEvents hands the events that make pushes to the enqueuer until ctx is
// done. A consumer that cannot be created (the stream is missing) is tried again.
func consumeOcpiPushEvents(ctx context.Context, settings *config.Config, eventsCfg *config.EventsConfig) {
	js, err := jetstream.New(settings.NatsConn)
	if err != nil {
		slog.Error("ocpi push: create the jetstream context", "err", err)
		return
	}
	subjects := push.Subjects(eventsCfg.SubjectPrefix)
	for {
		consumer, err := push.StartConsumer(ctx, js, eventsCfg.Stream, settings.OcpiPushConsumer, settings.OcpiPushEnqueuer, subjects)
		if err == nil {
			<-ctx.Done()
			consumer.Stop()
			return
		}
		slog.Error("ocpi push: start the consumer of the events, tried again in a minute", "stream", eventsCfg.Stream, "err", err)
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Minute):
		}
	}
}

// stopJobsAndDrainNats stops the background jobs, waits for them at most jobsTimeout, and
// then drains the NATS connection (when there is one). The jobs stop first: the relay
// publishes on the connection and what it published before it stopped is marked in the
// outbox, and the leased runner releases the leases of its jobs on it, so that another
// replica takes them over at once.
func stopJobsAndDrainNats(stopJobs context.CancelFunc, jobsDone <-chan struct{}, natsConn *nats.Conn, jobsTimeout, drainTimeout time.Duration) {
	stopJobs()
	select {
	case <-jobsDone:
	case <-time.After(jobsTimeout):
		slog.Warn("the background jobs did not stop in time", "timeout", jobsTimeout)
	}

	if natsConn != nil {
		err := natstransport.Drain(natsConn, drainTimeout)
		if err != nil {
			slog.Warn("closing the NATS connection", "err", err)
		}
	}
}

func init() {
	rootCmd.AddCommand(serveCmd)

	serveCmd.Flags().StringVarP(&configFile, "config-file", "c", "/config/config.toml",
		"The config file to use")
}
