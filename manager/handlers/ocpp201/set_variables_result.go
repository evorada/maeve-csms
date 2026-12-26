// SPDX-License-Identifier: Apache-2.0

package ocpp201

import (
	"context"
	"fmt"

	"github.com/thoughtworks/maeve-csms/manager/devicemodel"
	"github.com/thoughtworks/maeve-csms/manager/ocpp"
	"github.com/thoughtworks/maeve-csms/manager/ocpp/ocpp201"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/tenancy"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
	"golang.org/x/exp/slog"
)

// SetVariablesResultHandler stores the results of a SetVariables in the device model of
// the charge station (the status of each attribute, and the value that was set when it was
// Accepted or needs a reboot; never a secret), and settles the settings that the settings
// sync sent with it: a setting whose item needs a reboot keeps its value with the status
// RebootRequired, a setting with any other result is removed. Only the settings of the
// items of the request with the value that was sent are touched: the others, and one that
// was changed since it was sent, wait for their own SetVariables.
type SetVariablesResultHandler struct {
	Store store.Engine
	Orgs  tenancy.StationOrgResolver
}

func (i SetVariablesResultHandler) HandleCallResult(ctx context.Context, chargeStationId string, request ocpp.Request, response ocpp.Response, state any) error {
	span := trace.SpanFromContext(ctx)
	if response == nil {
		return nil
	}
	resp := response.(*ocpp201.SetVariablesResponseJson)
	req, _ := request.(*ocpp201.SetVariablesRequestJson)

	for _, variable := range resp.SetVariableResult {
		span.SetAttributes(
			attribute.String(fmt.Sprintf("set_variables.%s_%s.result", variable.Component.Name, variable.Variable.Name),
				string(variable.AttributeStatus)))
	}

	results := devicemodel.SetVariableResults(req, resp)
	rows := make([]*store.DeviceModelVariable, len(results))
	for n, r := range results {
		rows[n] = devicemodel.FromSetVariableResult(r.Data, r.Result)
	}
	modelErr := upsertDeviceModel(ctx, i.Store, i.Orgs, chargeStationId, rows)

	if err := i.settleSettings(ctx, chargeStationId, results); err != nil {
		slog.Error("settling the settings of a SetVariables", "chargeStationId", chargeStationId, "err", err)
		span.AddEvent("failed to settle the settings of a SetVariables", trace.WithAttributes(attribute.String("err", err.Error())))
	}
	return modelErr
}

// settleSettings settles the settings that the results answer (see
// SetVariablesResultHandler). A setting is matched to an item by reading its name as the
// settings sync does.
func (i SetVariablesResultHandler) settleSettings(ctx context.Context, chargeStationId string, results []devicemodel.SetVariableResult) error {
	if len(results) == 0 {
		return nil
	}
	settings, err := i.Store.LookupChargeStationSettings(ctx, chargeStationId)
	if err != nil {
		return fmt.Errorf("lookup charge station settings: %w", err)
	}
	if settings == nil {
		return nil
	}
	byKey := make(map[string]devicemodel.SetVariableResult, len(results))
	for _, r := range results {
		byKey[devicemodel.Key(r.Data.Component, r.Data.Variable, r.Data.AttributeType).String()] = r
	}
	var removed []string
	rebootRequired := map[string]*store.ChargeStationSetting{}
	for name, setting := range settings.Settings {
		var item ocpp201.SetVariableDataType
		if setting == nil || devicemodel.ParseSettingName(name, &item) != nil {
			continue
		}
		r, ok := byKey[devicemodel.Key(item.Component, item.Variable, item.AttributeType).String()]
		if !ok || r.Data.AttributeValue != setting.Value {
			continue
		}
		if r.Result.AttributeStatus == ocpp201.SetVariableStatusEnumTypeRebootRequired {
			rebootRequired[name] = &store.ChargeStationSetting{Value: setting.Value, Status: store.ChargeStationSettingStatusRebootRequired}
			continue
		}
		removed = append(removed, name)
	}
	if len(rebootRequired) > 0 {
		if err := i.Store.UpdateChargeStationSettings(ctx, chargeStationId, &store.ChargeStationSettings{
			ChargeStationId: chargeStationId, Settings: rebootRequired,
		}); err != nil {
			return fmt.Errorf("update charge station settings: %w", err)
		}
	}
	if err := i.Store.DeleteChargeStationSettingKeys(ctx, chargeStationId, removed); err != nil {
		return fmt.Errorf("delete charge station setting keys: %w", err)
	}
	return nil
}
