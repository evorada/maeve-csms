// SPDX-License-Identifier: Apache-2.0

package api_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/thoughtworks/maeve-csms/manager/api"
	"github.com/thoughtworks/maeve-csms/manager/commands"
	"github.com/thoughtworks/maeve-csms/manager/events"
	"github.com/thoughtworks/maeve-csms/manager/files"
	"github.com/thoughtworks/maeve-csms/manager/ocpi"
	"github.com/thoughtworks/maeve-csms/manager/schemas"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/tenancy"
)

const (
	// stationOfC2 is an OCPP 1.6 charge station of C2, a sibling of C1.
	stationOfC2 = "cc02.CP001"
	// station201OfC1 is an OCPP 2.0.1 charge station of C1.
	station201OfC1 = "cc01.CP201"
	// stationWithoutBootOfC1 is a charge station of C1 that never booted.
	stationWithoutBootOfC1 = "cc01.CP999"
)

// transferTenants is the manager of the file tests whose commands take the files of the
// file store, with the FTP ingress on. It sends no command: they stay queued.
type transferTenants struct {
	*fileTenants
	queue *commands.Service
}

func newTransferTenants(t *testing.T) *transferTenants {
	t.Helper()
	f := newFileTenants(t)
	svc, err := files.NewService(f.engine, files.NewMemoryObjectStore(), f.engine, f.clock, files.Config{
		PublicBaseURL:         filesBaseURL,
		SigningKey:            files.Secret(strings.Repeat("k", files.MinSigningKeyLength)),
		MaxFirmwareBytes:      64,
		MaxStationUploadBytes: 32,
		DownloadMode:          files.URLModePresigned,
		OperatorUploadMode:    files.URLModePresigned,
		OperatorURLTTL:        15 * time.Minute,
		Retention:             files.Retention{Diagnostics: 720 * time.Hour, Log: 720 * time.Hour, Export: 720 * time.Hour, Pending: 48 * time.Hour},
		FTPPublicHostName:     "ftp.example.com",
	})
	require.NoError(t, err)
	f.files = svc
	provider, err := files.NewProvider(svc)
	require.NoError(t, err)
	tt := &transferTenants{fileTenants: f}
	tt.useFiles(t, provider)
	ctx := context.Background()
	require.NoError(t, f.engine.SetChargeStationAuth(ctx, stationOfC2, &store.ChargeStationAuth{SecurityProfile: store.TLSWithBasicAuth, OrgId: orgC2}))
	require.NoError(t, f.engine.SetChargeStationAuth(ctx, station201OfC1, &store.ChargeStationAuth{SecurityProfile: store.TLSWithBasicAuth, OrgId: orgC1}))
	require.NoError(t, f.engine.SetChargeStationAuth(ctx, stationWithoutBootOfC1, &store.ChargeStationAuth{SecurityProfile: store.TLSWithBasicAuth, OrgId: orgC1}))
	for station, version := range map[string]string{stationOfC1: "1.6", stationOfC2: "1.6", station201OfC1: "2.0.1"} {
		require.NoError(t, f.engine.SetChargeStationRuntimeDetails(ctx, station, &store.ChargeStationRuntimeDetails{OcppVersion: version}))
	}
	return tt
}

// useFiles makes the API and the command queue take the files of the provider.
func (f *transferTenants) useFiles(t *testing.T, provider *files.Provider) {
	t.Helper()
	domainEvents := &events.OutboxEmitter{Store: f.engine, Orgs: f.scoper.Resolver, Clock: f.clock, Product: events.Product}
	hooks := &files.CommandHooks{Files: provider}
	f.queue = &commands.Service{Store: f.engine, Tx: f.engine, Events: domainEvents, RuntimeDetails: f.engine,
		SchemaFS: schemas.OcppSchemas, Clock: f.clock, Preprocessors: []commands.Preprocessor{hooks},
		Config: commands.Config{DefaultTTL: time.Hour, MaxTTL: 168 * time.Hour, Retention: 24 * time.Hour}}
	srv, err := api.NewServer(f.engine, f.clock, ocpi.NewOCPI(f.engine, nil, "GB", "TWK", testOrgId), domainEvents,
		api.WithScoper(f.scoper), api.WithFiles(provider), api.WithCommands(f.queue))
	require.NoError(t, err)
	f.router = routerOf(t, srv, f.scoper, func(r *http.Request) *tenancy.Principal {
		p, _ := tenancy.FromContext(r.Context())
		return p
	})
}

// queued reads the command of a 202 answer.
func queued(t *testing.T, rr *fileAnswer) api.Command {
	t.Helper()
	require.Equal(t, http.StatusAccepted, rr.Code, rr.Body)
	var cmd api.Command
	require.NoError(t, json.Unmarshal([]byte(rr.Body), &cmd), rr.Body)
	return cmd
}

// progressOf reads the progress of a queued command.
func progressOf(t *testing.T, cmd api.Command) commands.Progress {
	t.Helper()
	require.NotNil(t, cmd.Progress)
	var progress commands.Progress
	require.NoError(t, json.Unmarshal(*cmd.Progress, &progress))
	return progress
}

// refusedWith checks that an answer is a refusal with the status and the error code.
func refusedWith(t *testing.T, rr interface {
	Result() *http.Response
}, code int, errorCode string) {
	t.Helper()
	res := rr.Result()
	var body struct {
		Error string `json:"error"`
	}
	require.NoError(t, json.NewDecoder(res.Body).Decode(&body))
	assert.Equal(t, code, res.StatusCode, body.Error)
	assert.True(t, strings.HasPrefix(body.Error, errorCode), body.Error)
}

func refused(t *testing.T, rr *fileAnswer, code int, errorCode string) {
	t.Helper()
	recorder := httptest.NewRecorder()
	recorder.Code = rr.Code
	recorder.Body.WriteString(rr.Body)
	refusedWith(t, recorder, code, errorCode)
}

func (f *transferTenants) commandCount(t *testing.T) int {
	t.Helper()
	found, _, err := f.engine.ListCommands(context.Background(), store.CommandFilter{Limit: store.MaxCommandListLimit})
	require.NoError(t, err)
	return len(found)
}

func TestFirmwareUpdateWithAFileOfTheStore(t *testing.T) {
	f := newTransferTenants(t)
	callerOfP := callerOf(orgP, tenancy.OrgScopeSubtree)
	callerOfC1 := callerOf(orgC1, tenancy.OrgScopeSelf)
	firmwareOfP := f.availableFirmware(t, callerOfP, "firmware of P")
	firmwareOfC2 := f.availableFirmware(t, callerOf(orgC2, tenancy.OrgScopeSelf), "firmware of C2")
	update := "/cs/" + stationOfC1 + "/firmware/update"

	t.Run("the firmware of an org above, by the default protocol", func(t *testing.T) {
		cmd := queued(t, f.serve(callerOfC1, http.MethodPost, update, `{"fileId":"`+firmwareOfP.Id+`","retrieveDate":"2026-01-03T00:00:00Z"}`))
		assert.Equal(t, "UpdateFirmware", cmd.Action)
		assert.JSONEq(t, `{"location":"cpms-file://`+firmwareOfP.Id+`?protocol=https","retrieveDate":"2026-01-03T00:00:00Z"}`, string(cmd.Payload))
		assert.Equal(t, commands.Progress{State: "queued", FileId: firmwareOfP.Id, Protocol: "https"}, progressOf(t, cmd))
	})

	t.Run("over FTP", func(t *testing.T) {
		cmd := queued(t, f.serve(callerOfC1, http.MethodPost, update, `{"fileId":"`+firmwareOfP.Id+`","downloadProtocol":"ftp"}`))
		var payload struct {
			Location string `json:"location"`
		}
		require.NoError(t, json.Unmarshal(cmd.Payload, &payload))
		assert.Equal(t, "cpms-file://"+firmwareOfP.Id+"?protocol=ftp", payload.Location)
	})

	t.Run("signed with the signature of the metadata of the image", func(t *testing.T) {
		upload := f.createFirmware(t, callerOfP, `{"kind":"firmware","fileName":"signed.bin","metadata":{"signature":"c2lnbmF0dXJl","signingCertificate":"-----BEGIN CERTIFICATE-----"}}`)
		_, err := f.files.ReceiveUpload(context.Background(), upload.File.Id, strings.NewReader("signed image"), "", "")
		require.NoError(t, err)

		cmd := queued(t, f.serve(callerOfC1, http.MethodPost, update, `{"fileId":"`+upload.File.Id+`","requestId":7}`))
		assert.Equal(t, "SignedUpdateFirmware", cmd.Action)
		var payload struct {
			RequestId int `json:"requestId"`
			Firmware  struct {
				Location           string `json:"location"`
				Signature          string `json:"signature"`
				SigningCertificate string `json:"signingCertificate"`
			} `json:"firmware"`
		}
		require.NoError(t, json.Unmarshal(cmd.Payload, &payload))
		assert.Equal(t, 7, payload.RequestId)
		assert.Equal(t, "cpms-file://"+upload.File.Id+"?protocol=https", payload.Firmware.Location)
		assert.Equal(t, "c2lnbmF0dXJl", payload.Firmware.Signature)
		assert.Equal(t, "-----BEGIN CERTIFICATE-----", payload.Firmware.SigningCertificate)
	})

	t.Run("an OCPP 2.0.1 charge station, with the signature of the metadata of the image", func(t *testing.T) {
		upload := f.createFirmware(t, callerOfP, `{"kind":"firmware","fileName":"signed-201.bin","metadata":{"signature":"c2lnbmF0dXJl","signingCertificate":"-----BEGIN CERTIFICATE-----"}}`)
		_, err := f.files.ReceiveUpload(context.Background(), upload.File.Id, strings.NewReader("signed image"), "", "")
		require.NoError(t, err)

		cmd := queued(t, f.serve(callerOfC1, http.MethodPost, "/cs/"+station201OfC1+"/firmware/update",
			`{"fileId":"`+upload.File.Id+`","retrieveDate":"2026-01-03T00:00:00Z","requestId":8}`))
		assert.Equal(t, "UpdateFirmware", cmd.Action)
		assert.JSONEq(t, `{"requestId":8,"firmware":{"location":"cpms-file://`+upload.File.Id+`?protocol=https",`+
			`"retrieveDateTime":"2026-01-03T00:00:00Z","signingCertificate":"-----BEGIN CERTIFICATE-----","signature":"c2lnbmF0dXJl"}}`,
			string(cmd.Payload))
		assert.Equal(t, commands.Progress{State: "queued", FileId: upload.File.Id, Protocol: "https"}, progressOf(t, cmd))
	})

	t.Run("refused", func(t *testing.T) {
		before := f.commandCount(t)
		export := f.export(t)
		diagnostics := f.stationUpload(t, store.FileKindDiagnostics)
		for name, tc := range map[string]struct {
			path, body string
			code       int
			errorCode  string
		}{
			"both location and fileId":           {update, `{"location":"https://fw.example.com/fw.bin","fileId":"` + firmwareOfP.Id + `"}`, http.StatusBadRequest, ""},
			"neither location nor fileId":        {update, `{"retrieveDate":"2026-01-03T00:00:00Z"}`, http.StatusBadRequest, ""},
			"downloadProtocol with location":     {update, `{"location":"https://fw.example.com/fw.bin","downloadProtocol":"ftp"}`, http.StatusBadRequest, ""},
			"the firmware of a sibling":          {update, `{"fileId":"` + firmwareOfC2.Id + `"}`, http.StatusBadRequest, "file_not_usable"},
			"an export":                          {update, `{"fileId":"` + export.Id + `"}`, http.StatusBadRequest, "file_not_usable"},
			"diagnostics":                        {update, `{"fileId":"` + diagnostics.Id + `"}`, http.StatusBadRequest, "file_not_usable"},
			"an unknown file":                    {update, `{"fileId":"0193b2c4-0000-7000-8000-0000000000ff"}`, http.StatusBadRequest, "file_not_usable"},
			"a charge station that never booted": {"/cs/" + stationWithoutBootOfC1 + "/firmware/update", `{"fileId":"` + firmwareOfP.Id + `"}`, http.StatusConflict, "station_version_unsupported"},
		} {
			t.Run(name, func(t *testing.T) {
				refused(t, f.serve(callerOfC1, http.MethodPost, tc.path, tc.body), tc.code, tc.errorCode)
			})
		}
		assert.Equal(t, before, f.commandCount(t), "nothing is queued")
	})
}

func TestDiagnosticsAndLogsIntoTheFileStore(t *testing.T) {
	f := newTransferTenants(t)
	callerOfC1 := callerOf(orgC1, tenancy.OrgScopeSelf)

	t.Run("diagnostics", func(t *testing.T) {
		cmd := queued(t, f.serve(callerOfC1, http.MethodPost, "/cs/"+stationOfC1+"/diagnostics", `{"uploadProtocol":"ftps"}`))
		progress := progressOf(t, cmd)
		assert.Equal(t, commands.Progress{State: "queued", FileId: progress.FileId, Protocol: "ftps"}, progress)
		assert.JSONEq(t, `{"location":"cpms-upload://`+progress.FileId+`"}`, string(cmd.Payload))

		file, err := f.engine.GetFile(context.Background(), progress.FileId)
		require.NoError(t, err)
		assert.Equal(t, store.FileStatusPending, file.Status)
		assert.Equal(t, store.FileKindDiagnostics, file.Kind)
		assert.Equal(t, orgC1, file.OrgId)
		assert.Equal(t, cmd.Id.String(), *file.CommandId)
		assert.Equal(t, stationOfC1, *file.StationKey)
	})

	t.Run("a log, with a random request id", func(t *testing.T) {
		cmd := queued(t, f.serve(callerOfC1, http.MethodPost, "/cs/"+stationOfC1+"/logs", `{"logType":"SecurityLog","log":{}}`))
		progress := progressOf(t, cmd)
		assert.Equal(t, "https", progress.Protocol, "the default of GetLog")
		var payload struct {
			RequestId *int `json:"requestId"`
			Log       struct {
				RemoteLocation string `json:"remoteLocation"`
			} `json:"log"`
		}
		require.NoError(t, json.Unmarshal(cmd.Payload, &payload))
		require.NotNil(t, payload.RequestId)
		assert.Equal(t, "cpms-upload://"+progress.FileId, payload.Log.RemoteLocation)

		file, err := f.engine.GetFile(context.Background(), progress.FileId)
		require.NoError(t, err)
		assert.Equal(t, store.FileKindLog, file.Kind)
	})

	t.Run("an OCPP 2.0.1 charge station uploads its diagnostics as a log", func(t *testing.T) {
		cmd := queued(t, f.serve(callerOfC1, http.MethodPost, "/cs/"+station201OfC1+"/diagnostics",
			`{"uploadProtocol":"ftps","startTime":"2026-01-01T00:00:00Z"}`))
		assert.Equal(t, "GetLog", cmd.Action)
		progress := progressOf(t, cmd)
		assert.Equal(t, commands.Progress{State: "queued", FileId: progress.FileId, Protocol: "ftps"}, progress)
		var payload struct {
			RequestId int    `json:"requestId"`
			LogType   string `json:"logType"`
			Log       struct {
				RemoteLocation  string `json:"remoteLocation"`
				OldestTimestamp string `json:"oldestTimestamp"`
			} `json:"log"`
		}
		require.NoError(t, json.Unmarshal(cmd.Payload, &payload))
		assert.Equal(t, "DiagnosticsLog", payload.LogType)
		assert.Equal(t, "cpms-upload://"+progress.FileId, payload.Log.RemoteLocation)
		assert.Equal(t, "2026-01-01T00:00:00Z", payload.Log.OldestTimestamp)

		file, err := f.engine.GetFile(context.Background(), progress.FileId)
		require.NoError(t, err)
		assert.Equal(t, store.FileKindLog, file.Kind)
		assert.Equal(t, cmd.Id.String(), *file.CommandId)
		assert.Equal(t, station201OfC1, *file.StationKey)

		cmd = queued(t, f.serve(callerOfC1, http.MethodPost, "/cs/"+station201OfC1+"/logs", `{"logType":"SecurityLog","requestId":11,"log":{}}`))
		assert.Equal(t, "GetLog", cmd.Action)
		assert.Equal(t, "https", progressOf(t, cmd).Protocol, "the default of GetLog")
		assert.Contains(t, string(cmd.Payload), `"requestId":11`)
	})

	t.Run("refused", func(t *testing.T) {
		before := f.commandCount(t)
		for name, tc := range map[string]struct {
			path, body string
			code       int
			errorCode  string
		}{
			"uploadProtocol with a location":     {"/cs/" + stationOfC1 + "/diagnostics", `{"location":"ftp://diag.example.com/","uploadProtocol":"ftp"}`, http.StatusBadRequest, ""},
			"a charge station that never booted": {"/cs/" + stationWithoutBootOfC1 + "/diagnostics", `{}`, http.StatusConflict, "station_version_unsupported"},
			"a reference in another field":       {"/cs/" + stationOfC1 + "/commands", `{"action":"DataTransfer","payload":{"vendorId":"v","data":"cpms-upload://new"}}`, http.StatusBadRequest, "invalid_file_reference"},
		} {
			t.Run(name, func(t *testing.T) {
				refused(t, f.serve(callerOfC1, http.MethodPost, tc.path, tc.body), tc.code, tc.errorCode)
			})
		}
		assert.Equal(t, before, f.commandCount(t), "nothing is queued")
	})

	t.Run("through the command API", func(t *testing.T) {
		cmd := queued(t, f.serve(callerOfC1, http.MethodPost, "/cs/"+stationOfC1+"/commands",
			`{"action":"GetDiagnostics","payload":{"location":"cpms-upload://new?protocol=ftp"}}`))
		progress := progressOf(t, cmd)
		assert.Equal(t, "ftp", progress.Protocol)
		assert.JSONEq(t, `{"location":"cpms-upload://`+progress.FileId+`"}`, string(cmd.Payload))
	})
}

func TestManagedTransfersAndTheStatusOfTheTenant(t *testing.T) {
	f := newTransferTenants(t)
	firmwareOfP := f.availableFirmware(t, callerOf(orgP, tenancy.OrgScopeSubtree), "firmware of P")

	t.Run("a suspended or cancelled tenant gets its commands as any other", func(t *testing.T) {
		for _, status := range []store.TenantStatus{store.TenantStatusSuspended, store.TenantStatusCancelled} {
			setStatus(t, f.engine, f.scoper, orgC1, status)
			callerOfC1 := callerOf(orgC1, tenancy.OrgScopeSelf)
			for _, station := range []string{stationOfC1, station201OfC1} {
				queued(t, f.serve(callerOfC1, http.MethodPost, "/cs/"+station+"/firmware/update", `{"fileId":"`+firmwareOfP.Id+`"}`))
				queued(t, f.serve(callerOfC1, http.MethodPost, "/cs/"+station+"/diagnostics", `{}`))
				queued(t, f.serve(callerOfC1, http.MethodPost, "/cs/"+station+"/logs", `{"logType":"SecurityLog","log":{}}`))
			}
		}
	})

	t.Run("the firmware of an org that is being purged is refused", func(t *testing.T) {
		before := f.commandCount(t)
		setStatus(t, f.engine, f.scoper, orgP, store.TenantStatusPurging)
		callerOfC1 := callerOf(orgC1, tenancy.OrgScopeSelf)
		refused(t, f.serve(callerOfC1, http.MethodPost, "/cs/"+stationOfC1+"/firmware/update", `{"fileId":"`+firmwareOfP.Id+`"}`),
			http.StatusBadRequest, "file_not_usable")
		refused(t, f.serve(callerOfC1, http.MethodPost, "/cs/"+stationOfC1+"/commands",
			`{"action":"UpdateFirmware","payload":{"location":"cpms-file://`+firmwareOfP.Id+`","retrieveDate":"2026-01-03T00:00:00Z"}}`),
			http.StatusBadRequest, "file_not_usable")
		assert.Equal(t, before, f.commandCount(t), "nothing is queued")
	})
}

func TestManagedTransfersWithoutFTP(t *testing.T) {
	f := newTransferTenants(t)
	firmwareOfP := f.availableFirmware(t, callerOf(orgP, tenancy.OrgScopeSubtree), "firmware of P")
	svc, err := files.NewService(f.engine, files.NewMemoryObjectStore(), f.engine, f.clock, files.Config{
		PublicBaseURL:         filesBaseURL,
		SigningKey:            files.Secret(strings.Repeat("k", files.MinSigningKeyLength)),
		MaxFirmwareBytes:      64,
		MaxStationUploadBytes: 32,
		DownloadMode:          files.URLModePresigned,
		OperatorUploadMode:    files.URLModePresigned,
		OperatorURLTTL:        15 * time.Minute,
		Retention:             files.Retention{Diagnostics: 720 * time.Hour, Log: 720 * time.Hour, Export: 720 * time.Hour, Pending: 48 * time.Hour},
	})
	require.NoError(t, err)
	provider, err := files.NewProvider(svc)
	require.NoError(t, err)
	f.useFiles(t, provider)
	callerOfC1 := callerOf(orgC1, tenancy.OrgScopeSelf)
	before := f.commandCount(t)

	for name, tc := range map[string]struct{ path, body string }{
		"firmware":    {"/firmware/update", `{"fileId":"` + firmwareOfP.Id + `","downloadProtocol":"ftp"}`},
		"diagnostics": {"/diagnostics", `{"uploadProtocol":"ftps"}`},
		"a log":       {"/logs", `{"logType":"DiagnosticsLog","log":{},"uploadProtocol":"ftp"}`},
		"commands":    {"/commands", `{"action":"GetDiagnostics","payload":{"location":"cpms-upload://new?protocol=ftp"}}`},
	} {
		t.Run(name, func(t *testing.T) {
			refused(t, f.serve(callerOfC1, http.MethodPost, "/cs/"+stationOfC1+tc.path, tc.body), http.StatusBadRequest, "protocol_unavailable")
		})
	}
	assert.Equal(t, before, f.commandCount(t), "nothing is queued")
	kind := store.FileKindDiagnostics
	made, _, err := f.engine.ListFiles(context.Background(), store.FileFilter{OrgIds: []string{orgC1}, Kind: &kind})
	require.NoError(t, err)
	assert.Empty(t, made, "no upload is made")
}

func TestManagedTransfersWhileTheFileServiceIsNotReady(t *testing.T) {
	f := newTransferTenants(t)
	provider, err := files.NewDeferredProvider(func(context.Context) (*files.Service, error) {
		return nil, errors.New("vault has no secret signing-key")
	}, errors.New("vault has no secret signing-key"))
	require.NoError(t, err)
	f.useFiles(t, provider)
	callerOfC1 := callerOf(orgC1, tenancy.OrgScopeSelf)

	for name, tc := range map[string]struct{ path, body string }{
		"firmware":    {"/firmware/update", `{"fileId":"0193b2c4-0000-7000-8000-0000000000ff"}`},
		"diagnostics": {"/diagnostics", `{}`},
		"commands":    {"/commands", `{"action":"GetLog","payload":{"logType":"DiagnosticsLog","requestId":1,"log":{"remoteLocation":"cpms-upload://new"}}}`},
	} {
		t.Run(name, func(t *testing.T) {
			rr := f.serve(callerOfC1, http.MethodPost, "/cs/"+stationOfC1+tc.path, tc.body)
			assert.Equal(t, http.StatusServiceUnavailable, rr.Code, rr.Body)
			assert.Equal(t, api.FileServiceRetryAfter, rr.Header.Get("Retry-After"))
		})
	}
	assert.Zero(t, f.commandCount(t), "nothing is queued")

	t.Run("a command with the URL of the caller does not need it", func(t *testing.T) {
		queued(t, f.serve(callerOfC1, http.MethodPost, "/cs/"+stationOfC1+"/diagnostics", `{"location":"ftp://diag.example.com/"}`))
	})
}

func TestManagedTransfersWithoutFiles(t *testing.T) {
	f := newCommandsFixture(t)
	caller := commandCaller()
	for name, tc := range map[string]struct{ path, body string }{
		"firmware":            {"/firmware/update", `{"fileId":"0193b2c4-0000-7000-8000-0000000000ff"}`},
		"diagnostics":         {"/diagnostics", `{}`},
		"a log":               {"/logs", `{"logType":"DiagnosticsLog","log":{}}`},
		"an upload command":   {"/commands", `{"action":"GetDiagnostics","payload":{"location":"cpms-upload://new"}}`},
		"a firmware command":  {"/commands", `{"action":"UpdateFirmware","payload":{"location":"CPMS-FILE://0193b2c4-0000-7000-8000-0000000000ff","retrieveDate":"2026-01-03T00:00:00Z"}}`},
		"a reference nowhere": {"/commands", `{"action":"DataTransfer","payload":{"vendorId":"v","data":"cpms-file://x"}}`},
	} {
		t.Run(name, func(t *testing.T) {
			refusedWith(t, f.call(caller, http.MethodPost, "/cs/"+stationOfA+tc.path, tc.body), http.StatusBadRequest, "files_disabled")
		})
	}
	found, _, err := f.engine.ListCommands(context.Background(), store.CommandFilter{OrgId: orgA})
	require.NoError(t, err)
	assert.Empty(t, found, "nothing is queued")
}
