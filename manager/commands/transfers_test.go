// SPDX-License-Identifier: Apache-2.0

package commands_test

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/thoughtworks/maeve-csms/manager/commands"
	"github.com/thoughtworks/maeve-csms/manager/events"
	"github.com/thoughtworks/maeve-csms/manager/events/eventstest"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/transport"
)

const (
	firmwareRef = "cpms-file://0193b2c4-0000-7000-8000-00000000f001?protocol=https"
	uploadRef   = "cpms-upload://0193b2c4-0000-7000-8000-00000000f002"
	uploadFile  = "0193b2c4-0000-7000-8000-00000000f002"
	secretURL   = "https://files.example.com/d/the-secret-token"
)

// fileSink is a FileStatusSink that records the files it failed.
type fileSink struct {
	mu      sync.Mutex
	arrived map[string]bool
	failed  []string
}

func (s *fileSink) MarkStationUploadFailed(_ context.Context, fileId string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.failed = append(s.failed, fileId)
	return nil
}

func (s *fileSink) EnsureAvailable(_ context.Context, fileId string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.arrived[fileId], nil
}

func (s *fileSink) failedFiles() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.failed...)
}

// withFiles makes the commands that move a file carry their file in their progress, as
// the file hooks do, and gives the tracker the sink.
func (f *fixture) withFiles(sink *fileSink) {
	f.service.Preprocessors = []commands.Preprocessor{preprocessorFunc(func(_ context.Context, cmd *store.Command) error {
		if strings.Contains(string(cmd.Payload), "cpms-") {
			cmd.Progress = json.RawMessage(`{"state":"queued","fileId":"` + uploadFile + `","protocol":"https"}`)
		}
		return nil
	})}
	if sink != nil {
		f.tracker.Files = sink
	}
}

func TestTheHandlersOfATransferSeeTheStoredPayload(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	f.dispatcher.Resolvers = []commands.PayloadResolver{resolverFunc(func(_ context.Context, cmd *store.Command) (json.RawMessage, error) {
		return json.RawMessage(strings.NewReplacer(firmwareRef, secretURL, uploadRef, secretURL).Replace(string(cmd.Payload))), nil
	})}
	router := f.router()

	for i, tc := range []struct {
		action, payload, response string
		location                  func() string
	}{
		{"UpdateFirmware", `{"location":"` + firmwareRef + `","retrieveDate":"2026-11-27T12:00:00Z"}`, `{}`, func() string {
			status, err := f.store.GetFirmwareUpdateStatus(ctx, testStation)
			require.NoError(t, err)
			return status.Location
		}},
		{"GetDiagnostics", `{"location":"` + uploadRef + `"}`, `{"fileName":"diag.zip"}`, func() string {
			status, err := f.store.GetDiagnosticsStatus(ctx, testStation)
			require.NoError(t, err)
			return status.Location
		}},
	} {
		t.Run(tc.action, func(t *testing.T) {
			cmd := f.enqueue(tc.action, tc.payload)
			sent := f.waitSent(i + 1)[i].msg
			assert.Contains(t, string(sent.RequestPayload), secretURL, "the station gets the URL")

			router.Handle(ctx, testStation, &transport.Message{MessageType: transport.MessageTypeCallResult, Action: tc.action,
				MessageId: cmd.Id, RequestPayload: sent.RequestPayload, ResponsePayload: json.RawMessage(tc.response)})

			assert.Equal(t, store.CommandStatusAccepted, f.get(cmd.Id).Status)
			assert.True(t, strings.HasPrefix(tc.location(), "cpms-"), "the status store keeps the reference: %s", tc.location())
			assert.NotContains(t, string(f.get(cmd.Id).Payload), secretURL)
		})
	}
}

func TestAFirmwareUpdateBecomesTheProgressOfItsCommand(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	f.withFiles(nil)
	older := f.answered("UpdateFirmware", `{"location":"https://fw.example.com/old.bin","retrieveDate":"2026-11-27T12:00:00Z"}`, `{}`)
	cmd := f.answered("UpdateFirmware", `{"location":"`+firmwareRef+`","retrieveDate":"2026-11-27T12:00:00Z"}`, `{}`)
	f.progressEvents()

	for _, status := range []string{"Idle", "Downloading", "Downloading", "Idle", "Downloaded", "Installing", "Installed", "InstallationFailed", "Downloading"} {
		f.tracker.OnFirmwareStatus(ctx, testStation, status, nil)
	}

	assert.Equal(t, &commands.Progress{State: "Installed", FileId: uploadFile, Protocol: "https"}, f.progress(cmd.Id))
	var states []string
	for _, ev := range f.progressEvents() {
		data := eventstest.Data[events.CommandProgressData](t, ev)
		assert.Equal(t, cmd.Id, data.CommandId)
		var progress commands.Progress
		require.NoError(t, json.Unmarshal(data.Progress, &progress))
		states = append(states, string(progress.State))
	}
	assert.Equal(t, []string{"Downloading", "Downloaded", "Installing", "Installed"}, states,
		"one event per change; Idle, a repeat and anything after the end change nothing")
	assert.Nil(t, f.progress(older.Id), "the newest accepted command takes the report")

	t.Run("a station without an accepted command", func(t *testing.T) {
		f.tracker.OnFirmwareStatus(ctx, "k7f2.CP002", "Downloading", nil)
		f.assertNoProgressEvent()
	})
}

func TestASignedFirmwareUpdateIsFoundByItsRequestId(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	signed := func(requestId string) string {
		return `{"requestId":` + requestId + `,"firmware":{"location":"https://fw.example.com/fw.bin","retrieveDateTime":"2026-11-27T12:00:00Z",` +
			`"signingCertificate":"-----BEGIN CERTIFICATE-----","signature":"c2lnbmF0dXJl"}}`
	}
	first := f.answered("SignedUpdateFirmware", signed("1"), `{"status":"Accepted"}`)
	second := f.answered("SignedUpdateFirmware", signed("2"), `{"status":"Accepted"}`)

	f.tracker.OnFirmwareStatus(ctx, testStation, "Downloading", ptr(1))
	f.tracker.OnFirmwareStatus(ctx, testStation, "InvalidSignature", ptr(2))
	f.tracker.OnFirmwareStatus(ctx, testStation, "Downloaded", ptr(3))

	assert.Equal(t, commands.ProgressState("Downloading"), f.progress(first.Id).State)
	assert.Equal(t, commands.ProgressState("InvalidSignature"), f.progress(second.Id).State)
	t.Run("a FirmwareStatusNotification is for an UpdateFirmware", func(t *testing.T) {
		f.tracker.OnFirmwareStatus(ctx, testStation, "Installed", nil)
		assert.Equal(t, commands.ProgressState("Downloading"), f.progress(first.Id).State)
	})
}

func TestTheUploadOfDiagnosticsSetsItsFile(t *testing.T) {
	ctx := context.Background()

	t.Run("an upload that arrived", func(t *testing.T) {
		f := newFixture(t)
		sink := &fileSink{arrived: map[string]bool{uploadFile: true}}
		f.withFiles(sink)
		cmd := f.answered("GetDiagnostics", `{"location":"`+uploadRef+`"}`, `{"fileName":"diag.zip"}`)

		f.tracker.OnDiagnosticsStatus(ctx, testStation, "Uploading")
		f.tracker.OnDiagnosticsStatus(ctx, testStation, "Uploaded")

		assert.Equal(t, &commands.Progress{State: "Uploaded", FileId: uploadFile, Protocol: "https"}, f.progress(cmd.Id))
		assert.Empty(t, sink.failedFiles())
	})

	t.Run("an upload that the station reports but that did not arrive", func(t *testing.T) {
		f := newFixture(t)
		sink := &fileSink{}
		f.withFiles(sink)
		cmd := f.answered("GetDiagnostics", `{"location":"`+uploadRef+`"}`, `{"fileName":"diag.zip"}`)

		f.tracker.OnDiagnosticsStatus(ctx, testStation, "Uploaded")

		assert.Equal(t, &commands.Progress{State: "Uploaded", FileId: uploadFile, Protocol: "https", FileMissing: true}, f.progress(cmd.Id))
		assert.Equal(t, []string{uploadFile}, sink.failedFiles())
	})

	t.Run("an upload that failed", func(t *testing.T) {
		f := newFixture(t)
		sink := &fileSink{}
		f.withFiles(sink)
		cmd := f.answered("GetDiagnostics", `{"location":"`+uploadRef+`"}`, `{"fileName":"diag.zip"}`)

		f.tracker.OnDiagnosticsStatus(ctx, testStation, "UploadFailed")
		f.tracker.OnStationUpload(ctx, cmd.Id, uploadFile)

		assert.Equal(t, &commands.Progress{State: "UploadFailed", FileId: uploadFile, Protocol: "https"}, f.progress(cmd.Id),
			"an upload after the end changes nothing")
		assert.Equal(t, []string{uploadFile}, sink.failedFiles())
	})

	t.Run("the URL of a caller has no file", func(t *testing.T) {
		f := newFixture(t)
		sink := &fileSink{}
		f.withFiles(sink)
		cmd := f.answered("GetDiagnostics", `{"location":"ftp://user:pass@diag.example.com/"}`, `{}`)

		f.tracker.OnDiagnosticsStatus(ctx, testStation, "UploadFailed")

		assert.Equal(t, &commands.Progress{State: "UploadFailed"}, f.progress(cmd.Id))
		assert.Empty(t, sink.failedFiles())
	})
}

func TestTheUploadOfALogIsFoundByItsRequestId(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	sink := &fileSink{}
	f.withFiles(sink)
	getLog := func(requestId string) string {
		return `{"logType":"DiagnosticsLog","requestId":` + requestId + `,"log":{"remoteLocation":"` + uploadRef + `"}}`
	}
	first := f.answered("GetLog", getLog("7"), `{"status":"Accepted"}`)
	second := f.answered("GetLog", getLog("8"), `{"status":"Accepted"}`)
	f.progressEvents()

	f.tracker.OnLogStatus(ctx, testStation, "Uploading", nil)
	f.assertNoProgressEvent()
	f.tracker.OnLogStatus(ctx, testStation, "Uploading", ptr(7))
	f.tracker.OnLogStatus(ctx, testStation, "PermissionDenied", ptr(8))

	assert.Equal(t, commands.ProgressState("Uploading"), f.progress(first.Id).State)
	assert.Equal(t, commands.ProgressState("PermissionDenied"), f.progress(second.Id).State)
	assert.Equal(t, []string{uploadFile}, sink.failedFiles())

	t.Run("the arrival of the upload completes a station that does not report it", func(t *testing.T) {
		f.progressEvents()
		f.tracker.OnStationUpload(ctx, first.Id, uploadFile)
		assert.Equal(t, &commands.Progress{State: "Uploaded", FileId: uploadFile, Protocol: "https", Source: "upload"}, f.progress(first.Id))
		f.assertOneProgressEvent(first)

		f.tracker.OnLogStatus(ctx, testStation, "Uploaded", ptr(7))
		f.assertNoProgressEvent()
	})

	t.Run("the arrival of an upload is for an upload command only", func(t *testing.T) {
		reset := f.answered("Reset", `{"type":"Soft"}`, `{"status":"Accepted"}`)
		f.progressEvents()
		f.tracker.OnStationUpload(ctx, reset.Id, uploadFile)
		f.tracker.OnStationUpload(ctx, "0193b2c4-0000-7000-8000-00000000dead", uploadFile)
		assert.Nil(t, f.progress(reset.Id))
		f.assertNoProgressEvent()
	})
}
