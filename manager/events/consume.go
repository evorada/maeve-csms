// SPDX-License-Identifier: Apache-2.0

package events

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/nats-io/nats.go/jetstream"
	"golang.org/x/exp/slog"
)

// Handler handles one consumed event. An error makes JetStream deliver the event again
// after the delay of ConsumeBackoff.
type Handler func(ctx context.Context, ev CloudEvent) error

// ConsumeBackoff is the wait before a failed event is delivered again: by the number of
// deliveries so far, the last one for every later delivery.
var ConsumeBackoff = []time.Duration{time.Second, 5 * time.Second, 30 * time.Second, 2 * time.Minute}

// Consume creates or updates the durable consumer of the stream for the subjects and
// hands every event to handle: an event is acknowledged when handle returns nil and
// delivered again after a delay otherwise; a message that is not a CloudEvent is dropped.
// A new consumer starts with the events that arrive from then on. Every replica that
// consumes with the same durable name shares the events. Stop the returned context to
// stop consuming.
func Consume(ctx context.Context, js jetstream.JetStream, stream, durable string, subjects []string, handle Handler) (jetstream.ConsumeContext, error) {
	consumer, err := js.CreateOrUpdateConsumer(ctx, stream, jetstream.ConsumerConfig{
		Durable:        durable,
		FilterSubjects: subjects,
		AckPolicy:      jetstream.AckExplicitPolicy,
		DeliverPolicy:  jetstream.DeliverNewPolicy,
		AckWait:        time.Minute,
		MaxDeliver:     -1,
	})
	if err != nil {
		return nil, fmt.Errorf("create the consumer %s of the stream %s: %w", durable, stream, err)
	}
	cc, err := consumer.Consume(func(msg jetstream.Msg) {
		var ev CloudEvent
		if err := json.Unmarshal(msg.Data(), &ev); err != nil {
			slog.Error("events: a message that is not a CloudEvent is dropped", "consumer", durable, "subject", msg.Subject(), "err", err)
			_ = msg.Term()
			return
		}
		if err := handle(ctx, ev); err != nil {
			delay := ConsumeBackoff[len(ConsumeBackoff)-1]
			if md, mdErr := msg.Metadata(); mdErr == nil {
				delay = ConsumeBackoff[min(max(int(md.NumDelivered), 1), len(ConsumeBackoff))-1]
			}
			slog.Warn("events: an event is delivered again later", "consumer", durable, "type", ev.Type, "id", ev.Id, "delay", delay, "err", err)
			_ = msg.NakWithDelay(delay)
			return
		}
		_ = msg.Ack()
	})
	if err != nil {
		return nil, fmt.Errorf("consume with %s: %w", durable, err)
	}
	return cc, nil
}
