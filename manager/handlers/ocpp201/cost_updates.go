// SPDX-License-Identifier: Apache-2.0

package ocpp201

import (
	"context"
	"encoding/json"
	"math"
	"sync"
	"time"

	types "github.com/thoughtworks/maeve-csms/manager/ocpp/ocpp201"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/tariffdisplay"
	"github.com/thoughtworks/maeve-csms/manager/transport"
	"go.opentelemetry.io/otel/trace"
	"golang.org/x/exp/slog"
	"k8s.io/utils/clock"
)

// CommandEnqueuer queues a command for a charge station (*commands.Service).
type CommandEnqueuer interface {
	Enqueue(ctx context.Context, cmd *store.Command) (*store.Command, error)
}

const (
	// costUpdatedActor is the actor of the CostUpdated commands.
	costUpdatedActor = "svc:running-cost"
	// costUpdatedTimeout is how long queueing a CostUpdated may hold up the answer to the
	// TransactionEvent that it is sent for.
	costUpdatedTimeout = 2 * time.Second
	// costUpdatedEpsilon absorbs the noise of the conversion of an amount to a float, so
	// that a change of exactly MinDelta counts.
	costUpdatedEpsilon = 1e-9
	// The last CostUpdated of the transactions are forgotten when there are
	// costUpdatesSize of them, those sent more than costUpdatesKeep ago (or twice the
	// interval, when that is longer): a transaction whose end the manager never saw.
	costUpdatesSize = 1024
	costUpdatesKeep = 24 * time.Hour
)

// CostUpdates sends the cost so far of the transactions that run to their charge
// stations, with a CostUpdated command through the queue of the commands, which expires
// after the time that the catalogue gives it: a cost that waited longer is not sent.
//
// A transaction gets a CostUpdated at most once in Interval, and only when its cost
// changed by MinDelta or more since the last one (since 0 for the first). What was sent
// last is kept here, in memory: another instance of the manager, and this one after a
// restart, knows nothing of it. A command that cannot be queued is logged and traced, and
// the next cost tries again.
type CostUpdates struct {
	Commands CommandEnqueuer
	// Interval is the shortest time between two CostUpdated of a transaction; 0 sends
	// one with every change.
	Interval time.Duration
	// MinDelta is the smallest change of the cost that is sent.
	MinDelta float64
	// Clock gives the time; nil is the real clock.
	Clock clock.PassiveClock
	// DeviceModel, when set, holds back the CostUpdated of a station whose device model
	// says that it does not show costs (TariffCostCtrlr.Enabled[Cost] not true, or a
	// complete FullInventory without TariffCostCtrlr).
	DeviceModel store.DeviceModelStore

	mu   sync.Mutex
	sent map[string]costSent
}

// costSent is the last CostUpdated of a transaction.
type costSent struct {
	at   time.Time
	cost float64
}

func costUpdatesKey(stationKey, transactionId string) string {
	return stationKey + "/" + transactionId
}

func (c *CostUpdates) now() time.Time {
	if c.Clock != nil {
		return c.Clock.Now()
	}
	return time.Now()
}

// Send queues a CostUpdated with the cost so far of a transaction when one is due, for
// the org orgId, and when the station shows costs or its device model does not say (see
// tariffdisplay.Capabilities.ShowsCost). It returns whether it queued one. Nothing here
// fails the caller.
func (c *CostUpdates) Send(ctx context.Context, orgId, stationKey, transactionId string, totalCost float64) bool {
	if c == nil || c.Commands == nil {
		return false
	}
	key := costUpdatesKey(stationKey, transactionId)
	now := c.now()
	if !c.due(key, now, totalCost) {
		return false
	}
	if c.DeviceModel != nil && !tariffdisplay.ReadCapabilities(ctx, c.DeviceModel, stationKey).ShowsCost() {
		return false
	}

	logAttrs := []any{slog.String("chargeStationId", stationKey), slog.String("transactionId", transactionId)}
	payload, err := json.Marshal(types.CostUpdatedRequestJson{TotalCost: totalCost, TransactionId: transactionId})
	if err != nil {
		slog.Error("failed to make the CostUpdated of a transaction", append(logAttrs, "err", err)...)
		trace.SpanFromContext(ctx).RecordError(err)
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, costUpdatedTimeout)
	defer cancel()
	actor := costUpdatedActor
	_, err = c.Commands.Enqueue(ctx, &store.Command{
		OrgId:       orgId,
		StationKey:  stationKey,
		OcppVersion: string(transport.OcppVersion201),
		Action:      "CostUpdated",
		Payload:     payload,
		Actor:       &actor,
	})
	if err != nil {
		slog.Error("failed to queue the CostUpdated of a transaction, the station does not get its cost so far",
			append(logAttrs, "err", err)...)
		trace.SpanFromContext(ctx).RecordError(err)
		return false
	}
	c.record(key, now, totalCost)
	return true
}

// due reports whether a CostUpdated with the cost is due for the transaction now.
func (c *CostUpdates) due(key string, now time.Time, totalCost float64) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	last, sent := c.sent[key]
	if math.Abs(totalCost-last.cost) < c.MinDelta-costUpdatedEpsilon {
		return false
	}
	// a clock that was set back does not hold the next one up
	if since := now.Sub(last.at); sent && since >= 0 && since < c.Interval {
		return false
	}
	return true
}

func (c *CostUpdates) record(key string, now time.Time, totalCost float64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.sent == nil {
		c.sent = map[string]costSent{}
	}
	if len(c.sent) >= costUpdatesSize {
		keep := max(costUpdatesKeep, 2*c.Interval)
		for other, last := range c.sent {
			if now.Sub(last.at) > keep {
				delete(c.sent, other)
			}
		}
	}
	c.sent[key] = costSent{at: now, cost: totalCost}
}

// Forget forgets the last CostUpdated of a transaction that has ended.
func (c *CostUpdates) Forget(stationKey, transactionId string) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.sent, costUpdatesKey(stationKey, transactionId))
}
