// SPDX-License-Identifier: Apache-2.0

package events_test

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/thoughtworks/maeve-csms/manager/events"
	"github.com/thoughtworks/maeve-csms/manager/money"
	"github.com/thoughtworks/maeve-csms/manager/store/inmemory"
	clocktest "k8s.io/utils/clock/testing"
)

func ptr[T any](v T) *T {
	return &v
}

var payloadTime = time.Date(2026, 11, 27, 10, 30, 0, 0, time.UTC)

// The field names of the payloads are the contract with the consumers.
func TestPayloadFieldNames(t *testing.T) {
	for name, tc := range map[string]struct {
		payload any
		want    string
	}{
		"station.registered": {
			payload: events.StationRegisteredData{StationKey: "k7f2.CP001", StationId: "CP001", SecurityProfile: 2},
			want:    `{"station_key":"k7f2.CP001","station_id":"CP001","security_profile":2}`,
		},
		"station.connected": {
			payload: events.StationConnectedData{StationKey: "k7f2.CP001", StationId: "CP001", OcppVersion: "ocpp1.6",
				ConnectionId: "c1", ConnectedAt: payloadTime},
			want: `{"station_key":"k7f2.CP001","station_id":"CP001","ocpp_version":"ocpp1.6","connection_id":"c1",` +
				`"connected_at":"2026-11-27T10:30:00Z"}`,
		},
		"station.disconnected": {
			payload: events.StationDisconnectedData{StationKey: "k7f2.CP001", StationId: "CP001", ConnectionId: "c1",
				DisconnectedAt: payloadTime, Reason: "ping_timeout", CloseCode: 1008},
			want: `{"station_key":"k7f2.CP001","station_id":"CP001","connection_id":"c1",` +
				`"disconnected_at":"2026-11-27T10:30:00Z","reason":"ping_timeout","close_code":1008}`,
		},
		"station.disconnected without connection": {
			payload: events.StationDisconnectedData{StationKey: "k7f2.CP001", StationId: "CP001", DisconnectedAt: payloadTime, Reason: "stale"},
			want:    `{"station_key":"k7f2.CP001","station_id":"CP001","disconnected_at":"2026-11-27T10:30:00Z","reason":"stale"}`,
		},
		"connector.status_changed": {
			payload: events.ConnectorStatusChangedData{StationKey: "k7f2.CP001", StationId: "CP001", EvseId: 1, ConnectorId: 1,
				Status: "Charging", PreviousStatus: "Preparing", ErrorCode: "NoError", Info: ptr("i"), VendorId: ptr("v"),
				VendorErrorCode: ptr("e"), Timestamp: payloadTime},
			want: `{"station_key":"k7f2.CP001","station_id":"CP001","evse_id":1,"connector_id":1,"status":"Charging",` +
				`"previous_status":"Preparing","error_code":"NoError","info":"i","vendor_id":"v","vendor_error_code":"e",` +
				`"timestamp":"2026-11-27T10:30:00Z"}`,
		},
		"connector.status_changed first status": {
			payload: events.ConnectorStatusChangedData{StationKey: "k7f2.CP001", StationId: "CP001",
				Status: "Available", ErrorCode: "NoError", Timestamp: payloadTime},
			want: `{"station_key":"k7f2.CP001","station_id":"CP001","evse_id":0,"connector_id":0,"status":"Available",` +
				`"error_code":"NoError","timestamp":"2026-11-27T10:30:00Z"}`,
		},
		"session.started": {
			payload: events.SessionStartedData{StationKey: "k7f2.CP001", StationId: "CP001", TransactionId: "tx",
				OcppTransactionId: "17", OcppVersion: "ocpp1.6", EvseId: ptr(1), ConnectorId: ptr(1), IdToken: "TAG",
				TokenType: "ISO14443", IdTokenGroup: ptr("G"), AuthStatus: "Accepted", StartedAt: payloadTime,
				MeterStartWh: ptr(int64(100)), ReservationId: ptr(7),
				TariffId: ptr("0193b2c5-0000-7000-8000-000000000021"), TariffVersion: ptr(3), TariffSource: ptr("connector")},
			want: `{"station_key":"k7f2.CP001","station_id":"CP001","transaction_id":"tx","ocpp_transaction_id":"17",` +
				`"ocpp_version":"ocpp1.6","evse_id":1,"connector_id":1,"id_token":"TAG","token_type":"ISO14443",` +
				`"id_token_group":"G","auth_status":"Accepted","started_at":"2026-11-27T10:30:00Z","meter_start_wh":100,` +
				`"reservation_id":7,"tariff_id":"0193b2c5-0000-7000-8000-000000000021","tariff_version":3,"tariff_source":"connector"}`,
		},
		"session.started without a tariff": {
			payload: events.SessionStartedData{StationKey: "CP001", StationId: "CP001", TransactionId: "tx",
				OcppTransactionId: "17", OcppVersion: "ocpp1.6", IdToken: "TAG", TokenType: "ISO14443", AuthStatus: "Accepted",
				StartedAt: payloadTime, TariffSource: ptr("none")},
			want: `{"station_key":"CP001","station_id":"CP001","transaction_id":"tx","ocpp_transaction_id":"17",` +
				`"ocpp_version":"ocpp1.6","id_token":"TAG","token_type":"ISO14443","auth_status":"Accepted",` +
				`"started_at":"2026-11-27T10:30:00Z","tariff_source":"none"}`,
		},
		"session.started minimal": {
			payload: events.SessionStartedData{StationKey: "CP001", StationId: "CP001", TransactionId: "tx",
				OcppTransactionId: "17", OcppVersion: "ocpp1.6", IdToken: "TAG", TokenType: "ISO14443", AuthStatus: "Invalid",
				StartedAt: payloadTime},
			want: `{"station_key":"CP001","station_id":"CP001","transaction_id":"tx","ocpp_transaction_id":"17",` +
				`"ocpp_version":"ocpp1.6","id_token":"TAG","token_type":"ISO14443","auth_status":"Invalid",` +
				`"started_at":"2026-11-27T10:30:00Z"}`,
		},
		"session.updated": {
			payload: events.SessionUpdatedData{StationKey: "k7f2.CP001", StationId: "CP001", TransactionId: "tx",
				OcppTransactionId: "17", EvseId: ptr(1), ConnectorId: ptr(1), SampledAt: payloadTime,
				MeterWh: ptr(int64(1800)), EnergyWh: ptr(int64(800)), PowerW: ptr(7400.0), SocPercent: ptr(63.5)},
			want: `{"station_key":"k7f2.CP001","station_id":"CP001","transaction_id":"tx","ocpp_transaction_id":"17",` +
				`"evse_id":1,"connector_id":1,"sampled_at":"2026-11-27T10:30:00Z","meter_wh":1800,"energy_wh":800,` +
				`"power_w":7400,"soc_percent":63.5}`,
		},
		"session.updated with the cost so far": {
			payload: events.SessionUpdatedData{StationKey: "k7f2.CP001", StationId: "CP001", TransactionId: "tx",
				OcppTransactionId: "17", SampledAt: payloadTime, MeterWh: ptr(int64(111000)),
				Cost: &events.SessionCost{Currency: "EUR", ExclVat: 3_8000, InclVat: 4_6000,
					TariffId: ptr("0193b2c5-0000-7000-8000-000000000021"), TariffVersion: ptr(3),
					EnergyWh: 11000, ChargingS: 3600, ParkingS: 2700}},
			want: `{"station_key":"k7f2.CP001","station_id":"CP001","transaction_id":"tx","ocpp_transaction_id":"17",` +
				`"sampled_at":"2026-11-27T10:30:00Z","meter_wh":111000,"cost":{"currency":"EUR","excl_vat":3.8,"incl_vat":4.6,` +
				`"final":false,"tariff_id":"0193b2c5-0000-7000-8000-000000000021","tariff_version":3,"energy_wh":11000,` +
				`"charging_s":3600,"parking_s":2700}}`,
		},
		"session.updated without readings": {
			payload: events.SessionUpdatedData{StationKey: "k7f2.CP001", StationId: "CP001", TransactionId: "tx",
				OcppTransactionId: "17", SampledAt: payloadTime},
			want: `{"station_key":"k7f2.CP001","station_id":"CP001","transaction_id":"tx","ocpp_transaction_id":"17",` +
				`"sampled_at":"2026-11-27T10:30:00Z"}`,
		},
		"session.completed": {
			payload: events.SessionCompletedData{StationKey: "k7f2.CP001", StationId: "CP001", TransactionId: "tx",
				OcppTransactionId: "17", EvseId: ptr(1), ConnectorId: ptr(1), IdToken: "TAG", TokenType: "ISO14443",
				IdTokenGroup: ptr("G"), StartedAt: ptr(payloadTime.Add(-time.Hour)), StoppedAt: payloadTime,
				DurationS: ptr(int64(3600)), MeterStartWh: ptr(int64(100)), MeterStopWh: ptr(int64(2100)),
				EnergyWh: ptr(int64(2000)), StopReason: "EVDisconnected"},
			want: `{"station_key":"k7f2.CP001","station_id":"CP001","transaction_id":"tx","ocpp_transaction_id":"17",` +
				`"evse_id":1,"connector_id":1,"id_token":"TAG","token_type":"ISO14443","id_token_group":"G",` +
				`"started_at":"2026-11-27T09:30:00Z","stopped_at":"2026-11-27T10:30:00Z","duration_s":3600,` +
				`"meter_start_wh":100,"meter_stop_wh":2100,"energy_wh":2000,"stop_reason":"EVDisconnected"}`,
		},
		"session.completed with the cost of a session without a tariff": {
			payload: events.SessionCompletedData{StationKey: "k7f2.CP001", StationId: "CP001", TransactionId: "tx",
				OcppTransactionId: "17", StoppedAt: payloadTime, StopReason: "Local",
				Cost: &events.SessionCost{Currency: "EUR", ExclVat: 6_0500, InclVat: 6_0500, Final: true, EnergyWh: 11000, ChargingS: 3600}},
			want: `{"station_key":"k7f2.CP001","station_id":"CP001","transaction_id":"tx","ocpp_transaction_id":"17",` +
				`"id_token":"","token_type":"","stopped_at":"2026-11-27T10:30:00Z","stop_reason":"Local",` +
				`"cost":{"currency":"EUR","excl_vat":6.05,"incl_vat":6.05,"final":true,"energy_wh":11000,"charging_s":3600,"parking_s":0}}`,
		},
		"session.completed minimal": {
			payload: events.SessionCompletedData{StationKey: "k7f2.CP001", StationId: "CP001", TransactionId: "tx",
				OcppTransactionId: "17", StoppedAt: payloadTime, StopReason: "Local"},
			want: `{"station_key":"k7f2.CP001","station_id":"CP001","transaction_id":"tx","ocpp_transaction_id":"17",` +
				`"id_token":"","token_type":"","stopped_at":"2026-11-27T10:30:00Z","stop_reason":"Local"}`,
		},
		"command.completed": {
			payload: events.CommandCompletedData{CommandId: "cmd", StationKey: "k7f2.CP001", StationId: "CP001",
				Action: "Reset", Status: "accepted", ErrorCode: "ResponseTimeout", ErrorDescription: "no answer",
				Result: json.RawMessage(`{"status":"Accepted"}`), CompletedAt: payloadTime,
				OrgId: "0193b2c4-0000-7000-8000-0000000000a1", OcppVersion: "ocpp1.6", Actor: ptr("user:alice"),
				Jti: ptr("jti-1"), CreatedAt: payloadTime.Add(-time.Hour), SentAt: ptr(payloadTime.Add(-time.Minute)),
				Late: true},
			want: `{"command_id":"cmd","station_key":"k7f2.CP001","station_id":"CP001","action":"Reset","status":"accepted",` +
				`"error_code":"ResponseTimeout","error_description":"no answer","result":{"status":"Accepted"},` +
				`"completed_at":"2026-11-27T10:30:00Z","org_id":"0193b2c4-0000-7000-8000-0000000000a1",` +
				`"ocpp_version":"ocpp1.6","actor":"user:alice","jti":"jti-1","created_at":"2026-11-27T09:30:00Z",` +
				`"sent_at":"2026-11-27T10:29:00Z","late":true}`,
		},
		"command.completed minimal": {
			payload: events.CommandCompletedData{CommandId: "cmd", StationKey: "k7f2.CP001", StationId: "CP001",
				Action: "Reset", Status: "timeout", CompletedAt: payloadTime, OrgId: "org", OcppVersion: "ocpp1.6",
				CreatedAt: payloadTime},
			want: `{"command_id":"cmd","station_key":"k7f2.CP001","station_id":"CP001","action":"Reset","status":"timeout",` +
				`"completed_at":"2026-11-27T10:30:00Z","org_id":"org","ocpp_version":"ocpp1.6",` +
				`"created_at":"2026-11-27T10:30:00Z","late":false}`,
		},
		"command.progress": {
			payload: events.CommandProgressData{CommandId: "cmd", OrgId: "0193b2c4-0000-7000-8000-0000000000a1",
				StationId: "CP001", StationKey: "k7f2.CP001", Action: "RemoteStartTransaction", Status: "accepted",
				Progress:   json.RawMessage(`{"state":"transaction_started","transactionId":"tx","ocppTransactionId":17,"connectorId":1}`),
				ProgressAt: payloadTime},
			want: `{"command_id":"cmd","org_id":"0193b2c4-0000-7000-8000-0000000000a1","station_id":"CP001",` +
				`"station_key":"k7f2.CP001","action":"RemoteStartTransaction","status":"accepted",` +
				`"progress":{"state":"transaction_started","transactionId":"tx","ocppTransactionId":17,"connectorId":1},` +
				`"progress_at":"2026-11-27T10:30:00Z"}`,
		},
		"location.updated of a connector": {
			payload: events.LocationUpdatedData{LocationId: "0193b2c4-0000-7000-8000-000000000001", OcpiId: "LOC1",
				PartyRef: "cpo-1", Change: events.LocationChangeCreated, EvseUid: "0193b2c4-0000-7000-8000-000000000002",
				ConnectorUid: "0193b2c4-0000-7000-8000-000000000003", Publish: true},
			want: `{"location_id":"0193b2c4-0000-7000-8000-000000000001","ocpi_id":"LOC1","party_ref":"cpo-1",` +
				`"change":"created","evse_uid":"0193b2c4-0000-7000-8000-000000000002",` +
				`"connector_uid":"0193b2c4-0000-7000-8000-000000000003","publish":true,"publish_changed":false}`,
		},
		"station.decommissioned": {
			payload: events.StationDecommissionedData{StationKey: "k7f2.CP001", StationId: "CP001",
				LocationId: ptr("0193b2c4-0000-7000-8000-000000000001"), Reason: ptr("replaced"), Actor: "user:alice"},
			want: `{"station_key":"k7f2.CP001","station_id":"CP001","location_id":"0193b2c4-0000-7000-8000-000000000001",` +
				`"reason":"replaced","actor":"user:alice"}`,
		},
		"station.decommissioned without location and reason": {
			payload: events.StationDecommissionedData{StationKey: "k7f2.CP001", StationId: "CP001", Actor: "svc:maeve"},
			want:    `{"station_key":"k7f2.CP001","station_id":"CP001","location_id":null,"reason":null,"actor":"svc:maeve"}`,
		},
		"station.pending": {
			payload: events.StationPendingData{StationKey: "k7f2.CP001", StationId: "CP001", Vendor: "Acme", Model: "Volt 22",
				SerialNumber: ptr("SN-1"), FirmwareVersion: ptr("1.2.3"), Iccid: ptr("89340711000000000019"), Imsi: ptr("214070000000001"),
				FirstSeenAt: payloadTime, Transport: "ws", Credential: "open"},
			want: `{"station_key":"k7f2.CP001","station_id":"CP001","vendor":"Acme","model":"Volt 22","serial_number":"SN-1",` +
				`"firmware_version":"1.2.3","iccid":"89340711000000000019","imsi":"214070000000001",` +
				`"first_seen_at":"2026-11-27T10:30:00Z","transport":"ws","credential":"open"}`,
		},
		"station.pending without the optional fields": {
			payload: events.StationPendingData{StationKey: "k7f2.CP001", StationId: "CP001", Vendor: "Acme", Model: "Volt 22",
				FirstSeenAt: payloadTime, Transport: "wss", Credential: "onboarding_password"},
			want: `{"station_key":"k7f2.CP001","station_id":"CP001","vendor":"Acme","model":"Volt 22",` +
				`"first_seen_at":"2026-11-27T10:30:00Z","transport":"wss","credential":"onboarding_password"}`,
		},
		"station.approved": {
			payload: events.StationApprovedData{StationKey: "k7f2.CP001", StationId: "CP001", LocationId: "0193b2c4-0000-7000-8000-000000000001",
				EvseCount: 2, ConnectorCount: 3, PasswordMode: events.PasswordModeKeepOnboarding, SharedCredentials: true, Actor: "user:alice"},
			want: `{"station_key":"k7f2.CP001","station_id":"CP001","location_id":"0193b2c4-0000-7000-8000-000000000001",` +
				`"evse_count":2,"connector_count":3,"password_mode":"keep_onboarding","shared_credentials":true,"actor":"user:alice"}`,
		},
		"station.approval_failed": {
			payload: events.StationApprovalFailedData{StationKey: "k7f2.CP001", StationId: "CP001", CommandId: "0193b2c4-0000-7000-8000-00000000c0de",
				Result: "NotSupported"},
			want: `{"station_key":"k7f2.CP001","station_id":"CP001","command_id":"0193b2c4-0000-7000-8000-00000000c0de","result":"NotSupported","error":null}`,
		},
		"station.rejected": {
			payload: events.StationRejectedData{StationKey: "k7f2.CP001", StationId: "CP001", Reason: ptr("not ours"), Actor: "user:alice"},
			want:    `{"station_key":"k7f2.CP001","station_id":"CP001","reason":"not ours","actor":"user:alice"}`,
		},
		"station.transferred": {
			payload: events.StationTransferredData{StationKey: "k7f2.CP001", StationId: "CP001",
				FromOrgId: "0193b2c4-0000-7000-8000-0000000000a1", ToOrgId: "0193b2c4-0000-7000-8000-0000000000b2",
				LocationId: ptr("0193b2c4-0000-7000-8000-000000000001"), LocationMoved: true, EvsesMoved: 2, ConnectorsMoved: 3,
				ClearedTariffRefs: []string{"0193b2c4-0000-7000-8000-00000000ta01"}, Actor: "svc:platform", Reason: ptr("sold")},
			want: `{"station_key":"k7f2.CP001","station_id":"CP001","from_org_id":"0193b2c4-0000-7000-8000-0000000000a1",` +
				`"to_org_id":"0193b2c4-0000-7000-8000-0000000000b2","location_id":"0193b2c4-0000-7000-8000-000000000001",` +
				`"location_moved":true,"evses_moved":2,"connectors_moved":3,"cleared_tariff_refs":["0193b2c4-0000-7000-8000-00000000ta01"],` +
				`"actor":"svc:platform","reason":"sold"}`,
		},
		"station.transferred without a location": {
			payload: events.StationTransferredData{StationKey: "k7f2.CP001", StationId: "CP001",
				FromOrgId: "0193b2c4-0000-7000-8000-0000000000a1", ToOrgId: "0193b2c4-0000-7000-8000-0000000000b2",
				ClearedTariffRefs: []string{}, Actor: "svc:platform"},
			want: `{"station_key":"k7f2.CP001","station_id":"CP001","from_org_id":"0193b2c4-0000-7000-8000-0000000000a1",` +
				`"to_org_id":"0193b2c4-0000-7000-8000-0000000000b2","location_id":null,"location_moved":false,"evses_moved":0,` +
				`"connectors_moved":0,"cleared_tariff_refs":[],"actor":"svc:platform","reason":null}`,
		},
		"cdr.created": {
			payload: events.CdrCreatedData{
				CdrId: "0193b2c6-0000-7000-8000-0000000000c1", OcpiId: "0193b2c600007000800000000000c1", FinancialType: "DEBIT",
				PartyRef: ptr("cpo-1"), CountryCode: ptr("ES"), PartyId: ptr("CCM"),
				StationKey: "k7f2.CP001", StationId: "CP001", TransactionId: "0193b2c4-0000-7000-8000-00000000aaaa",
				LocationId: ptr("0193b2c4-0000-7000-8000-000000000001"), EvseUid: ptr("0193b2c4-0000-7000-8000-000000000002"),
				StartDateTime: payloadTime, EndDateTime: payloadTime.Add(160 * time.Minute),
				Token:    events.CdrToken{Uid: "04A1B2C3", Type: "RFID", ContractId: "ES-ABC-C00000001-X", CountryCode: "ES", PartyId: "ABC"},
				Currency: "EUR", TotalCost: money.Price{ExclVat: 5_8000, InclVat: 7_0200}, TotalEnergyKwh: 11, TotalParkingTimeH: 1.6667,
			},
			want: `{"cdr_id":"0193b2c6-0000-7000-8000-0000000000c1","ocpi_id":"0193b2c600007000800000000000c1","revision":0,` +
				`"financial_type":"DEBIT","credit_reference_id":null,"party_ref":"cpo-1","country_code":"ES","party_id":"CCM",` +
				`"station_key":"k7f2.CP001","station_id":"CP001","transaction_id":"0193b2c4-0000-7000-8000-00000000aaaa",` +
				`"location_id":"0193b2c4-0000-7000-8000-000000000001","evse_uid":"0193b2c4-0000-7000-8000-000000000002",` +
				`"start_date_time":"2026-11-27T10:30:00Z","end_date_time":"2026-11-27T13:10:00Z",` +
				`"token":{"uid":"04A1B2C3","type":"RFID","contract_id":"ES-ABC-C00000001-X","country_code":"ES","party_id":"ABC"},` +
				`"currency":"EUR","total_cost":{"excl_vat":5.8,"incl_vat":7.02},"total_energy_kwh":11,"total_parking_time_h":1.6667,"unpriced":false}`,
		},
		"cdr.created of a credit CDR of a session at a place that is not known": {
			payload: events.CdrCreatedData{
				CdrId: "0193b2c6-0000-7000-8000-0000000000c2", OcpiId: "0193b2c600007000800000000000c2", Revision: 2, FinancialType: "CREDIT",
				CreditReferenceId: ptr("0193b2c6-0000-7000-8000-0000000000c1"),
				StationKey:        "k7f2.CP001", StationId: "CP001", TransactionId: "17",
				StartDateTime: payloadTime, EndDateTime: payloadTime,
				Token:    events.CdrToken{Uid: "DEADBEEF", Type: "RFID", ContractId: "DEADBEEF"},
				Currency: "EUR", TotalCost: money.Price{ExclVat: -5_8000, InclVat: -7_0200}, Unpriced: true,
			},
			want: `{"cdr_id":"0193b2c6-0000-7000-8000-0000000000c2","ocpi_id":"0193b2c600007000800000000000c2","revision":2,` +
				`"financial_type":"CREDIT","credit_reference_id":"0193b2c6-0000-7000-8000-0000000000c1","party_ref":null,"country_code":null,"party_id":null,` +
				`"station_key":"k7f2.CP001","station_id":"CP001","transaction_id":"17","location_id":null,"evse_uid":null,` +
				`"start_date_time":"2026-11-27T10:30:00Z","end_date_time":"2026-11-27T10:30:00Z",` +
				`"token":{"uid":"DEADBEEF","type":"RFID","contract_id":"DEADBEEF","country_code":"","party_id":""},` +
				`"currency":"EUR","total_cost":{"excl_vat":-5.8,"incl_vat":-7.02},"total_energy_kwh":0,"total_parking_time_h":0,"unpriced":true}`,
		},
		"cdr.corrected": {
			payload: events.CdrCorrectedData{
				OriginalCdrId: "0193b2c6-0000-7000-8000-0000000000c1", CreditCdrId: "0193b2c6-0000-7000-8000-0000000000c2",
				DebitCdrId: ptr("0193b2c6-0000-7000-8000-0000000000c3"),
				StationKey: "k7f2.CP001", StationId: "CP001", TransactionId: "0193b2c4-0000-7000-8000-00000000aaaa", Currency: "EUR",
				OriginalTotal: money.Price{ExclVat: 5_8000, InclVat: 7_0200}, NewTotal: money.Price{ExclVat: 3_3000, InclVat: 3_9900},
				Delta: money.Price{ExclVat: -2_5000, InclVat: -3_0300}, Mode: "rerate", Reason: "the idle time was counted too early",
				Actor: "user:alice",
				Token: events.CdrToken{Uid: "04A1B2C3", Type: "AD_HOC_USER", ContractId: "ES-ABC-C00000001-X", CountryCode: "ES", PartyId: "ABC"},
				Adhoc: true,
			},
			want: `{"original_cdr_id":"0193b2c6-0000-7000-8000-0000000000c1","credit_cdr_id":"0193b2c6-0000-7000-8000-0000000000c2",` +
				`"debit_cdr_id":"0193b2c6-0000-7000-8000-0000000000c3","station_key":"k7f2.CP001","station_id":"CP001",` +
				`"transaction_id":"0193b2c4-0000-7000-8000-00000000aaaa","currency":"EUR",` +
				`"original_total":{"excl_vat":5.8,"incl_vat":7.02},"new_total":{"excl_vat":3.3,"incl_vat":3.99},` +
				`"delta":{"excl_vat":-2.5,"incl_vat":-3.03},"mode":"rerate","reason":"the idle time was counted too early","actor":"user:alice",` +
				`"token":{"uid":"04A1B2C3","type":"AD_HOC_USER","contract_id":"ES-ABC-C00000001-X","country_code":"ES","party_id":"ABC"},"adhoc":true}`,
		},
		"cdr.corrected of a correction that only takes back": {
			payload: events.CdrCorrectedData{
				OriginalCdrId: "0193b2c6-0000-7000-8000-0000000000c1", CreditCdrId: "0193b2c6-0000-7000-8000-0000000000c2",
				StationKey: "CP001", StationId: "CP001", TransactionId: "17", Currency: "EUR",
				OriginalTotal: money.Price{ExclVat: 5_8000, InclVat: 7_0200}, Delta: money.Price{ExclVat: -5_8000, InclVat: -7_0200},
				Mode: "credit_only", Reason: "charged twice", Actor: "svc:billing",
				Token: events.CdrToken{Uid: "DEADBEEF", Type: "RFID", ContractId: "DEADBEEF"},
			},
			want: `{"original_cdr_id":"0193b2c6-0000-7000-8000-0000000000c1","credit_cdr_id":"0193b2c6-0000-7000-8000-0000000000c2",` +
				`"debit_cdr_id":null,"station_key":"CP001","station_id":"CP001","transaction_id":"17","currency":"EUR",` +
				`"original_total":{"excl_vat":5.8,"incl_vat":7.02},"new_total":{"excl_vat":0,"incl_vat":0},` +
				`"delta":{"excl_vat":-5.8,"incl_vat":-7.02},"mode":"credit_only","reason":"charged twice","actor":"svc:billing",` +
				`"token":{"uid":"DEADBEEF","type":"RFID","contract_id":"DEADBEEF","country_code":"","party_id":""},"adhoc":false}`,
		},
		"tariff.updated": {
			payload: events.TariffUpdatedData{TariffId: "0193b2c5-0000-7000-8000-000000000021", OcpiId: "TARIFF-1",
				PartyRef: "cpo-1", Version: 3, Change: events.TariffChangeVersioned},
			want: `{"tariff_id":"0193b2c5-0000-7000-8000-000000000021","ocpi_id":"TARIFF-1","party_ref":"cpo-1",` +
				`"version":3,"change":"versioned"}`,
		},
		"tariff.deleted": {
			payload: events.TariffDeletedData{TariffId: "0193b2c5-0000-7000-8000-000000000021", OcpiId: "TARIFF-1", PartyRef: "cpo-1"},
			want:    `{"tariff_id":"0193b2c5-0000-7000-8000-000000000021","ocpi_id":"TARIFF-1","party_ref":"cpo-1"}`,
		},
		"tenant.default_tariff_changed": {
			payload: events.TenantDefaultTariffChangedData{TariffId: ptr("0193b2c5-0000-7000-8000-000000000021")},
			want:    `{"tariff_id":"0193b2c5-0000-7000-8000-000000000021","previous_tariff_id":null}`,
		},
		"session.rule_triggered of an energy limit that refused a token": {
			payload: events.SessionRuleTriggeredData{
				RuleId: "0193b2c5-0000-7000-8000-000000000071", OrgId: "0193b2c4-0000-7000-8000-0000000000a1",
				Kind: "energy_limit", Stage: "reject", StationKey: "k7f2.CP001", StationId: "CP001",
				ConnectorId: ptr(2), TokenUid: ptr("04A1B2C3"), ConsumedWh: ptr(int64(10250)), LimitWh: ptr(int64(10000)),
				PeriodStart: ptr(time.Date(2026, 11, 15, 0, 0, 0, 0, time.UTC)), PeriodEnd: ptr(time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC)),
				BudgetMode: ptr("shared"), TokenGroupId: ptr("0193b2c5-0000-7000-8000-000000000031"), OccurredAt: payloadTime,
			},
			want: `{"rule_id":"0193b2c5-0000-7000-8000-000000000071","org_id":"0193b2c4-0000-7000-8000-0000000000a1",` +
				`"kind":"energy_limit","stage":"reject","dry_run":false,"station_key":"k7f2.CP001","station_id":"CP001",` +
				`"connector_id":2,"token_uid":"04A1B2C3","consumed_wh":10250,"limit_wh":10000,` +
				`"period_start":"2026-11-15T00:00:00Z","period_end":"2026-12-15T00:00:00Z","budget_mode":"shared",` +
				`"token_group_id":"0193b2c5-0000-7000-8000-000000000031","occurred_at":"2026-11-27T10:30:00Z"}`,
		},
		"session.rule_triggered of a time limit in dry run": {
			payload: events.SessionRuleTriggeredData{
				RuleId: "0193b2c5-0000-7000-8000-000000000072", OrgId: "0193b2c4-0000-7000-8000-0000000000a1",
				Kind: "time_limit", Stage: "stop", DryRun: true, StationKey: "k7f2.CP001", StationId: "CP001",
				TransactionId: ptr("0193b2c4-0000-7000-8000-00000000aaaa"), LocationId: ptr("0193b2c4-0000-7000-8000-000000000001"),
				ElapsedS: ptr(int64(7260)), LimitS: ptr(int64(7200)), OccurredAt: payloadTime,
			},
			want: `{"rule_id":"0193b2c5-0000-7000-8000-000000000072","org_id":"0193b2c4-0000-7000-8000-0000000000a1",` +
				`"kind":"time_limit","stage":"stop","dry_run":true,"station_key":"k7f2.CP001","station_id":"CP001",` +
				`"transaction_id":"0193b2c4-0000-7000-8000-00000000aaaa","location_id":"0193b2c4-0000-7000-8000-000000000001",` +
				`"elapsed_s":7260,"limit_s":7200,"occurred_at":"2026-11-27T10:30:00Z"}`,
		},
		"pki.intermediate_rotated": {
			payload: events.PkiIntermediateRotatedData{
				OrgId: "0193b2c4-0000-7000-8000-0000000000a1", AnchorId: "0193b2c5-0000-7000-8000-000000000091", Generation: 2,
				FingerprintSHA256: "9f86d081884c7d659a2feaa0c55ad015a3bf4f1b2b0b822cd15d6c15b0f00a08",
				NotAfter:          time.Date(2031, 11, 27, 10, 30, 0, 0, time.UTC), Reason: "expiring",
			},
			want: `{"org_id":"0193b2c4-0000-7000-8000-0000000000a1","anchor_id":"0193b2c5-0000-7000-8000-000000000091",` +
				`"generation":2,"fingerprint_sha256":"9f86d081884c7d659a2feaa0c55ad015a3bf4f1b2b0b822cd15d6c15b0f00a08",` +
				`"not_after":"2031-11-27T10:30:00Z","reason":"expiring"}`,
		},
		"pki.certificate_issued": {
			payload: events.PkiCertificateIssuedData{
				OrgId: "0193b2c4-0000-7000-8000-0000000000a1", StationKey: "k7f2.CP001", StationId: "CP001",
				SerialNumber:            "4e1d0c2a9b",
				IssuerFingerprintSHA256: "9f86d081884c7d659a2feaa0c55ad015a3bf4f1b2b0b822cd15d6c15b0f00a08",
				FingerprintSHA256:       "60303ae22b998861bce3b28f33eec1be758a213c86c93c076dbe9f558c11c752",
				NotBefore:               time.Date(2026, 11, 27, 10, 25, 0, 0, time.UTC),
				NotAfter:                time.Date(2027, 11, 27, 10, 30, 0, 0, time.UTC),
			},
			want: `{"org_id":"0193b2c4-0000-7000-8000-0000000000a1","station_key":"k7f2.CP001","station_id":"CP001",` +
				`"serial_number":"4e1d0c2a9b","issuer_fingerprint_sha256":"9f86d081884c7d659a2feaa0c55ad015a3bf4f1b2b0b822cd15d6c15b0f00a08",` +
				`"fingerprint_sha256":"60303ae22b998861bce3b28f33eec1be758a213c86c93c076dbe9f558c11c752",` +
				`"not_before":"2026-11-27T10:25:00Z","not_after":"2027-11-27T10:30:00Z"}`,
		},
		"pki.certificate_revoked": {
			payload: events.PkiCertificateRevokedData{
				OrgId: "0193b2c4-0000-7000-8000-0000000000a1", StationKey: "k7f2.CP001", StationId: "CP001",
				SerialNumber:            "4e1d0c2a9b",
				IssuerFingerprintSHA256: "9f86d081884c7d659a2feaa0c55ad015a3bf4f1b2b0b822cd15d6c15b0f00a08",
				FingerprintSHA256:       "60303ae22b998861bce3b28f33eec1be758a213c86c93c076dbe9f558c11c752",
				NotBefore:               time.Date(2026, 11, 27, 10, 25, 0, 0, time.UTC),
				NotAfter:                time.Date(2027, 11, 27, 10, 30, 0, 0, time.UTC),
				Reason:                  "keyCompromise", RevokedAt: payloadTime, RevokedBy: "user:alice;act=svc:support",
			},
			want: `{"org_id":"0193b2c4-0000-7000-8000-0000000000a1","station_key":"k7f2.CP001","station_id":"CP001",` +
				`"serial_number":"4e1d0c2a9b","issuer_fingerprint_sha256":"9f86d081884c7d659a2feaa0c55ad015a3bf4f1b2b0b822cd15d6c15b0f00a08",` +
				`"fingerprint_sha256":"60303ae22b998861bce3b28f33eec1be758a213c86c93c076dbe9f558c11c752",` +
				`"not_before":"2026-11-27T10:25:00Z","not_after":"2027-11-27T10:30:00Z","reason":"keyCompromise",` +
				`"revoked_at":"2026-11-27T10:30:00Z","revoked_by":"user:alice;act=svc:support"}`,
		},
		"tenant.export_completed": {
			payload: events.TenantExportCompletedData{
				JobId: "0193b2c4-0000-7000-8000-0000000000e1", OrgId: "0193b2c4-0000-7000-8000-0000000000a1",
				FileId: "0193b2c4-0000-7000-8000-0000000000f1", ObjectKey: "0193b2c4-0000-7000-8000-0000000000a1/export/2026/11/f1/cpms-export.zip",
				Sha256:    "9f86d081884c7d659a2feaa0c55ad015a3bf4f1b2b0b822cd15d6c15b0f00a08",
				SizeBytes: 2048, Counts: map[string]int64{"cdrs": 12, "tokens": 3}, Masked: true, ExpiresAt: &payloadTime,
			},
			want: `{"job_id":"0193b2c4-0000-7000-8000-0000000000e1","org_id":"0193b2c4-0000-7000-8000-0000000000a1",` +
				`"file_id":"0193b2c4-0000-7000-8000-0000000000f1",` +
				`"object_key":"0193b2c4-0000-7000-8000-0000000000a1/export/2026/11/f1/cpms-export.zip",` +
				`"sha256":"9f86d081884c7d659a2feaa0c55ad015a3bf4f1b2b0b822cd15d6c15b0f00a08","size_bytes":2048,` +
				`"counts":{"cdrs":12,"tokens":3},"masked":true,"expires_at":"2026-11-27T10:30:00Z"}`,
		},
		"tenant.export_failed": {
			payload: events.TenantExportFailedData{
				JobId: "0193b2c4-0000-7000-8000-0000000000e1", OrgId: "0193b2c4-0000-7000-8000-0000000000a1",
				Error: "the export could not be written",
			},
			want: `{"job_id":"0193b2c4-0000-7000-8000-0000000000e1","org_id":"0193b2c4-0000-7000-8000-0000000000a1",` +
				`"error":"the export could not be written"}`,
		},
		"tenant.archive_completed": {
			payload: events.TenantArchiveCompletedData{
				JobId: "0193b2c4-0000-7000-8000-0000000000e2", OrgId: "0193b2c4-0000-7000-8000-0000000000a1",
				ManifestKey: "cpms/0193b2c4-0000-7000-8000-0000000000a1/0193b2c4-0000-7000-8000-0000000000e2/attempt-1/manifest.json",
				Sha256:      "9f86d081884c7d659a2feaa0c55ad015a3bf4f1b2b0b822cd15d6c15b0f00a08",
				SizeBytes:   612, RetainUntil: payloadTime, Counts: map[string]int64{"cdrs": 12, "sessions": 11, "tariff_versions": 2},
			},
			want: `{"job_id":"0193b2c4-0000-7000-8000-0000000000e2","org_id":"0193b2c4-0000-7000-8000-0000000000a1",` +
				`"manifest_key":"cpms/0193b2c4-0000-7000-8000-0000000000a1/0193b2c4-0000-7000-8000-0000000000e2/attempt-1/manifest.json",` +
				`"sha256":"9f86d081884c7d659a2feaa0c55ad015a3bf4f1b2b0b822cd15d6c15b0f00a08","size_bytes":612,` +
				`"retain_until":"2026-11-27T10:30:00Z","counts":{"cdrs":12,"sessions":11,"tariff_versions":2}}`,
		},
		"tenant.archive_failed": {
			payload: events.TenantArchiveFailedData{
				JobId: "0193b2c4-0000-7000-8000-0000000000e2", OrgId: "0193b2c4-0000-7000-8000-0000000000a1",
				Error: "the legal archive could not be written",
			},
			want: `{"job_id":"0193b2c4-0000-7000-8000-0000000000e2","org_id":"0193b2c4-0000-7000-8000-0000000000a1",` +
				`"error":"the legal archive could not be written"}`,
		},
		"tenant.purged": {
			payload: events.TenantPurgedData{
				JobId: "0193b2c4-0000-7000-8000-0000000000e3", OrgId: "0193b2c4-0000-7000-8000-0000000000a1",
				Counts: map[string]int64{"cdrs": 12, "tokens": 3, "file_objects": 1},
			},
			want: `{"job_id":"0193b2c4-0000-7000-8000-0000000000e3","org_id":"0193b2c4-0000-7000-8000-0000000000a1",` +
				`"counts":{"cdrs":12,"file_objects":1,"tokens":3}}`,
		},
		"tenant.purge_failed": {
			payload: events.TenantPurgeFailedData{
				JobId: "0193b2c4-0000-7000-8000-0000000000e3", OrgId: "0193b2c4-0000-7000-8000-0000000000a1",
				Error: "archive_stale",
			},
			want: `{"job_id":"0193b2c4-0000-7000-8000-0000000000e3","org_id":"0193b2c4-0000-7000-8000-0000000000a1",` +
				`"error":"archive_stale"}`,
		},
		"ocpi.connection.established": {
			payload: events.OcpiConnectionEstablishedData{
				ConnectionId: "0193b2c4-0000-7000-8000-0000000000c1", PartyRef: "cpo-1", PartyCode: "DEACM",
				PeerName: "An eMSP", Kind: "direct", Purpose: "roaming", Version: "2.2.1",
				PeerRoles:   []events.OcpiPeerRoleData{{Role: "EMSP", CountryCode: "NL", PartyId: "EMS"}},
				InitiatedBy: "peer", Reason: events.OcpiConnectionRegistered,
			},
			want: `{"connection_id":"0193b2c4-0000-7000-8000-0000000000c1","party_ref":"cpo-1","party_code":"DEACM",` +
				`"peer_name":"An eMSP","kind":"direct","purpose":"roaming","version":"2.2.1",` +
				`"peer_roles":[{"role":"EMSP","country_code":"NL","party_id":"EMS"}],"initiated_by":"peer","reason":"registered"}`,
		},
		"ocpi.connection.failed": {
			payload: events.OcpiConnectionFailedData{
				ConnectionId: "0193b2c4-0000-7000-8000-0000000000c1", PartyRef: "cpo-1", PartyCode: "DEACM",
				PeerName: "An eMSP", Kind: "hub", Error: "the peer offers no OCPI 2.2.1",
			},
			want: `{"connection_id":"0193b2c4-0000-7000-8000-0000000000c1","party_ref":"cpo-1","party_code":"DEACM",` +
				`"peer_name":"An eMSP","kind":"hub","error":"the peer offers no OCPI 2.2.1"}`,
		},
		"ocpi.connection.closed": {
			payload: events.OcpiConnectionClosedData{
				ConnectionId: "0193b2c4-0000-7000-8000-0000000000c1", PartyRef: "cpo-1", PartyCode: "DEACM",
				PeerName: "An eMSP", By: events.OcpiClosedByUs,
			},
			want: `{"connection_id":"0193b2c4-0000-7000-8000-0000000000c1","party_ref":"cpo-1","party_code":"DEACM",` +
				`"peer_name":"An eMSP","by":"us"}`,
		},
		"ocpi.module.sync_failed": {
			payload: events.OcpiModuleSyncFailedData{
				ConnectionId: "0193b2c4-0000-7000-8000-0000000000c1", PartyRef: "cpo-1", Module: "locations",
				Direction: "push", ObjectKey: "0193b2c4-0000-7000-8000-000000000001", ConsecutiveFailures: 10,
				Error: "the peer answered HTTP 503",
			},
			want: `{"connection_id":"0193b2c4-0000-7000-8000-0000000000c1","party_ref":"cpo-1","module":"locations",` +
				`"direction":"push","object_key":"0193b2c4-0000-7000-8000-000000000001","consecutive_failures":10,` +
				`"error":"the peer answered HTTP 503"}`,
		},
		"location.updated of a location": {
			payload: events.LocationUpdatedData{LocationId: "0193b2c4-0000-7000-8000-000000000001", OcpiId: "LOC1",
				PartyRef: "cpo-1", Change: events.LocationChangeUpdated, PublishChanged: true},
			want: `{"location_id":"0193b2c4-0000-7000-8000-000000000001","ocpi_id":"LOC1","party_ref":"cpo-1",` +
				`"change":"updated","publish":false,"publish_changed":true}`,
		},
	} {
		got, err := json.Marshal(tc.payload)
		require.NoError(t, err, name)
		assert.Equal(t, tc.want, string(got), name)
	}
}

func TestStationId(t *testing.T) {
	assert.Equal(t, "CP001", events.StationId("k7f2.CP001"))
	assert.Equal(t, "CP.001", events.StationId("k7f2.CP.001"), "a station id may have a dot")
	assert.Equal(t, "CP001", events.StationId("CP001"), "a key without an org key")
}

func TestStationActorAndConnectorResourceId(t *testing.T) {
	assert.Equal(t, "station:k7f2.CP001", events.StationActor("k7f2.CP001"))
	assert.Equal(t, "k7f2.CP001#0", events.ConnectorResourceId("k7f2.CP001", 0))
	assert.Equal(t, "k7f2.CP001#12", events.ConnectorResourceId("k7f2.CP001", 12))
	// OCPP 2.0.1: connector 1 is named by its EVSE, as the subject key of a connector of an
	// EVSE with one connector; the others by both
	assert.Equal(t, "k7f2.CP001#2", events.EvseConnectorResourceId("k7f2.CP001", 2, 1))
	assert.Equal(t, "k7f2.CP001#2.3", events.EvseConnectorResourceId("k7f2.CP001", 2, 3))
	assert.Equal(t, "k7f2.CP001#2.0", events.EvseConnectorResourceId("k7f2.CP001", 2, 0))
}

// Every type of the catalogue is one that the emitter accepts.
func TestAllTypesCanBeEmitted(t *testing.T) {
	assert.Len(t, events.AllTypes, 35)
	assert.Equal(t, []string{
		"station.registered", "station.connected", "station.disconnected", "connector.status_changed",
		"session.started", "session.updated", "session.completed", "command.completed", "command.progress",
		"location.updated", "station.decommissioned", "station.pending", "station.approved",
		"station.approval_failed", "station.rejected", "station.transferred", "cdr.created", "cdr.corrected",
		"tariff.updated", "tariff.deleted", "session.rule_triggered", "pki.intermediate_rotated", "pki.certificate_issued",
		"pki.certificate_revoked", "tenant.export_completed", "tenant.export_failed",
		"tenant.archive_completed", "tenant.archive_failed", "tenant.purged", "tenant.purge_failed",
		"tenant.default_tariff_changed",
		"ocpi.connection.established", "ocpi.connection.failed", "ocpi.connection.closed",
		"ocpi.module.sync_failed",
	}, events.AllTypes)

	s := inmemory.NewStore(clocktest.NewFakePassiveClock(testNow))
	emitter := newEmitter(s)
	for _, eventType := range events.AllTypes {
		ev := sessionEvent()
		ev.Type = eventType
		require.NoError(t, emitter.Emit(context.Background(), ev), eventType)
	}
	assert.Len(t, outbox(t, s), len(events.AllTypes))
}
