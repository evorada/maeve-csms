// SPDX-License-Identifier: Apache-2.0

//go:build integration

package files_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thoughtworks/maeve-csms/manager/files"
	"github.com/thoughtworks/maeve-csms/manager/store"
)

// A file that the manager writes itself goes to the object store in parts while it is
// written: its size is not known before, and it is never all in memory.
func TestManagedFileOnMinio(t *testing.T) {
	ctx := context.Background()
	objects := newMinioObjectStore(t)
	prefix := runPrefix(t)
	f := newFixture(t, func(cfg *files.Config, store *files.ObjectStore) {
		cfg.KeyPrefix = prefix
		cfg.Retention.Export = exportRetention
		*store = objects
	})
	// more than one part of an upload in parts
	content, sum := randomContent(t, 12<<20)
	const chunk = 256 << 10

	t.Run("is stored in parts and downloaded by its org", func(t *testing.T) {
		record, err := f.WriteManagedFile(ctx, managedExport(), func(_ context.Context, w io.Writer) error {
			for start := 0; start < len(content); start += chunk {
				if _, err := w.Write(content[start:min(start+chunk, len(content))]); err != nil {
					return err
				}
			}
			return nil
		})
		require.NoError(t, err)
		assert.Equal(t, store.FileStatusAvailable, record.Status)
		assert.Equal(t, int64(len(content)), *record.SizeBytes)
		assert.Equal(t, sum, *record.Sha256)
		require.True(t, strings.HasPrefix(record.ObjectKey, prefix+orgC1+"/export/"), record.ObjectKey)

		info, err := objects.Stat(ctx, record.ObjectKey)
		require.NoError(t, err)
		assert.Equal(t, int64(len(content)), info.Size)
		assert.Empty(t, incompleteUploads(t, prefix))

		downloadURL, err := f.DownloadURL(ctx, record, files.DownloadOptions{ForOrgId: orgC1, TTL: time.Minute})
		require.NoError(t, err)
		require.Contains(t, downloadURL, "X-Amz-Signature", "a URL of the object store")
		response, err := (&http.Client{Timeout: time.Minute}).Get(downloadURL)
		require.NoError(t, err)
		defer func() { _ = response.Body.Close() }()
		require.Equal(t, http.StatusOK, response.StatusCode)
		hash := sha256.New()
		_, err = io.Copy(hash, response.Body)
		require.NoError(t, err)
		assert.Equal(t, sum, hex.EncodeToString(hash.Sum(nil)))

		require.NoError(t, f.Delete(ctx, record.Id))
		_, err = objects.Stat(ctx, record.ObjectKey)
		require.ErrorIs(t, err, files.ErrObjectNotFound)
	})

	t.Run("leaves nothing in the object store when the writer fails after some parts", func(t *testing.T) {
		broken := errors.New("the database is gone")
		in := managedExport()
		in.OrgId = orgC2
		_, err := f.WriteManagedFile(ctx, in, func(_ context.Context, w io.Writer) error {
			for start := 0; start < 8<<20; start += chunk {
				if _, err := w.Write(content[start : start+chunk]); err != nil {
					return err
				}
			}
			return broken
		})
		require.ErrorIs(t, err, broken)

		records := f.filesOf(t, orgC2)
		require.Len(t, records, 1)
		assert.Equal(t, store.FileStatusFailed, records[0].Status)
		_, err = objects.Stat(ctx, records[0].ObjectKey)
		require.ErrorIs(t, err, files.ErrObjectNotFound)
		assert.Empty(t, incompleteUploads(t, prefix), "the parts that were sent are gone too")
	})

	t.Run("leaves nothing in the object store when the context ends after some parts", func(t *testing.T) {
		cancelled, cancel := context.WithCancel(ctx)
		defer cancel()
		in := managedExport()
		in.OrgId = orgX
		_, err := f.WriteManagedFile(cancelled, in, func(ctx context.Context, w io.Writer) error {
			for start := 0; start < 8<<20; start += chunk {
				if _, err := w.Write(content[start : start+chunk]); err != nil {
					return err
				}
			}
			cancel()
			<-ctx.Done()
			return ctx.Err()
		})
		require.ErrorIs(t, err, context.Canceled)

		records := f.filesOf(t, orgX)
		require.Len(t, records, 1)
		assert.Equal(t, store.FileStatusFailed, records[0].Status)
		_, err = objects.Stat(ctx, records[0].ObjectKey)
		require.ErrorIs(t, err, files.ErrObjectNotFound)
		assert.Empty(t, incompleteUploads(t, prefix))
	})
}
