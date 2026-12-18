// SPDX-License-Identifier: Apache-2.0

package files

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"golang.org/x/exp/slog"

	"github.com/thoughtworks/maeve-csms/manager/jobs"
)

// ErrNotReady is returned by Provider.Service while the file service could not be made.
var ErrNotReady = errors.New("the file service is not ready")

const (
	// DefaultProviderRetryPause is the pause before a Provider tries again to make the
	// file service, and DefaultProviderRetryMax the longest pause: each pause is twice
	// the one before.
	DefaultProviderRetryPause = 5 * time.Second
	DefaultProviderRetryMax   = time.Minute
)

// deferred hands out a value that is made when the manager starts or, when it could not be
// made then, later. It is what Provider and ArchiveProvider have in common: get answers
// with an error until the value is made, and Run tries again until it is. Whoever needs
// the value asks for it each time and does not keep it, because it can come later. It is
// safe for concurrent use.
type deferred[T any] struct {
	// RetryPause and RetryMax are the first and the longest pause between two tries of
	// Run. Set them before Run is called.
	RetryPause time.Duration
	RetryMax   time.Duration

	// what names the value in the log, and notReady is the error of get while it is not
	// made
	what     string
	notReady error
	// build makes the value, and says whether it made one
	build func(ctx context.Context) (T, bool, error)

	mu    sync.RWMutex
	value T
	made  bool
	// cause is why the last try made no value
	cause error
}

// get returns the value. While it is not made the error wraps notReady and the reason of
// the last try.
func (d *deferred[T]) get() (T, error) {
	d.mu.RLock()
	defer d.mu.RUnlock()
	if !d.made {
		var none T
		return none, fmt.Errorf("%w: %w", d.notReady, d.cause)
	}
	return d.value, nil
}

// Ready reports whether what the provider hands out is made.
func (d *deferred[T]) Ready() bool {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return d.made
}

// Run tries to make what the provider hands out until it is made or ctx ends: first after
// RetryPause, then after twice the pause of the try before, RetryMax at most. Each try
// that fails is logged. It returns at once when it is there already. Every replica of the
// manager runs it for itself: each one reads the secrets on its own.
func (d *deferred[T]) Run(ctx context.Context) {
	if d.Ready() {
		return
	}
	pause := d.RetryPause
	if pause <= 0 {
		pause = DefaultProviderRetryPause
	}
	longest := max(d.RetryMax, pause)
	for {
		timer := time.NewTimer(pause)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}

		value, made, err := d.build(ctx)
		if err == nil && !made {
			err = fmt.Errorf("no %s was made", d.what)
		}
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			pause = min(2*pause, longest)
			d.mu.Lock()
			d.cause = err
			d.mu.Unlock()
			slog.Error("the "+d.what+" is still off: it could not be made, and the manager tries again",
				"retry_in", pause.String(), "err", err)
			continue
		}
		d.mu.Lock()
		d.value, d.made = value, true
		d.cause = nil
		d.mu.Unlock()
		slog.Info("the " + d.what + " is on: it could be made now")
		return
	}
}

// Provider hands out the file service. The service is there from the start when it could
// be made while the manager started. When it could not be made because Vault did not give
// a secret, the manager starts without it, so that the charge stations are served:
// Service answers ErrNotReady, and Run tries again until the service is made. Whoever
// needs the service asks for it each time and does not keep it, because it can come later.
//
// Make one with NewProvider or NewDeferredProvider. It is safe for concurrent use.
type Provider struct {
	deferred[*Service]
}

func newProvider() *Provider {
	return &Provider{deferred[*Service]{
		RetryPause: DefaultProviderRetryPause,
		RetryMax:   DefaultProviderRetryMax,
		what:       "file service",
		notReady:   ErrNotReady,
	}}
}

// NewProvider returns the provider of a file service that is made.
func NewProvider(service *Service) (*Provider, error) {
	if service == nil {
		return nil, errors.New("files: no file service")
	}
	p := newProvider()
	p.value, p.made = service, true
	return p, nil
}

// NewDeferredProvider returns the provider of a file service that could not be made yet:
// cause says why, and build is what Run calls to try again. build must be safe to call
// more than once and must not put the value of a secret into its error, which is logged.
func NewDeferredProvider(build func(ctx context.Context) (*Service, error), cause error) (*Provider, error) {
	switch {
	case build == nil:
		return nil, errors.New("files: nothing to make the file service with")
	case cause == nil:
		return nil, errors.New("files: no reason why the file service is not made")
	}
	p := newProvider()
	p.build = func(ctx context.Context) (*Service, bool, error) {
		service, err := build(ctx)
		return service, service != nil, err
	}
	p.cause = cause
	return p, nil
}

// Service returns the file service. While it is not made the error wraps ErrNotReady and
// the reason of the last try, which names configuration keys and references and never the
// value of a secret. A caller that answers a request says that the file service is not
// available now and keeps the reason for the log.
func (p *Provider) Service() (*Service, error) {
	return p.get()
}

// Job returns the job that runs Service.EnforceRetention every RetentionJobInterval. A run
// while the file service is not made does nothing: no file can be deleted without the
// object store, and the next run comes.
func (p *Provider) Job() jobs.Job {
	return jobs.Job{Name: RetentionJobName, Interval: RetentionJobInterval, Run: func(ctx context.Context) error {
		service, err := p.Service()
		if err != nil {
			return nil
		}
		return service.EnforceRetention(ctx)
	}}
}
