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

// Provider hands out the file service. The service is there from the start when it could
// be made while the manager started. When it could not be made because Vault did not give
// a secret, the manager starts without it, so that the charge stations are served:
// Service answers ErrNotReady, and Run tries again until the service is made. Whoever
// needs the service asks for it each time and does not keep it, because it can come later.
//
// Make one with NewProvider or NewDeferredProvider. It is safe for concurrent use.
type Provider struct {
	// RetryPause and RetryMax are the first and the longest pause between two tries of
	// Run. Set them before Run is called.
	RetryPause time.Duration
	RetryMax   time.Duration

	build func(ctx context.Context) (*Service, error)

	mu      sync.RWMutex
	service *Service
	// cause is why the last try made no service
	cause error
}

// NewProvider returns the provider of a file service that is made.
func NewProvider(service *Service) (*Provider, error) {
	if service == nil {
		return nil, errors.New("files: no file service")
	}
	return &Provider{RetryPause: DefaultProviderRetryPause, RetryMax: DefaultProviderRetryMax, service: service}, nil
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
	return &Provider{RetryPause: DefaultProviderRetryPause, RetryMax: DefaultProviderRetryMax, build: build, cause: cause}, nil
}

// Service returns the file service. While it is not made the error wraps ErrNotReady and
// the reason of the last try, which names configuration keys and references and never the
// value of a secret. A caller that answers a request says that the file service is not
// available now and keeps the reason for the log.
func (p *Provider) Service() (*Service, error) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	if p.service == nil {
		return nil, fmt.Errorf("%w: %w", ErrNotReady, p.cause)
	}
	return p.service, nil
}

// Ready reports whether the file service is made.
func (p *Provider) Ready() bool {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.service != nil
}

// Run tries to make the file service until it is made or ctx ends: first after
// RetryPause, then after twice the pause of the try before, RetryMax at most. Each try
// that fails is logged. It returns at once when the service is there already. Every
// replica of the manager runs it for itself: each one reads the secrets on its own.
func (p *Provider) Run(ctx context.Context) {
	if p.Ready() {
		return
	}
	pause := p.RetryPause
	if pause <= 0 {
		pause = DefaultProviderRetryPause
	}
	longest := max(p.RetryMax, pause)
	for {
		timer := time.NewTimer(pause)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}

		service, err := p.build(ctx)
		if err == nil && service == nil {
			err = errors.New("no file service was made")
		}
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			pause = min(2*pause, longest)
			p.mu.Lock()
			p.cause = err
			p.mu.Unlock()
			slog.Error("the file service is still off: it could not be made, and the manager tries again",
				"retry_in", pause.String(), "err", err)
			continue
		}
		p.mu.Lock()
		p.service = service
		p.cause = nil
		p.mu.Unlock()
		slog.Info("the file service is on: it could be made now")
		return
	}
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
