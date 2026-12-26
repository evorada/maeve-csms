// SPDX-License-Identifier: Apache-2.0

package ocpp16_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"reflect"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/thoughtworks/maeve-csms/manager/events"
	handlers16 "github.com/thoughtworks/maeve-csms/manager/handlers/ocpp16"
	"github.com/thoughtworks/maeve-csms/manager/ocpp/ocpp16"
	"github.com/thoughtworks/maeve-csms/manager/schemas"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/store/inmemory"
	"github.com/thoughtworks/maeve-csms/manager/tenancy"
	"github.com/thoughtworks/maeve-csms/manager/transport"
	"k8s.io/utils/clock"
)

// securityExtensionMessages are the messages that only a charge station with the OCPP
// 1.6 security extension sends, and the configuration keys that only such a charge
// station reports.
func securityExtensionMessages() map[string]*transport.Message {
	return map[string]*transport.Message{
		"SecurityEventNotification": {
			MessageType:    transport.MessageTypeCall,
			Action:         "SecurityEventNotification",
			MessageId:      "1001",
			RequestPayload: json.RawMessage(`{"type":"FirmwareUpdated","timestamp":"2026-12-01T10:00:00Z"}`),
		},
		"SignedFirmwareStatusNotification": {
			MessageType:    transport.MessageTypeCall,
			Action:         "SignedFirmwareStatusNotification",
			MessageId:      "1002",
			RequestPayload: json.RawMessage(`{"status":"Installed","requestId":7}`),
		},
		"LogStatusNotification": {
			MessageType:    transport.MessageTypeCall,
			Action:         "LogStatusNotification",
			MessageId:      "1003",
			RequestPayload: json.RawMessage(`{"status":"Uploaded","requestId":7}`),
		},
		"the CertificateStoreMaxLength configuration key": {
			MessageType:     transport.MessageTypeCallResult,
			Action:          "GetConfiguration",
			MessageId:       "1004",
			RequestPayload:  json.RawMessage(`{}`),
			ResponsePayload: json.RawMessage(`{"configurationKey":[{"key":"HeartbeatInterval","readonly":false,"value":"300"},{"key":"CertificateStoreMaxLength","readonly":true,"value":"10"}]}`),
		},
		"the CertificateSignedMaxChainSize configuration key": {
			MessageType:     transport.MessageTypeCallResult,
			Action:          "GetConfiguration",
			MessageId:       "1005",
			RequestPayload:  json.RawMessage(`{"key":["CertificateSignedMaxChainSize"]}`),
			ResponsePayload: json.RawMessage(`{"configurationKey":[{"key":"CertificateSignedMaxChainSize","readonly":true}]}`),
		},
	}
}

// securityExtensionRouter is the OCPP 1.6 router as the manager builds it, without a
// command queue, over a store with one registered charge station.
func securityExtensionRouter(t *testing.T) (transport.MessageHandler, *inmemory.Store, *FakeEmitter) {
	t.Helper()
	engine := inmemory.NewStore(clock.RealClock{})
	require.NoError(t, engine.SetChargeStationAuth(context.Background(), signStation, &store.ChargeStationAuth{
		SecurityProfile: store.TLSWithBasicAuth,
		OrgId:           signOrgId,
	}))
	emitter := &FakeEmitter{}
	router := handlers16.NewRouter(emitter, clock.RealClock{}, engine, events.NopEmitter{}, &tenancy.Resolver{Stations: engine},
		nil, nil, nil, nil, time.Minute, schemas.OcppSchemas, nil, nil, nil, nil, nil, nil, nil, nil, nil)
	return router, engine, emitter
}

func recordedSecurityExtension(t *testing.T, engine store.ChargeStationAuthStore, station string) *bool {
	t.Helper()
	auth, err := engine.LookupChargeStationAuth(context.Background(), station)
	require.NoError(t, err)
	require.NotNil(t, auth)
	return auth.Ocpp16SecurityExtension
}

func TestMessagesOfTheSecurityExtensionRecordIt(t *testing.T) {
	yes, no := true, false
	recorded := map[string]struct {
		before *bool
		after  *bool
	}{
		"nothing recorded yet":         {before: nil, after: &yes},
		"recorded as supported":        {before: &yes, after: &yes},
		"switched off for the station": {before: &no, after: &no},
	}
	for name, msg := range securityExtensionMessages() {
		for state, tc := range recorded {
			t.Run(name+"/"+state, func(t *testing.T) {
				router, engine, emitter := securityExtensionRouter(t)
				require.NoError(t, engine.SetOcpp16SecurityExtension(context.Background(), signStation, tc.before))

				router.Handle(context.Background(), signStation, msg)

				assert.Equal(t, tc.after, recordedSecurityExtension(t, engine, signStation))
				if msg.MessageType == transport.MessageTypeCall {
					require.NotNil(t, emitter.got)
					assert.Equal(t, transport.MessageTypeCallResult, emitter.got.MessageType,
						"error %s: %s", emitter.got.ErrorCode, emitter.got.ErrorDescription)
				}
			})
		}
	}
}

func TestOtherMessagesRecordNoSecurityExtension(t *testing.T) {
	messages := map[string]*transport.Message{
		"Heartbeat": {
			MessageType:    transport.MessageTypeCall,
			Action:         "Heartbeat",
			MessageId:      "2001",
			RequestPayload: json.RawMessage(`{}`),
		},
		"FirmwareStatusNotification": {
			MessageType:    transport.MessageTypeCall,
			Action:         "FirmwareStatusNotification",
			MessageId:      "2002",
			RequestPayload: json.RawMessage(`{"status":"Installed"}`),
		},
		"other configuration keys": {
			MessageType:     transport.MessageTypeCallResult,
			Action:          "GetConfiguration",
			MessageId:       "2003",
			RequestPayload:  json.RawMessage(`{}`),
			ResponsePayload: json.RawMessage(`{"configurationKey":[{"key":"HeartbeatInterval","readonly":false,"value":"300"},{"key":"CertificateStoreMaxLengthOfVendor","readonly":true,"value":"1"},{"key":"certificatestoremaxlength","readonly":true,"value":"1"}]}`),
		},
		"a configuration key that the station does not know": {
			MessageType:     transport.MessageTypeCallResult,
			Action:          "GetConfiguration",
			MessageId:       "2004",
			RequestPayload:  json.RawMessage(`{"key":["CertificateStoreMaxLength"]}`),
			ResponsePayload: json.RawMessage(`{"unknownKey":["CertificateStoreMaxLength"]}`),
		},
	}
	for name, msg := range messages {
		t.Run(name, func(t *testing.T) {
			router, engine, _ := securityExtensionRouter(t)

			router.Handle(context.Background(), signStation, msg)

			assert.Nil(t, recordedSecurityExtension(t, engine, signStation))
		})
	}
}

func TestMessagesOfTheSecurityExtensionRegisterNoStation(t *testing.T) {
	for name, msg := range securityExtensionMessages() {
		t.Run(name, func(t *testing.T) {
			router, engine, _ := securityExtensionRouter(t)

			router.Handle(context.Background(), "k7f2.CP999", msg)

			auth, err := engine.LookupChargeStationAuth(context.Background(), "k7f2.CP999")
			require.NoError(t, err)
			assert.Nil(t, auth)
			assert.Nil(t, recordedSecurityExtension(t, engine, signStation), "another charge station is not touched")
		})
	}
}

// stationsThatKeepNoRecord is a store that does not record the security extension, as
// the Firestore engine.
type stationsThatKeepNoRecord struct {
	store.ChargeStationAuthStore
	writes int
}

func (s *stationsThatKeepNoRecord) SetOcpp16SecurityExtension(context.Context, string, *bool) error {
	s.writes++
	return store.ErrNotImplemented
}

// stationsThatFail is a store whose lookups or writes of the security extension fail.
type stationsThatFail struct {
	store.ChargeStationAuthStore
	lookupErr error
	writeErr  error
}

func (s stationsThatFail) LookupChargeStationAuth(ctx context.Context, station string) (*store.ChargeStationAuth, error) {
	if s.lookupErr != nil {
		return nil, s.lookupErr
	}
	return s.ChargeStationAuthStore.LookupChargeStationAuth(ctx, station)
}

func (s stationsThatFail) SetOcpp16SecurityExtension(context.Context, string, *bool) error {
	return s.writeErr
}

func captureLogs(t *testing.T) *bytes.Buffer {
	t.Helper()
	logs := new(bytes.Buffer)
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(previous) })
	return logs
}

// TestAStoreThatDoesNotRecordTheSecurityExtensionChangesNothing covers the Firestore
// engine: every message of the extension tries to record it, so the failure must not
// reach the charge station and must not fill the log.
func TestAStoreThatDoesNotRecordTheSecurityExtensionChangesNothing(t *testing.T) {
	_, engine, _ := securityExtensionRouter(t)
	stations := &stationsThatKeepNoRecord{ChargeStationAuthStore: engine}
	logs := captureLogs(t)
	handler := handlers16.SecurityEventNotificationHandler{Clock: clock.RealClock{}, EventStore: engine, Stations: stations}

	for range 3 {
		response, err := handler.HandleCall(context.Background(), signStation, &ocpp16.SecurityEventNotificationJson{
			Type:      "FirmwareUpdated",
			Timestamp: "2026-12-01T10:00:00Z",
		})
		require.NoError(t, err)
		assert.Equal(t, &ocpp16.SecurityEventNotificationResponseJson{}, response)
	}

	assert.Equal(t, 3, stations.writes)
	assert.Nil(t, recordedSecurityExtension(t, engine, signStation))
	logged := logs.String()
	assert.NotContains(t, logged, "level=INFO")
	assert.NotContains(t, logged, "level=WARN")
	assert.NotContains(t, logged, "level=ERROR")
	assert.Contains(t, logged, "level=DEBUG")
}

func TestAStoreErrorOfTheSecurityExtensionDoesNotFailTheMessage(t *testing.T) {
	tests := map[string]func(engine store.ChargeStationAuthStore) store.ChargeStationAuthStore{
		"the lookup fails": func(engine store.ChargeStationAuthStore) store.ChargeStationAuthStore {
			return stationsThatFail{ChargeStationAuthStore: engine, lookupErr: errors.New("store is down")}
		},
		"the write fails": func(engine store.ChargeStationAuthStore) store.ChargeStationAuthStore {
			return stationsThatFail{ChargeStationAuthStore: engine, writeErr: errors.New("store is down")}
		},
	}
	for name, wrap := range tests {
		t.Run(name, func(t *testing.T) {
			_, engine, _ := securityExtensionRouter(t)
			logs := captureLogs(t)
			stations := wrap(engine)

			eventResponse, err := handlers16.SecurityEventNotificationHandler{Clock: clock.RealClock{}, EventStore: engine, Stations: stations}.
				HandleCall(context.Background(), signStation, &ocpp16.SecurityEventNotificationJson{Type: "FirmwareUpdated", Timestamp: "2026-12-01T10:00:00Z"})
			require.NoError(t, err)
			assert.NotNil(t, eventResponse)

			err = handlers16.GetConfigurationHandler{SettingsStore: engine, Stations: stations}.HandleCallResult(context.Background(), signStation,
				&ocpp16.GetConfigurationJson{},
				&ocpp16.GetConfigurationResponseJson{ConfigurationKey: []ocpp16.GetConfigurationResponseJsonConfigurationKeyElem{
					{Key: "CertificateStoreMaxLength", Readonly: true},
				}}, nil)
			require.NoError(t, err)

			// the sign request is still answered: the record only decides how the manager
			// sends certificates to the charge station
			provider := &signProvider{chain: "-----BEGIN CERTIFICATE-----\nAAAA\n-----END CERTIFICATE-----\n"}
			signResponse, err := handlers16.SignCertificateHandler{Provider: provider, Stations: stations}.
				HandleCall(context.Background(), signStation, &ocpp16.SignCertificateJson{Csr: "csr"})
			require.NoError(t, err)
			assert.Equal(t, "Accepted", statusOf(t, signResponse))

			assert.Nil(t, recordedSecurityExtension(t, engine, signStation))
			logged := logs.String()
			assert.Contains(t, logged, "level=WARN")
			assert.NotContains(t, logged, "level=ERROR")
			assert.Contains(t, logged, "chargeStationId="+signStation)
		})
	}
}

func TestSignCertificateIsRoutedOnlyWithACommandQueue(t *testing.T) {
	request := func() *transport.Message {
		return &transport.Message{
			MessageType:    transport.MessageTypeCall,
			Action:         "SignCertificate",
			MessageId:      "3001",
			RequestPayload: json.RawMessage(`{"csr":"-----BEGIN CERTIFICATE REQUEST-----\nAAAA\n-----END CERTIFICATE REQUEST-----\n"}`),
		}
	}
	newRouter := func(t *testing.T, provider *signProvider, queue handlers16.CommandEnqueuer) (transport.MessageHandler, *inmemory.Store, *FakeEmitter) {
		engine := inmemory.NewStore(clock.RealClock{})
		require.NoError(t, engine.SetChargeStationAuth(context.Background(), signStation, &store.ChargeStationAuth{
			SecurityProfile: store.TLSWithBasicAuth,
			OrgId:           signOrgId,
		}))
		emitter := &FakeEmitter{}
		return handlers16.NewRouter(emitter, clock.RealClock{}, engine, events.NopEmitter{}, &tenancy.Resolver{Stations: engine},
			nil, nil, provider, nil, time.Minute, schemas.OcppSchemas, nil, nil, nil, nil, nil, nil, nil, queue, nil), engine, emitter
	}

	t.Run("with a command queue the call is answered and the certificate queued", func(t *testing.T) {
		provider := &signProvider{chain: "-----BEGIN CERTIFICATE-----\nAAAA\n-----END CERTIFICATE-----\n"}
		queue := &commandQueue{}
		router, engine, emitter := newRouter(t, provider, queue)

		router.Handle(context.Background(), signStation, request())

		require.NotNil(t, emitter.got)
		require.Equal(t, transport.MessageTypeCallResult, emitter.got.MessageType,
			"error %s: %s", emitter.got.ErrorCode, emitter.got.ErrorDescription)
		assert.Equal(t, "3001", emitter.got.MessageId)
		assert.JSONEq(t, `{"status":"Accepted"}`, string(emitter.got.ResponsePayload))
		require.Len(t, provider.calls, 1)
		assert.Equal(t, signStation, provider.calls[0].station)
		require.Len(t, queue.commands, 1)
		assert.Equal(t, signOrgId, queue.commands[0].OrgId)
		assert.Equal(t, signStation, queue.commands[0].StationKey)
		assert.JSONEq(t, `{"certificateChain":"-----BEGIN CERTIFICATE-----\nAAAA\n-----END CERTIFICATE-----\n"}`, string(queue.commands[0].Payload))
		yes := true
		assert.Equal(t, &yes, recordedSecurityExtension(t, engine, signStation))
	})

	t.Run("a request that breaks the schema is refused before it is signed", func(t *testing.T) {
		provider := &signProvider{chain: "-----BEGIN CERTIFICATE-----\nAAAA\n-----END CERTIFICATE-----\n"}
		queue := &commandQueue{}
		router, _, emitter := newRouter(t, provider, queue)
		msg := request()
		msg.RequestPayload = json.RawMessage(`{"csr":"csr","chargeStationId":"m3x9.CP001"}`)

		router.Handle(context.Background(), signStation, msg)

		require.NotNil(t, emitter.got)
		assert.Equal(t, transport.MessageTypeCallError, emitter.got.MessageType)
		assert.Empty(t, provider.calls)
		assert.Empty(t, queue.commands)
	})

	t.Run("without a command queue the call is not implemented", func(t *testing.T) {
		provider := &signProvider{chain: "-----BEGIN CERTIFICATE-----\nAAAA\n-----END CERTIFICATE-----\n"}
		router, engine, emitter := newRouter(t, provider, nil)

		router.Handle(context.Background(), signStation, request())

		require.NotNil(t, emitter.got)
		assert.Equal(t, transport.MessageTypeCallError, emitter.got.MessageType)
		assert.Equal(t, transport.ErrorNotImplemented, emitter.got.ErrorCode)
		assert.Empty(t, provider.calls, "nothing is signed that cannot be delivered")
		assert.Nil(t, recordedSecurityExtension(t, engine, signStation))
	})
}

func TestCallMakerKnowsTheCertificateMessagesOfTheSecurityExtension(t *testing.T) {
	callMaker := handlers16.NewCallMaker(&FakeEmitter{})

	assert.Equal(t, "CertificateSigned", callMaker.Actions[reflect.TypeOf(&ocpp16.CertificateSignedJson{})])
	assert.Equal(t, "InstallCertificate", callMaker.Actions[reflect.TypeOf(&ocpp16.InstallCertificateJson{})])
	assert.Equal(t, "ExtendedTriggerMessage", callMaker.Actions[reflect.TypeOf(&ocpp16.ExtendedTriggerMessageJson{})])
}
