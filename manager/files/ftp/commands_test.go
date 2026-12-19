// SPDX-License-Identifier: Apache-2.0

package ftp

import (
	"context"
	"encoding/json"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/utils/clock"

	"github.com/thoughtworks/maeve-csms/manager/commands"
	"github.com/thoughtworks/maeve-csms/manager/files"
	"github.com/thoughtworks/maeve-csms/manager/handlers"
	"github.com/thoughtworks/maeve-csms/manager/handlers/ocpp16"
	"github.com/thoughtworks/maeve-csms/manager/schemas"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/transport"
)

// sentCalls records the calls that the manager sends to the charge stations.
type sentCalls struct {
	mu   sync.Mutex
	msgs []*transport.Message
}

func (s *sentCalls) Emit(_ context.Context, _ transport.OcppVersion, _ string, msg *transport.Message) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.msgs = append(s.msgs, msg)
	return nil
}

func (s *sentCalls) last(t *testing.T) *transport.Message {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	require.NotEmpty(t, s.msgs, "a call was sent")
	return s.msgs[len(s.msgs)-1]
}

type connected struct{}

func (connected) IsConnected(context.Context, string) (bool, error) { return true, nil }

// commandsOf returns the command service of the manager with the file hooks on the file
// service of f, which sends to calls, and its tracker.
func (f *fixture) commandsOf(t *testing.T, calls *sentCalls) (*commands.Service, *commands.Tracker) {
	t.Helper()
	require.NoError(t, f.engine.SetChargeStationRuntimeDetails(context.Background(), stationOfC1, &store.ChargeStationRuntimeDetails{OcppVersion: "1.6"}))
	provider, err := files.NewProvider(f.svc)
	require.NoError(t, err)
	hooks := &files.CommandHooks{Files: provider}
	config := commands.Config{ResponseTimeout: 30 * time.Second, DefaultTTL: time.Hour, MaxTTL: 168 * time.Hour, Retention: 24 * time.Hour}
	tracker := &commands.Tracker{Store: f.engine, Tx: f.engine, Clock: clock.RealClock{}, Config: config, Files: hooks}
	dispatcher := &commands.Dispatcher{
		Store: f.engine, Tx: f.engine,
		Senders:      map[transport.OcppVersion]handlers.RawCallMaker{transport.OcppVersion16: ocpp16.NewCallMaker(calls)},
		Connectivity: connected{}, SchemaFS: schemas.OcppSchemas, Clock: clock.RealClock{}, Config: config,
		AfterResult: []commands.ResultHook{tracker},
		Resolvers:   []commands.PayloadResolver{hooks},
	}
	f.svc.Uploads = tracker
	return &commands.Service{Store: f.engine, Tx: f.engine, RuntimeDetails: f.engine, Dispatcher: dispatcher,
		SchemaFS: schemas.OcppSchemas, Clock: clock.RealClock{}, Config: config,
		Preprocessors: []commands.Preprocessor{hooks}}, tracker
}

func enqueue(t *testing.T, service *commands.Service, action, payload string) *store.Command {
	t.Helper()
	cmd, err := service.Enqueue(context.Background(), &store.Command{OrgId: orgC1, StationKey: stationOfC1, Action: action,
		Payload: json.RawMessage(payload)})
	require.NoError(t, err)
	return cmd
}

// An UpdateFirmware with the firmware of P over FTP gives the charge station of C1 an
// FTP URL with a credential that downloads the image once.
func TestAnUpdateFirmwareOverFTP(t *testing.T) {
	f := newFixture(t)
	content := randomBytes(t, 10<<10)
	image := f.firmware(t, content)
	calls := &sentCalls{}
	service, _ := f.commandsOf(t, calls)

	cmd := enqueue(t, service, "UpdateFirmware",
		`{"location":"`+files.FileReference(image.Id, store.TransferProtocolFTP)+`","retrieveDate":"2026-12-01T00:00:00Z"}`)
	assert.Equal(t, store.CommandStatusSent, cmd.Status)
	var sent struct {
		Location string `json:"location"`
	}
	require.NoError(t, json.Unmarshal(calls.last(t).RequestPayload, &sent))
	user, pass, path := f.credential(t, sent.Location)
	assert.Equal(t, "/"+firmwareName, path)

	c := f.login(t, user, pass)
	downloaded, code, msg := c.retr(path)
	require.Equal(t, 226, code, msg)
	assert.Equal(t, content, downloaded)
	assert.True(t, c.closedByServer(5*time.Second))
	f.refused(t, user, pass)

	stored, err := f.engine.GetCommand(context.Background(), cmd.Id)
	require.NoError(t, err)
	assert.NotContains(t, string(stored.Payload), pass)
	assert.Contains(t, string(stored.Payload), files.FileScheme+"://"+image.Id)
}

// A GetDiagnostics into the file store over FTP gives the charge station of C1 an FTP
// URL whose credential uploads the diagnostics once; the upload completes the command.
func TestAGetDiagnosticsOverFTP(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	calls := &sentCalls{}
	service, _ := f.commandsOf(t, calls)

	cmd := enqueue(t, service, "GetDiagnostics", `{"location":"`+files.NewUploadReference(store.TransferProtocolFTP)+`"}`)
	var progress commands.Progress
	require.NoError(t, json.Unmarshal(cmd.Progress, &progress))
	fileId := progress.FileId
	require.NotEmpty(t, fileId)
	var sent struct {
		Location string `json:"location"`
	}
	require.NoError(t, json.Unmarshal(calls.last(t).RequestPayload, &sent))
	user, pass, path := f.credential(t, sent.Location)
	assert.Equal(t, "/", path)

	c := f.login(t, user, pass)
	code, msg := c.stor("diag.zip", []byte("the diagnostics"))
	require.Equal(t, 226, code, msg)
	assert.True(t, c.closedByServer(5*time.Second))
	f.refused(t, user, pass)

	assert.Equal(t, store.FileStatusAvailable, f.file(t, fileId).Status)
	stored, err := f.engine.GetCommand(ctx, cmd.Id)
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(stored.Progress, &progress))
	assert.Equal(t, commands.Progress{State: "Uploaded", FileId: fileId, Protocol: "ftp", Source: "upload"}, progress)
	assert.NotContains(t, string(stored.Payload), pass)
	assert.JSONEq(t, `{"location":"`+files.UploadScheme+`://`+fileId+`"}`, string(stored.Payload))
}
