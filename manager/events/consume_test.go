// SPDX-License-Identifier: Apache-2.0

package events_test

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/thoughtworks/maeve-csms/manager/events"
)

func TestConsumeHandsTheEventsToTheHandler(t *testing.T) {
	ctx := context.Background()
	js := newJetStream(t, true)
	require.NoError(t, events.EnsureStream(ctx, js, testStreamConfig()))

	var mu sync.Mutex
	var got []string
	failOnce := true
	cc, err := events.Consume(ctx, js, events.DefaultStreamName, "test-consumer",
		[]string{"cpms.location.updated.>"}, func(_ context.Context, ev events.CloudEvent) error {
			mu.Lock()
			defer mu.Unlock()
			got = append(got, ev.Id)
			if ev.Id == "e2" && failOnce {
				failOnce = false
				return errors.New("the store is down")
			}
			return nil
		})
	require.NoError(t, err)
	t.Cleanup(cc.Stop)

	publish := func(subject string, body []byte) {
		t.Helper()
		_, err := js.Publish(ctx, subject, body)
		require.NoError(t, err)
	}
	event := func(id, eventType string) []byte {
		body, err := json.Marshal(events.CloudEvent{SpecVersion: "1.0", Id: id, Type: "cpms." + eventType, OrgId: "org-1",
			Data: json.RawMessage(`{}`)})
		require.NoError(t, err)
		return body
	}
	publish("cpms.location.updated.org-1", event("e1", events.TypeLocationUpdated))
	publish("cpms.location.updated.org-1", []byte("not a CloudEvent"))
	publish("cpms.session.started.org-1", event("other", events.TypeSessionStarted))
	publish("cpms.location.updated.org-1", event("e2", events.TypeLocationUpdated))

	require.Eventually(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(got) == 3
	}, 10*time.Second, 50*time.Millisecond)
	mu.Lock()
	assert.Equal(t, []string{"e1", "e2", "e2"}, got, "a failed event comes again, other subjects do not come")
	mu.Unlock()

	consumer, err := js.Consumer(ctx, events.DefaultStreamName, "test-consumer")
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		info, err := consumer.Info(ctx)
		return err == nil && info.NumAckPending == 0 && info.NumPending == 0
	}, 5*time.Second, 50*time.Millisecond, "every event is acknowledged or dropped")
	info, err := consumer.Info(ctx)
	require.NoError(t, err)
	assert.Equal(t, jetstream.DeliverNewPolicy, info.Config.DeliverPolicy)
}
