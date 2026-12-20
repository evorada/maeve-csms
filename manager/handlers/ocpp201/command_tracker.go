// SPDX-License-Identifier: Apache-2.0

package ocpp201

import (
	"context"

	"go.opentelemetry.io/otel/trace"
	"golang.org/x/exp/slog"
)

// CommandTracker follows the commands sent to the stations to their effect: it learns
// about the transactions that the stations report with the remoteStartId of a remote
// start and about the transactions that end. Its methods log their own errors.
type CommandTracker interface {
	// OnRemoteStartId is told about a transaction that a station reported with the
	// remoteStartId of a RequestStartTransaction, the first time it did.
	OnRemoteStartId(ctx context.Context, stationKey string, remoteStartId int, transactionId string)
	// OnTransactionEnded is told about a transaction that a station ended, with its
	// stoppedReason.
	OnTransactionEnded(ctx context.Context, stationKey, transactionId, reason string)
}

// trackCommand tells the tracker, when there is one, about what a station did, once
// the message of the station is handled. Nothing that goes wrong in the tracker, a
// panic included, reaches the handling of the message: charging never depends on it.
func trackCommand(ctx context.Context, tracker CommandTracker, chargeStationId, message string, tell func(CommandTracker)) {
	if tracker == nil {
		return
	}
	defer func() {
		if r := recover(); r != nil {
			slog.Error("following the commands of a station panicked", slog.String("chargeStationId", chargeStationId),
				slog.String("message", message), "panic", r)
			trace.SpanFromContext(ctx).AddEvent("command tracker panicked")
		}
	}()
	tell(tracker)
}
