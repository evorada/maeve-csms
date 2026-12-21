// SPDX-License-Identifier: Apache-2.0

package ocpp201_test

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/thoughtworks/maeve-csms/manager/handlers"
	"github.com/thoughtworks/maeve-csms/manager/handlers/ocpp201"
	types "github.com/thoughtworks/maeve-csms/manager/ocpp/ocpp201"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/store/inmemory"
	"k8s.io/utils/clock"
)

const (
	displayCommandId      = "0193b2c4-0000-7000-8000-00000000e001"
	otherDisplayCommandId = "0193b2c4-0000-7000-8000-00000000e002"
	displayOrgId          = "0193b2c4-0000-7000-8000-00000000e0a1"
)

func messageInfo(id int, content string) types.MessageInfoType {
	return types.MessageInfoType{Id: id, Priority: types.MessagePriorityEnumTypeNormalCycle,
		Message: types.MessageContentType{Format: types.MessageFormatEnumTypeUTF8, Content: content}}
}

// storeDisplayMessage stores a display message of the station.
func storeDisplayMessage(t *testing.T, engine *inmemory.Store, station string, id int, content, syncStatus, source string, commandId *string) {
	t.Helper()
	require.NoError(t, engine.SetDisplayMessage(context.Background(), &store.DisplayMessage{
		ChargeStationId: station, Id: id, Priority: store.MessagePriorityNormalCycle,
		Message:    store.MessageContent{Format: store.MessageFormatUTF8, Content: content},
		SyncStatus: syncStatus, Source: source, CommandId: commandId,
	}))
}

func displayMessage(t *testing.T, engine *inmemory.Store, station string, id int) *store.DisplayMessage {
	t.Helper()
	m, err := engine.GetDisplayMessage(context.Background(), station, id)
	require.NoError(t, err)
	return m
}

// The answer of the station to the SetDisplayMessage of a command settles the pending
// message of the command: accepted, or rejected with the status of the answer.
func TestSetDisplayMessageResultSettlesThePendingMessageOfTheCommand(t *testing.T) {
	for status, want := range map[types.DisplayMessageStatusEnumType]string{
		types.DisplayMessageStatusEnumTypeAccepted:             store.DisplayMessageAccepted,
		types.DisplayMessageStatusEnumTypeNotSupportedPriority: store.DisplayMessageRejected,
		types.DisplayMessageStatusEnumTypeUnknownTransaction:   store.DisplayMessageRejected,
	} {
		t.Run(string(status), func(t *testing.T) {
			ctx := handlers.WithMessageId(context.Background(), displayCommandId)
			engine := inmemory.NewStore(clock.RealClock{})
			storeDisplayMessage(t, engine, "cs001", 7, "Welcome", store.DisplayMessagePending, store.DisplayMessageSourceCsms, makePtr(displayCommandId))

			require.NoError(t, ocpp201.SetDisplayMessageResultHandler{Store: engine}.HandleCallResult(ctx, "cs001",
				&types.SetDisplayMessageRequestJson{Message: messageInfo(7, "Welcome")},
				&types.SetDisplayMessageResponseJson{Status: status}, nil))

			m := displayMessage(t, engine, "cs001", 7)
			require.NotNil(t, m)
			assert.Equal(t, want, m.SyncStatus)
			assert.Equal(t, "Welcome", m.Message.Content)
			if want == store.DisplayMessageRejected {
				assert.Equal(t, makePtr(string(status)), m.SyncError)
			} else {
				assert.Nil(t, m.SyncError)
			}
		})
	}
}

// An accepted SetDisplayMessage that no stored message waits for (sent outside the
// queue) is stored as a message of the manager; a refused one is not stored, and a
// message that waits for its own command is left alone.
func TestSetDisplayMessageResultWithoutAPendingMessage(t *testing.T) {
	ctx := handlers.WithMessageId(context.Background(), displayCommandId)
	engine := inmemory.NewStore(clock.RealClock{})
	handler := ocpp201.SetDisplayMessageResultHandler{Store: engine}

	require.NoError(t, handler.HandleCallResult(ctx, "cs001", &types.SetDisplayMessageRequestJson{Message: messageInfo(1, "Hello")},
		&types.SetDisplayMessageResponseJson{Status: types.DisplayMessageStatusEnumTypeAccepted}, nil))
	m := displayMessage(t, engine, "cs001", 1)
	require.NotNil(t, m)
	assert.Equal(t, store.DisplayMessageAccepted, m.SyncStatus)
	assert.Equal(t, store.DisplayMessageSourceCsms, m.Source)
	assert.Equal(t, makePtr(displayCommandId), m.CommandId)

	require.NoError(t, handler.HandleCallResult(ctx, "cs001", &types.SetDisplayMessageRequestJson{Message: messageInfo(2, "No")},
		&types.SetDisplayMessageResponseJson{Status: types.DisplayMessageStatusEnumTypeRejected}, nil))
	assert.Nil(t, displayMessage(t, engine, "cs001", 2))

	storeDisplayMessage(t, engine, "cs001", 3, "Mine", store.DisplayMessagePending, store.DisplayMessageSourceCsms, makePtr(otherDisplayCommandId))
	require.NoError(t, handler.HandleCallResult(ctx, "cs001", &types.SetDisplayMessageRequestJson{Message: messageInfo(3, "Other")},
		&types.SetDisplayMessageResponseJson{Status: types.DisplayMessageStatusEnumTypeAccepted}, nil))
	m = displayMessage(t, engine, "cs001", 3)
	assert.Equal(t, store.DisplayMessagePending, m.SyncStatus)
	assert.Equal(t, "Mine", m.Message.Content)
}

// Accepted and Unknown both remove the message; a CallError puts the message back as it
// was before the clearing.
func TestClearDisplayMessageResult(t *testing.T) {
	for _, status := range []types.ClearMessageStatusEnumType{types.ClearMessageStatusEnumTypeAccepted, types.ClearMessageStatusEnumTypeUnknown} {
		t.Run(string(status), func(t *testing.T) {
			ctx := handlers.WithMessageId(context.Background(), displayCommandId)
			engine := inmemory.NewStore(clock.RealClock{})
			storeDisplayMessage(t, engine, "cs001", 4, "Bye", store.DisplayMessageClearing, store.DisplayMessageSourceCsms, makePtr(displayCommandId))

			require.NoError(t, ocpp201.ClearDisplayMessageResultHandler{Store: engine}.HandleCallResult(ctx, "cs001",
				&types.ClearDisplayMessageRequestJson{Id: 4}, &types.ClearDisplayMessageResponseJson{Status: status}, nil))
			assert.Nil(t, displayMessage(t, engine, "cs001", 4))
		})
	}

	t.Run("a message set again in the meantime stays", func(t *testing.T) {
		ctx := handlers.WithMessageId(context.Background(), displayCommandId)
		engine := inmemory.NewStore(clock.RealClock{})
		storeDisplayMessage(t, engine, "cs001", 4, "New", store.DisplayMessagePending, store.DisplayMessageSourceCsms, makePtr(otherDisplayCommandId))
		require.NoError(t, ocpp201.ClearDisplayMessageResultHandler{Store: engine}.HandleCallResult(ctx, "cs001",
			&types.ClearDisplayMessageRequestJson{Id: 4}, &types.ClearDisplayMessageResponseJson{Status: types.ClearMessageStatusEnumTypeAccepted}, nil))
		assert.NotNil(t, displayMessage(t, engine, "cs001", 4))
	})

	t.Run("CallError", func(t *testing.T) {
		ctx := context.Background()
		engine := inmemory.NewStore(clock.RealClock{})
		handler := ocpp201.ClearDisplayMessageResultHandler{Store: engine}
		storeDisplayMessage(t, engine, "cs001", 4, "Bye", store.DisplayMessageClearing, store.DisplayMessageSourceCsms, makePtr(displayCommandId))
		storeDisplayMessage(t, engine, "cs001", 5, "Theirs", store.DisplayMessageClearing, store.DisplayMessageSourceStation, makePtr(displayCommandId))
		for _, id := range []int{4, 5} {
			require.NoError(t, handler.HandleCallError(ctx, "cs001", &types.ClearDisplayMessageRequestJson{Id: id},
				&handlers.CallError{MessageId: displayCommandId, Action: "ClearDisplayMessage"}, nil))
		}
		assert.Equal(t, store.DisplayMessageAccepted, displayMessage(t, engine, "cs001", 4).SyncStatus)
		assert.Equal(t, store.DisplayMessageReported, displayMessage(t, engine, "cs001", 5).SyncStatus)
	})
}

// createGetDisplayMessages stores the GetDisplayMessages command of a report.
func createGetDisplayMessages(t *testing.T, engine *inmemory.Store, station string, requestId int, payload types.GetDisplayMessagesRequestJson) {
	t.Helper()
	payload.RequestId = requestId
	raw, err := json.Marshal(payload)
	require.NoError(t, err)
	require.NoError(t, engine.CreateCommand(context.Background(), &store.Command{
		Id: displayCommandId, OrgId: displayOrgId, StationKey: station, Action: "GetDisplayMessages", Payload: raw,
		Status: store.CommandStatusQueued, RequestId: &requestId, Actor: makePtr("user:test"), CreatedAt: time.Now(),
		ExpiresAt: time.Now().Add(time.Hour),
	}))
}

// The parts of the answer to a GetDisplayMessages without a filter are stored; the last
// one removes the messages of the station that the report did not name and marks those of
// the manager that it did not name as missing.
func TestNotifyDisplayMessagesReconcilesAnUnfilteredReport(t *testing.T) {
	ctx := context.Background()
	engine := inmemory.NewStore(clock.RealClock{})
	handler := ocpp201.NotifyDisplayMessagesHandler{Store: engine, Commands: engine}
	createGetDisplayMessages(t, engine, "cs001", 31, types.GetDisplayMessagesRequestJson{})
	storeDisplayMessage(t, engine, "cs001", 1, "Ours, reported", store.DisplayMessageAccepted, store.DisplayMessageSourceCsms, nil)
	storeDisplayMessage(t, engine, "cs001", 2, "Ours, gone", store.DisplayMessageAccepted, store.DisplayMessageSourceCsms, nil)
	storeDisplayMessage(t, engine, "cs001", 3, "Theirs, gone", store.DisplayMessageReported, store.DisplayMessageSourceStation, nil)
	storeDisplayMessage(t, engine, "cs002", 3, "Another station", store.DisplayMessageReported, store.DisplayMessageSourceStation, nil)

	_, err := handler.HandleCall(ctx, "cs001", &types.NotifyDisplayMessagesRequestJson{RequestId: 31, Tbc: makePtr(true),
		MessageInfo: []types.MessageInfoType{messageInfo(1, "Ours, as the station has it")}})
	require.NoError(t, err)
	assert.NotNil(t, displayMessage(t, engine, "cs001", 3), "a part that is not the last removes nothing")

	_, err = handler.HandleCall(ctx, "cs001", &types.NotifyDisplayMessagesRequestJson{RequestId: 31,
		MessageInfo: []types.MessageInfoType{messageInfo(9, "Theirs, new")}})
	require.NoError(t, err)

	ours := displayMessage(t, engine, "cs001", 1)
	assert.False(t, ours.MissingOnStation)
	assert.Equal(t, "Ours, reported", ours.Message.Content, "the message of the manager keeps its content")
	assert.Equal(t, store.DisplayMessageAccepted, ours.SyncStatus)
	gone := displayMessage(t, engine, "cs001", 2)
	require.NotNil(t, gone, "a message of the manager is never removed by a report")
	assert.True(t, gone.MissingOnStation)
	assert.Nil(t, displayMessage(t, engine, "cs001", 3))
	theirs := displayMessage(t, engine, "cs001", 9)
	require.NotNil(t, theirs)
	assert.Equal(t, store.DisplayMessageSourceStation, theirs.Source)
	assert.Equal(t, store.DisplayMessageReported, theirs.SyncStatus)
	assert.NotNil(t, displayMessage(t, engine, "cs002", 3), "the messages of another station stay")
}

// The answer to a GetDisplayMessages with a filter touches no message that it does not
// name, and neither does a report for which no command is known.
func TestNotifyDisplayMessagesOfAFilteredOrUnknownReportRemovesNothing(t *testing.T) {
	for name, setUp := range map[string]func(*testing.T, *inmemory.Store){
		"filtered": func(t *testing.T, engine *inmemory.Store) {
			priority := types.MessagePriorityEnumTypeAlwaysFront
			createGetDisplayMessages(t, engine, "cs001", 32, types.GetDisplayMessagesRequestJson{Priority: &priority})
		},
		"no command": func(*testing.T, *inmemory.Store) {},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			engine := inmemory.NewStore(clock.RealClock{})
			setUp(t, engine)
			storeDisplayMessage(t, engine, "cs001", 1, "Ours", store.DisplayMessageAccepted, store.DisplayMessageSourceCsms, nil)
			storeDisplayMessage(t, engine, "cs001", 3, "Theirs", store.DisplayMessageReported, store.DisplayMessageSourceStation, nil)

			_, err := ocpp201.NotifyDisplayMessagesHandler{Store: engine, Commands: engine}.HandleCall(ctx, "cs001",
				&types.NotifyDisplayMessagesRequestJson{RequestId: 32, MessageInfo: []types.MessageInfoType{messageInfo(9, "Reported")}})
			require.NoError(t, err)

			assert.False(t, displayMessage(t, engine, "cs001", 1).MissingOnStation)
			assert.NotNil(t, displayMessage(t, engine, "cs001", 3))
			assert.Equal(t, store.DisplayMessageSourceStation, displayMessage(t, engine, "cs001", 9).Source)
		})
	}
}

// A station without messages answers Unknown to a GetDisplayMessages without a filter:
// the messages of the station go, those of the manager are missing.
func TestGetDisplayMessagesResultUnknownEmptiesAnUnfilteredReport(t *testing.T) {
	ctx := context.Background()
	engine := inmemory.NewStore(clock.RealClock{})
	handler := ocpp201.GetDisplayMessagesResultHandler{Store: engine}
	storeDisplayMessage(t, engine, "cs001", 1, "Ours", store.DisplayMessageAccepted, store.DisplayMessageSourceCsms, nil)
	storeDisplayMessage(t, engine, "cs001", 3, "Theirs", store.DisplayMessageReported, store.DisplayMessageSourceStation, nil)

	priority := types.MessagePriorityEnumTypeInFront
	require.NoError(t, handler.HandleCallResult(ctx, "cs001", &types.GetDisplayMessagesRequestJson{RequestId: 5, Priority: &priority},
		&types.GetDisplayMessagesResponseJson{Status: types.GetDisplayMessagesStatusEnumTypeUnknown}, nil))
	assert.NotNil(t, displayMessage(t, engine, "cs001", 3), "a filtered request removes nothing")

	require.NoError(t, handler.HandleCallResult(ctx, "cs001", &types.GetDisplayMessagesRequestJson{RequestId: 6},
		&types.GetDisplayMessagesResponseJson{Status: types.GetDisplayMessagesStatusEnumTypeUnknown}, nil))
	assert.True(t, displayMessage(t, engine, "cs001", 1).MissingOnStation)
	assert.Nil(t, displayMessage(t, engine, "cs001", 3))
}
