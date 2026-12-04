// SPDX-License-Identifier: Apache-2.0

package msglog_test

import (
	"context"
	"encoding/json"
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

// recordingStore records the maintenance calls and answers them with the errors it is
// given.
type recordingStore struct {
	store.MessageLogStore
	ensureFrom []time.Time
	ensureDays []int
	pruneAt    []time.Time
	ensureErr  error
	pruneErr   error
	removed    int
}

func (s *recordingStore) EnsureMessageLogPartitions(_ context.Context, from time.Time, days int) error {
	s.ensureFrom = append(s.ensureFrom, from)
	s.ensureDays = append(s.ensureDays, days)
	return s.ensureErr
}

func (s *recordingStore) PruneMessageLog(_ context.Context, before time.Time) (int, error) {
	s.pruneAt = append(s.pruneAt, before)
	return s.removed, s.pruneErr
}

func TestMaintain(t *testing.T) {
	ctx := context.Background()
	paris, err := time.LoadLocation("Europe/Paris")
	require.NoError(t, err)
	// 2026-12-04 00:30 in Paris is 2026-12-03 23:30 UTC: today is the 3rd
	clk := clockTest.NewFakePassiveClock(time.Date(2026, 12, 4, 0, 30, 0, 0, paris))

	t.Run("creates yesterday to today+precreate and prunes before today-retention", func(t *testing.T) {
		s := &recordingStore{removed: 2}
		require.NoError(t, msglog.Maintain(ctx, s, clk, 90, 3))
		assert.Equal(t, []time.Time{time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC)}, s.ensureFrom)
		assert.Equal(t, []int{5}, s.ensureDays, "yesterday, today and 3 days ahead")
		assert.Equal(t, []time.Time{time.Date(2026, 9, 4, 0, 0, 0, 0, time.UTC)}, s.pruneAt)
	})

	t.Run("no day ahead", func(t *testing.T) {
		s := &recordingStore{}
		require.NoError(t, msglog.Maintain(ctx, s, clk, 1, 0))
		assert.Equal(t, []int{2}, s.ensureDays)
		assert.Equal(t, []time.Time{time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC)}, s.pruneAt)
	})

	t.Run("prunes when the partitions cannot be created, and returns both errors", func(t *testing.T) {
		ensureErr, pruneErr := errors.New("ensure failed"), errors.New("prune failed")
		s := &recordingStore{ensureErr: ensureErr, pruneErr: pruneErr}
		err := msglog.Maintain(ctx, s, clk, 90, 3)
		assert.ErrorIs(t, err, ensureErr)
		assert.ErrorIs(t, err, pruneErr)
		assert.Len(t, s.pruneAt, 1)

		s = &recordingStore{ensureErr: ensureErr}
		err = msglog.Maintain(ctx, s, clk, 90, 3)
		assert.ErrorIs(t, err, ensureErr)
		assert.Len(t, s.pruneAt, 1)

		s = &recordingStore{pruneErr: pruneErr}
		assert.ErrorIs(t, msglog.Maintain(ctx, s, clk, 90, 3), pruneErr)
	})

	t.Run("settings that are not valid", func(t *testing.T) {
		s := &recordingStore{}
		assert.Error(t, msglog.Maintain(ctx, s, clk, 0, 3))
		assert.Error(t, msglog.Maintain(ctx, s, clk, -1, 3))
		assert.Error(t, msglog.Maintain(ctx, s, clk, 90, -1))
		assert.Empty(t, s.ensureFrom)
		assert.Empty(t, s.pruneAt)
	})
}

func TestMaintainTheInMemoryLog(t *testing.T) {
	ctx := context.Background()
	clk := clockTest.NewFakePassiveClock(time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC))
	s := inmemory.NewStore(clk)
	entry := func(ts time.Time, messageId string) *store.MessageLogEntry {
		return &store.MessageLogEntry{
			Timestamp:   ts,
			OrgId:       "0193b2c4-0000-7000-8000-0000000000a1",
			StationKey:  "k7f2.cs001",
			OcppVersion: "1.6",
			Direction:   store.MessageDirectionIn,
			MessageType: store.MessageLogTypeCall,
			Action:      "Heartbeat",
			MessageId:   messageId,
			Payload:     json.RawMessage(`{}`),
		}
	}
	require.NoError(t, s.AppendMessageLog(ctx, []*store.MessageLogEntry{
		entry(time.Date(2026, 12, 1, 23, 59, 59, 0, time.UTC), "old"),
		entry(time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC), "kept"),
		entry(time.Date(2026, 12, 4, 9, 0, 0, 0, time.UTC), "today"),
	}))

	maintenance := &msglog.Maintenance{Store: s, Clock: clk, RetentionDays: 2, PrecreateDays: 3}
	require.NoError(t, maintenance.Run(ctx))

	page, err := s.QueryMessageLog(ctx, store.MessageLogQuery{
		OrgId:      "0193b2c4-0000-7000-8000-0000000000a1",
		StationKey: "k7f2.cs001",
		From:       time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC),
		To:         time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC),
		Limit:      10,
	})
	require.NoError(t, err)
	var ids []string
	for _, e := range page.Entries {
		ids = append(ids, e.MessageId)
	}
	assert.Equal(t, []string{"today", "kept"}, ids)
}

func TestMaintenanceJob(t *testing.T) {
	s := &recordingStore{}
	maintenance := &msglog.Maintenance{
		Store:         s,
		Clock:         clockTest.NewFakePassiveClock(time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC)),
		RetentionDays: 30,
		PrecreateDays: 1,
	}
	job := maintenance.Job()
	assert.Equal(t, "message-log-maintenance", job.Name)
	assert.Equal(t, time.Hour, job.Interval)
	require.NoError(t, job.Run(context.Background()))
	assert.Equal(t, []int{3}, s.ensureDays)
	assert.Equal(t, []time.Time{time.Date(2026, 11, 4, 0, 0, 0, 0, time.UTC)}, s.pruneAt)
}
