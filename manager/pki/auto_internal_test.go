// SPDX-License-Identifier: Apache-2.0

package pki

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thoughtworks/maeve-csms/manager/store"
)

const autoTestTimeout = 30 * time.Second

// autoOrg is the id of the nth org of a test.
func autoOrg(n int) string {
	return fmt.Sprintf("0193b2c4-0000-7000-8000-%012d", n)
}

// autoWork is the work of an AutoProvisioner in a test: it records the orgs, and waits
// for the test when it is told to.
type autoWork struct {
	mu      sync.Mutex
	orgIds  []string
	started chan string
	// release is nil for work that does not wait
	release chan struct{}
	err     error
}

func (w *autoWork) ensure(ctx context.Context, orgId string) error {
	w.mu.Lock()
	w.orgIds = append(w.orgIds, orgId)
	w.mu.Unlock()
	if w.started != nil {
		w.started <- orgId
	}
	if w.release != nil {
		select {
		case <-w.release:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return w.err
}

func (w *autoWork) calls() []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return append([]string(nil), w.orgIds...)
}

// runAuto runs the provisioner until the test ends, and returns a function that stops it
// and waits for it.
func runAuto(t *testing.T, a *AutoProvisioner) (stop func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		a.Run(ctx)
	}()
	var once sync.Once
	stop = func() {
		once.Do(func() {
			cancel()
			select {
			case <-done:
			case <-time.After(autoTestTimeout):
				t.Error("the provisioner did not stop")
			}
		})
	}
	t.Cleanup(stop)
	return stop
}

func (a *AutoProvisioner) waiting() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return len(a.pending)
}

func requireIdle(t *testing.T, a *AutoProvisioner) {
	t.Helper()
	require.Eventually(t, func() bool { return a.waiting() == 0 }, autoTestTimeout, time.Millisecond)
}

func TestAutoProvisionerCreatesWhatIsAskedFor(t *testing.T) {
	work := &autoWork{}
	a := newAutoProvisioner(work.ensure)
	// what is asked before it runs waits
	a.RequestTenantCA(strings.ToUpper(autoOrg(1)))
	assert.Empty(t, work.calls())
	runAuto(t, a)
	a.RequestTenantCA(autoOrg(2))
	requireIdle(t, a)
	assert.ElementsMatch(t, []string{autoOrg(1), autoOrg(2)}, work.calls(), "with the org id in its canonical form")

	// an org can be asked for again once its work is done
	a.RequestTenantCA(autoOrg(1))
	requireIdle(t, a)
	assert.Len(t, work.calls(), 3)
}

func TestAutoProvisionerIgnoresWhatIsNoOrg(t *testing.T) {
	var none *AutoProvisioner
	none.RequestTenantCA(autoOrg(1))

	work := &autoWork{}
	a := newAutoProvisioner(work.ensure)
	runAuto(t, a)
	a.RequestTenantCA("")
	a.RequestTenantCA("acme")
	assert.Zero(t, a.waiting())
	assert.Empty(t, work.calls())
}

func TestAutoProvisionerQueuesAnOrgOnce(t *testing.T) {
	work := &autoWork{started: make(chan string, 8), release: make(chan struct{})}
	a := newAutoProvisioner(work.ensure)
	runAuto(t, a)

	a.RequestTenantCA(autoOrg(1))
	require.Equal(t, autoOrg(1), <-work.started)
	// while its CA is being created
	for range 5 {
		a.RequestTenantCA(autoOrg(1))
	}
	assert.Equal(t, 1, a.waiting())
	close(work.release)
	requireIdle(t, a)
	assert.Equal(t, []string{autoOrg(1)}, work.calls())
}

func TestAutoProvisionerIsBounded(t *testing.T) {
	work := &autoWork{started: make(chan string, autoProvisionWorkers), release: make(chan struct{})}
	a := newAutoProvisioner(work.ensure)
	runAuto(t, a)

	// every worker has an org, and the queue is full
	for n := range autoProvisionWorkers {
		a.RequestTenantCA(autoOrg(n))
		<-work.started
	}
	for n := range autoProvisionQueueLength {
		a.RequestTenantCA(autoOrg(100 + n))
	}
	require.Equal(t, autoProvisionWorkers+autoProvisionQueueLength, a.waiting())
	assert.Len(t, work.calls(), autoProvisionWorkers, "no more are created at a time")

	// one more is dropped, and the caller does not wait
	returned := make(chan struct{})
	go func() {
		defer close(returned)
		a.RequestTenantCA(autoOrg(999))
		a.RequestTenantCA(autoOrg(998))
	}()
	select {
	case <-returned:
	case <-time.After(autoTestTimeout):
		t.Fatal("a request waited for the queue")
	}
	assert.Equal(t, autoProvisionWorkers+autoProvisionQueueLength, a.waiting())

	// the rest is done
	go func() {
		for range work.started {
		}
	}()
	close(work.release)
	requireIdle(t, a)
	close(work.started)
	calls := work.calls()
	assert.Len(t, calls, autoProvisionWorkers+autoProvisionQueueLength)
	assert.NotContains(t, calls, autoOrg(999))

	// and what was dropped can be asked for again
	work.started = nil
	a.RequestTenantCA(autoOrg(999))
	requireIdle(t, a)
	assert.Contains(t, work.calls(), autoOrg(999))
}

func TestAutoProvisionerGoesOnAfterAFailure(t *testing.T) {
	for name, err := range map[string]error{
		"no issuing CA":          fmt.Errorf("tenant CA: %w", ErrNoIssuingCA),
		"a storage without PKI":  fmt.Errorf("tenant CA: %w", store.ErrNotImplemented),
		"a key backend is down":  fmt.Errorf("tenant CA: %w", ErrKeyBackendUnavailable),
		"an org that is unknown": fmt.Errorf("tenant CA: %w", store.ErrNotFound),
		"anything else":          errors.New("the database is gone"),
	} {
		t.Run(name, func(t *testing.T) {
			work := &autoWork{err: err}
			a := newAutoProvisioner(work.ensure)
			runAuto(t, a)
			for n := range 3 {
				a.RequestTenantCA(autoOrg(n))
			}
			requireIdle(t, a)
			assert.Len(t, work.calls(), 3)
		})
	}
}

func TestAutoProvisionerBoundsTheTimeOfOneCA(t *testing.T) {
	// work that never ends by itself
	work := &autoWork{release: make(chan struct{})}
	a := newAutoProvisioner(work.ensure)
	a.timeout = 10 * time.Millisecond
	runAuto(t, a)

	a.RequestTenantCA(autoOrg(1))
	requireIdle(t, a)
	a.RequestTenantCA(autoOrg(2))
	requireIdle(t, a)
	assert.Equal(t, []string{autoOrg(1), autoOrg(2)}, work.calls())
}

func TestAutoProvisionerStopsAndWaitsForItsWork(t *testing.T) {
	var mu sync.Mutex
	ended := 0
	started := make(chan struct{}, autoProvisionWorkers)
	a := newAutoProvisioner(func(ctx context.Context, _ string) error {
		started <- struct{}{}
		<-ctx.Done()
		// the work ends a moment after it was told to
		time.Sleep(20 * time.Millisecond)
		mu.Lock()
		ended++
		mu.Unlock()
		return ctx.Err()
	})
	stop := runAuto(t, a)
	for n := range autoProvisionWorkers + 3 {
		a.RequestTenantCA(autoOrg(n))
	}
	for range autoProvisionWorkers {
		<-started
	}

	stop()
	mu.Lock()
	assert.Equal(t, autoProvisionWorkers, ended, "Run returns when the work that was going on has ended; what waited is dropped")
	mu.Unlock()

	// after that a request is ignored
	before := a.waiting()
	a.RequestTenantCA(autoOrg(500))
	assert.Equal(t, before, a.waiting())
}
