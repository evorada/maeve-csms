// SPDX-License-Identifier: Apache-2.0

package ocpp201_test

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/thoughtworks/maeve-csms/manager/handlers/ocpp201"
	types "github.com/thoughtworks/maeve-csms/manager/ocpp/ocpp201"
	"github.com/thoughtworks/maeve-csms/manager/sessionrules"
	"github.com/thoughtworks/maeve-csms/manager/transport"
)

// recordingEnergy records the energy that the session rules are given.
type recordingEnergy struct {
	sessions []sessionrules.SessionRef
	energyWh []int64
	err      error
}

func (r *recordingEnergy) OnSessionEnergy(_ context.Context, s sessionrules.SessionRef, sessionEnergyWh int64) error {
	r.sessions = append(r.sessions, s)
	r.energyWh = append(r.energyWh, sessionEnergyWh)
	return r.err
}

// recordingTracker records what the command tracker is told; it panics when panics is set.
type recordingTracker struct {
	told   []string
	panics bool
}

func (r *recordingTracker) OnRemoteStartId(_ context.Context, stationKey string, remoteStartId int, transactionId string) {
	if r.panics {
		panic("tracker broke")
	}
	r.told = append(r.told, "start "+stationKey+" "+transactionId+" "+strconv.Itoa(remoteStartId))
}

func (r *recordingTracker) OnTransactionEnded(_ context.Context, stationKey, transactionId, reason string) {
	if r.panics {
		panic("tracker broke")
	}
	r.told = append(r.told, "end "+stationKey+" "+transactionId+" "+reason)
}

func (r *recordingTracker) OnTransferNotification(_ context.Context, stationKey, notification string, payload json.RawMessage) {
	if r.panics {
		panic("tracker broke")
	}
	r.told = append(r.told, notification+" "+stationKey+" "+string(payload))
}

func (r *recordingTracker) OnReportNotification(_ context.Context, stationKey, notification string, payload json.RawMessage) {
	if r.panics {
		panic("tracker broke")
	}
	r.told = append(r.told, "report "+notification+" "+stationKey+" "+string(payload))
}

var _ ocpp201.CommandTracker = (*recordingTracker)(nil)

// The session rules get the energy of each Updated event of a transaction that runs, as
// its session.updated event has it, to stop a session over its energy limit.
func TestTheEnergyOfARunningTransactionGoesToTheSessionRules(t *testing.T) {
	f := newTariffFixture(t)
	rules := &recordingEnergy{}
	f.handler.SessionRules = rules

	started := analysisEvent(types.TransactionEventEnumTypeStarted, "tx-1", 0, 0, 100_000, 1, 1)
	started.IdToken = &types.IdTokenType{Type: types.IdTokenEnumTypeISO14443, IdToken: "RFID0001"}
	f.send(t, started)
	assert.Empty(t, rules.sessions, "not with the event that creates the transaction")

	f.send(t, analysisEvent(types.TransactionEventEnumTypeUpdated, "tx-1", 1, 30, 105_500, 1, 1))
	withoutReading := transactionEvent(types.TransactionEventEnumTypeUpdated, "tx-1", "", 1, 1)
	withoutReading.SeqNo = 2
	f.send(t, withoutReading)
	f.send(t, analysisEvent(types.TransactionEventEnumTypeEnded, "tx-1", 3, 60, 111_000, 1, 1))

	require.Len(t, rules.sessions, 1, "an event without a reading, and the end, have no energy for the rules")
	assert.Equal(t, []int64{5_500}, rules.energyWh)
	s := rules.sessions[0]
	assert.Equal(t, tariffOrgA, s.OrgId)
	assert.Equal(t, tariffStation, s.StationKey)
	assert.Equal(t, transport.OcppVersion201, s.OcppVersion)
	assert.Equal(t, "tx-1", s.TransactionId)
	assert.Equal(t, "tx-1", s.OcppTransactionId, "the id that a RequestStopTransaction names")
	assert.Equal(t, "RFID0001", s.TokenUid)
	assert.Equal(t, makePtr(1), s.ConnectorId)
	assert.False(t, s.StartedAt.IsZero())

	t.Run("an error of the rules does not fail the event", func(t *testing.T) {
		rules.err = errors.New("the rules are down")
		f.send(t, analysisEvent(types.TransactionEventEnumTypeStarted, "tx-2", 0, 0, 100_000, 1, 1))
		f.send(t, analysisEvent(types.TransactionEventEnumTypeUpdated, "tx-2", 1, 30, 101_000, 1, 1))
		assert.Len(t, rules.sessions, 2)
	})
}

// The command tracker hears of the remoteStartId that a transaction gets, once, and of
// its end; nothing that it does fails the event.
func TestTheCommandTrackerHearsOfTheRemoteStartIdAndTheEnd(t *testing.T) {
	f := newTariffFixture(t)
	tracker := &recordingTracker{}
	f.handler.CommandTracker = tracker

	started := analysisEvent(types.TransactionEventEnumTypeStarted, "tx-1", 0, 0, 100_000, 1, 1)
	started.TransactionInfo.RemoteStartId = makePtr(5)
	f.send(t, started)
	updated := analysisEvent(types.TransactionEventEnumTypeUpdated, "tx-1", 1, 30, 105_500, 1, 1)
	updated.TransactionInfo.RemoteStartId = makePtr(5)
	f.send(t, updated)
	ended := analysisEvent(types.TransactionEventEnumTypeEnded, "tx-1", 2, 60, 111_000, 1, 1)
	ended.TransactionInfo.StoppedReason = makePtr(types.ReasonEnumTypeRemote)
	f.send(t, ended)

	f.send(t, analysisEvent(types.TransactionEventEnumTypeStarted, "tx-2", 0, 0, 100_000, 1, 1))
	f.send(t, analysisEvent(types.TransactionEventEnumTypeEnded, "tx-2", 1, 60, 101_000, 1, 1))

	assert.Equal(t, []string{
		"start " + tariffStation + " tx-1 5",
		"end " + tariffStation + " tx-1 Remote",
		"end " + tariffStation + " tx-2 Local",
	}, tracker.told, "a transaction without a remoteStartId is no remote start; Local when no reason is given")

	t.Run("a tracker that panics does not fail the event", func(t *testing.T) {
		tracker.panics = true
		started := analysisEvent(types.TransactionEventEnumTypeStarted, "tx-3", 0, 0, 100_000, 1, 1)
		started.TransactionInfo.RemoteStartId = makePtr(6)
		f.send(t, started)
		f.send(t, analysisEvent(types.TransactionEventEnumTypeEnded, "tx-3", 1, 60, 101_000, 1, 1))
	})
}
