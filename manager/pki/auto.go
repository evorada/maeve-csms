// SPDX-License-Identifier: Apache-2.0

package pki

import (
	"context"
	"errors"
	"sync"
	"time"

	"golang.org/x/exp/slog"

	"github.com/thoughtworks/maeve-csms/manager/store"
)

const (
	// autoProvisionWorkers is how many tenant CAs are created in the background at a
	// time. Each of them holds a tenant CA lock, of which an instance has few.
	autoProvisionWorkers = 2
	// autoProvisionQueueLength is how many orgs wait for a worker at most. A request
	// beyond that is dropped.
	autoProvisionQueueLength = 64
	// autoProvisionTimeout bounds the creation of one tenant CA in the background.
	autoProvisionTimeout = 30 * time.Second
	// autoProvisionDropLogInterval is the pause between two log lines about dropped
	// requests.
	autoProvisionDropLogInterval = time.Minute
)

// AutoProvisioner creates the CAs of tenants in the background, for the callers that
// must not wait for it and must not fail with it: a request that makes a tenant need a
// CA (its config asks for certificates, one of its charge stations is registered with
// the certificate security profile) asks for the CA and goes on.
//
// The work is bounded: a few CAs are created at a time, a few dozen orgs wait, and a
// request beyond that is dropped and logged. Nothing is lost with it: the next request
// for the org asks again, and the CA is created at the latest when the first certificate
// of the org is signed.
//
// A nil *AutoProvisioner does nothing, so whoever has none calls it all the same.
type AutoProvisioner struct {
	// ensure creates the CA of the org when it has none.
	ensure  func(ctx context.Context, orgId string) error
	timeout time.Duration
	queue   chan string

	mu sync.Mutex
	// pending are the orgs that wait for a worker or are with one.
	pending map[string]struct{}
	// stopped says that Run has ended: nothing is taken from the queue any more.
	stopped bool
	// droppedAt is when a dropped request was logged last, and dropped counts the
	// requests that were dropped since.
	droppedAt time.Time
	dropped   int

	// notReady logs, once, that the manager cannot create the CA of a tenant.
	notReady sync.Once
}

// NewAutoProvisioner returns an AutoProvisioner that creates the CAs with the
// provisioner. Run must be running for anything to happen.
func NewAutoProvisioner(provisioner *TenantCAProvisioner) *AutoProvisioner {
	return newAutoProvisioner(func(ctx context.Context, orgId string) error {
		_, err := provisioner.EnsureTenantIntermediate(ctx, orgId)
		return err
	})
}

func newAutoProvisioner(ensure func(ctx context.Context, orgId string) error) *AutoProvisioner {
	return &AutoProvisioner{
		ensure:  ensure,
		timeout: autoProvisionTimeout,
		queue:   make(chan string, autoProvisionQueueLength),
		pending: map[string]struct{}{},
	}
}

// RequestTenantCA asks for the CA of the org to be created in the background when the
// org has none. It never blocks and never fails: an org that is waiting already is not
// queued twice, and a request that finds the queue full is dropped.
func (a *AutoProvisioner) RequestTenantCA(orgId string) {
	if a == nil {
		return
	}
	orgId, err := canonicalOrg(orgId)
	if err != nil {
		slog.Debug("tenant CA: a request for an org without an id is ignored")
		return
	}

	a.mu.Lock()
	defer a.mu.Unlock()
	if a.stopped {
		return
	}
	if _, waiting := a.pending[orgId]; waiting {
		return
	}
	select {
	case a.queue <- orgId:
		a.pending[orgId] = struct{}{}
	default:
		a.dropped++
		if now := time.Now(); now.Sub(a.droppedAt) >= autoProvisionDropLogInterval {
			slog.Warn("tenant CA: too many tenant CAs wait to be created in the background, requests are dropped: the next request for the org asks again",
				"dropped", a.dropped, "org_id", orgId)
			a.droppedAt, a.dropped = now, 0
		}
	}
}

// Run creates the CAs that are asked for until ctx ends, and returns when the work that
// was going on then has ended too. What still waits is dropped. A nil *AutoProvisioner
// has nothing to run and returns at once.
func (a *AutoProvisioner) Run(ctx context.Context) {
	if a == nil {
		return
	}
	var workers sync.WaitGroup
	for range autoProvisionWorkers {
		workers.Add(1)
		go func() {
			defer workers.Done()
			for {
				select {
				case <-ctx.Done():
					return
				case orgId := <-a.queue:
					if ctx.Err() != nil {
						// both were ready: nothing is started after the end
						return
					}
					a.provision(ctx, orgId)
					a.mu.Lock()
					delete(a.pending, orgId)
					a.mu.Unlock()
				}
			}
		}()
	}
	workers.Wait()

	a.mu.Lock()
	a.stopped = true
	a.mu.Unlock()
}

// provision creates the CA of one org. It is detached from the request that asked for
// it: ctx is the one of Run, and the work has its own time limit.
func (a *AutoProvisioner) provision(ctx context.Context, orgId string) {
	ctx, cancel := context.WithTimeout(ctx, a.timeout)
	defer cancel()

	err := a.ensure(ctx, orgId)
	switch {
	case err == nil:
	case errors.Is(err, ErrNoIssuingCA), errors.Is(err, store.ErrNotImplemented):
		// a manager that does not run a station PKI: that is no error
		a.notReady.Do(func() {
			slog.Debug("tenant CA: none is created in the background", "reason", err)
		})
	case errors.Is(err, context.Canceled):
		slog.Debug("tenant CA: the creation in the background was stopped", "org_id", orgId)
	default:
		slog.Warn("tenant CA: not created in the background, the next request for the org tries again", "org_id", orgId, "err", err)
	}
}
