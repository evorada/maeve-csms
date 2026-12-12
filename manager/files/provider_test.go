// SPDX-License-Identifier: Apache-2.0

package files_test

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/utils/clock"

	"github.com/thoughtworks/maeve-csms/manager/files"
)

// providerService returns a file service on stores in memory.
func providerService(t *testing.T) *files.Service {
	t.Helper()
	engine := newTenants(t)
	service, err := files.NewService(engine, files.NewMemoryObjectStore(), engine, clock.RealClock{}, serviceConfig())
	require.NoError(t, err)
	return service
}

// runProvider runs the provider with short pauses and returns a function that waits for
// Run to return.
func runProvider(t *testing.T, ctx context.Context, provider *files.Provider) (wait func()) {
	t.Helper()
	provider.RetryPause, provider.RetryMax = 2*time.Millisecond, 8*time.Millisecond
	done := make(chan struct{})
	go func() {
		defer close(done)
		provider.Run(ctx)
	}()
	return func() {
		t.Helper()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Fatal("Run did not return")
		}
	}
}

func TestProviderOfAServiceThatIsMade(t *testing.T) {
	service := providerService(t)
	provider, err := files.NewProvider(service)
	require.NoError(t, err)

	assert.True(t, provider.Ready())
	got, err := provider.Service()
	require.NoError(t, err)
	assert.Same(t, service, got)

	// nothing to wait for: Run returns at once, also with a context that never ends
	runProvider(t, context.Background(), provider)()

	job := provider.Job()
	assert.Equal(t, files.RetentionJobName, job.Name)
	assert.Equal(t, files.RetentionJobInterval, job.Interval)
	require.NoError(t, job.Run(context.Background()))

	_, err = files.NewProvider(nil)
	require.Error(t, err)
}

func TestDeferredProviderNeedsABuildAndACause(t *testing.T) {
	build := func(context.Context) (*files.Service, error) { return nil, nil }
	_, err := files.NewDeferredProvider(nil, errors.New("vault is down"))
	require.Error(t, err)
	_, err = files.NewDeferredProvider(build, nil)
	require.Error(t, err)
}

func TestDeferredProviderTriesUntilTheServiceIsMade(t *testing.T) {
	service := providerService(t)
	var (
		mu    sync.Mutex
		tries int
		// release lets the fourth try succeed
		release = make(chan struct{})
	)
	build := func(context.Context) (*files.Service, error) {
		mu.Lock()
		defer mu.Unlock()
		tries++
		switch tries {
		case 1:
			return nil, errors.New("vault still sealed")
		case 2:
			// no service and no error is not a service
			return nil, nil
		}
		select {
		case <-release:
			return service, nil
		default:
			return nil, errors.New("vault answered 503")
		}
	}
	provider, err := files.NewDeferredProvider(build, errors.New("vault is down"))
	require.NoError(t, err)

	assert.False(t, provider.Ready())
	got, err := provider.Service()
	assert.Nil(t, got)
	require.ErrorIs(t, err, files.ErrNotReady)
	assert.ErrorContains(t, err, "vault is down", "the reason of the try at startup")

	// the retention has nothing to work with, and does not fail the job
	require.NoError(t, provider.Job().Run(context.Background()))

	wait := runProvider(t, context.Background(), provider)
	require.Eventually(t, func() bool {
		_, err := provider.Service()
		return err != nil && errors.Is(err, files.ErrNotReady) && err.Error() == files.ErrNotReady.Error()+": vault answered 503"
	}, 10*time.Second, time.Millisecond, "the reason is that of the last try")
	assert.False(t, provider.Ready())

	close(release)
	wait()
	assert.True(t, provider.Ready())
	got, err = provider.Service()
	require.NoError(t, err)
	assert.Same(t, service, got)
	require.NoError(t, provider.Job().Run(context.Background()))

	mu.Lock()
	made := tries
	mu.Unlock()
	// once the service is made nothing is tried any more
	time.Sleep(30 * time.Millisecond)
	mu.Lock()
	assert.Equal(t, made, tries)
	mu.Unlock()
}

func TestDeferredProviderStopsWithItsContext(t *testing.T) {
	var tries atomic.Int32
	build := func(context.Context) (*files.Service, error) {
		tries.Add(1)
		return nil, errors.New("vault is down")
	}
	provider, err := files.NewDeferredProvider(build, errors.New("vault is down"))
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(context.Background())
	wait := runProvider(t, ctx, provider)
	require.Eventually(t, func() bool { return tries.Load() >= 2 }, 10*time.Second, time.Millisecond)
	cancel()
	wait()
	assert.False(t, provider.Ready())

	// a context that is over before the first pause: nothing is tried
	before := tries.Load()
	runProvider(t, ctx, provider)()
	assert.Equal(t, before, tries.Load())
}
