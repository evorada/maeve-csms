// SPDX-License-Identifier: Apache-2.0

package files_test

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thoughtworks/maeve-csms/manager/files"
	"github.com/thoughtworks/maeve-csms/manager/store"
)

const exportRetention = 720 * time.Hour

// withExports sets how long an export is kept.
func withExports(retention time.Duration) fixtureOption {
	return withConfig(func(cfg *files.Config) { cfg.Retention.Export = retention })
}

func managedExport() files.ManagedFile {
	requestedBy := "svc:provisioner"
	return files.ManagedFile{
		OrgId:       orgC1,
		Kind:        store.FileKindExport,
		FileName:    "cpms-export-1.zip",
		ContentType: "application/zip",
		Metadata:    []byte(`{"job_id":"1","masked":true}`),
		CreatedBy:   &requestedBy,
	}
}

func writes(parts ...string) func(ctx context.Context, w io.Writer) error {
	return func(_ context.Context, w io.Writer) error {
		for _, part := range parts {
			if _, err := io.WriteString(w, part); err != nil {
				return err
			}
		}
		return nil
	}
}

// filesOf returns the records of the files of the org.
func (f *serviceFixture) filesOf(t testing.TB, orgId string) []*store.FileRecord {
	t.Helper()
	records, next, err := f.engine.ListFiles(context.Background(), store.FileFilter{OrgIds: []string{orgId}})
	require.NoError(t, err)
	require.Empty(t, next)
	return records
}

func TestWriteManagedFile(t *testing.T) {
	ctx := context.Background()

	t.Run("the content is stored and the file is available with what is known about it", func(t *testing.T) {
		f := newFixture(t, withExports(exportRetention))
		const content = "PK-first-part,second-part"

		record, err := f.WriteManagedFile(ctx, managedExport(), writes("PK-first-part,", "second-part"))
		require.NoError(t, err)

		assert.Equal(t, store.FileStatusAvailable, record.Status)
		assert.Equal(t, orgC1, record.OrgId)
		assert.Equal(t, store.FileKindExport, record.Kind)
		assert.Equal(t, "cpms-export-1.zip", record.FileName)
		assert.Equal(t, ptr("application/zip"), record.ContentType)
		assert.Equal(t, ptr(int64(len(content))), record.SizeBytes)
		assert.Equal(t, ptr(sha256Hex(content)), record.Sha256)
		assert.Equal(t, ptr("svc:provisioner"), record.CreatedBy)
		assert.JSONEq(t, `{"job_id":"1","masked":true}`, string(record.Metadata))
		assert.Equal(t, ptr(serviceStart), record.UploadedAt)
		assert.Equal(t, ptr(serviceStart.Add(exportRetention)), record.ExpiresAt, "kept as long as an export is kept")
		assert.Nil(t, record.StationKey)
		assert.Nil(t, record.UploadProtocol)

		// the record of the store is the one that was returned
		stored := f.file(t, record.Id)
		assert.Equal(t, record.Status, stored.Status)
		assert.Equal(t, record.Sha256, stored.Sha256)
		assert.Equal(t, record.ExpiresAt, stored.ExpiresAt)

		// the content is under the key of the file, in the place of its org and its kind
		assert.Equal(t, []string{record.ObjectKey}, f.objects.Keys())
		assert.True(t, strings.HasPrefix(record.ObjectKey, orgC1+"/export/"), record.ObjectKey)
		body, info, err := f.objects.Get(ctx, record.ObjectKey, 0, -1)
		require.NoError(t, err)
		defer func() { _ = body.Close() }()
		got, err := io.ReadAll(body)
		require.NoError(t, err)
		assert.Equal(t, content, string(got))
		assert.Equal(t, int64(len(content)), info.Size)
	})

	t.Run("the file can be downloaded by its org, and by no other", func(t *testing.T) {
		f := newFixture(t, withExports(exportRetention))
		record, err := f.WriteManagedFile(ctx, managedExport(), writes("content"))
		require.NoError(t, err)

		downloadURL, err := f.DownloadURL(ctx, record, files.DownloadOptions{TTL: time.Hour, ForOrgId: orgC1})
		require.NoError(t, err)
		assert.Equal(t, record.Id, tokenOf(t, downloadURL, files.PurposeDownload, serviceStart))

		// not the org above it, not the org below it, not the one next to it: an export is
		// not inherited as firmware is
		for _, orgId := range []string{orgP, orgG, orgC2, orgX, orgNone} {
			_, err := f.DownloadURL(ctx, record, files.DownloadOptions{TTL: time.Hour, ForOrgId: orgId})
			assert.ErrorIs(t, err, files.ErrFileNotUsable, orgId)
		}
		// and never over FTP
		_, err = f.DownloadURL(ctx, record, files.DownloadOptions{TTL: time.Hour, ForOrgId: orgC1, Protocol: store.TransferProtocolFTP})
		require.Error(t, err)
	})

	t.Run("the retention deletes it when its time is over", func(t *testing.T) {
		f := newFixture(t, withExports(exportRetention))
		record, err := f.WriteManagedFile(ctx, managedExport(), writes("content"))
		require.NoError(t, err)

		f.clock.SetTime(serviceStart.Add(exportRetention - time.Minute))
		require.NoError(t, f.EnforceRetention(ctx))
		assert.Equal(t, store.FileStatusAvailable, f.file(t, record.Id).Status)
		assert.Len(t, f.objects.Keys(), 1)

		f.clock.SetTime(serviceStart.Add(exportRetention + time.Minute))
		require.NoError(t, f.EnforceRetention(ctx))
		assert.Equal(t, store.FileStatusDeleted, f.file(t, record.Id).Status)
		assert.Empty(t, f.objects.Keys())
	})

	t.Run("a kind that is kept without an end has no expiry", func(t *testing.T) {
		f := newFixture(t, withExports(0))
		record, err := f.WriteManagedFile(ctx, managedExport(), writes("content"))
		require.NoError(t, err)
		assert.Nil(t, record.ExpiresAt)
	})

	t.Run("the content goes to the object store while it is written", func(t *testing.T) {
		// the writer waits after its first part until the object store has read it: with
		// the content held back until the writer is done, neither would go on
		firstRead := make(chan struct{})
		f := newFixture(t, withExports(exportRetention), withObjects(func(memory *files.MemoryObjectStore) files.ObjectStore {
			return &readNotifyingStore{ObjectStore: memory, firstRead: firstRead}
		}))

		done := make(chan error, 1)
		go func() {
			_, err := f.WriteManagedFile(ctx, managedExport(), func(_ context.Context, w io.Writer) error {
				if _, err := io.WriteString(w, "first,"); err != nil {
					return err
				}
				select {
				case <-firstRead:
				case <-time.After(10 * time.Second):
					return errors.New("the object store did not read the first part while the second was not written")
				}
				_, err := io.WriteString(w, "second")
				return err
			})
			done <- err
		}()
		select {
		case err := <-done:
			require.NoError(t, err)
		case <-time.After(30 * time.Second):
			t.Fatal("the file was not written")
		}
		files := f.filesOf(t, orgC1)
		require.Len(t, files, 1)
		assert.Equal(t, ptr(sha256Hex("first,second")), files[0].Sha256)
	})
}

// readNotifyingStore closes firstRead when Put has read the first bytes of the content.
type readNotifyingStore struct {
	files.ObjectStore
	firstRead chan struct{}
}

func (s *readNotifyingStore) Put(ctx context.Context, key string, r io.Reader, size int64, contentType string) (files.ObjectInfo, error) {
	first := make([]byte, 6)
	if _, err := io.ReadFull(r, first); err != nil {
		return files.ObjectInfo{}, err
	}
	close(s.firstRead)
	return s.ObjectStore.Put(ctx, key, io.MultiReader(strings.NewReader(string(first)), r), size, contentType)
}

// failingPuts is an object store that gives up after it has read some of the content.
type failingPuts struct {
	files.ObjectStore
	err error
}

func (s *failingPuts) Put(_ context.Context, _ string, r io.Reader, _ int64, _ string) (files.ObjectInfo, error) {
	_, _ = io.ReadFull(r, make([]byte, 4))
	return files.ObjectInfo{}, s.err
}

func TestWriteManagedFileLeavesNothingOfAFileThatFailed(t *testing.T) {
	ctx := context.Background()

	// assertFailed checks that the one file of the org is failed and has no content
	assertFailed := func(t *testing.T, f *serviceFixture) {
		t.Helper()
		records := f.filesOf(t, orgC1)
		require.Len(t, records, 1)
		assert.Equal(t, store.FileStatusFailed, records[0].Status)
		assert.Nil(t, records[0].SizeBytes)
		assert.Nil(t, records[0].Sha256)
		assert.Equal(t, ptr(serviceStart.Add(48*time.Hour)), records[0].ExpiresAt, "the retention still deletes its record")
		assert.Empty(t, f.objects.Keys())
	}

	t.Run("when the writer fails", func(t *testing.T) {
		f := newFixture(t, withExports(exportRetention))
		broken := errors.New("the database is gone")
		record, err := f.WriteManagedFile(ctx, managedExport(), func(_ context.Context, w io.Writer) error {
			if _, err := io.WriteString(w, "half of"); err != nil {
				return err
			}
			return broken
		})
		require.ErrorIs(t, err, broken)
		assert.Nil(t, record)
		assertFailed(t, f)
	})

	t.Run("when the writer panics", func(t *testing.T) {
		f := newFixture(t, withExports(exportRetention))
		record, err := f.WriteManagedFile(ctx, managedExport(), func(_ context.Context, w io.Writer) error {
			_, _ = io.WriteString(w, "half of")
			panic("no")
		})
		require.ErrorContains(t, err, "panicked")
		assert.Nil(t, record)
		assertFailed(t, f)
	})

	t.Run("when nothing is written", func(t *testing.T) {
		f := newFixture(t, withExports(exportRetention))
		_, err := f.WriteManagedFile(ctx, managedExport(), writes())
		require.ErrorIs(t, err, files.ErrEmptyUpload)
		assertFailed(t, f)
	})

	t.Run("when the object store fails, and the writer is told", func(t *testing.T) {
		down := errors.New("the object store is down")
		f := newFixture(t, withExports(exportRetention), withObjects(func(memory *files.MemoryObjectStore) files.ObjectStore {
			return &failingPuts{ObjectStore: memory, err: down}
		}))
		var writeErr error
		_, err := f.WriteManagedFile(ctx, managedExport(), func(_ context.Context, w io.Writer) error {
			// more than the object store reads before it gives up
			for range 1000 {
				if _, writeErr = io.WriteString(w, "a part of the content,"); writeErr != nil {
					return writeErr
				}
			}
			return nil
		})
		require.ErrorIs(t, err, down)
		require.ErrorIs(t, writeErr, down, "the writer does not go on writing for nobody")
		assertFailed(t, f)
	})

	t.Run("when the context ends while the content is written", func(t *testing.T) {
		f := newFixture(t, withExports(exportRetention))
		cancelled, cancel := context.WithCancel(ctx)
		defer cancel()
		_, err := f.WriteManagedFile(cancelled, managedExport(), func(ctx context.Context, w io.Writer) error {
			if _, err := io.WriteString(w, "half of"); err != nil {
				return err
			}
			cancel()
			<-ctx.Done()
			return ctx.Err()
		})
		require.ErrorIs(t, err, context.Canceled)
		assertFailed(t, f)
	})

	t.Run("when the file is deleted while it is written", func(t *testing.T) {
		f := newFixture(t, withExports(exportRetention))
		_, err := f.WriteManagedFile(ctx, managedExport(), func(_ context.Context, w io.Writer) error {
			if _, err := io.WriteString(w, "content"); err != nil {
				return err
			}
			records := f.filesOf(t, orgC1)
			require.Len(t, records, 1)
			return f.Delete(ctx, records[0].Id)
		})
		require.ErrorIs(t, err, files.ErrUploadNotAccepted)
		records := f.filesOf(t, orgC1)
		require.Len(t, records, 1)
		assert.Equal(t, store.FileStatusDeleted, records[0].Status)
		assert.Empty(t, f.objects.Keys())
	})
}

func TestWriteManagedFileRefuses(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t, withExports(exportRetention))
	called := false
	write := func(context.Context, io.Writer) error {
		called = true
		return nil
	}

	for name, tc := range map[string]struct {
		change func(in *files.ManagedFile)
		want   error
	}{
		"a kind that an operator uploads":      {func(in *files.ManagedFile) { in.Kind = store.FileKindFirmware }, files.ErrInvalidFile},
		"a kind that a charge station uploads": {func(in *files.ManagedFile) { in.Kind = store.FileKindLog }, files.ErrInvalidFile},
		"a kind that is none":                  {func(in *files.ManagedFile) { in.Kind = "report" }, files.ErrUnknownKind},
		"no kind":                              {func(in *files.ManagedFile) { in.Kind = "" }, files.ErrUnknownKind},
		"an org that is no UUID":               {func(in *files.ManagedFile) { in.OrgId = "tenant-a" }, files.ErrInvalidFile},
		"no org":                               {func(in *files.ManagedFile) { in.OrgId = "" }, files.ErrInvalidFile},
		"no file name":                         {func(in *files.ManagedFile) { in.FileName = "" }, files.ErrInvalidFile},
		"a content type with a NUL":            {func(in *files.ManagedFile) { in.ContentType = "application/\x00zip" }, files.ErrInvalidFile},
		"a content type that is too long":      {func(in *files.ManagedFile) { in.ContentType = strings.Repeat("x", store.MaxFileContentTypeLength+1) }, files.ErrInvalidFile},
		"metadata that is no object":           {func(in *files.ManagedFile) { in.Metadata = []byte(`[1]`) }, files.ErrInvalidFile},
	} {
		in := managedExport()
		tc.change(&in)
		record, err := f.WriteManagedFile(ctx, in, write)
		require.ErrorIs(t, err, tc.want, name)
		assert.Nil(t, record, name)
	}
	_, err := f.WriteManagedFile(ctx, managedExport(), nil)
	require.ErrorIs(t, err, files.ErrInvalidFile)

	assert.False(t, called, "nothing is written for a file that is refused")
	for _, orgId := range []string{orgC1, orgP} {
		assert.Empty(t, f.filesOf(t, orgId))
	}
	assert.Empty(t, f.objects.Keys())
}

func ptr[T any](v T) *T { return &v }
