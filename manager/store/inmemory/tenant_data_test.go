// SPDX-License-Identifier: Apache-2.0

package inmemory_test

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/utils/clock"
	clocktesting "k8s.io/utils/clock/testing"

	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/store/inmemory"
	"github.com/thoughtworks/maeve-csms/manager/store/storetest"
)

func TestTenantDataJobStore(t *testing.T) {
	storetest.TestTenantDataJobStore(t, func(t *testing.T) store.Engine {
		return inmemory.NewStore(clock.RealClock{})
	})
}

func TestTenantDataStore(t *testing.T) {
	storetest.TestTenantDataStore(t, func(t *testing.T) store.Engine {
		return inmemory.NewStore(clock.RealClock{})
	})
}

func TestTenantArchiveStore(t *testing.T) {
	storetest.TestTenantArchiveStore(t, func(t *testing.T) store.Engine {
		return inmemory.NewStore(clock.RealClock{})
	})
}

// The time of a job that gives none is the time of the clock of the store, to the
// microsecond.
func TestTenantDataJobStoreUsesTheClockOfTheStore(t *testing.T) {
	now := time.Date(2026, 12, 12, 9, 0, 0, 123456789, time.UTC)
	s := inmemory.NewStore(clocktesting.NewFakePassiveClock(now))

	job, created, err := s.CreateTenantDataJob(context.Background(), &store.TenantDataJob{
		OrgId: "0193b2c4-0000-7000-8000-0000000000a1", Kind: store.TenantDataJobExport, RequestedBy: "svc:provisioner",
	})
	require.NoError(t, err)
	require.True(t, created)
	assert.Equal(t, time.Date(2026, 12, 12, 9, 0, 0, 123456000, time.UTC), job.CreatedAt)
}

// Every dataset can be exported by this store: one that is added to the registry and not
// to this store is an error of the export, not a file without rows.
func TestEveryTenantDatasetIsExported(t *testing.T) {
	s := inmemory.NewStore(clock.RealClock{})
	for i := range store.TenantDatasets {
		name := store.TenantDatasets[i].Name
		count, err := s.ExportTenantDataset(context.Background(), "0193b2c4-0000-7000-8000-0000000000a1", name,
			func(json.RawMessage) error { return nil })
		require.NoError(t, err, string(name))
		assert.Zero(t, count, string(name))
	}
}

func TestTenantPurgeStore(t *testing.T) {
	storetest.TestTenantPurgeStore(t, func(t *testing.T) store.Engine {
		return inmemory.NewStore(clock.RealClock{})
	})
}
