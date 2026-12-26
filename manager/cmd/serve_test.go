// SPDX-License-Identifier: Apache-2.0

package cmd

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/thoughtworks/maeve-csms/manager/cdrs"
	"github.com/thoughtworks/maeve-csms/manager/commands"
	"github.com/thoughtworks/maeve-csms/manager/config"
	"github.com/thoughtworks/maeve-csms/manager/connectivity"
	"github.com/thoughtworks/maeve-csms/manager/events"
	// the tests of this package have a helper with the name of the package
	filesvc "github.com/thoughtworks/maeve-csms/manager/files"
	"github.com/thoughtworks/maeve-csms/manager/jobs"
	"github.com/thoughtworks/maeve-csms/manager/msglog"
	"github.com/thoughtworks/maeve-csms/manager/ocpi/hubs"
	ocpitokens "github.com/thoughtworks/maeve-csms/manager/ocpi/tokens"
	"github.com/thoughtworks/maeve-csms/manager/pki"
	"github.com/thoughtworks/maeve-csms/manager/presence"
	"github.com/thoughtworks/maeve-csms/manager/sessionrules"
	"github.com/thoughtworks/maeve-csms/manager/status"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/store/inmemory"
	"github.com/thoughtworks/maeve-csms/manager/tenancy"
	"github.com/thoughtworks/maeve-csms/manager/tenantdata"
	"github.com/thoughtworks/maeve-csms/manager/transport"
	"github.com/thoughtworks/maeve-csms/manager/transport/nats/natstest"
	"github.com/thoughtworks/maeve-csms/manager/transport/tap"
	"go.opentelemetry.io/otel/trace/noop"
	"k8s.io/utils/clock"
)

type nopEmitter struct{}

func (nopEmitter) Emit(context.Context, transport.OcppVersion, string, *transport.Message) error {
	return nil
}

func jobNames(jobList []jobs.Job) []string {
	var names []string
	for _, job := range jobList {
		names = append(names, job.Name)
	}
	return names
}

func TestBackgroundJobs(t *testing.T) {
	engine := inmemory.NewStore(clock.RealClock{})
	settings := &config.Config{
		Storage:                   engine,
		Tracer:                    noop.NewTracerProvider().Tracer(""),
		MsgEmitter:                nopEmitter{},
		SyncInterval:              time.Minute,
		SyncRetryAfter:            2 * time.Minute,
		ReservationExpiryInterval: time.Minute,
		ConnectivitySweepInterval: 30 * time.Second,
		EventRelayInterval:        time.Second,
	}

	t.Run("without connectivity and outbox (firestore)", func(t *testing.T) {
		jobList := backgroundJobs(settings)
		require.NoError(t, jobs.Validate(jobList))
		assert.Equal(t, []string{"sync-settings", "sync-certificates", "sync-triggers", "reservation-expiry"}, jobNames(jobList))
	})

	t.Run("every job", func(t *testing.T) {
		withAll := *settings
		withAll.Connectivity = &connectivity.Tracker{Store: engine}
		withAll.EventRelay = &events.Relay{Store: engine}
		withAll.OutboxPurge = &config.OutboxPurgeSettings{Retention: time.Hour, Interval: time.Hour}
		withAll.CommandDispatcher = &commands.Dispatcher{Store: engine, Config: commands.Config{SweepInterval: 7 * time.Second}}
		withAll.CdrSweeper = &cdrs.Sweeper{Transactions: engine, Interval: 45 * time.Second}
		withAll.SessionRules = &sessionrules.Evaluator{Config: sessionrules.Config{TimeLimitInterval: 2 * time.Minute}}
		withAll.MessageLog = &msglog.Maintenance{Store: engine, Clock: clock.RealClock{}, RetentionDays: 90, PrecreateDays: 3}
		withAll.StatusHistory = &status.Retention{Store: engine, Clock: clock.RealClock{}, RetentionDays: 400}
		withAll.Presence = presence.NewTracker(engine, engine, noStations{}, clock.RealClock{}, presence.TrackerConfig{})
		withAll.PresenceRollover = &presence.Rollover{Tracker: withAll.Presence, Stations: engine, Clock: clock.RealClock{}}
		withAll.PresenceRetention = &presence.Retention{Store: engine, Clock: clock.RealClock{}, RetentionDays: 400}
		withAll.PKI = &config.PKI{Keys: &pki.MultiKeyManager{Create: &pki.FileKeyManager{Dir: t.TempDir()}}}
		withAll.PKI.ConfigureTenantCAs(engine, nil, "")
		fileProvider, err := filesvc.NewProvider(&filesvc.Service{Store: engine, Objects: filesvc.NewMemoryObjectStore(), Tenants: engine, Clock: clock.RealClock{}})
		require.NoError(t, err)
		withAll.Files = fileProvider
		withAll.TenantData, err = tenantdata.NewService(engine, fileProvider, events.NopEmitter{}, clock.RealClock{}, tenantdata.Config{})
		require.NoError(t, err)
		withAll.OcpiTokenPuller = &ocpitokens.Puller{Interval: 24 * time.Hour}
		withAll.OcpiHubs = &hubs.Parties{}
		jobList := backgroundJobs(&withAll)
		require.NoError(t, jobs.Validate(jobList))
		assert.Equal(t, []string{
			"sync-settings", "sync-certificates", "sync-triggers", "reservation-expiry",
			connectivity.SweepJobName, events.RelayJobName, events.PurgeJobName,
			commands.SweepJobName, commands.PurgeJobName, cdrs.SweepJobName,
			sessionrules.TimeLimitsJobName, sessionrules.PurgeJobName, msglog.JobName,
			status.PruneJobName, "presence-rollover", "presence-prune", "pki-rotate", "files-retention",
			"tenant-data-jobs", "ocpi-token-pull", "ocpi-hub-client-info-pull",
		}, jobNames(jobList))
		for _, job := range jobList {
			want := map[string]time.Duration{
				"sync-settings": time.Minute, "sync-certificates": time.Minute, "sync-triggers": time.Minute,
				"reservation-expiry": time.Minute, connectivity.SweepJobName: 30 * time.Second,
				events.RelayJobName: time.Second, events.PurgeJobName: time.Hour,
				commands.SweepJobName: 7 * time.Second, commands.PurgeJobName: time.Hour,
				cdrs.SweepJobName: 45 * time.Second, sessionrules.TimeLimitsJobName: 2 * time.Minute,
				sessionrules.PurgeJobName: 24 * time.Hour, msglog.JobName: time.Hour,
				status.PruneJobName: 24 * time.Hour, presence.RolloverJobName: time.Minute,
				presence.PruneJobName: time.Hour, pki.RotateJobName: time.Hour,
				filesvc.RetentionJobName: time.Hour, tenantdata.JobName: 30 * time.Second,
				"ocpi-token-pull": 15 * time.Minute, "ocpi-hub-client-info-pull": 15 * time.Minute,
			}[job.Name]
			assert.Equal(t, want, job.Interval, job.Name)
		}
	})

	// a purge needs neither the file store nor the legal archive: the job is there
	// without them, for the purges
	t.Run("the jobs of the tenants without a file store and without a legal archive", func(t *testing.T) {
		withoutFiles := *settings
		var err error
		withoutFiles.TenantData, err = tenantdata.NewService(engine, nil, events.NopEmitter{}, clock.RealClock{}, tenantdata.Config{})
		require.NoError(t, err)
		assert.Equal(t, []string{"sync-settings", "sync-certificates", "sync-triggers", "reservation-expiry", tenantdata.JobName},
			jobNames(backgroundJobs(&withoutFiles)))
	})

	// the legal archive does not need the file store: the job runs for the archives alone
	t.Run("the legal archive without a file store", func(t *testing.T) {
		withArchive := *settings
		var err error
		withArchive.LegalArchive, err = filesvc.NewArchiveProvider(filesvc.NewMemoryArchiveStore())
		require.NoError(t, err)
		withArchive.TenantData, err = tenantdata.NewService(engine, nil, events.NopEmitter{}, clock.RealClock{}, tenantdata.Config{})
		require.NoError(t, err)
		withArchive.TenantData.Archive = withArchive.LegalArchive
		assert.Equal(t, []string{"sync-settings", "sync-certificates", "sync-triggers", "reservation-expiry", tenantdata.JobName},
			jobNames(backgroundJobs(&withArchive)))
	})

	// a manager that cannot create the key of a tenant CA has nothing to renew
	t.Run("a station PKI without a key backend", func(t *testing.T) {
		withPKI := *settings
		withPKI.PKI = &config.PKI{Keys: &pki.MultiKeyManager{}}
		withPKI.PKI.ConfigureTenantCAs(engine, nil, "")
		assert.Equal(t, []string{"sync-settings", "sync-certificates", "sync-triggers", "reservation-expiry"},
			jobNames(backgroundJobs(&withPKI)))
	})
}

// The CAs of the tenants are only created in the background by a manager that is set up
// for it: the others have no provisioner, and running none ends at once.
func TestTenantCAProvisioner(t *testing.T) {
	engine := inmemory.NewStore(clock.RealClock{})

	assert.Nil(t, tenantCAProvisioner(&config.Config{}))

	withoutKeys := &config.PKI{Keys: &pki.MultiKeyManager{}, AutoProvision: true}
	withoutKeys.ConfigureTenantCAs(engine, nil, "")
	assert.Nil(t, tenantCAProvisioner(&config.Config{PKI: withoutKeys}))

	turnedOff := &config.PKI{Keys: &pki.MultiKeyManager{Create: &pki.FileKeyManager{Dir: t.TempDir()}}}
	turnedOff.ConfigureTenantCAs(engine, nil, "")
	assert.Nil(t, tenantCAProvisioner(&config.Config{PKI: turnedOff}))

	withKeys := &config.PKI{Keys: &pki.MultiKeyManager{Create: &pki.FileKeyManager{Dir: t.TempDir()}}, AutoProvision: true}
	withKeys.ConfigureTenantCAs(engine, nil, "")
	provisioner := tenantCAProvisioner(&config.Config{PKI: withKeys})
	require.NotNil(t, provisioner)

	// it runs until the manager stops, and the manager waits for it
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		provisioner.Run(ctx)
	}()
	provisioner.RequestTenantCA("0193b2c4-0000-7000-8000-0000000000aa")
	cancel()
	start := time.Now()
	waitForTenantCAs(done, 10*time.Second)
	assert.Less(t, time.Since(start), 5*time.Second)
	select {
	case <-done:
	default:
		t.Fatal("the provisioner was not waited for")
	}

	// none at all returns at once
	var none *pki.AutoProvisioner
	none.Run(context.Background())
	none.RequestTenantCA("0193b2c4-0000-7000-8000-0000000000aa")
}

func TestWaitForTenantCAsGivesUp(t *testing.T) {
	start := time.Now()
	waitForTenantCAs(make(chan struct{}), 20*time.Millisecond)
	assert.Less(t, time.Since(start), 5*time.Second)
}

// The leased runner releases its leases on the NATS connection when it stops: the jobs
// must stop before the connection is drained.
func TestStopJobsAndDrainNatsReleasesTheLeasesFirst(t *testing.T) {
	_, url := natstest.RunServer(t, true)
	conn, err := nats.Connect(url)
	require.NoError(t, err)
	t.Cleanup(conn.Close)
	js, err := jetstream.New(conn)
	require.NoError(t, err)
	lease, err := jobs.NewKVLease(context.Background(), js, jobs.KVLeaseConfig{Bucket: "leases", TTL: time.Minute, Ensure: true}, "a")
	require.NoError(t, err)

	running := make(chan struct{}, 1)
	ctx, cancel := context.WithCancel(context.Background())
	jobsDone := make(chan struct{})
	go func() {
		defer close(jobsDone)
		_ = (&jobs.LeasedRunner{Lease: lease, TTL: time.Minute}).Run(ctx, []jobs.Job{{
			Name: "sync", Interval: time.Millisecond, Run: func(ctx context.Context) error {
				select {
				case running <- struct{}{}:
				default:
				}
				<-ctx.Done()
				return nil
			}}})
	}()
	select {
	case <-running:
	case <-time.After(10 * time.Second):
		t.Fatal("the job did not run")
	}

	stopJobsAndDrainNats(cancel, jobsDone, conn, 10*time.Second, 10*time.Second)
	assert.True(t, conn.IsClosed())
	select {
	case <-jobsDone:
	default:
		t.Fatal("the runner had not returned")
	}

	// the lease was released before the connection closed: another replica can take the
	// job at once instead of waiting a minute for the lease to expire
	other, err := nats.Connect(url)
	require.NoError(t, err)
	t.Cleanup(other.Close)
	otherJs, err := jetstream.New(other)
	require.NoError(t, err)
	kv, err := otherJs.KeyValue(context.Background(), "leases")
	require.NoError(t, err)
	_, err = kv.Get(context.Background(), "job.sync")
	assert.True(t, errors.Is(err, jetstream.ErrKeyNotFound) || errors.Is(err, jetstream.ErrKeyDeleted), "the lease is still held: %v", err)
}

func TestStopJobsAndDrainNatsDoesNotWaitForeverForTheJobs(t *testing.T) {
	_, url := natstest.RunServer(t, false)
	conn, err := nats.Connect(url)
	require.NoError(t, err)
	t.Cleanup(conn.Close)

	stopped := false
	start := time.Now()
	stopJobsAndDrainNats(func() { stopped = true }, make(chan struct{}), conn, 100*time.Millisecond, time.Second)
	assert.True(t, stopped)
	assert.Less(t, time.Since(start), 5*time.Second)
	assert.True(t, conn.IsClosed(), "the connection was not drained after the timeout")

	// without NATS there is nothing to drain
	stopJobsAndDrainNats(func() {}, make(chan struct{}), nil, time.Millisecond, time.Second)
}

func TestWaitForStopReturnsTheErrorOfAServer(t *testing.T) {
	errCh := make(chan error, 1)
	failure := errors.New("listen tcp :9410: address already in use")
	errCh <- failure

	err := waitForStop(context.Background(), errCh)

	assert.ErrorIs(t, err, failure)
}

func TestWaitForStopReturnsNilWhenTheManagerIsAskedToStop(t *testing.T) {
	signals, stop := context.WithCancel(context.Background())
	stop()

	done := make(chan error, 1)
	go func() { done <- waitForStop(signals, make(chan error)) }()

	select {
	case err := <-done:
		assert.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("waitForStop did not return after the stop signal")
	}
}

// noStations is a resolver of the presence ledger that knows no charge station.
type noStations struct{}

func (noStations) Resolve(context.Context, string) (string, []store.ConnectorRef, bool, error) {
	return "", nil, false, nil
}

type oneOrg string

func (o oneOrg) OrgIdForStationKey(context.Context, string) (string, error) {
	return string(o), nil
}

func TestCloseMessageLogWritesTheFramesThatAreStillBuffered(t *testing.T) {
	const orgId = "0193b2c4-0000-7000-8000-0000000000a1"
	at := time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC)
	engine := inmemory.NewStore(clock.RealClock{})
	// a batch that never fills and an interval that never ends: only closing writes
	recorder := msglog.NewRecorder(msglog.RecorderConfig{
		Enabled: true, MaxPayloadBytes: 1024, BufferSize: 10, BatchSize: 10, FlushInterval: time.Hour,
	}, engine, oneOrg(orgId), clock.RealClock{})
	go recorder.Run(context.Background())

	recorder.ObserveFrame(context.Background(), tap.Frame{
		At:          at,
		Direction:   tap.DirectionIn,
		OcppVersion: transport.OcppVersion16,
		StationKey:  "cs001",
		Message: &transport.Message{
			MessageType:    transport.MessageTypeCall,
			Action:         "Heartbeat",
			MessageId:      "hb-1",
			RequestPayload: []byte(`{}`),
		},
	})
	closeMessageLog(recorder, 5*time.Second)

	page, err := engine.QueryMessageLog(context.Background(), store.MessageLogQuery{
		OrgId: orgId, StationKey: "cs001", From: at.Add(-time.Minute), To: at.Add(time.Minute), Limit: 10,
	})
	require.NoError(t, err)
	require.Len(t, page.Entries, 1)
	assert.Equal(t, "hb-1", page.Entries[0].MessageId)
}

func TestCloseMessageLogWithoutARecorder(t *testing.T) {
	assert.NotPanics(t, func() { closeMessageLog(nil, time.Second) })
}

// oneStation is a resolver of the presence ledger for which every charge station is an
// active station of the org with one connector.
type oneStation string

func (o oneStation) Resolve(_ context.Context, stationKey string) (string, []store.ConnectorRef, bool, error) {
	return string(o), []store.ConnectorRef{{EvseId: 1, ConnectorId: 1, SubjectKey: stationKey + "#1"}}, true, nil
}

func TestClosePresenceWritesTheSightingsThatAreStillBuffered(t *testing.T) {
	const orgId = "0193b2c4-0000-7000-8000-0000000000a1"
	engine := inmemory.NewStore(clock.RealClock{})

	for name, run := range map[string]bool{"while the writer runs": true, "when the writer never ran": false} {
		t.Run(name, func(t *testing.T) {
			stationKey := "cs-" + map[bool]string{true: "running", false: "idle"}[run]
			tracker := presence.NewTracker(engine, engine, oneStation(orgId), clock.RealClock{}, presence.TrackerConfig{})
			if run {
				go tracker.Run(context.Background())
			}
			before := time.Now()
			tracker.Sight(stationKey)
			closePresence(tracker, 5*time.Second)

			// the row is of the day of the sighting: the day of before, or the next one
			// when midnight fell in between
			var subjects []string
			for _, day := range []time.Time{before, before.AddDate(0, 0, 1)} {
				rows, err := engine.ListConnectorPresence(context.Background(), orgId, day)
				require.NoError(t, err)
				for _, row := range rows {
					if row.StationKey == stationKey {
						subjects = append(subjects, row.SubjectKey)
					}
				}
			}
			assert.Equal(t, []string{stationKey + "#1"}, subjects)
			assert.False(t, tracker.Tracking())
		})
	}
}

func TestClosePresenceWithoutATracker(t *testing.T) {
	assert.NotPanics(t, func() { closePresence(nil, time.Second) })
}

// recordingHandler notes the charge stations whose messages it got.
type recordingHandler struct {
	stations []string
}

func (h *recordingHandler) Handle(_ context.Context, chargeStationId string, _ *transport.Message) {
	h.stations = append(h.stations, chargeStationId)
}

// The gate stands before everything that handles or records what the charge stations
// send: the messages of both versions of OCPP, the connectivity tracker and the
// connection events of the gateways.
func TestStationHandlersDropWhatTheStationsOfAPurgingTenantSend(t *testing.T) {
	ctx := context.Background()
	const (
		orgA = "0193b2c4-0000-7000-8000-0000000000a1"
		orgB = "0193b2c4-0000-7000-8000-0000000000b2"
	)
	engine := inmemory.NewStore(clock.RealClock{})
	for _, tenant := range []*store.Tenant{
		{OrgId: orgA, Path: store.OrgPathLabel(orgA), Slug: "tenant-a", OrgKey: "aaaa"},
		{OrgId: orgB, Path: store.OrgPathLabel(orgB), Slug: "tenant-b", OrgKey: "bbbb"},
	} {
		require.NoError(t, engine.PutTenant(ctx, tenant))
	}
	require.NoError(t, engine.SetChargeStationAuth(ctx, "aaaa.CP001", &store.ChargeStationAuth{OrgId: orgA}))
	require.NoError(t, engine.SetChargeStationAuth(ctx, "bbbb.CP001", &store.ChargeStationAuth{OrgId: orgB}))
	resolver := &tenancy.Resolver{Mode: tenancy.ModeMulti, Tenants: engine, Stations: engine, DefaultOrgId: store.LegacyOrgId}
	v16, v201 := &recordingHandler{}, &recordingHandler{}
	settings := &config.Config{
		TenantResolver: resolver,
		Ocpp16Handler:  v16,
		Ocpp201Handler: v201,
		Connectivity:   &connectivity.Tracker{Store: engine, Tx: engine, Events: events.NopEmitter{}},
	}
	ocpp16, ocpp201, connectionEvents := stationHandlers(settings)
	require.NotNil(t, connectionEvents)

	send := func() {
		v16.stations, v201.stations = nil, nil
		for _, station := range []string{"aaaa.CP001", "aaaa.NEW", "bbbb.CP001"} {
			message := &transport.Message{MessageType: transport.MessageTypeCall, Action: "Heartbeat", MessageId: "1"}
			ocpp16.Handle(ctx, station, message)
			ocpp201.Handle(ctx, station, message)
			connectionEvents.HandleConnectionEvent(ctx, &transport.ConnectionEvent{
				Type: transport.ConnectionEventConnected, StationKey: station, ConnectionId: "c-" + station, GatewayId: "gw-1", At: time.Now().UTC(),
			})
		}
	}

	// a cancelled tenant is served
	_, err := engine.SetTenantStatus(ctx, orgA, store.TenantStatusCancelled)
	require.NoError(t, err)
	send()
	assert.Equal(t, []string{"aaaa.CP001", "aaaa.NEW", "bbbb.CP001"}, v16.stations)
	assert.Equal(t, []string{"aaaa.CP001", "aaaa.NEW", "bbbb.CP001"}, v201.stations)

	// a purging one is not: nothing of its stations is handled or written
	require.NoError(t, engine.BeginTenantPurge(ctx, orgA))
	resolver.Invalidate(orgA)
	for _, table := range []string{"charge_station_runtime"} {
		_, err := engine.PurgeTenantTable(ctx, orgA, table, store.TenantPurgeBatchSize)
		require.NoError(t, err)
	}
	beforeA, err := engine.CountTenantRows(ctx, orgA)
	require.NoError(t, err)
	beforeB, err := engine.CountTenantRows(ctx, orgB)
	require.NoError(t, err)
	send()
	assert.Equal(t, []string{"bbbb.CP001"}, v16.stations)
	assert.Equal(t, []string{"bbbb.CP001"}, v201.stations)
	afterA, err := engine.CountTenantRows(ctx, orgA)
	require.NoError(t, err)
	assert.Equal(t, beforeA, afterA)
	afterB, err := engine.CountTenantRows(ctx, orgB)
	require.NoError(t, err)
	assert.Equal(t, beforeB, afterB, "the connection of B was recorded before, and is recorded again")

	t.Run("without a connectivity tracker there are no connection events to gate", func(t *testing.T) {
		settings.Connectivity = nil
		ocpp16, _, connectionEvents := stationHandlers(settings)
		assert.Nil(t, connectionEvents)
		v16.stations = nil
		ocpp16.Handle(ctx, "aaaa.CP001", &transport.Message{MessageType: transport.MessageTypeCall, Action: "Heartbeat", MessageId: "1"})
		assert.Empty(t, v16.stations)
	})
}
