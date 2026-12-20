// SPDX-License-Identifier: Apache-2.0

package commands_test

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/thoughtworks/maeve-csms/manager/commands"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/transport"
)

func TestAnOcpp201CommandIsSentWithTheCallMakerOfOcpp201(t *testing.T) {
	f := newFixture(t)
	cmd := f.enqueueFor(testStation201, "Reset", `{"type":"Immediate"}`)
	assert.Equal(t, "ocpp2.0.1", cmd.OcppVersion, "the version of the station")

	sent := f.waitSent(1)
	assert.Equal(t, transport.OcppVersion201, sent[0].version)
	assert.Equal(t, testStation201, sent[0].stationKey)
	assert.Equal(t, "Reset", sent[0].msg.Action)
	assert.Equal(t, cmd.Id, sent[0].msg.MessageId)
	assert.JSONEq(t, `{"type":"Immediate"}`, string(sent[0].msg.RequestPayload))

	require.True(t, f.dispatcher.ObserveCallResult(context.Background(), testStation201,
		result(f.get(cmd.Id), `{"status":"Scheduled"}`)))
	assert.Equal(t, store.CommandStatusAccepted, f.get(cmd.Id).Status, "Scheduled is accepted")
}

func TestTheReserveNowOfOcpp201IsSent(t *testing.T) {
	f := newFixture(t)
	cmd := f.enqueueFor(testStation201, "ReserveNow",
		`{"id":7,"expiryDateTime":"2026-11-27T13:00:00Z","idToken":{"idToken":"DEADBEEF","type":"ISO14443"}}`)

	sent := f.waitSent(1)
	assert.Equal(t, "ReserveNow", sent[0].msg.Action)
	assert.Equal(t, ptr(7), f.get(cmd.Id).RequestId, "the id of the reservation")
}

// Only the manager sends the cost so far of a transaction and a signed certificate: a
// caller of the API cannot queue them, the flows of the manager still can.
func TestAnInternalActionIsRefusedOnlyWhenACallerAsksForIt(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	for action, payload := range map[string]string{
		"CostUpdated":       `{"totalCost":1.5,"transactionId":"tx-1"}`,
		"CertificateSigned": `{"certificateChain":"-----BEGIN CERTIFICATE-----"}`,
	} {
		_, err := f.service.EnqueueRequested(ctx, &store.Command{OrgId: testOrgId, StationKey: testStation201,
			Action: action, Payload: json.RawMessage(payload)})
		assert.ErrorIs(t, err, commands.ErrInternalAction, action)
	}
	_, total, err := f.store.ListCommands(ctx, store.CommandFilter{})
	require.NoError(t, err)
	assert.Zero(t, total, "nothing is stored")

	cost := f.enqueueFor(testStation201, "CostUpdated", `{"totalCost":1.5,"transactionId":"tx-1"}`)
	assert.Equal(t, "CostUpdated", f.get(cost.Id).Action, "the manager still queues it")

	requested, err := f.service.EnqueueRequested(ctx, &store.Command{OrgId: testOrgId, StationKey: testStation201,
		Action: "ClearCache", Payload: json.RawMessage(`{}`)})
	require.NoError(t, err, "an action that is not internal")
	assert.Equal(t, "ClearCache", requested.Action)

	// OCPP 1.6 has no internal actions
	_, err = f.service.EnqueueRequested(ctx, &store.Command{OrgId: testOrgId, StationKey: testStation,
		Action: "CertificateSigned", Payload: json.RawMessage(`{"certificateChain":"-----BEGIN CERTIFICATE-----"}`)})
	assert.NoError(t, err)
}

func TestTheRequestIdOfAnOcpp201CommandIsStoredAndFound(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	given := f.enqueueFor(testStation201, "GetLog",
		`{"logType":"DiagnosticsLog","requestId":4711,"log":{"remoteLocation":"ftp://logs.example.com/"}}`)
	assert.Equal(t, ptr(4711), given.RequestId)
	assert.JSONEq(t, `{"logType":"DiagnosticsLog","requestId":4711,"log":{"remoteLocation":"ftp://logs.example.com/"}}`,
		string(given.Payload), "kept as the caller gave it")

	filled := f.enqueueFor(testStation201, "GetBaseReport", `{"reportBase":"FullInventory"}`)
	require.NotNil(t, filled.RequestId)
	var payload struct {
		RequestId *int `json:"requestId"`
	}
	require.NoError(t, json.Unmarshal(filled.Payload, &payload))
	assert.Equal(t, filled.RequestId, payload.RequestId, "the payload sent has the request id that is stored")

	found, err := f.store.FindCommandByRequestId(ctx, testStation201, "GetLog", 4711)
	require.NoError(t, err)
	require.NotNil(t, found)
	assert.Equal(t, given.Id, found.Id)

	found, err = f.store.FindCommandByRequestId(ctx, testStation201, "GetBaseReport", *filled.RequestId)
	require.NoError(t, err)
	require.NotNil(t, found)
	assert.Equal(t, filled.Id, found.Id)

	reset := f.enqueueFor(testStation201, "Reset", `{"type":"Immediate"}`)
	assert.Nil(t, reset.RequestId, "an action without a request id")
}

func TestAnAcceptedRequestStartTransactionIsLinkedToTheTransactionWithItsRemoteStartId(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	cmd := f.answeredFor(testStation201, "RequestStartTransaction",
		`{"idToken":{"idToken":"DEADBEEF","type":"ISO14443"},"remoteStartId":77,"evseId":1}`, `{"status":"Accepted"}`)
	require.Equal(t, store.CommandStatusAccepted, cmd.Status)
	assert.Equal(t, ptr(77), cmd.RequestId)
	assert.Equal(t, &commands.Progress{State: commands.ProgressAwaitingTransaction, Deadline: at(5 * time.Minute)},
		f.progress(cmd.Id))
	f.assertOneProgressEvent(cmd)

	f.clock.Step(time.Minute)
	for name, start := range map[string]func(){
		"other remote start id": func() { f.tracker.OnRemoteStartId(ctx, testStation201, 78, "tx-201") },
		"other station":         func() { f.tracker.OnRemoteStartId(ctx, "k7f2.CP002", 77, "tx-201") },
	} {
		start()
		assert.Equal(t, commands.ProgressAwaitingTransaction, f.progress(cmd.Id).State, name)
		f.assertNoProgressEvent()
	}

	f.tracker.OnRemoteStartId(ctx, testStation201, 77, "tx-201")

	assert.Equal(t, &commands.Progress{State: commands.ProgressTransactionStarted, TransactionId: "tx-201"}, f.progress(cmd.Id))
	f.assertOneProgressEvent(cmd)

	began, err := commands.RemoteStartOf(ctx, f.store, testStation201, "tx-201")
	require.NoError(t, err)
	require.NotNil(t, began)
	assert.Equal(t, cmd.Id, began.Id)

	t.Run("a remote start begins one transaction", func(t *testing.T) {
		f.tracker.OnRemoteStartId(ctx, testStation201, 77, "tx-202")
		assert.Equal(t, "tx-201", f.progress(cmd.Id).TransactionId)
		f.assertNoProgressEvent()
	})
}

func TestTheNewestRequestStartTransactionWithTheRemoteStartIdIsLinked(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	payload := `{"idToken":{"idToken":"DEADBEEF","type":"ISO14443"},"remoteStartId":5}`
	first := f.answeredFor(testStation201, "RequestStartTransaction", payload, `{"status":"Accepted"}`)
	f.clock.Step(time.Second)
	second := f.answeredFor(testStation201, "RequestStartTransaction", payload, `{"status":"Accepted"}`)
	f.progressEvents()

	f.tracker.OnRemoteStartId(ctx, testStation201, 5, "tx-1")

	assert.Equal(t, commands.ProgressAwaitingTransaction, f.progress(first.Id).State)
	assert.Equal(t, commands.ProgressTransactionStarted, f.progress(second.Id).State)
	f.assertOneProgressEvent(second)
}

func TestARequestStartTransactionWithoutTransactionEndsAfterItsWindow(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	cmd := f.answeredFor(testStation201, "RequestStartTransaction",
		`{"idToken":{"idToken":"DEADBEEF","type":"ISO14443"},"remoteStartId":5}`, `{"status":"Accepted"}`)
	stop := f.answeredFor(testStation201, "RequestStopTransaction", `{"transactionId":"tx-9"}`, `{"status":"Accepted"}`)
	f.progressEvents()

	f.clock.Step(5*time.Minute + time.Second)
	require.NoError(t, f.tracker.Sweep(ctx))

	assert.Equal(t, commands.ProgressNoTransaction, f.progress(cmd.Id).State)
	assert.Equal(t, commands.ProgressStopNotConfirmed, f.progress(stop.Id).State)

	f.tracker.OnRemoteStartId(ctx, testStation201, 5, "tx-1")
	assert.Equal(t, commands.ProgressNoTransaction, f.progress(cmd.Id).State, "too late")
}

func TestAnAcceptedRequestStopTransactionRecordsTheEndOfItsTransaction(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	cmd := f.answeredFor(testStation201, "RequestStopTransaction", `{"transactionId":"tx-9"}`, `{"status":"Accepted"}`)
	assert.Equal(t, &commands.Progress{State: commands.ProgressAwaitingStop, Deadline: at(2 * time.Minute)}, f.progress(cmd.Id))
	f.assertOneProgressEvent(cmd)

	f.tracker.OnTransactionEnded(ctx, testStation201, "tx-8", "Remote")
	f.tracker.OnTransactionEnded(ctx, "k7f2.CP002", "tx-9", "Remote")
	assert.Equal(t, commands.ProgressAwaitingStop, f.progress(cmd.Id).State)
	f.assertNoProgressEvent()

	f.tracker.OnTransactionEnded(ctx, testStation201, "tx-9", "Remote")

	assert.Equal(t, &commands.Progress{State: commands.ProgressTransactionStopped, TransactionId: "tx-9", StopReason: "Remote"},
		f.progress(cmd.Id))
	f.assertOneProgressEvent(cmd)

	began, err := commands.RemoteStartOf(ctx, f.store, testStation201, "tx-9")
	require.NoError(t, err)
	assert.Nil(t, began, "a remote stop did not begin the transaction")
}

// The ChangeAvailability of OCPP 2.0.1 is not followed to its status yet, and the
// actions of OCPP 1.6 are not followed when an OCPP 2.0.1 command has their name.
func TestAnAcceptedChangeAvailabilityOfOcpp201IsNotFollowed(t *testing.T) {
	f := newFixture(t)
	cmd := f.answeredFor(testStation201, "ChangeAvailability", `{"operationalStatus":"Inoperative"}`, `{"status":"Accepted"}`)
	assert.Equal(t, store.CommandStatusAccepted, cmd.Status)
	assert.Nil(t, f.get(cmd.Id).Progress)
	f.assertNoProgressEvent()
}
