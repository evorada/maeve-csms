// SPDX-License-Identifier: Apache-2.0

package files_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thoughtworks/maeve-csms/manager/files"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/transport"
)

// newHooks returns the file service of newFixture and its command hooks.
func newHooks(t *testing.T, opts ...fixtureOption) (*serviceFixture, *files.CommandHooks) {
	t.Helper()
	f := newFixture(t, opts...)
	provider, err := files.NewProvider(f.Service)
	require.NoError(t, err)
	return f, &files.CommandHooks{Files: provider}
}

// command returns a command for the charge station of the org as the command service has
// it when it runs its preprocessors.
func command(orgId, action, payload string) *store.Command {
	return &store.Command{
		Id:          commandOne,
		OrgId:       orgId,
		StationKey:  stationKey,
		OcppVersion: string(transport.OcppVersion16),
		Action:      action,
		Payload:     json.RawMessage(payload),
		CreatedAt:   serviceStart,
	}
}

func updateFirmware(location string) string {
	return `{"location":"` + location + `","retrieveDate":"2026-03-01T12:00:00Z"}`
}

func signedUpdateFirmware(location string) string {
	return `{"requestId":7,"firmware":{"location":"` + location + `","retrieveDateTime":"2026-03-01T12:00:00Z","signingCertificate":"PEM","signature":"SIG"}}`
}

func getDiagnostics(location string) string {
	return `{"location":"` + location + `"}`
}

func getLog(location string) string {
	return `{"logType":"DiagnosticsLog","requestId":7,"log":{"remoteLocation":"` + location + `"}}`
}

// locationOf returns the location of the payload of a command of the action: the one of
// its firmware or of its log, or its location.
func locationOf(t *testing.T, action string, payload json.RawMessage) string {
	t.Helper()
	var body struct {
		Location string `json:"location"`
		Firmware struct {
			Location string `json:"location"`
		} `json:"firmware"`
		Log struct {
			RemoteLocation string `json:"remoteLocation"`
		} `json:"log"`
	}
	require.NoError(t, json.Unmarshal(payload, &body), action)
	switch {
	case body.Firmware.Location != "":
		return body.Firmware.Location
	case body.Log.RemoteLocation != "":
		return body.Log.RemoteLocation
	}
	return body.Location
}

// ocpp201Command returns command for a charge station of OCPP 2.0.1.
func ocpp201Command(orgId, action, payload string) *store.Command {
	cmd := command(orgId, action, payload)
	cmd.OcppVersion = string(transport.OcppVersion201)
	return cmd
}

func updateFirmware201(location, retrieve string) string {
	return `{"requestId":7,"firmware":{"location":"` + location + `","retrieveDateTime":"` + retrieve + `"}}`
}

// preprocessed runs Preprocess and expects it to work.
func preprocessed(t *testing.T, hooks *files.CommandHooks, cmd *store.Command) *store.Command {
	t.Helper()
	require.NoError(t, hooks.Preprocess(context.Background(), cmd))
	return cmd
}

// resolved runs Resolve and returns the location that the charge station gets. The
// command is not changed.
func resolved(t *testing.T, hooks *files.CommandHooks, cmd *store.Command) string {
	t.Helper()
	before := *cmd
	payload, err := hooks.Resolve(context.Background(), cmd)
	require.NoError(t, err)
	assert.Equal(t, before, *cmd, "the stored command is not changed")
	return locationOf(t, cmd.Action, payload)
}

// setTenantStatus moves a tenant to the status as the control plane does: purging after
// cancelled.
func setTenantStatus(t *testing.T, f *serviceFixture, orgId string, status store.TenantStatus) {
	t.Helper()
	ctx := context.Background()
	if status == store.TenantStatusPurging {
		setTenantStatus(t, f, orgId, store.TenantStatusCancelled)
		require.NoError(t, f.engine.BeginTenantPurge(ctx, orgId))
	} else {
		changed, err := f.engine.SetTenantStatus(ctx, orgId, status)
		require.NoError(t, err)
		require.True(t, changed)
	}
	tenant, err := f.engine.GetTenant(ctx, orgId)
	require.NoError(t, err)
	require.Equal(t, status, tenant.Status)
}

func TestCommandHooksTakeTheFirmwareOfTheOrgAndOfTheOrgsAboveIt(t *testing.T) {
	f, hooks := newHooks(t)
	ofP := f.firmware(t, orgP, "fw-p.bin", "image-p")
	ofC1 := f.firmware(t, orgC1, "fw-c1.bin", "image-c1")

	for name, tc := range map[string]struct {
		image   *store.FileRecord
		station string
	}{
		"its own":                {ofC1, orgC1},
		"of the org above it":    {ofP, orgC1},
		"of two orgs above it":   {ofP, orgG},
		"the parent its own too": {ofP, orgP},
	} {
		t.Run(name, func(t *testing.T) {
			cmd := preprocessed(t, hooks, command(tc.station, "UpdateFirmware", updateFirmware(files.FileReference(tc.image.Id, ""))))
			assert.Equal(t, "cpms-file://"+tc.image.Id+"?protocol=https", locationOf(t, cmd.Action, cmd.Payload), "the protocol is written down")
			assert.JSONEq(t, `{"state":"queued","fileId":"`+tc.image.Id+`","protocol":"https"}`, string(cmd.Progress))
			require.NotNil(t, cmd.ProgressAt)
			assert.Equal(t, serviceStart, *cmd.ProgressAt)

			location := resolved(t, hooks, cmd)
			assert.Equal(t, tc.image.Id, tokenOf(t, location, files.PurposeDownload, serviceStart))
		})
	}

	for name, tc := range map[string]struct {
		image   *store.FileRecord
		station string
	}{
		"of an org next to it":    {ofC1, orgC2},
		"of an org below it":      {ofC1, orgP},
		"of another tree":         {ofP, orgX},
		"for an org not a tenant": {ofP, orgNone},
	} {
		t.Run("not "+name, func(t *testing.T) {
			cmd := command(tc.station, "UpdateFirmware", updateFirmware(files.FileReference(tc.image.Id, "")))
			before := *cmd
			err := hooks.Preprocess(context.Background(), cmd)
			assert.ErrorIs(t, err, files.ErrFileNotUsable)
			assert.Equal(t, before, *cmd, "a refused command is not changed")

			_, err = hooks.Resolve(context.Background(), command(tc.station, "UpdateFirmware", updateFirmware(files.FileReference(tc.image.Id, "https"))))
			assert.ErrorIs(t, err, files.ErrFileNotUsable, "checked again when the command is sent")
		})
	}
}

func TestCommandHooksRefuseWhatIsNoAvailableFirmware(t *testing.T) {
	ctx := context.Background()
	f, hooks := newHooks(t)
	pending, _, err := f.CreateFirmwareUpload(ctx, files.NewFile{OrgId: orgC1, FileName: "pending.bin"})
	require.NoError(t, err)
	diagnostics := f.stationUpload(t, orgC1, store.FileKindDiagnostics, "diag")
	export, err := f.WriteManagedFile(ctx, managedExport(), writes("export"))
	require.NoError(t, err)
	deleted := f.firmware(t, orgC1, "deleted.bin", "image")
	require.NoError(t, f.Delete(ctx, deleted.Id))

	for name, id := range map[string]string{
		"a pending image": pending.Id,
		"diagnostics":     diagnostics.Id,
		"an export":       export.Id,
		"a deleted image": deleted.Id,
		"no file":         "0193b2d5-0000-7000-8000-0000000000ee",
	} {
		t.Run(name, func(t *testing.T) {
			err := hooks.Preprocess(ctx, command(orgC1, "UpdateFirmware", updateFirmware(files.FileReference(id, ""))))
			assert.ErrorIs(t, err, files.ErrFileNotUsable)
		})
	}
}

func TestCommandHooksAndTheStatusOfTheTenants(t *testing.T) {
	ctx := context.Background()

	t.Run("a suspended or cancelled tenant is served as any other", func(t *testing.T) {
		for _, status := range []store.TenantStatus{store.TenantStatusSuspended, store.TenantStatusCancelled} {
			f, hooks := newHooks(t)
			image := f.firmware(t, orgP, "fw.bin", "image")
			setTenantStatus(t, f, orgC1, status)
			setTenantStatus(t, f, orgP, status)

			cmd := preprocessed(t, hooks, command(orgC1, "UpdateFirmware", updateFirmware(files.FileReference(image.Id, ""))))
			assert.NotEmpty(t, resolved(t, hooks, cmd), status)
			upload := preprocessed(t, hooks, command(orgC1, "GetDiagnostics", getDiagnostics(files.NewUploadReference(""))))
			assert.NotEmpty(t, resolved(t, hooks, upload), status)
		}
	})

	t.Run("the files of an org that is being purged are not used", func(t *testing.T) {
		for name, purged := range map[string]string{"the org of the image": orgP, "the org of the charge station": orgC1} {
			f, hooks := newHooks(t)
			image := f.firmware(t, orgP, "fw.bin", "image")
			queued := preprocessed(t, hooks, command(orgC1, "UpdateFirmware", updateFirmware(files.FileReference(image.Id, ""))))
			setTenantStatus(t, f, purged, store.TenantStatusPurging)

			err := hooks.Preprocess(ctx, command(orgC1, "UpdateFirmware", updateFirmware(files.FileReference(image.Id, ""))))
			assert.ErrorIs(t, err, files.ErrFileNotUsable, name)
			_, err = hooks.Resolve(ctx, queued)
			assert.ErrorIs(t, err, files.ErrFileNotUsable, name)
		}

		f, hooks := newHooks(t)
		queued := preprocessed(t, hooks, command(orgC1, "GetLog", getLog(files.NewUploadReference(""))))
		setTenantStatus(t, f, orgC1, store.TenantStatusPurging)
		err := hooks.Preprocess(ctx, command(orgC1, "GetLog", getLog(files.NewUploadReference(""))))
		assert.ErrorIs(t, err, files.ErrFileNotUsable, "no upload for an org that is being purged")
		_, err = hooks.Resolve(ctx, queued)
		assert.ErrorIs(t, err, files.ErrFileNotUsable)
	})
}

func TestCommandHooksAskForAnUpload(t *testing.T) {
	ctx := context.Background()
	f, hooks := newHooks(t)

	cmd := preprocessed(t, hooks, command(orgC1, "GetDiagnostics", `{"location":"cpms-upload://new?protocol=ftp","retries":2,"retryInterval":60}`))

	reference := locationOf(t, cmd.Action, cmd.Payload)
	require.True(t, strings.HasPrefix(reference, "cpms-upload://"), reference)
	fileId := strings.TrimPrefix(reference, "cpms-upload://")
	file := f.file(t, fileId)
	assert.Equal(t, store.FileStatusPending, file.Status)
	assert.Equal(t, store.FileKindDiagnostics, file.Kind)
	assert.Equal(t, orgC1, file.OrgId)
	assert.Equal(t, stationKey, *file.StationKey)
	assert.Equal(t, commandOne, *file.CommandId)
	require.NotNil(t, file.UploadProtocol)
	assert.Equal(t, store.TransferProtocolFTP, *file.UploadProtocol)
	assert.JSONEq(t, `{"state":"queued","fileId":"`+fileId+`","protocol":"ftp"}`, string(cmd.Progress))
	assert.JSONEq(t, `{"location":"`+reference+`","retries":2,"retryInterval":60}`, string(cmd.Payload), "the rest of the payload stays")

	location := resolved(t, hooks, cmd)
	assert.LessOrEqual(t, len(location), 512)
	u, err := url.Parse(location)
	require.NoError(t, err)
	assert.Equal(t, "ftp", u.Scheme)
	assert.Equal(t, ftpHost, u.Host)
	assert.Equal(t, "/", u.Path)
	password, ok := u.User.Password()
	require.True(t, ok)
	credential, err := f.engine.GetFileCredentialByUsername(ctx, u.User.Username())
	require.NoError(t, err)
	assert.Equal(t, fileId, credential.FileId)
	assert.Equal(t, commandOne, *credential.CommandId)
	assert.Equal(t, store.FileCredentialUpload, credential.Purpose)
	require.NotNil(t, credential.SecretHash)
	assert.Equal(t, files.HashCredentialPassword(password), *credential.SecretHash, "only the hash of the password is stored")
	assert.NotContains(t, *credential.SecretHash, password)
	assert.Equal(t, serviceStart.Add(24*time.Hour+2*time.Minute), credential.ExpiresAt, "the lifetime and the retries")
	assert.False(t, file.ExpiresAt.Before(credential.ExpiresAt), "the pending file outlives its URL")
	assert.False(t, f.file(t, fileId).ExpiresAt.Before(credential.ExpiresAt), "the pending file outlives its URL")

	t.Run("a send again revokes the credential of the send before", func(t *testing.T) {
		again := resolved(t, hooks, cmd)
		assert.NotEqual(t, location, again)
		revoked, err := f.engine.GetFileCredentialByUsername(ctx, u.User.Username())
		require.NoError(t, err)
		assert.Nil(t, revoked.SecretHash)
	})

	t.Run("an upload of a log over https", func(t *testing.T) {
		cmd := preprocessed(t, hooks, command(orgC1, "GetLog", getLog(files.NewUploadReference(""))))
		fileId := strings.TrimPrefix(locationOf(t, cmd.Action, cmd.Payload), "cpms-upload://")
		assert.Equal(t, store.FileKindLog, f.file(t, fileId).Kind)
		location := resolved(t, hooks, cmd)
		assert.LessOrEqual(t, len(location), 512)
		assert.Equal(t, fileId, tokenOf(t, location, files.PurposeUpload, serviceStart.Add(24*time.Hour-time.Second)))
		_, err := files.VerifyToken([]byte(serviceSigningKey), strings.TrimPrefix(location, publicBaseURL+"/u/"), files.PurposeUpload, serviceStart.Add(24*time.Hour+time.Second))
		assert.Error(t, err, "valid for the upload URL lifetime")
	})

	t.Run("only the command that made the file gets its URL", func(t *testing.T) {
		other := *cmd
		other.Id = commandTwo
		_, err := hooks.Resolve(ctx, &other)
		assert.ErrorIs(t, err, files.ErrFileNotUsable)
	})
}

func TestCommandHooksTakeTheDefaultProtocolOfTheAction(t *testing.T) {
	for name, tc := range map[string]struct {
		change  func(cfg *files.Config)
		action  string
		payload string
		want    store.TransferProtocol
	}{
		"GetDiagnostics with the FTP ingress":    {nil, "GetDiagnostics", getDiagnostics(files.NewUploadReference("")), store.TransferProtocolFTP},
		"GetDiagnostics without the FTP ingress": {func(cfg *files.Config) { cfg.FTPPublicHostName = "" }, "GetDiagnostics", getDiagnostics(files.NewUploadReference("")), store.TransferProtocolHTTPS},
		"GetLog":                                 {nil, "GetLog", getLog(files.NewUploadReference("")), store.TransferProtocolHTTPS},
		"GetLog as configured": {func(cfg *files.Config) {
			cfg.UploadProtocols = map[string]store.TransferProtocol{"GetLog": store.TransferProtocolFTPS}
		}, "GetLog", getLog(files.NewUploadReference("")), store.TransferProtocolFTPS},
		"UpdateFirmware": {nil, "UpdateFirmware", "", store.TransferProtocolHTTPS},
		"UpdateFirmware as configured": {func(cfg *files.Config) {
			cfg.DownloadProtocols = map[string]store.TransferProtocol{"UpdateFirmware": store.TransferProtocolFTP}
		}, "UpdateFirmware", "", store.TransferProtocolFTP},
		"SignedUpdateFirmware as configured": {func(cfg *files.Config) {
			cfg.DownloadProtocols = map[string]store.TransferProtocol{"SignedUpdateFirmware": store.TransferProtocolFTPS}
		}, "SignedUpdateFirmware", "", store.TransferProtocolFTPS},
	} {
		t.Run(name, func(t *testing.T) {
			var opts []fixtureOption
			if tc.change != nil {
				opts = append(opts, withConfig(tc.change))
			}
			f, hooks := newHooks(t, opts...)
			payload := tc.payload
			if payload == "" {
				image := f.firmware(t, orgC1, "fw.bin", "image")
				payload = updateFirmware(files.FileReference(image.Id, ""))
				if tc.action == "SignedUpdateFirmware" {
					payload = signedUpdateFirmware(files.FileReference(image.Id, ""))
				}
			}
			cmd := preprocessed(t, hooks, command(orgC1, tc.action, payload))
			var progress struct {
				Protocol store.TransferProtocol `json:"protocol"`
			}
			require.NoError(t, json.Unmarshal(cmd.Progress, &progress))
			assert.Equal(t, tc.want, progress.Protocol)
			location := resolved(t, hooks, cmd)
			assert.True(t, strings.HasPrefix(location, string(tc.want)+"://"), location)
		})
	}
}

func TestCommandHooksNeedTheFTPIngressForFTP(t *testing.T) {
	f, hooks := newHooks(t, withConfig(func(cfg *files.Config) { cfg.FTPPublicHostName = "" }))
	image := f.firmware(t, orgC1, "fw.bin", "image")
	for name, cmd := range map[string]*store.Command{
		"a firmware download": command(orgC1, "UpdateFirmware", updateFirmware(files.FileReference(image.Id, store.TransferProtocolFTP))),
		"an upload":           command(orgC1, "GetDiagnostics", getDiagnostics(files.NewUploadReference(store.TransferProtocolFTPS))),
	} {
		t.Run(name, func(t *testing.T) {
			err := hooks.Preprocess(context.Background(), cmd)
			assert.ErrorIs(t, err, files.ErrProtocolNotAvailable)
			kind := store.FileKindDiagnostics
			made, _, listErr := f.engine.ListFiles(context.Background(), store.FileFilter{OrgIds: []string{orgC1}, Kind: &kind})
			require.NoError(t, listErr)
			assert.Empty(t, made, "no upload is made")
		})
	}
}

// tokenPresigningStore signs some keys with a session token, as an S3 store with temporary
// credentials does, which makes the URL longer than SignedUpdateFirmware allows.
type tokenPresigningStore struct {
	presigningStore
}

func (p *tokenPresigningStore) PresignGet(ctx context.Context, key string, ttl time.Duration) (string, error) {
	got, err := p.presigningStore.PresignGet(ctx, key, ttl)
	if strings.Contains(key, "with-session-token") {
		got += "&X-Amz-Security-Token=" + strings.Repeat("t", 400)
	}
	return got, err
}

func TestCommandHooksResolveTheFourLocations(t *testing.T) {
	f, hooks := newHooks(t, withObjects(func(memory *files.MemoryObjectStore) files.ObjectStore {
		return &tokenPresigningStore{presigningStore: presigningStore{MemoryObjectStore: memory}}
	}))
	image := f.firmware(t, orgP, "fw.bin", "image")
	longName := f.firmware(t, orgP, "with-session-token.bin", "image")

	for name, tc := range map[string]struct {
		action, payload string
		check           func(t *testing.T, location string)
	}{
		"UpdateFirmware, pre-signed": {"UpdateFirmware", updateFirmware(files.FileReference(image.Id, "")), func(t *testing.T, location string) {
			assert.True(t, strings.HasPrefix(location, "https://s3.example.com/bucket/"), location)
		}},
		"SignedUpdateFirmware, pre-signed when it fits": {"SignedUpdateFirmware", signedUpdateFirmware(files.FileReference(image.Id, "")), func(t *testing.T, location string) {
			assert.True(t, strings.HasPrefix(location, "https://s3.example.com/bucket/"), location)
			assert.LessOrEqual(t, len(location), 512)
		}},
		"SignedUpdateFirmware, through the manager when the pre-signed URL is too long": {"SignedUpdateFirmware", signedUpdateFirmware(files.FileReference(longName.Id, "")), func(t *testing.T, location string) {
			assert.Equal(t, longName.Id, tokenOf(t, location, files.PurposeDownload, serviceStart))
			assert.LessOrEqual(t, len(location), 512)
		}},
		"SignedUpdateFirmware over FTP": {"SignedUpdateFirmware", signedUpdateFirmware(files.FileReference(image.Id, store.TransferProtocolFTPS)), func(t *testing.T, location string) {
			assert.True(t, strings.HasPrefix(location, "ftps://"), location)
			assert.True(t, strings.HasSuffix(location, "@"+ftpHost+"/fw.bin"), location)
		}},
		"GetDiagnostics": {"GetDiagnostics", getDiagnostics(files.NewUploadReference(store.TransferProtocolHTTPS)), func(t *testing.T, location string) {
			assert.True(t, strings.HasPrefix(location, publicBaseURL+"/u/"), location)
		}},
		"GetLog": {"GetLog", getLog(files.NewUploadReference(store.TransferProtocolFTP)), func(t *testing.T, location string) {
			assert.True(t, strings.HasPrefix(location, "ftp://"), location)
		}},
	} {
		t.Run(name, func(t *testing.T) {
			cmd := preprocessed(t, hooks, command(orgC1, tc.action, tc.payload))
			tc.check(t, resolved(t, hooks, cmd))
		})
	}

	t.Run("a command without a reference is sent as it is", func(t *testing.T) {
		for action, payload := range map[string]string{
			"UpdateFirmware": updateFirmware("https://fw.example.com/fw.bin"),
			"GetLog":         getLog("ftp://user:pass@logs.example.com/"),
			"Reset":          `{"type":"Soft"}`,
		} {
			cmd := command(orgC1, action, payload)
			require.NoError(t, hooks.Preprocess(context.Background(), cmd))
			assert.JSONEq(t, payload, string(cmd.Payload))
			assert.Nil(t, cmd.Progress)
			got, err := hooks.Resolve(context.Background(), cmd)
			require.NoError(t, err)
			assert.JSONEq(t, payload, string(got))
		}
	})
}

// The OCPP 2.0.1 UpdateFirmware and GetLog take their references where OCPP 1.6
// SignedUpdateFirmware and GetLog do, with the same rules.
func TestCommandHooksTakeTheReferencesOfOcpp201Commands(t *testing.T) {
	f, hooks := newHooks(t, withObjects(func(memory *files.MemoryObjectStore) files.ObjectStore {
		return &tokenPresigningStore{presigningStore: presigningStore{MemoryObjectStore: memory}}
	}), withConfig(func(cfg *files.Config) { cfg.FirmwareURLTTL = 2 * time.Hour }))
	image := f.firmware(t, orgP, "fw.bin", "image")
	longName := f.firmware(t, orgP, "with-session-token.bin", "image")

	t.Run("UpdateFirmware, pre-signed when it fits", func(t *testing.T) {
		cmd := preprocessed(t, hooks, ocpp201Command(orgC1, "UpdateFirmware", updateFirmware201(files.FileReference(image.Id, ""), "2026-03-01T12:00:00Z")))
		assert.Equal(t, "cpms-file://"+image.Id+"?protocol=https", locationOf(t, cmd.Action, cmd.Payload))
		assert.JSONEq(t, `{"state":"queued","fileId":"`+image.Id+`","protocol":"https"}`, string(cmd.Progress))
		location := resolved(t, hooks, cmd)
		assert.True(t, strings.HasPrefix(location, "https://s3.example.com/bucket/"), location)
		assert.LessOrEqual(t, len(location), 512)
	})

	t.Run("UpdateFirmware, through the manager until after its retrieve time when the pre-signed URL is too long", func(t *testing.T) {
		cmd := preprocessed(t, hooks, ocpp201Command(orgC1, "UpdateFirmware", updateFirmware201(files.FileReference(longName.Id, ""), "2026-03-04T12:00:00Z")))
		location := resolved(t, hooks, cmd)
		assert.LessOrEqual(t, len(location), 512)
		assert.Equal(t, longName.Id, tokenOf(t, location, files.PurposeDownload, serviceStart.Add(74*time.Hour-time.Second)))
		_, err := files.VerifyToken([]byte(serviceSigningKey), strings.TrimPrefix(location, publicBaseURL+"/d/"), files.PurposeDownload, serviceStart.Add(74*time.Hour+time.Second))
		assert.Error(t, err)
	})

	t.Run("GetLog, into a log file of the command", func(t *testing.T) {
		cmd := preprocessed(t, hooks, ocpp201Command(orgC1, "GetLog", getLog(files.NewUploadReference(""))))
		fileId := strings.TrimPrefix(locationOf(t, cmd.Action, cmd.Payload), "cpms-upload://")
		file := f.file(t, fileId)
		assert.Equal(t, store.FileKindLog, file.Kind)
		assert.Equal(t, commandOne, *file.CommandId)
		location := resolved(t, hooks, cmd)
		assert.LessOrEqual(t, len(location), 512)
		assert.Equal(t, fileId, tokenOf(t, location, files.PurposeUpload, serviceStart))
	})
}

func TestCommandHooksGiveTheFirmwareURLUntilAfterTheRetrieveTime(t *testing.T) {
	f, hooks := newHooks(t, withConfig(func(cfg *files.Config) { cfg.FirmwareURLTTL = 2 * time.Hour }))
	image := f.firmware(t, orgC1, "fw.bin", "image")
	for name, tc := range map[string]struct {
		retrieve string
		valid    time.Duration
	}{
		"at once":               {"2026-03-01T12:00:00Z", 2 * time.Hour},
		"in the past":           {"2026-02-01T12:00:00Z", 2 * time.Hour},
		"in three days":         {"2026-03-04T12:00:00Z", 74 * time.Hour},
		"beyond what a URL can": {"2026-04-01T12:00:00Z", files.MaxURLLifetime},
	} {
		t.Run(name, func(t *testing.T) {
			cmd := preprocessed(t, hooks, command(orgC1, "UpdateFirmware",
				`{"location":"`+files.FileReference(image.Id, "")+`","retrieveDate":"`+tc.retrieve+`"}`))
			location := resolved(t, hooks, cmd)
			token := strings.TrimPrefix(location, publicBaseURL+"/d/")
			_, err := files.VerifyToken([]byte(serviceSigningKey), token, files.PurposeDownload, serviceStart.Add(tc.valid-time.Second))
			assert.NoError(t, err)
			_, err = files.VerifyToken([]byte(serviceSigningKey), token, files.PurposeDownload, serviceStart.Add(tc.valid+time.Second))
			assert.Error(t, err)
		})
	}
}

func TestCommandHooksRefuseAReferenceThatIsNotForThem(t *testing.T) {
	f, hooks := newHooks(t)
	image := f.firmware(t, orgC1, "fw.bin", "image")
	ref := files.FileReference(image.Id, "")
	for name, cmd := range map[string]*store.Command{
		"in another field":                    command(orgC1, "DataTransfer", `{"vendorId":"v","data":"`+ref+`"}`),
		"twice":                               command(orgC1, "UpdateFirmware", `{"location":"`+ref+`","retrieveDate":"2026-03-01T12:00:00Z","x":["`+ref+`"]}`),
		"a file for an upload":                command(orgC1, "GetDiagnostics", getDiagnostics(ref)),
		"an upload for firmware":              command(orgC1, "UpdateFirmware", updateFirmware(files.NewUploadReference(""))),
		"an upload that is not new":           command(orgC1, "GetDiagnostics", getDiagnostics("cpms-upload://"+image.Id)),
		"no file id":                          command(orgC1, "UpdateFirmware", updateFirmware("cpms-file://fw.bin")),
		"a path":                              command(orgC1, "UpdateFirmware", updateFirmware(ref+"/x")),
		"credentials":                         command(orgC1, "UpdateFirmware", updateFirmware("cpms-file://u:p@"+image.Id)),
		"another parameter":                   command(orgC1, "UpdateFirmware", updateFirmware(ref+"?mode=x")),
		"a protocol that is none":             command(orgC1, "UpdateFirmware", updateFirmware(ref+"?protocol=scp")),
		"the protocol twice":                  command(orgC1, "UpdateFirmware", updateFirmware(ref+"?protocol=ftp&protocol=https")),
		"in OCPP 2.0.1 where OCPP 1.6 has it": ocpp201Command(orgC1, "UpdateFirmware", updateFirmware(ref)),
		"in OCPP 1.6 where OCPP 2.0.1 has it": command(orgC1, "UpdateFirmware", updateFirmware201(ref, "2026-03-01T12:00:00Z")),
		"in an action of OCPP 1.6 only":       ocpp201Command(orgC1, "GetDiagnostics", getDiagnostics(files.NewUploadReference(""))),
		"an upload for OCPP 2.0.1 firmware":   ocpp201Command(orgC1, "UpdateFirmware", updateFirmware201(files.NewUploadReference(""), "2026-03-01T12:00:00Z")),
	} {
		t.Run(name, func(t *testing.T) {
			err := hooks.Preprocess(context.Background(), cmd)
			assert.ErrorIs(t, err, files.ErrInvalidReference)
		})
	}

	t.Run("the scheme in any case is a reference", func(t *testing.T) {
		assert.True(t, files.HasReference(json.RawMessage(`{"a":{"b":["CPMS-FILE://x"]}}`)))
		assert.True(t, files.HasReference(json.RawMessage(`{"location":"cpms-upload://new"}`)))
		assert.False(t, files.HasReference(json.RawMessage(`{"location":"https://cpms-file.example.com/"}`)))
		assert.False(t, files.HasReference(json.RawMessage(`not json`)))
	})

	t.Run("a file id in upper case is taken in its canonical form", func(t *testing.T) {
		cmd := preprocessed(t, hooks, command(orgC1, "UpdateFirmware", updateFirmware("cpms-file://"+strings.ToUpper(image.Id))))
		assert.Equal(t, ref+"?protocol=https", locationOf(t, cmd.Action, cmd.Payload))
	})
}

func TestCommandHooksWhileTheFileServiceIsNotReady(t *testing.T) {
	cause := errors.New("vault did not answer")
	provider, err := files.NewDeferredProvider(func(context.Context) (*files.Service, error) { return nil, cause }, cause)
	require.NoError(t, err)
	hooks := &files.CommandHooks{Files: provider}

	cmd := command(orgC1, "GetDiagnostics", getDiagnostics(files.NewUploadReference("")))
	before := *cmd
	assert.ErrorIs(t, hooks.Preprocess(context.Background(), cmd), files.ErrNotReady)
	assert.Equal(t, before, *cmd)
	_, err = hooks.Resolve(context.Background(), command(orgC1, "GetDiagnostics", getDiagnostics("cpms-upload://"+commandTwo)))
	assert.ErrorIs(t, err, files.ErrNotReady)

	t.Run("a command without a reference does not need it", func(t *testing.T) {
		require.NoError(t, hooks.Preprocess(context.Background(), command(orgC1, "Reset", `{"type":"Hard"}`)))
		_, err := hooks.Resolve(context.Background(), command(orgC1, "GetDiagnostics", getDiagnostics("https://example.com/up")))
		require.NoError(t, err)
	})
}

func TestCommandHooksSettleTheFileOfAnUpload(t *testing.T) {
	ctx := context.Background()
	f, hooks := newHooks(t)
	upload := func() *store.FileRecord {
		file, err := f.CreateStationUpload(ctx, orgC1, stationKey, store.FileKindDiagnostics, commandOne)
		require.NoError(t, err)
		return file
	}

	t.Run("an upload that arrived is there", func(t *testing.T) {
		file := upload()
		_, err := f.ReceiveUpload(ctx, file.Id, strings.NewReader("diag"), "", "")
		require.NoError(t, err)
		arrived, err := hooks.EnsureAvailable(ctx, file.Id)
		require.NoError(t, err)
		assert.True(t, arrived)
		require.NoError(t, hooks.MarkStationUploadFailed(ctx, file.Id))
		assert.Equal(t, store.FileStatusAvailable, f.file(t, file.Id).Status, "an upload that came is kept")
	})

	t.Run("an upload whose content is there while it ends is there", func(t *testing.T) {
		file := upload()
		_, err := f.objects.Put(ctx, file.ObjectKey, strings.NewReader("diag"), 4, "")
		require.NoError(t, err)
		arrived, err := hooks.EnsureAvailable(ctx, file.Id)
		require.NoError(t, err)
		assert.True(t, arrived)
	})

	t.Run("an upload that did not arrive is not, and fails", func(t *testing.T) {
		file := upload()
		arrived, err := hooks.EnsureAvailable(ctx, file.Id)
		require.NoError(t, err)
		assert.False(t, arrived)
		require.NoError(t, hooks.MarkStationUploadFailed(ctx, file.Id))
		assert.Equal(t, store.FileStatusFailed, f.file(t, file.Id).Status)
		_, err = f.ReceiveUpload(ctx, file.Id, strings.NewReader("late"), "", "")
		assert.ErrorIs(t, err, files.ErrUploadNotAccepted)
	})

	t.Run("no file", func(t *testing.T) {
		arrived, err := hooks.EnsureAvailable(ctx, commandTwo)
		require.NoError(t, err)
		assert.False(t, arrived)
		assert.NoError(t, hooks.MarkStationUploadFailed(ctx, commandTwo))
	})
}

// uploadsHeard records what an UploadListener is told.
type uploadsHeard struct {
	heard  []string
	panics bool
}

func (u *uploadsHeard) OnStationUpload(_ context.Context, commandId, fileId string) {
	u.heard = append(u.heard, commandId+" "+fileId)
	if u.panics {
		panic("listener broke")
	}
}

func TestReceiveUploadTellsTheCommandOfTheUpload(t *testing.T) {
	ctx := context.Background()
	for name, panics := range map[string]bool{"listener": false, "listener that panics": true} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			listener := &uploadsHeard{panics: panics}
			f.Uploads = listener

			forCommand, err := f.CreateStationUpload(ctx, orgC1, stationKey, store.FileKindLog, commandOne)
			require.NoError(t, err)
			received, err := f.ReceiveUpload(ctx, forCommand.Id, strings.NewReader("log"), "", "")
			require.NoError(t, err)
			assert.Equal(t, store.FileStatusAvailable, received.Status)

			f.stationUpload(t, orgC1, store.FileKindLog, "without a command")
			f.firmware(t, orgC1, "fw.bin", "an operator upload")
			assert.Equal(t, []string{commandOne + " " + forCommand.Id}, listener.heard)
		})
	}
}
