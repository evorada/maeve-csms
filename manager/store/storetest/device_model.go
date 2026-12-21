// SPDX-License-Identifier: Apache-2.0

package storetest

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thoughtworks/maeve-csms/manager/store"
)

const (
	deviceModelOrg          = "0193b2c4-0000-7000-8000-0000000000d1"
	deviceModelOtherOrg     = "0193b2c4-0000-7000-8000-0000000000d2"
	deviceModelStation      = "d4m1.CS201"
	deviceModelOtherStation = "d4m1.CS202"
)

var deviceModelAt = time.Date(2026, 12, 1, 9, 30, 0, 123456000, time.UTC)

// deviceModelLine is a variable as "component[instance]@evse/connector.variable[instance]:attribute=value".
func deviceModelLine(v *store.DeviceModelVariable) string {
	opt := func(s *string) string {
		if s == nil {
			return ""
		}
		return "[" + *s + "]"
	}
	num := func(i *int) string {
		if i == nil {
			return "-"
		}
		return fmt.Sprint(*i)
	}
	value := "<nil>"
	if v.Value != nil {
		value = *v.Value
	}
	return fmt.Sprintf("%s%s@%s/%s.%s%s:%s=%s", v.ComponentName, opt(v.ComponentInstance), num(v.EvseId),
		num(v.ConnectorId), v.VariableName, opt(v.VariableInstance), v.AttributeType, value)
}

func deviceModelLines(vars []*store.DeviceModelVariable) []string {
	lines := make([]string, len(vars))
	for i, v := range vars {
		lines[i] = deviceModelLine(v)
	}
	return lines
}

func reportedVariable(component, variable, value string, requestId int) *store.DeviceModelVariable {
	return &store.DeviceModelVariable{
		DeviceModelKey: store.DeviceModelKey{ComponentName: component, VariableName: variable},
		Value:          ptr(value), Mutability: ptr("ReadWrite"), DataType: ptr("string"),
		Source: store.DeviceModelSourceReport, ReportRequestId: ptr(requestId), UpdatedAt: deviceModelAt,
	}
}

// TestDeviceModelStore checks a store.DeviceModelStore. newStore returns an empty store.
func TestDeviceModelStore(t *testing.T, newStore func(t *testing.T) store.Engine) {
	ctx := context.Background()

	t.Run("an upsert of the same keys, NULLs included, stores each key once", func(t *testing.T) {
		s := newStore(t)
		vars := []*store.DeviceModelVariable{
			reportedVariable("OCPPCommCtrlr", "HeartbeatInterval", "300", 7),
			{
				DeviceModelKey: store.DeviceModelKey{ComponentName: "EVSE", EvseId: ptr(1), VariableName: "Power",
					AttributeType: store.DeviceModelAttributeMaxSet},
				Value: ptr("22000"), Unit: ptr("W"), Source: store.DeviceModelSourceReport, ReportRequestId: ptr(7),
			},
		}
		require.NoError(t, s.UpsertDeviceModelVariables(ctx, deviceModelOrg, deviceModelStation, vars))
		require.NoError(t, s.UpsertDeviceModelVariables(ctx, deviceModelOrg, deviceModelStation, vars))
		// an empty attribute type is Actual
		again := reportedVariable("OCPPCommCtrlr", "HeartbeatInterval", "600", 7)
		again.AttributeType = store.DeviceModelAttributeActual
		require.NoError(t, s.UpsertDeviceModelVariables(ctx, deviceModelOrg, deviceModelStation, []*store.DeviceModelVariable{again}))

		got, total, err := s.ListDeviceModelVariables(ctx, deviceModelStation, store.DeviceModelFilter{})
		require.NoError(t, err)
		assert.Equal(t, 2, total)
		assert.Equal(t, []string{"EVSE@1/-.Power:MaxSet=22000", "OCPPCommCtrlr@-/-.HeartbeatInterval:Actual=600"},
			deviceModelLines(got))
		assert.Equal(t, deviceModelOrg, got[1].OrgId)
		assert.Equal(t, deviceModelStation, got[1].StationKey)
		assert.Equal(t, deviceModelAt, got[1].UpdatedAt)
		assert.Equal(t, ptr("W"), got[0].Unit)

		// the same key twice in one upsert: the last one counts
		require.NoError(t, s.UpsertDeviceModelVariables(ctx, deviceModelOrg, deviceModelStation, []*store.DeviceModelVariable{
			reportedVariable("OCPPCommCtrlr", "HeartbeatInterval", "1", 7),
			reportedVariable("OCPPCommCtrlr", "HeartbeatInterval", "2", 7),
		}))
		v, err := s.GetDeviceModelVariable(ctx, deviceModelStation, store.DeviceModelKey{ComponentName: "OCPPCommCtrlr", VariableName: "HeartbeatInterval"})
		require.NoError(t, err)
		assert.Equal(t, ptr("2"), v.Value)
	})

	t.Run("a partial upsert keeps what it does not say", func(t *testing.T) {
		s := newStore(t)
		reported := reportedVariable("SmartChargingCtrlr", "RateUnit", "A,W", 3)
		reported.ValuesList, reported.SupportsMonitoring, reported.Persistent = ptr("A,W"), ptr(true), ptr(true)
		reported.MinLimit, reported.MaxLimit = ptr(0.5), ptr(1e3)
		require.NoError(t, s.UpsertDeviceModelVariables(ctx, deviceModelOrg, deviceModelStation, []*store.DeviceModelVariable{reported}))

		later := deviceModelAt.Add(time.Minute)
		require.NoError(t, s.UpsertDeviceModelVariables(ctx, deviceModelOtherOrg, deviceModelStation, []*store.DeviceModelVariable{{
			DeviceModelKey: store.DeviceModelKey{ComponentName: "SmartChargingCtrlr", VariableName: "RateUnit"},
			Value:          ptr("A"), ValueStatus: ptr("Accepted"), Source: store.DeviceModelSourceGet,
			ReportRequestId: ptr(99), UpdatedAt: later,
		}}))

		v, err := s.GetDeviceModelVariable(ctx, deviceModelStation, store.DeviceModelKey{ComponentName: "SmartChargingCtrlr", VariableName: "RateUnit"})
		require.NoError(t, err)
		assert.Equal(t, ptr("A"), v.Value)
		assert.Equal(t, ptr("Accepted"), v.ValueStatus)
		assert.Equal(t, store.DeviceModelSourceGet, v.Source)
		assert.Equal(t, ptr(3), v.ReportRequestId, "only a report replaces the report of a variable")
		assert.Equal(t, deviceModelOtherOrg, v.OrgId, "the org is the one of the last write")
		assert.Equal(t, later, v.UpdatedAt)
		assert.Equal(t, ptr("ReadWrite"), v.Mutability)
		assert.Equal(t, ptr("string"), v.DataType)
		assert.Equal(t, ptr("A,W"), v.ValuesList)
		assert.Equal(t, ptr(true), v.SupportsMonitoring)
		assert.Equal(t, ptr(true), v.Persistent)
		assert.Equal(t, ptr(0.5), v.MinLimit)
		assert.Equal(t, ptr(1e3), v.MaxLimit)
		assert.Nil(t, v.Constant)
		assert.Nil(t, v.Unit)

		// a later report replaces its report id
		require.NoError(t, s.UpsertDeviceModelVariables(ctx, deviceModelOrg, deviceModelStation, []*store.DeviceModelVariable{
			reportedVariable("SmartChargingCtrlr", "RateUnit", "W", 4)}))
		v, err = s.GetDeviceModelVariable(ctx, deviceModelStation, store.DeviceModelKey{ComponentName: "SmartChargingCtrlr", VariableName: "RateUnit"})
		require.NoError(t, err)
		assert.Equal(t, ptr(4), v.ReportRequestId)
		assert.Equal(t, store.DeviceModelSourceReport, v.Source)
	})

	t.Run("a WriteOnly attribute never keeps a value", func(t *testing.T) {
		s := newStore(t)
		secret := reportedVariable("SecurityCtrlr", "BasicAuthPassword", "s3cret", 1)
		secret.Mutability = ptr(store.DeviceModelWriteOnly)
		require.NoError(t, s.UpsertDeviceModelVariables(ctx, deviceModelOrg, deviceModelStation, []*store.DeviceModelVariable{secret}))
		key := store.DeviceModelKey{ComponentName: "SecurityCtrlr", VariableName: "BasicAuthPassword"}
		v, err := s.GetDeviceModelVariable(ctx, deviceModelStation, key)
		require.NoError(t, err)
		assert.Nil(t, v.Value)
		assert.Equal(t, ptr("s3cret"), secret.Value, "the input is not changed")

		// a value without mutability for a stored WriteOnly attribute
		require.NoError(t, s.UpsertDeviceModelVariables(ctx, deviceModelOrg, deviceModelStation, []*store.DeviceModelVariable{{
			DeviceModelKey: key, Value: ptr("s3cret"), Source: store.DeviceModelSourceSet,
		}}))
		v, err = s.GetDeviceModelVariable(ctx, deviceModelStation, key)
		require.NoError(t, err)
		assert.Nil(t, v.Value)
		assert.Equal(t, store.DeviceModelSourceSet, v.Source)

		// a stored value goes when the attribute turns out to be WriteOnly
		other := reportedVariable("Vendor", "Token", "t0k3n", 1)
		other.Mutability = nil
		require.NoError(t, s.UpsertDeviceModelVariables(ctx, deviceModelOrg, deviceModelStation, []*store.DeviceModelVariable{other}))
		require.NoError(t, s.UpsertDeviceModelVariables(ctx, deviceModelOrg, deviceModelStation, []*store.DeviceModelVariable{{
			DeviceModelKey: store.DeviceModelKey{ComponentName: "Vendor", VariableName: "Token"},
			Mutability:     ptr(store.DeviceModelWriteOnly), Source: store.DeviceModelSourceReport, ReportRequestId: ptr(2),
		}}))
		v, err = s.GetDeviceModelVariable(ctx, deviceModelStation, store.DeviceModelKey{ComponentName: "Vendor", VariableName: "Token"})
		require.NoError(t, err)
		assert.Nil(t, v.Value)
	})

	t.Run("a variable that cannot be stored is refused", func(t *testing.T) {
		s := newStore(t)
		for name, v := range map[string]*store.DeviceModelVariable{
			"no component":   {DeviceModelKey: store.DeviceModelKey{VariableName: "X"}, Source: store.DeviceModelSourceGet},
			"no variable":    {DeviceModelKey: store.DeviceModelKey{ComponentName: "X"}, Source: store.DeviceModelSourceGet},
			"no source":      {DeviceModelKey: store.DeviceModelKey{ComponentName: "X", VariableName: "Y"}},
			"attribute type": {DeviceModelKey: store.DeviceModelKey{ComponentName: "X", VariableName: "Y", AttributeType: "Other"}, Source: store.DeviceModelSourceGet},
		} {
			err := s.UpsertDeviceModelVariables(ctx, deviceModelOrg, deviceModelStation, []*store.DeviceModelVariable{
				reportedVariable("Good", "One", "1", 1), v})
			assert.Error(t, err, name)
		}
		assert.Error(t, s.UpsertDeviceModelVariables(ctx, "not-an-org", deviceModelStation,
			[]*store.DeviceModelVariable{reportedVariable("Good", "One", "1", 1)}))
		_, total, err := s.ListDeviceModelVariables(ctx, deviceModelStation, store.DeviceModelFilter{})
		require.NoError(t, err)
		assert.Zero(t, total, "nothing of a refused upsert is stored")
	})

	t.Run("the list filters, orders and pages", func(t *testing.T) {
		s := newStore(t)
		vars := []*store.DeviceModelVariable{
			reportedVariable("b", "x", "1", 1),
			reportedVariable("a", "y", "2", 1),
			reportedVariable("a", "x", "3", 1),
		}
		evse := reportedVariable("a", "x", "4", 1)
		evse.EvseId = ptr(2)
		connector := reportedVariable("a", "x", "5", 1)
		connector.EvseId, connector.ConnectorId = ptr(2), ptr(1)
		instance := reportedVariable("a", "x", "6", 1)
		instance.ComponentInstance = ptr("i")
		target := reportedVariable("a", "x", "7", 1)
		target.AttributeType = store.DeviceModelAttributeTarget
		upper := reportedVariable("B", "x", "8", 1)
		vars = append(vars, evse, connector, instance, target, upper)
		require.NoError(t, s.UpsertDeviceModelVariables(ctx, deviceModelOrg, deviceModelStation, vars))
		require.NoError(t, s.UpsertDeviceModelVariables(ctx, deviceModelOrg, deviceModelOtherStation,
			[]*store.DeviceModelVariable{reportedVariable("a", "x", "other", 1)}))

		all, total, err := s.ListDeviceModelVariables(ctx, deviceModelStation, store.DeviceModelFilter{})
		require.NoError(t, err)
		assert.Equal(t, 8, total)
		assert.Equal(t, []string{
			"B@-/-.x:Actual=8",
			"a@-/-.x:Actual=3",
			"a@-/-.x:Target=7",
			"a@-/-.y:Actual=2",
			"a@2/-.x:Actual=4",
			"a@2/1.x:Actual=5",
			"a[i]@-/-.x:Actual=6",
			"b@-/-.x:Actual=1",
		}, deviceModelLines(all))

		page, total, err := s.ListDeviceModelVariables(ctx, deviceModelStation, store.DeviceModelFilter{Limit: 3, Offset: 2})
		require.NoError(t, err)
		assert.Equal(t, 8, total)
		assert.Equal(t, deviceModelLines(all[2:5]), deviceModelLines(page))

		past, total, err := s.ListDeviceModelVariables(ctx, deviceModelStation, store.DeviceModelFilter{Offset: 10})
		require.NoError(t, err)
		assert.Equal(t, 8, total)
		assert.Empty(t, past)

		filtered, total, err := s.ListDeviceModelVariables(ctx, deviceModelStation, store.DeviceModelFilter{
			ComponentName: ptr("a"), VariableName: ptr("x"), EvseId: ptr(2)})
		require.NoError(t, err)
		assert.Equal(t, 2, total)
		assert.Equal(t, []string{"a@2/-.x:Actual=4", "a@2/1.x:Actual=5"}, deviceModelLines(filtered))

		byVariable, total, err := s.ListDeviceModelVariables(ctx, deviceModelStation, store.DeviceModelFilter{VariableName: ptr("y")})
		require.NoError(t, err)
		assert.Equal(t, 1, total)
		assert.Equal(t, []string{"a@-/-.y:Actual=2"}, deviceModelLines(byVariable))

		none, total, err := s.ListDeviceModelVariables(ctx, "d4m1.UNKNOWN", store.DeviceModelFilter{})
		require.NoError(t, err)
		assert.Zero(t, total)
		assert.Empty(t, none)

		_, err = s.GetDeviceModelVariable(ctx, deviceModelStation, store.DeviceModelKey{ComponentName: "a", VariableName: "x", EvseId: ptr(3)})
		assert.ErrorIs(t, err, store.ErrNotFound)
		v, err := s.GetDeviceModelVariable(ctx, deviceModelStation, store.DeviceModelKey{ComponentName: "a", VariableName: "x",
			EvseId: ptr(2), ConnectorId: ptr(1)})
		require.NoError(t, err)
		assert.Equal(t, ptr("5"), v.Value)
	})

	t.Run("a complete report removes what it did not report", func(t *testing.T) {
		s := newStore(t)
		got := reportedVariable("a", "got", "1", 1)
		got.Source, got.ReportRequestId = store.DeviceModelSourceGet, nil
		require.NoError(t, s.UpsertDeviceModelVariables(ctx, deviceModelOrg, deviceModelStation, []*store.DeviceModelVariable{
			reportedVariable("a", "old", "1", 1), reportedVariable("a", "kept", "1", 1), got,
		}))
		require.NoError(t, s.UpsertDeviceModelVariables(ctx, deviceModelOrg, deviceModelStation, []*store.DeviceModelVariable{
			reportedVariable("a", "kept", "2", 2), reportedVariable("a", "new", "2", 2),
		}))
		require.NoError(t, s.UpsertDeviceModelVariables(ctx, deviceModelOrg, deviceModelOtherStation, []*store.DeviceModelVariable{
			reportedVariable("a", "old", "1", 1),
		}))

		removed, err := s.DeleteDeviceModelVariablesNotInReport(ctx, deviceModelStation, 2)
		require.NoError(t, err)
		assert.Equal(t, int64(2), removed)
		left, _, err := s.ListDeviceModelVariables(ctx, deviceModelStation, store.DeviceModelFilter{})
		require.NoError(t, err)
		assert.Equal(t, []string{"a@-/-.kept:Actual=2", "a@-/-.new:Actual=2"}, deviceModelLines(left))
		_, total, err := s.ListDeviceModelVariables(ctx, deviceModelOtherStation, store.DeviceModelFilter{})
		require.NoError(t, err)
		assert.Equal(t, 1, total, "another charge station keeps its variables")
	})

	t.Run("report requests", func(t *testing.T) {
		s := newStore(t)
		_, err := s.GetDeviceModelReportRequest(ctx, deviceModelStation, 1)
		assert.ErrorIs(t, err, store.ErrNotFound)
		open, err := s.FindOpenDeviceModelReportRequest(ctx, deviceModelStation, deviceModelAt.Add(-time.Hour))
		require.NoError(t, err)
		assert.Nil(t, open)

		commandId := "0193b2c4-0000-7000-8000-00000000c0de"
		req := &store.DeviceModelReportRequest{
			OrgId: deviceModelOrg, StationKey: deviceModelStation, RequestId: 1, Kind: store.DeviceModelReportBase,
			ReportBase: ptr(store.DeviceModelFullInventory), Status: store.DeviceModelReportRequested,
			CommandId: ptr(commandId), RequestedAt: deviceModelAt,
		}
		require.NoError(t, s.PutDeviceModelReportRequest(ctx, req))
		got, err := s.GetDeviceModelReportRequest(ctx, deviceModelStation, 1)
		require.NoError(t, err)
		assert.Equal(t, req, got)

		open, err = s.FindOpenDeviceModelReportRequest(ctx, deviceModelStation, deviceModelAt)
		require.NoError(t, err)
		require.NotNil(t, open)
		assert.Equal(t, 1, open.RequestId)
		open, err = s.FindOpenDeviceModelReportRequest(ctx, deviceModelStation, deviceModelAt.Add(time.Second))
		require.NoError(t, err)
		assert.Nil(t, open, "requested before since")

		// a newer open request is found first, and a closed one is not found
		newer := *req
		newer.RequestId, newer.Kind, newer.ReportBase, newer.CommandId = 2, store.DeviceModelReportCustom, nil, nil
		newer.Status, newer.RequestedAt = store.DeviceModelReportReceiving, deviceModelAt.Add(time.Minute)
		require.NoError(t, s.PutDeviceModelReportRequest(ctx, &newer))
		closed := newer
		closed.RequestId, closed.Status, closed.RequestedAt = 3, store.DeviceModelReportComplete, deviceModelAt.Add(2*time.Minute)
		require.NoError(t, s.PutDeviceModelReportRequest(ctx, &closed))
		open, err = s.FindOpenDeviceModelReportRequest(ctx, deviceModelStation, deviceModelAt.Add(-time.Hour))
		require.NoError(t, err)
		require.NotNil(t, open)
		assert.Equal(t, 2, open.RequestId)

		// a put replaces the request
		generated, completed := deviceModelAt.Add(3*time.Minute), deviceModelAt.Add(4*time.Minute)
		done := *req
		done.Status, done.GeneratedAt, done.CompletedAt, done.LastSeqNo, done.Frames = store.DeviceModelReportComplete,
			&generated, &completed, ptr(4), 5
		require.NoError(t, s.PutDeviceModelReportRequest(ctx, &done))
		got, err = s.GetDeviceModelReportRequest(ctx, deviceModelStation, 1)
		require.NoError(t, err)
		assert.Equal(t, &done, got)

		for _, s2 := range []string{store.DeviceModelReportAccepted, store.DeviceModelReportRequested, store.DeviceModelReportReceiving} {
			assert.True(t, store.DeviceModelReportOpen(s2), s2)
		}
		for _, s2 := range []string{store.DeviceModelReportRejected, store.DeviceModelReportNotSupported,
			store.DeviceModelReportEmptyResultSet, store.DeviceModelReportComplete} {
			assert.False(t, store.DeviceModelReportOpen(s2), s2)
		}

		bad := *req
		bad.Kind = "other"
		assert.Error(t, s.PutDeviceModelReportRequest(ctx, &bad))
		bad = *req
		bad.OrgId = "not-an-org"
		assert.Error(t, s.PutDeviceModelReportRequest(ctx, &bad))
	})

	t.Run("the last complete full inventory", func(t *testing.T) {
		s := newStore(t)
		full, err := s.FindCompleteFullInventoryReportRequest(ctx, deviceModelStation)
		require.NoError(t, err)
		assert.Nil(t, full)

		request := func(station string, id int, base *string, kind, status string, completed time.Duration) *store.DeviceModelReportRequest {
			r := &store.DeviceModelReportRequest{
				OrgId: deviceModelOrg, StationKey: station, RequestId: id, Kind: kind, ReportBase: base, Status: status,
				RequestedAt: deviceModelAt, LastSeqNo: ptr(0), Frames: 1,
			}
			if completed > 0 {
				r.CompletedAt = ptr(deviceModelAt.Add(completed))
			}
			return r
		}
		fullInventory, configuration := ptr(store.DeviceModelFullInventory), ptr("ConfigurationInventory")
		last := request(deviceModelStation, 2, fullInventory, store.DeviceModelReportBase, store.DeviceModelReportComplete, 2*time.Minute)
		for _, r := range []*store.DeviceModelReportRequest{
			request(deviceModelStation, 1, fullInventory, store.DeviceModelReportBase, store.DeviceModelReportComplete, time.Minute),
			last,
			request(deviceModelStation, 3, fullInventory, store.DeviceModelReportBase, store.DeviceModelReportReceiving, 0),
			request(deviceModelStation, 4, configuration, store.DeviceModelReportBase, store.DeviceModelReportComplete, 3*time.Minute),
			request(deviceModelStation, 5, nil, store.DeviceModelReportCustom, store.DeviceModelReportComplete, 3*time.Minute),
			request(deviceModelOtherStation, 6, fullInventory, store.DeviceModelReportBase, store.DeviceModelReportComplete, 3*time.Minute),
		} {
			require.NoError(t, s.PutDeviceModelReportRequest(ctx, r))
		}
		full, err = s.FindCompleteFullInventoryReportRequest(ctx, deviceModelStation)
		require.NoError(t, err)
		assert.Equal(t, last, full)
	})

	t.Run("the device model of an org is deleted with it", func(t *testing.T) {
		s := newStore(t)
		require.NoError(t, s.UpsertDeviceModelVariables(ctx, deviceModelOrg, deviceModelStation, []*store.DeviceModelVariable{
			reportedVariable("a", "x", "1", 1), reportedVariable("a", "y", "1", 1)}))
		require.NoError(t, s.UpsertDeviceModelVariables(ctx, deviceModelOtherOrg, deviceModelOtherStation, []*store.DeviceModelVariable{
			reportedVariable("a", "x", "1", 1)}))
		for _, r := range []*store.DeviceModelReportRequest{
			{OrgId: deviceModelOrg, StationKey: deviceModelStation, RequestId: 1, Kind: store.DeviceModelReportBase,
				Status: store.DeviceModelReportComplete, RequestedAt: deviceModelAt},
			{OrgId: deviceModelOtherOrg, StationKey: deviceModelOtherStation, RequestId: 1, Kind: store.DeviceModelReportBase,
				Status: store.DeviceModelReportComplete, RequestedAt: deviceModelAt},
		} {
			require.NoError(t, s.PutDeviceModelReportRequest(ctx, r))
		}

		removed, err := s.DeleteDeviceModelForOrg(ctx, deviceModelOrg)
		require.NoError(t, err)
		assert.Equal(t, int64(3), removed)
		_, total, err := s.ListDeviceModelVariables(ctx, deviceModelStation, store.DeviceModelFilter{})
		require.NoError(t, err)
		assert.Zero(t, total)
		_, err = s.GetDeviceModelReportRequest(ctx, deviceModelStation, 1)
		assert.ErrorIs(t, err, store.ErrNotFound)

		_, total, err = s.ListDeviceModelVariables(ctx, deviceModelOtherStation, store.DeviceModelFilter{})
		require.NoError(t, err)
		assert.Equal(t, 1, total)
		_, err = s.GetDeviceModelReportRequest(ctx, deviceModelOtherStation, 1)
		assert.NoError(t, err)

		_, err = s.DeleteDeviceModelForOrg(ctx, "not-an-org")
		assert.Error(t, err)
	})
}

// TestChargeStationSettingKeyDeletion checks DeleteChargeStationSettingKeys of a store.
// newStore returns an empty store.
func TestChargeStationSettingKeyDeletion(t *testing.T, newStore func(t *testing.T) store.Engine) {
	ctx := context.Background()
	s := newStore(t)
	csId := deviceModelStation
	require.NoError(t, s.SetChargeStationAuth(ctx, csId, &store.ChargeStationAuth{SecurityProfile: store.TLSWithBasicAuth, OrgId: deviceModelOrg}))
	require.NoError(t, s.UpdateChargeStationSettings(ctx, csId, &store.ChargeStationSettings{
		ChargeStationId: csId,
		Settings: map[string]*store.ChargeStationSetting{
			"OCPPCommCtrlr/HeartbeatInterval": {Value: "300", Status: store.ChargeStationSettingStatusPending},
			"SecurityCtrlr/Identity":          {Value: "cs", Status: store.ChargeStationSettingStatusPending},
			"EVSE;1/Power;MaxSet":             {Value: "1", Status: store.ChargeStationSettingStatusPending},
		},
	}))

	require.NoError(t, s.DeleteChargeStationSettingKeys(ctx, csId, []string{"OCPPCommCtrlr/HeartbeatInterval", "EVSE;1/Power;MaxSet", "Unknown/Key"}))
	settings, err := s.LookupChargeStationSettings(ctx, csId)
	require.NoError(t, err)
	require.NotNil(t, settings)
	assert.Len(t, settings.Settings, 1)
	assert.Contains(t, settings.Settings, "SecurityCtrlr/Identity")

	require.NoError(t, s.DeleteChargeStationSettingKeys(ctx, csId, nil))
	require.NoError(t, s.DeleteChargeStationSettingKeys(ctx, "d4m1.NO-SETTINGS", []string{"A/B"}))
	settings, err = s.LookupChargeStationSettings(ctx, "d4m1.NO-SETTINGS")
	require.NoError(t, err)
	assert.Nil(t, settings)
}
