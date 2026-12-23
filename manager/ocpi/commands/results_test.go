// SPDX-License-Identifier: Apache-2.0

package commands

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thoughtworks/maeve-csms/manager/ocpi/v221"
	"github.com/thoughtworks/maeve-csms/manager/store"
)

// ended is the command of the queue with its final status and what the station answered,
// the "status" of a CallResult or the code of a CallError.
func ended(queued *store.Command, status store.CommandStatus, answer string) *store.Command {
	cmd := *queued
	cmd.Status = status
	switch status {
	case store.CommandStatusAccepted, store.CommandStatusRejected:
		cmd.Result = json.RawMessage(fmt.Sprintf(`{"status": %q}`, answer))
	case store.CommandStatusFailed, store.CommandStatusTimeout:
		description := "the text of the station"
		cmd.ErrorCode, cmd.ErrorDescription = &answer, &description
	}
	return &cmd
}

// callbacks are the callbacks in the push queue, by command.
func (f *fixture) callbacks(t *testing.T, conn *store.OcpiConnection) map[string]*store.OcpiPushItem {
	t.Helper()
	items, err := f.store.ListOcpiPushes(context.Background(), conn.Id, "", 0)
	require.NoError(t, err)
	out := map[string]*store.OcpiPushItem{}
	for _, item := range items {
		assert.Nil(t, out[item.ObjectKey], "one callback for a command")
		out[item.ObjectKey] = item
	}
	return out
}

func (f *fixture) resultOf(t *testing.T, id string) string {
	t.Helper()
	command, err := f.store.GetOcpiCommand(context.Background(), id)
	require.NoError(t, err)
	require.NotNil(t, command)
	if command.Result == nil {
		return ""
	}
	assert.Nil(t, command.ResultMessage, "the text of a station is not passed on")
	return *command.Result
}

// authorizes reports whether the authorization of the command still authorizes.
func (f *fixture) authorizes(t *testing.T, queued *store.Command) bool {
	t.Helper()
	auth, err := f.store.GetOcpiAuthorization(context.Background(), queued.Id)
	require.NoError(t, err)
	require.NotNil(t, auth)
	return auth.ExpiresAt.After(f.clock.Now())
}

func TestTheResultOfWhatTheStationAnswers(t *testing.T) {
	const accepted, rejected, failed, timeout = store.CommandStatusAccepted, store.CommandStatusRejected, store.CommandStatusFailed, store.CommandStatusTimeout
	for _, tc := range []struct {
		command v221.CommandType
		status  store.CommandStatus
		answer  string
		want    v221.CommandResultType
	}{
		{"START_SESSION", accepted, "Accepted", "ACCEPTED"},
		{"START_SESSION", rejected, "Rejected", "REJECTED"},
		{"START_SESSION", rejected, "Unlocked", "FAILED"}, // not an answer to it
		{"STOP_SESSION", accepted, "Accepted", "ACCEPTED"},
		{"STOP_SESSION", rejected, "Rejected", "REJECTED"},
		{"UNLOCK_CONNECTOR", accepted, "Unlocked", "ACCEPTED"},
		{"UNLOCK_CONNECTOR", rejected, "UnlockFailed", "FAILED"},
		{"UNLOCK_CONNECTOR", rejected, "NotSupported", "NOT_SUPPORTED"},
		{"UNLOCK_CONNECTOR", rejected, "OngoingAuthorizedTransaction", "REJECTED"},
		{"UNLOCK_CONNECTOR", rejected, "UnknownConnector", "REJECTED"},
		{"RESERVE_NOW", accepted, "Accepted", "ACCEPTED"},
		{"RESERVE_NOW", rejected, "Faulted", "EVSE_INOPERATIVE"},
		{"RESERVE_NOW", rejected, "Occupied", "EVSE_OCCUPIED"},
		{"RESERVE_NOW", rejected, "Rejected", "REJECTED"},
		{"RESERVE_NOW", rejected, "Unavailable", "EVSE_INOPERATIVE"},
		{"CANCEL_RESERVATION", accepted, "Accepted", "ACCEPTED"},
		{"CANCEL_RESERVATION", rejected, "Rejected", "UNKNOWN_RESERVATION"},
		{"RESERVE_NOW", failed, "NotSupported", "NOT_SUPPORTED"},
		{"RESERVE_NOW", failed, "NotImplemented", "NOT_SUPPORTED"},
		{"RESERVE_NOW", failed, "InternalError", "FAILED"},
		{"START_SESSION", failed, "FormatViolation", "FAILED"},
		{"START_SESSION", timeout, "ResponseTimeout", "TIMEOUT"},
		{"START_SESSION", timeout, "QueueExpired", "TIMEOUT"},
		{"START_SESSION", store.CommandStatusCancelled, "", "FAILED"},
		{"START_SESSION", store.CommandStatusQueued, "", "TIMEOUT"},
		{"START_SESSION", store.CommandStatusSent, "", "TIMEOUT"},
	} {
		assert.Equal(t, tc.want, resultOf(tc.command, ended(&store.Command{}, tc.status, tc.answer)), "%s %s %s", tc.command, tc.status, tc.answer)
	}
	assert.Equal(t, v221.CommandResultFailed, resultOf("START_SESSION", &store.Command{Status: accepted}), "no answer")
	assert.Equal(t, v221.CommandResultFailed, resultOf("START_SESSION", nil), "not in the queue")
}

func TestACommandGetsOneResult(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	queued, _ := f.accepted(t, f.hub, v221.CommandTypeStartSession, f.startBody(f.evse16, "LOC16"), "EMS")
	f.AfterCompletion(ctx, ended(queued, store.CommandStatusTimeout, "ResponseTimeout"))
	require.Equal(t, "TIMEOUT", f.resultOf(t, queued.Id))
	callback := f.callbacks(t, f.hub)[queued.Id]
	require.NotNil(t, callback)
	assert.Equal(t, "commands", callback.Module)
	assert.Equal(t, store.OcpiPushPost, callback.Operation)
	assert.Equal(t, []string{"NL", "EMS"}, []string{*callback.ToCountryCode, *callback.ToPartyId}, "the eMSP, not the hub")
	assert.Equal(t, testNow, callback.NextAttemptAt)

	// the station answers after all, and the hook is told twice
	for range 2 {
		f.AfterCompletion(ctx, ended(queued, store.CommandStatusAccepted, "Accepted"))
	}
	assert.Equal(t, "TIMEOUT", f.resultOf(t, queued.Id), "the first result stays")
	assert.Len(t, f.callbacks(t, f.hub), 1)
	require.NoError(t, f.store.CompleteOcpiPush(ctx, callback.Id))
	f.AfterCompletion(ctx, ended(queued, store.CommandStatusAccepted, "Accepted"))
	assert.Empty(t, f.callbacks(t, f.hub), "no second callback after it was sent")

	// commands of others in the queue
	for _, actor := range []*string{nil, new("user:alice"), new("svc:billing")} {
		other, _ := f.accepted(t, f.direct, v221.CommandTypeStartSession, f.startBody(f.evse16, "LOC16"))
		other.Actor = actor
		f.AfterCompletion(ctx, ended(other, store.CommandStatusAccepted, "Accepted"))
		assert.Empty(t, f.resultOf(t, other.Id))
	}
	f.AfterCompletion(ctx, &store.Command{Id: "0193b2c4-0000-7000-8000-00000000ffff", Actor: new("ocpi:x"), Status: store.CommandStatusAccepted})
	assert.Empty(t, f.callbacks(t, f.direct))
}

func TestAStationThatAnswersBeforeTheQueueReturns(t *testing.T) {
	f := newFixture(t)
	f.queue.onEnqueue = func(cmd *store.Command) {
		f.AfterCompletion(context.Background(), ended(cmd, store.CommandStatusRejected, "Rejected"))
	}
	queued, stored := f.accepted(t, f.direct, v221.CommandTypeStartSession, f.startBody(f.evse16, "LOC16"))
	assert.Equal(t, "REJECTED", *stored.Result)
	assert.NotNil(t, f.callbacks(t, f.direct)[queued.Id])
	assert.False(t, f.authorizes(t, queued))
}

func TestAnAuthorizationEndsWithItsCommand(t *testing.T) {
	ctx := context.Background()
	start := func(t *testing.T) (*fixture, *store.Command) {
		f := newFixture(t)
		queued, _ := f.accepted(t, f.direct, v221.CommandTypeStartSession, f.startBody(f.evse16, "LOC16"))
		return f, queued
	}
	reserve := func(t *testing.T, f *fixture, id string) *store.Command {
		queued, _ := f.accepted(t, f.direct, v221.CommandTypeReserveNow, f.reserveBody(f.evse16, "LOC16", id))
		f.clock.SetTime(f.clock.Now().Add(time.Second))
		return queued
	}
	cancel := func(t *testing.T, f *fixture, id string) *store.Command {
		queued, _ := f.accepted(t, f.direct, v221.CommandTypeCancelReservation, object{"response_url": responseUrl, "reservation_id": id})
		f.clock.SetTime(f.clock.Now().Add(time.Second))
		return queued
	}

	t.Run("a start that the station takes or does not answer", func(t *testing.T) {
		f, queued := start(t)
		f.AfterCompletion(ctx, ended(queued, store.CommandStatusTimeout, "ResponseTimeout"))
		assert.True(t, f.authorizes(t, queued), "the station may start all the same")
		f.AfterCompletion(ctx, ended(queued, store.CommandStatusAccepted, "Accepted"))
		assert.True(t, f.authorizes(t, queued))
	})
	t.Run("a start that the station refuses, also after the timeout", func(t *testing.T) {
		f, queued := start(t)
		f.AfterCompletion(ctx, ended(queued, store.CommandStatusTimeout, "ResponseTimeout"))
		f.AfterCompletion(ctx, ended(queued, store.CommandStatusRejected, "Rejected"))
		assert.False(t, f.authorizes(t, queued))
		found, err := f.store.FindOcpiAuthorization(ctx, testOrg, station16, testUid, f.clock.Now())
		require.NoError(t, err)
		assert.Nil(t, found)
	})
	t.Run("a start that fails", func(t *testing.T) {
		f, queued := start(t)
		f.AfterCompletion(ctx, ended(queued, store.CommandStatusFailed, "InternalError"))
		assert.False(t, f.authorizes(t, queued))
	})
	t.Run("a start whose session took it", func(t *testing.T) {
		f, queued := start(t)
		require.NoError(t, f.store.UpsertOcpiSession(ctx, &store.OcpiSessionRecord{Id: sessionId, OrgId: testOrg, PartyRef: "party-a", ConnectionId: f.direct.Id,
			EmspCountryCode: "NL", EmspPartyId: "EMS", StationKey: station16, TransactionId: "tx-1", Status: store.OcpiSessionStatusActive,
			AuthorizationId: &queued.Id, Data: []byte(`{}`), LastUpdated: testNow}))
		f.AfterCompletion(ctx, ended(queued, store.CommandStatusRejected, "Rejected"))
		assert.True(t, f.authorizes(t, queued))
	})
	t.Run("a reservation that is cancelled", func(t *testing.T) {
		f := newFixture(t)
		first, other := reserve(t, f, "R1"), reserve(t, f, "R2")
		f.AfterCompletion(ctx, ended(first, store.CommandStatusAccepted, "Accepted"))
		f.AfterCompletion(ctx, ended(cancel(t, f, "R1"), store.CommandStatusRejected, "Rejected"))
		assert.True(t, f.authorizes(t, first), "the station did not cancel it")
		cancelled := cancel(t, f, "R1")
		again := reserve(t, f, "R1")
		f.AfterCompletion(ctx, ended(cancelled, store.CommandStatusAccepted, "Accepted"))
		assert.False(t, f.authorizes(t, first))
		assert.True(t, f.authorizes(t, again), "made after the cancellation")
		assert.True(t, f.authorizes(t, other))
	})
	t.Run("a reservation that is replaced", func(t *testing.T) {
		f := newFixture(t)
		first, refused, second := reserve(t, f, "R1"), reserve(t, f, "r1"), reserve(t, f, "R1")
		f.AfterCompletion(ctx, ended(first, store.CommandStatusAccepted, "Accepted"))
		f.AfterCompletion(ctx, ended(refused, store.CommandStatusRejected, "Occupied"))
		assert.True(t, f.authorizes(t, first), "the station keeps the first one")
		assert.False(t, f.authorizes(t, refused))
		f.AfterCompletion(ctx, ended(second, store.CommandStatusAccepted, "Accepted"))
		assert.False(t, f.authorizes(t, first))
		assert.True(t, f.authorizes(t, second))
	})
}

func TestSweep(t *testing.T) {
	ctx := context.Background()
	for name, tc := range map[string]struct {
		status    store.CommandStatus // "": the manager stopped before the command was in the queue
		answer    string
		want      string
		cancelled bool
	}{
		"not in the queue":                   {want: "FAILED"},
		"queued":                             {status: store.CommandStatusQueued, want: "TIMEOUT", cancelled: true},
		"sent":                               {status: store.CommandStatusSent, want: "TIMEOUT"},
		"accepted, but the hook did not run": {status: store.CommandStatusAccepted, answer: "Accepted", want: "ACCEPTED"},
		"not supported, but the hook did not run": {status: store.CommandStatusFailed, answer: "NotSupported", want: "NOT_SUPPORTED"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			queued, _ := f.accepted(t, f.direct, v221.CommandTypeStartSession, f.startBody(f.evse16, "LOC16"))
			if tc.status != "" {
				cmd := ended(queued, tc.status, tc.answer)
				cmd.Status = store.CommandStatusQueued
				require.NoError(t, f.store.CreateCommand(ctx, cmd))
				if tc.status != store.CommandStatusQueued {
					_, err := f.store.TransitionCommand(ctx, cmd.Id, []store.CommandStatus{store.CommandStatusQueued},
						store.CommandUpdate{Status: tc.status, Result: cmd.Result, ErrorCode: cmd.ErrorCode, SentAt: new(testNow)})
					require.NoError(t, err)
				}
			}
			f.clock.SetTime(testNow.Add(time.Minute))
			require.NoError(t, f.Sweep(ctx))
			assert.Empty(t, f.resultOf(t, queued.Id), "not past its deadline")

			// two replicas sweep at the same time
			f.clock.SetTime(testNow.Add(time.Minute + time.Second))
			var wg sync.WaitGroup
			errs := make([]error, 2)
			for i := range errs {
				wg.Go(func() { errs[i] = f.expire(ctx, queued.Id) })
			}
			wg.Wait()
			require.NoError(t, errs[0])
			require.NoError(t, errs[1])
			require.NoError(t, f.Sweep(ctx))
			assert.Equal(t, tc.want, f.resultOf(t, queued.Id))
			assert.Len(t, f.callbacks(t, f.direct), 1)
			assert.Equal(t, tc.want != "FAILED" && tc.want != "NOT_SUPPORTED", f.authorizes(t, queued))
			assert.Equal(t, tc.cancelled, len(f.queue.cancelled) > 0)
		})
	}
}
