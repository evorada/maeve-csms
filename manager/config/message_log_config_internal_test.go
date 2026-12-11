// SPDX-License-Identifier: Apache-2.0

package config

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	clockTest "k8s.io/utils/clock/testing"

	"github.com/thoughtworks/maeve-csms/manager/msglog"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/store/inmemory"
)

// countingMessageLog counts the maintenance calls and fails them with err.
type countingMessageLog struct {
	store.MessageLogStore
	ensured, pruned int
	err             error
}

func (s *countingMessageLog) EnsureMessageLogPartitions(context.Context, time.Time, int) error {
	s.ensured++
	return s.err
}

func (s *countingMessageLog) PruneMessageLog(context.Context, time.Time) (int, error) {
	s.pruned++
	return 0, s.err
}

func TestGetMessageLogMaintenance(t *testing.T) {
	cfg := &MessageLogConfig{RetentionDays: 30, PrecreateDays: 2, MemoryCapacity: 5}
	engine := inmemory.NewStore(clockTest.NewFakePassiveClock(time.Now()))

	assert.Nil(t, getMessageLogMaintenance(cfg, "firestore", engine), "Firestore has no message log")
	for _, storageType := range []string{"postgres", "in_memory"} {
		maintenance := getMessageLogMaintenance(cfg, storageType, engine)
		require.NotNil(t, maintenance, storageType)
		assert.Same(t, engine, maintenance.Store)
		assert.NotNil(t, maintenance.Clock)
		assert.Equal(t, 30, maintenance.RetentionDays)
		assert.Equal(t, 2, maintenance.PrecreateDays)
	}
}

func TestStartMessageLog(t *testing.T) {
	ctx := context.Background()
	maintenance := func(s store.MessageLogStore) *msglog.Maintenance {
		return &msglog.Maintenance{Store: s, Clock: clockTest.NewFakePassiveClock(time.Now()), RetentionDays: 90, PrecreateDays: 3}
	}

	t.Run("runs once with PostgreSQL", func(t *testing.T) {
		s := &countingMessageLog{}
		require.NoError(t, startMessageLog(ctx, "postgres", maintenance(s)))
		assert.Equal(t, 1, s.ensured)
		assert.Equal(t, 1, s.pruned)
	})

	t.Run("an error with PostgreSQL stops the startup", func(t *testing.T) {
		failure := errors.New("no database")
		s := &countingMessageLog{err: failure}
		err := startMessageLog(ctx, "postgres", maintenance(s))
		assert.ErrorIs(t, err, failure)
		assert.ErrorContains(t, err, "prepare the message log")
	})

	t.Run("does not run with another storage", func(t *testing.T) {
		s := &countingMessageLog{err: errors.New("not called")}
		require.NoError(t, startMessageLog(ctx, "in_memory", maintenance(s)))
		require.NoError(t, startMessageLog(ctx, "firestore", nil))
		assert.Zero(t, s.ensured)
		assert.Zero(t, s.pruned)
	})
}
