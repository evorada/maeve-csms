// SPDX-License-Identifier: Apache-2.0

package stations

import (
	"context"
	"time"

	"github.com/thoughtworks/maeve-csms/manager/events"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/tenancy"
	"go.opentelemetry.io/otel/trace"
	"golang.org/x/exp/slog"
)

// PendingBootInterval returns the boot interval of the tenant of the org of a pending
// station: how long it waits before its next BootNotification. A station is never refused
// because the settings of its tenant cannot be looked up: the failure is logged and the
// station gets the default interval.
func PendingBootInterval(ctx context.Context, configs *tenancy.ConfigProvider, stationKey, orgId string) time.Duration {
	settings, err := LoadOnboardingSettings(ctx, configs, orgId)
	if err != nil {
		slog.Warn("looking up the onboarding settings of a pending charge station, using the default boot interval",
			"chargeStationId", stationKey, "err", err)
		return tenancy.DefaultOnboardingBootInterval
	}
	return settings.BootInterval
}

// RecordPendingBoot records the boot of a pending station and, at its first boot while it
// is pending, emits its station.pending event in the same transaction (tx; nil records
// without one). reported is what the station reported about itself at its boot (vendor,
// model, serial number, firmware version, the SIM card of its modem); the rest of the
// event is filled in here. A nil emitter emits no event. The station is answered Pending
// also when this fails: the failure is logged, and the next boot tries again to emit the
// event.
func RecordPendingBoot(ctx context.Context, registry store.ChargeStationRegistryStore, tx store.Transactor, emitter events.Emitter,
	stationKey string, reported events.StationPendingData, now time.Time) {
	record := func(ctx context.Context) error {
		onboarding, notify, err := registry.RecordOnboardingBoot(ctx, stationKey, now)
		if err != nil || !notify || emitter == nil {
			return err
		}
		data := reported
		data.StationKey = stationKey
		data.StationId = events.StationId(stationKey)
		data.FirstSeenAt = onboarding.FirstSeenAt.UTC()
		data.Transport = onboarding.Transport
		data.Credential = onboarding.Credential
		return emitter.Emit(ctx, events.Event{
			Type:         events.TypeStationPending,
			StationKey:   stationKey,
			ResourceType: events.ResourceStation,
			ResourceId:   stationKey,
			Time:         now,
			Data:         data,
		})
	}

	var err error
	if tx != nil {
		err = tx.RunInTx(ctx, record)
	} else {
		err = record(ctx)
	}
	if err != nil {
		trace.SpanFromContext(ctx).RecordError(err)
		slog.Error("recording the boot of a pending charge station", "chargeStationId", stationKey, "err", err)
	}
}
