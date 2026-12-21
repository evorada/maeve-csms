// SPDX-License-Identifier: Apache-2.0

package tariffdisplay_test

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	clockTest "k8s.io/utils/clock/testing"

	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/store/inmemory"
	"github.com/thoughtworks/maeve-csms/manager/tariffdisplay"
)

const (
	capabilitiesOrg     = "0193b2d8-0000-7000-8000-0000000000c1"
	capabilitiesStation = "cccc.CP201"
)

// row is an attribute Actual of the device model.
func row(component, variable string, instance *string, value string, mutability string) *store.DeviceModelVariable {
	v := &store.DeviceModelVariable{
		DeviceModelKey: store.DeviceModelKey{ComponentName: component, VariableName: variable, VariableInstance: instance},
		Mutability:     &mutability,
		Source:         store.DeviceModelSourceReport,
	}
	if value != "" {
		v.Value = &value
	}
	return v
}

func ptr[T any](v T) *T { return &v }

// noDeviceModel is a store that keeps no device model: listing the variables fails with
// err, finding a full inventory with fullErr.
type noDeviceModel struct {
	store.DeviceModelStore
	err, fullErr error
}

func (n noDeviceModel) ListDeviceModelVariables(context.Context, string, store.DeviceModelFilter) ([]*store.DeviceModelVariable, int, error) {
	return nil, 0, n.err
}

func (n noDeviceModel) FindCompleteFullInventoryReportRequest(context.Context, string) (*store.DeviceModelReportRequest, error) {
	return nil, n.fullErr
}

// fullInventory stores a GetBaseReport of the station with the report base and the status,
// of two parts of which frames were stored.
func fullInventory(t *testing.T, engine store.DeviceModelStore, base, status string, frames int) {
	t.Helper()
	at := tariffClockTime
	require.NoError(t, engine.PutDeviceModelReportRequest(context.Background(), &store.DeviceModelReportRequest{
		OrgId: capabilitiesOrg, StationKey: capabilitiesStation, RequestId: 7, Kind: store.DeviceModelReportBase, ReportBase: &base,
		Status: status, RequestedAt: at, LastSeqNo: ptr(1), Frames: frames, CompletedAt: &at,
	}))
}

func TestStationCapabilities(t *testing.T) {
	ctx := context.Background()
	newStore := func(t *testing.T, rows ...*store.DeviceModelVariable) *inmemory.Store {
		t.Helper()
		engine := inmemory.NewStore(clockTest.NewFakePassiveClock(tariffClockTime))
		if len(rows) > 0 {
			require.NoError(t, engine.UpsertDeviceModelVariables(ctx, capabilitiesOrg, capabilitiesStation, rows))
		}
		return engine
	}
	tariff, cost := ptr(tariffdisplay.InstanceTariff), ptr(tariffdisplay.InstanceCost)

	t.Run("no device model", func(t *testing.T) {
		c, err := tariffdisplay.StationCapabilities(ctx, newStore(t), capabilitiesStation)
		require.NoError(t, err)
		assert.Equal(t, tariffdisplay.Capabilities{}, c)
		assert.True(t, c.ShowsTariff(), "what is not known is shown")
		assert.True(t, c.ShowsCost())
	})

	t.Run("a device model without the component", func(t *testing.T) {
		engine := newStore(t, row("DisplayMessageCtrlr", "Enabled", nil, "true", "ReadWrite"))
		c, err := tariffdisplay.StationCapabilities(ctx, engine, capabilitiesStation)
		require.NoError(t, err)
		assert.False(t, c.Known)
		assert.True(t, c.ShowsTariff())
	})

	t.Run("a complete full inventory without the component", func(t *testing.T) {
		engine := newStore(t, row("DisplayMessageCtrlr", "Enabled", nil, "true", "ReadWrite"))
		fullInventory(t, engine, store.DeviceModelFullInventory, store.DeviceModelReportComplete, 2)
		c, err := tariffdisplay.StationCapabilities(ctx, engine, capabilitiesStation)
		require.NoError(t, err)
		assert.Equal(t, tariffdisplay.Capabilities{Known: true}, c)
		assert.False(t, c.ShowsTariff(), "a station that reported all it has and no TariffCostCtrlr shows no tariff")
		assert.False(t, c.ShowsCost())
	})

	t.Run("not known before a whole full inventory completed", func(t *testing.T) {
		for name, report := range map[string]struct {
			base, status string
			frames       int
		}{
			"receiving":              {store.DeviceModelFullInventory, store.DeviceModelReportReceiving, 2},
			"a lost part":            {store.DeviceModelFullInventory, store.DeviceModelReportComplete, 1},
			"a configuration report": {"ConfigurationInventory", store.DeviceModelReportComplete, 2},
		} {
			engine := newStore(t, row("DisplayMessageCtrlr", "Enabled", nil, "true", "ReadWrite"))
			fullInventory(t, engine, report.base, report.status, report.frames)
			c, err := tariffdisplay.StationCapabilities(ctx, engine, capabilitiesStation)
			require.NoError(t, err)
			assert.False(t, c.Known, name)
			assert.True(t, c.ShowsCost(), name)
		}
	})

	t.Run("part of the component", func(t *testing.T) {
		engine := newStore(t,
			row(tariffdisplay.Component, tariffdisplay.VariableAvailable, tariff, "true", "ReadOnly"),
			row(tariffdisplay.Component, tariffdisplay.VariableEnabled, tariff, "false", "ReadWrite"))
		c, err := tariffdisplay.StationCapabilities(ctx, engine, capabilitiesStation)
		require.NoError(t, err)
		assert.Equal(t, tariffdisplay.Capabilities{TariffAvailable: true, Known: true}, c)
		assert.False(t, c.ShowsTariff())
		assert.False(t, c.ShowsCost(), "a station that has the component and no Enabled[Cost] shows no cost")
	})

	t.Run("all of the component", func(t *testing.T) {
		engine := newStore(t,
			row(tariffdisplay.Component, tariffdisplay.VariableAvailable, tariff, "true", "ReadOnly"),
			row(tariffdisplay.Component, tariffdisplay.VariableAvailable, cost, "TRUE", "ReadOnly"),
			row(tariffdisplay.Component, tariffdisplay.VariableEnabled, tariff, "true", "ReadWrite"),
			row(tariffdisplay.Component, tariffdisplay.VariableEnabled, cost, "true", "ReadWrite"),
			row(tariffdisplay.Component, tariffdisplay.VariableCurrency, nil, "EUR", "ReadWrite"),
			row(tariffdisplay.Component, tariffdisplay.VariableTariffFallback, nil, "Ask", "ReadWrite"),
			row(tariffdisplay.Component, tariffdisplay.VariableTotalCostFallback, nil, "Ask", "ReadWrite"))
		c, err := tariffdisplay.StationCapabilities(ctx, engine, capabilitiesStation)
		require.NoError(t, err)
		assert.Equal(t, tariffdisplay.Capabilities{
			TariffAvailable: true, TariffEnabled: true, CostAvailable: true, CostEnabled: true, Currency: ptr("EUR"), Known: true,
		}, c)
		assert.True(t, c.ShowsTariff())
		assert.True(t, c.ShowsCost())
	})

	t.Run("a store without a device model", func(t *testing.T) {
		c, err := tariffdisplay.StationCapabilities(ctx, noDeviceModel{err: store.ErrNotImplemented}, capabilitiesStation)
		require.NoError(t, err)
		assert.False(t, c.Known)
	})

	t.Run("a device model that cannot be read counts as not known", func(t *testing.T) {
		failing := noDeviceModel{err: errors.New("the database is down")}
		_, err := tariffdisplay.StationCapabilities(ctx, failing, capabilitiesStation)
		assert.Error(t, err)
		c := tariffdisplay.ReadCapabilities(ctx, failing, capabilitiesStation)
		assert.False(t, c.Known)
		assert.True(t, c.ShowsTariff())

		failing = noDeviceModel{fullErr: errors.New("the database is down")}
		_, err = tariffdisplay.StationCapabilities(ctx, failing, capabilitiesStation)
		assert.Error(t, err, "the reports cannot be read")
		assert.False(t, tariffdisplay.ReadCapabilities(ctx, failing, capabilitiesStation).Known)

		c, err = tariffdisplay.StationCapabilities(ctx, noDeviceModel{fullErr: store.ErrNotImplemented}, capabilitiesStation)
		require.NoError(t, err)
		assert.False(t, c.Known, "a store without the reports")
	})
}
