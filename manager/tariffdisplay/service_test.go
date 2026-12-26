// SPDX-License-Identifier: Apache-2.0

package tariffdisplay_test

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	clockTest "k8s.io/utils/clock/testing"

	"github.com/thoughtworks/maeve-csms/manager/money"
	"github.com/thoughtworks/maeve-csms/manager/ocpp/ocpp201"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/store/inmemory"
	"github.com/thoughtworks/maeve-csms/manager/tariffdisplay"
	"github.com/thoughtworks/maeve-csms/manager/tariffs"
	"github.com/thoughtworks/maeve-csms/manager/tenancy"
)

// tariffClockTime is a Monday.
var tariffClockTime = time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC)

const (
	syncOrg     = "0193b2d8-0000-7000-8000-0000000000a1"
	syncStation = "aaaa.CP201"
	receiptText = "Ask for your receipt."
)

// recordingQueue keeps the commands that were queued.
type recordingQueue struct {
	mu       sync.Mutex
	commands []*store.Command
}

func (q *recordingQueue) Enqueue(_ context.Context, cmd *store.Command) (*store.Command, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	queued := *cmd
	if queued.Id == "" {
		queued.Id = fmt.Sprintf("cmd-%d", len(q.commands)+1)
	}
	q.commands = append(q.commands, &queued)
	return &queued, nil
}

func (q *recordingQueue) list() []*store.Command {
	q.mu.Lock()
	defer q.mu.Unlock()
	return append([]*store.Command(nil), q.commands...)
}

type syncFixture struct {
	engine       *inmemory.Store
	queue        *recordingQueue
	service      *tariffdisplay.Service
	tenant       *store.Tenant
	euro, dollar *store.Tariff
	location     *store.AssetLocation
}

func energyTariff(currency string, price money.Amount) *store.TariffVersion {
	vat := money.Percent(2100)
	return &store.TariffVersion{
		Currency: currency,
		Elements: []store.TariffElement{{PriceComponents: []store.PriceComponent{
			{Type: store.PriceComponentEnergy, Price: price, Vat: &vat, StepSize: 1},
		}}},
		CreatedBy: "user:alice",
	}
}

func newSyncFixture(t *testing.T) *syncFixture {
	t.Helper()
	ctx := context.Background()
	clk := clockTest.NewFakePassiveClock(tariffClockTime)
	engine := inmemory.NewStore(clk)
	f := &syncFixture{engine: engine, queue: &recordingQueue{}}

	f.tenant = &store.Tenant{OrgId: syncOrg, Path: store.OrgPathLabel(syncOrg), Slug: "tenant-a", OrgKey: "aaaa",
		Parties: []store.TenantParty{{Id: "party-a", Role: "CPO", CountryCode: "BE", PartyId: "AAA"}}}
	require.NoError(t, engine.PutTenant(ctx, f.tenant))
	resolver := &tenancy.Resolver{Mode: tenancy.ModeMulti, Tenants: engine, Stations: engine, DefaultOrgId: syncOrg}

	f.euro = f.tariff(t, energyTariff("EUR", 3000))
	f.dollar = f.tariff(t, energyTariff("USD", 4000))

	f.station(t, syncStation, "2.0.1")
	f.location = &store.AssetLocation{
		OrgId: syncOrg, PartyRef: "party-a", Address: "Rue Neuve 1", City: "Brussels", Country: "BEL",
		Latitude: "50.850346", Longitude: "4.351721", TimeZone: "Europe/Brussels", Publish: true,
	}
	require.NoError(t, engine.CreateAssetLocation(ctx, f.location))
	f.evse(t, syncStation, 1, &f.euro.Id)

	f.service = &tariffdisplay.Service{
		Store: engine,
		Selector: &tariffs.Selector{Assets: engine, Registry: engine, Tariffs: engine, Groups: engine, Tokens: engine,
			Tenants: &tenancy.ConfigProvider{Resolver: resolver}},
		Orgs:                     resolver,
		Commands:                 f.queue,
		Clock:                    clk,
		TotalCostFallbackMessage: receiptText,
		IdleDisplayMessageId:     tariffdisplay.DefaultIdleDisplayMessageId,
	}
	return f
}

func (f *syncFixture) tariff(t *testing.T, v *store.TariffVersion) *store.Tariff {
	t.Helper()
	tariff := &store.Tariff{OrgId: syncOrg, PartyRef: "party-a", Name: v.Currency}
	require.NoError(t, f.engine.CreateTariff(context.Background(), tariff, v))
	return tariff
}

// station registers a charge station of the org that booted with the OCPP version ("":
// it never booted).
func (f *syncFixture) station(t *testing.T, stationKey, ocppVersion string) {
	t.Helper()
	ctx := context.Background()
	require.NoError(t, f.engine.SetChargeStationAuth(ctx, stationKey, &store.ChargeStationAuth{SecurityProfile: store.TLSWithBasicAuth, OrgId: syncOrg}))
	if ocppVersion != "" {
		require.NoError(t, f.engine.SetChargeStationRuntimeDetails(ctx, stationKey, &store.ChargeStationRuntimeDetails{OcppVersion: ocppVersion}))
	}
}

// evse adds an EVSE with one connector with the tariff to the station.
func (f *syncFixture) evse(t *testing.T, stationKey string, ocppEvseId int, tariffRef *string) {
	t.Helper()
	require.NoError(t, f.engine.CreateAssetEvse(context.Background(), &store.AssetEvse{
		OrgId: syncOrg, LocationId: f.location.Id, StationKey: stationKey, OcppEvseId: ocppEvseId,
		Connectors: []*store.AssetConnector{{
			OcppConnectorId: 1, Standard: "IEC_62196_T2", Format: "SOCKET", PowerType: "AC_3_PHASE", MaxVoltage: 400, MaxAmperage: 32,
			TariffRef: tariffRef,
		}},
	}))
}

func (f *syncFixture) deviceModel(t *testing.T, stationKey string, rows ...*store.DeviceModelVariable) {
	t.Helper()
	require.NoError(t, f.engine.UpsertDeviceModelVariables(context.Background(), syncOrg, stationKey, rows))
}

// tariffCostCtrlr is the TariffCostCtrlr of a station that can show tariffs and costs,
// and shows neither: values gives the value of a variable ("Enabled/Tariff"), set to
// "-" to leave the variable out.
func tariffCostCtrlr(values map[string]string) []*store.DeviceModelVariable {
	tariff, cost := ptr(tariffdisplay.InstanceTariff), ptr(tariffdisplay.InstanceCost)
	all := []struct {
		variable   string
		instance   *string
		value      string
		mutability string
	}{
		{tariffdisplay.VariableAvailable, tariff, "true", "ReadOnly"},
		{tariffdisplay.VariableAvailable, cost, "true", "ReadOnly"},
		{tariffdisplay.VariableEnabled, tariff, "false", "ReadWrite"},
		{tariffdisplay.VariableEnabled, cost, "false", "ReadWrite"},
		{tariffdisplay.VariableCurrency, nil, "", "ReadWrite"},
		{tariffdisplay.VariableTariffFallback, nil, "", "ReadWrite"},
		{tariffdisplay.VariableTotalCostFallback, nil, "", "ReadWrite"},
	}
	var rows []*store.DeviceModelVariable
	for _, v := range all {
		key := v.variable
		if v.instance != nil {
			key += "/" + *v.instance
		}
		value := v.value
		if given, ok := values[key]; ok {
			value = given
		}
		if value == "-" {
			continue
		}
		mutability := v.mutability
		if given, ok := values[key+"#mutability"]; ok {
			mutability = given
		}
		rows = append(rows, row(tariffdisplay.Component, v.variable, v.instance, value, mutability))
	}
	return rows
}

// setVariables returns the variables of the SetVariables that were queued, by variable
// ("Enabled/Tariff"), with the commands.
func (f *syncFixture) setVariables(t *testing.T) (map[string]string, []*store.Command) {
	t.Helper()
	values := map[string]string{}
	var commands []*store.Command
	for _, cmd := range f.queue.list() {
		if cmd.Action != "SetVariables" {
			continue
		}
		commands = append(commands, cmd)
		var req ocpp201.SetVariablesRequestJson
		require.NoError(t, json.Unmarshal(cmd.Payload, &req))
		for _, d := range req.SetVariableData {
			assert.Equal(t, ocpp201.ComponentType{Name: tariffdisplay.Component}, d.Component)
			require.NotNil(t, d.AttributeType)
			assert.Equal(t, ocpp201.AttributeEnumTypeActual, *d.AttributeType)
			key := d.Variable.Name
			if d.Variable.Instance != nil {
				key += "/" + *d.Variable.Instance
			}
			values[key] = d.AttributeValue
		}
	}
	return values, commands
}

func TestSyncStationTariffConfig(t *testing.T) {
	ctx := context.Background()

	t.Run("one SetVariables with the currency and the fallback texts", func(t *testing.T) {
		f := newSyncFixture(t)
		f.deviceModel(t, syncStation, tariffCostCtrlr(nil)...)
		require.NoError(t, f.service.SyncStationTariffConfig(ctx, syncStation))

		values, commands := f.setVariables(t)
		require.Len(t, commands, 1)
		assert.Equal(t, map[string]string{
			"Currency":                 "EUR",
			"TariffFallbackMessage":    "0.363 EUR/kWh",
			"TotalCostFallbackMessage": receiptText,
			"Enabled/Tariff":           "true",
			"Enabled/Cost":             "true",
		}, values)
		cmd := commands[0]
		assert.Equal(t, syncOrg, cmd.OrgId)
		assert.Equal(t, syncStation, cmd.StationKey)
		assert.Equal(t, "ocpp2.0.1", cmd.OcppVersion)
		require.NotNil(t, cmd.Actor)
		assert.Equal(t, tariffdisplay.Actor, *cmd.Actor)
	})

	t.Run("only the variables that differ", func(t *testing.T) {
		f := newSyncFixture(t)
		f.deviceModel(t, syncStation, tariffCostCtrlr(map[string]string{
			"Currency": "EUR", "Enabled/Tariff": "true", "Enabled/Cost": "TRUE", "TotalCostFallbackMessage": receiptText,
			"TariffFallbackMessage": "0.30 EUR/kWh",
		})...)
		require.NoError(t, f.service.SyncStationTariffConfig(ctx, syncStation))
		values, commands := f.setVariables(t)
		require.Len(t, commands, 1)
		assert.Equal(t, map[string]string{"TariffFallbackMessage": "0.363 EUR/kWh"}, values)
	})

	t.Run("nothing when all match", func(t *testing.T) {
		f := newSyncFixture(t)
		f.deviceModel(t, syncStation, tariffCostCtrlr(map[string]string{
			"Currency": "EUR", "Enabled/Tariff": "true", "Enabled/Cost": "true", "TotalCostFallbackMessage": receiptText,
			"TariffFallbackMessage": "0.363 EUR/kWh",
		})...)
		require.NoError(t, f.service.SyncStationTariffConfig(ctx, syncStation))
		assert.Empty(t, f.queue.list())
	})

	t.Run("read-only and absent variables are left out", func(t *testing.T) {
		f := newSyncFixture(t)
		f.deviceModel(t, syncStation, tariffCostCtrlr(map[string]string{
			"Currency": "USD", "Currency#mutability": "ReadOnly",
			"TotalCostFallbackMessage": "-",
			"Available/Cost":           "false",
		})...)
		require.NoError(t, f.service.SyncStationTariffConfig(ctx, syncStation))
		values, commands := f.setVariables(t)
		require.Len(t, commands, 1)
		assert.Equal(t, map[string]string{"TariffFallbackMessage": "0.363 EUR/kWh", "Enabled/Tariff": "true"}, values)
	})

	t.Run("a text is cut to the most characters of its variable", func(t *testing.T) {
		f := newSyncFixture(t)
		rows := tariffCostCtrlr(nil)
		for _, r := range rows {
			if r.VariableName == tariffdisplay.VariableTariffFallback {
				r.MaxLimit = ptr(10.0)
			}
		}
		f.deviceModel(t, syncStation, rows...)
		require.NoError(t, f.service.SyncStationTariffConfig(ctx, syncStation))
		values, _ := f.setVariables(t)
		assert.Equal(t, "0.363", values["TariffFallbackMessage"])
	})

	t.Run("an empty total_cost_fallback_message leaves the text of the station", func(t *testing.T) {
		f := newSyncFixture(t)
		f.service.TotalCostFallbackMessage = ""
		f.deviceModel(t, syncStation, tariffCostCtrlr(map[string]string{"TotalCostFallbackMessage": "Their text"})...)
		require.NoError(t, f.service.SyncStationTariffConfig(ctx, syncStation))
		values, _ := f.setVariables(t)
		assert.NotContains(t, values, "TotalCostFallbackMessage")
	})

	t.Run("mixed currencies: the currency of the default tariff of the tenant", func(t *testing.T) {
		f := newSyncFixture(t)
		f.evse(t, syncStation, 2, &f.dollar.Id)
		f.tenant.ConfigVersion++
		f.tenant.Config = json.RawMessage(fmt.Sprintf(`{"version":%d,"default_tariff_ref":%q}`, f.tenant.ConfigVersion, f.dollar.Id))
		require.NoError(t, tenancy.ValidateConfig(f.tenant.Config))
		require.NoError(t, f.engine.PutTenant(ctx, f.tenant))
		f.deviceModel(t, syncStation, tariffCostCtrlr(map[string]string{"Currency": "EUR"})...)
		require.NoError(t, f.service.SyncStationTariffConfig(ctx, syncStation))
		values, _ := f.setVariables(t)
		assert.Equal(t, "USD", values["Currency"])
		// the default tariff of the station is still the one of EVSE 1
		assert.Equal(t, "0.363 EUR/kWh", values["TariffFallbackMessage"])
	})

	t.Run("mixed currencies without a default tariff: the currency is left as it is", func(t *testing.T) {
		f := newSyncFixture(t)
		f.evse(t, syncStation, 2, &f.dollar.Id)
		f.deviceModel(t, syncStation, tariffCostCtrlr(map[string]string{"Currency": "GBP"})...)
		require.NoError(t, f.service.SyncStationTariffConfig(ctx, syncStation))
		values, commands := f.setVariables(t)
		require.Len(t, commands, 1)
		assert.NotContains(t, values, "Currency")
		assert.Equal(t, "0.363 EUR/kWh", values["TariffFallbackMessage"])
	})

	t.Run("a station of a suspended tenant gets the same", func(t *testing.T) {
		f := newSyncFixture(t)
		f.tenant.Status = store.TenantStatusSuspended
		f.tenant.ConfigVersion++
		require.NoError(t, f.engine.PutTenant(ctx, f.tenant))
		f.deviceModel(t, syncStation, tariffCostCtrlr(nil)...)
		require.NoError(t, f.service.SyncStationTariffConfig(ctx, syncStation))
		values, commands := f.setVariables(t)
		require.Len(t, commands, 1)
		assert.Equal(t, "EUR", values["Currency"])
		assert.Equal(t, "true", values["Enabled/Tariff"])
	})

	for name, ocppVersion := range map[string]string{"an OCPP 1.6 station": "1.6", "a station that never booted": ""} {
		t.Run(name+" gets nothing", func(t *testing.T) {
			f := newSyncFixture(t)
			f.station(t, "aaaa.OTHER", ocppVersion)
			f.deviceModel(t, "aaaa.OTHER", tariffCostCtrlr(nil)...)
			require.NoError(t, f.service.SyncStationTariffConfig(ctx, "aaaa.OTHER"))
			assert.Empty(t, f.queue.list())
		})
	}

	t.Run("a station without a device model gets nothing", func(t *testing.T) {
		f := newSyncFixture(t)
		f.service.IdleDisplay = true
		require.NoError(t, f.service.SyncStationTariffConfig(ctx, syncStation))
		assert.Empty(t, f.queue.list())
	})

	t.Run("without a command queue nothing is configured", func(t *testing.T) {
		f := newSyncFixture(t)
		f.service.Commands = nil
		f.deviceModel(t, syncStation, tariffCostCtrlr(nil)...)
		require.NoError(t, f.service.SyncStationTariffConfig(ctx, syncStation))
		assert.Empty(t, f.queue.list())
	})
}

func TestSyncOrgInBackground(t *testing.T) {
	f := newSyncFixture(t)
	f.station(t, "aaaa.SECOND", "2.0.1")
	f.station(t, "aaaa.LEGACY", "1.6")
	for _, stationKey := range []string{syncStation, "aaaa.SECOND", "aaaa.LEGACY"} {
		f.deviceModel(t, stationKey, tariffCostCtrlr(nil)...)
	}

	ctx, cancel := context.WithCancel(context.Background())
	f.service.SyncOrgInBackground(ctx, syncOrg)
	// the sync goes on after the request that asked for it
	cancel()

	require.Eventually(t, func() bool { return len(f.queue.list()) == 2 }, 5*time.Second, 10*time.Millisecond)
	var stations []string
	for _, cmd := range f.queue.list() {
		assert.Equal(t, "SetVariables", cmd.Action)
		stations = append(stations, cmd.StationKey)
	}
	assert.ElementsMatch(t, []string{syncStation, "aaaa.SECOND"}, stations)
}

func TestIdleTariffDisplay(t *testing.T) {
	ctx := context.Background()
	// a station that can show display messages and has no TariffCostCtrlr
	displayOnly := row("DisplayMessageCtrlr", "Enabled", nil, "true", "ReadWrite")

	t.Run("off by default", func(t *testing.T) {
		f := newSyncFixture(t)
		f.deviceModel(t, syncStation, displayOnly)
		require.NoError(t, f.service.SyncStationTariffConfig(ctx, syncStation))
		assert.Empty(t, f.queue.list())
	})

	t.Run("on: sent once with the configured id", func(t *testing.T) {
		f := newSyncFixture(t)
		f.service.IdleDisplay = true
		f.service.IdleDisplayMessageId = 42
		f.deviceModel(t, syncStation, displayOnly)
		require.NoError(t, f.service.SyncStationTariffConfig(ctx, syncStation))
		require.NoError(t, f.service.SyncStationTariffConfig(ctx, syncStation))

		commands := f.queue.list()
		require.Len(t, commands, 1, "the stored message is not sent again")
		cmd := commands[0]
		assert.Equal(t, "SetDisplayMessage", cmd.Action)
		assert.Equal(t, syncOrg, cmd.OrgId)
		require.NotNil(t, cmd.Actor)
		assert.Equal(t, tariffdisplay.Actor, *cmd.Actor)
		var req ocpp201.SetDisplayMessageRequestJson
		require.NoError(t, json.Unmarshal(cmd.Payload, &req))
		assert.Equal(t, 42, req.Message.Id)
		assert.Equal(t, ocpp201.MessagePriorityEnumTypeNormalCycle, req.Message.Priority)
		require.NotNil(t, req.Message.State)
		assert.Equal(t, ocpp201.MessageStateEnumTypeIdle, *req.Message.State)
		assert.Equal(t, "0.363 EUR/kWh", req.Message.Message.Content)

		// a new price is sent again
		require.NoError(t, f.engine.AddTariffVersion(ctx, f.euro.Id, 1, energyTariff("EUR", 3500)))
		require.NoError(t, f.service.SyncStationTariffConfig(ctx, syncStation))
		require.Len(t, f.queue.list(), 2)
	})

	t.Run("not for a station with the TariffCostCtrlr", func(t *testing.T) {
		f := newSyncFixture(t)
		f.service.IdleDisplay = true
		f.deviceModel(t, syncStation, append(tariffCostCtrlr(nil), displayOnly)...)
		require.NoError(t, f.service.SyncStationTariffConfig(ctx, syncStation))
		for _, cmd := range f.queue.list() {
			assert.Equal(t, "SetVariables", cmd.Action)
		}
	})
}
