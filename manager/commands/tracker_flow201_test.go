// SPDX-License-Identifier: Apache-2.0

package commands_test

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/thoughtworks/maeve-csms/manager/commands"
	"github.com/thoughtworks/maeve-csms/manager/events"
	"github.com/thoughtworks/maeve-csms/manager/events/eventstest"
	handlers201 "github.com/thoughtworks/maeve-csms/manager/handlers/ocpp201"
	"github.com/thoughtworks/maeve-csms/manager/schemas"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/tenancy"
	"github.com/thoughtworks/maeve-csms/manager/transport"
)

// router201 is the OCPP 2.0.1 router of the fixture: the dispatcher sees the answers of
// the stations, the tracker the transactions.
func (f *fixture) router201(resolver *tenancy.Resolver) transport.MessageHandler {
	return handlers201.NewRouter(f.emitter, f.clock, f.store, resolver, nil, nil, nil, nil, time.Minute,
		schemas.OcppSchemas, f.dispatcher, nil, nil, nil, nil, nil, nil, nil, f.tracker, nil, nil)
}

// call201 has the router handle a call of the OCPP 2.0.1 station and returns the payload
// of the CallResult that the station gets.
func call201(t *testing.T, f *fixture, router transport.MessageHandler, action, messageId, payload string) json.RawMessage {
	t.Helper()
	router.Handle(context.Background(), testStation201, &transport.Message{MessageType: transport.MessageTypeCall,
		Action: action, MessageId: messageId, RequestPayload: json.RawMessage(payload)})
	for _, response := range f.responses() {
		if response.MessageId == messageId {
			require.Equal(t, transport.MessageTypeCallResult, response.MessageType, "%s: %s", action, response.ErrorDescription)
			return response.ResponsePayload
		}
	}
	require.Failf(t, "no answer", "%s %s", action, messageId)
	return nil
}

// transactionEvent is a TransactionEvent of the OCPP 2.0.1 station; stoppedReason is
// left out when it is "".
func transactionEvent(eventType string, seqNo int, transactionId string, remoteStartId *int, stoppedReason string) string {
	info := fmt.Sprintf(`"transactionId":%q,"chargingState":"Charging"`, transactionId)
	if remoteStartId != nil {
		info += fmt.Sprintf(`,"remoteStartId":%d`, *remoteStartId)
	}
	if stoppedReason != "" {
		info += fmt.Sprintf(`,"stoppedReason":%q`, stoppedReason)
	}
	return fmt.Sprintf(`{"eventType":%q,"timestamp":"2026-11-27T12:00:%02dZ","triggerReason":"RemoteStart","seqNo":%d,`+
		`"transactionInfo":{%s},"evse":{"id":1,"connectorId":1},"idToken":{"idToken":"DEADBEEF","type":"ISO14443"}}`,
		eventType, seqNo, seqNo, info)
}

// A RequestStartTransaction that the station accepted waits for the transaction that the
// station reports with its remoteStartId, and a RequestStopTransaction for the end of
// its transaction; a charge station whose tenant is suspended is no different.
func TestARequestStartAndStopAreFollowedThroughTheRouterOfOcpp201(t *testing.T) {
	answers := map[bool][]string{}
	for name, suspended := range map[string]bool{"active tenant": false, "suspended tenant": true} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			f := newFixture(t)
			resolver := &tenancy.Resolver{Stations: f.store}
			if suspended {
				require.NoError(t, f.store.PutTenant(ctx, &store.Tenant{OrgId: testOrgId, Path: store.OrgPathLabel(testOrgId),
					Slug: "tenant-a", OrgKey: "k7f2", Hostnames: []string{"a.example"}}))
				found, err := f.store.SetTenantStatus(ctx, testOrgId, store.TenantStatusSuspended)
				require.NoError(t, err)
				require.True(t, found)
				require.NoError(t, f.store.SetChargeStationAuth(ctx, testStation201, &store.ChargeStationAuth{OrgId: testOrgId}))
				resolver = &tenancy.Resolver{Mode: tenancy.ModeMulti, Tenants: f.store, Stations: f.store}
				f.service.Registry = f.store
			}
			router := f.router201(resolver)

			start := f.enqueueFor(testStation201, "RequestStartTransaction",
				`{"idToken":{"idToken":"DEADBEEF","type":"ISO14443"},"evseId":1}`)
			require.NotNil(t, start.RequestId, "the manager gave it a remoteStartId")
			remoteStartId := *start.RequestId
			sent := f.waitStatus(start.Id, store.CommandStatusSent)
			router.Handle(ctx, testStation201, result(sent, `{"status":"Accepted"}`))
			f.waitStatus(start.Id, store.CommandStatusAccepted)
			assert.Equal(t, commands.ProgressAwaitingTransaction, f.progress(start.Id).State)

			other := remoteStartId + 1
			answer := call201(t, f, router, "TransactionEvent", "te-0", transactionEvent("Started", 0, "tx-other", &other, ""))
			answers[suspended] = append(answers[suspended], string(answer))
			call201(t, f, router, "TransactionEvent", "te-00", transactionEvent("Started", 0, "tx-none", nil, ""))
			assert.Equal(t, commands.ProgressAwaitingTransaction, f.progress(start.Id).State,
				"a transaction with another remoteStartId, or none, is not the one of the remote start")

			answer = call201(t, f, router, "TransactionEvent", "te-1", transactionEvent("Started", 0, "tx-1", &remoteStartId, ""))
			answers[suspended] = append(answers[suspended], string(answer))
			transaction, err := f.store.FindTransaction(ctx, testStation201, "tx-1")
			require.NoError(t, err)
			require.NotNil(t, transaction, "the transaction is stored as ever")
			assert.Equal(t, &remoteStartId, transaction.RemoteStartId)
			assert.Equal(t, &commands.Progress{State: commands.ProgressTransactionStarted, TransactionId: "tx-1"},
				f.progress(start.Id), "the remote start shows the transaction it began")

			began, err := commands.RemoteStartOf(ctx, f.store, testStation201, "tx-1")
			require.NoError(t, err)
			require.NotNil(t, began)
			assert.Equal(t, start.Id, began.Id)

			call201(t, f, router, "TransactionEvent", "te-2", transactionEvent("Updated", 1, "tx-1", &remoteStartId, ""))
			assert.Equal(t, "tx-1", f.progress(start.Id).TransactionId, "linked once")

			stop := f.enqueueFor(testStation201, "RequestStopTransaction", `{"transactionId":"tx-1"}`)
			sent = f.waitStatus(stop.Id, store.CommandStatusSent)
			router.Handle(ctx, testStation201, result(sent, `{"status":"Accepted"}`))
			f.waitStatus(stop.Id, store.CommandStatusAccepted)
			assert.Equal(t, commands.ProgressAwaitingStop, f.progress(stop.Id).State)

			call201(t, f, router, "TransactionEvent", "te-3", transactionEvent("Ended", 2, "tx-other", &other, "Remote"))
			assert.Equal(t, commands.ProgressAwaitingStop, f.progress(stop.Id).State, "another transaction ended")

			answer = call201(t, f, router, "TransactionEvent", "te-4", transactionEvent("Ended", 3, "tx-1", &remoteStartId, "Remote"))
			answers[suspended] = append(answers[suspended], string(answer))

			assert.Equal(t, &commands.Progress{State: commands.ProgressTransactionStopped, TransactionId: "tx-1", StopReason: "Remote"},
				f.progress(stop.Id))
			transaction, err = f.store.FindTransaction(ctx, testStation201, "tx-1")
			require.NoError(t, err)
			assert.Greater(t, transaction.EndedSeqNo, 0, "the transaction is ended as ever")

			var progress []string
			for _, ev := range f.progressEvents() {
				data := eventstest.Data[events.CommandProgressData](t, ev)
				var p commands.Progress
				require.NoError(t, json.Unmarshal(data.Progress, &p))
				progress = append(progress, data.Action+" "+string(p.State))
			}
			assert.Equal(t, []string{
				"RequestStartTransaction awaiting_transaction",
				"RequestStartTransaction transaction_started",
				"RequestStopTransaction awaiting_stop",
				"RequestStopTransaction transaction_stopped",
			}, progress, "one command.progress event per step, in order")
		})
	}
	require.Len(t, answers[false], 3)
	assert.Equal(t, answers[false], answers[true], "the station of a suspended tenant gets the same answers")
}
