// SPDX-License-Identifier: Apache-2.0

package commands_test

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/thoughtworks/maeve-csms/manager/commands"
	"github.com/thoughtworks/maeve-csms/manager/displaymessages"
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
		schemas.OcppSchemas, f.dispatcher, nil, nil, nil, nil, nil, nil, nil, nil, nil, f.tracker, nil, nil, nil)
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

// An UpdateFirmware, PublishFirmware and GetLog that the station accepted follow the
// notifications that the station sends with their request id to their end; the firmware
// and log stores keep what they did. The command.completed event of each is the one of
// its acceptance. A charge station whose tenant is suspended is no different.
func TestTransfersAreFollowedThroughTheRouterOfOcpp201(t *testing.T) {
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
			accepted := func(action, payload string) (*store.Command, int) {
				cmd := f.enqueueFor(testStation201, action, payload)
				require.NotNil(t, cmd.RequestId, "the manager gave %s a request id", action)
				sent := f.waitStatus(cmd.Id, store.CommandStatusSent)
				router.Handle(ctx, testStation201, result(sent, `{"status":"Accepted"}`))
				f.waitStatus(cmd.Id, store.CommandStatusAccepted)
				return cmd, *cmd.RequestId
			}
			notify := func(action string, n int, payload string) {
				answers[suspended] = append(answers[suspended],
					string(call201(t, f, router, action, fmt.Sprintf("%s-%d", action, n), payload)))
			}
			states := func(cmd *store.Command) []string {
				var got []string
				for _, n := range f.progress(cmd.Id).Notifications {
					got = append(got, n.Action+" "+string(n.Payload))
				}
				return append(got, string(f.progress(cmd.Id).State))
			}

			update, updateId := accepted("UpdateFirmware",
				`{"requestId":0,"firmware":{"location":"https://files.example.com/fw.bin","retrieveDateTime":"2026-11-27T12:00:00Z"}}`)
			publish, publishId := accepted("PublishFirmware",
				`{"location":"https://files.example.com/fw.bin","checksum":"0123456789abcdef0123456789abcdef","requestId":0}`)
			getLog, logId := accepted("GetLog",
				`{"logType":"DiagnosticsLog","requestId":0,"log":{"remoteLocation":"https://files.example.com/logs"}}`)

			notify("FirmwareStatusNotification", 1, fmt.Sprintf(`{"status":"Downloading","requestId":%d}`, updateId))
			notify("FirmwareStatusNotification", 2, `{"status":"Downloaded"}`) // no request id: no command
			notify("FirmwareStatusNotification", 3, fmt.Sprintf(`{"status":"Installed","requestId":%d}`, updateId))
			notify("PublishFirmwareStatusNotification", 1,
				fmt.Sprintf(`{"status":"Published","location":["https://files.example.com/fw.bin"],"requestId":%d}`, publishId))
			notify("LogStatusNotification", 1, fmt.Sprintf(`{"status":"Uploading","requestId":%d}`, logId))
			notify("LogStatusNotification", 2, fmt.Sprintf(`{"status":"Uploaded","requestId":%d}`, logId+1)) // another request id
			notify("LogStatusNotification", 3, fmt.Sprintf(`{"status":"Uploaded","requestId":%d}`, logId))

			assert.Equal(t, []string{
				fmt.Sprintf(`FirmwareStatusNotification {"requestId":%d,"status":"Downloading"}`, updateId),
				fmt.Sprintf(`FirmwareStatusNotification {"requestId":%d,"status":"Installed"}`, updateId),
				"Installed",
			}, states(update))
			assert.Equal(t, []string{
				fmt.Sprintf(`PublishFirmwareStatusNotification {"status":"Published","location":["https://files.example.com/fw.bin"],"requestId":%d}`, publishId),
				"Published",
			}, states(publish))
			assert.Equal(t, []string{
				fmt.Sprintf(`LogStatusNotification {"requestId":%d,"status":"Uploading"}`, logId),
				fmt.Sprintf(`LogStatusNotification {"requestId":%d,"status":"Uploaded"}`, logId),
				"Uploaded",
			}, states(getLog))
			for _, cmd := range []*store.Command{update, publish, getLog} {
				assert.Equal(t, store.CommandStatusAccepted, f.waitStatus(cmd.Id, store.CommandStatusAccepted).Status)
			}

			firmware, err := f.store.GetFirmwareUpdateStatus(ctx, testStation201)
			require.NoError(t, err)
			assert.Equal(t, store.FirmwareUpdateStatusType("Installed"), firmware.Status, "the firmware store as ever")
			published, err := f.store.GetPublishFirmwareStatus(ctx, testStation201)
			require.NoError(t, err)
			assert.Equal(t, "Published", string(published.Status))

			var completed, progress []string
			for _, ev := range f.events.Take(t) {
				switch ev.Type {
				case events.TypeCommandCompleted:
					completed = append(completed, eventstest.Data[events.CommandCompletedData](t, ev).Action)
				case events.TypeCommandProgress:
					data := eventstest.Data[events.CommandProgressData](t, ev)
					var p commands.Progress
					require.NoError(t, json.Unmarshal(data.Progress, &p))
					progress = append(progress, data.Action+" "+string(p.State))
				}
			}
			assert.Equal(t, []string{"UpdateFirmware", "PublishFirmware", "GetLog"}, completed,
				"one command.completed each, when it was accepted")
			assert.Equal(t, []string{
				"UpdateFirmware Downloading",
				"UpdateFirmware Installed",
				"PublishFirmware Published",
				"GetLog Uploading",
				"GetLog Uploaded",
			}, progress, "one command.progress event per notification, in order")
		})
	}
	require.Len(t, answers[false], 7)
	assert.Equal(t, answers[false], answers[true], "the station of a suspended tenant gets the same answers")
}

// The ReportChargingProfiles of an accepted GetChargingProfiles and the
// NotifyCustomerInformation of an accepted CustomerInformation are collected on their
// commands through the router, to the last part; the reported profiles are stored as
// ever, and no fragment of a customer becomes a setting of the charge station. A charge
// station whose tenant is suspended is no different.
func TestReportsAreCollectedThroughTheRouterOfOcpp201(t *testing.T) {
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
			accepted := func(action, payload string) (*store.Command, int) {
				cmd := f.enqueueFor(testStation201, action, payload)
				require.NotNil(t, cmd.RequestId, "the manager gave %s a request id", action)
				sent := f.waitStatus(cmd.Id, store.CommandStatusSent)
				router.Handle(ctx, testStation201, result(sent, `{"status":"Accepted"}`))
				f.waitStatus(cmd.Id, store.CommandStatusAccepted)
				return cmd, *cmd.RequestId
			}
			notify := func(action string, n int, payload string) {
				answers[suspended] = append(answers[suspended],
					string(call201(t, f, router, action, fmt.Sprintf("%s-%d", action, n), payload)))
			}
			// parts checks the parts on the command (as the handler read them: a tbc of false
			// is left out) and returns the state of its progress
			parts := func(cmd *store.Command, action string, want ...string) string {
				progress := f.progress(cmd.Id)
				require.Len(t, progress.Notifications, len(want))
				for i, n := range progress.Notifications {
					assert.Equal(t, action, n.Action)
					assert.JSONEq(t, want[i], string(n.Payload))
				}
				return string(progress.State)
			}
			profile := func(id int) string {
				return fmt.Sprintf(`{"id":%d,"stackLevel":0,"chargingProfilePurpose":"TxDefaultProfile","chargingProfileKind":"Absolute",`+
					`"chargingSchedule":[{"id":1,"chargingRateUnit":"A","chargingSchedulePeriod":[{"startPeriod":0,"limit":16}]}]}`, id)
			}

			profiles, profilesId := accepted("GetChargingProfiles", `{"requestId":0,"chargingProfile":{"chargingProfilePurpose":"TxDefaultProfile"}}`)
			customer, customerId := accepted("CustomerInformation", `{"requestId":0,"report":true,"clear":false,"customerIdentifier":"customer-1"}`)

			first := fmt.Sprintf(`{"requestId":%d,"chargingLimitSource":"CSO","tbc":true,"evseId":1,"chargingProfile":[%s]}`, profilesId, profile(11))
			last := fmt.Sprintf(`{"requestId":%d,"chargingLimitSource":"CSO","evseId":2,"chargingProfile":[%s]}`, profilesId, profile(12))
			notify("ReportChargingProfiles", 1, first)
			notify("ReportChargingProfiles", 2, last)
			fragment := fmt.Sprintf(`{"data":"Jane Doe","tbc":true,"seqNo":0,"generatedAt":"2026-11-27T12:00:00Z","requestId":%d}`, customerId)
			lastFragment := fmt.Sprintf(`{"data":"jane@example.com","tbc":false,"seqNo":1,"generatedAt":"2026-11-27T12:00:01Z","requestId":%d}`, customerId)
			notify("NotifyCustomerInformation", 1, fragment)
			notify("NotifyCustomerInformation", 2, `{"data":"lost","seqNo":0,"generatedAt":"2026-11-27T12:00:00Z","requestId":1}`) // no command
			notify("NotifyCustomerInformation", 3, lastFragment)

			assert.Equal(t, "complete", parts(profiles, "ReportChargingProfiles", first, last))
			assert.Equal(t, "complete", parts(customer, "NotifyCustomerInformation", fragment,
				strings.Replace(lastFragment, `"tbc":false,`, "", 1)))

			stored, err := f.store.GetChargingProfiles(ctx, testStation201, nil, nil, nil)
			require.NoError(t, err)
			assert.Len(t, stored, 2, "the reported profiles are stored as ever")
			settings, err := f.store.LookupChargeStationSettings(ctx, testStation201)
			require.NoError(t, err)
			if settings != nil {
				assert.Empty(t, settings.Settings, "no fragment is a setting")
			}

			var progress []string
			for _, ev := range f.events.Take(t) {
				if ev.Type == events.TypeCommandProgress {
					data := eventstest.Data[events.CommandProgressData](t, ev)
					var p commands.Progress
					require.NoError(t, json.Unmarshal(data.Progress, &p))
					progress = append(progress, fmt.Sprintf("%s %s %d", data.Action, p.State, len(p.Notifications)))
					assert.NotContains(t, string(data.Progress), "Jane", "the events carry no customer data")
				}
			}
			assert.Equal(t, []string{
				"GetChargingProfiles receiving 1",
				"GetChargingProfiles complete 2",
				"CustomerInformation receiving 1",
				"CustomerInformation complete 2",
			}, progress, "one command.progress event per part, in order")
		})
	}
	require.Len(t, answers[false], 5)
	assert.Equal(t, answers[false], answers[true], "the station of a suspended tenant gets the same answers")
}

// A booted OCPP 2.0.1 charge station without a device model is asked for its base report;
// the parts of its report land on the GetBaseReport, which is complete after the last
// one, and the variables are in the device model. A charge station whose tenant is
// suspended boots, reports and charges like any other.
func TestTheDeviceModelIsReportedThroughTheRouterOfOcpp201(t *testing.T) {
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
			baseReports := &handlers201.BaseReports{Store: f.store, Commands: f.service, Orgs: resolver, Clock: f.clock}
			router := handlers201.NewRouter(f.emitter, f.clock, f.store, resolver, nil, nil, nil, nil, time.Minute,
				schemas.OcppSchemas, f.dispatcher, nil, nil, nil, nil, nil, nil, nil, baseReports, nil, f.tracker, nil, nil, nil)
			call := func(action, messageId, payload string) {
				answers[suspended] = append(answers[suspended], string(call201(t, f, router, action, messageId, payload)))
			}

			call("BootNotification", "boot-1", `{"reason":"PowerUp","chargingStation":{"model":"m","vendorName":"v"}}`)
			var messageId string
			require.Eventually(t, func() bool {
				for _, s := range f.emitter.sent() {
					if s.msg.MessageType == transport.MessageTypeCall && s.msg.Action == "GetBaseReport" {
						messageId = s.msg.MessageId
						return true
					}
				}
				return false
			}, 5*time.Second, 10*time.Millisecond, "the station is asked for its base report")
			cmd := f.waitStatus(messageId, store.CommandStatusSent)
			assert.Equal(t, ptr("svc:device-model"), cmd.Actor)
			require.NotNil(t, cmd.RequestId)
			requestId := *cmd.RequestId
			router.Handle(ctx, testStation201, result(cmd, `{"status":"Accepted"}`))
			f.waitStatus(cmd.Id, store.CommandStatusAccepted)

			variable := func(component, name, value string) string {
				return fmt.Sprintf(`{"component":{"name":%q},"variable":{"name":%q},"variableAttribute":[{"value":%q,"mutability":"ReadWrite"}],`+
					`"variableCharacteristics":{"dataType":"integer","supportsMonitoring":true}}`, component, name, value)
			}
			call("NotifyReport", "report-0", fmt.Sprintf(`{"requestId":%d,"generatedAt":"2026-11-27T12:00:00Z","seqNo":0,"tbc":true,"reportData":[%s]}`,
				requestId, variable("OCPPCommCtrlr", "HeartbeatInterval", "300")))
			assert.Equal(t, commands.ProgressReceiving, f.progress(cmd.Id).State)
			call("NotifyReport", "report-1", fmt.Sprintf(`{"requestId":%d,"generatedAt":"2026-11-27T12:00:01Z","seqNo":1,"tbc":false,"reportData":[%s]}`,
				requestId, variable("DeviceDataCtrlr", "ItemsPerMessage", "4")))

			progress := f.progress(cmd.Id)
			assert.Equal(t, commands.ProgressComplete, progress.State)
			require.Len(t, progress.Notifications, 2)
			assert.Equal(t, "NotifyReport", progress.Notifications[1].Action)
			assert.JSONEq(t, fmt.Sprintf(`{"requestId":%d,"seqNo":1,"tbc":false,"generatedAt":"2026-11-27T12:00:01Z","items":1}`, requestId),
				string(progress.Notifications[1].Payload))

			req, err := f.store.GetDeviceModelReportRequest(ctx, testStation201, requestId)
			require.NoError(t, err)
			assert.Equal(t, store.DeviceModelReportComplete, req.Status)
			assert.Equal(t, 2, req.Frames)
			assert.Equal(t, &cmd.Id, req.CommandId)
			_, total, err := f.store.ListDeviceModelVariables(ctx, testStation201, store.DeviceModelFilter{})
			require.NoError(t, err)
			assert.Equal(t, 2, total)

			call("TransactionEvent", "te-1", transactionEvent("Started", 0, "tx-1", nil, ""))
			transaction, err := f.store.FindTransaction(ctx, testStation201, "tx-1")
			require.NoError(t, err)
			assert.NotNil(t, transaction, "the station charges")
		})
	}
	assert.Equal(t, answers[false], answers[true], "the station of a suspended tenant gets the same answers")
}

// The monitors that the API stores as pending for a SetVariableMonitoring take the monitor
// ids that the charge station answers (the id of the call is the id of the command); a
// monitoring report lands on its GetMonitoringReport, which is complete after the last
// part, and updates the monitors; an event of a monitor has its severity. A charge station
// whose tenant is suspended is followed like any other.
func TestMonitoringIsFollowedThroughTheRouterOfOcpp201(t *testing.T) {
	answers := map[bool][]string{}
	for name, suspended := range map[string]bool{"active tenant": false, "suspended tenant": true} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			f := newFixture(t)
			resolver := &tenancy.Resolver{Stations: f.store}
			org := store.LegacyOrgId
			if suspended {
				require.NoError(t, f.store.PutTenant(ctx, &store.Tenant{OrgId: testOrgId, Path: store.OrgPathLabel(testOrgId),
					Slug: "tenant-a", OrgKey: "k7f2", Hostnames: []string{"a.example"}}))
				found, err := f.store.SetTenantStatus(ctx, testOrgId, store.TenantStatusSuspended)
				require.NoError(t, err)
				require.True(t, found)
				require.NoError(t, f.store.SetChargeStationAuth(ctx, testStation201, &store.ChargeStationAuth{OrgId: testOrgId}))
				resolver = &tenancy.Resolver{Mode: tenancy.ModeMulti, Tenants: f.store, Stations: f.store}
				f.service.Registry = f.store
				org = testOrgId
			}
			router := f.router201(resolver)
			notify := func(action string, n int, payload string) {
				answers[suspended] = append(answers[suspended],
					string(call201(t, f, router, action, fmt.Sprintf("%s-%d", action, n), payload)))
			}
			monitor := func(monitorId int) *store.VariableMonitoringConfig {
				t.Helper()
				m, err := f.store.GetVariableMonitoringByMonitorId(ctx, testStation201, monitorId)
				require.NoError(t, err)
				return m
			}

			commandId := uuid.Must(uuid.NewV7()).String()
			for _, variable := range []string{"Current", "Voltage"} {
				require.NoError(t, f.store.SetVariableMonitoring(ctx, testStation201, &store.VariableMonitoringConfig{
					ChargeStationId: testStation201, ComponentName: "EVSE", VariableName: variable, MonitorType: store.MonitoringTypeUpperThreshold,
					Value: 32, Severity: 2, Status: store.VariableMonitoringPending, CommandId: &commandId,
				}))
			}
			set, err := f.service.Enqueue(ctx, &store.Command{Id: commandId, OrgId: testOrgId, StationKey: testStation201,
				Action: "SetVariableMonitoring", Actor: ptr("user:alice"),
				Payload: json.RawMessage(`{"setMonitoringData":[` +
					`{"value":32,"type":"UpperThreshold","severity":2,"component":{"name":"EVSE"},"variable":{"name":"Current"}},` +
					`{"value":32,"type":"UpperThreshold","severity":2,"component":{"name":"EVSE"},"variable":{"name":"Voltage"}}]}`)})
			require.NoError(t, err)
			sent := f.waitStatus(set.Id, store.CommandStatusSent)
			router.Handle(ctx, testStation201, result(sent, `{"setMonitoringResult":[`+
				`{"id":7,"status":"Accepted","type":"UpperThreshold","severity":2,"component":{"name":"EVSE"},"variable":{"name":"Current"}},`+
				`{"status":"UnknownVariable","type":"UpperThreshold","severity":2,"component":{"name":"EVSE"},"variable":{"name":"Voltage"}}]}`))
			accepted := monitor(7)
			assert.Equal(t, "Current", accepted.VariableName)
			assert.Equal(t, store.VariableMonitoringAccepted, accepted.Status)
			assert.Equal(t, &commandId, accepted.CommandId)
			assert.Equal(t, org, accepted.OrgId)
			monitors, err := f.store.ListVariableMonitoringByCommand(ctx, testStation201, commandId)
			require.NoError(t, err)
			require.Len(t, monitors, 2, "the accepted monitor took the place of its pending one")
			assert.Equal(t, "Voltage", monitors[0].VariableName)
			assert.Equal(t, "UnknownVariable", monitors[0].Status)
			assert.Nil(t, monitors[0].MonitorId)

			report := f.enqueueFor(testStation201, "GetMonitoringReport", `{"requestId":0,"monitoringCriteria":["ThresholdMonitoring"]}`)
			require.NotNil(t, report.RequestId, "the manager gave the report a request id")
			requestId := *report.RequestId
			router.Handle(ctx, testStation201, result(f.waitStatus(report.Id, store.CommandStatusSent), `{"status":"Accepted"}`))
			f.waitStatus(report.Id, store.CommandStatusAccepted)

			reported := func(id int, variable string, severity int) string {
				return fmt.Sprintf(`{"component":{"name":"EVSE","evse":{"id":1}},"variable":{"name":%q},`+
					`"variableMonitoring":[{"id":%d,"transaction":false,"value":40,"type":"UpperThreshold","severity":%d}]}`, variable, id, severity)
			}
			notify("NotifyMonitoringReport", 0, fmt.Sprintf(`{"requestId":%d,"seqNo":0,"tbc":true,"generatedAt":"2026-11-27T12:00:00Z","monitor":[%s,%s]}`,
				requestId, reported(7, "Current", 3), reported(8, "Power", 1)))
			assert.Equal(t, commands.ProgressReceiving, f.progress(report.Id).State)
			notify("NotifyMonitoringReport", 1, fmt.Sprintf(`{"requestId":%d,"seqNo":1,"generatedAt":"2026-11-27T12:00:01Z","monitor":[%s]}`,
				requestId, reported(9, "Temperature", 4)))

			progress := f.progress(report.Id)
			assert.Equal(t, commands.ProgressComplete, progress.State)
			require.Len(t, progress.Notifications, 2)
			assert.Equal(t, "NotifyMonitoringReport", progress.Notifications[1].Action)
			assert.JSONEq(t, fmt.Sprintf(`{"requestId":%d,"seqNo":1,"tbc":false,"generatedAt":"2026-11-27T12:00:01Z","monitors":1}`, requestId),
				string(progress.Notifications[1].Payload))
			reports, total, err := f.store.ListDeviceReports(ctx, testStation201, 0, 10)
			require.NoError(t, err)
			assert.Equal(t, 2, total)
			for _, r := range reports {
				assert.Equal(t, ptr(handlers201.MonitoringReportType), r.ReportType)
				assert.Equal(t, requestId, r.RequestId)
			}

			updated := monitor(7)
			assert.Equal(t, 3, updated.Severity, "the report has the monitor as the station has it")
			assert.Equal(t, store.VariableMonitoringSourceReport, updated.Source)
			assert.Equal(t, &commandId, updated.CommandId, "the monitor keeps the command that asked for it")
			assert.Equal(t, ptr(1), updated.EvseId)
			for _, id := range []int{8, 9} {
				assert.Equal(t, store.VariableMonitoringSourceReport, monitor(id).Source)
				assert.Equal(t, org, monitor(id).OrgId)
			}

			notify("NotifyEvent", 0, `{"generatedAt":"2026-11-27T12:01:00Z","seqNo":0,"eventData":[{"eventId":1,`+
				`"timestamp":"2026-11-27T12:01:00Z","trigger":"Alerting","actualValue":"700","eventNotificationType":"CustomMonitor",`+
				`"component":{"name":"EVSE","evse":{"id":1}},"variable":{"name":"Power"},"variableMonitoringId":8}]}`)
			events, total, err := f.store.ListChargeStationEvents(ctx, testStation201, store.ChargeStationEventFilter{}, 0, 10)
			require.NoError(t, err)
			require.Equal(t, 1, total)
			assert.Equal(t, ptr(1), events[0].Severity, "the severity of monitor 8")
			assert.Equal(t, org, events[0].OrgId)
		})
	}
	assert.Equal(t, answers[false], answers[true], "the station of a suspended tenant gets the same answers")
}

// A display message sent with displaymessages.Send is pending until the charge station
// accepts its SetDisplayMessage; the answer to a GetDisplayMessages without a filter lands
// on the command, which is complete after the last part, and reconciles the stored
// messages: those of the charge station that it did not name go. A charge station whose
// tenant is suspended is followed like any other.
func TestDisplayMessagesAreFollowedThroughTheRouterOfOcpp201(t *testing.T) {
	answers := map[bool][]string{}
	for name, suspended := range map[string]bool{"active tenant": false, "suspended tenant": true} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			f := newFixture(t)
			resolver := &tenancy.Resolver{Stations: f.store}
			org := store.LegacyOrgId
			if suspended {
				require.NoError(t, f.store.PutTenant(ctx, &store.Tenant{OrgId: testOrgId, Path: store.OrgPathLabel(testOrgId),
					Slug: "tenant-a", OrgKey: "k7f2", Hostnames: []string{"a.example"}}))
				found, err := f.store.SetTenantStatus(ctx, testOrgId, store.TenantStatusSuspended)
				require.NoError(t, err)
				require.True(t, found)
				require.NoError(t, f.store.SetChargeStationAuth(ctx, testStation201, &store.ChargeStationAuth{OrgId: testOrgId}))
				resolver = &tenancy.Resolver{Mode: tenancy.ModeMulti, Tenants: f.store, Stations: f.store}
				f.service.Registry = f.store
				org = testOrgId
			}
			router := f.router201(resolver)
			message := func(id int) *store.DisplayMessage {
				t.Helper()
				m, err := f.store.GetDisplayMessage(ctx, testStation201, id)
				require.NoError(t, err)
				return m
			}
			require.NoError(t, f.store.SetDisplayMessage(ctx, &store.DisplayMessage{ChargeStationId: testStation201, Id: 50,
				Priority: store.MessagePriorityNormalCycle, Message: store.MessageContent{Format: store.MessageFormatUTF8, Content: "Old"},
				SyncStatus: store.DisplayMessageReported, Source: store.DisplayMessageSourceStation}))

			set, err := displaymessages.Send(ctx, f.store, f.service, &store.Command{OrgId: testOrgId, StationKey: testStation201,
				Actor: ptr("user:alice")}, &store.DisplayMessage{Priority: store.MessagePriorityInFront,
				Message: store.MessageContent{Format: store.MessageFormatUTF8, Content: "Welcome"}})
			require.NoError(t, err)
			assert.Equal(t, store.DisplayMessagePending, message(51).SyncStatus, "the next id after the stored ones")
			router.Handle(ctx, testStation201, result(f.waitStatus(set.Id, store.CommandStatusSent), `{"status":"Accepted"}`))
			f.waitStatus(set.Id, store.CommandStatusAccepted)
			accepted := message(51)
			assert.Equal(t, store.DisplayMessageAccepted, accepted.SyncStatus)
			assert.Equal(t, &set.Id, accepted.CommandId)
			assert.Equal(t, org, accepted.OrgId)

			get := f.enqueueFor(testStation201, "GetDisplayMessages", `{"requestId":0}`)
			require.NotNil(t, get.RequestId, "the manager gave the request a request id")
			requestId := *get.RequestId
			router.Handle(ctx, testStation201, result(f.waitStatus(get.Id, store.CommandStatusSent), `{"status":"Accepted"}`))
			f.waitStatus(get.Id, store.CommandStatusAccepted)

			info := func(id int, content string) string {
				return fmt.Sprintf(`{"id":%d,"priority":"NormalCycle","message":{"format":"UTF8","content":%q}}`, id, content)
			}
			for n, payload := range []string{
				fmt.Sprintf(`{"requestId":%d,"tbc":true,"messageInfo":[%s,%s]}`, requestId, info(51, "Welcome"), info(60, "Theirs")),
				fmt.Sprintf(`{"requestId":%d,"messageInfo":[%s]}`, requestId, info(61, "Also theirs")),
			} {
				answers[suspended] = append(answers[suspended],
					string(call201(t, f, router, "NotifyDisplayMessages", fmt.Sprintf("notify-%d", n), payload)))
				if n == 0 {
					assert.Equal(t, commands.ProgressReceiving, f.progress(get.Id).State)
				}
			}

			progress := f.progress(get.Id)
			assert.Equal(t, commands.ProgressComplete, progress.State)
			require.Len(t, progress.Notifications, 2)
			assert.Equal(t, "NotifyDisplayMessages", progress.Notifications[1].Action)
			assert.False(t, message(51).MissingOnStation)
			assert.Nil(t, message(50), "a message of the station that the report did not name is gone")
			for _, id := range []int{60, 61} {
				m := message(id)
				require.NotNil(t, m, id)
				assert.Equal(t, store.DisplayMessageSourceStation, m.Source)
				assert.Equal(t, org, m.OrgId)
			}
		})
	}
	assert.Equal(t, answers[false], answers[true], "the station of a suspended tenant gets the same answers")
}
