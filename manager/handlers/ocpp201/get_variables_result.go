package ocpp201

import (
	"context"
	"fmt"
	"strings"

	"github.com/thoughtworks/maeve-csms/manager/devicemodel"
	"github.com/thoughtworks/maeve-csms/manager/ocpp"
	types "github.com/thoughtworks/maeve-csms/manager/ocpp/ocpp201"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/tenancy"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

// GetVariablesResultHandler stores the results of a GetVariables in the device model of
// the charge station: the status of each attribute, and its value when the status is
// Accepted. A secret is neither stored nor traced.
type GetVariablesResultHandler struct {
	// Store keeps the device model; nil stores nothing.
	Store store.DeviceModelStore
	Orgs  tenancy.StationOrgResolver
}

func (h GetVariablesResultHandler) HandleCallResult(ctx context.Context, chargeStationId string, request ocpp.Request, response ocpp.Response, state any) error {
	resp := response.(*types.GetVariablesResponseJson)

	span := trace.SpanFromContext(ctx)

	var variableNames []string
	var variableValues []string
	rows := make([]*store.DeviceModelVariable, 0, len(resp.GetVariableResult))
	for _, v := range resp.GetVariableResult {
		value := v.AttributeValue
		if value != nil && devicemodel.SecretVariable(v.Variable.Name) {
			redacted := store.TenantDataRedactedValue
			value = &redacted
		}
		variableNames = append(variableNames, fmt.Sprintf("%s/%s", getComponentId(v.Component), getVariableId(v.Variable)))
		variableValues = append(variableValues, fmt.Sprintf("%s/%s:%s", getAttributeTypeName(v.AttributeType), getAttributeValue(value), v.AttributeStatus))
		rows = append(rows, devicemodel.FromGetVariableResult(v))
	}

	span.SetAttributes(
		attribute.String("get_variables.names", strings.Join(variableNames, ",")),
		attribute.String("get_variables.values", strings.Join(variableValues, ",")))

	if h.Store == nil {
		return nil
	}
	return upsertDeviceModel(ctx, h.Store, h.Orgs, chargeStationId, rows)
}

func getComponentId(component types.ComponentType) string {
	instance := ""
	evseId := ""
	connectorId := ""

	if component.Instance != nil {
		instance = *component.Instance
	}
	if component.Evse != nil {
		evseId = fmt.Sprintf("%d", component.Evse.Id)
		if component.Evse.ConnectorId != nil {
			connectorId = fmt.Sprintf("%d", *component.Evse.ConnectorId)
		}
	}

	return fmt.Sprintf("%s:%s:%s:%s", component.Name, instance, evseId, connectorId)
}

func getVariableId(variable types.VariableType) string {
	instance := ""

	if variable.Instance != nil {
		instance = *variable.Instance
	}

	return fmt.Sprintf("%s:%s", variable.Name, instance)
}

func getAttributeTypeName(attributeType *types.AttributeEnumType) string {
	result := "Actual"
	if attributeType != nil {
		result = string(*attributeType)
	}
	return result
}

func getAttributeValue(value *string) string {
	result := "<null>"
	if value != nil {
		result = *value
	}
	return result
}
