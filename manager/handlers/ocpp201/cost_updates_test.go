// SPDX-License-Identifier: Apache-2.0

package ocpp201_test

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	clockTest "k8s.io/utils/clock/testing"

	handlers "github.com/thoughtworks/maeve-csms/manager/handlers/ocpp201"
	types "github.com/thoughtworks/maeve-csms/manager/ocpp/ocpp201"
	"github.com/thoughtworks/maeve-csms/manager/schemas"
	"github.com/thoughtworks/maeve-csms/manager/store"
)

// recordingQueue is a command queue that keeps the commands that it is given, and fails
// them with err when it is set.
type recordingQueue struct {
	mu       sync.Mutex
	err      error
	commands []*store.Command
	calls    int
}

func (q *recordingQueue) Enqueue(_ context.Context, cmd *store.Command) (*store.Command, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.calls++
	if q.err != nil {
		return nil, q.err
	}
	q.commands = append(q.commands, cmd)
	return cmd, nil
}

// costs returns the CostUpdated that were queued: their total cost by transaction, in
// order.
func (q *recordingQueue) costs(t *testing.T) []types.CostUpdatedRequestJson {
	t.Helper()
	q.mu.Lock()
	defer q.mu.Unlock()
	var costs []types.CostUpdatedRequestJson
	for _, cmd := range q.commands {
		require.Equal(t, "CostUpdated", cmd.Action)
		var req types.CostUpdatedRequestJson
		require.NoError(t, json.Unmarshal(cmd.Payload, &req))
		costs = append(costs, req)
	}
	return costs
}

func costUpdated(transactionId string, totalCost float64) types.CostUpdatedRequestJson {
	return types.CostUpdatedRequestJson{TransactionId: transactionId, TotalCost: totalCost}
}

func newCostUpdates(queue *recordingQueue, clk *clockTest.FakePassiveClock) *handlers.CostUpdates {
	return &handlers.CostUpdates{Commands: queue, Interval: time.Minute, MinDelta: 0.01, Clock: clk}
}

// The cost so far goes to the station as a CostUpdated command of the org, which the
// schema of the request accepts.
func TestCostUpdatesQueuesACostUpdated(t *testing.T) {
	queue := &recordingQueue{}
	updates := newCostUpdates(queue, clockTest.NewFakePassiveClock(tariffClockTime))

	assert.True(t, updates.Send(context.Background(), tariffOrgA, tariffStation, "tx-1", 1.65))

	require.Len(t, queue.commands, 1)
	cmd := queue.commands[0]
	assert.Equal(t, tariffOrgA, cmd.OrgId)
	assert.Equal(t, tariffStation, cmd.StationKey)
	assert.Equal(t, "ocpp2.0.1", cmd.OcppVersion)
	assert.Equal(t, "CostUpdated", cmd.Action)
	require.NotNil(t, cmd.Actor)
	assert.Equal(t, "svc:running-cost", *cmd.Actor)
	assert.JSONEq(t, `{"totalCost":1.65,"transactionId":"tx-1"}`, string(cmd.Payload))
	assert.NoError(t, schemas.Validate(cmd.Payload, schemas.OcppSchemas, "ocpp201/CostUpdatedRequest.json"))
}

// A transaction gets a CostUpdated at most once a minute, and only when its cost changed
// by a cent or more since the last one.
func TestCostUpdatesAreRateLimited(t *testing.T) {
	clk := clockTest.NewFakePassiveClock(tariffClockTime)
	queue := &recordingQueue{}
	updates := newCostUpdates(queue, clk)
	ctx := context.Background()
	at := func(d time.Duration) { clk.SetTime(tariffClockTime.Add(d)) }

	assert.False(t, updates.Send(ctx, tariffOrgA, tariffStation, "tx-1", 0.005), "less than a cent since nothing")
	assert.True(t, updates.Send(ctx, tariffOrgA, tariffStation, "tx-1", 0.01), "a cent")
	at(30 * time.Second)
	assert.False(t, updates.Send(ctx, tariffOrgA, tariffStation, "tx-1", 0.5), "within the minute")
	assert.True(t, updates.Send(ctx, tariffOrgA, tariffStation, "tx-2", 0.5), "another transaction has its own minute")
	at(time.Minute)
	assert.False(t, updates.Send(ctx, tariffOrgA, tariffStation, "tx-1", 0.019), "the cost did not change by a cent")
	assert.True(t, updates.Send(ctx, tariffOrgA, tariffStation, "tx-1", 0.02), "it did now")
	at(2 * time.Minute)
	assert.True(t, updates.Send(ctx, tariffOrgA, tariffStation, "tx-1", 0.01), "a cost that went down")
	// a clock that was set back does not hold the next one up
	at(time.Minute)
	assert.True(t, updates.Send(ctx, tariffOrgA, tariffStation, "tx-1", 0.5))

	assert.Equal(t, []types.CostUpdatedRequestJson{
		costUpdated("tx-1", 0.01), costUpdated("tx-2", 0.5), costUpdated("tx-1", 0.02), costUpdated("tx-1", 0.01), costUpdated("tx-1", 0.5),
	}, queue.costs(t))

	// the end of a transaction forgets it: a transaction id that comes again starts anew
	updates.Forget(tariffStation, "tx-1")
	assert.True(t, updates.Send(ctx, tariffOrgA, tariffStation, "tx-1", 0.5))
}

// Without an interval and a smallest change every change is sent.
func TestCostUpdatesWithoutLimits(t *testing.T) {
	queue := &recordingQueue{}
	updates := &handlers.CostUpdates{Commands: queue, Clock: clockTest.NewFakePassiveClock(tariffClockTime)}
	for _, cost := range []float64{0, 0.001, 0.001, 0.002} {
		assert.True(t, updates.Send(context.Background(), tariffOrgA, tariffStation, "tx-1", cost), "%v", cost)
	}
	assert.Len(t, queue.commands, 4)
}

// A CostUpdated that cannot be queued is not counted as sent: the next cost tries again.
func TestCostUpdatesThatCannotBeQueuedAreTriedAgain(t *testing.T) {
	clk := clockTest.NewFakePassiveClock(tariffClockTime)
	queue := &recordingQueue{err: errors.New("the queue is down")}
	updates := newCostUpdates(queue, clk)

	assert.False(t, updates.Send(context.Background(), tariffOrgA, tariffStation, "tx-1", 1))
	queue.err = nil
	clk.SetTime(tariffClockTime.Add(time.Second))
	assert.True(t, updates.Send(context.Background(), tariffOrgA, tariffStation, "tx-1", 1))
	assert.Equal(t, []types.CostUpdatedRequestJson{costUpdated("tx-1", 1)}, queue.costs(t))
}

// No CostUpdates, or one without a queue, sends nothing.
func TestCostUpdatesWithoutAQueue(t *testing.T) {
	var none *handlers.CostUpdates
	assert.False(t, none.Send(context.Background(), tariffOrgA, tariffStation, "tx-1", 1))
	none.Forget(tariffStation, "tx-1")
	assert.False(t, (&handlers.CostUpdates{}).Send(context.Background(), tariffOrgA, tariffStation, "tx-1", 1))
}
