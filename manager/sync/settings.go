// SPDX-License-Identifier: Apache-2.0

package sync

import (
	"context"
	"time"

	"github.com/thoughtworks/maeve-csms/manager/devicemodel"
	"github.com/thoughtworks/maeve-csms/manager/handlers"
	"github.com/thoughtworks/maeve-csms/manager/ocpp/ocpp16"
	"github.com/thoughtworks/maeve-csms/manager/ocpp/ocpp201"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"golang.org/x/exp/slog"
	"k8s.io/utils/clock"
)

// SyncSettings runs SyncSettingsOnce every runEvery until ctx is cancelled.
func SyncSettings(ctx context.Context, engine store.Engine, clock clock.PassiveClock, v16CallMaker, v201CallMaker handlers.CallMaker, runEvery time.Duration, retryAfter time.Duration) {
	var previousChargeStationId string
	for {
		select {
		case <-ctx.Done():
			slog.Info("shutting down sync settings")
			return
		case <-time.After(runEvery):
			previousChargeStationId = SyncSettingsOnce(ctx, engine, clock, v16CallMaker, v201CallMaker, previousChargeStationId, retryAfter)
		}
	}
}

// SyncSettingsOnce sends the pending settings of the next page of charge stations after
// the charge station after, and returns where the next pass starts: the last charge
// station of the page, "" after the last page, after itself when the page could not be
// read. A setting that is sent is not sent again before retryAfter.
func SyncSettingsOnce(ctx context.Context, engine store.Engine, clock clock.PassiveClock, v16CallMaker, v201CallMaker handlers.CallMaker, after string, retryAfter time.Duration) (next string) {
	slog.Info("checking for pending charge station settings changes")
	settings, err := engine.ListChargeStationSettings(ctx, 50, after)
	if err != nil {
		slog.Error("list charge station settings", slog.String("err", err.Error()))
		return after
	}
	if len(settings) > 0 {
		next = settings[len(settings)-1].ChargeStationId
	}
	pendingSettings := filterPendingSettings(settings)
	for _, pendingSetting := range pendingSettings {
		details, err := engine.LookupChargeStationRuntimeDetails(ctx, pendingSetting.ChargeStationId)
		if err != nil {
			slog.Error("lookup charge station runtime details", slog.String("err", err.Error()),
				slog.String("chargeStationId", pendingSetting.ChargeStationId))
			continue
		}
		// a charge station that has not booted yet: its version is not known
		if details == nil {
			continue
		}
		csId := pendingSetting.ChargeStationId
		switch details.OcppVersion {
		case "1.6":
			for name, setting := range pendingSetting.Settings {
				if setting.Status == store.ChargeStationSettingStatusPending && clock.Now().After(setting.SendAfter) {
					slog.Info("updating charge station settings", slog.String("chargeStationId", csId),
						slog.String("key", name),
						slog.String("value", setting.Value),
						slog.String("OcppVersion", details.OcppVersion))
					err = engine.UpdateChargeStationSettings(ctx, csId, &store.ChargeStationSettings{
						Settings: map[string]*store.ChargeStationSetting{
							name: {Status: setting.Status, Value: setting.Value, SendAfter: clock.Now().Add(retryAfter)},
						},
					})
					if err != nil {
						slog.Error("update charge station settings", slog.String("err", err.Error()))
						continue
					}
					req := &ocpp16.ChangeConfigurationJson{
						Key:   name,
						Value: setting.Value,
					}
					err := v16CallMaker.Send(ctx, csId, req)
					if err != nil {
						slog.Error("send change configuration request", slog.String("err", err.Error()),
							slog.String("chargeStationId", csId), slog.String("key", name), slog.String("value", setting.Value))
					}
				}
			}
		case "2.0.1":
			var variables []ocpp201.SetVariableDataType
			for name, setting := range pendingSetting.Settings {
				slog.Info("updating charge station settings", slog.String("chargeStationId", csId),
					slog.String("key", name),
					slog.String("value", setting.Value),
					slog.String("OcppVersion", details.OcppVersion))
				if setting.Status == store.ChargeStationSettingStatusPending && clock.Now().After(setting.SendAfter) {
					err = engine.UpdateChargeStationSettings(ctx, csId, &store.ChargeStationSettings{
						Settings: map[string]*store.ChargeStationSetting{
							name: {Status: setting.Status, Value: setting.Value, SendAfter: clock.Now().Add(retryAfter)},
						},
					})
					if err != nil {
						slog.Error("update charge station settings", slog.String("err", err.Error()))
						continue
					}
					var variable ocpp201.SetVariableDataType
					err = devicemodel.ParseSettingName(name, &variable)
					if err != nil {
						slog.Error("parse ocpp 2.0.1 name", slog.String("err", err.Error()))
						continue
					}
					variable.AttributeValue = setting.Value
					variables = append(variables, variable)
				}
			}
			if len(variables) > 0 {
				req := &ocpp201.SetVariablesRequestJson{
					SetVariableData: variables,
				}
				err = v201CallMaker.Send(ctx, csId, req)
				if err != nil {
					slog.Error("send set variables request", slog.String("err", err.Error()),
						slog.String("chargeStationId", csId))
				}
			}
		}
	}
	return next
}

func filterPendingSettings(settings []*store.ChargeStationSettings) []*store.ChargeStationSettings {
	var pendingSettings []*store.ChargeStationSettings
	for _, setting := range settings {
		var pending bool
		for _, v := range setting.Settings {
			if v.Status == store.ChargeStationSettingStatusPending {
				pending = true
				break
			}
		}
		if pending {
			pendingSettings = append(pendingSettings, setting)
		}
	}
	return pendingSettings
}
