// SPDX-License-Identifier: Apache-2.0

package inmemory_test

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/utils/clock"

	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/store/inmemory"
	"github.com/thoughtworks/maeve-csms/manager/store/storetest"
)

func TestMessageLogStore(t *testing.T) {
	storetest.TestMessageLogStore(t, func(t *testing.T) store.Engine {
		return inmemory.NewStore(clock.RealClock{})
	})
}

const messageLogOrg = "0193b2c4-0000-7000-8000-0000000000a1"

var messageLogDay = time.Date(2026, 11, 28, 0, 0, 0, 0, time.UTC)

func heartbeat(ts time.Time, messageId string) *store.MessageLogEntry {
	return &store.MessageLogEntry{
		Timestamp: ts, OrgId: messageLogOrg, StationKey: "cs001", OcppVersion: "1.6",
		Direction: store.MessageDirectionIn, MessageType: store.MessageLogTypeCall,
		Action: "Heartbeat", MessageId: messageId, Payload: json.RawMessage(`{}`),
	}
}

// messageIds returns the message ids of the frames of the station on the day of the
// tests, the newest first.
func messageIds(t *testing.T, s *inmemory.Store) []string {
	t.Helper()
	page, err := s.QueryMessageLog(context.Background(), store.MessageLogQuery{
		OrgId: messageLogOrg, StationKey: "cs001", From: messageLogDay.AddDate(0, 0, -7), To: messageLogDay.AddDate(0, 0, 7),
		Limit: store.MaxMessageLogQueryLimit,
	})
	require.NoError(t, err)
	ids := []string{}
	for _, e := range page.Entries {
		ids = append(ids, e.MessageId)
	}
	return ids
}

func TestMessageLogKeepsTheNewestEntries(t *testing.T) {
	ctx := context.Background()
	s := inmemory.NewStore(clock.RealClock{}, inmemory.WithMessageLogCapacity(3))

	// the entries are kept in the order in which they came, whatever their times
	require.NoError(t, s.AppendMessageLog(ctx, []*store.MessageLogEntry{
		heartbeat(messageLogDay.Add(3*time.Hour), "m1"),
		heartbeat(messageLogDay.Add(1*time.Hour), "m2"),
	}))
	assert.Equal(t, []string{"m1", "m2"}, messageIds(t, s))

	require.NoError(t, s.AppendMessageLog(ctx, []*store.MessageLogEntry{
		heartbeat(messageLogDay.Add(2*time.Hour), "m3"),
		heartbeat(messageLogDay.Add(4*time.Hour), "m4"),
	}))
	assert.Equal(t, []string{"m4", "m3", "m2"}, messageIds(t, s), "m1 was replaced")

	// a batch larger than the capacity leaves its last entries
	var batch []*store.MessageLogEntry
	for i := 5; i <= 9; i++ {
		batch = append(batch, heartbeat(messageLogDay.Add(time.Duration(i)*time.Hour), fmt.Sprintf("m%d", i)))
	}
	require.NoError(t, s.AppendMessageLog(ctx, batch))
	assert.Equal(t, []string{"m9", "m8", "m7"}, messageIds(t, s))
	for i, e := range batch {
		assert.Equal(t, int64(i+5), e.Id, "every entry gets an id, also one that is replaced at once")
	}

	// after a prune the buffer fills up again before it replaces anything
	removed, err := s.PruneMessageLog(ctx, messageLogDay.AddDate(0, 0, 1))
	require.NoError(t, err)
	assert.Equal(t, 3, removed)
	assert.Empty(t, messageIds(t, s))
	require.NoError(t, s.AppendMessageLog(ctx, []*store.MessageLogEntry{
		heartbeat(messageLogDay, "n1"), heartbeat(messageLogDay, "n2"), heartbeat(messageLogDay, "n3"), heartbeat(messageLogDay, "n4"),
	}))
	assert.Equal(t, []string{"n4", "n3", "n2"}, messageIds(t, s))

	// a capacity of one keeps the last entry
	one := inmemory.NewStore(clock.RealClock{}, inmemory.WithMessageLogCapacity(1))
	require.NoError(t, one.AppendMessageLog(ctx, []*store.MessageLogEntry{heartbeat(messageLogDay, "o1"), heartbeat(messageLogDay, "o2")}))
	assert.Equal(t, []string{"o2"}, messageIds(t, one))
}

func TestMessageLogDefaultCapacity(t *testing.T) {
	ctx := context.Background()
	s := inmemory.NewStore(clock.RealClock{})
	batch := make([]*store.MessageLogEntry, inmemory.DefaultMessageLogCapacity+1)
	for i := range batch {
		batch[i] = heartbeat(messageLogDay.Add(time.Duration(i)*time.Second), fmt.Sprintf("m%05d", i))
	}
	require.NoError(t, s.AppendMessageLog(ctx, batch))
	frames, err := s.GetMessageExchange(ctx, messageLogOrg, "cs001", "m00000", messageLogDay, time.Hour)
	require.NoError(t, err)
	assert.Empty(t, frames, "the first entry was replaced")
	frames, err = s.GetMessageExchange(ctx, messageLogOrg, "cs001", "m00001", messageLogDay, time.Hour)
	require.NoError(t, err)
	assert.Len(t, frames, 1)
}

func TestMessageLogPruneReturnsTheEntriesItRemoved(t *testing.T) {
	ctx := context.Background()
	s := inmemory.NewStore(clock.RealClock{})
	require.NoError(t, s.AppendMessageLog(ctx, []*store.MessageLogEntry{
		heartbeat(messageLogDay.Add(-time.Microsecond), "old1"),
		heartbeat(messageLogDay.AddDate(0, 0, -3), "old2"),
		heartbeat(messageLogDay, "kept1"),
		heartbeat(messageLogDay.Add(23*time.Hour), "kept2"),
	}))

	removed, err := s.PruneMessageLog(ctx, messageLogDay.Add(23*time.Hour+59*time.Minute))
	require.NoError(t, err)
	assert.Equal(t, 2, removed)
	assert.Equal(t, []string{"kept2", "kept1"}, messageIds(t, s))

	removed, err = s.PruneMessageLog(ctx, messageLogDay)
	require.NoError(t, err)
	assert.Zero(t, removed)
}

func TestMessageLogCapacityMustBePositive(t *testing.T) {
	assert.PanicsWithValue(t, "inmemory: the message log capacity must be at least 1, got 0", func() {
		inmemory.WithMessageLogCapacity(0)
	})
	assert.Panics(t, func() { inmemory.WithMessageLogCapacity(-5) })
}
