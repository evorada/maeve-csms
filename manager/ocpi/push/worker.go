// SPDX-License-Identifier: Apache-2.0

package push

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	"k8s.io/utils/clock"

	"github.com/thoughtworks/maeve-csms/manager/events"
	"github.com/thoughtworks/maeve-csms/manager/ocpi/peer"
	"github.com/thoughtworks/maeve-csms/manager/ocpi/v221"
	"github.com/thoughtworks/maeve-csms/manager/store"
)

var (
	pushesTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "maeve_ocpi_push_total",
		Help: "Pushes of OCPI objects to the peers by module and outcome (delivered, skipped, retried, failed).",
	}, []string{"module", "outcome"})
	pushesDue = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "maeve_ocpi_push_due",
		Help: "Pending pushes of OCPI objects whose next attempt is due.",
	})
	pushLatency = promauto.NewHistogramVec(prometheus.HistogramOpts{
		Name:    "maeve_ocpi_push_latency_seconds",
		Help:    "Time from the enqueue of a push of an OCPI object to its delivery, by module.",
		Buckets: []float64{0.5, 1, 2, 5, 10, 30, 60, 300, 900, 3600, 21600},
	}, []string{"module"})
)

const (
	// connectionCacheTTL is how long the worker uses a connection that it read.
	connectionCacheTTL = 10 * time.Second
	// dueInterval is how often the gauge of the due pushes is read from the store.
	dueInterval = time.Minute
	// purgeInterval is how often the failed pushes older than FailedRetention are deleted.
	purgeInterval = time.Hour
	// maxErrorLength is the most bytes of an error that is stored with a push.
	maxErrorLength = 500
	// authorizationPurgeInterval is how often the old OCPI authorizations are deleted.
	authorizationPurgeInterval = 24 * time.Hour
	// AuthorizationRetention is how long an OCPI authorization and a command of an eMSP are
	// kept: until they expired, also with the longest reservation (emsp_max_reservation_s of
	// the tenant config), and the session that took it keeps what it needs.
	AuthorizationRetention = 7 * 24 * time.Hour
)

// Config is how the worker claims and sends the pushes.
type Config struct {
	Workers               int // pushes that this replica sends at once
	BatchSize             int // answers (RetryPolicy.Answer) claimed at once
	PerConnectionInFlight int // pushes sent at once to one connection, by all replicas
	PollInterval          time.Duration
	Lease                 time.Duration // a claimed push that is not done in time is claimed again
	InitialBackoff        time.Duration
	MaxBackoff            time.Duration
	DeferWhileHeld        time.Duration // the wait of a push to a connection that is not connected
	FailedRetention       time.Duration // failed pushes are deleted after this; 0: never
}

// Worker sends the pushes that are due. Every replica runs one: a claim never gives two
// workers the same push.
type Worker struct {
	Pushes      store.OcpiPushStore
	Connections store.OcpiConnectionStore
	Parties     store.OcpiPartyStore
	Tenants     store.TenantStore
	Client      *peer.Client
	Renderers   map[v221.ModuleID]Renderer
	// Events gets ocpi.module.sync_failed; nil emits none.
	Events events.Emitter
	// Authorizations are deleted AuthorizationRetention after they were made, once a
	// day; nil deletes none. The same holds for the Commands of the eMSPs, whose
	// reservations are deleted as long after their expiry.
	Authorizations store.OcpiSessionStore
	Commands       store.OcpiCommandStore
	Clock          clock.Clock
	Config         Config

	mu    sync.Mutex
	conns map[string]cachedConnection
}

type cachedConnection struct {
	conn *store.OcpiConnection
	at   time.Time
}

// Run sends the due pushes until ctx is done, and keeps the gauge of the due pushes and
// the deletion of the old failed pushes going.
func (w *Worker) Run(ctx context.Context) error {
	go w.housekeeping(ctx)
	var answers sync.WaitGroup
	answers.Go(func() { w.sendAnswers(ctx) })
	defer answers.Wait()
	var workers sync.WaitGroup
	defer workers.Wait()
	for range max(1, w.Config.Workers) {
		workers.Go(func() { w.sendDue(ctx) })
	}
	<-ctx.Done()
	return nil
}

// sendDue claims and sends one push at a time until ctx is done, so that the lease of a
// push starts when it is sent and a slow peer holds up nobody else.
func (w *Worker) sendDue(ctx context.Context) {
	for ctx.Err() == nil {
		n, err := w.claimAndSend(ctx, 1)
		if err != nil && ctx.Err() == nil {
			slog.Warn("ocpi push: claim the due pushes", "err", err)
		}
		if n > 0 {
			continue
		}
		select {
		case <-ctx.Done():
		case <-w.Clock.After(w.Config.PollInterval):
		}
	}
}

// sendAnswers claims the pushes that a driver waits for (RetryPolicy.Answer) every
// PollInterval and sends them at once: Run may have a long queue, or wait for a slow peer.
// shortcut: BatchSize of them in a PollInterval, claim again at once when that is not enough.
func (w *Worker) sendAnswers(ctx context.Context) {
	var modules []string
	for module, renderer := range w.Renderers {
		if renderer.Policy().Answer {
			modules = append(modules, string(module))
		}
	}
	if len(modules) == 0 {
		return
	}
	var sends sync.WaitGroup
	defer sends.Wait()
	for {
		items, err := w.Pushes.ClaimOcpiPushes(ctx, w.Clock.Now(), w.Config.Lease, max(1, w.Config.BatchSize), 0, modules...)
		if err != nil && ctx.Err() == nil {
			slog.Warn("ocpi push: claim the due answers", "err", err)
		}
		for _, item := range items {
			sends.Go(func() { w.process(ctx, item) })
		}
		select {
		case <-ctx.Done():
			return
		case <-w.Clock.After(w.Config.PollInterval):
		}
	}
}

func (w *Worker) housekeeping(ctx context.Context) {
	due := time.NewTicker(dueInterval)
	defer due.Stop()
	purge := time.NewTicker(purgeInterval)
	defer purge.Stop()
	authorizations := time.NewTicker(authorizationPurgeInterval)
	defer authorizations.Stop()
	w.countDue(ctx)
	w.purgeAuthorizations(ctx)
	for {
		select {
		case <-ctx.Done():
			return
		case <-due.C:
			w.countDue(ctx)
		case <-authorizations.C:
			w.purgeAuthorizations(ctx)
		case <-purge.C:
			if w.Config.FailedRetention <= 0 {
				continue
			}
			n, err := w.Pushes.PurgeFailedOcpiPushes(ctx, w.Clock.Now().Add(-w.Config.FailedRetention))
			if err != nil {
				slog.Warn("ocpi push: delete the old failed pushes", "err", err)
			} else if n > 0 {
				slog.Info("ocpi push: deleted the old failed pushes", "count", n)
			}
		}
	}
}

// purgeAuthorizations deletes the OCPI authorizations and the commands of the eMSPs older
// than AuthorizationRetention.
func (w *Worker) purgeAuthorizations(ctx context.Context) {
	before := w.Clock.Now().Add(-AuthorizationRetention)
	purge := func(what string, purge func(context.Context, time.Time) (int64, error)) {
		if n, err := purge(ctx, before); err != nil {
			slog.Warn("ocpi push: delete the old OCPI "+what, "err", err)
		} else if n > 0 {
			slog.Info("ocpi push: deleted the old OCPI "+what, "count", n)
		}
	}
	if w.Authorizations != nil {
		purge("authorizations", w.Authorizations.PurgeOcpiAuthorizations)
	}
	if w.Commands != nil {
		purge("commands and reservations", w.Commands.PurgeOcpiCommands)
	}
}

func (w *Worker) countDue(ctx context.Context) {
	n, err := w.Pushes.CountDueOcpiPushes(ctx, w.Clock.Now())
	if err != nil {
		slog.Warn("ocpi push: count the due pushes", "err", err)
		return
	}
	pushesDue.Set(float64(n))
}

// ProcessOnce claims up to Workers due pushes, sends them and returns how many they were.
func (w *Worker) ProcessOnce(ctx context.Context) (int, error) {
	return w.claimAndSend(ctx, max(1, w.Config.Workers))
}

// claimAndSend claims up to limit due pushes, at most PerConnectionInFlight in flight to
// one connection, and sends them at once; those of one object one after the other in
// their order.
func (w *Worker) claimAndSend(ctx context.Context, limit int) (int, error) {
	items, err := w.Pushes.ClaimOcpiPushes(ctx, w.Clock.Now(), w.Config.Lease, limit, max(1, w.Config.PerConnectionInFlight))
	if err != nil {
		return 0, err
	}
	type key struct{ connection, module, object string }
	byKey := map[key][]*store.OcpiPushItem{}
	for _, item := range items {
		k := key{item.ConnectionId, item.Module, item.ObjectKey}
		byKey[k] = append(byKey[k], item)
	}
	var sends sync.WaitGroup
	for _, group := range byKey {
		sends.Go(func() {
			for _, item := range group {
				w.process(ctx, item)
			}
		})
	}
	sends.Wait()
	return len(items), nil
}

// policy is the policy of the module; the zero one when nothing renders it.
func (w *Worker) policy(module string) RetryPolicy {
	if renderer := w.Renderers[v221.ModuleID(module)]; renderer != nil {
		return renderer.Policy()
	}
	return RetryPolicy{}
}

// process sends one push and records how it went.
func (w *Worker) process(ctx context.Context, item *store.OcpiPushItem) {
	// the push can be claimed before a read replica has its object
	ctx = store.WithPrimaryReads(ctx)
	// what the store is told stays told when ctx ends during the call
	sctx := context.WithoutCancel(ctx)
	now := w.Clock.Now()
	module := v221.ModuleID(item.Module)
	conn, err := w.connection(sctx, item.ConnectionId)
	if err != nil {
		w.retry(sctx, item, item.Operation, now.Add(w.backoff(item.Attempts)), "read the connection: "+err.Error())
		return
	}
	policy := w.policy(item.Module)
	tooOld := func(now time.Time) bool { return policy.MaxAge > 0 && now.Sub(item.CreatedAt) > policy.MaxAge }
	switch {
	case conn == nil || conn.Status == store.OcpiConnectionStatusClosed:
		w.drop(sctx, item, "connection closed")
		return
	case policy.Answer && tooOld(now):
		// also one that nobody sent: the driver does not wait any more
		w.fail(sctx, conn, item, "given up after "+policy.MaxAge.String(), policy)
		return
	case conn.Status != store.OcpiConnectionStatusConnected:
		// suspended, pending, registering or failed: held until it is connected again
		w.retry(sctx, item, item.Operation, now.Add(w.Config.DeferWhileHeld), "connection not active")
		return
	case !conn.ModuleEnabled(item.Module):
		w.drop(sctx, item, "module disabled")
		return
	}
	renderer := w.Renderers[module]
	if renderer == nil {
		w.fail(sctx, conn, item, "no renderer of the module", policy)
		return
	}
	tenant, party, err := w.owner(sctx, conn)
	if err != nil {
		w.retry(sctx, item, item.Operation, now.Add(w.backoff(item.Attempts)), err.Error())
		return
	}
	if tenant == nil || tenant.Status.Purged() || party == nil {
		// nothing is sent for a tenant whose data is being deleted
		w.complete(sctx, item, "skipped")
		return
	}
	if party.Status != store.OcpiTenantPartyStatusActive {
		w.retry(sctx, item, item.Operation, now.Add(w.Config.DeferWhileHeld), "party not active")
		return
	}

	req, err := renderer.Render(sctx, tenant, party, conn, item)
	if errors.Is(err, ErrSkip) {
		w.complete(sctx, item, "skipped")
		return
	}
	if err != nil {
		slog.Warn("ocpi push: render a push", "connection_id", conn.Id, "module", item.Module, "object_key", item.ObjectKey, "err", err)
		w.retry(sctx, item, item.Operation, now.Add(w.backoff(item.Attempts)), "render: "+err.Error())
		return
	}
	to := peer.Request{Connection: conn, From: party, ToCountryCode: req.ToCountryCode, ToPartyId: req.ToPartyId,
		Module: module, Method: req.Method, URL: req.URL, Body: req.Body}
	if item.ToCountryCode != nil && item.ToPartyId != nil {
		to.ToCountryCode, to.ToPartyId = *item.ToCountryCode, *item.ToPartyId
	}
	resp, err := w.Client.Do(ctx, to)
	now = w.Clock.Now()
	if err != nil && ctx.Err() != nil {
		// the manager stops: sent again at once by the next worker, not a failure of the peer
		w.retry(sctx, item, item.Operation, now, "stopped before the answer")
		return
	}
	switch outcome := peer.Classify(resp, err); {
	case outcome == peer.Success, outcome == peer.Unknown && req.Method == http.MethodDelete:
		// a peer that does not know the object has nothing to delete
		w.complete(sctx, item, "delivered")
		pushLatency.WithLabelValues(item.Module).Observe(now.Sub(item.CreatedAt).Seconds())
		if err := renderer.OnDelivered(sctx, conn, item, resp); err != nil {
			slog.Warn("ocpi push: after a delivery", "connection_id", conn.Id, "module", item.Module, "object_key", item.ObjectKey, "err", err)
		}
		w.record(sctx, conn, item, nil, policy, false)
	case outcome == peer.Unknown && item.Operation == store.OcpiPushPatch:
		// the peer does not have the object yet: it gets all of it
		w.retry(sctx, item, store.OcpiPushPut, now, peer.Failure(resp, err))
	case outcome == peer.Unknown || outcome == peer.ClientError ||
		policy.Answer && resp != nil && resp.HTTPStatus < http.StatusInternalServerError:
		w.fail(sctx, conn, item, peer.Failure(resp, err), policy)
	case tooOld(now):
		w.fail(sctx, conn, item, "given up after "+policy.MaxAge.String()+": "+peer.Failure(resp, err), policy)
	default:
		msg := truncate(peer.Failure(resp, err))
		w.retry(sctx, item, item.Operation, now.Add(w.backoff(item.Attempts)), msg)
		w.record(sctx, conn, item, &msg, policy, false)
	}
}

// owner returns the tenant and the party of the connection.
func (w *Worker) owner(ctx context.Context, conn *store.OcpiConnection) (*store.Tenant, *store.OcpiTenantParty, error) {
	tenant, err := w.Tenants.GetTenant(ctx, conn.OrgId)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return nil, nil, fmt.Errorf("read the tenant: %w", err)
	}
	party, err := w.Parties.GetOcpiTenantParty(ctx, conn.PartyRef)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return nil, nil, fmt.Errorf("read the party: %w", err)
	}
	return tenant, party, nil
}

// connection reads the connection, at most once in connectionCacheTTL.
func (w *Worker) connection(ctx context.Context, id string) (*store.OcpiConnection, error) {
	now := w.Clock.Now()
	w.mu.Lock()
	cached, ok := w.conns[id]
	w.mu.Unlock()
	if ok && now.Sub(cached.at) < connectionCacheTTL {
		return cached.conn, nil
	}
	conn, err := w.Connections.GetOcpiConnection(ctx, id)
	if errors.Is(err, store.ErrNotFound) {
		conn, err = nil, nil
	}
	if err != nil {
		return nil, err
	}
	w.mu.Lock()
	if w.conns == nil {
		w.conns = map[string]cachedConnection{}
	}
	w.conns[id] = cachedConnection{conn: conn, at: now}
	w.mu.Unlock()
	return conn, nil
}

// backoff is the wait before the next attempt of a push that failed attempts times
// before: InitialBackoff doubled each time up to MaxBackoff, give or take 20%.
func (w *Worker) backoff(attempts int) time.Duration {
	wait := w.Config.MaxBackoff
	if attempts < 32 {
		wait = min(w.Config.MaxBackoff, w.Config.InitialBackoff<<attempts)
	}
	if wait <= 0 {
		wait = w.Config.MaxBackoff
	}
	// #nosec G404 -- the jitter of a retry needs no secure randomness
	return time.Duration(float64(wait) * (0.8 + 0.4*rand.Float64()))
}

func (w *Worker) complete(ctx context.Context, item *store.OcpiPushItem, outcome string) {
	if err := w.Pushes.CompleteOcpiPush(ctx, item.Id); err != nil && !errors.Is(err, store.ErrNotFound) {
		slog.Warn("ocpi push: complete a push", "id", item.Id, "err", err)
	}
	pushesTotal.WithLabelValues(item.Module, outcome).Inc()
}

func (w *Worker) retry(ctx context.Context, item *store.OcpiPushItem, op store.OcpiPushOperation, next time.Time, msg string) {
	if err := w.Pushes.RetryOcpiPush(ctx, item.Id, op, next, truncate(msg)); err != nil && !errors.Is(err, store.ErrNotFound) {
		slog.Warn("ocpi push: retry a push", "id", item.Id, "err", err)
	}
	pushesTotal.WithLabelValues(item.Module, "retried").Inc()
}

// drop ends a push to a connection that is closed or has the module disabled: a CDR is
// kept as failed, anything else is completed.
func (w *Worker) drop(ctx context.Context, item *store.OcpiPushItem, why string) {
	if item.Module != string(v221.ModuleCdrs) {
		w.complete(ctx, item, "skipped")
		return
	}
	if err := w.Pushes.FailOcpiPush(ctx, item.Id, why); err != nil && !errors.Is(err, store.ErrNotFound) {
		slog.Warn("ocpi push: fail a push", "id", item.Id, "err", err)
	}
	pushesTotal.WithLabelValues(item.Module, "failed").Inc()
}

// fail ends a push for good: it is kept as failed, the failure is recorded and
// ocpi.module.sync_failed emitted.
func (w *Worker) fail(ctx context.Context, conn *store.OcpiConnection, item *store.OcpiPushItem, msg string, policy RetryPolicy) {
	msg = truncate(msg)
	if err := w.Pushes.FailOcpiPush(ctx, item.Id, msg); err != nil && !errors.Is(err, store.ErrNotFound) {
		slog.Warn("ocpi push: fail a push", "id", item.Id, "err", err)
	}
	pushesTotal.WithLabelValues(item.Module, "failed").Inc()
	slog.Warn("ocpi push: a push failed for good", "connection_id", conn.Id, "module", item.Module, "object_key", item.ObjectKey, "err", msg)
	w.record(ctx, conn, item, &msg, policy, true)
}

// record records the push as a sync of the module, and emits ocpi.module.sync_failed for
// a push that failed for good or when the failures in a row reach the threshold.
func (w *Worker) record(ctx context.Context, conn *store.OcpiConnection, item *store.OcpiPushItem, msg *string, policy RetryPolicy, failed bool) {
	sync, err := w.Connections.RecordOcpiModuleSync(ctx, conn.Id, item.Module, store.OcpiSyncPush, w.Clock.Now(), msg)
	if err != nil {
		slog.Warn("ocpi push: record a sync", "connection_id", conn.Id, "module", item.Module, "err", err)
		return
	}
	if msg == nil || w.Events == nil {
		return
	}
	if !failed && (policy.SyncFailedAfter <= 0 || sync.ConsecutiveFailures != policy.SyncFailedAfter) {
		return
	}
	if err := w.Events.Emit(ctx, events.Event{
		Type: events.TypeOcpiModuleSyncFailed, OrgId: conn.OrgId,
		ResourceType: events.ResourceOcpiConnection, ResourceId: conn.Id,
		Data: events.OcpiModuleSyncFailedData{
			ConnectionId: conn.Id, PartyRef: conn.PartyRef, Module: item.Module, Direction: string(store.OcpiSyncPush),
			ObjectKey: item.ObjectKey, ConsecutiveFailures: sync.ConsecutiveFailures, Error: *msg,
		},
	}); err != nil {
		slog.Warn("ocpi push: emit ocpi.module.sync_failed", "connection_id", conn.Id, "module", item.Module, "err", err)
	}
}

// truncate cuts msg to maxErrorLength bytes and leaves out what PostgreSQL does not take
// in a text (the peer wrote part of it): NUL, and bytes that are not UTF-8, such as half
// a character at the cut.
func truncate(msg string) string {
	msg = strings.ReplaceAll(msg, "\x00", "")
	return strings.ToValidUTF8(msg[:min(len(msg), maxErrorLength)], "")
}
