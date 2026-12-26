// SPDX-License-Identifier: Apache-2.0

package storetest

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thoughtworks/maeve-csms/manager/store"
)

const (
	displayStation      = "d1sp.CS201"
	displayOtherStation = "d2sp.CS201"
	displayCommand      = "0193b2c4-0000-7000-8000-00000000f001"
)

// displayMessage is a display message of the manager.
func displayMessage(station string, id int, content string) *store.DisplayMessage {
	return &store.DisplayMessage{ChargeStationId: station, Id: id, Priority: store.MessagePriorityNormalCycle,
		Message: store.MessageContent{Format: store.MessageFormatUTF8, Content: content}}
}

// TestDisplayMessageStore is the contract of the display messages of the charge stations
// (store.DisplayMessageStore).
func TestDisplayMessageStore(t *testing.T, newStore func(t *testing.T) store.Engine) {
	ctx := context.Background()
	stations := func(t *testing.T, s store.Engine) {
		t.Helper()
		require.NoError(t, s.SetChargeStationAuth(ctx, displayStation, &store.ChargeStationAuth{OrgId: orgA}))
		require.NoError(t, s.SetChargeStationAuth(ctx, displayOtherStation, &store.ChargeStationAuth{OrgId: orgB}))
	}
	get := func(t *testing.T, s store.Engine, station string, id int) *store.DisplayMessage {
		t.Helper()
		m, err := s.GetDisplayMessage(ctx, station, id)
		require.NoError(t, err)
		return m
	}

	t.Run("a message keeps every field and has the org of its charge station", func(t *testing.T) {
		s := newStore(t)
		stations(t, s)
		start := time.Date(2026, 12, 21, 8, 0, 0, 0, time.UTC)
		state := store.MessageStateCharging
		msg := displayMessage(displayStation, 4, "Welcome")
		msg.Priority, msg.State, msg.StartDateTime, msg.EndDateTime = store.MessagePriorityAlwaysFront, &state, &start, ptr(start.Add(time.Hour))
		msg.TransactionId, msg.Message.Language = ptr("tx-1"), ptr("en")
		msg.Display = json.RawMessage(`{"name":"Display","evse":{"id":1}}`)
		msg.SyncStatus, msg.SyncError, msg.CommandId = store.DisplayMessageRejected, ptr("NotSupportedState"), ptr(displayCommand)
		msg.Source, msg.MissingOnStation = store.DisplayMessageSourceCsms, true
		require.NoError(t, s.SetDisplayMessage(ctx, msg))

		got := get(t, s, displayStation, 4)
		require.NotNil(t, got)
		assert.Equal(t, orgA, got.OrgId)
		assert.Equal(t, store.MessagePriorityAlwaysFront, got.Priority)
		assert.Equal(t, &state, got.State)
		require.NotNil(t, got.StartDateTime)
		assert.True(t, start.Equal(*got.StartDateTime))
		require.NotNil(t, got.EndDateTime)
		assert.True(t, start.Add(time.Hour).Equal(*got.EndDateTime))
		assert.Equal(t, ptr("tx-1"), got.TransactionId)
		assert.Equal(t, store.MessageContent{Format: store.MessageFormatUTF8, Content: "Welcome", Language: ptr("en")}, got.Message)
		assert.JSONEq(t, `{"name":"Display","evse":{"id":1}}`, string(got.Display))
		assert.Equal(t, store.DisplayMessageRejected, got.SyncStatus)
		assert.Equal(t, ptr("NotSupportedState"), got.SyncError)
		assert.Equal(t, ptr(displayCommand), got.CommandId)
		assert.Equal(t, store.DisplayMessageSourceCsms, got.Source)
		assert.True(t, got.MissingOnStation)
		assert.Nil(t, got.ReportedRequestId)
		assert.False(t, got.CreatedAt.IsZero())

		require.NoError(t, s.SetDisplayMessage(ctx, displayMessage(displayStation, 5, "Plain")))
		plain := get(t, s, displayStation, 5)
		assert.Equal(t, store.DisplayMessageAccepted, plain.SyncStatus, "a message without a sync status is accepted")
		assert.Equal(t, store.DisplayMessageSourceCsms, plain.Source)
		assert.Nil(t, plain.Display)
		assert.Nil(t, get(t, s, displayOtherStation, 4))
	})

	t.Run("the next id is one more than the highest of the charge station", func(t *testing.T) {
		s := newStore(t)
		stations(t, s)
		next, err := s.NextDisplayMessageId(ctx, displayStation)
		require.NoError(t, err)
		assert.Equal(t, 1, next)
		for _, id := range []int{3, 7} {
			require.NoError(t, s.SetDisplayMessage(ctx, displayMessage(displayStation, id, "m")))
		}
		next, err = s.NextDisplayMessageId(ctx, displayStation)
		require.NoError(t, err)
		assert.Equal(t, 8, next)
		next, err = s.NextDisplayMessageId(ctx, displayOtherStation)
		require.NoError(t, err)
		assert.Equal(t, 1, next)
	})

	t.Run("a part of a report stores the messages of the charge station and keeps those of the manager", func(t *testing.T) {
		s := newStore(t)
		stations(t, s)
		ours := displayMessage(displayStation, 1, "Ours")
		ours.MissingOnStation = true
		require.NoError(t, s.SetDisplayMessage(ctx, ours))
		require.NoError(t, s.UpsertStationReportedDisplayMessages(ctx, displayStation, 9, []*store.DisplayMessage{
			displayMessage(displayStation, 2, "Theirs")}))

		require.NoError(t, s.UpsertStationReportedDisplayMessages(ctx, displayStation, 10, []*store.DisplayMessage{
			displayMessage(displayStation, 1, "Ours as the station has it"), displayMessage(displayStation, 3, "Theirs too")}))

		reported := get(t, s, displayStation, 1)
		assert.Equal(t, "Ours", reported.Message.Content, "the message of the manager keeps its content")
		assert.Equal(t, store.DisplayMessageAccepted, reported.SyncStatus)
		assert.Equal(t, store.DisplayMessageSourceCsms, reported.Source)
		assert.False(t, reported.MissingOnStation)
		assert.Equal(t, ptr(10), reported.ReportedRequestId)
		theirs := get(t, s, displayStation, 3)
		require.NotNil(t, theirs)
		assert.Equal(t, store.DisplayMessageSourceStation, theirs.Source)
		assert.Equal(t, store.DisplayMessageReported, theirs.SyncStatus)
		assert.Equal(t, orgA, theirs.OrgId)
		assert.Equal(t, ptr(10), theirs.ReportedRequestId)
		assert.Equal(t, ptr(9), get(t, s, displayStation, 2).ReportedRequestId, "a part touches no message it does not name")

		require.NoError(t, s.UpsertStationReportedDisplayMessages(ctx, displayStation, 11, []*store.DisplayMessage{
			displayMessage(displayStation, 3, "Theirs, changed")}))
		assert.Equal(t, "Theirs, changed", get(t, s, displayStation, 3).Message.Content)
	})

	t.Run("the end of a report of every message reconciles the messages of the charge station", func(t *testing.T) {
		s := newStore(t)
		stations(t, s)
		pending := displayMessage(displayStation, 1, "Pending")
		pending.SyncStatus, pending.CommandId = store.DisplayMessagePending, ptr(displayCommand)
		require.NoError(t, s.SetDisplayMessage(ctx, pending))
		require.NoError(t, s.SetDisplayMessage(ctx, displayMessage(displayStation, 2, "Gone from the station")))
		require.NoError(t, s.UpsertStationReportedDisplayMessages(ctx, displayStation, 5, []*store.DisplayMessage{
			displayMessage(displayStation, 3, "Stays"), displayMessage(displayStation, 4, "Goes")}))
		require.NoError(t, s.UpsertStationReportedDisplayMessages(ctx, displayOtherStation, 5, []*store.DisplayMessage{
			displayMessage(displayOtherStation, 4, "Another station")}))

		require.NoError(t, s.UpsertStationReportedDisplayMessages(ctx, displayStation, 6, []*store.DisplayMessage{
			displayMessage(displayStation, 3, "Stays")}))
		require.NoError(t, s.ReplaceStationReportedDisplayMessages(ctx, displayStation, []*store.DisplayMessage{
			displayMessage(displayStation, 1, "Pending"), displayMessage(displayStation, 6, "New")}, 6))

		messages, err := s.ListDisplayMessages(ctx, displayStation, nil, nil)
		require.NoError(t, err)
		ids := make([]int, 0, len(messages))
		for _, m := range messages {
			ids = append(ids, m.Id)
		}
		assert.Equal(t, []int{1, 2, 3, 6}, ids, "message 4 of the station is gone; a message of the manager never goes")
		assert.False(t, get(t, s, displayStation, 1).MissingOnStation)
		assert.Equal(t, store.DisplayMessagePending, get(t, s, displayStation, 1).SyncStatus)
		assert.True(t, get(t, s, displayStation, 2).MissingOnStation)
		assert.Equal(t, store.DisplayMessageSourceStation, get(t, s, displayStation, 6).Source)
		assert.NotNil(t, get(t, s, displayOtherStation, 4), "the messages of another charge station stay")

		require.NoError(t, s.ReplaceStationReportedDisplayMessages(ctx, displayStation, nil, 7))
		messages, err = s.ListDisplayMessages(ctx, displayStation, nil, nil)
		require.NoError(t, err)
		require.Len(t, messages, 2, "a charge station without messages keeps only those of the manager")
		for _, m := range messages {
			assert.True(t, m.MissingOnStation, m.Id)
		}
	})

	t.Run("a message of the manager replaces one that the charge station reported", func(t *testing.T) {
		s := newStore(t)
		stations(t, s)
		require.NoError(t, s.UpsertStationReportedDisplayMessages(ctx, displayStation, 5, []*store.DisplayMessage{
			displayMessage(displayStation, 3, "Theirs")}))
		mine := displayMessage(displayStation, 3, "Mine")
		mine.SyncStatus, mine.Source = store.DisplayMessagePending, store.DisplayMessageSourceCsms
		require.NoError(t, s.SetDisplayMessage(ctx, mine))

		got := get(t, s, displayStation, 3)
		assert.Equal(t, "Mine", got.Message.Content)
		assert.Equal(t, store.DisplayMessageSourceCsms, got.Source)
		assert.Equal(t, store.DisplayMessagePending, got.SyncStatus)
		assert.Nil(t, got.ReportedRequestId)
	})
}
