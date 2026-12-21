// SPDX-License-Identifier: Apache-2.0

package ocpp201_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	handlers "github.com/thoughtworks/maeve-csms/manager/handlers/ocpp201"
	types "github.com/thoughtworks/maeve-csms/manager/ocpp/ocpp201"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/store/inmemory"
	"github.com/thoughtworks/maeve-csms/manager/tenancy"
	"k8s.io/utils/clock"
	clockTest "k8s.io/utils/clock/testing"
)

const dmStation = "k7f2.CS201"

var dmNow = time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)

type deviceModelFixture struct {
	engine  *inmemory.Store
	clock   *clockTest.FakePassiveClock
	orgs    tenancy.StationOrgResolver
	tracker *recordingTracker
	report  handlers.NotifyReportHandler
}

func newDeviceModelFixture(t *testing.T) *deviceModelFixture {
	t.Helper()
	engine := inmemory.NewStore(clock.RealClock{})
	f := &deviceModelFixture{
		engine:  engine,
		clock:   clockTest.NewFakePassiveClock(dmNow),
		orgs:    &tenancy.Resolver{Stations: engine},
		tracker: &recordingTracker{},
	}
	f.report = handlers.NotifyReportHandler{Store: engine, Orgs: f.orgs, Clock: f.clock, CommandTracker: f.tracker}
	return f
}

func reportData(component, variable, value string) types.ReportDataType {
	return types.ReportDataType{
		Component: types.ComponentType{Name: component},
		Variable:  types.VariableType{Name: variable},
		VariableAttribute: []types.VariableAttributeType{{
			Mutability: makePtr(types.MutabilityEnumTypeReadWrite),
			Value:      makePtr(value),
		}},
		VariableCharacteristics: &types.VariableCharacteristicsType{DataType: types.DataEnumTypeString},
	}
}

func (f *deviceModelFixture) notify(t *testing.T, requestId, seqNo int, tbc bool, data ...types.ReportDataType) {
	t.Helper()
	resp, err := f.report.HandleCall(context.Background(), dmStation, &types.NotifyReportRequestJson{
		GeneratedAt: "2026-12-01T09:59:00Z", RequestId: requestId, SeqNo: seqNo, Tbc: tbc, ReportData: data,
	})
	require.NoError(t, err)
	assert.Equal(t, &types.NotifyReportResponseJson{}, resp)
}

func (f *deviceModelFixture) variables(t *testing.T) []string {
	t.Helper()
	vars, _, err := f.engine.ListDeviceModelVariables(context.Background(), dmStation, store.DeviceModelFilter{})
	require.NoError(t, err)
	lines := make([]string, len(vars))
	for i, v := range vars {
		value := "<nil>"
		if v.Value != nil {
			value = *v.Value
		}
		status := ""
		if v.ValueStatus != nil {
			status = " " + *v.ValueStatus
		}
		lines[i] = fmt.Sprintf("%s.%s:%s=%s %s%s", v.ComponentName, v.VariableName, v.AttributeType, value, v.Source, status)
	}
	return lines
}

func (f *deviceModelFixture) request(t *testing.T, requestId int) *store.DeviceModelReportRequest {
	t.Helper()
	req, err := f.engine.GetDeviceModelReportRequest(context.Background(), dmStation, requestId)
	require.NoError(t, err)
	return req
}

func (f *deviceModelFixture) putRequest(t *testing.T, requestId int, kind string, base *string) {
	t.Helper()
	require.NoError(t, f.engine.PutDeviceModelReportRequest(context.Background(), &store.DeviceModelReportRequest{
		OrgId: store.LegacyOrgId, StationKey: dmStation, RequestId: requestId, Kind: kind, ReportBase: base,
		Status: store.DeviceModelReportRequested, RequestedAt: dmNow.Add(-time.Minute),
	}))
}

// A report in three parts fills the device model and ends Complete with three frames; no
// setting is written, the command and the device reports get a summary of each part.
func TestNotifyReportInPartsFillsTheDeviceModel(t *testing.T) {
	f := newDeviceModelFixture(t)
	f.putRequest(t, 7, store.DeviceModelReportBase, makePtr(store.DeviceModelFullInventory))

	f.notify(t, 7, 0, true, reportData("OCPPCommCtrlr", "HeartbeatInterval", "300"))
	assert.Equal(t, store.DeviceModelReportReceiving, f.request(t, 7).Status)
	f.notify(t, 7, 1, true, reportData("SmartChargingCtrlr", "RateUnit", "A,W"))
	f.notify(t, 7, 2, false, reportData("DeviceDataCtrlr", "ItemsPerMessage", "4"))

	req := f.request(t, 7)
	assert.Equal(t, store.DeviceModelReportComplete, req.Status)
	assert.Equal(t, 3, req.Frames)
	assert.Equal(t, makePtr(2), req.LastSeqNo)
	require.NotNil(t, req.GeneratedAt)
	assert.Equal(t, time.Date(2026, 12, 1, 9, 59, 0, 0, time.UTC), *req.GeneratedAt)
	assert.Equal(t, &dmNow, req.CompletedAt)
	assert.Equal(t, []string{
		"DeviceDataCtrlr.ItemsPerMessage:Actual=4 report",
		"OCPPCommCtrlr.HeartbeatInterval:Actual=300 report",
		"SmartChargingCtrlr.RateUnit:Actual=A,W report",
	}, f.variables(t))

	settings, err := f.engine.LookupChargeStationSettings(context.Background(), dmStation)
	require.NoError(t, err)
	assert.Nil(t, settings, "no setting is written")

	require.Len(t, f.tracker.told, 3)
	assert.Equal(t, `report NotifyReport `+dmStation+` {"requestId":7,"seqNo":2,"tbc":false,"generatedAt":"2026-12-01T09:59:00Z","items":1}`,
		f.tracker.told[2])

	reports, total, err := f.engine.ListDeviceReports(context.Background(), dmStation, 0, 10)
	require.NoError(t, err)
	assert.Equal(t, 3, total)
	assert.Equal(t, makePtr(store.DeviceModelFullInventory), reports[0].ReportType)
	assert.Equal(t, 7, reports[0].RequestId)
}

// After the last part of a FullInventory the variables that the report did not have go,
// unless a part was lost.
func TestACompleteFullInventoryRemovesWhatItDidNotReport(t *testing.T) {
	f := newDeviceModelFixture(t)
	f.notify(t, 1, 0, false, reportData("Old", "Gone", "1"), reportData("Kept", "Var", "1"))

	t.Run("a part was lost: nothing goes", func(t *testing.T) {
		f.putRequest(t, 2, store.DeviceModelReportBase, makePtr(store.DeviceModelFullInventory))
		f.notify(t, 2, 0, true, reportData("Kept", "Var", "2"))
		f.notify(t, 2, 2, false, reportData("New", "Var", "2"))
		assert.Equal(t, store.DeviceModelReportComplete, f.request(t, 2).Status)
		assert.Len(t, f.variables(t), 3)
	})

	t.Run("a whole report", func(t *testing.T) {
		f.putRequest(t, 3, store.DeviceModelReportBase, makePtr(store.DeviceModelFullInventory))
		f.notify(t, 3, 0, true, reportData("Kept", "Var", "3"))
		f.notify(t, 3, 1, false, reportData("New", "Var", "3"))
		assert.Equal(t, []string{"Kept.Var:Actual=3 report", "New.Var:Actual=3 report"}, f.variables(t))
	})

	t.Run("not after a report that is not a FullInventory", func(t *testing.T) {
		f.putRequest(t, 4, store.DeviceModelReportBase, makePtr("ConfigurationInventory"))
		f.notify(t, 4, 0, false, reportData("Kept", "Var", "4"))
		assert.Equal(t, []string{"Kept.Var:Actual=4 report", "New.Var:Actual=3 report"}, f.variables(t))
	})
}

// A report that the manager did not ask for is stored, with a request of its own.
func TestAReportWithoutARequestIsStored(t *testing.T) {
	f := newDeviceModelFixture(t)
	f.notify(t, 99, 0, true, reportData("A", "B", "1"))
	req := f.request(t, 99)
	assert.Equal(t, store.DeviceModelReportBase, req.Kind)
	assert.Equal(t, store.DeviceModelReportReceiving, req.Status)
	assert.Equal(t, store.LegacyOrgId, req.OrgId)
	assert.Nil(t, req.ReportBase)
	f.notify(t, 99, 1, false)
	assert.Equal(t, store.DeviceModelReportComplete, f.request(t, 99).Status)
	assert.Equal(t, []string{"A.B:Actual=1 report"}, f.variables(t))
}

// The password of the station, and any WriteOnly attribute, is never stored with a value.
func TestAReportStoresNoSecret(t *testing.T) {
	f := newDeviceModelFixture(t)
	password := reportData("SecurityCtrlr", "BasicAuthPassword", "s3cret")
	writeOnly := reportData("Vendor", "Token", "t0k3n")
	writeOnly.VariableAttribute[0].Mutability = makePtr(types.MutabilityEnumTypeWriteOnly)
	f.notify(t, 1, 0, false, password, writeOnly)
	assert.Equal(t, []string{"SecurityCtrlr.BasicAuthPassword:Actual=<nil> report", "Vendor.Token:Actual=<nil> report"}, f.variables(t))
}

// notImplementedStore is a store that keeps no device model, as Firestore.
type notImplementedStore struct {
	*inmemory.Store
}

func (notImplementedStore) UpsertDeviceModelVariables(context.Context, string, string, []*store.DeviceModelVariable) error {
	return store.ErrNotImplemented
}

func (notImplementedStore) PutDeviceModelReportRequest(context.Context, *store.DeviceModelReportRequest) error {
	return store.ErrNotImplemented
}

func (notImplementedStore) GetDeviceModelReportRequest(context.Context, string, int) (*store.DeviceModelReportRequest, error) {
	return nil, store.ErrNotImplemented
}

func (notImplementedStore) ListDeviceModelVariables(context.Context, string, store.DeviceModelFilter) ([]*store.DeviceModelVariable, int, error) {
	return nil, 0, store.ErrNotImplemented
}

// A store without a device model does not change what the station is answered.
func TestTheStationIsAnsweredWhenTheStoreKeepsNoDeviceModel(t *testing.T) {
	f := newDeviceModelFixture(t)
	st := notImplementedStore{f.engine}
	f.report.Store = st
	f.notify(t, 1, 0, false, reportData("A", "B", "1"))
	assert.Len(t, f.tracker.told, 1, "the command is still told")

	base := handlers.GetBaseReportResultHandler{Store: st, Orgs: f.orgs, Clock: f.clock}
	assert.NoError(t, base.HandleCallResult(context.Background(), dmStation,
		&types.GetBaseReportRequestJson{RequestId: 1, ReportBase: types.ReportBaseEnumTypeFullInventory},
		&types.GetBaseReportResponseJson{Status: types.GenericDeviceModelStatusEnumTypeAccepted}, nil))
	get := handlers.GetVariablesResultHandler{Store: st, Orgs: f.orgs}
	assert.NoError(t, get.HandleCallResult(context.Background(), dmStation, &types.GetVariablesRequestJson{},
		&types.GetVariablesResponseJson{GetVariableResult: []types.GetVariableResultType{{
			Component: types.ComponentType{Name: "A"}, Variable: types.VariableType{Name: "B"},
			AttributeStatus: types.GetVariableStatusEnumTypeAccepted, AttributeValue: makePtr("1"),
		}}}, nil))

	queue := &recordingQueue{}
	(&handlers.BaseReports{Store: st, Commands: queue, Orgs: f.orgs, Clock: f.clock}).RequestIfMissing(context.Background(), dmStation)
	assert.Zero(t, queue.calls)
}

func TestTheAnswerToAReportRequest(t *testing.T) {
	answer := func(t *testing.T, f *deviceModelFixture, requestId int, status types.GenericDeviceModelStatusEnumType) {
		t.Helper()
		h := handlers.GetBaseReportResultHandler{Store: f.engine, Orgs: f.orgs, Clock: f.clock}
		require.NoError(t, h.HandleCallResult(context.Background(), dmStation,
			&types.GetBaseReportRequestJson{RequestId: requestId, ReportBase: types.ReportBaseEnumTypeFullInventory},
			&types.GetBaseReportResponseJson{Status: status}, nil))
	}

	t.Run("NotSupported ends the request", func(t *testing.T) {
		f := newDeviceModelFixture(t)
		f.putRequest(t, 5, store.DeviceModelReportBase, nil)
		answer(t, f, 5, types.GenericDeviceModelStatusEnumTypeNotSupported)
		req := f.request(t, 5)
		assert.Equal(t, store.DeviceModelReportNotSupported, req.Status)
		assert.Equal(t, &dmNow, req.CompletedAt)
		assert.Equal(t, makePtr(store.DeviceModelFullInventory), req.ReportBase, "the base comes from the request")
		open, err := f.engine.FindOpenDeviceModelReportRequest(context.Background(), dmStation, dmNow.Add(-time.Hour))
		require.NoError(t, err)
		assert.Nil(t, open)
	})

	t.Run("Accepted waits for the report", func(t *testing.T) {
		f := newDeviceModelFixture(t)
		answer(t, f, 6, types.GenericDeviceModelStatusEnumTypeAccepted)
		req := f.request(t, 6)
		assert.Equal(t, store.DeviceModelReportAccepted, req.Status, "a request that was not recorded is")
		assert.Nil(t, req.CompletedAt)
	})

	t.Run("an answer after the report does not take it back", func(t *testing.T) {
		f := newDeviceModelFixture(t)
		f.putRequest(t, 8, store.DeviceModelReportBase, makePtr(store.DeviceModelFullInventory))
		f.notify(t, 8, 0, false, reportData("A", "B", "1"))
		answer(t, f, 8, types.GenericDeviceModelStatusEnumTypeAccepted)
		assert.Equal(t, store.DeviceModelReportComplete, f.request(t, 8).Status)
	})

	t.Run("GetReport", func(t *testing.T) {
		f := newDeviceModelFixture(t)
		h := handlers.GetReportResultHandler{Store: f.engine, Orgs: f.orgs, Clock: f.clock}
		require.NoError(t, h.HandleCallResult(context.Background(), dmStation, &types.GetReportRequestJson{RequestId: 9},
			&types.GetReportResponseJson{Status: types.GenericDeviceModelStatusEnumTypeEmptyResultSet}, nil))
		req := f.request(t, 9)
		assert.Equal(t, store.DeviceModelReportCustom, req.Kind)
		assert.Equal(t, store.DeviceModelReportEmptyResultSet, req.Status)
	})
}

func TestGetVariablesResultsGoToTheDeviceModel(t *testing.T) {
	f := newDeviceModelFixture(t)
	f.notify(t, 1, 0, false, reportData("OCPPCommCtrlr", "HeartbeatInterval", "300"))
	h := handlers.GetVariablesResultHandler{Store: f.engine, Orgs: f.orgs}
	require.NoError(t, h.HandleCallResult(context.Background(), dmStation, &types.GetVariablesRequestJson{},
		&types.GetVariablesResponseJson{GetVariableResult: []types.GetVariableResultType{
			{Component: types.ComponentType{Name: "OCPPCommCtrlr"}, Variable: types.VariableType{Name: "HeartbeatInterval"},
				AttributeStatus: types.GetVariableStatusEnumTypeAccepted, AttributeValue: makePtr("60")},
			{Component: types.ComponentType{Name: "OCPPCommCtrlr"}, Variable: types.VariableType{Name: "Unknown"},
				AttributeStatus: types.GetVariableStatusEnumTypeUnknownVariable, AttributeValue: makePtr("ignored")},
			{Component: types.ComponentType{Name: "SecurityCtrlr"}, Variable: types.VariableType{Name: "BasicAuthPassword"},
				AttributeStatus: types.GetVariableStatusEnumTypeAccepted, AttributeValue: makePtr("s3cret")},
		}}, nil))
	assert.Equal(t, []string{
		"OCPPCommCtrlr.HeartbeatInterval:Actual=60 get Accepted",
		"OCPPCommCtrlr.Unknown:Actual=<nil> get UnknownVariable",
		"SecurityCtrlr.BasicAuthPassword:Actual=<nil> get Accepted",
	}, f.variables(t))
	v, err := f.engine.GetDeviceModelVariable(context.Background(), dmStation,
		store.DeviceModelKey{ComponentName: "OCPPCommCtrlr", VariableName: "HeartbeatInterval"})
	require.NoError(t, err)
	assert.Equal(t, makePtr("string"), v.DataType, "the characteristics of the report stay")
	assert.Equal(t, makePtr(1), v.ReportRequestId)
}

func TestSetVariablesResultsSettleOnlyTheirOwnSettings(t *testing.T) {
	ctx := context.Background()
	f := newDeviceModelFixture(t)
	pending := func(value string) *store.ChargeStationSetting {
		return &store.ChargeStationSetting{Value: value, Status: store.ChargeStationSettingStatusPending}
	}
	require.NoError(t, f.engine.UpdateChargeStationSettings(ctx, dmStation, &store.ChargeStationSettings{
		ChargeStationId: dmStation,
		Settings: map[string]*store.ChargeStationSetting{
			"OCPPCommCtrlr/HeartbeatInterval":    pending("60"),
			"TxCtrlr/EVConnectionTimeOut":        pending("30"),
			"SampledDataCtrlr/TxUpdatedInterval": pending("15"),
			"ClockCtrlr/TimeZone":                pending("CET"),
			"ClockCtrlr/TimeSource":              pending("NTP,Heartbeat"),
			"SecurityCtrlr/BasicAuthPassword":    pending("s3cret"),
			"AlignedDataCtrlr/Interval":          pending("900"),
		},
	}))
	set := func(component, variable, value string) types.SetVariableDataType {
		return types.SetVariableDataType{Component: types.ComponentType{Name: component}, Variable: types.VariableType{Name: variable},
			AttributeValue: value}
	}
	result := func(component, variable string, status types.SetVariableStatusEnumType) types.SetVariableResultType {
		return types.SetVariableResultType{Component: types.ComponentType{Name: component}, Variable: types.VariableType{Name: variable},
			AttributeStatus: status}
	}
	request := &types.SetVariablesRequestJson{SetVariableData: []types.SetVariableDataType{
		set("OCPPCommCtrlr", "HeartbeatInterval", "60"),
		set("SampledDataCtrlr", "TxUpdatedInterval", "15"),
		set("ClockCtrlr", "TimeZone", "CET"),
		set("ClockCtrlr", "TimeSource", "NTP"),
		set("SecurityCtrlr", "BasicAuthPassword", "s3cret"),
	}}
	response := &types.SetVariablesResponseJson{SetVariableResult: []types.SetVariableResultType{
		result("OCPPCommCtrlr", "HeartbeatInterval", types.SetVariableStatusEnumTypeAccepted),
		result("SampledDataCtrlr", "TxUpdatedInterval", types.SetVariableStatusEnumTypeRejected),
		result("ClockCtrlr", "TimeZone", types.SetVariableStatusEnumTypeRebootRequired),
		result("ClockCtrlr", "TimeSource", types.SetVariableStatusEnumTypeAccepted),
		result("SecurityCtrlr", "BasicAuthPassword", types.SetVariableStatusEnumTypeAccepted),
	}}
	h := handlers.SetVariablesResultHandler{Store: f.engine, Orgs: f.orgs}
	require.NoError(t, h.HandleCallResult(ctx, dmStation, request, response, nil))

	settings, err := f.engine.LookupChargeStationSettings(ctx, dmStation)
	require.NoError(t, err)
	got := map[string]string{}
	for name, s := range settings.Settings {
		got[name] = s.Value + " " + string(s.Status)
	}
	assert.Equal(t, map[string]string{
		"TxCtrlr/EVConnectionTimeOut": "30 Pending",
		"ClockCtrlr/TimeZone":         "CET RebootRequired",
		// changed after it was sent: it waits for its own SetVariables
		"ClockCtrlr/TimeSource":     "NTP,Heartbeat Pending",
		"AlignedDataCtrlr/Interval": "900 Pending",
	}, got)

	assert.Equal(t, []string{
		"ClockCtrlr.TimeSource:Actual=NTP set Accepted",
		"ClockCtrlr.TimeZone:Actual=CET set RebootRequired",
		"OCPPCommCtrlr.HeartbeatInterval:Actual=60 set Accepted",
		"SampledDataCtrlr.TxUpdatedInterval:Actual=<nil> set Rejected",
		"SecurityCtrlr.BasicAuthPassword:Actual=<nil> set Accepted",
	}, f.variables(t))
}

func TestBaseReports(t *testing.T) {
	ctx := context.Background()
	newReports := func(f *deviceModelFixture, queue *recordingQueue) *handlers.BaseReports {
		return &handlers.BaseReports{Store: f.engine, Commands: queue, Orgs: f.orgs, Clock: f.clock}
	}

	t.Run("a station without a device model is asked once", func(t *testing.T) {
		f := newDeviceModelFixture(t)
		queue := &recordingQueue{}
		reports := newReports(f, queue)
		reports.RequestIfMissing(ctx, dmStation)
		reports.RequestIfMissing(ctx, dmStation)
		require.Len(t, queue.commands, 1, "not while the request is open")

		cmd := queue.commands[0]
		assert.Equal(t, "GetBaseReport", cmd.Action)
		assert.Equal(t, dmStation, cmd.StationKey)
		assert.Equal(t, store.LegacyOrgId, cmd.OrgId)
		assert.Equal(t, makePtr("svc:device-model"), cmd.Actor)
		var payload struct {
			RequestId  int    `json:"requestId"`
			ReportBase string `json:"reportBase"`
		}
		require.NoError(t, json.Unmarshal(cmd.Payload, &payload))
		assert.Equal(t, "FullInventory", payload.ReportBase)
		assert.NotZero(t, payload.RequestId)

		req := f.request(t, payload.RequestId)
		assert.Equal(t, store.DeviceModelReportRequested, req.Status)
		assert.Equal(t, &cmd.Id, req.CommandId)
		assert.Equal(t, makePtr(store.DeviceModelFullInventory), req.ReportBase)

		// an hour later the open request no longer stops a new one
		f.clock.SetTime(dmNow.Add(time.Hour + time.Second))
		reports.RequestIfMissing(ctx, dmStation)
		assert.Len(t, queue.commands, 2)
	})

	t.Run("not a station with a device model", func(t *testing.T) {
		f := newDeviceModelFixture(t)
		f.notify(t, 1, 0, false, reportData("A", "B", "1"))
		queue := &recordingQueue{}
		newReports(f, queue).RequestIfMissing(ctx, dmStation)
		assert.Zero(t, queue.calls)
	})

	// the password of an approval leaves a row of its SetVariables result, without a value
	t.Run("a station of which only SetVariables results are known is asked", func(t *testing.T) {
		f := newDeviceModelFixture(t)
		h := handlers.SetVariablesResultHandler{Store: f.engine, Orgs: f.orgs}
		item := types.SetVariableDataType{Component: types.ComponentType{Name: "SecurityCtrlr"},
			Variable: types.VariableType{Name: "BasicAuthPassword"}, AttributeValue: "0123456789abcdef0123"}
		require.NoError(t, h.HandleCallResult(ctx, dmStation,
			&types.SetVariablesRequestJson{SetVariableData: []types.SetVariableDataType{item}},
			&types.SetVariablesResponseJson{SetVariableResult: []types.SetVariableResultType{{
				Component: item.Component, Variable: item.Variable, AttributeStatus: types.SetVariableStatusEnumTypeAccepted,
			}}}, nil))
		_, rows, err := f.engine.ListDeviceModelVariables(ctx, dmStation, store.DeviceModelFilter{})
		require.NoError(t, err)
		require.Equal(t, 1, rows)

		queue := &recordingQueue{}
		newReports(f, queue).RequestIfMissing(ctx, dmStation)
		require.Len(t, queue.commands, 1)
		assert.Equal(t, "GetBaseReport", queue.commands[0].Action)
	})

	t.Run("a command that cannot be queued closes its request", func(t *testing.T) {
		f := newDeviceModelFixture(t)
		queue := &recordingQueue{err: errors.New("queue down")}
		newReports(f, queue).RequestIfMissing(ctx, dmStation)
		assert.Equal(t, 1, queue.calls)
		open, err := f.engine.FindOpenDeviceModelReportRequest(ctx, dmStation, dmNow.Add(-time.Hour))
		require.NoError(t, err)
		assert.Nil(t, open, "the next boot asks again")
	})

	t.Run("after an accepted boot, without holding up the answer", func(t *testing.T) {
		f := newDeviceModelFixture(t)
		queue := &recordingQueue{}
		boot := handlers.BootNotificationHandler{Clock: f.clock, RuntimeDetailsStore: f.engine, HeartbeatInterval: 60,
			BaseReports: newReports(f, queue)}
		resp, err := boot.HandleCall(ctx, dmStation, &types.BootNotificationRequestJson{
			ChargingStation: types.ChargingStationType{Model: "m", VendorName: "v"}, Reason: types.BootReasonEnumTypePowerUp})
		require.NoError(t, err)
		assert.Equal(t, types.RegistrationStatusEnumTypeAccepted, resp.(*types.BootNotificationResponseJson).Status)
		assert.Eventually(t, func() bool {
			queue.mu.Lock()
			defer queue.mu.Unlock()
			return len(queue.commands) == 1
		}, 5*time.Second, 10*time.Millisecond)
	})
}
