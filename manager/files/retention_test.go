// SPDX-License-Identifier: Apache-2.0

package files_test

import (
	"bytes"
	"context"
	"errors"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/exp/slog"

	"github.com/thoughtworks/maeve-csms/manager/files"
	"github.com/thoughtworks/maeve-csms/manager/jobs"
	"github.com/thoughtworks/maeve-csms/manager/store"
)

func TestRetentionJob(t *testing.T) {
	f := newFixture(t)
	job := f.Job()
	assert.Equal(t, "files-retention", job.Name)
	assert.Equal(t, files.RetentionJobName, job.Name)
	assert.Equal(t, time.Hour, job.Interval)
	require.NoError(t, jobs.Validate([]jobs.Job{job}))
	require.NoError(t, job.Run(context.Background()), "a run with nothing to do")
}

func TestEnforceRetention(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t) // diagnostics 720h, logs 240h, firmware kept, pending 48h

	firmware := f.firmware(t, orgP, "fw.bin", "image")
	diagnostics := f.stationUpload(t, orgP, store.FileKindDiagnostics, "diagnostics")
	logFile := f.stationUpload(t, orgC1, store.FileKindLog, "log")
	abandoned, _, err := f.CreateFirmwareUpload(ctx, files.NewFile{OrgId: orgP, FileName: "never-sent.bin"})
	require.NoError(t, err)
	abandonedStation, err := f.CreateStationUpload(ctx, orgC1, stationKey, store.FileKindDiagnostics, commandOne)
	require.NoError(t, err)
	failed, err := f.CreateStationUpload(ctx, orgC1, stationKey, store.FileKindLog, "")
	require.NoError(t, err)
	_, err = f.ReceiveUpload(ctx, failed.Id, strings.NewReader(""), "", "")
	require.ErrorIs(t, err, files.ErrEmptyUpload)
	status := func(record *store.FileRecord) store.FileStatus { return f.file(t, record.Id).Status }

	t.Run("nothing is deleted before its time", func(t *testing.T) {
		f.clock.Step(48*time.Hour - time.Second)
		require.NoError(t, f.EnforceRetention(ctx))
		assert.Equal(t, store.FileStatusAvailable, status(firmware))
		assert.Equal(t, store.FileStatusAvailable, status(diagnostics))
		assert.Equal(t, store.FileStatusAvailable, status(logFile))
		assert.Equal(t, store.FileStatusPending, status(abandoned))
		assert.Equal(t, store.FileStatusPending, status(abandonedStation))
		assert.Equal(t, store.FileStatusFailed, status(failed))
		assert.Len(t, f.objects.Keys(), 3)
	})

	t.Run("uploads that did not come, and those that failed, are deleted after the pending time", func(t *testing.T) {
		f.clock.Step(time.Second)
		require.NoError(t, f.EnforceRetention(ctx))
		for _, record := range []*store.FileRecord{abandoned, abandonedStation, failed} {
			deleted := f.file(t, record.Id)
			assert.Equal(t, store.FileStatusDeleted, deleted.Status)
			assert.Equal(t, serviceStart.Add(48*time.Hour), *deleted.DeletedAt)
		}
		assert.Equal(t, store.FileStatusAvailable, status(logFile))
		assert.Len(t, f.objects.Keys(), 3)

		_, err := f.ReceiveUpload(ctx, abandonedStation.Id, strings.NewReader("too late"), "", "")
		require.ErrorIs(t, err, files.ErrUploadNotAccepted)
		assert.Len(t, f.objects.Keys(), 3)
	})

	t.Run("each kind after its own retention", func(t *testing.T) {
		f.clock.SetTime(serviceStart.Add(240 * time.Hour))
		require.NoError(t, f.EnforceRetention(ctx))
		assert.Equal(t, store.FileStatusDeleted, status(logFile))
		assert.Equal(t, store.FileStatusAvailable, status(diagnostics))
		_, err := f.objects.Stat(ctx, logFile.ObjectKey)
		require.ErrorIs(t, err, files.ErrObjectNotFound)

		f.clock.SetTime(serviceStart.Add(720 * time.Hour))
		require.NoError(t, f.EnforceRetention(ctx))
		assert.Equal(t, store.FileStatusDeleted, status(diagnostics))
	})

	t.Run("firmware without a retention is kept", func(t *testing.T) {
		f.clock.SetTime(serviceStart.AddDate(10, 0, 0))
		require.NoError(t, f.EnforceRetention(ctx))
		kept := f.file(t, firmware.Id)
		assert.Equal(t, store.FileStatusAvailable, kept.Status)
		assert.Nil(t, kept.ExpiresAt)
		assert.Equal(t, []string{firmware.ObjectKey}, f.objects.Keys())
		stored, _ := readObject(t, f.objects, firmware.ObjectKey, -1, -1)
		assert.Equal(t, "image", string(stored))
	})

	t.Run("a deleted file stays deleted and is not handed out", func(t *testing.T) {
		_, err := f.DownloadURL(ctx, logFile, files.DownloadOptions{ForOrgId: orgC1, TTL: time.Hour})
		require.ErrorIs(t, err, files.ErrFileNotUsable)
		require.NoError(t, f.EnforceRetention(ctx), "a second run finds nothing")
	})
}

func TestEnforceRetentionWithARetentionForFirmware(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t, withConfig(func(cfg *files.Config) {
		cfg.Retention.Firmware = 24 * time.Hour
		cfg.Retention.Diagnostics = 0
	}))
	firmware := f.firmware(t, orgP, "fw.bin", "image")
	diagnostics := f.stationUpload(t, orgP, store.FileKindDiagnostics, "diagnostics")
	assert.Equal(t, serviceStart.Add(24*time.Hour), *firmware.ExpiresAt)
	assert.Nil(t, diagnostics.ExpiresAt, "0 keeps a kind until it is deleted by hand")

	f.clock.Step(24 * time.Hour)
	require.NoError(t, f.EnforceRetention(ctx))
	assert.Equal(t, store.FileStatusDeleted, f.file(t, firmware.Id).Status)
	assert.Equal(t, store.FileStatusAvailable, f.file(t, diagnostics.Id).Status)
	assert.Equal(t, []string{diagnostics.ObjectKey}, f.objects.Keys())
}

func TestEnforceRetentionDeletesOldCredentials(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	firmware := f.firmware(t, orgP, "fw.bin", "image")
	username := func(rawURL string) string {
		parsed, err := url.Parse(rawURL)
		require.NoError(t, err)
		return parsed.User.Username()
	}
	first, second := commandOne, commandTwo

	firstURL, err := f.DownloadURL(ctx, firmware, files.DownloadOptions{Protocol: store.TransferProtocolFTP, TTL: time.Hour, ForOrgId: orgP, CommandId: &first})
	require.NoError(t, err)
	f.clock.Step(24 * time.Hour)
	secondURL, err := f.DownloadURL(ctx, firmware, files.DownloadOptions{Protocol: store.TransferProtocolFTP, TTL: time.Hour, ForOrgId: orgC1, CommandId: &second})
	require.NoError(t, err)

	// the first expired an hour after the start: seven days later it is still there
	f.clock.SetTime(serviceStart.Add(time.Hour + 7*24*time.Hour))
	require.NoError(t, f.EnforceRetention(ctx))
	_, err = f.engine.GetFileCredentialByUsername(ctx, username(firstURL))
	require.NoError(t, err, "kept for seven days after its expiry, to the second")

	f.clock.Step(time.Second)
	require.NoError(t, f.EnforceRetention(ctx))
	_, err = f.engine.GetFileCredentialByUsername(ctx, username(firstURL))
	require.ErrorIs(t, err, store.ErrNotFound)
	_, err = f.engine.GetFileCredentialByUsername(ctx, username(secondURL))
	require.NoError(t, err, "the one that expired a day later stays a day longer")

	f.clock.Step(24 * time.Hour)
	require.NoError(t, f.EnforceRetention(ctx))
	_, err = f.engine.GetFileCredentialByUsername(ctx, username(secondURL))
	require.ErrorIs(t, err, store.ErrNotFound)
	assert.Equal(t, store.FileStatusAvailable, f.file(t, firmware.Id).Status, "the file of the credentials is not touched")
}

func TestEnforceRetentionDeletesMoreThanOneBatch(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	const abandoned = 1100 // more than two queries of 500
	ids := make([]string, abandoned)
	for i := range ids {
		record, err := f.CreateStationUpload(ctx, orgP, stationKey, store.FileKindLog, "")
		require.NoError(t, err)
		ids[i] = record.Id
	}
	kept := f.stationUpload(t, orgP, store.FileKindLog, "log")

	f.clock.Step(48 * time.Hour)
	require.NoError(t, f.EnforceRetention(ctx))
	for _, id := range ids {
		require.Equal(t, store.FileStatusDeleted, f.file(t, id).Status)
	}
	assert.Equal(t, store.FileStatusAvailable, f.file(t, kept.Id).Status)
}

func TestEnforceRetentionGoesOnAfterAFailure(t *testing.T) {
	ctx := context.Background()
	broken := &brokenDeletes{}
	f := newFixture(t, withObjects(func(memory *files.MemoryObjectStore) files.ObjectStore {
		broken.ObjectStore = memory
		return broken
	}))
	stuck := f.stationUpload(t, orgP, store.FileKindLog, "the one that cannot be deleted")
	stuckPending, err := f.CreateStationUpload(ctx, orgP, stationKey, store.FileKindLog, "")
	require.NoError(t, err)
	others := make([]*store.FileRecord, 600)
	for i := range others {
		others[i] = f.stationUpload(t, orgC1, store.FileKindLog, "log")
	}
	broken.mu.Lock()
	broken.failFor = orgP + "/"
	broken.mu.Unlock()

	f.clock.Step(240 * time.Hour)
	err = f.EnforceRetention(ctx)
	require.ErrorContains(t, err, "the object store is down")
	assert.ErrorContains(t, err, stuck.Id, "the error names the file")
	for _, other := range others {
		require.Equal(t, store.FileStatusDeleted, f.file(t, other.Id).Status, "a file that cannot be deleted does not stop the others")
	}
	assert.Equal(t, store.FileStatusAvailable, f.file(t, stuck.Id).Status, "a file whose content is still there is not marked deleted")
	assert.Equal(t, store.FileStatusFailed, f.file(t, stuckPending.Id).Status, "and takes no upload any more")
	assert.Equal(t, []string{stuck.ObjectKey}, f.objects.Keys())

	t.Run("the next run tries again", func(t *testing.T) {
		broken.mu.Lock()
		broken.failFor = ""
		broken.mu.Unlock()
		require.NoError(t, f.EnforceRetention(ctx))
		assert.Equal(t, store.FileStatusDeleted, f.file(t, stuck.Id).Status)
		assert.Equal(t, store.FileStatusDeleted, f.file(t, stuckPending.Id).Status)
		assert.Empty(t, f.objects.Keys())
	})

	t.Run("a store that cannot be read is an error", func(t *testing.T) {
		failure := errors.New("store is down")
		service, err := files.NewService(&staleFiles{FileStore: f.engine, listErr: failure}, f.objects, f.engine, f.clock, serviceConfig())
		require.NoError(t, err)
		require.ErrorIs(t, service.EnforceRetention(ctx), failure)
	})

	t.Run("a run that is cancelled stops", func(t *testing.T) {
		f.stationUpload(t, orgP, store.FileKindLog, "log")
		f.clock.Step(240 * time.Hour)
		cancelled, cancel := context.WithCancel(ctx)
		cancel()
		require.ErrorIs(t, f.EnforceRetention(cancelled), context.Canceled)
	})
}

// staleFiles is a file store whose list of expired files is one that was read earlier.
type staleFiles struct {
	store.FileStore
	expired []*store.FileRecord
	listErr error
}

func (s *staleFiles) ListExpiredFiles(ctx context.Context, now time.Time, limit int) ([]*store.FileRecord, error) {
	if s.listErr != nil {
		return nil, s.listErr
	}
	if s.expired != nil {
		expired := s.expired
		s.expired = []*store.FileRecord{}
		return expired, nil
	}
	return s.FileStore.ListExpiredFiles(ctx, now, limit)
}

func TestEnforceRetentionLeavesAnUploadThatJustCame(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	justUploaded, err := f.CreateStationUpload(ctx, orgP, stationKey, store.FileKindLog, "")
	require.NoError(t, err)
	justDeleted, err := f.CreateStationUpload(ctx, orgP, stationKey, store.FileKindLog, "")
	require.NoError(t, err)
	justFailed, err := f.CreateStationUpload(ctx, orgP, stationKey, store.FileKindLog, "")
	require.NoError(t, err)

	// the job reads its list, and then, before it comes to the files:
	f.clock.Step(48 * time.Hour)
	stale := &staleFiles{FileStore: f.engine}
	stale.expired, err = f.engine.ListExpiredFiles(ctx, f.clock.Now(), 10)
	require.NoError(t, err)
	require.Len(t, stale.expired, 3)
	_, err = f.ReceiveUpload(ctx, justUploaded.Id, strings.NewReader("in the last second"), "", "")
	require.NoError(t, err)
	require.NoError(t, f.Delete(ctx, justDeleted.Id))
	_, err = f.ReceiveUpload(ctx, justFailed.Id, strings.NewReader(""), "", "")
	require.ErrorIs(t, err, files.ErrEmptyUpload)

	service, err := files.NewService(stale, f.objects, f.engine, f.clock, serviceConfig())
	require.NoError(t, err)
	require.NoError(t, service.EnforceRetention(ctx))

	uploaded := f.file(t, justUploaded.Id)
	assert.Equal(t, store.FileStatusAvailable, uploaded.Status, "its time starts again with the upload")
	assert.Equal(t, f.clock.Now().Add(240*time.Hour), *uploaded.ExpiresAt)
	stored, _ := readObject(t, f.objects, justUploaded.ObjectKey, -1, -1)
	assert.Equal(t, "in the last second", string(stored))
	assert.Equal(t, store.FileStatusDeleted, f.file(t, justDeleted.Id).Status)
	assert.Equal(t, store.FileStatusDeleted, f.file(t, justFailed.Id).Status)
	assert.Equal(t, []string{justUploaded.ObjectKey}, f.objects.Keys())
}

// The retention, like everything of the file service, does not look at the status of a
// tenant: the files of a suspended tenant are kept and deleted like those of any other,
// and its charge stations upload and download as before.
func TestTheStatusOfATenantChangesNothing(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	for orgId, status := range map[string]store.TenantStatus{orgC1: store.TenantStatusSuspended, orgX: store.TenantStatusCancelled} {
		tenant, err := f.engine.GetTenant(ctx, orgId)
		require.NoError(t, err)
		tenant.Status = status
		require.NoError(t, f.engine.PutTenant(ctx, tenant))
	}
	firmwareP := f.firmware(t, orgP, "fw.bin", "image")

	for _, orgId := range []string{orgC1, orgX, orgC2} {
		// a station of the tenant uploads its diagnostics
		pending, err := f.CreateStationUpload(ctx, orgId, stationKey, store.FileKindDiagnostics, commandOne)
		require.NoError(t, err, orgId)
		for _, protocol := range []store.TransferProtocol{store.TransferProtocolHTTPS, store.TransferProtocolFTP} {
			_, err = f.StationUploadURL(ctx, pending, protocol, time.Hour)
			require.NoError(t, err, orgId)
		}
		uploaded, err := f.ReceiveUpload(ctx, pending.Id, strings.NewReader("diagnostics"), "", "")
		require.NoError(t, err, orgId)
		_, err = f.DownloadURL(ctx, uploaded, files.DownloadOptions{ForOrgId: orgId, TTL: time.Hour})
		require.NoError(t, err, orgId)

		// and its own firmware is uploaded and handed out
		own := f.firmware(t, orgId, "own.bin", "own image")
		for _, protocol := range []store.TransferProtocol{store.TransferProtocolHTTPS, store.TransferProtocolFTP} {
			_, err = f.DownloadURL(ctx, own, files.DownloadOptions{Protocol: protocol, ForOrgId: orgId, TTL: time.Hour})
			require.NoError(t, err, orgId)
		}
	}
	// a station of the suspended tenant still gets the firmware of the org above it
	for _, protocol := range []store.TransferProtocol{store.TransferProtocolHTTPS, store.TransferProtocolFTP} {
		_, err := f.DownloadURL(ctx, firmwareP, files.DownloadOptions{Protocol: protocol, ForOrgId: orgC1, TTL: time.Hour})
		require.NoError(t, err)
	}

	// the retention keeps and deletes the files of all of them alike
	listAll := func() map[string][]store.FileStatus {
		statuses := map[string][]store.FileStatus{}
		for _, orgId := range []string{orgC1, orgX, orgC2} {
			listed, _, err := f.engine.ListFiles(ctx, store.FileFilter{OrgIds: []string{orgId}})
			require.NoError(t, err)
			for _, record := range listed {
				statuses[orgId] = append(statuses[orgId], record.Status)
			}
		}
		return statuses
	}
	f.clock.Step(719 * time.Hour)
	require.NoError(t, f.EnforceRetention(ctx))
	before := listAll()
	assert.Equal(t, before[orgC2], before[orgC1])
	assert.Equal(t, before[orgC2], before[orgX])
	assert.Equal(t, []store.FileStatus{store.FileStatusAvailable, store.FileStatusAvailable}, before[orgC2])

	f.clock.Step(time.Hour)
	require.NoError(t, f.EnforceRetention(ctx))
	after := listAll()
	assert.Equal(t, after[orgC2], after[orgC1])
	assert.Equal(t, after[orgC2], after[orgX])
	assert.ElementsMatch(t, []store.FileStatus{store.FileStatusAvailable, store.FileStatusDeleted}, after[orgC2], "the diagnostics are gone, the firmware stays")
}

// The URLs that the service hands out hold a token or a password: the service gives them
// to its caller and writes them nowhere.
func TestTheServiceLogsNoSecrets(t *testing.T) {
	ctx := context.Background()
	var out syncBuffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&out, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(previous) })

	f := newFixture(t)
	firmware := f.firmware(t, orgP, "fw.bin", "image")
	pending, err := f.CreateStationUpload(ctx, orgP, stationKey, store.FileKindLog, commandOne)
	require.NoError(t, err)
	_, target, err := f.CreateFirmwareUpload(ctx, files.NewFile{OrgId: orgP, FileName: "next.bin"})
	require.NoError(t, err)
	secrets := []string{serviceSigningKey, strings.TrimPrefix(target.URL, publicBaseURL+"/u/")}
	for _, protocol := range []store.TransferProtocol{store.TransferProtocolHTTPS, store.TransferProtocolFTP, store.TransferProtocolFTPS} {
		uploadURL, err := f.StationUploadURL(ctx, pending, protocol, time.Hour)
		require.NoError(t, err)
		downloadURL, err := f.DownloadURL(ctx, firmware, files.DownloadOptions{Protocol: protocol, ForOrgId: orgC1, TTL: time.Hour})
		require.NoError(t, err)
		for _, handedOut := range []string{uploadURL, downloadURL} {
			parsed, err := url.Parse(handedOut)
			require.NoError(t, err)
			if password, ok := parsed.User.Password(); ok {
				secrets = append(secrets, password, parsed.User.Username())
			} else {
				secrets = append(secrets, handedOut[strings.LastIndex(handedOut, "/")+1:])
			}
		}
	}
	require.Len(t, secrets, 2+2+4+4)
	f.clock.Step(1000 * time.Hour)
	require.NoError(t, f.EnforceRetention(ctx))

	logged := out.String()
	assert.Contains(t, logged, "files retention", "the run that deleted something says so")
	for _, secret := range secrets {
		assert.NotContains(t, logged, secret)
	}
}

// syncBuffer is a buffer that more than one goroutine can write to.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.String()
}
