// SPDX-License-Identifier: Apache-2.0

package ocpp201

import (
	"io/fs"
	"reflect"
	"time"

	"github.com/thoughtworks/maeve-csms/manager/events"
	"github.com/thoughtworks/maeve-csms/manager/handlers"
	"github.com/thoughtworks/maeve-csms/manager/ocpp"
	"github.com/thoughtworks/maeve-csms/manager/ocpp/ocpp201"
	"github.com/thoughtworks/maeve-csms/manager/rating"
	"github.com/thoughtworks/maeve-csms/manager/services"
	"github.com/thoughtworks/maeve-csms/manager/sessionrules"
	"github.com/thoughtworks/maeve-csms/manager/sessions"
	"github.com/thoughtworks/maeve-csms/manager/status"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/tariffdisplay"
	"github.com/thoughtworks/maeve-csms/manager/tariffs"
	"github.com/thoughtworks/maeve-csms/manager/tenancy"
	"github.com/thoughtworks/maeve-csms/manager/transport"
	"k8s.io/utils/clock"
)

// NewRouter returns the handler of the OCPP 2.0.1 messages. observer (may be nil) sees
// every CallResult and CallError first; when it also implements CommandKicker it is asked
// to send the next queued command of a station after each BootNotification that is not
// Rejected. tariffSelector (may be nil) selects the tariff
// that a new transaction is charged with. analyzer (may be nil) works out the idle time
// of a transaction that ends. sessionService (may be nil) works out what a transaction
// costs. statusRecorder (may be nil) stores the statuses that the connectors report, with
// their history; it is the recorder of the OCPP 1.6 router too. Without one the statuses
// are stored, and no history is kept and no event emitted. domainEvents (may be nil)
// emits the session events of the transactions and the station.pending event of a
// pending station. sessionRules (may be nil) applies the
// session rules to the tokens that the stations present and to the energy of the
// transactions that run. costUpdates (may be nil) sends the cost so far of the
// transactions to their stations. tariffDisplay (may be nil) gives the drivers the texts
// of the tariffs and the costs, and configures the TariffCostCtrlr of the stations after
// a boot and a base report. commandTracker (may be nil) follows the remote starts
// and stops of the transactions, the transfers of files that the stations report on
// (firmware updates and publications, log uploads) and the reports that they send in
// parts (charging profiles, customer information, display messages, ...). dataTransferCallRoutes and dataTransferResultRoutes
// (may be nil) are the routes of the DataTransfer messages and results by vendor id and
// message id: a station's DataTransfer of a vendor without a route is answered
// UnknownVendorId, the result of one is left alone. roaming (may be nil) authorizes the
// tokens of the eMSPs of multi-party OCPI.
func NewRouter(emitter transport.Emitter,
	clk clock.PassiveClock,
	engine store.Engine,
	orgResolver tenancy.StationOrgResolver,
	tenantConfig *tenancy.ConfigProvider,
	certValidationService services.CertificateValidationService,
	chargeStationCertProvider services.ChargeStationCertificateProvider,
	contractCertProvider services.ContractCertificateProvider,
	heartbeatInterval time.Duration,
	schemaFS fs.FS,
	observer handlers.CallOutcomeObserver,
	tariffSelector *tariffs.Selector,
	analyzer *rating.Analyzer,
	sessionService *sessions.Service,
	statusRecorder *status.Recorder,
	domainEvents events.Emitter,
	sessionRules *sessionrules.Evaluator,
	costUpdates *CostUpdates,
	baseReports *BaseReports,
	tariffDisplay *tariffdisplay.Service,
	commandTracker CommandTracker,
	dataTransferCallRoutes map[string]map[string]handlers.CallRoute,
	dataTransferResultRoutes map[string]map[string]handlers.CallResultRoute,
	roaming services.RoamingAuthorizer) transport.MessageHandler {

	if statusRecorder == nil {
		statusRecorder = &status.Recorder{Status: engine, Clock: clk, Events: events.NopEmitter{}, Tx: engine}
	}
	if domainEvents == nil {
		domainEvents = events.NopEmitter{}
	}
	// a nil evaluator is no checker at all, not a checker that is nil
	var ruleChecker services.SessionRuleChecker
	var energyChecker SessionEnergyChecker
	if sessionRules != nil {
		ruleChecker, energyChecker = sessionRules, sessionRules
	}
	commandKicker, _ := observer.(CommandKicker)
	var tariffSync TariffSync
	if tariffDisplay != nil {
		tariffSync = tariffDisplay
	}
	// the tokens of Authorize and of the transactions are authorised alike: an unknown
	// token is accepted where the station accepts any token, and the session rules apply
	tokenAuth := func() *services.OcppTokenAuthService {
		return &services.OcppTokenAuthService{
			Clock:         clk,
			TokenStore:    engine,
			OrgResolver:   orgResolver,
			Registry:      engine,
			AllowAnyToken: true,
			SessionRules:  ruleChecker,
			Roaming:       roaming,
		}
	}

	return &handlers.Router{
		Emitter:     emitter,
		SchemaFS:    schemaFS,
		OcppVersion: transport.OcppVersion201,
		Observer:    observer,
		CallRoutes: map[string]handlers.CallRoute{
			"Authorize": {
				NewRequest:     func() ocpp.Request { return new(ocpp201.AuthorizeRequestJson) },
				RequestSchema:  "ocpp201/AuthorizeRequest.json",
				ResponseSchema: "ocpp201/AuthorizeResponse.json",
				Handler: AuthorizeHandler{
					TokenAuthService:             tokenAuth(),
					CertificateValidationService: certValidationService,
					TariffDisplay:                tariffDisplay,
				},
			},
			"BootNotification": {
				NewRequest:     func() ocpp.Request { return new(ocpp201.BootNotificationRequestJson) },
				RequestSchema:  "ocpp201/BootNotificationRequest.json",
				ResponseSchema: "ocpp201/BootNotificationResponse.json",
				Handler: BootNotificationHandler{
					Clock:               clk,
					HeartbeatInterval:   int(heartbeatInterval.Seconds()),
					TenantConfig:        tenantConfig,
					RuntimeDetailsStore: engine,
					StatusStore:         engine,
					RegistryStore:       engine,
					Tx:                  engine,
					Events:              domainEvents,
					BaseReports:         baseReports,
					TariffSync:          tariffSync,
					CommandKicker:       commandKicker,
				},
			},
			"ClearedChargingLimit": {
				NewRequest:     func() ocpp.Request { return new(ocpp201.ClearedChargingLimitRequestJson) },
				RequestSchema:  "ocpp201/ClearedChargingLimitRequest.json",
				ResponseSchema: "ocpp201/ClearedChargingLimitResponse.json",
				Handler:        ClearedChargingLimitHandler{},
			},
			"NotifyChargingLimit": {
				NewRequest:     func() ocpp.Request { return new(ocpp201.NotifyChargingLimitRequestJson) },
				RequestSchema:  "ocpp201/NotifyChargingLimitRequest.json",
				ResponseSchema: "ocpp201/NotifyChargingLimitResponse.json",
				Handler:        NotifyChargingLimitHandler{},
			},
			"NotifyEVChargingNeeds": {
				NewRequest:     func() ocpp.Request { return new(ocpp201.NotifyEVChargingNeedsRequestJson) },
				RequestSchema:  "ocpp201/NotifyEVChargingNeedsRequest.json",
				ResponseSchema: "ocpp201/NotifyEVChargingNeedsResponse.json",
				Handler:        NotifyEVChargingNeedsHandler{},
			},
			"NotifyEVChargingSchedule": {
				NewRequest:     func() ocpp.Request { return new(ocpp201.NotifyEVChargingScheduleRequestJson) },
				RequestSchema:  "ocpp201/NotifyEVChargingScheduleRequest.json",
				ResponseSchema: "ocpp201/NotifyEVChargingScheduleResponse.json",
				Handler:        NotifyEVChargingScheduleHandler{},
			},
			"ReportChargingProfiles": {
				NewRequest:     func() ocpp.Request { return new(ocpp201.ReportChargingProfilesRequestJson) },
				RequestSchema:  "ocpp201/ReportChargingProfilesRequest.json",
				ResponseSchema: "ocpp201/ReportChargingProfilesResponse.json",
				Handler: ReportChargingProfilesHandler{
					Store:          engine,
					CommandTracker: commandTracker,
				},
			},
			"FirmwareStatusNotification": {
				NewRequest:     func() ocpp.Request { return new(ocpp201.FirmwareStatusNotificationRequestJson) },
				RequestSchema:  "ocpp201/FirmwareStatusNotificationRequest.json",
				ResponseSchema: "ocpp201/FirmwareStatusNotificationResponse.json",
				Handler:        FirmwareStatusNotificationHandler{Store: engine, CommandTracker: commandTracker},
			},
			"GetCertificateStatus": {
				NewRequest:     func() ocpp.Request { return new(ocpp201.GetCertificateStatusRequestJson) },
				RequestSchema:  "ocpp201/GetCertificateStatusRequest.json",
				ResponseSchema: "ocpp201/GetCertificateStatusResponse.json",
				Handler: GetCertificateStatusHandler{
					CertificateValidationService: certValidationService,
				},
			},
			"Get15118EVCertificate": {
				NewRequest:     func() ocpp.Request { return new(ocpp201.Get15118EVCertificateRequestJson) },
				RequestSchema:  "ocpp201/Get15118EVCertificateRequest.json",
				ResponseSchema: "ocpp201/Get15118EVCertificateResponse.json",
				Handler: Get15118EvCertificateHandler{
					ContractCertificateProvider: contractCertProvider,
				},
			},
			"Heartbeat": {
				NewRequest:     func() ocpp.Request { return new(ocpp201.HeartbeatRequestJson) },
				RequestSchema:  "ocpp201/HeartbeatRequest.json",
				ResponseSchema: "ocpp201/HeartbeatResponse.json",
				Handler: HeartbeatHandler{
					Clock:       clk,
					StatusStore: engine,
				},
			},
			"LogStatusNotification": {
				NewRequest:     func() ocpp.Request { return new(ocpp201.LogStatusNotificationRequestJson) },
				RequestSchema:  "ocpp201/LogStatusNotificationRequest.json",
				ResponseSchema: "ocpp201/LogStatusNotificationResponse.json",
				Handler:        LogStatusNotificationHandler{Store: engine, CommandTracker: commandTracker},
			},
			"MeterValues": {
				NewRequest:     func() ocpp.Request { return new(ocpp201.MeterValuesRequestJson) },
				RequestSchema:  "ocpp201/MeterValuesRequest.json",
				ResponseSchema: "ocpp201/MeterValuesResponse.json",
				Handler:        MeterValuesHandler{Store: engine, Transactions: engine},
			},
			"PublishFirmwareStatusNotification": {
				NewRequest:     func() ocpp.Request { return new(ocpp201.PublishFirmwareStatusNotificationRequestJson) },
				RequestSchema:  "ocpp201/PublishFirmwareStatusNotificationRequest.json",
				ResponseSchema: "ocpp201/PublishFirmwareStatusNotificationResponse.json",
				Handler:        PublishFirmwareStatusNotificationHandler{Store: engine, CommandTracker: commandTracker},
			},
			"NotifyReport": {
				NewRequest:     func() ocpp.Request { return new(ocpp201.NotifyReportRequestJson) },
				RequestSchema:  "ocpp201/NotifyReportRequest.json",
				ResponseSchema: "ocpp201/NotifyReportResponse.json",
				Handler: NotifyReportHandler{
					Store:          engine,
					Orgs:           orgResolver,
					Clock:          clk,
					CommandTracker: commandTracker,
					TariffSync:     tariffSync,
				},
			},
			"StatusNotification": {
				NewRequest:     func() ocpp.Request { return new(ocpp201.StatusNotificationRequestJson) },
				RequestSchema:  "ocpp201/StatusNotificationRequest.json",
				ResponseSchema: "ocpp201/StatusNotificationResponse.json",
				Handler: StatusNotificationHandler{
					Recorder: statusRecorder,
				},
			},
			"SignCertificate": {
				NewRequest:     func() ocpp.Request { return new(ocpp201.SignCertificateRequestJson) },
				RequestSchema:  "ocpp201/SignCertificateRequest.json",
				ResponseSchema: "ocpp201/SignCertificateResponse.json",
				Handler: SignCertificateHandler{
					ChargeStationCertificateProvider: chargeStationCertProvider,
					Store:                            engine,
				},
			},
			"SecurityEventNotification": {
				NewRequest:     func() ocpp.Request { return new(ocpp201.SecurityEventNotificationRequestJson) },
				RequestSchema:  "ocpp201/SecurityEventNotificationRequest.json",
				ResponseSchema: "ocpp201/SecurityEventNotificationResponse.json",
				Handler: SecurityEventNotificationHandler{
					Clock:      clk,
					EventStore: engine,
				},
			},
			"DataTransfer": {
				NewRequest:     func() ocpp.Request { return new(ocpp201.DataTransferRequestJson) },
				RequestSchema:  "ocpp201/DataTransferRequest.json",
				ResponseSchema: "ocpp201/DataTransferResponse.json",
				Handler: DataTransferHandler{
					CallRoutes: dataTransferCallRoutes,
					SchemaFS:   schemaFS,
				},
			},
			"NotifyEvent": {
				NewRequest:     func() ocpp.Request { return new(ocpp201.NotifyEventRequestJson) },
				RequestSchema:  "ocpp201/NotifyEventRequest.json",
				ResponseSchema: "ocpp201/NotifyEventResponse.json",
				Handler: NotifyEventHandler{
					Events:     engine,
					Monitoring: engine,
					Clock:      clk,
				},
			},
			"NotifyCustomerInformation": {
				NewRequest:     func() ocpp.Request { return new(ocpp201.NotifyCustomerInformationRequestJson) },
				RequestSchema:  "ocpp201/NotifyCustomerInformationRequest.json",
				ResponseSchema: "ocpp201/NotifyCustomerInformationResponse.json",
				Handler: NotifyCustomerInformationHandler{
					CommandTracker: commandTracker,
				},
			},
			"NotifyDisplayMessages": {
				NewRequest:     func() ocpp.Request { return new(ocpp201.NotifyDisplayMessagesRequestJson) },
				RequestSchema:  "ocpp201/NotifyDisplayMessagesRequest.json",
				ResponseSchema: "ocpp201/NotifyDisplayMessagesResponse.json",
				Handler: NotifyDisplayMessagesHandler{
					Store:          engine,
					Commands:       engine,
					CommandTracker: commandTracker,
				},
			},
			"NotifyMonitoringReport": {
				NewRequest:     func() ocpp.Request { return new(ocpp201.NotifyMonitoringReportRequestJson) },
				RequestSchema:  "ocpp201/NotifyMonitoringReportRequest.json",
				ResponseSchema: "ocpp201/NotifyMonitoringReportResponse.json",
				Handler: NotifyMonitoringReportHandler{
					Monitoring:     engine,
					Reports:        engine,
					Clock:          clk,
					CommandTracker: commandTracker,
				},
			},
			"ReservationStatusUpdate": {
				NewRequest:     func() ocpp.Request { return new(ocpp201.ReservationStatusUpdateRequestJson) },
				RequestSchema:  "ocpp201/ReservationStatusUpdateRequest.json",
				ResponseSchema: "ocpp201/ReservationStatusUpdateResponse.json",
				Handler: ReservationStatusUpdateHandler{
					ReservationStore: engine,
				},
			},
			"TransactionEvent": {
				NewRequest:     func() ocpp.Request { return new(ocpp201.TransactionEventRequestJson) },
				RequestSchema:  "ocpp201/TransactionEventRequest.json",
				ResponseSchema: "ocpp201/TransactionEventResponse.json",
				Handler: TransactionEventHandler{
					Store:            engine,
					TokenAuthService: tokenAuth(),
					Sessions:         sessionService,
					TariffSelector:   tariffSelector,
					OrgResolver:      orgResolver,
					Clock:            clk,
					Analyzer:         analyzer,
					Events:           domainEvents,
					CostUpdates:      costUpdates,
					SessionRules:     energyChecker,
					CommandTracker:   commandTracker,
					TariffDisplay:    tariffDisplay,
					Roaming:          roaming,
				},
			},
		},
		CallResultRoutes: map[string]handlers.CallResultRoute{
			"ClearChargingProfile": {
				NewRequest:     func() ocpp.Request { return new(ocpp201.ClearChargingProfileRequestJson) },
				NewResponse:    func() ocpp.Response { return new(ocpp201.ClearChargingProfileResponseJson) },
				RequestSchema:  "ocpp201/ClearChargingProfileRequest.json",
				ResponseSchema: "ocpp201/ClearChargingProfileResponse.json",
				Handler: ClearChargingProfileResultHandler{
					Store: engine,
				},
			},
			"CostUpdated": {
				NewRequest:     func() ocpp.Request { return new(ocpp201.CostUpdatedRequestJson) },
				NewResponse:    func() ocpp.Response { return new(ocpp201.CostUpdatedResponseJson) },
				RequestSchema:  "ocpp201/CostUpdatedRequest.json",
				ResponseSchema: "ocpp201/CostUpdatedResponse.json",
				Handler: CostUpdatedResultHandler{
					Store: engine,
				},
			},
			"CustomerInformation": {
				NewRequest:     func() ocpp.Request { return new(ocpp201.CustomerInformationRequestJson) },
				NewResponse:    func() ocpp.Response { return new(ocpp201.CustomerInformationResponseJson) },
				RequestSchema:  "ocpp201/CustomerInformationRequest.json",
				ResponseSchema: "ocpp201/CustomerInformationResponse.json",
				Handler:        CustomerInformationResultHandler{},
			},
			"CertificateSigned": {
				NewRequest:     func() ocpp.Request { return new(ocpp201.CertificateSignedRequestJson) },
				NewResponse:    func() ocpp.Response { return new(ocpp201.CertificateSignedResponseJson) },
				RequestSchema:  "ocpp201/CertificateSignedRequest.json",
				ResponseSchema: "ocpp201/CertificateSignedResponse.json",
				Handler: CertificateSignedResultHandler{
					Store: engine,
				},
			},
			"CancelReservation": {
				NewRequest:     func() ocpp.Request { return new(ocpp201.CancelReservationRequestJson) },
				NewResponse:    func() ocpp.Response { return new(ocpp201.CancelReservationResponseJson) },
				RequestSchema:  "ocpp201/CancelReservationRequest.json",
				ResponseSchema: "ocpp201/CancelReservationResponse.json",
				Handler: CancelReservationResultHandler{
					ReservationStore: engine,
				},
			},
			"ChangeAvailability": {
				NewRequest:     func() ocpp.Request { return new(ocpp201.ChangeAvailabilityRequestJson) },
				NewResponse:    func() ocpp.Response { return new(ocpp201.ChangeAvailabilityResponseJson) },
				RequestSchema:  "ocpp201/ChangeAvailabilityRequest.json",
				ResponseSchema: "ocpp201/ChangeAvailabilityResponse.json",
				Handler:        ChangeAvailabilityResultHandler{},
			},
			"ClearCache": {
				NewRequest:     func() ocpp.Request { return new(ocpp201.ClearCacheRequestJson) },
				NewResponse:    func() ocpp.Response { return new(ocpp201.ClearCacheResponseJson) },
				RequestSchema:  "ocpp201/ClearCacheRequest.json",
				ResponseSchema: "ocpp201/ClearCacheResponse.json",
				Handler:        ClearCacheResultHandler{},
			},
			"ClearDisplayMessage": {
				NewRequest:     func() ocpp.Request { return new(ocpp201.ClearDisplayMessageRequestJson) },
				NewResponse:    func() ocpp.Response { return new(ocpp201.ClearDisplayMessageResponseJson) },
				RequestSchema:  "ocpp201/ClearDisplayMessageRequest.json",
				ResponseSchema: "ocpp201/ClearDisplayMessageResponse.json",
				Handler:        ClearDisplayMessageResultHandler{Store: engine},
				ErrorHandler:   ClearDisplayMessageResultHandler{Store: engine},
			},
			"ClearVariableMonitoring": {
				NewRequest:     func() ocpp.Request { return new(ocpp201.ClearVariableMonitoringRequestJson) },
				NewResponse:    func() ocpp.Response { return new(ocpp201.ClearVariableMonitoringResponseJson) },
				RequestSchema:  "ocpp201/ClearVariableMonitoringRequest.json",
				ResponseSchema: "ocpp201/ClearVariableMonitoringResponse.json",
				Handler:        ClearVariableMonitoringResultHandler{Store: engine},
			},
			"DataTransfer": {
				NewRequest:     func() ocpp.Request { return new(ocpp201.DataTransferRequestJson) },
				NewResponse:    func() ocpp.Response { return new(ocpp201.DataTransferResponseJson) },
				RequestSchema:  "ocpp201/DataTransferRequest.json",
				ResponseSchema: "ocpp201/DataTransferResponse.json",
				Handler: DataTransferResultHandler{
					SchemaFS:         schemaFS,
					CallResultRoutes: dataTransferResultRoutes,
				},
			},
			"DeleteCertificate": {
				NewRequest:     func() ocpp.Request { return new(ocpp201.DeleteCertificateRequestJson) },
				NewResponse:    func() ocpp.Response { return new(ocpp201.DeleteCertificateResponseJson) },
				RequestSchema:  "ocpp201/DeleteCertificateRequest.json",
				ResponseSchema: "ocpp201/DeleteCertificateResponse.json",
				Handler:        DeleteCertificateResultHandler{Store: engine, Orgs: orgResolver},
			},
			"GetBaseReport": {
				NewRequest:     func() ocpp.Request { return new(ocpp201.GetBaseReportRequestJson) },
				NewResponse:    func() ocpp.Response { return new(ocpp201.GetBaseReportResponseJson) },
				RequestSchema:  "ocpp201/GetBaseReportRequest.json",
				ResponseSchema: "ocpp201/GetBaseReportResponse.json",
				Handler:        GetBaseReportResultHandler{Store: engine, Orgs: orgResolver, Clock: clk},
			},
			"GetInstalledCertificateIds": {
				NewRequest:     func() ocpp.Request { return new(ocpp201.GetInstalledCertificateIdsRequestJson) },
				NewResponse:    func() ocpp.Response { return new(ocpp201.GetInstalledCertificateIdsResponseJson) },
				RequestSchema:  "ocpp201/GetInstalledCertificateIdsRequest.json",
				ResponseSchema: "ocpp201/GetInstalledCertificateIdsResponse.json",
				Handler:        GetInstalledCertificateIdsResultHandler{Store: engine},
			},
			"GetChargingProfiles": {
				NewRequest:     func() ocpp.Request { return new(ocpp201.GetChargingProfilesRequestJson) },
				NewResponse:    func() ocpp.Response { return new(ocpp201.GetChargingProfilesResponseJson) },
				RequestSchema:  "ocpp201/GetChargingProfilesRequest.json",
				ResponseSchema: "ocpp201/GetChargingProfilesResponse.json",
				Handler:        GetChargingProfilesResultHandler{},
			},
			"GetCompositeSchedule": {
				NewRequest:     func() ocpp.Request { return new(ocpp201.GetCompositeScheduleRequestJson) },
				NewResponse:    func() ocpp.Response { return new(ocpp201.GetCompositeScheduleResponseJson) },
				RequestSchema:  "ocpp201/GetCompositeScheduleRequest.json",
				ResponseSchema: "ocpp201/GetCompositeScheduleResponse.json",
				Handler:        GetCompositeScheduleResultHandler{},
			},
			"GetDisplayMessages": {
				NewRequest:     func() ocpp.Request { return new(ocpp201.GetDisplayMessagesRequestJson) },
				NewResponse:    func() ocpp.Response { return new(ocpp201.GetDisplayMessagesResponseJson) },
				RequestSchema:  "ocpp201/GetDisplayMessagesRequest.json",
				ResponseSchema: "ocpp201/GetDisplayMessagesResponse.json",
				Handler:        GetDisplayMessagesResultHandler{Store: engine},
			},
			"GetLog": {
				NewRequest:     func() ocpp.Request { return new(ocpp201.GetLogRequestJson) },
				NewResponse:    func() ocpp.Response { return new(ocpp201.GetLogResponseJson) },
				RequestSchema:  "ocpp201/GetLogRequest.json",
				ResponseSchema: "ocpp201/GetLogResponse.json",
				Handler:        GetLogResultHandler{Store: engine},
			},
			"GetMonitoringReport": {
				NewRequest:     func() ocpp.Request { return new(ocpp201.GetMonitoringReportRequestJson) },
				NewResponse:    func() ocpp.Response { return new(ocpp201.GetMonitoringReportResponseJson) },
				RequestSchema:  "ocpp201/GetMonitoringReportRequest.json",
				ResponseSchema: "ocpp201/GetMonitoringReportResponse.json",
				Handler:        GetMonitoringReportResultHandler{},
			},
			"GetLocalListVersion": {
				NewRequest:     func() ocpp.Request { return new(ocpp201.GetLocalListVersionRequestJson) },
				NewResponse:    func() ocpp.Response { return new(ocpp201.GetLocalListVersionResponseJson) },
				RequestSchema:  "ocpp201/GetLocalListVersionRequest.json",
				ResponseSchema: "ocpp201/GetLocalListVersionResponse.json",
				Handler: GetLocalListVersionResultHandler{
					Store: engine,
				},
			},
			"GetReport": {
				NewRequest:     func() ocpp.Request { return new(ocpp201.GetReportRequestJson) },
				NewResponse:    func() ocpp.Response { return new(ocpp201.GetReportResponseJson) },
				RequestSchema:  "ocpp201/GetReportRequest.json",
				ResponseSchema: "ocpp201/GetReportResponse.json",
				Handler:        GetReportResultHandler{Store: engine, Orgs: orgResolver, Clock: clk},
			},
			"GetTransactionStatus": {
				NewRequest:     func() ocpp.Request { return new(ocpp201.GetTransactionStatusRequestJson) },
				NewResponse:    func() ocpp.Response { return new(ocpp201.GetTransactionStatusResponseJson) },
				RequestSchema:  "ocpp201/GetTransactionStatusRequest.json",
				ResponseSchema: "ocpp201/GetTransactionStatusResponse.json",
				Handler:        GetTransactionStatusResultHandler{},
			},
			"GetVariables": {
				NewRequest:     func() ocpp.Request { return new(ocpp201.GetVariablesRequestJson) },
				NewResponse:    func() ocpp.Response { return new(ocpp201.GetVariablesResponseJson) },
				RequestSchema:  "ocpp201/GetVariablesRequest.json",
				ResponseSchema: "ocpp201/GetVariablesResponse.json",
				Handler:        GetVariablesResultHandler{Store: engine, Orgs: orgResolver},
			},
			"InstallCertificate": {
				NewRequest:     func() ocpp.Request { return new(ocpp201.InstallCertificateRequestJson) },
				NewResponse:    func() ocpp.Response { return new(ocpp201.InstallCertificateResponseJson) },
				RequestSchema:  "ocpp201/InstallCertificateRequest.json",
				ResponseSchema: "ocpp201/InstallCertificateResponse.json",
				Handler: InstallCertificateResultHandler{
					Store: engine,
				},
			},
			"PublishFirmware": {
				NewRequest:     func() ocpp.Request { return new(ocpp201.PublishFirmwareRequestJson) },
				NewResponse:    func() ocpp.Response { return new(ocpp201.PublishFirmwareResponseJson) },
				RequestSchema:  "ocpp201/PublishFirmwareRequest.json",
				ResponseSchema: "ocpp201/PublishFirmwareResponse.json",
				Handler:        PublishFirmwareResultHandler{Store: engine},
			},
			"RequestStartTransaction": {
				NewRequest:     func() ocpp.Request { return new(ocpp201.RequestStartTransactionRequestJson) },
				NewResponse:    func() ocpp.Response { return new(ocpp201.RequestStartTransactionResponseJson) },
				RequestSchema:  "ocpp201/RequestStartTransactionRequest.json",
				ResponseSchema: "ocpp201/RequestStartTransactionResponse.json",
				Handler:        RequestStartTransactionResultHandler{},
			},
			"RequestStopTransaction": {
				NewRequest:     func() ocpp.Request { return new(ocpp201.RequestStopTransactionRequestJson) },
				NewResponse:    func() ocpp.Response { return new(ocpp201.RequestStopTransactionResponseJson) },
				RequestSchema:  "ocpp201/RequestStopTransactionRequest.json",
				ResponseSchema: "ocpp201/RequestStopTransactionResponse.json",
				Handler:        RequestStopTransactionResultHandler{},
			},
			"ReserveNow": {
				NewRequest:     func() ocpp.Request { return new(ocpp201.ReserveNowRequestJson) },
				NewResponse:    func() ocpp.Response { return new(ocpp201.ReserveNowResponseJson) },
				RequestSchema:  "ocpp201/ReserveNowRequest.json",
				ResponseSchema: "ocpp201/ReserveNowResponse.json",
				Handler: ReserveNowResultHandler{
					ReservationStore: engine,
				},
			},
			"Reset": {
				NewRequest:     func() ocpp.Request { return new(ocpp201.ResetRequestJson) },
				NewResponse:    func() ocpp.Response { return new(ocpp201.ResetResponseJson) },
				RequestSchema:  "ocpp201/ResetRequest.json",
				ResponseSchema: "ocpp201/ResetResponse.json",
				Handler:        ResetResultHandler{},
			},
			"SendLocalList": {
				NewRequest:     func() ocpp.Request { return new(ocpp201.SendLocalListRequestJson) },
				NewResponse:    func() ocpp.Response { return new(ocpp201.SendLocalListResponseJson) },
				RequestSchema:  "ocpp201/SendLocalListRequest.json",
				ResponseSchema: "ocpp201/SendLocalListResponse.json",
				Handler: SendLocalListResultHandler{
					Store: engine,
				},
			},
			"SetChargingProfile": {
				NewRequest:     func() ocpp.Request { return new(ocpp201.SetChargingProfileRequestJson) },
				NewResponse:    func() ocpp.Response { return new(ocpp201.SetChargingProfileResponseJson) },
				RequestSchema:  "ocpp201/SetChargingProfileRequest.json",
				ResponseSchema: "ocpp201/SetChargingProfileResponse.json",
				Handler: SetChargingProfileResultHandler{
					Store: engine,
				},
			},
			"SetNetworkProfile": {
				NewRequest:     func() ocpp.Request { return new(ocpp201.SetNetworkProfileRequestJson) },
				NewResponse:    func() ocpp.Response { return new(ocpp201.SetNetworkProfileResponseJson) },
				RequestSchema:  "ocpp201/SetNetworkProfileRequest.json",
				ResponseSchema: "ocpp201/SetNetworkProfileResponse.json",
				Handler:        SetNetworkProfileResultHandler{},
			},
			"SetDisplayMessage": {
				NewRequest:     func() ocpp.Request { return new(ocpp201.SetDisplayMessageRequestJson) },
				NewResponse:    func() ocpp.Response { return new(ocpp201.SetDisplayMessageResponseJson) },
				RequestSchema:  "ocpp201/SetDisplayMessageRequest.json",
				ResponseSchema: "ocpp201/SetDisplayMessageResponse.json",
				Handler:        SetDisplayMessageResultHandler{Store: engine},
			},
			"SetMonitoringBase": {
				NewRequest:     func() ocpp.Request { return new(ocpp201.SetMonitoringBaseRequestJson) },
				NewResponse:    func() ocpp.Response { return new(ocpp201.SetMonitoringBaseResponseJson) },
				RequestSchema:  "ocpp201/SetMonitoringBaseRequest.json",
				ResponseSchema: "ocpp201/SetMonitoringBaseResponse.json",
				Handler:        SetMonitoringBaseResultHandler{},
			},
			"SetMonitoringLevel": {
				NewRequest:     func() ocpp.Request { return new(ocpp201.SetMonitoringLevelRequestJson) },
				NewResponse:    func() ocpp.Response { return new(ocpp201.SetMonitoringLevelResponseJson) },
				RequestSchema:  "ocpp201/SetMonitoringLevelRequest.json",
				ResponseSchema: "ocpp201/SetMonitoringLevelResponse.json",
				Handler:        SetMonitoringLevelResultHandler{},
			},
			"SetVariableMonitoring": {
				NewRequest:     func() ocpp.Request { return new(ocpp201.SetVariableMonitoringRequestJson) },
				NewResponse:    func() ocpp.Response { return new(ocpp201.SetVariableMonitoringResponseJson) },
				RequestSchema:  "ocpp201/SetVariableMonitoringRequest.json",
				ResponseSchema: "ocpp201/SetVariableMonitoringResponse.json",
				Handler:        SetVariableMonitoringResultHandler{Store: engine},
			},
			"SetVariables": {
				NewRequest:     func() ocpp.Request { return new(ocpp201.SetVariablesRequestJson) },
				NewResponse:    func() ocpp.Response { return new(ocpp201.SetVariablesResponseJson) },
				RequestSchema:  "ocpp201/SetVariablesRequest.json",
				ResponseSchema: "ocpp201/SetVariablesResponse.json",
				Handler: SetVariablesResultHandler{
					Store: engine,
					Orgs:  orgResolver,
				},
			},
			"TriggerMessage": {
				NewRequest:     func() ocpp.Request { return new(ocpp201.TriggerMessageRequestJson) },
				NewResponse:    func() ocpp.Response { return new(ocpp201.TriggerMessageResponseJson) },
				RequestSchema:  "ocpp201/TriggerMessageRequest.json",
				ResponseSchema: "ocpp201/TriggerMessageResponse.json",
				Handler: TriggerMessageResultHandler{
					Store: engine,
				},
			},
			"UnlockConnector": {
				NewRequest:     func() ocpp.Request { return new(ocpp201.UnlockConnectorRequestJson) },
				NewResponse:    func() ocpp.Response { return new(ocpp201.UnlockConnectorResponseJson) },
				RequestSchema:  "ocpp201/UnlockConnectorRequest.json",
				ResponseSchema: "ocpp201/UnlockConnectorResponse.json",
				Handler:        UnlockConnectorResultHandler{},
			},
			"UnpublishFirmware": {
				NewRequest:     func() ocpp.Request { return new(ocpp201.UnpublishFirmwareRequestJson) },
				NewResponse:    func() ocpp.Response { return new(ocpp201.UnpublishFirmwareResponseJson) },
				RequestSchema:  "ocpp201/UnpublishFirmwareRequest.json",
				ResponseSchema: "ocpp201/UnpublishFirmwareResponse.json",
				Handler:        UnpublishFirmwareResultHandler{Store: engine},
			},
			"UpdateFirmware": {
				NewRequest:     func() ocpp.Request { return new(ocpp201.UpdateFirmwareRequestJson) },
				NewResponse:    func() ocpp.Response { return new(ocpp201.UpdateFirmwareResponseJson) },
				RequestSchema:  "ocpp201/UpdateFirmwareRequest.json",
				ResponseSchema: "ocpp201/UpdateFirmwareResponse.json",
				Handler:        UpdateFirmwareResultHandler{Store: engine},
			},
		},
	}
}

func NewCallMaker(e transport.Emitter) *handlers.OcppCallMaker {
	return &handlers.OcppCallMaker{
		Emitter:     e,
		OcppVersion: transport.OcppVersion201,
		Actions: map[reflect.Type]string{
			reflect.TypeOf(&ocpp201.CancelReservationRequestJson{}):          "CancelReservation",
			reflect.TypeOf(&ocpp201.CertificateSignedRequestJson{}):          "CertificateSigned",
			reflect.TypeOf(&ocpp201.ChangeAvailabilityRequestJson{}):         "ChangeAvailability",
			reflect.TypeOf(&ocpp201.ClearCacheRequestJson{}):                 "ClearCache",
			reflect.TypeOf(&ocpp201.ClearChargingProfileRequestJson{}):       "ClearChargingProfile",
			reflect.TypeOf(&ocpp201.ClearDisplayMessageRequestJson{}):        "ClearDisplayMessage",
			reflect.TypeOf(&ocpp201.ClearVariableMonitoringRequestJson{}):    "ClearVariableMonitoring",
			reflect.TypeOf(&ocpp201.CostUpdatedRequestJson{}):                "CostUpdated",
			reflect.TypeOf(&ocpp201.CustomerInformationRequestJson{}):        "CustomerInformation",
			reflect.TypeOf(&ocpp201.DataTransferRequestJson{}):               "DataTransfer",
			reflect.TypeOf(&ocpp201.DeleteCertificateRequestJson{}):          "DeleteCertificate",
			reflect.TypeOf(&ocpp201.GetBaseReportRequestJson{}):              "GetBaseReport",
			reflect.TypeOf(&ocpp201.GetChargingProfilesRequestJson{}):        "GetChargingProfiles",
			reflect.TypeOf(&ocpp201.GetCompositeScheduleRequestJson{}):       "GetCompositeSchedule",
			reflect.TypeOf(&ocpp201.GetDisplayMessagesRequestJson{}):         "GetDisplayMessages",
			reflect.TypeOf(&ocpp201.GetInstalledCertificateIdsRequestJson{}): "GetInstalledCertificateIds",
			reflect.TypeOf(&ocpp201.GetLocalListVersionRequestJson{}):        "GetLocalListVersion",
			reflect.TypeOf(&ocpp201.GetLogRequestJson{}):                     "GetLog",
			reflect.TypeOf(&ocpp201.GetMonitoringReportRequestJson{}):        "GetMonitoringReport",
			reflect.TypeOf(&ocpp201.GetReportRequestJson{}):                  "GetReport",
			reflect.TypeOf(&ocpp201.GetTransactionStatusRequestJson{}):       "GetTransactionStatus",
			reflect.TypeOf(&ocpp201.GetVariablesRequestJson{}):               "GetVariables",
			reflect.TypeOf(&ocpp201.InstallCertificateRequestJson{}):         "InstallCertificate",
			reflect.TypeOf(&ocpp201.PublishFirmwareRequestJson{}):            "PublishFirmware",
			reflect.TypeOf(&ocpp201.RequestStartTransactionRequestJson{}):    "RequestStartTransaction",
			reflect.TypeOf(&ocpp201.RequestStopTransactionRequestJson{}):     "RequestStopTransaction",
			reflect.TypeOf(&ocpp201.ReserveNowRequestJson{}):                 "ReserveNow",
			reflect.TypeOf(&ocpp201.ResetRequestJson{}):                      "Reset",
			reflect.TypeOf(&ocpp201.SendLocalListRequestJson{}):              "SendLocalList",
			reflect.TypeOf(&ocpp201.SetChargingProfileRequestJson{}):         "SetChargingProfile",
			reflect.TypeOf(&ocpp201.SetDisplayMessageRequestJson{}):          "SetDisplayMessage",
			reflect.TypeOf(&ocpp201.SetMonitoringBaseRequestJson{}):          "SetMonitoringBase",
			reflect.TypeOf(&ocpp201.SetMonitoringLevelRequestJson{}):         "SetMonitoringLevel",
			reflect.TypeOf(&ocpp201.SetNetworkProfileRequestJson{}):          "SetNetworkProfile",
			reflect.TypeOf(&ocpp201.SetVariableMonitoringRequestJson{}):      "SetVariableMonitoring",
			reflect.TypeOf(&ocpp201.SetVariablesRequestJson{}):               "SetVariables",
			reflect.TypeOf(&ocpp201.TriggerMessageRequestJson{}):             "TriggerMessage",
			reflect.TypeOf(&ocpp201.UnlockConnectorRequestJson{}):            "UnlockConnector",
			reflect.TypeOf(&ocpp201.UnpublishFirmwareRequestJson{}):          "UnpublishFirmware",
			reflect.TypeOf(&ocpp201.UpdateFirmwareRequestJson{}):             "UpdateFirmware",
		},
	}
}
