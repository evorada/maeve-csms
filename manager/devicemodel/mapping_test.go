// SPDX-License-Identifier: Apache-2.0

package devicemodel_test

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/utils/clock"

	"github.com/thoughtworks/maeve-csms/manager/devicemodel"
	"github.com/thoughtworks/maeve-csms/manager/ocpp/ocpp201"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/store/inmemory"
)

func ptr[T any](v T) *T { return &v }

func TestFromReportData(t *testing.T) {
	rows := devicemodel.FromReportData(ocpp201.ReportDataType{
		Component: ocpp201.ComponentType{Name: "EVSE", Instance: ptr("main"), Evse: &ocpp201.EVSEType{Id: 1, ConnectorId: ptr(2)}},
		Variable:  ocpp201.VariableType{Name: "Power", Instance: ptr("phase1")},
		VariableAttribute: []ocpp201.VariableAttributeType{
			{Value: ptr("11000"), Mutability: ptr(ocpp201.MutabilityEnumTypeReadOnly), Persistent: true},
			{Type: ptr(ocpp201.AttributeEnumTypeMaxSet), Value: ptr("22000"), Constant: true},
		},
		VariableCharacteristics: &ocpp201.VariableCharacteristicsType{
			DataType: ocpp201.DataEnumTypeDecimal, Unit: ptr("W"), MinLimit: ptr(0.0), MaxLimit: ptr(22000.0),
			SupportsMonitoring: true,
		},
	}, 7)
	require.Len(t, rows, 2)
	key := store.DeviceModelKey{ComponentName: "EVSE", ComponentInstance: ptr("main"), EvseId: ptr(1), ConnectorId: ptr(2),
		VariableName: "Power", VariableInstance: ptr("phase1"), AttributeType: store.DeviceModelAttributeActual}
	assert.Equal(t, &store.DeviceModelVariable{
		DeviceModelKey: key, Value: ptr("11000"), Mutability: ptr("ReadOnly"), Persistent: ptr(true), Constant: ptr(false),
		DataType: ptr("decimal"), Unit: ptr("W"), MinLimit: ptr(0.0), MaxLimit: ptr(22000.0), SupportsMonitoring: ptr(true),
		Source: store.DeviceModelSourceReport, ReportRequestId: ptr(7),
	}, rows[0])
	key.AttributeType = store.DeviceModelAttributeMaxSet
	assert.Equal(t, key, rows[1].DeviceModelKey)
	assert.Equal(t, ptr("22000"), rows[1].Value)
	assert.Equal(t, ptr(true), rows[1].Constant)
	assert.Nil(t, rows[1].Mutability)
	assert.Equal(t, ptr("W"), rows[1].Unit, "the characteristics are on each attribute")

	// without characteristics, an EVSE without a connector
	rows = devicemodel.FromReportData(ocpp201.ReportDataType{
		Component:         ocpp201.ComponentType{Name: "EVSE", Evse: &ocpp201.EVSEType{Id: 2}},
		Variable:          ocpp201.VariableType{Name: "Available"},
		VariableAttribute: []ocpp201.VariableAttributeType{{Value: ptr("true")}},
	}, 7)
	require.Len(t, rows, 1)
	assert.Equal(t, ptr(2), rows[0].EvseId)
	assert.Nil(t, rows[0].ConnectorId)
	assert.Nil(t, rows[0].DataType)
	assert.Nil(t, rows[0].SupportsMonitoring)
}

func TestNoSecretIsMapped(t *testing.T) {
	writeOnly := devicemodel.FromReportData(ocpp201.ReportDataType{
		Component: ocpp201.ComponentType{Name: "Vendor"},
		Variable:  ocpp201.VariableType{Name: "Token"},
		VariableAttribute: []ocpp201.VariableAttributeType{
			{Value: ptr("t0k3n"), Mutability: ptr(ocpp201.MutabilityEnumTypeWriteOnly)},
		},
	}, 1)
	assert.Nil(t, writeOnly[0].Value)
	assert.Equal(t, ptr("WriteOnly"), writeOnly[0].Mutability)

	password := ocpp201.SetVariableDataType{
		Component: ocpp201.ComponentType{Name: "SecurityCtrlr"}, Variable: ocpp201.VariableType{Name: "BasicAuthPassword"},
		AttributeValue: "s3cret",
	}
	set := devicemodel.FromSetVariableResult(password, ocpp201.SetVariableResultType{
		Component: password.Component, Variable: password.Variable, AttributeStatus: ocpp201.SetVariableStatusEnumTypeAccepted,
	})
	assert.Nil(t, set.Value)
	assert.Equal(t, ptr("Accepted"), set.ValueStatus)
	got := devicemodel.FromGetVariableResult(ocpp201.GetVariableResultType{
		Component: ocpp201.ComponentType{Name: "Vendor"}, Variable: ocpp201.VariableType{Name: "ApiSecret"},
		AttributeStatus: ocpp201.GetVariableStatusEnumTypeAccepted, AttributeValue: ptr("s3cret"),
	})
	assert.Nil(t, got.Value, "named like a secret")
}

func TestFromVariableResults(t *testing.T) {
	got := devicemodel.FromGetVariableResult(ocpp201.GetVariableResultType{
		Component: ocpp201.ComponentType{Name: "OCPPCommCtrlr"}, Variable: ocpp201.VariableType{Name: "Unknown"},
		AttributeType: ptr(ocpp201.AttributeEnumTypeTarget), AttributeStatus: ocpp201.GetVariableStatusEnumTypeUnknownVariable,
		AttributeValue: ptr("ignored"),
	})
	assert.Nil(t, got.Value, "only an accepted value")
	assert.Equal(t, ptr("UnknownVariable"), got.ValueStatus)
	assert.Equal(t, store.DeviceModelAttributeTarget, got.AttributeType)
	assert.Equal(t, store.DeviceModelSourceGet, got.Source)

	data := ocpp201.SetVariableDataType{Component: ocpp201.ComponentType{Name: "C"}, Variable: ocpp201.VariableType{Name: "V"},
		AttributeValue: "5"}
	for status, value := range map[ocpp201.SetVariableStatusEnumType]*string{
		ocpp201.SetVariableStatusEnumTypeAccepted:       ptr("5"),
		ocpp201.SetVariableStatusEnumTypeRebootRequired: ptr("5"),
		ocpp201.SetVariableStatusEnumTypeRejected:       nil,
	} {
		set := devicemodel.FromSetVariableResult(data, ocpp201.SetVariableResultType{Component: data.Component, Variable: data.Variable,
			AttributeStatus: status})
		assert.Equal(t, value, set.Value, status)
		assert.Equal(t, store.DeviceModelSourceSet, set.Source)
	}

	pairs := devicemodel.SetVariableResults(&ocpp201.SetVariablesRequestJson{SetVariableData: []ocpp201.SetVariableDataType{data}},
		&ocpp201.SetVariablesResponseJson{SetVariableResult: []ocpp201.SetVariableResultType{
			{Component: data.Component, Variable: data.Variable, AttributeStatus: ocpp201.SetVariableStatusEnumTypeAccepted},
			{Component: data.Component, Variable: ocpp201.VariableType{Name: "Other"}, AttributeStatus: ocpp201.SetVariableStatusEnumTypeAccepted},
		}})
	require.Len(t, pairs, 1, "a result that answers no item is left out")
	assert.Equal(t, "5", pairs[0].Data.AttributeValue)
}

func TestParseSettingName(t *testing.T) {
	for name, want := range map[string]store.DeviceModelKey{
		"OCPPCommCtrlr/HeartbeatInterval": {ComponentName: "OCPPCommCtrlr", VariableName: "HeartbeatInterval"},
		"EVSE;main;1/Power;phase1;MaxSet": {ComponentName: "EVSE", ComponentInstance: ptr("main"), EvseId: ptr(1),
			VariableName: "Power", VariableInstance: ptr("phase1"), AttributeType: store.DeviceModelAttributeMaxSet},
		// the format is ambiguous: a lone number is the instance, a lone attribute type the instance
		"EVSE;1/Power":      {ComponentName: "EVSE", ComponentInstance: ptr("1"), VariableName: "Power"},
		"EVSE/Power;Target": {ComponentName: "EVSE", VariableName: "Power", VariableInstance: ptr("Target")},
	} {
		var item ocpp201.SetVariableDataType
		require.NoError(t, devicemodel.ParseSettingName(name, &item), name)
		assert.Equal(t, want.Normalized(), devicemodel.Key(item.Component, item.Variable, item.AttributeType), name)
	}
	var item ocpp201.SetVariableDataType
	assert.Error(t, devicemodel.ParseSettingName("HeartbeatInterval", &item))
}

func TestLookupAndItemsPerMessage(t *testing.T) {
	ctx := context.Background()
	st := inmemory.NewStore(clock.RealClock{})
	const station, org = "k7f2.CS201", "0193b2c4-0000-7000-8000-0000000000a1"
	assert.Equal(t, devicemodel.DefaultItemsPerMessage, devicemodel.ItemsPerMessage(ctx, st, station, "SetVariables"))
	require.NoError(t, st.UpsertDeviceModelVariables(ctx, org, station, []*store.DeviceModelVariable{
		{DeviceModelKey: store.DeviceModelKey{ComponentName: "DeviceDataCtrlr", VariableName: "ItemsPerMessage", VariableInstance: ptr("SetVariables")},
			Value: ptr("3"), Source: store.DeviceModelSourceReport},
		{DeviceModelKey: store.DeviceModelKey{ComponentName: "DeviceDataCtrlr", VariableName: "ItemsPerMessage", VariableInstance: ptr("GetVariables")},
			Value: ptr("0"), Source: store.DeviceModelSourceReport},
		{DeviceModelKey: store.DeviceModelKey{ComponentName: "SmartChargingCtrlr", VariableName: "RateUnit"},
			Source: store.DeviceModelSourceReport},
		// the monitoring actions are counted by MonitoringCtrlr, not DeviceDataCtrlr
		{DeviceModelKey: store.DeviceModelKey{ComponentName: "MonitoringCtrlr", VariableName: "ItemsPerMessage", VariableInstance: ptr("SetVariableMonitoring")},
			Value: ptr("4"), Source: store.DeviceModelSourceReport},
		{DeviceModelKey: store.DeviceModelKey{ComponentName: "DeviceDataCtrlr", VariableName: "ItemsPerMessage", VariableInstance: ptr("ClearVariableMonitoring")},
			Value: ptr("5"), Source: store.DeviceModelSourceReport},
	}))
	assert.Equal(t, 3, devicemodel.ItemsPerMessage(ctx, st, station, "SetVariables"))
	assert.Equal(t, devicemodel.DefaultItemsPerMessage, devicemodel.ItemsPerMessage(ctx, st, station, "GetVariables"), "not usable")
	assert.Equal(t, 4, devicemodel.ItemsPerMessage(ctx, st, station, "SetVariableMonitoring"))
	assert.Equal(t, devicemodel.DefaultItemsPerMessage, devicemodel.ItemsPerMessage(ctx, st, station, "ClearVariableMonitoring"))

	value, ok, err := devicemodel.Lookup(ctx, st, station, "SmartChargingCtrlr", "RateUnit", nil)
	require.NoError(t, err)
	assert.False(t, ok, "a variable without a value")
	assert.Nil(t, value)
	value, ok, err = devicemodel.Lookup(ctx, st, station, "DeviceDataCtrlr", "ItemsPerMessage", ptr("SetVariables"))
	require.NoError(t, err)
	assert.True(t, ok)
	assert.Equal(t, ptr("3"), value)

	broken := failingStore{st}
	_, _, err = devicemodel.Lookup(ctx, broken, station, "A", "B", nil)
	assert.Error(t, err)
	assert.Equal(t, devicemodel.DefaultItemsPerMessage, devicemodel.ItemsPerMessage(ctx, broken, station, "SetVariables"))
}

type failingStore struct {
	*inmemory.Store
}

func (failingStore) GetDeviceModelVariable(context.Context, string, store.DeviceModelKey) (*store.DeviceModelVariable, error) {
	return nil, errors.New("store down")
}

func TestRequestReport(t *testing.T) {
	ctx := context.Background()
	st := inmemory.NewStore(clock.RealClock{})
	now := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	cmd := &store.Command{OrgId: "0193b2c4-0000-7000-8000-0000000000a1", StationKey: "k7f2.CS201", Action: devicemodel.GetReport,
		Payload: []byte(`{"componentCriteria":["Active"]}`)}
	var queued *store.Command
	got, err := devicemodel.RequestReport(ctx, st, func(ctx context.Context, c *store.Command) (*store.Command, error) {
		// the request is stored before the command is queued
		_, err := st.GetDeviceModelReportRequest(ctx, c.StationKey, requestIdOf(t, c))
		require.NoError(t, err)
		queued = c
		return c, nil
	}, cmd, now)
	require.NoError(t, err)
	assert.Same(t, queued, got)
	assert.NotEmpty(t, got.Id)
	assert.Empty(t, cmd.Id, "the command given is not changed")
	req, err := st.GetDeviceModelReportRequest(ctx, "k7f2.CS201", requestIdOf(t, got))
	require.NoError(t, err)
	assert.Equal(t, store.DeviceModelReportCustom, req.Kind)
	assert.Equal(t, store.DeviceModelReportRequested, req.Status)
	assert.Equal(t, &got.Id, req.CommandId)
	assert.Nil(t, req.ReportBase)

	_, err = devicemodel.RequestReport(ctx, st, nil, &store.Command{Action: "Reset", Payload: []byte(`{}`)}, now)
	assert.Error(t, err)
}

func requestIdOf(t *testing.T, cmd *store.Command) int {
	t.Helper()
	var payload struct {
		RequestId int `json:"requestId"`
	}
	require.NoError(t, json.Unmarshal(cmd.Payload, &payload))
	require.NotZero(t, payload.RequestId)
	return payload.RequestId
}
