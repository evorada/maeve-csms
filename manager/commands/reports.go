// SPDX-License-Identifier: Apache-2.0

package commands

import (
	"context"
	"encoding/json"
	"slices"

	"github.com/thoughtworks/maeve-csms/manager/store"
	"golang.org/x/exp/slog"
)

// reportNotifications are the OCPP 2.0.1 messages in which a station reports, in one or
// more parts, what a command asked for, with the actions of the commands that ask for
// them: the requestId of a part is the one of the command, and the part whose tbc is false
// or left out is the last.
var reportNotifications = map[string][]string{
	"NotifyCustomerInformation": {"CustomerInformation"},
	"ReportChargingProfiles":    {"GetChargingProfiles"},
	"NotifyDisplayMessages":     {"GetDisplayMessages"},
	// summaries of the parts: the device model has the variables, the stored monitors
	// the monitors
	"NotifyReport":           {"GetBaseReport", "GetReport"},
	"NotifyMonitoringReport": {"GetMonitoringReport"},
}

// OnReportNotification records a part of an OCPP 2.0.1 report of a station
// (ReportChargingProfiles, NotifyCustomerInformation, NotifyDisplayMessages, a summary of a
// NotifyReport or of a NotifyMonitoringReport, as payload) on the command that asked for
// it: the GetChargingProfiles, CustomerInformation, GetDisplayMessages, GetBaseReport,
// GetReport or GetMonitoringReport
// of the station with the requestId of the part
// (FindCommandByRequestId; the newest when two actions have it), when the station
// accepted it. The part
// is appended to the notifications of the command, whose progress is receiving until the
// last part makes it complete; each part emits command.progress. A part without a
// requestId, one that no accepted command has, and one that comes after the last part
// change no command: they are logged and dropped.
func (t *Tracker) OnReportNotification(ctx context.Context, stationKey, notification string, payload json.RawMessage) {
	actions, ok := reportNotifications[notification]
	var part struct {
		RequestId *int  `json:"requestId"`
		Tbc       *bool `json:"tbc"`
	}
	if !ok {
		return
	}
	if err := json.Unmarshal(payload, &part); err != nil || part.RequestId == nil {
		slog.Warn("a report without a request id is for no command, it is dropped", "stationKey", stationKey,
			"notification", notification)
		return
	}
	state := ProgressComplete
	if part.Tbc != nil && *part.Tbc {
		state = ProgressReceiving
	}
	log := slog.With("stationKey", stationKey, "notification", notification, "requestId", *part.RequestId)
	var cmd *store.Command
	for _, action := range actions {
		found, err := t.Store.FindCommandByRequestId(ctx, stationKey, action, *part.RequestId)
		if err != nil {
			log.Error("finding the command of a report, the report is dropped", "action", action, "err", err)
			return
		}
		if found != nil && (cmd == nil || found.CreatedAt.After(cmd.CreatedAt)) {
			cmd = found
		}
	}
	if cmd == nil || cmd.Status != store.CommandStatusAccepted {
		log.Warn("a report for no accepted command is dropped")
		return
	}

	now := t.Clock.Now()
	var late bool
	err := t.Tx.RunInTx(ctx, func(ctx context.Context) error {
		latest, err := t.Store.GetCommand(ctx, cmd.Id)
		if err != nil || latest == nil {
			return err
		}
		progress := progressOf(latest)
		if late = progress.State == ProgressComplete; late {
			return nil
		}
		progress.State = state
		progress.Notifications = append(slices.Clip(progress.Notifications),
			Notification{Action: notification, At: now, Payload: payload})
		return t.setProgress(ctx, cmd.Id, progress, now)
	})
	switch {
	case err != nil:
		log.Error("storing a report on its command, the report is dropped", "commandId", cmd.Id, "action", cmd.Action, "err", err)
	case late:
		log.Warn("a report after the last part is dropped", "commandId", cmd.Id)
	}
}
