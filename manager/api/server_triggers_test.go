// SPDX-License-Identifier: Apache-2.0

package api_test

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/thoughtworks/maeve-csms/manager/api"
	"github.com/thoughtworks/maeve-csms/manager/events"
	"github.com/thoughtworks/maeve-csms/manager/handlers/ocpp16"
	"github.com/thoughtworks/maeve-csms/manager/pki/pkitest"
	"github.com/thoughtworks/maeve-csms/manager/schemas"
	"github.com/thoughtworks/maeve-csms/manager/services"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/tenancy"
	"github.com/thoughtworks/maeve-csms/manager/transport"
)

func TestTriggerOfAStationWithTheSecurityExtension(t *testing.T) {
	yes, no := true, false

	t.Run("the request of its certificate is an ExtendedTriggerMessage", func(t *testing.T) {
		f := newWrappersFixture(t)
		f.speaksSecurityExtension(t, stationOfA, &yes)

		rr := f.call(commandCaller(), http.MethodPost, "/cs/"+stationOfA+"/trigger", `{"trigger":"SignChargingStationCertificate"}`)

		require.Equal(t, http.StatusCreated, rr.Code, rr.Body.String())
		got := decodeCommand(t, rr)
		assert.Equal(t, "ExtendedTriggerMessage", got.Action)
		assert.JSONEq(t, `{"requestedMessage":"SignChargePointCertificate"}`, string(got.Payload))
		assert.Equal(t, "/api/v0/commands/"+got.Id.String(), rr.Header().Get("Location"))
		calls := f.sentCalls()
		require.Len(t, calls, 1)
		assert.Equal(t, "ExtendedTriggerMessage", calls[0].Action)
		assert.Equal(t, got.Id.String(), calls[0].MessageId)
		assert.JSONEq(t, `{"requestedMessage":"SignChargePointCertificate"}`, string(calls[0].RequestPayload))

		// nothing is left for the trigger sync, which would send a DataTransfer
		trigger, err := f.engine.LookupChargeStationTriggerMessage(context.Background(), stationOfA)
		require.NoError(t, err)
		assert.Nil(t, trigger)

		// the answer of the charge station is the result of the command
		f.router16().Handle(context.Background(), stationOfA, answer(f.stored(t, got.Id.String()), `{"status":"Accepted"}`))
		assert.Equal(t, store.CommandStatusAccepted, f.stored(t, got.Id.String()).Status)
	})

	t.Run("a connector of the request is passed on", func(t *testing.T) {
		f := newWrappersFixture(t)
		f.speaksSecurityExtension(t, stationOfA, &yes)

		rr := f.call(commandCaller(), http.MethodPost, "/cs/"+stationOfA+"/trigger", `{"trigger":"SignChargingStationCertificate","connectorId":1}`)

		require.Equal(t, http.StatusCreated, rr.Code, rr.Body.String())
		got := decodeCommand(t, rr)
		assert.Equal(t, "ExtendedTriggerMessage", got.Action)
		assert.JSONEq(t, `{"requestedMessage":"SignChargePointCertificate","connectorId":1}`, string(got.Payload))
	})

	t.Run("it needs the permission of the commands, as every trigger", func(t *testing.T) {
		f := newWrappersFixture(t)
		f.speaksSecurityExtension(t, stationOfA, &yes)
		commander := &tenancy.Principal{Subject: "user:test", OrgId: orgA, OrgScope: tenancy.OrgScopeSelf, Perms: []string{tenancy.PermConnectorCommand}}
		writer := &tenancy.Principal{Subject: "user:test", OrgId: orgA, OrgScope: tenancy.OrgScopeSelf, Perms: []string{tenancy.PermStationWrite}}

		rr := f.call(writer, http.MethodPost, "/cs/"+stationOfA+"/trigger", `{"trigger":"SignChargingStationCertificate"}`)
		require.Equal(t, http.StatusForbidden, rr.Code, rr.Body.String())
		assert.Zero(t, f.storedCommands(t))

		rr = f.call(commander, http.MethodPost, "/cs/"+stationOfA+"/trigger", `{"trigger":"SignChargingStationCertificate"}`)
		require.Equal(t, http.StatusCreated, rr.Code, rr.Body.String())
		assert.Equal(t, "ExtendedTriggerMessage", decodeCommand(t, rr).Action)
	})

	t.Run("every other trigger is sent as before", func(t *testing.T) {
		for _, tc := range []struct{ body, action string }{
			{`{"trigger":"SignV2GCertificate","connectorId":1}`, "DataTransfer"},
			{`{"trigger":"SignCombinedCertificate"}`, "DataTransfer"},
			{`{"trigger":"Heartbeat"}`, "TriggerMessage"},
			{`{"trigger":"StatusNotification","connectorId":1}`, "TriggerMessage"},
		} {
			f := newWrappersFixture(t)
			f.speaksSecurityExtension(t, stationOfA, &yes)
			var req api.ChargeStationTrigger
			require.NoError(t, json.Unmarshal([]byte(tc.body), &req))

			rr := f.call(commandCaller(), http.MethodPost, "/cs/"+stationOfA+"/trigger", tc.body)

			require.Equal(t, http.StatusCreated, rr.Code, "%s: %s", tc.body, rr.Body.String())
			got := decodeCommand(t, rr)
			assert.Equal(t, tc.action, got.Action, tc.body)
			if tc.action == "DataTransfer" {
				assert.JSONEq(t, string(syncedTrigger(t, f, req)), string(got.Payload), tc.body)
			}
		}
	})

	t.Run("without the security extension the request of its certificate stays a Plug & Charge DataTransfer", func(t *testing.T) {
		for name, supported := range map[string]*bool{"nothing known": nil, "switched off": &no} {
			f := newWrappersFixture(t)
			f.speaksSecurityExtension(t, stationOfA, supported)
			var req api.ChargeStationTrigger
			require.NoError(t, json.Unmarshal([]byte(`{"trigger":"SignChargingStationCertificate"}`), &req))

			rr := f.call(commandCaller(), http.MethodPost, "/cs/"+stationOfA+"/trigger", `{"trigger":"SignChargingStationCertificate"}`)

			require.Equal(t, http.StatusCreated, rr.Code, "%s: %s", name, rr.Body.String())
			got := decodeCommand(t, rr)
			assert.Equal(t, "DataTransfer", got.Action, name)
			assert.JSONEq(t, string(syncedTrigger(t, f, req)), string(got.Payload), name)
		}
	})

	t.Run("an OCPP 2.0.1 charge station gets its own TriggerMessage", func(t *testing.T) {
		f := newWrappersFixture(t)
		f.speaksSecurityExtension(t, stationOfA201, &yes)

		rr := f.call(commandCaller(), http.MethodPost, "/cs/"+stationOfA201+"/trigger", `{"trigger":"SignChargingStationCertificate"}`)

		require.Equal(t, http.StatusCreated, rr.Code, rr.Body.String())
		got := decodeCommand(t, rr)
		assert.Equal(t, "TriggerMessage", got.Action)
		assert.JSONEq(t, `{"requestedMessage":"SignChargingStationCertificate"}`, string(got.Payload))
		trigger, err := f.engine.LookupChargeStationTriggerMessage(context.Background(), stationOfA201)
		require.NoError(t, err)
		assert.Nil(t, trigger)
	})

	t.Run("an OCPP 2.0.1 charge station is asked for its log status", func(t *testing.T) {
		f := newWrappersFixture(t)
		rr := f.call(commandCaller(), http.MethodPost, "/cs/"+stationOfA201+"/trigger", `{"trigger":"DiagnosticsStatusNotification","connectorId":0}`)
		require.Equal(t, http.StatusCreated, rr.Code, rr.Body.String())
		assert.JSONEq(t, `{"requestedMessage":"LogStatusNotification"}`, string(decodeCommand(t, rr).Payload))

		rr = f.call(commandCaller(), http.MethodPost, "/cs/"+stationOfA201+"/trigger", `{"trigger":"NotifyReport"}`)
		require.Equal(t, http.StatusBadRequest, rr.Code, rr.Body.String())
		assert.Contains(t, rr.Body.String(), "invalid_payload")
	})
}

// signedChain is a certificate provider that signs every request with the same chain.
type signedChain struct {
	chain    string
	stations []string
}

func (p *signedChain) ProvideCertificate(_ context.Context, _ services.CertificateType, _ string, station string) (string, error) {
	p.stations = append(p.stations, station)
	return p.chain, nil
}

// TestCertificateRenewalOfAStationWithTheSecurityExtension follows the renewal of the
// certificate of an OCPP 1.6 charge station from the API to the charge station and back:
// the manager learns from a message of the charge station that it speaks the security
// extension, the tenant asks for the renewal, the charge station asks for its
// certificate and gets it in a command that the tenant can read.
func TestCertificateRenewalOfAStationWithTheSecurityExtension(t *testing.T) {
	ctx := context.Background()
	f := newWrappersFixture(t)
	withStatus(t, f.engine, stationOfA)
	root := pkitest.NewRoot(t, "Station Root")
	provider := &signedChain{chain: root.NewLeaf(t, "CP001").Pem + root.Pem}
	router := ocpp16.NewRouter(f.calls, f.clock, f.engine, events.NopEmitter{}, f.scoper.Resolver,
		nil, nil, provider, nil, time.Minute, schemas.OcppSchemas, f.dispatcher, nil, nil, nil, nil, nil, nil, f.service, nil)

	// nothing is known of the charge station until it sends a message of the extension
	assert.Nil(t, statusSecurityExtension(t, f.router, callerOfA(), stationOfA))
	router.Handle(ctx, stationOfA, &transport.Message{
		MessageType:    transport.MessageTypeCall,
		Action:         "SecurityEventNotification",
		MessageId:      "se-1",
		RequestPayload: json.RawMessage(`{"type":"StartupOfTheDevice","timestamp":"2026-01-02T03:00:00Z"}`),
	})
	assert.Equal(t, true, statusSecurityExtension(t, f.router, callerOfA(), stationOfA))

	// the tenant asks the charge station to renew its certificate
	rr := f.call(commandCaller(), http.MethodPost, "/cs/"+stationOfA+"/trigger", `{"trigger":"SignChargingStationCertificate"}`)
	require.Equal(t, http.StatusCreated, rr.Code, rr.Body.String())
	trigger := decodeCommand(t, rr)
	require.Equal(t, "ExtendedTriggerMessage", trigger.Action)
	router.Handle(ctx, stationOfA, answer(f.stored(t, trigger.Id.String()), `{"status":"Accepted"}`))

	// the charge station asks for its certificate
	before := len(f.calls.sent())
	router.Handle(ctx, stationOfA, &transport.Message{
		MessageType:    transport.MessageTypeCall,
		Action:         "SignCertificate",
		MessageId:      "sc-1",
		RequestPayload: json.RawMessage(`{"csr":"-----BEGIN CERTIFICATE REQUEST-----\nAAAA\n-----END CERTIFICATE REQUEST-----\n"}`),
	})

	// it is signed for the charge station of the connection
	assert.Equal(t, []string{stationOfA}, provider.stations)
	// and the charge station gets the answer to its call first, then its certificate
	sent := f.calls.sent()[before:]
	require.Len(t, sent, 2)
	assert.Equal(t, transport.MessageTypeCallResult, sent[0].MessageType)
	assert.Equal(t, "sc-1", sent[0].MessageId)
	assert.JSONEq(t, `{"status":"Accepted"}`, string(sent[0].ResponsePayload))
	assert.Equal(t, transport.MessageTypeCall, sent[1].MessageType)
	assert.Equal(t, "CertificateSigned", sent[1].Action)

	// the tenant reads the command that carries the certificate
	rr = f.call(callerOfA(), http.MethodGet, "/cs/"+stationOfA+"/commands?action=CertificateSigned", "")
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	var list api.CommandList
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &list))
	require.Len(t, list.Commands, 1)
	signed := list.Commands[0]
	assert.Equal(t, signed.Id.String(), sent[1].MessageId)
	assert.Equal(t, api.CommandStatus(store.CommandStatusSent), signed.Status)
	require.NotNil(t, signed.Actor)
	assert.Equal(t, "system:sign-certificate", *signed.Actor)
	var payload struct {
		CertificateChain string `json:"certificateChain"`
	}
	require.NoError(t, json.Unmarshal(signed.Payload, &payload))
	assert.Equal(t, provider.chain, payload.CertificateChain)

	// another tenant does not
	rr = f.call(callerOfB(), http.MethodGet, "/commands/"+signed.Id.String(), "")
	require.Equal(t, http.StatusNotFound, rr.Code, rr.Body.String())

	// the charge station installs the certificate
	router.Handle(ctx, stationOfA, answer(f.stored(t, signed.Id.String()), `{"status":"Accepted"}`))
	rr = f.call(callerOfA(), http.MethodGet, "/commands/"+signed.Id.String(), "")
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	assert.Equal(t, api.CommandStatus(store.CommandStatusAccepted), decodeCommand(t, rr).Status)

	// nothing was left for the certificate sync to send in a DataTransfer message
	assert.Empty(t, f.toInstall(t, stationOfA))
}

// TestCertificateRenewalOfAStationOfASuspendedTenant: the charge stations of a suspended
// tenant keep getting their certificates, or they could not connect any more.
func TestCertificateRenewalOfAStationOfASuspendedTenant(t *testing.T) {
	ctx := context.Background()
	f := newWrappersFixture(t)
	root := pkitest.NewRoot(t, "Station Root")
	provider := &signedChain{chain: root.NewLeaf(t, "CP001").Pem + root.Pem}
	router := ocpp16.NewRouter(f.calls, f.clock, f.engine, events.NopEmitter{}, f.scoper.Resolver,
		nil, nil, provider, nil, time.Minute, schemas.OcppSchemas, f.dispatcher, nil, nil, nil, nil, nil, nil, f.service, nil)
	f.setTenantStatus(t, orgA, store.TenantStatusSuspended)

	router.Handle(ctx, stationOfA, &transport.Message{
		MessageType:    transport.MessageTypeCall,
		Action:         "SignCertificate",
		MessageId:      "sc-1",
		RequestPayload: json.RawMessage(`{"csr":"-----BEGIN CERTIFICATE REQUEST-----\nAAAA\n-----END CERTIFICATE REQUEST-----\n"}`),
	})

	sent := f.calls.sent()
	require.Len(t, sent, 2)
	assert.JSONEq(t, `{"status":"Accepted"}`, string(sent[0].ResponsePayload))
	assert.Equal(t, "CertificateSigned", sent[1].Action)
	cmds, _, err := f.engine.ListCommands(ctx, store.CommandFilter{StationKey: stationOfA})
	require.NoError(t, err)
	require.Len(t, cmds, 1)
	assert.Equal(t, store.CommandStatusSent, cmds[0].Status)
}
