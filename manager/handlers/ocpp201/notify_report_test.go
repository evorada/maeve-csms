// SPDX-License-Identifier: Apache-2.0

package ocpp201_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/thoughtworks/maeve-csms/manager/handlers/ocpp201"
	types "github.com/thoughtworks/maeve-csms/manager/ocpp/ocpp201"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/store/inmemory"
	"github.com/thoughtworks/maeve-csms/manager/tenancy"
	"github.com/thoughtworks/maeve-csms/manager/testutil"
	"k8s.io/utils/clock"
)

func TestNotifyReport(t *testing.T) {
	memStore := inmemory.NewStore(clock.RealClock{})
	handler := ocpp201.NotifyReportHandler{Store: memStore, Orgs: &tenancy.Resolver{Stations: memStore}, Clock: clock.RealClock{}}

	tracer, exporter := testutil.GetTracer()

	ctx := context.Background()

	func() {
		ctx, span := tracer.Start(ctx, "test")
		defer span.End()

		req := &types.NotifyReportRequestJson{
			GeneratedAt: "2024-03-18T17:10:00.000Z",
			ReportData: []types.ReportDataType{
				{
					Component: types.ComponentType{Name: "SomeCtrlr"},
					Variable:  types.VariableType{Name: "SomeVar"},
					VariableAttribute: []types.VariableAttributeType{{
						Constant:   false,
						Mutability: makePtr(types.MutabilityEnumTypeReadOnly),
						Persistent: true,
						Type:       makePtr(types.AttributeEnumTypeActual),
						Value:      makePtr("19"),
					}},
				},
			},
			RequestId: 42,
			SeqNo:     1,
			Tbc:       false,
		}

		resp, err := handler.HandleCall(ctx, "cs001", req)
		require.NoError(t, err)
		assert.Equal(t, &types.NotifyReportResponseJson{}, resp)
	}()

	testutil.AssertSpan(t, &exporter.GetSpans()[0], "test", map[string]any{
		"notify_report.generated_at": "2024-03-18T17:10:00.000Z",
		"notify_report.request_id":   42,
		"notify_report.seq_no":       1,
		"notify_report.tbc":          false,
		"notify_report.items":        1,
	})

	settings, err := memStore.LookupChargeStationSettings(ctx, "cs001")
	require.NoError(t, err)
	assert.Nil(t, settings, "the report is not kept as a setting")

	variables, total, err := memStore.ListDeviceModelVariables(ctx, "cs001", store.DeviceModelFilter{})
	require.NoError(t, err)
	require.Equal(t, 1, total)
	assert.Equal(t, "SomeCtrlr", variables[0].ComponentName)
	assert.Equal(t, "SomeVar", variables[0].VariableName)
	assert.Equal(t, makePtr("19"), variables[0].Value)
	assert.Equal(t, makePtr("ReadOnly"), variables[0].Mutability)
	assert.Equal(t, makePtr(true), variables[0].Persistent)
	assert.Equal(t, makePtr(42), variables[0].ReportRequestId)
}
