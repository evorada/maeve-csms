// SPDX-License-Identifier: Apache-2.0

package server_test

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	explog "golang.org/x/exp/slog"
	"k8s.io/utils/clock"
	stdlog "log/slog"

	"github.com/thoughtworks/maeve-csms/manager/commands"
	"github.com/thoughtworks/maeve-csms/manager/events"
	"github.com/thoughtworks/maeve-csms/manager/files"
	"github.com/thoughtworks/maeve-csms/manager/handlers"
	"github.com/thoughtworks/maeve-csms/manager/handlers/ocpp16"
	"github.com/thoughtworks/maeve-csms/manager/schemas"
	"github.com/thoughtworks/maeve-csms/manager/server"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/tenancy"
	"github.com/thoughtworks/maeve-csms/manager/transport"
)

// stationCalls records what the manager sends to the charge stations.
type stationCalls struct {
	mu   sync.Mutex
	msgs []*transport.Message
}

func (s *stationCalls) Emit(_ context.Context, _ transport.OcppVersion, _ string, msg *transport.Message) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.msgs = append(s.msgs, msg)
	return nil
}

func (s *stationCalls) calls() []*transport.Message {
	s.mu.Lock()
	defer s.mu.Unlock()
	var calls []*transport.Message
	for _, msg := range s.msgs {
		if msg.MessageType == transport.MessageTypeCall {
			calls = append(calls, msg)
		}
	}
	return calls
}

// stationLink is the connection of the charge station: connected unless it is set off.
type stationLink struct{ down atomic.Bool }

func (l *stationLink) IsConnected(context.Context, string) (bool, error) { return !l.down.Load(), nil }

// captureBothLogs sends the logs of both slog packages that the manager uses to one
// buffer until the test ends.
func captureBothLogs(t *testing.T) *lockedBuffer {
	t.Helper()
	logged := &lockedBuffer{}
	previousExp, previousStd := explog.Default(), stdlog.Default()
	explog.SetDefault(explog.New(explog.NewJSONHandler(logged, nil)))
	stdlog.SetDefault(stdlog.New(stdlog.NewJSONHandler(logged, nil)))
	t.Cleanup(func() {
		explog.SetDefault(previousExp)
		stdlog.SetDefault(previousStd)
	})
	return logged
}

// managedTransfers is the manager with the file store for the commands of the charge
// station of C1, wired as the config wires it, on a store in memory.
type managedTransfers struct {
	*fileEndpoints
	api        http.Handler
	router     transport.MessageHandler
	calls      *stationCalls
	link       *stationLink
	dispatcher *commands.Dispatcher
	token      string
}

func newManagedTransfers(t *testing.T) *managedTransfers {
	t.Helper()
	ctx := context.Background()
	e := newFileEndpoints(t)
	require.NoError(t, e.engine.SetChargeStationAuth(ctx, stationOfC1, &store.ChargeStationAuth{SecurityProfile: store.TLSWithBasicAuth, OrgId: orgC1}))
	require.NoError(t, e.engine.SetChargeStationRuntimeDetails(ctx, stationOfC1, &store.ChargeStationRuntimeDetails{OcppVersion: "1.6"}))
	provider, err := files.NewProvider(e.files)
	require.NoError(t, err)
	hooks := &files.CommandHooks{Files: provider}
	resolver := &tenancy.Resolver{Mode: tenancy.ModeMulti, Tenants: e.engine, Stations: e.engine, DefaultOrgId: store.LegacyOrgId}
	domainEvents := eventsOf(e.engine, resolver)
	calls, link := &stationCalls{}, &stationLink{}
	config := commands.Config{ResponseTimeout: 30 * time.Second, SweepInterval: 5 * time.Second, DefaultTTL: time.Hour,
		MaxTTL: 168 * time.Hour, Retention: 90 * 24 * time.Hour}
	tracker := &commands.Tracker{Store: e.engine, Tx: e.engine, Events: domainEvents, Clock: clock.RealClock{}, Config: config, Files: hooks}
	dispatcher := &commands.Dispatcher{
		Store: e.engine, Tx: e.engine, Events: domainEvents,
		Senders:      map[transport.OcppVersion]handlers.RawCallMaker{transport.OcppVersion16: ocpp16.NewCallMaker(calls)},
		Connectivity: link, SchemaFS: schemas.OcppSchemas, Clock: clock.RealClock{}, Config: config,
		AfterResult: []commands.ResultHook{tracker},
		Resolvers:   []commands.PayloadResolver{hooks},
	}
	service := &commands.Service{Store: e.engine, Tx: e.engine, Events: domainEvents, RuntimeDetails: e.engine,
		Dispatcher: dispatcher, SchemaFS: schemas.OcppSchemas, Clock: clock.RealClock{}, Config: config,
		Preprocessors: []commands.Preprocessor{hooks}}
	e.files.Uploads = tracker
	platform, verifier := newPlatformVerifier(t)
	return &managedTransfers{
		fileEndpoints: e,
		api: server.NewApiHandler(server.ApiDeps{Engine: e.engine, Verifier: verifier, Scoper: scoperOf(resolver),
			Events: domainEvents, Commands: service, Files: provider}),
		router: ocpp16.NewRouter(calls, clock.RealClock{}, e.engine, events.NopEmitter{}, resolver,
			nil, nil, nil, nil, time.Minute, schemas.OcppSchemas, dispatcher, tracker, nil, nil, nil, nil, nil, nil, nil),
		calls: calls, link: link, dispatcher: dispatcher,
		token: tokenOf(platform, orgC1, tenancy.AllPermissions...),
	}
}

// queuedCommand is the answer of the API to a command that it queued.
type queuedCommand struct {
	Id       string `json:"id"`
	Status   string `json:"status"`
	Progress struct {
		State    string `json:"state"`
		FileId   string `json:"fileId"`
		Protocol string `json:"protocol"`
	} `json:"progress"`
}

// enqueue asks the API for a command to the charge station of C1.
func (m *managedTransfers) enqueue(t *testing.T, path, body string) queuedCommand {
	t.Helper()
	rr := request(m.api, http.MethodPost, "/api/v0/cs/"+stationOfC1+path, m.token, body)
	require.Equal(t, http.StatusAccepted, rr.Code, rr.Body.String())
	var queued queuedCommand
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &queued))
	return queued
}

// A charge station of C1 that is asked through the API for its diagnostics uploads them
// over HTTPS into the file store: the command carries the file, the station gets a URL
// made when the command is sent, its status notifications and the arrival of the upload
// become the progress of the command, and the URL is kept nowhere.
func TestAChargeStationUploadsItsDiagnosticsIntoTheFileStoreOverHTTPS(t *testing.T) {
	ctx := context.Background()
	logged := captureBothLogs(t)
	m := newManagedTransfers(t)
	e, calls, router := m.fileEndpoints, m.calls, m.router
	// a suspended tenant keeps its charge stations working
	_, err := e.engine.SetTenantStatus(ctx, orgC1, store.TenantStatusSuspended)
	require.NoError(t, err)
	notify := func(action, payload string) {
		router.Handle(ctx, stationOfC1, &transport.Message{MessageType: transport.MessageTypeCall, Action: action,
			MessageId: action + "-" + payload, RequestPayload: json.RawMessage(payload)})
	}

	queued := m.enqueue(t, "/diagnostics", `{}`)
	assert.Equal(t, "queued", queued.Progress.State)
	assert.Equal(t, "https", queued.Progress.Protocol)
	fileId := queued.Progress.FileId
	require.NotEmpty(t, fileId)
	assert.Equal(t, store.FileStatusPending, e.status(t, fileId))

	sent := calls.calls()
	require.Len(t, sent, 1, "the command is sent at once")
	var payload struct {
		Location string `json:"location"`
	}
	require.NoError(t, json.Unmarshal(sent[0].RequestPayload, &payload))
	uploadPath := pathOf(t, payload.Location)
	require.True(t, strings.HasPrefix(uploadPath, "/u/"), uploadPath)
	token := strings.TrimPrefix(uploadPath, "/u/")

	router.Handle(ctx, stationOfC1, &transport.Message{MessageType: transport.MessageTypeCallResult, Action: "GetDiagnostics",
		MessageId: queued.Id, RequestPayload: sent[0].RequestPayload, ResponsePayload: json.RawMessage(`{"fileName":"diag.tar.gz"}`)})
	notify("DiagnosticsStatusNotification", `{"status":"Uploading"}`)
	progressOf := func() commands.Progress {
		cmd, err := e.engine.GetCommand(ctx, queued.Id)
		require.NoError(t, err)
		assert.Equal(t, store.CommandStatusAccepted, cmd.Status)
		var progress commands.Progress
		require.NoError(t, json.Unmarshal(cmd.Progress, &progress))
		return progress
	}
	assert.Equal(t, commands.Progress{State: "Uploading", FileId: fileId, Protocol: "https"}, progressOf())

	rr := e.send(http.MethodPut, uploadPath, "the diagnostics", nil)
	require.Equal(t, http.StatusCreated, rr.Code, rr.Body.String())
	assert.Equal(t, store.FileStatusAvailable, e.status(t, fileId))
	assert.Equal(t, commands.Progress{State: "Uploaded", FileId: fileId, Protocol: "https", Source: "upload"}, progressOf(),
		"the arrival of the upload completes the progress")
	notify("DiagnosticsStatusNotification", `{"status":"Uploaded"}`)
	assert.Equal(t, "upload", progressOf().Source, "the report of the station changes nothing more")
	rr = e.send(http.MethodPut, uploadPath, "again", nil)
	assert.Equal(t, http.StatusConflict, rr.Code, "the URL takes one upload")

	// the URL is kept nowhere: not in the command, the status store, the events or the log
	cmd, err := e.engine.GetCommand(ctx, queued.Id)
	require.NoError(t, err)
	stored, err := json.Marshal(cmd)
	require.NoError(t, err)
	assert.Contains(t, string(cmd.Payload), files.UploadScheme+"://"+fileId)
	assert.NotContains(t, string(stored), token)
	diagnostics, err := e.engine.GetDiagnosticsStatus(ctx, stationOfC1)
	require.NoError(t, err)
	require.NotNil(t, diagnostics)
	assert.Equal(t, files.UploadScheme+"://"+fileId, diagnostics.Location)
	var progressEvents int
	_, err = e.engine.RelayOutboxEvents(ctx, store.MaxOutboxEventListLimit, func(_ context.Context, evs []*store.OutboxEvent) (int, error) {
		for _, ev := range evs {
			raw, err := json.Marshal(ev)
			require.NoError(t, err)
			assert.NotContains(t, string(raw), token, ev.Type)
			if ev.Type == events.TypeCommandProgress {
				progressEvents++
			}
		}
		return len(evs), nil
	})
	require.NoError(t, err)
	assert.Equal(t, 2, progressEvents, "Uploading and Uploaded")
	assert.Contains(t, logged.String(), "command sent", "the log is captured")
	assert.NotContains(t, logged.String(), token)
}

// A firmware file that is deleted while its command waits in the queue fails the command
// when it would be sent: nothing is sent.
func TestAFirmwareFileDeletedBeforeTheSendFailsItsCommand(t *testing.T) {
	ctx := context.Background()
	m := newManagedTransfers(t)
	image, target, err := m.files.CreateFirmwareUpload(ctx, files.NewFile{OrgId: orgC1, FileName: "fw.bin"})
	require.NoError(t, err)
	rr := m.send(target.Method, pathOf(t, target.URL), "the image", target.Headers)
	require.Equal(t, http.StatusCreated, rr.Code, rr.Body.String())

	m.link.down.Store(true)
	queued := m.enqueue(t, "/firmware/update", `{"fileId":"`+image.Id+`","retrieveDate":"2026-12-01T00:00:00Z"}`)
	assert.Equal(t, image.Id, queued.Progress.FileId)
	assert.Equal(t, "queued", queued.Status)
	require.NoError(t, m.files.Delete(ctx, image.Id))

	m.link.down.Store(false)
	require.NoError(t, m.dispatcher.Kick(ctx, stationOfC1))

	cmd, err := m.engine.GetCommand(ctx, queued.Id)
	require.NoError(t, err)
	assert.Equal(t, store.CommandStatusFailed, cmd.Status)
	assert.Equal(t, commands.ErrorCodePayloadResolution, *cmd.ErrorCode)
	assert.Empty(t, m.calls.calls(), "nothing is sent")
}
