// SPDX-License-Identifier: Apache-2.0

package stations_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/thoughtworks/maeve-csms/manager/commands"
	"github.com/thoughtworks/maeve-csms/manager/entitlements"
	"github.com/thoughtworks/maeve-csms/manager/events"
	basehandlers "github.com/thoughtworks/maeve-csms/manager/handlers"
	handlers201 "github.com/thoughtworks/maeve-csms/manager/handlers/ocpp201"
	"github.com/thoughtworks/maeve-csms/manager/internalapi"
	"github.com/thoughtworks/maeve-csms/manager/msglog"
	types "github.com/thoughtworks/maeve-csms/manager/ocpp/ocpp201"
	"github.com/thoughtworks/maeve-csms/manager/onboarding"
	"github.com/thoughtworks/maeve-csms/manager/schemas"
	"github.com/thoughtworks/maeve-csms/manager/server"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/store/inmemory"
	"github.com/thoughtworks/maeve-csms/manager/tariffdisplay"
	"github.com/thoughtworks/maeve-csms/manager/tariffs"
	"github.com/thoughtworks/maeve-csms/manager/tenancy"
	"github.com/thoughtworks/maeve-csms/manager/transport"
	clockTest "k8s.io/utils/clock/testing"
)

const (
	flowOrg  = "0193b2c4-0000-7000-8000-0000000000a1"
	flowCard = "MYRFIDCARD"
)

// flow201 is the OCPP 2.0.1 router of a manager with a command queue whose completions
// the approvals follow, the automatic base report and the tariff configuration, on an
// in-memory store with tenant A (org key aaaa), a token of A and a location of A.
type flow201 struct {
	engine   *inmemory.Store
	resolver *tenancy.Resolver
	calls    *sentCalls
	router   transport.MessageHandler
	internal http.Handler
	api      http.Handler
	location *store.AssetLocation
}

func newFlow201(t *testing.T) *flow201 {
	t.Helper()
	ctx := context.Background()
	clk := clockTest.NewFakeClock(time.Date(2026, 12, 21, 9, 0, 0, 0, time.UTC))
	engine := inmemory.NewStore(clk)
	require.NoError(t, engine.PutTenant(ctx, &store.Tenant{
		OrgId: flowOrg, Path: store.OrgPathLabel(flowOrg), Slug: "tenant-a", OrgKey: "aaaa", Hostnames: []string{"a.example"},
		Parties: []store.TenantParty{{Id: "cpo-a", Role: "CPO", CountryCode: "ES", PartyId: "CPO"}},
	}))
	require.NoError(t, engine.SetToken(ctx, &store.Token{
		OrgId: flowOrg, CountryCode: "ES", PartyId: "CPO", Type: "RFID", Uid: flowCard, ContractId: "ESCPO012345678V",
		Issuer: "CPO", Valid: true, CacheMode: store.CacheModeAlways,
	}))
	loc := &store.AssetLocation{OrgId: flowOrg, PartyRef: "cpo-a", OcpiId: "LOC1", Name: ptr("Plaza"), Address: "Calle Mayor 1",
		City: "Madrid", Country: "ESP", Latitude: "40.416775", Longitude: "-3.703790", TimeZone: "Europe/Madrid", Publish: true}
	require.NoError(t, engine.CreateAssetLocation(ctx, loc))

	resolver := &tenancy.Resolver{Mode: tenancy.ModeMulti, Tenants: engine, Stations: engine}
	scoper := &tenancy.Scoper{Mode: tenancy.ModeMulti, Tenants: engine, Resolver: resolver}
	domainEvents := &events.OutboxEmitter{Store: engine, Orgs: resolver, Clock: clk, Product: events.Product}
	calls := &sentCalls{}
	queueConfig := commands.Config{ResponseTimeout: 30 * time.Second, SweepInterval: 5 * time.Second, DefaultTTL: time.Hour,
		MaxTTL: 168 * time.Hour, Retention: 90 * 24 * time.Hour}
	dispatcher := &commands.Dispatcher{Store: engine, Tx: engine, Events: domainEvents,
		Senders:      map[transport.OcppVersion]basehandlers.RawCallMaker{transport.OcppVersion201: handlers201.NewCallMaker(calls)},
		Connectivity: alwaysConnected{}, SchemaFS: schemas.OcppSchemas, Clock: clk, Config: queueConfig}
	queue := &commands.Service{Store: engine, Tx: engine, Events: domainEvents, RuntimeDetails: engine, Registry: engine,
		Dispatcher: dispatcher, SchemaFS: schemas.OcppSchemas, Clock: clk, Config: queueConfig}
	dispatcher.AfterCompletion = []commands.CompletionHook{
		&onboarding.Approvals{Store: engine, Tx: engine, Events: domainEvents, Commands: queue},
	}
	selector := &tariffs.Selector{Assets: engine, Registry: engine, Tariffs: engine, Groups: engine, Tokens: engine}
	tariffDisplay := &tariffdisplay.Service{Store: engine, Selector: selector, Orgs: resolver, Commands: queue, Clock: clk}
	baseReports := &handlers201.BaseReports{Store: engine, Commands: queue, Orgs: resolver, Clock: clk}
	return &flow201{
		engine:   engine,
		resolver: resolver,
		calls:    calls,
		router: handlers201.NewRouter(calls, clk, engine, resolver, &tenancy.ConfigProvider{Resolver: resolver}, nil, nil, nil,
			5*time.Minute, schemas.OcppSchemas, dispatcher, selector, nil, nil, nil, domainEvents, nil, nil, baseReports,
			tariffDisplay, nil, nil, nil, nil),
		internal: internalapi.NewHandler(resolver, engine),
		api: server.NewApiHandler(server.ApiDeps{Engine: engine, Verifier: operatorOf(flowOrg), Scoper: scoper,
			Events: domainEvents, Commands: queue, TariffSync: tariffDisplay,
			Entitlements: &entitlements.Enforcer{Tenants: engine, Counter: engine, Mode: tenancy.ModeMulti}}),
		location: loc,
	}
}

// call has the router handle a call of the station and returns the answer.
func (f *flow201) call(t *testing.T, stationKey, action, messageId, payload string) map[string]any {
	t.Helper()
	before := len(f.calls.all())
	f.router.Handle(context.Background(), stationKey, &transport.Message{MessageType: transport.MessageTypeCall, Action: action,
		MessageId: messageId, RequestPayload: json.RawMessage(payload)})
	for _, msg := range f.calls.all()[before:] {
		if msg.MessageId == messageId {
			require.Equal(t, transport.MessageTypeCallResult, msg.MessageType, "%s: %s", action, msg.ErrorDescription)
			var answer map[string]any
			require.NoError(t, json.Unmarshal(msg.ResponsePayload, &answer))
			return answer
		}
	}
	require.Failf(t, "no answer", "%s %s", action, messageId)
	return nil
}

// answer has the router handle the answer of the station to a call of the CSMS (the
// gateway hands it on with the call that it answers).
func (f *flow201) answer(stationKey string, sent *transport.Message, response string) {
	f.router.Handle(context.Background(), stationKey, &transport.Message{MessageType: transport.MessageTypeCallResult,
		Action: sent.Action, MessageId: sent.MessageId, RequestPayload: sent.RequestPayload, ResponsePayload: json.RawMessage(response)})
}

// sentCall waits for the call of the action that the CSMS sends after the first n calls.
func (f *flow201) sentCall(t *testing.T, n int, action string) *transport.Message {
	t.Helper()
	var found *transport.Message
	require.Eventually(t, func() bool {
		for _, msg := range f.calls.sent()[n:] {
			if msg.Action == action {
				found = msg
				return true
			}
		}
		return false
	}, 5*time.Second, 10*time.Millisecond, "no %s sent", action)
	return found
}

func (f *flow201) stationAuth(t *testing.T, query string) internalapi.StationAuthResponse {
	t.Helper()
	rr := httptest.NewRecorder()
	f.internal.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/station-auth"+query, nil))
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	var auth internalapi.StationAuthResponse
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &auth))
	return auth
}

func (s *sentCalls) all() []*transport.Message {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]*transport.Message(nil), s.calls...)
}

const (
	boot201      = `{"reason":"PowerUp","chargingStation":{"vendorName":"Acme","model":"Volt 22"}}`
	authorize201 = `{"idToken":{"idToken":"` + flowCard + `","type":"ISO14443"}}`
	started201   = `{"eventType":"Started","timestamp":"2026-12-21T09:30:00Z","triggerReason":"Authorized","seqNo":0,` +
		`"transactionInfo":{"transactionId":"tx-1"},"evse":{"id":1,"connectorId":1},` +
		`"idToken":{"idToken":"` + flowCard + `","type":"ISO14443"}}`
)

// A 2.0.1 station that no operator registered connects to the host of a tenant, is
// admitted as pending, boots Pending and cannot charge. An operator approves it through
// the API: its new password is sent to it with SetVariables through the command queue,
// the station takes it (the password is stored nowhere: not in the device model, the
// settings, the command or the message log), is asked to boot, boots Accepted, is asked
// for its device model, has its TariffCostCtrlr configured and charges.
func TestAPendingOcpp201StationIsApprovedConfiguredAndCharges(t *testing.T) {
	ctx := context.Background()
	const stationKey = "aaaa.CP201"
	f := newFlow201(t)
	query := "?" + url.Values{"host": {"a.example"}, "stationId": {"CP201"}}.Encode()

	// admitted for its onboarding, it boots Pending and cannot charge
	require.NotNil(t, f.stationAuth(t, query).Onboarding)
	rr := httptest.NewRecorder()
	f.internal.ServeHTTP(rr, httptest.NewRequest(http.MethodPut, "/station-onboarding"+query,
		strings.NewReader(`{"transport":"ws","credential":"open"}`)))
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	booted := f.call(t, stationKey, "BootNotification", "b1", boot201)
	assert.Equal(t, "Pending", booted["status"])
	assert.Equal(t, map[string]any{"reasonCode": "PendingApproval"}, booted["statusInfo"])
	assert.Equal(t, float64(60), booted["interval"])
	assert.Equal(t, map[string]any{"status": "Invalid"}, f.call(t, stationKey, "Authorize", "a1", authorize201)["idTokenInfo"])
	assert.Equal(t, map[string]any{"status": "Invalid"}, f.call(t, stationKey, "TransactionEvent", "t1", started201)["idTokenInfo"])
	refused, err := f.engine.FindTransaction(ctx, stationKey, "tx-1")
	require.NoError(t, err)
	assert.Nil(t, refused, "no transaction while it is pending")
	pending, _, err := f.engine.ListChargeStations(ctx, store.ChargeStationFilter{
		OrgIds: []string{flowOrg}, States: []store.StationState{store.StationStatePending},
	})
	require.NoError(t, err)
	require.Len(t, pending, 1)
	assert.Equal(t, stationKey, pending[0].StationKey)
	assert.Empty(t, f.calls.sent(), "not asked for its device model while it is pending")

	// an operator approves it
	req := httptest.NewRequest(http.MethodPost, "/api/v0/cs/"+stationKey+"/approve", strings.NewReader(`{"location_id":"`+f.location.Id+
		`","evses":[{"ocpp_evse_id":1,"connectors":[{"ocpp_connector_id":1,"standard":"IEC_62196_T2","format":"SOCKET",`+
		`"power_type":"AC_3_PHASE","max_voltage":400,"max_amperage":32}]}]}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer token")
	rr = httptest.NewRecorder()
	f.api.ServeHTTP(rr, req)
	require.Equal(t, http.StatusAccepted, rr.Code, rr.Body.String())

	// it gets its new password, and may connect with it while it takes it
	credential := f.sentCall(t, 0, "SetVariables")
	var set types.SetVariablesRequestJson
	require.NoError(t, json.Unmarshal(credential.RequestPayload, &set))
	require.Len(t, set.SetVariableData, 1)
	require.Equal(t, "SecurityCtrlr", set.SetVariableData[0].Component.Name)
	require.Equal(t, "BasicAuthPassword", set.SetVariableData[0].Variable.Name)
	password := set.SetVariableData[0].AttributeValue
	require.NotEmpty(t, password)
	auth := f.stationAuth(t, query)
	assert.NotNil(t, auth.Onboarding, "still pending")
	assert.Equal(t, onboarding.PasswordHash(password), auth.PendingBase64SHA256Password)
	assert.Equal(t, "Pending", f.call(t, stationKey, "BootNotification", "b2", boot201)["status"])

	// it takes the password
	f.answer(stationKey, credential, `{"setVariableResult":[{"attributeStatus":"Accepted",`+
		`"component":{"name":"SecurityCtrlr"},"variable":{"name":"BasicAuthPassword"}}]}`)

	// it reconnects with its password: the gateway finds an active station whose
	// password hash is the hash of the password it sends
	auth = f.stationAuth(t, query)
	assert.Nil(t, auth.Onboarding)
	require.NotNil(t, auth.SecurityProfile)
	assert.Equal(t, int(store.UnsecuredTransportWithBasicAuth), *auth.SecurityProfile)
	assert.Equal(t, onboarding.PasswordHash(password), auth.Base64SHA256Password)
	assert.Empty(t, auth.PendingBase64SHA256Password)

	// the password is stored nowhere: not in the device model, the settings, the command
	// or the message log
	rows, _, err := f.engine.ListDeviceModelVariables(ctx, stationKey, store.DeviceModelFilter{})
	require.NoError(t, err)
	require.Len(t, rows, 1, "the result of the SetVariables")
	assert.Equal(t, "BasicAuthPassword", rows[0].VariableName)
	assert.Equal(t, ptr("Accepted"), rows[0].ValueStatus)
	assert.Nil(t, rows[0].Value)
	settings, err := f.engine.LookupChargeStationSettings(ctx, stationKey)
	require.NoError(t, err)
	if settings != nil {
		for name, setting := range settings.Settings {
			assert.NotContains(t, setting.Value, password, name)
		}
	}
	cmd, err := f.engine.GetCommand(ctx, credential.MessageId)
	require.NoError(t, err)
	assert.Equal(t, store.CommandStatusAccepted, cmd.Status)
	assert.NotContains(t, string(cmd.Payload), password)
	assert.Contains(t, string(cmd.Payload), `"***"`)
	logged := msglog.Redact(transport.OcppVersion201, credential.Action, transport.MessageTypeCall, credential.RequestPayload)
	assert.NotContains(t, string(logged), password)
	assert.Contains(t, string(logged), `"***"`)

	// it is asked to boot, boots Accepted and is asked for its device model
	trigger := f.sentCall(t, 1, "TriggerMessage")
	assert.JSONEq(t, `{"requestedMessage":"BootNotification"}`, string(trigger.RequestPayload))
	f.answer(stationKey, trigger, `{"status":"Accepted"}`)
	booted = f.call(t, stationKey, "BootNotification", "b3", boot201)
	assert.Equal(t, "Accepted", booted["status"])
	assert.Equal(t, float64(300), booted["interval"])
	assert.Nil(t, booted["statusInfo"])
	report := f.sentCall(t, 2, "GetBaseReport")
	var asked types.GetBaseReportRequestJson
	require.NoError(t, json.Unmarshal(report.RequestPayload, &asked))
	assert.Equal(t, types.ReportBaseEnumTypeFullInventory, asked.ReportBase)

	// it reports a TariffCostCtrlr whose tariffs are not enabled, and has them enabled
	f.answer(stationKey, report, `{"status":"Accepted"}`)
	f.call(t, stationKey, "NotifyReport", "r1", `{"requestId":`+jsonNumber(asked.RequestId)+`,"generatedAt":"2026-12-21T09:20:00Z",`+
		`"seqNo":0,"tbc":false,"reportData":[`+
		`{"component":{"name":"TariffCostCtrlr"},"variable":{"name":"Available","instance":"Tariff"},`+
		`"variableAttribute":[{"value":"true","mutability":"ReadOnly"}],"variableCharacteristics":{"dataType":"boolean","supportsMonitoring":false}},`+
		`{"component":{"name":"TariffCostCtrlr"},"variable":{"name":"Enabled","instance":"Tariff"},`+
		`"variableAttribute":[{"value":"false","mutability":"ReadWrite"}],"variableCharacteristics":{"dataType":"boolean","supportsMonitoring":false}}]}`)
	configured := f.sentCall(t, 3, "SetVariables")
	assert.JSONEq(t, `{"setVariableData":[{"attributeType":"Actual","attributeValue":"true",`+
		`"component":{"name":"TariffCostCtrlr"},"variable":{"name":"Enabled","instance":"Tariff"}}]}`, string(configured.RequestPayload))

	// it charges
	assert.Equal(t, "Accepted", f.call(t, stationKey, "Authorize", "a2", authorize201)["idTokenInfo"].(map[string]any)["status"])
	assert.Equal(t, "Accepted", f.call(t, stationKey, "TransactionEvent", "t2", started201)["idTokenInfo"].(map[string]any)["status"])
	transaction, err := f.engine.FindTransaction(ctx, stationKey, "tx-1")
	require.NoError(t, err)
	require.NotNil(t, transaction)
	assert.Equal(t, flowOrg, transaction.OrgId)
}

// The state of the station decides, never that of its tenant: an active 2.0.1 station of
// a suspended tenant boots Accepted and charges, and a pending one boots Pending as any
// pending station does.
func TestAnOcpp201StationOfASuspendedTenantIsAnsweredByItsOwnState(t *testing.T) {
	ctx := context.Background()
	const (
		activeKey  = "aaaa.CP001"
		pendingKey = "aaaa.CP002"
	)
	f := newFlow201(t)
	found, err := f.engine.SetTenantStatus(ctx, flowOrg, store.TenantStatusSuspended)
	require.NoError(t, err)
	require.True(t, found)
	require.NoError(t, f.engine.SetChargeStationAuth(ctx, activeKey, &store.ChargeStationAuth{OrgId: flowOrg}))
	_, err = f.engine.RecordOnboardingConnection(ctx, pendingKey, flowOrg, store.OnboardingTransportWs,
		store.OnboardingCredentialOpen, 50, time.Now())
	require.NoError(t, err)

	assert.Equal(t, "Accepted", f.call(t, activeKey, "BootNotification", "b1", boot201)["status"])
	assert.Equal(t, "Accepted", f.call(t, activeKey, "Authorize", "a1", authorize201)["idTokenInfo"].(map[string]any)["status"])
	assert.Equal(t, "Accepted", f.call(t, activeKey, "TransactionEvent", "t1", started201)["idTokenInfo"].(map[string]any)["status"])
	transaction, err := f.engine.FindTransaction(ctx, activeKey, "tx-1")
	require.NoError(t, err)
	assert.NotNil(t, transaction)

	assert.Equal(t, "Pending", f.call(t, pendingKey, "BootNotification", "b2", boot201)["status"])
	assert.Equal(t, "Invalid", f.call(t, pendingKey, "Authorize", "a2", authorize201)["idTokenInfo"].(map[string]any)["status"])
}

func jsonNumber(n int) string {
	b, _ := json.Marshal(n)
	return string(b)
}
