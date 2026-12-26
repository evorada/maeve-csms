// SPDX-License-Identifier: Apache-2.0

package ocpp201

import (
	"context"
	"time"

	"go.opentelemetry.io/otel/trace"
	"golang.org/x/exp/slog"

	"github.com/thoughtworks/maeve-csms/manager/ocpp"
	types "github.com/thoughtworks/maeve-csms/manager/ocpp/ocpp201"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"k8s.io/utils/clock"
)

// HeartbeatHandler records the heartbeat of a charge station (its last heartbeat, and that
// it is connected) and answers with the time. A heartbeat that cannot be recorded is
// logged and answered all the same.
type HeartbeatHandler struct {
	Clock       clock.PassiveClock
	StatusStore store.StatusStore
}

func (h HeartbeatHandler) HandleCall(ctx context.Context, chargeStationId string, request ocpp.Request) (ocpp.Response, error) {
	now := h.Clock.Now()

	if err := h.StatusStore.UpdateHeartbeat(ctx, chargeStationId, now); err != nil {
		trace.SpanFromContext(ctx).RecordError(err)
		slog.Error("recording the heartbeat of a charge station", "chargeStationId", chargeStationId, "err", err)
	}

	return &types.HeartbeatResponseJson{
		CurrentTime: now.Format(time.RFC3339),
	}, nil
}
