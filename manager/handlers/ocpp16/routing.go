// SPDX-License-Identifier: Apache-2.0

package ocpp16

import (
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"reflect"
	"time"

	"github.com/google/uuid"
	"github.com/thoughtworks/maeve-csms/manager/events"
	"github.com/thoughtworks/maeve-csms/manager/handlers"
	handlersHasToBe "github.com/thoughtworks/maeve-csms/manager/handlers/has2be"
	handlers201 "github.com/thoughtworks/maeve-csms/manager/handlers/ocpp201"
	"github.com/thoughtworks/maeve-csms/manager/ocpp"
	"github.com/thoughtworks/maeve-csms/manager/ocpp/has2be"
	"github.com/thoughtworks/maeve-csms/manager/ocpp/ocpp16"
	"github.com/thoughtworks/maeve-csms/manager/ocpp/ocpp201"
	"github.com/thoughtworks/maeve-csms/manager/rating"
	"github.com/thoughtworks/maeve-csms/manager/services"
	"github.com/thoughtworks/maeve-csms/manager/sessionrules"
	"github.com/thoughtworks/maeve-csms/manager/sessions"
	"github.com/thoughtworks/maeve-csms/manager/status"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/tariffs"
	"github.com/thoughtworks/maeve-csms/manager/tenancy"
	"github.com/thoughtworks/maeve-csms/manager/transport"
	"k8s.io/utils/clock"
)

// NewRouter returns the handler of the OCPP 1.6 messages. domainEvents receives the
// domain events of the state changes that the messages cause. observer (may be nil) sees
// every CallResult and CallError first; when it also implements CommandKicker it is
// asked to send the next queued command of a station after each BootNotification.
// commandTracker (may be nil) learns about the transactions and connector statuses that
// the stations report, to follow the commands to their effect. tariffSelector (may be
// nil) selects the tariff that a new transaction is charged with. analyzer (may be nil)
// works out the idle time of a transaction that ends. sessionService (may be nil) works
// out what a transaction costs. sessionRules (may be nil) applies the session rules of the
// orgs at authorization and to the transactions that run; the token group of the idTag
// of a new transaction is recorded with it either way. statusRecorder (may be nil) stores
// the statuses that the connectors report, with their history; without one the statuses
// are stored and their events emitted, and no history is kept. commandEnqueuer (may be
// nil) queues the CertificateSigned command that answers a SignCertificate call of the
// OCPP 1.6 security extension; without one that call is not routed (the charge station
// gets NotImplemented) and the charge stations ask for their certificates with the Plug &
// Charge DataTransfer messages only. roaming (may be nil) authorizes the tokens of the
// eMSPs of multi-party OCPI.
func NewRouter(emitter transport.Emitter,
	clk clock.PassiveClock,
	engine store.Engine,
	domainEvents events.Emitter,
	orgResolver tenancy.StationOrgResolver,
	tenantConfig *tenancy.ConfigProvider,
	certValidationService services.CertificateValidationService,
	chargeStationCertProvider services.ChargeStationCertificateProvider,
	contractCertProvider services.ContractCertificateProvider,
	heartbeatInterval time.Duration,
	schemaFS fs.FS,
	observer handlers.CallOutcomeObserver,
	commandTracker CommandTracker,
	tariffSelector *tariffs.Selector,
	analyzer *rating.Analyzer,
	sessionService *sessions.Service,
	sessionRules *sessionrules.Evaluator,
	statusRecorder *status.Recorder,
	commandEnqueuer CommandEnqueuer,
	roaming services.RoamingAuthorizer) transport.MessageHandler {

	standardCallMaker := NewCallMaker(emitter)
	// a nil evaluator is no checker at all, not a checker that is nil
	var ruleChecker SessionRuleChecker
	if sessionRules != nil {
		ruleChecker = sessionRules
	}
	commandKicker, _ := observer.(CommandKicker)
	if statusRecorder == nil {
		statusRecorder = &status.Recorder{Status: engine, Clock: clk, Events: domainEvents, Tx: engine}
	}

	// these handlers process both the result and the error returned for their call
	changeConfigurationResultHandler := ChangeConfigurationResultHandler{
		SettingsStore: engine,
		CallMaker:     standardCallMaker,
	}
	triggerMessageResultHandler := TriggerMessageResultHandler{
		Store: engine,
	}

	router := &handlers.Router{
		Emitter:     emitter,
		SchemaFS:    schemaFS,
		OcppVersion: transport.OcppVersion16,
		Observer:    observer,
		CallRoutes: map[string]handlers.CallRoute{
			"BootNotification": {
				NewRequest:     func() ocpp.Request { return new(ocpp16.BootNotificationJson) },
				RequestSchema:  "ocpp16/BootNotification.json",
				ResponseSchema: "ocpp16/BootNotificationResponse.json",
				Handler: BootNotificationHandler{
					Clock:               clk,
					RuntimeDetailsStore: engine,
					SettingsStore:       engine,
					StatusStore:         engine,
					RegistryStore:       engine,
					Tx:                  engine,
					Events:              domainEvents,
					HeartbeatInterval:   int(heartbeatInterval.Seconds()),
					TenantConfig:        tenantConfig,
					CommandKicker:       commandKicker,
				},
			},
			"Heartbeat": {
				NewRequest:     func() ocpp.Request { return new(ocpp16.HeartbeatJson) },
				RequestSchema:  "ocpp16/Heartbeat.json",
				ResponseSchema: "ocpp16/HeartbeatResponse.json",
				Handler: HeartbeatHandler{
					Clock:       clk,
					StatusStore: engine,
				},
			},
			"StatusNotification": {
				NewRequest:     func() ocpp.Request { return new(ocpp16.StatusNotificationJson) },
				RequestSchema:  "ocpp16/StatusNotification.json",
				ResponseSchema: "ocpp16/StatusNotificationResponse.json",
				Handler: StatusNotificationHandler{
					Recorder:       statusRecorder,
					CommandTracker: commandTracker,
				},
			},
			"Authorize": {
				NewRequest:     func() ocpp.Request { return new(ocpp16.AuthorizeJson) },
				RequestSchema:  "ocpp16/Authorize.json",
				ResponseSchema: "ocpp16/AuthorizeResponse.json",
				Handler: AuthorizeHandler{
					TokenStore:    engine,
					RegistryStore: engine,
					OrgResolver:   orgResolver,
					Clock:         clk,
					SessionRules:  ruleChecker,
					Roaming:       roaming,
				},
			},
			"StartTransaction": {
				NewRequest:     func() ocpp.Request { return new(ocpp16.StartTransactionJson) },
				RequestSchema:  "ocpp16/StartTransaction.json",
				ResponseSchema: "ocpp16/StartTransactionResponse.json",
				Handler: StartTransactionHandler{
					Clock:            clk,
					TokenStore:       engine,
					RegistryStore:    engine,
					OrgResolver:      orgResolver,
					TransactionStore: engine,
					ReservationStore: engine,
					Tx:               engine,
					Events:           domainEvents,
					CommandTracker:   commandTracker,
					TariffSelector:   tariffSelector,
					SessionRules:     ruleChecker,
					TokenGroups:      engine,
					Roaming:          roaming,
				},
			},
			"StopTransaction": {
				NewRequest:     func() ocpp.Request { return new(ocpp16.StopTransactionJson) },
				RequestSchema:  "ocpp16/StopTransaction.json",
				ResponseSchema: "ocpp16/StopTransactionResponse.json",
				Handler: StopTransactionHandler{
					Clock:            clk,
					TokenStore:       engine,
					RegistryStore:    engine,
					OrgResolver:      orgResolver,
					TransactionStore: engine,
					Tx:               engine,
					Events:           domainEvents,
					CommandTracker:   commandTracker,
					Analyzer:         analyzer,
					Sessions:         sessionService,
					ChargingProfiles: engine,
					Roaming:          roaming,
				},
			},
			"MeterValues": {
				NewRequest:     func() ocpp.Request { return new(ocpp16.MeterValuesJson) },
				RequestSchema:  "ocpp16/MeterValues.json",
				ResponseSchema: "ocpp16/MeterValuesResponse.json",
				Handler: MeterValuesHandler{
					TransactionStore: engine,
					MeterValuesStore: engine,
					Tx:               engine,
					Events:           domainEvents,
					Sessions:         sessionService,
					SessionRules:     ruleChecker,
					OrgResolver:      orgResolver,
				},
			},
			"SecurityEventNotification": {
				NewRequest:     func() ocpp.Request { return new(ocpp16.SecurityEventNotificationJson) },
				RequestSchema:  "ocpp16/SecurityEventNotification.json",
				ResponseSchema: "ocpp16/SecurityEventNotificationResponse.json",
				Handler: SecurityEventNotificationHandler{
					Clock:      clk,
					EventStore: engine,
					Stations:   engine,
				},
			},
			"DiagnosticsStatusNotification": {
				NewRequest:     func() ocpp.Request { return new(ocpp16.DiagnosticsStatusNotificationJson) },
				RequestSchema:  "ocpp16/DiagnosticsStatusNotification.json",
				ResponseSchema: "ocpp16/DiagnosticsStatusNotificationResponse.json",
				Handler: DiagnosticsStatusNotificationHandler{
					FirmwareStore:  engine,
					CommandTracker: commandTracker,
				},
			},
			"FirmwareStatusNotification": {
				NewRequest:     func() ocpp.Request { return new(ocpp16.FirmwareStatusNotificationJson) },
				RequestSchema:  "ocpp16/FirmwareStatusNotification.json",
				ResponseSchema: "ocpp16/FirmwareStatusNotificationResponse.json",
				Handler: FirmwareStatusNotificationHandler{
					FirmwareStore:  engine,
					CommandTracker: commandTracker,
				},
			},
			"SignedFirmwareStatusNotification": {
				NewRequest:     func() ocpp.Request { return new(ocpp16.SignedFirmwareStatusNotificationJson) },
				RequestSchema:  "ocpp16/SignedFirmwareStatusNotification.json",
				ResponseSchema: "ocpp16/SignedFirmwareStatusNotificationResponse.json",
				Handler: SignedFirmwareStatusNotificationHandler{
					FirmwareStore:  engine,
					Stations:       engine,
					CommandTracker: commandTracker,
				},
			},
			"LogStatusNotification": {
				NewRequest:     func() ocpp.Request { return new(ocpp16.LogStatusNotificationJson) },
				RequestSchema:  "ocpp16/LogStatusNotification.json",
				ResponseSchema: "ocpp16/LogStatusNotificationResponse.json",
				Handler: LogStatusNotificationHandler{
					Clock:          clk,
					FirmwareStore:  engine,
					EventStore:     engine,
					Stations:       engine,
					CommandTracker: commandTracker,
				},
			},
			"DataTransfer": {
				NewRequest:     func() ocpp.Request { return new(ocpp16.DataTransferJson) },
				RequestSchema:  "ocpp16/DataTransfer.json",
				ResponseSchema: "ocpp16/DataTransferResponse.json",
				Handler: DataTransferHandler{
					SchemaFS: schemaFS,
					CallRoutes: map[string]map[string]handlers.CallRoute{
						"org.openchargealliance.iso15118pnc": {
							"Authorize": {
								NewRequest:     func() ocpp.Request { return new(ocpp201.AuthorizeRequestJson) },
								RequestSchema:  "ocpp201/AuthorizeRequest.json",
								ResponseSchema: "ocpp201/AuthorizeResponse.json",
								Handler: handlers201.AuthorizeHandler{
									TokenAuthService: &services.OcppTokenAuthService{
										Clock:       clk,
										TokenStore:  engine,
										OrgResolver: orgResolver,
										Registry:    engine,
										Roaming:     roaming,
									},
									CertificateValidationService: certValidationService,
								},
							},
							"GetCertificateStatus": {
								NewRequest:     func() ocpp.Request { return new(ocpp201.GetCertificateStatusRequestJson) },
								RequestSchema:  "ocpp201/GetCertificateStatusRequest.json",
								ResponseSchema: "ocpp201/GetCertificateStatusResponse.json",
								Handler: handlers201.GetCertificateStatusHandler{
									CertificateValidationService: certValidationService,
								},
							},
							"SignCertificate": {
								NewRequest:     func() ocpp.Request { return new(ocpp201.SignCertificateRequestJson) },
								RequestSchema:  "ocpp201/SignCertificateRequest.json",
								ResponseSchema: "ocpp201/SignCertificateResponse.json",
								Handler: handlers201.SignCertificateHandler{
									ChargeStationCertificateProvider: chargeStationCertProvider,
									Store:                            engine,
								},
							},
							"Get15118EVCertificate": {
								NewRequest:     func() ocpp.Request { return new(ocpp201.Get15118EVCertificateRequestJson) },
								RequestSchema:  "ocpp201/Get15118EVCertificateRequest.json",
								ResponseSchema: "ocpp201/Get15118EVCertificateResponse.json",
								Handler: handlers201.Get15118EvCertificateHandler{
									ContractCertificateProvider: contractCertProvider,
								},
							},
						},
						"iso15118": { // has2be extensions
							"Authorize": {
								NewRequest:     func() ocpp.Request { return new(has2be.AuthorizeRequestJson) },
								RequestSchema:  "has2be/AuthorizeRequest.json",
								ResponseSchema: "has2be/AuthorizeResponse.json",
								Handler: handlersHasToBe.AuthorizeHandler{
									Handler201: handlers201.AuthorizeHandler{
										TokenAuthService: &services.OcppTokenAuthService{
											Clock:       clk,
											TokenStore:  engine,
											OrgResolver: orgResolver,
											Registry:    engine,
											Roaming:     roaming,
										},
										CertificateValidationService: certValidationService,
									},
								},
							},
							"GetCertificateStatus": {
								NewRequest:     func() ocpp.Request { return new(has2be.GetCertificateStatusRequestJson) },
								RequestSchema:  "has2be/GetCertificateStatusRequest.json",
								ResponseSchema: "has2be/GetCertificateStatusResponse.json",
								Handler: handlersHasToBe.GetCertificateStatusHandler{
									Handler201: handlers201.GetCertificateStatusHandler{
										CertificateValidationService: certValidationService,
									},
								},
							},
							"Get15118EVCertificate": {
								NewRequest:     func() ocpp.Request { return new(has2be.Get15118EVCertificateRequestJson) },
								RequestSchema:  "has2be/Get15118EVCertificateRequest.json",
								ResponseSchema: "has2be/Get15118EVCertificateResponse.json",
								Handler: handlersHasToBe.Get15118EvCertificateHandler{
									Handler201: handlers201.Get15118EvCertificateHandler{
										ContractCertificateProvider: contractCertProvider,
									},
								},
							},
							"SignCertificate": {
								NewRequest:     func() ocpp.Request { return new(has2be.SignCertificateRequestJson) },
								RequestSchema:  "has2be/SignCertificateRequest.json",
								ResponseSchema: "has2be/SignCertificateResponse.json",
								Handler: handlersHasToBe.SignCertificateHandler{
									Handler201: handlers201.SignCertificateHandler{
										ChargeStationCertificateProvider: chargeStationCertProvider,
										Store:                            engine,
									},
								},
							},
						},
					},
				},
			},
		},
		CallResultRoutes: map[string]handlers.CallResultRoute{
			"Reset": {
				NewRequest:     func() ocpp.Request { return new(ocpp16.ResetJson) },
				NewResponse:    func() ocpp.Response { return new(ocpp16.ResetResponseJson) },
				RequestSchema:  "ocpp16/Reset.json",
				ResponseSchema: "ocpp16/ResetResponse.json",
				Handler:        ResetHandler{},
			},
			"UnlockConnector": {
				NewRequest:     func() ocpp.Request { return new(ocpp16.UnlockConnectorJson) },
				NewResponse:    func() ocpp.Response { return new(ocpp16.UnlockConnectorResponseJson) },
				RequestSchema:  "ocpp16/UnlockConnector.json",
				ResponseSchema: "ocpp16/UnlockConnectorResponse.json",
				Handler:        UnlockConnectorHandler{},
			},
			"ClearCache": {
				NewRequest:     func() ocpp.Request { return new(ocpp16.ClearCacheJson) },
				NewResponse:    func() ocpp.Response { return new(ocpp16.ClearCacheResponseJson) },
				RequestSchema:  "ocpp16/ClearCache.json",
				ResponseSchema: "ocpp16/ClearCacheResponse.json",
				Handler:        ClearCacheHandler{},
			},
			"ChangeAvailability": {
				NewRequest:     func() ocpp.Request { return new(ocpp16.ChangeAvailabilityJson) },
				NewResponse:    func() ocpp.Response { return new(ocpp16.ChangeAvailabilityResponseJson) },
				RequestSchema:  "ocpp16/ChangeAvailability.json",
				ResponseSchema: "ocpp16/ChangeAvailabilityResponse.json",
				Handler:        ChangeAvailabilityHandler{},
			},
			"DataTransfer": {
				NewRequest:     func() ocpp.Request { return new(ocpp16.DataTransferJson) },
				NewResponse:    func() ocpp.Response { return new(ocpp16.DataTransferResponseJson) },
				RequestSchema:  "ocpp16/DataTransfer.json",
				ResponseSchema: "ocpp16/DataTransferResponse.json",
				Handler: DataTransferResultHandler{
					SchemaFS: schemaFS,
					CallResultRoutes: map[string]map[string]handlers.CallResultRoute{
						"org.openchargealliance.iso15118pnc": {
							"CertificateSigned": {
								NewRequest:     func() ocpp.Request { return new(ocpp201.CertificateSignedRequestJson) },
								NewResponse:    func() ocpp.Response { return new(ocpp201.CertificateSignedResponseJson) },
								RequestSchema:  "ocpp201/CertificateSignedRequest.json",
								ResponseSchema: "ocpp201/CertificateSignedResponse.json",
								Handler: handlers201.CertificateSignedResultHandler{
									Store: engine,
								},
							},
							"InstallCertificate": {
								NewRequest:     func() ocpp.Request { return new(ocpp201.InstallCertificateRequestJson) },
								NewResponse:    func() ocpp.Response { return new(ocpp201.InstallCertificateResponseJson) },
								RequestSchema:  "ocpp201/InstallCertificateRequest.json",
								ResponseSchema: "ocpp201/InstallCertificateResponse.json",
								Handler: handlers201.InstallCertificateResultHandler{
									Store: engine,
								},
							},
							"TriggerMessage": {
								NewRequest:     func() ocpp.Request { return new(ocpp201.TriggerMessageRequestJson) },
								NewResponse:    func() ocpp.Response { return new(ocpp201.TriggerMessageResponseJson) },
								RequestSchema:  "ocpp201/TriggerMessageRequest.json",
								ResponseSchema: "ocpp201/TriggerMessageResponse.json",
								Handler: handlers201.TriggerMessageResultHandler{
									Store: engine,
								},
							},
						},
						"iso15118": { // has2be extensions
							"CertificateSigned": {
								NewRequest:     func() ocpp.Request { return new(has2be.CertificateSignedRequestJson) },
								NewResponse:    func() ocpp.Response { return new(has2be.CertificateSignedResponseJson) },
								RequestSchema:  "has2be/CertificateSignedRequest.json",
								ResponseSchema: "has2be/CertificateSignedResponse.json",
								Handler:        handlersHasToBe.CertificateSignedResultHandler{},
							},
						},
					},
				},
			},
			"ChangeConfiguration": {
				NewRequest:     func() ocpp.Request { return new(ocpp16.ChangeConfigurationJson) },
				NewResponse:    func() ocpp.Response { return new(ocpp16.ChangeConfigurationResponseJson) },
				RequestSchema:  "ocpp16/ChangeConfiguration.json",
				ResponseSchema: "ocpp16/ChangeConfigurationResponse.json",
				Handler:        changeConfigurationResultHandler,
				ErrorHandler:   changeConfigurationResultHandler,
			},
			"TriggerMessage": {
				NewRequest:     func() ocpp.Request { return new(ocpp16.TriggerMessageJson) },
				NewResponse:    func() ocpp.Response { return new(ocpp16.TriggerMessageResponseJson) },
				RequestSchema:  "ocpp16/TriggerMessage.json",
				ResponseSchema: "ocpp16/TriggerMessageResponse.json",
				Handler:        triggerMessageResultHandler,
				ErrorHandler:   triggerMessageResultHandler,
			},
			"ExtendedTriggerMessage": {
				NewRequest:     func() ocpp.Request { return new(ocpp16.ExtendedTriggerMessageJson) },
				NewResponse:    func() ocpp.Response { return new(ocpp16.ExtendedTriggerMessageResponseJson) },
				RequestSchema:  "ocpp16/ExtendedTriggerMessage.json",
				ResponseSchema: "ocpp16/ExtendedTriggerMessageResponse.json",
				Handler:        ExtendedTriggerMessageResultHandler{},
			},
			"GetConfiguration": {
				NewRequest:     func() ocpp.Request { return new(ocpp16.GetConfigurationJson) },
				NewResponse:    func() ocpp.Response { return new(ocpp16.GetConfigurationResponseJson) },
				RequestSchema:  "ocpp16/GetConfiguration.json",
				ResponseSchema: "ocpp16/GetConfigurationResponse.json",
				Handler: GetConfigurationHandler{
					SettingsStore: engine,
					Stations:      engine,
				},
			},
			"RemoteStartTransaction": {
				NewRequest:     func() ocpp.Request { return new(ocpp16.RemoteStartTransactionJson) },
				NewResponse:    func() ocpp.Response { return new(ocpp16.RemoteStartTransactionResponseJson) },
				RequestSchema:  "ocpp16/RemoteStartTransaction.json",
				ResponseSchema: "ocpp16/RemoteStartTransactionResponse.json",
				Handler: RemoteStartTransactionHandler{
					TokenStore:  engine,
					OrgResolver: orgResolver,
				},
			},
			"RemoteStopTransaction": {
				NewRequest:     func() ocpp.Request { return new(ocpp16.RemoteStopTransactionJson) },
				NewResponse:    func() ocpp.Response { return new(ocpp16.RemoteStopTransactionResponseJson) },
				RequestSchema:  "ocpp16/RemoteStopTransaction.json",
				ResponseSchema: "ocpp16/RemoteStopTransactionResponse.json",
				Handler: RemoteStopTransactionHandler{
					TransactionStore: engine,
				},
			},
			"SetChargingProfile": {
				NewRequest:     func() ocpp.Request { return new(ocpp16.SetChargingProfileJson) },
				NewResponse:    func() ocpp.Response { return new(ocpp16.SetChargingProfileResponseJson) },
				RequestSchema:  "ocpp16/SetChargingProfile.json",
				ResponseSchema: "ocpp16/SetChargingProfileResponse.json",
				Handler: SetChargingProfileHandler{
					ChargingProfileStore: engine,
				},
			},
			"GetCompositeSchedule": {
				NewRequest:     func() ocpp.Request { return new(ocpp16.GetCompositeScheduleJson) },
				NewResponse:    func() ocpp.Response { return new(ocpp16.GetCompositeScheduleResponseJson) },
				RequestSchema:  "ocpp16/GetCompositeSchedule.json",
				ResponseSchema: "ocpp16/GetCompositeScheduleResponse.json",
				Handler:        GetCompositeScheduleHandler{},
			},
			"ClearChargingProfile": {
				NewRequest:     func() ocpp.Request { return new(ocpp16.ClearChargingProfileJson) },
				NewResponse:    func() ocpp.Response { return new(ocpp16.ClearChargingProfileResponseJson) },
				RequestSchema:  "ocpp16/ClearChargingProfile.json",
				ResponseSchema: "ocpp16/ClearChargingProfileResponse.json",
				Handler: ClearChargingProfileHandler{
					ChargingProfileStore: engine,
				},
			},
			"UpdateFirmware": {
				NewRequest:     func() ocpp.Request { return new(ocpp16.UpdateFirmwareJson) },
				NewResponse:    func() ocpp.Response { return new(ocpp16.UpdateFirmwareResponseJson) },
				RequestSchema:  "ocpp16/UpdateFirmware.json",
				ResponseSchema: "ocpp16/UpdateFirmwareResponse.json",
				Handler: UpdateFirmwareHandler{
					FirmwareStore: engine,
				},
			},
			"SignedUpdateFirmware": {
				NewRequest:     func() ocpp.Request { return new(ocpp16.SignedUpdateFirmwareJson) },
				NewResponse:    func() ocpp.Response { return new(ocpp16.SignedUpdateFirmwareResponseJson) },
				RequestSchema:  "ocpp16/SignedUpdateFirmware.json",
				ResponseSchema: "ocpp16/SignedUpdateFirmwareResponse.json",
				Handler: SignedUpdateFirmwareHandler{
					FirmwareStore: engine,
				},
			},
			"GetDiagnostics": {
				NewRequest:     func() ocpp.Request { return new(ocpp16.GetDiagnosticsJson) },
				NewResponse:    func() ocpp.Response { return new(ocpp16.GetDiagnosticsResponseJson) },
				RequestSchema:  "ocpp16/GetDiagnostics.json",
				ResponseSchema: "ocpp16/GetDiagnosticsResponse.json",
				Handler: GetDiagnosticsHandler{
					FirmwareStore: engine,
				},
			},
			"GetLocalListVersion": {
				NewRequest:     func() ocpp.Request { return new(ocpp16.GetLocalListVersionJson) },
				NewResponse:    func() ocpp.Response { return new(ocpp16.GetLocalListVersionResponseJson) },
				RequestSchema:  "ocpp16/GetLocalListVersion.json",
				ResponseSchema: "ocpp16/GetLocalListVersionResponse.json",
				Handler:        GetLocalListVersionHandler{},
			},
			"SendLocalList": {
				NewRequest:     func() ocpp.Request { return new(ocpp16.SendLocalListJson) },
				NewResponse:    func() ocpp.Response { return new(ocpp16.SendLocalListResponseJson) },
				RequestSchema:  "ocpp16/SendLocalList.json",
				ResponseSchema: "ocpp16/SendLocalListResponse.json",
				Handler: SendLocalListResultHandler{
					LocalAuthListStore: engine,
				},
			},
			"ReserveNow": {
				NewRequest:     func() ocpp.Request { return new(ocpp16.ReserveNowJson) },
				NewResponse:    func() ocpp.Response { return new(ocpp16.ReserveNowResponseJson) },
				RequestSchema:  "ocpp16/ReserveNow.json",
				ResponseSchema: "ocpp16/ReserveNowResponse.json",
				Handler: ReserveNowHandler{
					ReservationStore: engine,
				},
			},
			"CancelReservation": {
				NewRequest:     func() ocpp.Request { return new(ocpp16.CancelReservationJson) },
				NewResponse:    func() ocpp.Response { return new(ocpp16.CancelReservationResponseJson) },
				RequestSchema:  "ocpp16/CancelReservation.json",
				ResponseSchema: "ocpp16/CancelReservationResponse.json",
				Handler: CancelReservationHandler{
					ReservationStore: engine,
				},
			},
			"DeleteCertificate": {
				NewRequest:     func() ocpp.Request { return new(ocpp16.DeleteCertificateJson) },
				NewResponse:    func() ocpp.Response { return new(ocpp16.DeleteCertificateResponseJson) },
				RequestSchema:  "ocpp16/DeleteCertificate.json",
				ResponseSchema: "ocpp16/DeleteCertificateResponse.json",
				Handler:        DeleteCertificateResultHandler{},
			},
			"GetInstalledCertificateIds": {
				NewRequest:     func() ocpp.Request { return new(ocpp16.GetInstalledCertificateIdsJson) },
				NewResponse:    func() ocpp.Response { return new(ocpp16.GetInstalledCertificateIdsResponseJson) },
				RequestSchema:  "ocpp16/GetInstalledCertificateIds.json",
				ResponseSchema: "ocpp16/GetInstalledCertificateIdsResponse.json",
				Handler:        GetInstalledCertificateIdsResultHandler{},
			},
			"GetLog": {
				NewRequest:     func() ocpp.Request { return new(ocpp16.GetLogJson) },
				NewResponse:    func() ocpp.Response { return new(ocpp16.GetLogResponseJson) },
				RequestSchema:  "ocpp16/GetLog.json",
				ResponseSchema: "ocpp16/GetLogResponse.json",
				Handler:        GetLogResultHandler{},
			},
		},
	}

	if commandEnqueuer != nil {
		// the native SignCertificate call of the security extension: its certificate goes
		// back in a CertificateSigned command, so it needs the command queue
		router.CallRoutes["SignCertificate"] = handlers.CallRoute{
			NewRequest:     func() ocpp.Request { return new(ocpp16.SignCertificateJson) },
			RequestSchema:  "ocpp16/SignCertificate.json",
			ResponseSchema: "ocpp16/SignCertificateResponse.json",
			Handler: SignCertificateHandler{
				Provider:    chargeStationCertProvider,
				Commands:    commandEnqueuer,
				Stations:    engine,
				OrgResolver: orgResolver,
			},
		}
	}

	return router
}

func NewCallMaker(e transport.Emitter) *handlers.OcppCallMaker {
	return &handlers.OcppCallMaker{
		Emitter:     e,
		OcppVersion: transport.OcppVersion16,
		Actions: map[reflect.Type]string{
			reflect.TypeOf(&ocpp16.ChangeConfigurationJson{}):        "ChangeConfiguration",
			reflect.TypeOf(&ocpp16.DataTransferJson{}):               "DataTransfer",
			reflect.TypeOf(&ocpp16.TriggerMessageJson{}):             "TriggerMessage",
			reflect.TypeOf(&ocpp16.RemoteStartTransactionJson{}):     "RemoteStartTransaction",
			reflect.TypeOf(&ocpp16.RemoteStopTransactionJson{}):      "RemoteStopTransaction",
			reflect.TypeOf(&ocpp16.ResetJson{}):                      "Reset",
			reflect.TypeOf(&ocpp16.UnlockConnectorJson{}):            "UnlockConnector",
			reflect.TypeOf(&ocpp16.ClearCacheJson{}):                 "ClearCache",
			reflect.TypeOf(&ocpp16.ChangeAvailabilityJson{}):         "ChangeAvailability",
			reflect.TypeOf(&ocpp16.GetConfigurationJson{}):           "GetConfiguration",
			reflect.TypeOf(&ocpp16.ExtendedTriggerMessageJson{}):     "ExtendedTriggerMessage",
			reflect.TypeOf(&ocpp16.SetChargingProfileJson{}):         "SetChargingProfile",
			reflect.TypeOf(&ocpp16.GetCompositeScheduleJson{}):       "GetCompositeSchedule",
			reflect.TypeOf(&ocpp16.ClearChargingProfileJson{}):       "ClearChargingProfile",
			reflect.TypeOf(&ocpp16.UpdateFirmwareJson{}):             "UpdateFirmware",
			reflect.TypeOf(&ocpp16.SignedUpdateFirmwareJson{}):       "SignedUpdateFirmware",
			reflect.TypeOf(&ocpp16.GetDiagnosticsJson{}):             "GetDiagnostics",
			reflect.TypeOf(&ocpp16.GetLocalListVersionJson{}):        "GetLocalListVersion",
			reflect.TypeOf(&ocpp16.SendLocalListJson{}):              "SendLocalList",
			reflect.TypeOf(&ocpp16.ReserveNowJson{}):                 "ReserveNow",
			reflect.TypeOf(&ocpp16.CancelReservationJson{}):          "CancelReservation",
			reflect.TypeOf(&ocpp16.DeleteCertificateJson{}):          "DeleteCertificate",
			reflect.TypeOf(&ocpp16.GetInstalledCertificateIdsJson{}): "GetInstalledCertificateIds",
			reflect.TypeOf(&ocpp16.GetLogJson{}):                     "GetLog",
			reflect.TypeOf(&ocpp16.CertificateSignedJson{}):          "CertificateSigned",
			reflect.TypeOf(&ocpp16.InstallCertificateJson{}):         "InstallCertificate",
		},
	}
}

type DataTransferAction struct {
	VendorId  string
	MessageId string
}

type DataTransferCallMaker struct {
	e       transport.Emitter
	actions map[reflect.Type]DataTransferAction
}

func NewDataTransferCallMaker(e transport.Emitter) *DataTransferCallMaker {
	return &DataTransferCallMaker{
		e: e,
		actions: map[reflect.Type]DataTransferAction{
			reflect.TypeOf(&ocpp201.CertificateSignedRequestJson{}): {
				VendorId:  "org.openchargealliance.iso15118pnc",
				MessageId: "CertificateSigned",
			},
			reflect.TypeOf(&ocpp201.InstallCertificateRequestJson{}): {
				VendorId:  "org.openchargealliance.iso15118pnc",
				MessageId: "InstallCertificate",
			},
			reflect.TypeOf(&ocpp201.TriggerMessageRequestJson{}): {
				VendorId:  "org.openchargealliance.iso15118pnc",
				MessageId: "TriggerMessage",
			},
		},
	}
}

func (d DataTransferCallMaker) Send(ctx context.Context, chargeStationId string, request ocpp.Request) error {
	dta, ok := d.actions[reflect.TypeOf(request)]
	if !ok {
		return fmt.Errorf("unknown request type: %T", request)
	}

	requestBytes, err := json.Marshal(request)
	if err != nil {
		return fmt.Errorf("marshaling request: %w", err)
	}
	requestBytesStr := string(requestBytes)

	dataTransferRequest := ocpp16.DataTransferJson{
		VendorId:  dta.VendorId,
		MessageId: &dta.MessageId,
		Data:      &requestBytesStr,
	}

	dataTransferBytes, err := json.Marshal(dataTransferRequest)
	if err != nil {
		return fmt.Errorf("marshaling data transfer request: %w", err)
	}

	msg := &transport.Message{
		MessageType:    transport.MessageTypeCall,
		MessageId:      uuid.New().String(),
		Action:         "DataTransfer",
		RequestPayload: dataTransferBytes,
	}

	return d.e.Emit(ctx, transport.OcppVersion16, chargeStationId, msg)
}
