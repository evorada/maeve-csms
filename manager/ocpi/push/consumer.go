// SPDX-License-Identifier: Apache-2.0

package push

import (
	"context"
	"strings"

	"github.com/nats-io/nats.go/jetstream"

	"github.com/thoughtworks/maeve-csms/manager/events"
)

// DefaultConsumer is the durable name of the consumer of the events that make pushes.
const DefaultConsumer = "maeve-ocpi-push"

// Subjects are the subjects of the events that the Enqueuer handles (the session events
// and the new CDRs for its SessionProjector), for the subject
// prefix of the events (events.DefaultSubjectPrefix).
func Subjects(prefix string) []string {
	return []string{
		prefix + "." + events.TypeLocationUpdated + ".>",
		prefix + "." + events.TypeConnectorStatusChanged + ".>",
		prefix + "." + events.TypeStationConnected + ".>",
		prefix + "." + events.TypeStationDisconnected + ".>",
		prefix + "." + events.TypeSessionStarted + ".>",
		prefix + "." + events.TypeSessionUpdated + ".>",
		prefix + "." + events.TypeSessionCompleted + ".>",
		prefix + "." + events.TypeCdrCreated + ".>",
		prefix + "." + events.TypeTariffUpdated + ".>",
		prefix + "." + events.TypeTariffDeleted + ".>",
		prefix + "." + events.TypeTenantDefaultTariffChanged + ".>",
	}
}

// StartConsumer hands the events of the subjects of the stream to the Enqueuer through
// the durable consumer; every replica runs one and JetStream shares the events among
// them. An event that fails is delivered again later (events.ConsumeBackoff). Stop the
// returned context to stop consuming.
func StartConsumer(ctx context.Context, js jetstream.JetStream, stream, durable string, h *Enqueuer, subjects []string) (jetstream.ConsumeContext, error) {
	return events.Consume(ctx, js, stream, durable, subjects, func(ctx context.Context, ev events.CloudEvent) error {
		return h.Handle(ctx, strings.TrimPrefix(ev.Type, events.Product+"."), ev.OrgId, ev.Data)
	})
}
