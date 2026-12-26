// SPDX-License-Identifier: Apache-2.0

package ocpp201_test

import (
	"context"
	"encoding/json"
	"encoding/pem"
	"io/fs"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/thoughtworks/maeve-csms/manager/handlers"
	"github.com/thoughtworks/maeve-csms/manager/handlers/ocpp201"
	"github.com/thoughtworks/maeve-csms/manager/ocpp"
	types "github.com/thoughtworks/maeve-csms/manager/ocpp/ocpp201"
	"github.com/thoughtworks/maeve-csms/manager/schemas"
	"github.com/thoughtworks/maeve-csms/manager/services"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/store/inmemory"
	"github.com/thoughtworks/maeve-csms/manager/tenancy"
	"github.com/thoughtworks/maeve-csms/manager/testutil"
	"github.com/thoughtworks/maeve-csms/manager/transport"
	"go.opentelemetry.io/otel/codes"
	clockTest "k8s.io/utils/clock/testing"
)

type fakeEmitter struct {
	Called          bool
	OcppVersion     transport.OcppVersion
	ChargeStationId string
	Message         *transport.Message
}

func (f *fakeEmitter) Emit(ctx context.Context, ocppVersion transport.OcppVersion, chargeStationId string, message *transport.Message) error {
	f.Called = true
	f.OcppVersion = ocppVersion
	f.ChargeStationId = chargeStationId
	f.Message = message
	return nil
}

type fakeCertValidationService struct{}

func (f fakeCertValidationService) ValidatePEMCertificateChain(ctx context.Context, pemChain []byte, eMAID string) (*string, error) {
	return nil, nil
}

func (f fakeCertValidationService) ValidateHashedCertificateChain(ctx context.Context, ocspRequestData []types.OCSPRequestDataType) (*string, error) {
	return nil, nil
}

type fakeChargeStationCertProvider struct{}

func (f fakeChargeStationCertProvider) ProvideCertificate(ctx context.Context, typ services.CertificateType, pemEncodedCSR string, csId string) (pemEncodedCertificateChain string, err error) {
	return "", nil
}

type fakeContractCertProvider struct{}

func (f fakeContractCertProvider) ProvideCertificate(ctx context.Context, exiRequest string) (services.EvCertificate15118Response, error) {
	return services.EvCertificate15118Response{
		Status:                     types.Iso15118EVCertificateStatusEnumTypeAccepted,
		CertificateInstallationRes: "",
	}, nil
}

func TestRoutingCalls(t *testing.T) {
	now, err := time.Parse(time.RFC3339, "2023-06-15T15:05:00+01:00")
	require.NoError(t, err)
	clock := clockTest.NewFakePassiveClock(now)

	engine := inmemory.NewStore(clock)

	router := ocpp201.NewRouter(&fakeEmitter{},
		clock,
		engine,
		&tenancy.Resolver{Stations: engine},
		nil,
		&fakeCertValidationService{},
		&fakeChargeStationCertProvider{},
		&fakeContractCertProvider{},
		5*time.Minute,
		schemas.OcppSchemas,
		nil,
		nil,
		nil,
		nil,
		nil,
		nil,
		nil,
		nil,
		nil, nil,
		nil,
		nil,
		nil, nil,
	)

	inputMessages := map[string]ocpp.Request{
		"Authorize": &types.AuthorizeRequestJson{
			IdToken: types.IdTokenType{
				Type:    types.IdTokenEnumTypeISO14443,
				IdToken: "DEADBEEF",
			},
		},
		"BootNotification": &types.BootNotificationRequestJson{
			ChargingStation: types.ChargingStationType{
				Model:        "Powergen",
				SerialNumber: makePtr("012345ABCDEF"),
				VendorName:   "Vendor",
			},
			Reason: types.BootReasonEnumTypePowerUp,
		},
		"DataTransfer": &types.DataTransferRequestJson{
			VendorId: "com.example",
			Data:     []byte(`{"ping":"pong"}`),
		},
		"FirmwareStatusNotification": &types.FirmwareStatusNotificationRequestJson{
			Status: types.FirmwareStatusEnumTypeDownloading,
		},
		"Get15118EVCertificate": &types.Get15118EVCertificateRequestJson{
			Action:                types.CertificateActionEnumTypeInstall,
			ExiRequest:            "",
			Iso15118SchemaVersion: "15118-2",
		},
		"GetCertificateStatus": &types.GetCertificateStatusRequestJson{
			OcspRequestData: types.OCSPRequestDataType{
				HashAlgorithm:  "SHA256",
				IssuerKeyHash:  "123456ABCDEF",
				IssuerNameHash: "ABCDEF123456",
				ResponderURL:   "https://example.org",
				SerialNumber:   "123456789",
			},
		},
		"Heartbeat": &types.HeartbeatRequestJson{},
		"LogStatusNotification": &types.LogStatusNotificationRequestJson{
			Status: types.UploadLogStatusEnumTypeUploadFailure,
		},
		"MeterValues": &types.MeterValuesRequestJson{
			EvseId: 1,
			MeterValue: []types.MeterValueType{
				{
					SampledValue: []types.SampledValueType{
						{
							Location:  makePtr(types.LocationEnumTypeOutlet),
							Measurand: makePtr(types.MeasurandEnumTypeCurrentExport),
							Value:     12,
						},
					},
					Timestamp: "2023-06-15T15:05:00+01:00",
				},
			},
		},
		"NotifyReport": &types.NotifyReportRequestJson{
			GeneratedAt: "2024-03-18T17:50:00.000Z",
			RequestId:   33,
			SeqNo:       1,
			Tbc:         false,
		},
		"NotifyMonitoringReport": &types.NotifyMonitoringReportRequestJson{
			GeneratedAt: "2026-02-16T17:50:00.000Z",
			RequestId:   34,
			SeqNo:       0,
			Monitor: []types.MonitoringDataType{
				{
					Component: types.ComponentType{Name: "EVSE"},
					Variable:  types.VariableType{Name: "Voltage"},
					VariableMonitoring: []types.VariableMonitoringType{
						{Id: 1001, Transaction: false, Value: 400, Type: types.MonitorEnumTypeUpperThreshold, Severity: 5},
					},
				},
			},
		},
		"NotifyEvent": &types.NotifyEventRequestJson{
			GeneratedAt: "2026-02-16T18:06:00.000Z",
			SeqNo:       0,
			EventData: []types.EventDataType{
				{
					EventId:               1,
					Timestamp:             "2026-02-16T18:05:59.000Z",
					Trigger:               types.EventTriggerEnumTypeAlerting,
					ActualValue:           "OverCurrent",
					EventNotificationType: types.EventNotificationEnumTypeCustomMonitor,
					Component:             types.ComponentType{Name: "Connector"},
					Variable:              types.VariableType{Name: "Current"},
				},
			},
		},
		"NotifyDisplayMessages": &types.NotifyDisplayMessagesRequestJson{
			RequestId: 36,
			MessageInfo: []types.MessageInfoType{
				{Id: 1, Priority: types.MessagePriorityEnumTypeNormalCycle,
					Message: types.MessageContentType{Format: types.MessageFormatEnumTypeUTF8, Content: "Welcome"}},
			},
		},
		"NotifyCustomerInformation": &types.NotifyCustomerInformationRequestJson{
			RequestId:   35,
			SeqNo:       0,
			GeneratedAt: "2026-02-16T18:08:00.000Z",
			Data:        "Customer info fragment",
		},
		"PublishFirmwareStatusNotification": &types.PublishFirmwareStatusNotificationRequestJson{
			Status:    types.PublishFirmwareStatusEnumTypeDownloading,
			RequestId: makePtr(7),
		},
		"SecurityEventNotification": &types.SecurityEventNotificationRequestJson{
			Timestamp: "2023-06-15T15:05:00+01:00",
			Type:      "SettingSystemTime",
		},
		"ReservationStatusUpdate": &types.ReservationStatusUpdateRequestJson{
			ReservationId:           99,
			ReservationUpdateStatus: types.ReservationUpdateStatusEnumTypeExpired,
		},
		"SignCertificate": &types.SignCertificateRequestJson{
			CertificateType: makePtr(types.CertificateSigningUseEnumTypeChargingStationCertificate),
			Csr:             "",
		},
		"StatusNotification": &types.StatusNotificationRequestJson{
			ConnectorId:     1,
			ConnectorStatus: types.ConnectorStatusEnumTypeAvailable,
			EvseId:          1,
			Timestamp:       "2023-06-15T15:05:00+01:00",
		},
		"TransactionEvent": &types.TransactionEventRequestJson{
			EventType: types.TransactionEventEnumTypeStarted,
			Evse: &types.EVSEType{
				Id:          1,
				ConnectorId: makePtr(1),
			},
			IdToken: &types.IdTokenType{
				IdToken: "DEADBEEF",
				Type:    types.IdTokenEnumTypeISO14443,
			},
			MeterValue: []types.MeterValueType{
				{
					Timestamp: "2023-06-15T15:05:00+01:00",
					SampledValue: []types.SampledValueType{
						{
							Location:  makePtr(types.LocationEnumTypeOutlet),
							Measurand: makePtr(types.MeasurandEnumTypeCurrentExport),
							Value:     24,
						},
					},
				},
			},
			NumberOfPhasesUsed: makePtr(3),
			Offline:            false,
			SeqNo:              1,
			Timestamp:          "2023-06-15T15:05:00+01:00",
			TransactionInfo:    types.TransactionType{},
			TriggerReason:      types.TriggerReasonEnumTypeAuthorized,
		},
	}

	for action, req := range inputMessages {
		t.Run(action, func(t *testing.T) {
			reqBytes, err := json.Marshal(req)
			require.NoError(t, err)

			messageId, err := uuid.NewUUID()
			require.NoError(t, err)

			msg := transport.Message{
				MessageType:    transport.MessageTypeCall,
				Action:         action,
				MessageId:      messageId.String(),
				RequestPayload: reqBytes,
			}

			tracer, exporter := testutil.GetTracer()

			func() {
				ctx, span := tracer.Start(context.TODO(), "test")
				defer span.End()
				router.Handle(ctx, "cs001", &msg)
			}()

			require.Greater(t, len(exporter.GetSpans()), 0)
			assert.Equal(t, codes.Ok, exporter.GetSpans()[0].Status.Code)
		})
	}
}

// What a 2.0.1 station reports is persisted like what a 1.6 station reports: its boot,
// heartbeat, the status of each connector of each EVSE and its meter values, with the
// transaction of their EVSE, its monitors and its events. The status of the tenant of the station changes nothing.
func TestRoutedCallsOfAStationOfASuspendedTenantArePersisted(t *testing.T) {
	const org = "0193b2c4-0000-7000-8000-0000000000a1"
	ctx := context.Background()
	now := time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)
	clock := clockTest.NewFakePassiveClock(now)
	engine := inmemory.NewStore(clock)
	require.NoError(t, engine.PutTenant(ctx, &store.Tenant{
		OrgId: org, Path: store.OrgPathLabel(org), Slug: "tenant-a", OrgKey: "aaaa", Hostnames: []string{"a.example"},
	}))
	found, err := engine.SetTenantStatus(ctx, org, store.TenantStatusSuspended)
	require.NoError(t, err)
	require.True(t, found)
	const station = "aaaa.cs001"
	require.NoError(t, engine.SetChargeStationAuth(ctx, station, &store.ChargeStationAuth{OrgId: org}))
	require.NoError(t, engine.CreateTransaction(ctx, station, "tx-2", "DEADBEEF", "ISO14443", nil, 0, false))
	require.NoError(t, engine.UpdateTransactionDetails(ctx, station, "tx-2", &store.TransactionDetails{EvseId: makePtr(2)}))

	router := ocpp201.NewRouter(&fakeEmitter{}, clock, engine,
		&tenancy.Resolver{Mode: tenancy.ModeMulti, Tenants: engine, Stations: engine}, nil,
		&fakeCertValidationService{}, &fakeChargeStationCertProvider{}, &fakeContractCertProvider{},
		5*time.Minute, schemas.OcppSchemas, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil)
	call := func(action string, req ocpp.Request) {
		t.Helper()
		payload, err := json.Marshal(req)
		require.NoError(t, err)
		emitter := &fakeEmitter{}
		router.(*handlers.Router).Emitter = emitter
		router.Handle(ctx, station, &transport.Message{
			MessageType: transport.MessageTypeCall, Action: action, MessageId: action, RequestPayload: payload,
		})
		require.True(t, emitter.Called, action)
		assert.Equal(t, transport.MessageTypeCallResult, emitter.Message.MessageType, action)
	}

	call("BootNotification", &types.BootNotificationRequestJson{
		ChargingStation: types.ChargingStationType{VendorName: "Acme", Model: "Volt 22", SerialNumber: makePtr("SN-1"), FirmwareVersion: makePtr("1.2.3")},
		Reason:          types.BootReasonEnumTypePowerUp,
	})
	stationStatus, err := engine.GetChargeStationStatus(ctx, station)
	require.NoError(t, err)
	assert.Equal(t, makePtr("Acme"), stationStatus.Vendor)
	assert.Equal(t, makePtr("1.2.3"), stationStatus.FirmwareVersion)

	clock.SetTime(now.Add(time.Minute))
	call("Heartbeat", &types.HeartbeatRequestJson{})
	stationStatus, err = engine.GetChargeStationStatus(ctx, station)
	require.NoError(t, err)
	require.NotNil(t, stationStatus.LastHeartbeat)
	assert.Equal(t, now.Add(time.Minute), *stationStatus.LastHeartbeat)

	call("StatusNotification", &types.StatusNotificationRequestJson{
		Timestamp: now.Format(time.RFC3339), EvseId: 2, ConnectorId: 1, ConnectorStatus: types.ConnectorStatusEnumTypeOccupied,
	})
	connector, err := engine.GetEvseConnectorStatus(ctx, station, 2, 1)
	require.NoError(t, err)
	assert.Equal(t, store.ConnectorStatusOccupied, connector.Status)

	call("MeterValues", &types.MeterValuesRequestJson{EvseId: 2, MeterValue: []types.MeterValueType{{
		Timestamp:    now.Format(time.RFC3339),
		SampledValue: []types.SampledValueType{{Value: 1500, Measurand: makePtr(types.MeasurandEnumTypeEnergyActiveImportRegister)}},
	}}})
	values, err := engine.GetMeterValues(ctx, station, 2, 10)
	require.NoError(t, err)
	require.Len(t, values, 1)
	assert.Equal(t, "tx-2", values[0].TransactionId)

	call("NotifyMonitoringReport", &types.NotifyMonitoringReportRequestJson{RequestId: 3, GeneratedAt: now.Format(time.RFC3339),
		Monitor: []types.MonitoringDataType{{Component: types.ComponentType{Name: "EVSE"}, Variable: types.VariableType{Name: "Power"},
			VariableMonitoring: []types.VariableMonitoringType{{Id: 4, Value: 7000, Type: types.MonitorEnumTypeUpperThreshold, Severity: 2}}}}})
	monitor, err := engine.GetVariableMonitoringByMonitorId(ctx, station, 4)
	require.NoError(t, err)
	assert.Equal(t, org, monitor.OrgId)

	call("NotifyEvent", &types.NotifyEventRequestJson{GeneratedAt: now.Format(time.RFC3339), EventData: []types.EventDataType{{
		EventId: 1, Timestamp: now.Format(time.RFC3339), Trigger: types.EventTriggerEnumTypeAlerting, ActualValue: "7400",
		EventNotificationType: types.EventNotificationEnumTypeCustomMonitor, Component: types.ComponentType{Name: "EVSE"},
		Variable: types.VariableType{Name: "Power"}, VariableMonitoringId: makePtr(4),
	}}})
	events, total, err := engine.ListChargeStationEvents(ctx, station, store.ChargeStationEventFilter{}, 0, 10)
	require.NoError(t, err)
	require.Equal(t, 1, total)
	assert.Equal(t, org, events[0].OrgId)
	assert.Equal(t, makePtr(2), events[0].Severity)

	call("NotifyDisplayMessages", &types.NotifyDisplayMessagesRequestJson{RequestId: 5, MessageInfo: []types.MessageInfoType{{
		Id: 8, Priority: types.MessagePriorityEnumTypeInFront,
		Message: types.MessageContentType{Format: types.MessageFormatEnumTypeUTF8, Content: "Out of order"},
	}}})
	message, err := engine.GetDisplayMessage(ctx, station, 8)
	require.NoError(t, err)
	require.NotNil(t, message)
	assert.Equal(t, org, message.OrgId)
	assert.Equal(t, store.DisplayMessageSourceStation, message.Source)
}

func TestRoutingCallResults(t *testing.T) {
	now, err := time.Parse(time.RFC3339, "2023-06-15T15:05:00+01:00")
	require.NoError(t, err)
	clock := clockTest.NewFakePassiveClock(now)

	engine := inmemory.NewStore(clock)

	router := ocpp201.NewRouter(&fakeEmitter{},
		clock,
		engine,
		&tenancy.Resolver{Stations: engine},
		nil,
		&fakeCertValidationService{},
		&fakeChargeStationCertProvider{},
		&fakeContractCertProvider{},
		5*time.Minute,
		schemas.OcppSchemas,
		nil,
		nil,
		nil,
		nil,
		nil,
		nil,
		nil,
		nil,
		nil, nil,
		nil,
		nil,
		nil, nil,
	)

	pemBlock := &pem.Block{
		Type:  "CERTIFICATE",
		Bytes: []byte("test"),
	}
	pemBytes := pem.EncodeToMemory(pemBlock)

	inputMessages := map[string]struct {
		request  ocpp.Request
		response ocpp.Response
	}{
		"CertificateSigned": {
			request: &types.CertificateSignedRequestJson{
				CertificateChain: string(pemBytes),
				CertificateType:  makePtr(types.CertificateSigningUseEnumTypeV2GCertificate),
			},
			response: &types.CertificateSignedResponseJson{
				Status: types.CertificateSignedStatusEnumTypeRejected,
			},
		},
		"ChangeAvailability": {
			request: &types.ChangeAvailabilityRequestJson{
				OperationalStatus: types.OperationalStatusEnumTypeOperative,
			},
			response: &types.ChangeAvailabilityResponseJson{
				Status: types.ChangeAvailabilityStatusEnumTypeAccepted,
			},
		},
		"ClearCache": {
			request: &types.ClearCacheRequestJson{},
			response: &types.ClearCacheResponseJson{
				Status: types.ClearCacheStatusEnumTypeAccepted,
			},
		},
		"ClearVariableMonitoring": {
			request: &types.ClearVariableMonitoringRequestJson{Id: []int{1001, 1002}},
			response: &types.ClearVariableMonitoringResponseJson{
				ClearMonitoringResult: []types.ClearMonitoringResultType{
					{Id: 1001, Status: types.ClearMonitoringStatusEnumTypeAccepted},
					{Id: 1002, Status: types.ClearMonitoringStatusEnumTypeNotFound},
				},
			},
		},
		"ClearDisplayMessage": {
			request: &types.ClearDisplayMessageRequestJson{Id: 123},
			response: &types.ClearDisplayMessageResponseJson{
				Status: types.ClearMessageStatusEnumTypeAccepted,
			},
		},
		"DeleteCertificate": {
			request: &types.DeleteCertificateRequestJson{
				CertificateHashData: types.CertificateHashDataType{
					HashAlgorithm:  types.HashAlgorithmEnumTypeSHA256,
					IssuerKeyHash:  "ABC123",
					IssuerNameHash: "ABCDEF",
					SerialNumber:   "1234578",
				},
			},
			response: &types.DeleteCertificateResponseJson{
				Status: types.DeleteCertificateStatusEnumTypeAccepted,
			},
		},
		"GetBaseReport": {
			request: &types.GetBaseReportRequestJson{
				RequestId:  99,
				ReportBase: types.ReportBaseEnumTypeConfigurationInventory,
			},
			response: &types.GetBaseReportResponseJson{
				Status: types.GenericDeviceModelStatusEnumTypeEmptyResultSet,
			},
		},
		"GetDisplayMessages": {
			request: &types.GetDisplayMessagesRequestJson{
				RequestId: 52,
			},
			response: &types.GetDisplayMessagesResponseJson{
				Status: types.GetDisplayMessagesStatusEnumTypeAccepted,
			},
		},
		"GetInstalledCertificateIds": {
			request: &types.GetInstalledCertificateIdsRequestJson{
				CertificateType: []types.GetCertificateIdUseEnumType{
					types.GetCertificateIdUseEnumTypeCSMSRootCertificate,
				},
			},
			response: &types.GetInstalledCertificateIdsResponseJson{
				Status: types.GetInstalledCertificateStatusEnumTypeAccepted,
				CertificateHashDataChain: []types.CertificateHashDataChainType{
					{
						CertificateHashData: types.CertificateHashDataType{
							HashAlgorithm:  types.HashAlgorithmEnumTypeSHA256,
							IssuerKeyHash:  "ABC123",
							IssuerNameHash: "ABCDEF",
							SerialNumber:   "12345678",
						},
						CertificateType: types.GetCertificateIdUseEnumTypeCSMSRootCertificate,
					},
				},
			},
		},
		"GetLog": {
			request: &types.GetLogRequestJson{
				RequestId: 42,
				LogType:   types.LogEnumTypeDiagnosticsLog,
				Log: types.LogParametersType{
					RemoteLocation: "https://logs.example.com/upload",
				},
			},
			response: &types.GetLogResponseJson{
				Status: types.LogStatusEnumTypeAccepted,
			},
		},
		"GetMonitoringReport": {
			request: &types.GetMonitoringReportRequestJson{
				RequestId: 19,
			},
			response: &types.GetMonitoringReportResponseJson{
				Status: types.GenericDeviceModelStatusEnumTypeAccepted,
			},
		},
		"GetLocalListVersion": {
			request: &types.GetLocalListVersionRequestJson{},
			response: &types.GetLocalListVersionResponseJson{
				VersionNumber: 17,
			},
		},
		"GetReport": {
			request: &types.GetReportRequestJson{
				RequestId: 18,
			},
			response: &types.GetReportResponseJson{
				Status: types.GenericDeviceModelStatusEnumTypeRejected,
			},
		},
		"GetTransactionStatus": {
			request: &types.GetTransactionStatusRequestJson{
				TransactionId: makePtr(""),
			},
			response: &types.GetTransactionStatusResponseJson{
				MessagesInQueue:  true,
				OngoingIndicator: makePtr(false),
			},
		},
		"GetVariables": {
			request: &types.GetVariablesRequestJson{
				GetVariableData: []types.GetVariableDataType{
					{
						Component: types.ComponentType{
							Name: "SomeCtrlr",
						},
						Variable: types.VariableType{
							Name: "MyVar",
						},
					},
				},
			},
			response: &types.GetVariablesResponseJson{
				GetVariableResult: []types.GetVariableResultType{
					{
						Component: types.ComponentType{
							Name: "SomeCtrlr",
						},
						Variable: types.VariableType{
							Name: "MyVar",
						},
						AttributeValue:  makePtr("Val"),
						AttributeStatus: types.GetVariableStatusEnumTypeAccepted,
					},
				},
			},
		},
		"InstallCertificate": {
			request: &types.InstallCertificateRequestJson{
				Certificate:     string(pemBytes),
				CertificateType: types.InstallCertificateUseEnumTypeMORootCertificate,
			},
			response: &types.InstallCertificateResponseJson{
				Status: types.InstallCertificateStatusEnumTypeAccepted,
			},
		},
		"PublishFirmware": {
			request: &types.PublishFirmwareRequestJson{
				Location:  "https://files.example.com/firmware.bin",
				Checksum:  "0123456789abcdef0123456789abcdef",
				RequestId: 7,
			},
			response: &types.PublishFirmwareResponseJson{
				Status: types.GenericStatusEnumTypeAccepted,
			},
		},
		"RequestStartTransaction": {
			request: &types.RequestStartTransactionRequestJson{
				IdToken: types.IdTokenType{
					Type:    types.IdTokenEnumTypeISO14443,
					IdToken: "DEADBEEF",
				},
				RemoteStartId: 12345,
			},
			response: &types.RequestStartTransactionResponseJson{
				Status: types.RequestStartStopStatusEnumTypeAccepted,
			},
		},
		"RequestStopTransaction": {
			request: &types.RequestStopTransactionRequestJson{
				TransactionId: "abc12345",
			},
			response: &types.RequestStopTransactionResponseJson{
				Status: types.RequestStartStopStatusEnumTypeAccepted,
			},
		},
		"Reset": {
			request: &types.ResetRequestJson{
				Type: types.ResetEnumTypeOnIdle,
			},
			response: &types.ResetResponseJson{
				Status: types.ResetStatusEnumTypeScheduled,
			},
		},
		"SendLocalList": {
			request: &types.SendLocalListRequestJson{
				LocalAuthorizationList: []types.AuthorizationData{
					{
						IdToken: types.IdTokenType{
							Type:    types.IdTokenEnumTypeEMAID,
							IdToken: "XYZ12345",
						},
					},
				},
				VersionNumber: 22,
				UpdateType:    types.UpdateEnumTypeFull,
			},
			response: &types.SendLocalListResponseJson{
				Status: types.SendLocalListStatusEnumTypeAccepted,
			},
		},
		"SetDisplayMessage": {
			request: &types.SetDisplayMessageRequestJson{
				Message: types.MessageInfoType{
					Id:       11,
					Priority: types.MessagePriorityEnumTypeAlwaysFront,
					Message: types.MessageContentType{
						Format:  types.MessageFormatEnumTypeUTF8,
						Content: "Ready to charge",
					},
				},
			},
			response: &types.SetDisplayMessageResponseJson{
				Status: types.DisplayMessageStatusEnumTypeAccepted,
			},
		},
		"SetNetworkProfile": {
			request: &types.SetNetworkProfileRequestJson{
				ConfigurationSlot: 1,
				ConnectionData: types.NetworkConnectionProfileType{
					MessageTimeout:  30,
					OcppCsmsUrl:     "https://cs.example.com/",
					OcppInterface:   types.OCPPInterfaceEnumTypeWired0,
					OcppTransport:   types.OCPPTransportEnumTypeJSON,
					OcppVersion:     types.OCPPVersionEnumTypeOCPP20,
					SecurityProfile: 2,
				},
			},
			response: &types.SetNetworkProfileResponseJson{
				Status: types.SetNetworkProfileStatusEnumTypeFailed,
			},
		},
		"SetMonitoringBase": {
			request: &types.SetMonitoringBaseRequestJson{
				MonitoringBase: types.MonitoringBaseEnumTypeFactoryDefault,
			},
			response: &types.SetMonitoringBaseResponseJson{
				Status: types.GenericDeviceModelStatusEnumTypeAccepted,
			},
		},
		"SetMonitoringLevel": {
			request: &types.SetMonitoringLevelRequestJson{
				Severity: 4,
			},
			response: &types.SetMonitoringLevelResponseJson{
				Status: types.GenericStatusEnumTypeAccepted,
			},
		},
		"SetVariables": {
			request: &types.SetVariablesRequestJson{
				SetVariableData: []types.SetVariableDataType{
					{
						Component: types.ComponentType{
							Name: "AlignedDataCtrlr",
						},
						Variable: types.VariableType{
							Name: "Interval",
						},
						AttributeValue: "60",
					},
				},
			},
			response: &types.SetVariablesResponseJson{
				SetVariableResult: []types.SetVariableResultType{
					{
						Component: types.ComponentType{
							Name: "AlignedDataCtrlr",
						},
						Variable: types.VariableType{
							Name: "Interval",
						},
						AttributeStatus: types.SetVariableStatusEnumTypeAccepted,
					},
				},
			},
		},
		"TriggerMessage": {
			request: &types.TriggerMessageRequestJson{
				RequestedMessage: types.MessageTriggerEnumTypeHeartbeat,
			},
			response: &types.TriggerMessageResponseJson{
				Status: types.TriggerMessageStatusEnumTypeAccepted,
			},
		},
		"UnpublishFirmware": {
			request: &types.UnpublishFirmwareRequestJson{
				Checksum: "0123456789abcdef0123456789abcdef",
			},
			response: &types.UnpublishFirmwareResponseJson{
				Status: types.UnpublishFirmwareStatusUnpublished,
			},
		},
		"UpdateFirmware": {
			request: &types.UpdateFirmwareRequestJson{
				RequestId: 8,
				Firmware: types.FirmwareType{
					Location:         "https://files.example.com/firmware.bin",
					RetrieveDateTime: "2023-06-15T15:05:00+01:00",
				},
			},
			response: &types.UpdateFirmwareResponseJson{
				Status: types.UpdateFirmwareStatusEnumTypeAccepted,
			},
		},
	}

	for action, input := range inputMessages {
		t.Run(action, func(t *testing.T) {
			reqBytes, err := json.Marshal(input.request)
			require.NoError(t, err)

			respBytes, err := json.Marshal(input.response)
			require.NoError(t, err)

			messageId, err := uuid.NewUUID()
			require.NoError(t, err)

			msg := transport.Message{
				MessageType:     transport.MessageTypeCallResult,
				Action:          action,
				MessageId:       messageId.String(),
				RequestPayload:  reqBytes,
				ResponsePayload: respBytes,
			}

			tracer, exporter := testutil.GetTracer()

			func() {
				ctx, span := tracer.Start(context.TODO(), "test")
				defer span.End()
				router.Handle(ctx, "cs001", &msg)
			}()

			require.Greater(t, len(exporter.GetSpans()), 0)
			assert.Equal(t, codes.Ok, exporter.GetSpans()[0].Status.Code)
		})
	}
}

func TestCallMaker(t *testing.T) {
	emitter := &fakeEmitter{}
	callMaker := ocpp201.NewCallMaker(emitter)

	inputMessages := map[string]ocpp.Request{
		"CertificateSigned": &types.CertificateSignedRequestJson{
			CertificateChain: "",
			CertificateType:  makePtr(types.CertificateSigningUseEnumTypeChargingStationCertificate),
		},
		"ChangeAvailability": &types.ChangeAvailabilityRequestJson{
			OperationalStatus: types.OperationalStatusEnumTypeInoperative,
		},
		"CancelReservation": &types.CancelReservationRequestJson{
			ReservationId: 123,
		},
		"ClearCache":              &types.ClearCacheRequestJson{},
		"ClearVariableMonitoring": &types.ClearVariableMonitoringRequestJson{Id: []int{1}},
		"ClearDisplayMessage":     &types.ClearDisplayMessageRequestJson{Id: 1},
		"DeleteCertificate": &types.DeleteCertificateRequestJson{
			CertificateHashData: types.CertificateHashDataType{
				HashAlgorithm:  types.HashAlgorithmEnumTypeSHA256,
				IssuerKeyHash:  "ABC123",
				IssuerNameHash: "ABCDEF",
				SerialNumber:   "12345678",
			},
		},
		"GetBaseReport": &types.GetBaseReportRequestJson{
			RequestId:  42,
			ReportBase: types.ReportBaseEnumTypeSummaryInventory,
		},
		"GetDisplayMessages": &types.GetDisplayMessagesRequestJson{
			RequestId: 42,
		},
		"GetInstalledCertificateIds": &types.GetInstalledCertificateIdsRequestJson{
			CertificateType: []types.GetCertificateIdUseEnumType{
				types.GetCertificateIdUseEnumTypeCSMSRootCertificate,
			},
		},
		"GetLog": &types.GetLogRequestJson{
			RequestId: 42,
			LogType:   types.LogEnumTypeDiagnosticsLog,
			Log: types.LogParametersType{
				RemoteLocation: "https://logs.example.com/upload",
			},
		},
		"GetMonitoringReport": &types.GetMonitoringReportRequestJson{
			RequestId: 42,
		},
		"GetLocalListVersion": &types.GetLocalListVersionRequestJson{},
		"GetReport": &types.GetReportRequestJson{
			RequestId: 42,
		},
		"GetTransactionStatus": &types.GetTransactionStatusRequestJson{
			TransactionId: makePtr(""),
		},
		"GetVariables": &types.GetVariablesRequestJson{
			GetVariableData: []types.GetVariableDataType{
				{
					Component: types.ComponentType{
						Name: "SomeCtrlr",
					},
					Variable: types.VariableType{
						Name: "AnyValue",
					},
				},
			},
		},
		"InstallCertificate": &types.InstallCertificateRequestJson{
			Certificate:     "",
			CertificateType: types.InstallCertificateUseEnumTypeMORootCertificate,
		},
		"DataTransfer": &types.DataTransferRequestJson{
			VendorId: "com.example",
			Data:     []byte(`{"foo":"bar"}`),
		},
		"RequestStartTransaction": &types.RequestStartTransactionRequestJson{
			IdToken: types.IdTokenType{
				Type:    types.IdTokenEnumTypeISO14443,
				IdToken: "DEADBEEF",
			},
			RemoteStartId: 12345,
		},
		"RequestStopTransaction": &types.RequestStopTransactionRequestJson{
			TransactionId: "123abcde",
		},
		"Reset": &types.ResetRequestJson{
			Type: types.ResetEnumTypeImmediate,
		},
		"SendLocalList": &types.SendLocalListRequestJson{
			LocalAuthorizationList: []types.AuthorizationData{
				{
					IdToken: types.IdTokenType{
						Type:    types.IdTokenEnumTypeISO14443,
						IdToken: "ABCD1234",
					},
				},
			},
			UpdateType:    types.UpdateEnumTypeDifferential,
			VersionNumber: 12,
		},
		"SetDisplayMessage": &types.SetDisplayMessageRequestJson{
			Message: types.MessageInfoType{
				Id:       12,
				Priority: types.MessagePriorityEnumTypeNormalCycle,
				Message: types.MessageContentType{
					Format:  types.MessageFormatEnumTypeUTF8,
					Content: "Welcome",
				},
			},
		},
		"SetNetworkProfile": &types.SetNetworkProfileRequestJson{
			ConfigurationSlot: 1,
			ConnectionData: types.NetworkConnectionProfileType{
				MessageTimeout:  30,
				OcppCsmsUrl:     "https://cs.example.com/",
				OcppInterface:   types.OCPPInterfaceEnumTypeWired0,
				OcppTransport:   types.OCPPTransportEnumTypeJSON,
				OcppVersion:     types.OCPPVersionEnumTypeOCPP20,
				SecurityProfile: 2,
			},
		},
		"SetMonitoringBase": &types.SetMonitoringBaseRequestJson{
			MonitoringBase: types.MonitoringBaseEnumTypeFactoryDefault,
		},
		"SetMonitoringLevel": &types.SetMonitoringLevelRequestJson{
			Severity: 5,
		},
		"SetVariables": &types.SetVariablesRequestJson{
			SetVariableData: []types.SetVariableDataType{
				{
					Component: types.ComponentType{
						Name: "ClockCtrlr",
					},
					Variable: types.VariableType{
						Name: "TimeZone",
					},
					AttributeValue: "Europe/London",
				},
			},
		},
		"TriggerMessage": &types.TriggerMessageRequestJson{
			RequestedMessage: types.MessageTriggerEnumTypeLogStatusNotification,
		},
		"UnlockConnector": &types.UnlockConnectorRequestJson{
			EvseId:      1,
			ConnectorId: 1,
		},
		"PublishFirmware": &types.PublishFirmwareRequestJson{
			Location:  "https://files.example.com/firmware.bin",
			Checksum:  "0123456789abcdef0123456789abcdef",
			RequestId: 7,
		},
		"UnpublishFirmware": &types.UnpublishFirmwareRequestJson{
			Checksum: "0123456789abcdef0123456789abcdef",
		},
		"UpdateFirmware": &types.UpdateFirmwareRequestJson{
			RequestId: 8,
			Firmware: types.FirmwareType{
				Location:         "https://files.example.com/firmware.bin",
				RetrieveDateTime: "2023-06-15T15:05:00+01:00",
			},
		},
	}

	for action, req := range inputMessages {
		t.Run(action, func(t *testing.T) {
			err := callMaker.Send(context.TODO(), "cs001", req)
			require.NoError(t, err)

			assert.Equal(t, transport.OcppVersion201, emitter.OcppVersion)
			assert.Equal(t, "cs001", emitter.ChargeStationId)
			assert.Equal(t, action, emitter.Message.Action)
		})
	}
}

// TestAllRouteSchemasExist fails when a route refers to a schema file that is missing
// or does not compile. The router validates every message before calling the handler,
// so a wrong schema name silently breaks the whole action.
func TestAllRouteSchemasExist(t *testing.T) {
	now, err := time.Parse(time.RFC3339, "2023-06-15T15:05:00+01:00")
	require.NoError(t, err)
	clock := clockTest.NewFakePassiveClock(now)

	engine := inmemory.NewStore(clock)

	router, ok := ocpp201.NewRouter(&fakeEmitter{},
		clock,
		engine,
		&tenancy.Resolver{Stations: engine},
		nil,
		&fakeCertValidationService{},
		&fakeChargeStationCertProvider{},
		&fakeContractCertProvider{},
		5*time.Minute,
		schemas.OcppSchemas,
		nil,
		nil,
		nil,
		nil,
		nil,
		nil,
		nil,
		nil,
		nil, nil,
		nil,
		nil,
		nil, nil,
	).(*handlers.Router)
	require.True(t, ok, "expected NewRouter to return a *handlers.Router")

	// schema path indexed by a description of the route that uses it
	routeSchemas := make(map[string]string)

	for action, route := range router.CallRoutes {
		routeSchemas["call "+action+" request"] = route.RequestSchema
		routeSchemas["call "+action+" response"] = route.ResponseSchema

		// vendor-specific DataTransfer routes (none are registered by default)
		if dataTransfer, ok := route.Handler.(ocpp201.DataTransferHandler); ok {
			for vendorId, vendorRoutes := range dataTransfer.CallRoutes {
				for messageId, vendorRoute := range vendorRoutes {
					routeSchemas["call "+action+" "+vendorId+":"+messageId+" request"] = vendorRoute.RequestSchema
					routeSchemas["call "+action+" "+vendorId+":"+messageId+" response"] = vendorRoute.ResponseSchema
				}
			}
		}
	}

	for action, route := range router.CallResultRoutes {
		routeSchemas["call result "+action+" request"] = route.RequestSchema
		routeSchemas["call result "+action+" response"] = route.ResponseSchema
	}

	require.NotEmpty(t, router.CallRoutes)
	require.NotEmpty(t, router.CallResultRoutes)

	for route, schemaFile := range routeSchemas {
		_, err := fs.Stat(schemas.OcppSchemas, schemaFile)
		if !assert.NoErrorf(t, err, "%s: schema file %q is missing", route, schemaFile) {
			continue
		}
		_, err = schemas.Compile(schemas.OcppSchemas, schemaFile)
		assert.NoErrorf(t, err, "%s: schema file %q does not compile", route, schemaFile)
	}
}
