// SPDX-License-Identifier: Apache-2.0

package commands

import (
	"context"
	"encoding/json"
	"slices"
	"strconv"

	"github.com/thoughtworks/maeve-csms/manager/store"
	"golang.org/x/exp/slog"
)

// The actions that move a file, whose transfers the Tracker follows through the status
// notifications of the stations: those of OCPP 1.6, and UpdateFirmware, GetLog and
// PublishFirmware of OCPP 2.0.1.
const (
	actionUpdateFirmware       = "UpdateFirmware"
	actionSignedUpdateFirmware = "SignedUpdateFirmware"
	actionGetDiagnostics       = "GetDiagnostics"
	actionGetLog               = "GetLog"
	actionPublishFirmware      = "PublishFirmware"
)

const (
	// transferIdle is what a station that moves no file reports: it never changes the
	// progress of a command.
	transferIdle = "Idle"
	// transferUploaded is what a station reports when its upload is done.
	transferUploaded = "Uploaded"
	// sourceUpload marks the progress that the arrival of an upload set.
	sourceUpload = "upload"
)

var firmwareEnds = []string{"Installed", "InstallationFailed", "DownloadFailed", "InvalidSignature", "InstallVerificationFailed"}

// transferEnds are the statuses after which a station reports nothing more on the
// transfer of a command, by action: the progress of the command stays as it is then.
var transferEnds = map[string][]string{
	actionUpdateFirmware:       firmwareEnds,
	actionSignedUpdateFirmware: firmwareEnds,
	actionGetDiagnostics:       {transferUploaded, "UploadFailed"},
	actionGetLog:               {transferUploaded, "UploadFailure", "BadMessage", "NotSupportedOperation", "PermissionDenied"},
	actionPublishFirmware:      {"Published", "PublishFailed", "DownloadFailed", "InvalidChecksum"},
}

// transferNotifications are the OCPP 2.0.1 notifications on a transfer, with the action
// of the command that each is for: the request id of the notification is the one of the
// command.
var transferNotifications = map[string]string{
	"FirmwareStatusNotification":        actionUpdateFirmware,
	"PublishFirmwareStatusNotification": actionPublishFirmware,
	"LogStatusNotification":             actionGetLog,
}

// FileStatusSink sets the status of the stored file into which a station uploads, as the
// station reports on the upload. The file service implements it; without one the Tracker
// records the progress only.
type FileStatusSink interface {
	// MarkStationUploadFailed marks the file failed when it still waits for its upload.
	MarkStationUploadFailed(ctx context.Context, fileId string) error
	// EnsureAvailable reports whether the content of the file arrived.
	EnsureAvailable(ctx context.Context, fileId string) (bool, error)
}

// OnFirmwareStatus records what a station reports on a firmware update as the progress of
// the newest accepted command that asked for it: an UpdateFirmware when requestId is nil
// (FirmwareStatusNotification), else the SignedUpdateFirmware with that requestId
// (SignedFirmwareStatusNotification).
func (t *Tracker) OnFirmwareStatus(ctx context.Context, stationKey, status string, requestId *int) {
	action := actionUpdateFirmware
	if requestId != nil {
		action = actionSignedUpdateFirmware
	}
	t.onTransferStatus(ctx, stationKey, action, status, requestId)
}

// OnDiagnosticsStatus records what a station reports on the upload of its diagnostics as
// the progress of its newest accepted GetDiagnostics.
func (t *Tracker) OnDiagnosticsStatus(ctx context.Context, stationKey, status string) {
	t.onTransferStatus(ctx, stationKey, actionGetDiagnostics, status, nil)
}

// OnLogStatus records what a station reports on the upload of a log as the progress of
// its accepted GetLog with the requestId. Without a requestId the report is for no
// command.
func (t *Tracker) OnLogStatus(ctx context.Context, stationKey, status string, requestId *int) {
	if requestId == nil {
		return
	}
	t.onTransferStatus(ctx, stationKey, actionGetLog, status, requestId)
}

// OnTransferNotification records an OCPP 2.0.1 notification of a station on a transfer
// (FirmwareStatusNotification, PublishFirmwareStatusNotification, LogStatusNotification,
// as payload) on the command that asked for the transfer: the UpdateFirmware,
// PublishFirmware or GetLog of the station with the requestId of the notification
// (FindCommandByRequestId), when the station accepted it. The status becomes the state of
// the progress of the command and the notification is appended to its notifications, as
// for an OCPP 1.6 transfer. A notification without a requestId, or with one that no
// accepted command has, changes no command.
func (t *Tracker) OnTransferNotification(ctx context.Context, stationKey, notification string, payload json.RawMessage) {
	action, ok := transferNotifications[notification]
	var report struct {
		Status    string `json:"status"`
		RequestId *int   `json:"requestId"`
	}
	if !ok || json.Unmarshal(payload, &report) != nil || report.RequestId == nil || report.Status == "" || report.Status == transferIdle {
		return
	}
	log := slog.With("stationKey", stationKey, "action", action, "status", report.Status, "requestId", *report.RequestId)
	cmd, err := t.Store.FindCommandByRequestId(ctx, stationKey, action, *report.RequestId)
	if err != nil {
		log.Error("finding the command of a transfer status", "err", err)
		return
	}
	if cmd == nil || cmd.Status != store.CommandStatusAccepted {
		return
	}
	t.advanceTransfer(ctx, log, cmd, report.Status, &Notification{Action: notification, Payload: payload})
}

// onTransferStatus records a status of a transfer on the newest accepted command of the
// action of the station (with the requestId, when there is one). Idle, a status that the
// command has already and any status after the end of the transfer change nothing. The
// stored file of an upload follows the report: an upload that the station reports done
// but that did not arrive, and an upload that failed, fail the file.
func (t *Tracker) onTransferStatus(ctx context.Context, stationKey, action, status string, requestId *int) {
	if status == "" || status == transferIdle {
		return
	}
	log := slog.With("stationKey", stationKey, "action", action, "status", status)
	filter := store.CommandFilter{
		StationKey: stationKey,
		Actions:    []string{action},
		Statuses:   []store.CommandStatus{store.CommandStatusAccepted},
		Limit:      1,
	}
	if requestId != nil {
		filter.PayloadContains = json.RawMessage(`{"requestId":` + strconv.Itoa(*requestId) + `}`)
	}
	found, _, err := t.Store.ListCommands(ctx, filter)
	if err != nil {
		log.Error("finding the command of a transfer status", "err", err)
		return
	}
	if len(found) == 0 {
		return
	}
	t.advanceTransfer(ctx, log, found[0], status, nil)
}

// advanceTransfer moves the transfer of a command on to the status that its station
// reported, with the notification that reported it (nil for OCPP 1.6). Idle, a status
// that the command has already and any status after the end of the transfer change
// nothing. The stored file of an upload follows the report: an upload that the station
// reports done but that did not arrive, and an upload that failed, fail the file.
func (t *Tracker) advanceTransfer(ctx context.Context, log *slog.Logger, cmd *store.Command, status string, note *Notification) {
	action := cmd.Action
	current := progressOf(cmd)
	if !transferAdvances(action, current, status) {
		return
	}

	next := Progress{State: ProgressState(status), FileId: current.FileId, Protocol: current.Protocol}
	// the file is settled outside the transaction: it may ask the object store
	if next.FileId != "" && t.Files != nil && isUpload(action) {
		if err := t.settleUpload(ctx, action, &next); err != nil {
			log.Error("setting the status of the file of an upload", "commandId", cmd.Id, "fileId", next.FileId, "err", err)
		}
	}
	now := t.Clock.Now()
	err := t.Tx.RunInTx(ctx, func(ctx context.Context) error {
		latest, err := t.Store.GetCommand(ctx, cmd.Id)
		if err != nil || latest == nil {
			return err
		}
		progress := progressOf(latest)
		if !transferAdvances(action, progress, status) {
			return nil
		}
		next.Notifications = progress.Notifications
		if note != nil {
			note.At = now
			next.Notifications = append(slices.Clip(next.Notifications), *note)
		}
		return t.setProgress(ctx, cmd.Id, next, now)
	})
	if err != nil {
		log.Error("storing the progress of a transfer", "commandId", cmd.Id, "err", err)
	}
}

// settleUpload sets the status of the file of an upload as the station reports it.
func (t *Tracker) settleUpload(ctx context.Context, action string, next *Progress) error {
	switch status := string(next.State); {
	case status == transferUploaded:
		arrived, err := t.Files.EnsureAvailable(ctx, next.FileId)
		if err != nil || arrived {
			return err
		}
		next.FileMissing = true
		return t.Files.MarkStationUploadFailed(ctx, next.FileId)
	case slices.Contains(transferEnds[action], status):
		return t.Files.MarkStationUploadFailed(ctx, next.FileId)
	}
	return nil
}

// OnStationUpload records on the command that asked for it that the upload of its station
// arrived, unless the station reported the end of the upload already: the progress
// becomes Uploaded, with the file and the source "upload". It is how a station that never
// reports on its upload still completes. It never fails the upload: its errors are logged.
func (t *Tracker) OnStationUpload(ctx context.Context, commandId, fileId string) {
	now := t.Clock.Now()
	err := t.Tx.RunInTx(ctx, func(ctx context.Context) error {
		cmd, err := t.Store.GetCommand(ctx, commandId)
		if err != nil || cmd == nil || !isUpload(cmd.Action) {
			return err
		}
		current := progressOf(cmd)
		if slices.Contains(transferEnds[cmd.Action], string(current.State)) {
			return nil
		}
		return t.setProgress(ctx, cmd.Id, Progress{
			State: transferUploaded, FileId: fileId, Protocol: current.Protocol, Source: sourceUpload,
			Notifications: current.Notifications,
		}, now)
	})
	if err != nil {
		slog.Error("recording an upload on its command", "commandId", commandId, "fileId", fileId, "err", err)
	}
}

// transferAdvances reports whether a status moves the transfer of a command of the action
// on from its progress.
func transferAdvances(action string, current Progress, status string) bool {
	return string(current.State) != status && !slices.Contains(transferEnds[action], string(current.State))
}

// isUpload reports whether the action asks a station to upload a file.
func isUpload(action string) bool {
	return action == actionGetDiagnostics || action == actionGetLog
}

// progressOf returns the progress of a command; an empty one when it has none.
func progressOf(cmd *store.Command) Progress {
	var progress Progress
	if len(cmd.Progress) > 0 && json.Unmarshal(cmd.Progress, &progress) != nil {
		// a progress that cannot be read is replaced by the next report
		return Progress{}
	}
	return progress
}
