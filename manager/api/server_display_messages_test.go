// SPDX-License-Identifier: Apache-2.0

package api_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/thoughtworks/maeve-csms/manager/api"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/transport"
)

// putDisplayMessage stores a display message of the charge station.
func putDisplayMessage(t *testing.T, f *commandsFixture, csId string, id int, content, syncStatus string) {
	t.Helper()
	require.NoError(t, f.engine.SetDisplayMessage(context.Background(), &store.DisplayMessage{
		ChargeStationId: csId, Id: id, Priority: store.MessagePriorityNormalCycle,
		Message:    store.MessageContent{Format: store.MessageFormatUTF8, Content: content},
		SyncStatus: syncStatus, Source: store.DisplayMessageSourceCsms,
	}))
}

// displayMessagesOf returns the display messages of the charge station as the API lists
// them.
func displayMessagesOf(t *testing.T, f *commandsFixture, csId string) []api.StationDisplayMessage {
	t.Helper()
	rr := f.call(stationReader(), http.MethodGet, "/cs/"+csId+"/display-messages", "")
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	return decode[api.DisplayMessagesResponse](t, rr).Messages
}

// answerWith answers every call with the same payload.
func answerWith(payload string) func(*transport.Message) string {
	return func(*transport.Message) string { return payload }
}

func TestSetDisplayMessageQueuesSetDisplayMessage(t *testing.T) {
	f := newWrappersFixture(t)
	putDisplayMessage(t, f, stationOfA201, 3, "Hello", store.DisplayMessageAccepted)

	rr := f.call(commandCaller(), http.MethodPost, "/cs/"+stationOfA201+"/display-message",
		`{"message":{"priority":"InFront","message":{"format":"UTF8","content":"Welcome"},"display":{"name":"Display","evse":{"id":1}}}}`)
	require.Equal(t, http.StatusAccepted, rr.Code, rr.Body.String())
	set := decode[api.SetDisplayMessageResponse](t, rr)
	assert.Equal(t, 4, set.MessageId, "the next free id of the charge station")
	assert.Equal(t, api.BasePath+"/commands/"+set.CommandId.String(), rr.Header().Get("Location"))
	assert.Equal(t, ptr("user:test"), f.stored(t, set.CommandId.String()).Actor)

	messages := displayMessagesOf(t, f, stationOfA201)
	require.Len(t, messages, 2)
	pending := messages[1]
	assert.Equal(t, 4, pending.Id)
	assert.Equal(t, api.StationDisplayMessageSyncStatusPending, pending.SyncStatus)
	assert.Equal(t, api.Csms, pending.Source)
	assert.Equal(t, &set.CommandId, pending.CommandId)
	assert.Equal(t, &api.DeviceModelComponent{Name: "Display", Evse: &api.DeviceModelEvse{Id: 1}}, pending.Display)

	calls := answerInTurn(t, f, 1, answerWith(`{"status":"Accepted"}`))
	assert.Equal(t, "SetDisplayMessage", calls[0].Action)
	assert.Equal(t, set.CommandId.String(), calls[0].MessageId)
	assert.JSONEq(t, `{"message":{"id":4,"priority":"InFront","message":{"format":"UTF8","content":"Welcome"},`+
		`"display":{"name":"Display","evse":{"id":1}}}}`, string(calls[0].RequestPayload))
	assert.Equal(t, api.StationDisplayMessageSyncStatusAccepted, displayMessagesOf(t, f, stationOfA201)[1].SyncStatus)

	// a message with the id of a stored message replaces it
	rr = f.call(commandCaller(), http.MethodPost, "/cs/"+stationOfA201+"/display-message",
		`{"message":{"id":3,"priority":"NormalCycle","state":"Charging","message":{"format":"ASCII","content":"Charging"}}}`)
	require.Equal(t, http.StatusAccepted, rr.Code, rr.Body.String())
	assert.Equal(t, 3, decode[api.SetDisplayMessageResponse](t, rr).MessageId)
	answerInTurn(t, f, 2, answerWith(`{"status":"NotSupportedState"}`))
	replaced := displayMessagesOf(t, f, stationOfA201)[0]
	assert.Equal(t, "Charging", replaced.Message.Content)
	assert.Equal(t, api.StationDisplayMessageSyncStatusRejected, replaced.SyncStatus)
	assert.Equal(t, ptr("NotSupportedState"), replaced.SyncError)
}

func TestGetDisplayMessagesWithRefreshQueuesGetDisplayMessages(t *testing.T) {
	f := newWrappersFixture(t)
	putDisplayMessage(t, f, stationOfA201, 1, "Hello", store.DisplayMessageAccepted)

	rr := f.call(stationReader(), http.MethodGet, "/cs/"+stationOfA201+"/display-messages?priority=NormalCycle", "")
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	got := decode[api.DisplayMessagesResponse](t, rr)
	require.Len(t, got.Messages, 1)
	assert.Equal(t, "Hello", got.Messages[0].Message.Content)
	assert.Nil(t, got.CommandId)

	rr = f.call(stationReader(), http.MethodGet, "/cs/"+stationOfA201+"/display-messages?refresh=true", "")
	assert.Equal(t, http.StatusForbidden, rr.Code, "a refresh sends a command: %s", rr.Body.String())
	assert.Empty(t, f.sentCalls())

	rr = f.call(commandCaller(), http.MethodGet, "/cs/"+stationOfA201+"/display-messages?refresh=true&priority=InFront", "")
	require.Equal(t, http.StatusAccepted, rr.Code, rr.Body.String())
	refreshed := decode[api.DisplayMessagesResponse](t, rr)
	require.NotNil(t, refreshed.CommandId)
	require.NotNil(t, refreshed.RequestId, "the manager gave the request a request id")
	assert.Empty(t, refreshed.Messages, "the stored messages with the filter")
	assert.Equal(t, api.BasePath+"/commands/"+refreshed.CommandId.String(), rr.Header().Get("Location"))

	calls := answerInTurn(t, f, 1, answerWith(`{"status":"Accepted"}`))
	assert.Equal(t, "GetDisplayMessages", calls[0].Action)
	assert.JSONEq(t, fmt.Sprintf(`{"requestId":%d,"priority":"InFront"}`, *refreshed.RequestId), string(calls[0].RequestPayload))
}

func TestClearDisplayMessageQueuesClearDisplayMessage(t *testing.T) {
	f := newWrappersFixture(t)
	putDisplayMessage(t, f, stationOfA201, 5, "Bye", store.DisplayMessageAccepted)

	rr := f.call(commandCaller(), http.MethodDelete, "/cs/"+stationOfA201+"/display-message/9", "")
	assert.Equal(t, http.StatusNotFound, rr.Code, "an unknown message: %s", rr.Body.String())

	rr = f.call(commandCaller(), http.MethodDelete, "/cs/"+stationOfA201+"/display-message/5", "")
	require.Equal(t, http.StatusAccepted, rr.Code, rr.Body.String())
	cleared := decode[api.DisplayMessageCommandResponse](t, rr)
	assert.Equal(t, api.BasePath+"/commands/"+cleared.CommandId.String(), rr.Header().Get("Location"))
	clearing := displayMessagesOf(t, f, stationOfA201)
	require.Len(t, clearing, 1)
	assert.Equal(t, api.StationDisplayMessageSyncStatusClearing, clearing[0].SyncStatus)
	assert.Equal(t, &cleared.CommandId, clearing[0].CommandId)

	calls := answerInTurn(t, f, 1, answerWith(`{"status":"Accepted"}`))
	assert.Equal(t, "ClearDisplayMessage", calls[0].Action)
	assert.JSONEq(t, `{"id":5}`, string(calls[0].RequestPayload))
	assert.Empty(t, displayMessagesOf(t, f, stationOfA201))
}

func TestDisplayMessageCommandsAreOnlyForOcpp201ChargeStationsThatBooted(t *testing.T) {
	for _, op := range []struct{ method, path, body string }{
		{http.MethodPost, "/cs/%s/display-message", `{"message":{"priority":"NormalCycle","message":{"format":"UTF8","content":"Hi"}}}`},
		{http.MethodDelete, "/cs/%s/display-message/1", ""},
		{http.MethodGet, "/cs/%s/display-messages?refresh=true", ""},
	} {
		t.Run(op.method+" "+op.path, func(t *testing.T) {
			f := newWrappersFixture(t)

			rr := f.call(commandCaller(), op.method, fmt.Sprintf(op.path, stationOfA), op.body)
			require.Equal(t, http.StatusBadRequest, rr.Code, "OCPP 1.6: %s", rr.Body.String())
			assert.Contains(t, rr.Body.String(), "station_version_unsupported")

			rr = f.call(commandCaller(), op.method, fmt.Sprintf(op.path, stationOfAWithoutBoot), op.body)
			require.Equal(t, http.StatusConflict, rr.Code, "never booted: %s", rr.Body.String())
			assert.Contains(t, rr.Body.String(), "station_version_unsupported")

			rr = f.call(commandCaller(), op.method, fmt.Sprintf(op.path, "aaaa.UNKNOWN"), op.body)
			assert.Equal(t, http.StatusNotFound, rr.Code, rr.Body.String())

			assert.Empty(t, f.sentCalls())
			assert.Equal(t, 0, f.storedCommands(t))
		})
	}

	f := newWrappersFixture(t)
	rr := f.call(stationReader(), http.MethodGet, "/cs/"+stationOfA+"/display-messages", "")
	assert.Equal(t, http.StatusBadRequest, rr.Code, "OCPP 1.6: %s", rr.Body.String())
	assert.Empty(t, displayMessagesOf(t, f, stationOfAWithoutBoot), "the stored messages of a charge station that never booted")
}

// refusingCommands is a command store that stores no command.
type refusingCommands struct {
	store.CommandStore
}

func (refusingCommands) CreateCommand(context.Context, *store.Command) error {
	return errors.New("the command store is not reachable")
}

func TestDisplayMessagesStayAsTheyWereWhenTheCommandIsNotQueued(t *testing.T) {
	f := newWrappersFixture(t)
	putDisplayMessage(t, f, stationOfA201, 2, "Hello", store.DisplayMessageAccepted)
	before := displayMessagesOf(t, f, stationOfA201)
	f.service.Store = refusingCommands{f.engine}

	rr := f.call(commandCaller(), http.MethodPost, "/cs/"+stationOfA201+"/display-message",
		`{"message":{"priority":"NormalCycle","message":{"format":"UTF8","content":"New"}}}`)
	assert.Equal(t, http.StatusInternalServerError, rr.Code, rr.Body.String())
	rr = f.call(commandCaller(), http.MethodPost, "/cs/"+stationOfA201+"/display-message",
		`{"message":{"id":2,"priority":"AlwaysFront","message":{"format":"UTF8","content":"Replaced"}}}`)
	assert.Equal(t, http.StatusInternalServerError, rr.Code, rr.Body.String())
	rr = f.call(commandCaller(), http.MethodDelete, "/cs/"+stationOfA201+"/display-message/2", "")
	assert.Equal(t, http.StatusInternalServerError, rr.Code, rr.Body.String())

	assert.Equal(t, before, displayMessagesOf(t, f, stationOfA201), "no pending message is left, the stored one is as it was")
	assert.Empty(t, f.sentCalls())
}

func TestDisplayMessagesOfAChargeStationOfASuspendedTenantAreRefreshed(t *testing.T) {
	// reading, and the command that it sends, stay possible for a suspended tenant
	f := newWrappersFixture(t)
	f.setTenantStatus(t, orgA, store.TenantStatusSuspended)

	rr := f.call(commandCaller(), http.MethodGet, "/cs/"+stationOfA201+"/display-messages?refresh=true", "")
	require.Equal(t, http.StatusAccepted, rr.Code, rr.Body.String())
	assert.Equal(t, "GetDisplayMessages", answerInTurn(t, f, 1, answerWith(`{"status":"Accepted"}`))[0].Action)
}
