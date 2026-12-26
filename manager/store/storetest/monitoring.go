// SPDX-License-Identifier: Apache-2.0

package storetest

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thoughtworks/maeve-csms/manager/store"
)

const (
	monitoringStation      = "m0n1.CS201"
	monitoringOtherStation = "m0n2.CS201"
	monitoringCommand      = "0193b2c4-0000-7000-8000-00000000e001"
)

// monitoringStations stores the two charge stations of the monitoring tests: one of org A,
// one of org B.
func monitoringStations(t *testing.T, s store.Engine) {
	t.Helper()
	ctx := context.Background()
	require.NoError(t, s.SetChargeStationAuth(ctx, monitoringStation, &store.ChargeStationAuth{OrgId: orgA}))
	require.NoError(t, s.SetChargeStationAuth(ctx, monitoringOtherStation, &store.ChargeStationAuth{OrgId: orgB}))
}

// reportedMonitor is a monitor that a charge station reported, with its monitor id.
func reportedMonitor(station string, monitorId int, variable string, severity int) *store.VariableMonitoringConfig {
	return &store.VariableMonitoringConfig{
		ChargeStationId: station, MonitorId: ptr(monitorId), ComponentName: "EVSE", EvseId: ptr(1), ConnectorId: ptr(2),
		VariableName: variable, MonitorType: store.MonitoringTypeUpperThreshold, Value: 22000.5, Severity: severity,
		Status: store.VariableMonitoringAccepted, Source: store.VariableMonitoringSourceReport,
	}
}

// TestMonitoringStore is the contract of the monitors and the events of the charge
// stations (store.VariableMonitoringStore, store.ChargeStationEventStore).
func TestMonitoringStore(t *testing.T, newStore func(t *testing.T) store.Engine) {
	ctx := context.Background()

	t.Run("two charge stations can both have a monitor 1", func(t *testing.T) {
		s := newStore(t)
		monitoringStations(t, s)
		require.NoError(t, s.UpsertReportedVariableMonitoring(ctx, monitoringStation,
			[]*store.VariableMonitoringConfig{reportedMonitor(monitoringStation, 1, "Power", 2)}))
		require.NoError(t, s.UpsertReportedVariableMonitoring(ctx, monitoringOtherStation,
			[]*store.VariableMonitoringConfig{reportedMonitor(monitoringOtherStation, 1, "Current", 3)}))

		mine, err := s.GetVariableMonitoringByMonitorId(ctx, monitoringStation, 1)
		require.NoError(t, err)
		assert.Equal(t, "Power", mine.VariableName)
		assert.Equal(t, orgA, mine.OrgId, "the org of the charge station")
		assert.Equal(t, ptr(1), mine.EvseId)
		assert.Equal(t, ptr(2), mine.ConnectorId)
		assert.Equal(t, 22000.5, mine.Value)
		assert.Equal(t, store.VariableMonitoringSourceReport, mine.Source)
		assert.False(t, mine.UpdatedAt.IsZero())
		theirs, err := s.GetVariableMonitoringByMonitorId(ctx, monitoringOtherStation, 1)
		require.NoError(t, err)
		assert.Equal(t, "Current", theirs.VariableName)
		assert.Equal(t, orgB, theirs.OrgId)
		assert.NotEqual(t, mine.Id, theirs.Id)

		_, err = s.GetVariableMonitoringByMonitorId(ctx, monitoringStation, 2)
		assert.ErrorIs(t, err, store.ErrNotFound)
		missing, err := s.GetVariableMonitoring(ctx, monitoringStation, mine.Id+theirs.Id+100)
		require.NoError(t, err)
		assert.Nil(t, missing)
	})

	t.Run("a report replaces the monitor with its monitor id and keeps the command that asked for it", func(t *testing.T) {
		s := newStore(t)
		monitoringStations(t, s)
		asked := reportedMonitor(monitoringStation, 5, "Power", 2)
		asked.Source, asked.CommandId = store.VariableMonitoringSourceCsms, ptr(monitoringCommand)
		require.NoError(t, s.UpsertReportedVariableMonitoring(ctx, monitoringStation, []*store.VariableMonitoringConfig{asked}))

		reported := reportedMonitor(monitoringStation, 5, "Power", 7)
		require.NoError(t, s.UpsertReportedVariableMonitoring(ctx, monitoringStation, []*store.VariableMonitoringConfig{
			reported, reportedMonitor(monitoringStation, 6, "Current", 8),
		}))
		assert.NotZero(t, reported.Id, "the config gets the Id of its row")

		monitors, err := s.ListVariableMonitoring(ctx, monitoringStation, 0, 10)
		require.NoError(t, err)
		require.Len(t, monitors, 2)
		got, err := s.GetVariableMonitoringByMonitorId(ctx, monitoringStation, 5)
		require.NoError(t, err)
		assert.Equal(t, 7, got.Severity)
		assert.Equal(t, store.VariableMonitoringSourceReport, got.Source)
		assert.Equal(t, ptr(monitoringCommand), got.CommandId)
		assert.Equal(t, reported.Id, got.Id)
	})

	t.Run("an accepted monitor takes the place of its pending monitor", func(t *testing.T) {
		s := newStore(t)
		monitoringStations(t, s)
		var pending []*store.VariableMonitoringConfig
		for _, variable := range []string{"Power", "Current"} {
			p := &store.VariableMonitoringConfig{ChargeStationId: monitoringStation, ComponentName: "EVSE", VariableName: variable,
				MonitorType: store.MonitoringTypeDelta, Value: 1, Severity: 4, Transaction: true,
				Status: store.VariableMonitoringPending, CommandId: ptr(monitoringCommand)}
			require.NoError(t, s.SetVariableMonitoring(ctx, monitoringStation, p))
			require.NotZero(t, p.Id)
			pending = append(pending, p)
		}
		byCommand, err := s.ListVariableMonitoringByCommand(ctx, monitoringStation, monitoringCommand)
		require.NoError(t, err)
		require.Len(t, byCommand, 2)
		assert.Equal(t, []string{"Power", "Current"}, []string{byCommand[0].VariableName, byCommand[1].VariableName})
		assert.Nil(t, byCommand[0].MonitorId)
		assert.Equal(t, store.VariableMonitoringPending, byCommand[0].Status)
		assert.Equal(t, orgA, byCommand[0].OrgId)
		assert.True(t, byCommand[0].Transaction)

		accepted := *pending[0]
		accepted.MonitorId, accepted.Status = ptr(11), store.VariableMonitoringAccepted
		require.NoError(t, s.UpsertReportedVariableMonitoring(ctx, monitoringStation, []*store.VariableMonitoringConfig{&accepted}))
		rejected := *pending[1]
		rejected.Status = "UnknownVariable"
		require.NoError(t, s.SetVariableMonitoring(ctx, monitoringStation, &rejected))

		byCommand, err = s.ListVariableMonitoringByCommand(ctx, monitoringStation, monitoringCommand)
		require.NoError(t, err)
		require.Len(t, byCommand, 2)
		assert.Equal(t, "UnknownVariable", byCommand[0].Status)
		assert.Nil(t, byCommand[0].MonitorId)
		assert.Equal(t, ptr(11), byCommand[1].MonitorId)
		assert.Equal(t, store.VariableMonitoringAccepted, byCommand[1].Status)
		gone, err := s.GetVariableMonitoring(ctx, monitoringStation, pending[0].Id)
		require.NoError(t, err)
		assert.Nil(t, gone, "the pending monitor is removed")

		none, err := s.ListVariableMonitoringByCommand(ctx, monitoringOtherStation, monitoringCommand)
		require.NoError(t, err)
		assert.Empty(t, none, "the monitors of the command are those of its charge station")
		none, err = s.ListVariableMonitoringByCommand(ctx, monitoringStation, "not-a-command")
		require.NoError(t, err)
		assert.Empty(t, none)
	})

	t.Run("a monitor is changed and removed by its Id", func(t *testing.T) {
		s := newStore(t)
		monitoringStations(t, s)
		monitor := reportedMonitor(monitoringStation, 3, "Power", 2)
		require.NoError(t, s.UpsertReportedVariableMonitoring(ctx, monitoringStation, []*store.VariableMonitoringConfig{monitor}))

		monitor.Status = store.VariableMonitoringClearing
		require.NoError(t, s.SetVariableMonitoring(ctx, monitoringStation, monitor))
		got, err := s.GetVariableMonitoring(ctx, monitoringStation, monitor.Id)
		require.NoError(t, err)
		assert.Equal(t, store.VariableMonitoringClearing, got.Status)
		assert.Equal(t, ptr(3), got.MonitorId)

		unknown := *monitor
		unknown.Id += 1000
		assert.ErrorIs(t, s.SetVariableMonitoring(ctx, monitoringStation, &unknown), store.ErrNotFound)
		other := *monitor
		assert.ErrorIs(t, s.SetVariableMonitoring(ctx, monitoringOtherStation, &other), store.ErrNotFound,
			"a monitor of another charge station")

		require.NoError(t, s.DeleteVariableMonitoring(ctx, monitoringStation, monitor.Id))
		_, err = s.GetVariableMonitoringByMonitorId(ctx, monitoringStation, 3)
		assert.ErrorIs(t, err, store.ErrNotFound)
	})

	t.Run("a monitor id is the one of one monitor of the charge station", func(t *testing.T) {
		s := newStore(t)
		monitoringStations(t, s)
		require.NoError(t, s.SetVariableMonitoring(ctx, monitoringStation, reportedMonitor(monitoringStation, 4, "Power", 2)))
		assert.Error(t, s.SetVariableMonitoring(ctx, monitoringStation, reportedMonitor(monitoringStation, 4, "Current", 2)))
		assert.Error(t, s.UpsertReportedVariableMonitoring(ctx, monitoringStation, []*store.VariableMonitoringConfig{
			{ChargeStationId: monitoringStation, ComponentName: "EVSE", VariableName: "Power", MonitorType: store.MonitoringTypeDelta},
		}), "a reported monitor has a monitor id")
	})

	t.Run("the events of a charge station are listed the newest first, with what NotifyEvent says, and filtered", func(t *testing.T) {
		s := newStore(t)
		monitoringStations(t, s)
		at := time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC)
		add := func(station string, minute int, trigger string, severity *int) {
			t.Helper()
			require.NoError(t, s.AddChargeStationEvent(ctx, station, &store.ChargeStationEvent{
				ChargeStationId: station, Timestamp: at.Add(time.Duration(minute) * time.Minute), EventType: trigger,
				Category: store.ChargeStationEventCategoryDevice, EventId: ptr(minute), Trigger: ptr(trigger),
				NotificationType: ptr("CustomMonitor"), ActualValue: ptr("42"), Severity: severity, EvseId: ptr(1),
				ConnectorId: ptr(2), TransactionId: ptr("tx-1"), VariableMonitoringId: ptr(7), ComponentId: ptr("EVSE"),
				VariableId: ptr("Power;max"), TechCode: ptr("E1"), TechInfo: ptr("info"), EventData: ptr(`{"eventId":1}`),
				Cleared: minute == 2,
			}))
		}
		add(monitoringStation, 0, "Alerting", ptr(1))
		add(monitoringStation, 1, "Delta", ptr(5))
		add(monitoringStation, 2, "Alerting", ptr(3))
		add(monitoringStation, 3, "Periodic", nil)
		add(monitoringOtherStation, 4, "Alerting", ptr(0))

		list := func(filter store.ChargeStationEventFilter, offset, limit int) ([]int, int) {
			t.Helper()
			events, total, err := s.ListChargeStationEvents(ctx, monitoringStation, filter, offset, limit)
			require.NoError(t, err)
			ids := make([]int, len(events))
			for i, e := range events {
				ids[i] = *e.EventId
			}
			return ids, total
		}

		events, total, err := s.ListChargeStationEvents(ctx, monitoringStation, store.ChargeStationEventFilter{}, 0, 10)
		require.NoError(t, err)
		assert.Equal(t, 4, total)
		require.Len(t, events, 4)
		e := events[1]
		assert.Equal(t, ptr(2), e.EventId)
		assert.Equal(t, orgA, e.OrgId)
		assert.Equal(t, at.Add(2*time.Minute), e.Timestamp.UTC())
		assert.Equal(t, "Alerting", e.EventType)
		assert.Equal(t, ptr("Alerting"), e.Trigger)
		assert.Equal(t, ptr("CustomMonitor"), e.NotificationType)
		assert.Equal(t, ptr("42"), e.ActualValue)
		assert.Equal(t, ptr(3), e.Severity)
		assert.Equal(t, ptr(1), e.EvseId)
		assert.Equal(t, ptr(2), e.ConnectorId)
		assert.Equal(t, ptr("tx-1"), e.TransactionId)
		assert.Equal(t, ptr(7), e.VariableMonitoringId)
		assert.Equal(t, ptr("EVSE"), e.ComponentId)
		assert.Equal(t, ptr("Power;max"), e.VariableId)
		assert.True(t, e.Cleared)
		assert.Equal(t, store.ChargeStationEventCategoryDevice, e.Category)
		assert.Nil(t, events[0].Severity)

		ids, total := list(store.ChargeStationEventFilter{}, 1, 2)
		assert.Equal(t, []int{2, 1}, ids, "the newest first")
		assert.Equal(t, 4, total)
		ids, total = list(store.ChargeStationEventFilter{Trigger: ptr("Alerting")}, 0, 10)
		assert.Equal(t, []int{2, 0}, ids)
		assert.Equal(t, 2, total)
		ids, _ = list(store.ChargeStationEventFilter{EventType: ptr("Delta")}, 0, 10)
		assert.Equal(t, []int{1}, ids)
		ids, total = list(store.ChargeStationEventFilter{MaxSeverity: ptr(3)}, 0, 10)
		assert.Equal(t, []int{2, 0}, ids, "at least as severe as 3: an event without a severity is left out")
		assert.Equal(t, 2, total)
		ids, _ = list(store.ChargeStationEventFilter{From: ptr(at.Add(time.Minute)), To: ptr(at.Add(3 * time.Minute))}, 0, 10)
		assert.Equal(t, []int{2, 1}, ids, "from is inclusive, to is exclusive")
		ids, total = list(store.ChargeStationEventFilter{Trigger: ptr("Alerting"), MaxSeverity: ptr(4), From: ptr(at.Add(time.Minute))}, 0, 1)
		assert.Equal(t, []int{2}, ids)
		assert.Equal(t, 1, total)
	})
}
