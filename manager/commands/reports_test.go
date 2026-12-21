// SPDX-License-Identifier: Apache-2.0

package commands_test

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/thoughtworks/maeve-csms/manager/commands"
	"github.com/thoughtworks/maeve-csms/manager/events"
	"github.com/thoughtworks/maeve-csms/manager/events/eventstest"
	"github.com/thoughtworks/maeve-csms/manager/store"
)

// customerFragment is the payload of a NotifyCustomerInformation; tbc is left out when
// false.
func customerFragment(requestId, seqNo int, data string, tbc bool) json.RawMessage {
	more := ""
	if tbc {
		more = `"tbc":true,`
	}
	return json.RawMessage(fmt.Sprintf(`{"data":%q,%s"seqNo":%d,"generatedAt":"2026-11-27T12:00:00Z","requestId":%d}`,
		data, more, seqNo, requestId))
}

// customerInformation is the payload of a CustomerInformation command.
func customerInformation(requestId int) string {
	return fmt.Sprintf(`{"requestId":%d,"report":true,"clear":false,"customerIdentifier":"customer-1"}`, requestId)
}

// The fragments of a NotifyCustomerInformation are appended to the CustomerInformation
// command with their request id until the last one (tbc false or left out) completes it;
// what comes later is dropped.
func TestACustomerInformationCollectsItsFragmentsUntilTheLast(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	cmd := f.answeredFor(testStation201, "CustomerInformation", customerInformation(55), `{"status":"Accepted"}`)
	other := f.answeredFor(testStation201, "CustomerInformation", customerInformation(56), `{"status":"Accepted"}`)
	f.progressEvents()

	fragments := []json.RawMessage{
		customerFragment(55, 0, "Jane Doe", true),
		customerFragment(55, 1, "card 04A2B3C4D5", true),
		customerFragment(55, 2, "jane@example.com", false),
	}
	for _, fragment := range fragments {
		f.tracker.OnReportNotification(ctx, testStation201, "NotifyCustomerInformation", fragment)
	}
	f.tracker.OnReportNotification(ctx, testStation201, "NotifyCustomerInformation", customerFragment(55, 3, "late", false))

	assert.Equal(t, []string{"receiving", "receiving", "complete"}, f.notificationStates(cmd), "one event per fragment, none after the last")
	progress := f.progress(cmd.Id)
	assert.Equal(t, commands.ProgressComplete, progress.State)
	require.Len(t, progress.Notifications, len(fragments))
	for i, fragment := range fragments {
		n := progress.Notifications[i]
		assert.Equal(t, "NotifyCustomerInformation", n.Action)
		assert.JSONEq(t, string(fragment), string(n.Payload), "the fragment is kept as it came")
		assert.True(t, testStart.Equal(n.At), n.At)
	}
	assert.Nil(t, f.progress(other.Id), "the command with another request id")
	assert.Equal(t, store.CommandStatusAccepted, f.get(cmd.Id).Status, "the command stays as its station answered")

	t.Run("the events do not carry the data of the customer", func(t *testing.T) {
		f.tracker.OnReportNotification(ctx, testStation201, "NotifyCustomerInformation", customerFragment(56, 0, "John Roe", false))
		evs := f.progressEvents()
		require.Len(t, evs, 1)
		data := eventstest.Data[events.CommandProgressData](t, evs[0])
		assert.NotContains(t, string(data.Progress), "John Roe")
		var progress commands.Progress
		require.NoError(t, json.Unmarshal(data.Progress, &progress))
		require.Len(t, progress.Notifications, 1)
		assert.JSONEq(t, `{"data":"[masked]","seqNo":0,"generatedAt":"2026-11-27T12:00:00Z","requestId":56}`,
			string(progress.Notifications[0].Payload))
		assert.Contains(t, string(f.get(other.Id).Progress), "John Roe", "the command keeps the data")
	})
}

// The ReportChargingProfiles of a GetChargingProfiles are appended to it until the last.
func TestAGetChargingProfilesCollectsItsReports(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	cmd := f.answeredFor(testStation201, "GetChargingProfiles",
		`{"requestId":71,"chargingProfile":{"chargingProfilePurpose":"TxDefaultProfile"}}`, `{"status":"Accepted"}`)
	f.progressEvents()

	report := func(evseId int, tbc string) json.RawMessage {
		return json.RawMessage(fmt.Sprintf(`{"requestId":71,"chargingLimitSource":"CSO",%s"evseId":%d,"chargingProfile":[`+
			`{"id":%d,"stackLevel":0,"chargingProfilePurpose":"TxDefaultProfile","chargingProfileKind":"Absolute",`+
			`"chargingSchedule":[{"id":1,"chargingRateUnit":"A","chargingSchedulePeriod":[{"startPeriod":0,"limit":16}]}]}]}`, tbc, evseId, evseId))
	}
	f.tracker.OnReportNotification(ctx, testStation201, "ReportChargingProfiles", report(1, `"tbc":true,`))
	f.tracker.OnReportNotification(ctx, testStation201, "ReportChargingProfiles", report(2, `"tbc":false,`))

	assert.Equal(t, []string{"receiving", "complete"}, f.notificationStates(cmd))
	progress := f.progress(cmd.Id)
	require.Len(t, progress.Notifications, 2)
	assert.Equal(t, "ReportChargingProfiles", progress.Notifications[0].Action)
	assert.JSONEq(t, string(report(2, `"tbc":false,`)), string(progress.Notifications[1].Payload))
}

func TestAReportForNoCommandChangesNone(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	accepted := f.answeredFor(testStation201, "CustomerInformation", customerInformation(55), `{"status":"Accepted"}`)
	rejected := f.answeredFor(testStation201, "CustomerInformation", customerInformation(57), `{"status":"Rejected"}`)
	f.progressEvents()

	for name, notify := range map[string]func(){
		"an unknown request id": func() {
			f.tracker.OnReportNotification(ctx, testStation201, "NotifyCustomerInformation", customerFragment(99, 0, "x", false))
		},
		"no request id": func() {
			f.tracker.OnReportNotification(ctx, testStation201, "NotifyCustomerInformation", json.RawMessage(`{"data":"x","seqNo":0}`))
		},
		"a payload that is not an object": func() {
			f.tracker.OnReportNotification(ctx, testStation201, "NotifyCustomerInformation", json.RawMessage(`"x"`))
		},
		"a command that the station did not accept": func() {
			f.tracker.OnReportNotification(ctx, testStation201, "NotifyCustomerInformation", customerFragment(57, 0, "x", false))
		},
		"another station": func() {
			f.tracker.OnReportNotification(ctx, testStation, "NotifyCustomerInformation", customerFragment(55, 0, "x", false))
		},
		"the report of another action": func() {
			f.tracker.OnReportNotification(ctx, testStation201, "ReportChargingProfiles", customerFragment(55, 0, "x", false))
		},
		"a message that is no report": func() {
			f.tracker.OnReportNotification(ctx, testStation201, "NotifyReport", customerFragment(55, 0, "x", false))
		},
	} {
		notify()
		assert.Empty(t, f.progressEvents(), name)
	}
	assert.Nil(t, f.progress(accepted.Id))
	assert.Nil(t, f.progress(rejected.Id))
}
