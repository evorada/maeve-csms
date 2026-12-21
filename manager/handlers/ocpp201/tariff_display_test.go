// SPDX-License-Identifier: Apache-2.0

package ocpp201_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	handlers "github.com/thoughtworks/maeve-csms/manager/handlers/ocpp201"
	types "github.com/thoughtworks/maeve-csms/manager/ocpp/ocpp201"
	"github.com/thoughtworks/maeve-csms/manager/services"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/tariffdisplay"
	"github.com/thoughtworks/maeve-csms/manager/tariffs"
	"github.com/thoughtworks/maeve-csms/manager/tenancy"
)

// The driver sees the tariff before charging, the cost so far while charging and the
// final cost at the end, where the station can show them (TariffCostCtrlr).

// withTariffDisplay gives the handler of the fixture the texts of the tariffs and costs,
// and has the cost so far sent only to a station that shows costs.
func withTariffDisplay(f *tariffFixture) *tariffdisplay.Service {
	display := &tariffdisplay.Service{
		Store: f.engine, Selector: f.handler.TariffSelector, Orgs: f.handler.OrgResolver, Clock: f.handler.Clock,
	}
	f.handler.TariffDisplay = display
	if f.handler.CostUpdates != nil {
		f.handler.CostUpdates.DeviceModel = f.engine
	}
	return display
}

// showing stores the TariffCostCtrlr of the station of the fixture: it can show the tariff
// and the cost, and shows those that are enabled.
func (f *tariffFixture) showing(t *testing.T, tariffEnabled, costEnabled bool) {
	t.Helper()
	text := func(b bool) *string {
		if b {
			return makePtr("true")
		}
		return makePtr("false")
	}
	variable := func(name, instance string, value *string) *store.DeviceModelVariable {
		return &store.DeviceModelVariable{
			DeviceModelKey: store.DeviceModelKey{ComponentName: tariffdisplay.Component, VariableName: name, VariableInstance: &instance},
			Value:          value, Mutability: makePtr("ReadWrite"), Source: store.DeviceModelSourceReport,
		}
	}
	require.NoError(t, f.engine.UpsertDeviceModelVariables(context.Background(), tariffOrgA, tariffStation, []*store.DeviceModelVariable{
		variable(tariffdisplay.VariableAvailable, tariffdisplay.InstanceTariff, text(true)),
		variable(tariffdisplay.VariableAvailable, tariffdisplay.InstanceCost, text(true)),
		variable(tariffdisplay.VariableEnabled, tariffdisplay.InstanceTariff, text(tariffEnabled)),
		variable(tariffdisplay.VariableEnabled, tariffdisplay.InstanceCost, text(costEnabled)),
	}))
}

// fullInventory stores a FullInventory report of the station of the fixture with the
// status that reported another component than TariffCostCtrlr; whole says whether all its
// parts were stored.
func (f *tariffFixture) fullInventory(t *testing.T, status string, whole bool) {
	t.Helper()
	ctx := context.Background()
	require.NoError(t, f.engine.UpsertDeviceModelVariables(ctx, tariffOrgA, tariffStation, []*store.DeviceModelVariable{{
		DeviceModelKey: store.DeviceModelKey{ComponentName: "OCPPCommCtrlr", VariableName: "HeartbeatInterval"},
		Value:          makePtr("300"), Source: store.DeviceModelSourceReport, ReportRequestId: makePtr(7),
	}}))
	now := f.handler.Clock.Now()
	request := &store.DeviceModelReportRequest{
		OrgId: tariffOrgA, StationKey: tariffStation, RequestId: 7, Kind: store.DeviceModelReportBase,
		ReportBase: makePtr(store.DeviceModelFullInventory), Status: status, RequestedAt: now, LastSeqNo: makePtr(1), Frames: 2,
	}
	if !whole {
		request.Frames = 1
	}
	if status == store.DeviceModelReportComplete {
		request.CompletedAt = &now
	}
	require.NoError(t, f.engine.PutDeviceModelReportRequest(ctx, request))
}

// noDeviceModelEngine is a store that keeps no device model, as Firestore.
type noDeviceModelEngine struct {
	store.Engine
}

func (noDeviceModelEngine) ListDeviceModelVariables(context.Context, string, store.DeviceModelFilter) ([]*store.DeviceModelVariable, int, error) {
	return nil, 0, store.ErrNotImplemented
}

func (noDeviceModelEngine) FindCompleteFullInventoryReportRequest(context.Context, string) (*store.DeviceModelReportRequest, error) {
	return nil, store.ErrNotImplemented
}

// authorize handles an Authorize of the token at the station of the fixture.
func (f *tariffFixture) authorize(t *testing.T, idToken string) types.IdTokenInfoType {
	t.Helper()
	handler := handlers.AuthorizeHandler{TokenAuthService: f.handler.TokenAuthService, TariffDisplay: f.handler.TariffDisplay}
	resp, err := handler.HandleCall(context.Background(), tariffStation, &types.AuthorizeRequestJson{
		IdToken: types.IdTokenType{Type: types.IdTokenEnumTypeISO14443, IdToken: idToken},
	})
	require.NoError(t, err)
	return resp.(*types.AuthorizeResponseJson).IdTokenInfo
}

func utf8Message(content string, language *string) *types.MessageContentType {
	return &types.MessageContentType{Content: content, Format: types.MessageFormatEnumTypeUTF8, Language: language}
}

// suspended makes the org of the fixture a suspended tenant, and has the handler resolve
// the orgs of the tenants.
func (f *tariffFixture) suspended(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	require.NoError(t, f.engine.PutTenant(ctx, &store.Tenant{
		OrgId: tariffOrgA, Path: store.OrgPathLabel(tariffOrgA), Slug: "tenant-a", OrgKey: "aaaa", Hostnames: []string{"a.example"},
	}))
	found, err := f.engine.SetTenantStatus(ctx, tariffOrgA, store.TenantStatusSuspended)
	require.NoError(t, err)
	require.True(t, found)
	resolver := &tenancy.Resolver{Mode: tenancy.ModeMulti, Tenants: f.engine, Stations: f.engine}
	f.handler.OrgResolver = resolver
	f.handler.TokenAuthService = &services.OcppTokenAuthService{
		Clock: f.handler.Clock, TokenStore: f.engine, OrgResolver: resolver, Registry: f.engine, AllowAnyToken: true,
	}
	if f.handler.TariffDisplay != nil {
		f.handler.TariffDisplay.Orgs = resolver
	}
}

func TestAuthorizeShowsTheTariff(t *testing.T) {
	t.Run("an accepted token gets the tariff of its token group", func(t *testing.T) {
		f := newTariffFixture(t)
		withTariffDisplay(f)
		info := f.authorize(t, "EMP00001")
		assert.Equal(t, types.AuthorizationStatusEnumTypeAccepted, info.Status)
		assert.Equal(t, utf8Message("0.00 EUR/kWh", nil), info.PersonalMessage)
		assert.Nil(t, info.Language1)
	})

	t.Run("another token gets the tariff of connector 1 of EVSE 1", func(t *testing.T) {
		f := newTariffFixture(t)
		withTariffDisplay(f)
		info := f.authorize(t, "RFID0001")
		assert.Equal(t, utf8Message("0.30 EUR/kWh", nil), info.PersonalMessage)
	})

	t.Run("in the language of the token", func(t *testing.T) {
		ctx := context.Background()
		f := newTariffFixture(t)
		withTariffDisplay(f)
		v := tariffVersion(3000)
		v.AltText = []store.DisplayText{{Language: "en", Text: "30 cents a kWh"}, {Language: "nl", Text: "30 cent per kWh"}}
		require.NoError(t, f.engine.AddTariffVersion(ctx, f.regular.Id, 1, v))
		token, err := f.engine.LookupTokenForOrg(ctx, tariffOrgA, "RFID0001")
		require.NoError(t, err)
		token.LanguageCode = makePtr("nl")
		require.NoError(t, f.engine.SetToken(ctx, token))

		info := f.authorize(t, "RFID0001")
		assert.Equal(t, utf8Message("30 cent per kWh", makePtr("nl")), info.PersonalMessage)
		assert.Equal(t, makePtr("nl"), info.Language1)
	})

	t.Run("a rejected token gets none", func(t *testing.T) {
		f := newTariffFixture(t)
		withTariffDisplay(f)
		info := f.authorize(t, "UNKNOWN1")
		assert.NotEqual(t, types.AuthorizationStatusEnumTypeAccepted, info.Status)
		assert.Nil(t, info.PersonalMessage)
	})

	t.Run("none where the tariff is not enabled", func(t *testing.T) {
		f := newTariffFixture(t)
		withTariffDisplay(f)
		f.showing(t, false, true)
		info := f.authorize(t, "RFID0001")
		assert.Equal(t, types.AuthorizationStatusEnumTypeAccepted, info.Status)
		assert.Nil(t, info.PersonalMessage)
	})

	t.Run("where it is enabled", func(t *testing.T) {
		f := newTariffFixture(t)
		withTariffDisplay(f)
		f.showing(t, true, false)
		assert.NotNil(t, f.authorize(t, "RFID0001").PersonalMessage)
	})

	t.Run("none where a complete full report has no TariffCostCtrlr", func(t *testing.T) {
		f := newTariffFixture(t)
		withTariffDisplay(f)
		f.fullInventory(t, store.DeviceModelReportComplete, true)
		info := f.authorize(t, "RFID0001")
		assert.Equal(t, types.AuthorizationStatusEnumTypeAccepted, info.Status)
		assert.Nil(t, info.PersonalMessage)
	})

	t.Run("still before the full report is complete, or when it lost a part", func(t *testing.T) {
		for name, report := range map[string]struct {
			status string
			whole  bool
		}{
			"receiving": {store.DeviceModelReportReceiving, true},
			"lost part": {store.DeviceModelReportComplete, false},
		} {
			f := newTariffFixture(t)
			withTariffDisplay(f)
			f.fullInventory(t, report.status, report.whole)
			assert.NotNil(t, f.authorize(t, "RFID0001").PersonalMessage, name)
		}
	})

	t.Run("a tariff that cannot be selected: accepted without it", func(t *testing.T) {
		f := newTariffFixture(t)
		display := withTariffDisplay(f)
		display.Selector = &tariffs.Selector{Assets: f.engine, Registry: f.engine, Tariffs: failingTariffs{f.engine}, Groups: f.engine, Tokens: f.engine}
		info := f.authorize(t, "RFID0001")
		assert.Equal(t, types.AuthorizationStatusEnumTypeAccepted, info.Status)
		assert.Nil(t, info.PersonalMessage)
	})

	t.Run("a station of a suspended tenant gets the same", func(t *testing.T) {
		f := newTariffFixture(t)
		withTariffDisplay(f)
		f.suspended(t)
		info := f.authorize(t, "EMP00001")
		assert.Equal(t, types.AuthorizationStatusEnumTypeAccepted, info.Status)
		assert.Equal(t, utf8Message("0.00 EUR/kWh", nil), info.PersonalMessage)
	})

	t.Run("without the tariff display nothing changes", func(t *testing.T) {
		f := newTariffFixture(t)
		info := f.authorize(t, "RFID0001")
		assert.Equal(t, types.AuthorizationStatusEnumTypeAccepted, info.Status)
		assert.Nil(t, info.PersonalMessage)
	})
}

// failingTariffs is a tariff store that cannot be read.
type failingTariffs struct {
	store.TariffStore
}

func (failingTariffs) LookupTariff(context.Context, string) (*store.Tariff, error) {
	return nil, errors.New("the tariffs cannot be read")
}

func (failingTariffs) LookupTariffVersion(context.Context, string, int) (*store.TariffVersion, error) {
	return nil, errors.New("the tariffs cannot be read")
}

// failingTariffEngine is the store with tariffs that cannot be read.
type failingTariffEngine struct {
	store.Engine
}

func (failingTariffEngine) LookupTariffVersion(context.Context, string, int) (*store.TariffVersion, error) {
	return nil, errors.New("the tariffs cannot be read")
}

func TestTransactionEventShowsTheTariffAndTheCost(t *testing.T) {
	started := func() *types.TransactionEventRequestJson {
		return withToken(analysisEvent(types.TransactionEventEnumTypeStarted, "tx-1", 0, 0, 100_000, 1, 1), "EMP00001")
	}
	updated := func() *types.TransactionEventRequestJson {
		return analysisEvent(types.TransactionEventEnumTypeUpdated, "tx-1", 1, 30, 105_500, 1, 1)
	}
	ended := func() *types.TransactionEventRequestJson {
		return analysisEvent(types.TransactionEventEnumTypeEnded, "tx-1", 2, 60, 111_000, 1, 1)
	}

	t.Run("the tariff, the cost so far and the final cost", func(t *testing.T) {
		queue := &recordingQueue{}
		f := withCostUpdates(newCostFixture(t), queue)
		withTariffDisplay(f)

		// the first event with a token: the tariff of the transaction
		answer := f.answer(t, withToken(analysisEvent(types.TransactionEventEnumTypeStarted, "tx-1", 0, 0, 100_000, 1, 1), "RFID0001"))
		require.NotNil(t, answer.IdTokenInfo)
		assert.Equal(t, utf8Message("0.30 EUR/kWh", nil), answer.IdTokenInfo.PersonalMessage)
		assert.Nil(t, answer.UpdatedPersonalMessage)

		// the cost so far, with the CostUpdated
		f.setTime(analysisSessionStart.Add(30 * time.Minute))
		answer = f.answer(t, updated())
		assert.Equal(t, utf8Message("1.65 EUR · 5.50 kWh", nil), answer.UpdatedPersonalMessage)
		assert.Equal(t, []types.CostUpdatedRequestJson{costUpdated("tx-1", 1.65)}, queue.costs(t))

		// no CostUpdated is due within the minute: no text either
		f.setTime(analysisSessionStart.Add(30*time.Minute + 30*time.Second))
		answer = f.answer(t, analysisEvent(types.TransactionEventEnumTypeUpdated, "tx-1", 2, 30, 106_000, 1, 1))
		assert.Nil(t, answer.UpdatedPersonalMessage)

		// the final cost
		answer = f.answer(t, analysisEvent(types.TransactionEventEnumTypeEnded, "tx-1", 3, 60, 111_000, 1, 1))
		assert.Equal(t, makePtr(3.3), answer.TotalCost)
		assert.Equal(t, utf8Message("Total 3.30 EUR · 11.00 kWh", nil), answer.UpdatedPersonalMessage)
	})

	t.Run("the tariff pinned to the transaction", func(t *testing.T) {
		f := newCostFixture(t)
		withTariffDisplay(f)
		answer := f.answer(t, started())
		assertTariff(t, f.employee, 1, tariffs.SourceTokenGroup, f.stored(t, "tx-1"))
		assert.Equal(t, utf8Message("0.00 EUR/kWh", nil), answer.IdTokenInfo.PersonalMessage)
	})

	t.Run("the token of a later event", func(t *testing.T) {
		f := newCostFixture(t)
		withTariffDisplay(f)
		answer := f.answer(t, analysisEvent(types.TransactionEventEnumTypeStarted, "tx-1", 0, 0, 100_000, 1, 1))
		assert.Nil(t, answer.IdTokenInfo)
		answer = f.answer(t, withToken(updated(), "RFID0001"))
		require.NotNil(t, answer.IdTokenInfo)
		assert.Equal(t, utf8Message("0.30 EUR/kWh", nil), answer.IdTokenInfo.PersonalMessage)
		// a token that the transaction has already gets no text again
		answer = f.answer(t, withToken(analysisEvent(types.TransactionEventEnumTypeUpdated, "tx-1", 2, 31, 105_600, 1, 1), "RFID0001"))
		assert.Nil(t, answer.IdTokenInfo.PersonalMessage)
	})

	t.Run("the cost only where it is enabled", func(t *testing.T) {
		queue := &recordingQueue{}
		f := withCostUpdates(newCostFixture(t), queue)
		withTariffDisplay(f)
		f.showing(t, true, false)

		answer := f.answer(t, started())
		assert.NotNil(t, answer.IdTokenInfo.PersonalMessage, "the tariff is enabled")
		f.setTime(analysisSessionStart.Add(30 * time.Minute))
		answer = f.answer(t, updated())
		assert.Nil(t, answer.UpdatedPersonalMessage)
		assert.Zero(t, queue.calls, "no CostUpdated for a station that shows no cost")
		answer = f.answer(t, ended())
		assert.NotNil(t, answer.TotalCost, "the total cost is answered as ever")
		assert.Nil(t, answer.UpdatedPersonalMessage)
	})

	t.Run("the tariff only where it is enabled", func(t *testing.T) {
		queue := &recordingQueue{}
		f := withCostUpdates(newCostFixture(t), queue)
		withTariffDisplay(f)
		f.showing(t, false, true)

		answer := f.answer(t, withToken(analysisEvent(types.TransactionEventEnumTypeStarted, "tx-1", 0, 0, 100_000, 1, 1), "RFID0001"))
		assert.Equal(t, types.AuthorizationStatusEnumTypeAccepted, answer.IdTokenInfo.Status)
		assert.Nil(t, answer.IdTokenInfo.PersonalMessage)
		f.setTime(analysisSessionStart.Add(30 * time.Minute))
		answer = f.answer(t, updated())
		assert.NotNil(t, answer.UpdatedPersonalMessage)
		assert.Len(t, queue.costs(t), 1)
	})

	t.Run("none where a complete full report has no TariffCostCtrlr", func(t *testing.T) {
		queue := &recordingQueue{}
		f := withCostUpdates(newCostFixture(t), queue)
		withTariffDisplay(f)
		f.fullInventory(t, store.DeviceModelReportComplete, true)

		answer := f.answer(t, withToken(analysisEvent(types.TransactionEventEnumTypeStarted, "tx-1", 0, 0, 100_000, 1, 1), "RFID0001"))
		assert.Equal(t, types.AuthorizationStatusEnumTypeAccepted, answer.IdTokenInfo.Status)
		assert.Nil(t, answer.IdTokenInfo.PersonalMessage)
		f.setTime(analysisSessionStart.Add(30 * time.Minute))
		answer = f.answer(t, updated())
		assert.Nil(t, answer.UpdatedPersonalMessage)
		assert.Zero(t, queue.calls, "no CostUpdated")
		answer = f.answer(t, ended())
		assert.Equal(t, makePtr(3.3), answer.TotalCost, "the total cost is answered as ever")
		assert.Nil(t, answer.UpdatedPersonalMessage)
	})

	t.Run("an unfinished full report: the texts and the CostUpdated as before", func(t *testing.T) {
		queue := &recordingQueue{}
		f := withCostUpdates(newCostFixture(t), queue)
		withTariffDisplay(f)
		f.fullInventory(t, store.DeviceModelReportReceiving, true)

		answer := f.answer(t, withToken(analysisEvent(types.TransactionEventEnumTypeStarted, "tx-1", 0, 0, 100_000, 1, 1), "RFID0001"))
		assert.Equal(t, utf8Message("0.30 EUR/kWh", nil), answer.IdTokenInfo.PersonalMessage)
		f.setTime(analysisSessionStart.Add(30 * time.Minute))
		answer = f.answer(t, updated())
		assert.Equal(t, utf8Message("1.65 EUR · 5.50 kWh", nil), answer.UpdatedPersonalMessage)
		assert.Len(t, queue.costs(t), 1)
	})

	t.Run("a store without a device model: the texts and the CostUpdated as before", func(t *testing.T) {
		queue := &recordingQueue{}
		f := withCostUpdates(newCostFixture(t), queue)
		display := withTariffDisplay(f)
		f.fullInventory(t, store.DeviceModelReportComplete, true)
		display.Store = noDeviceModelEngine{f.engine}
		f.handler.CostUpdates.DeviceModel = noDeviceModelEngine{f.engine}

		answer := f.answer(t, withToken(analysisEvent(types.TransactionEventEnumTypeStarted, "tx-1", 0, 0, 100_000, 1, 1), "RFID0001"))
		assert.Equal(t, utf8Message("0.30 EUR/kWh", nil), answer.IdTokenInfo.PersonalMessage)
		f.setTime(analysisSessionStart.Add(30 * time.Minute))
		answer = f.answer(t, updated())
		assert.NotNil(t, answer.UpdatedPersonalMessage)
		assert.Len(t, queue.costs(t), 1)
		answer = f.answer(t, ended())
		assert.Equal(t, utf8Message("Total 3.30 EUR · 11.00 kWh", nil), answer.UpdatedPersonalMessage)
	})

	t.Run("a station whose device model is not known gets the CostUpdated", func(t *testing.T) {
		queue := &recordingQueue{}
		f := withCostUpdates(newCostFixture(t), queue)
		withTariffDisplay(f)
		f.answer(t, withToken(analysisEvent(types.TransactionEventEnumTypeStarted, "tx-1", 0, 0, 100_000, 1, 1), "RFID0001"))
		f.setTime(analysisSessionStart.Add(30 * time.Minute))
		f.answer(t, updated())
		assert.Len(t, queue.costs(t), 1)
	})

	t.Run("a tariff that cannot be read: the answer goes without the text", func(t *testing.T) {
		plain := newCostFixture(t)
		f := newCostFixture(t)
		display := withTariffDisplay(f)
		display.Store = failingTariffEngine{f.engine}

		want := plain.answer(t, started())
		answer := f.answer(t, started())
		assert.Equal(t, want, answer)
		assert.Nil(t, answer.IdTokenInfo.PersonalMessage)
		assertTariff(t, f.employee, 1, tariffs.SourceTokenGroup, f.stored(t, "tx-1"), "the transaction has its tariff")
	})

	t.Run("a station of a suspended tenant gets the same", func(t *testing.T) {
		queue := &recordingQueue{}
		f := withCostUpdates(newCostFixture(t), queue)
		withTariffDisplay(f)
		f.suspended(t)

		answer := f.answer(t, withToken(analysisEvent(types.TransactionEventEnumTypeStarted, "tx-1", 0, 0, 100_000, 1, 1), "RFID0001"))
		assert.Equal(t, utf8Message("0.30 EUR/kWh", nil), answer.IdTokenInfo.PersonalMessage)
		f.setTime(analysisSessionStart.Add(30 * time.Minute))
		answer = f.answer(t, updated())
		assert.Equal(t, utf8Message("1.65 EUR · 5.50 kWh", nil), answer.UpdatedPersonalMessage)
		answer = f.answer(t, ended())
		assert.Equal(t, utf8Message("Total 3.30 EUR · 11.00 kWh", nil), answer.UpdatedPersonalMessage)
	})
}

// recordingSync records the charge stations that are configured.
type recordingSync struct {
	mu       sync.Mutex
	stations []string
}

func (r *recordingSync) SyncStationInBackground(_ context.Context, stationKey string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.stations = append(r.stations, stationKey)
}

func (r *recordingSync) synced() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.stations...)
}

func TestBootConfiguresTheTariffCostCtrlr(t *testing.T) {
	f := newDeviceModelFixture(t)
	syncs := &recordingSync{}
	handler := handlers.BootNotificationHandler{Clock: f.clock, RuntimeDetailsStore: f.engine, HeartbeatInterval: 10, TariffSync: syncs}
	_, err := handler.HandleCall(context.Background(), dmStation, &types.BootNotificationRequestJson{
		ChargingStation: types.ChargingStationType{Model: "testy", VendorName: "vendor"},
		Reason:          types.BootReasonEnumTypePowerUp,
	})
	require.NoError(t, err)
	assert.Equal(t, []string{dmStation}, syncs.synced())
}

func TestABaseReportConfiguresTheTariffCostCtrlr(t *testing.T) {
	f := newDeviceModelFixture(t)
	syncs := &recordingSync{}
	f.report.TariffSync = syncs
	f.putRequest(t, 7, store.DeviceModelReportBase, makePtr(store.DeviceModelFullInventory))
	f.putRequest(t, 9, store.DeviceModelReportCustom, nil)

	f.notify(t, 7, 0, true, reportData(tariffdisplay.Component, tariffdisplay.VariableCurrency, "EUR"))
	assert.Empty(t, syncs.synced(), "not before the last part")
	f.notify(t, 9, 0, false, reportData("OCPPCommCtrlr", "HeartbeatInterval", "300"))
	assert.Empty(t, syncs.synced(), "not after a custom report")
	f.notify(t, 7, 1, false, reportData("OCPPCommCtrlr", "HeartbeatInterval", "300"))
	assert.Equal(t, []string{dmStation}, syncs.synced())
}
