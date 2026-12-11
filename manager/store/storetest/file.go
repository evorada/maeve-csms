// SPDX-License-Identifier: Apache-2.0

package storetest

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thoughtworks/maeve-csms/manager/store"
)

// The orgs of the file store tests: a parent, an org below it and an org that has nothing
// to do with either. The store knows nothing about which org is above which: the filter of
// a list says it.
const (
	fileOrgParent = "0193b2c7-0000-7000-8000-0000000000a1"
	fileOrgChild  = "0193b2c7-0000-7000-8000-0000000000b2"
	fileOrgOther  = "0193b2c7-0000-7000-8000-0000000000c3"

	fileCommandA = "0193b2c7-0000-7000-8000-00000000c0a1"
	fileCommandB = "0193b2c7-0000-7000-8000-00000000c0b2"
	fileUnknown  = "0193b2c7-0000-7000-8000-0000000000ff"
)

// fileDay is the day of the file store tests.
var fileDay = time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)

// fileSeq numbers the files and the credentials of a test run, so that every one of them
// has an object key and a user name of its own.
var fileSeq atomic.Int64

// testFile returns a pending file of the org that is not stored yet.
func testFile(orgId string, kind store.FileKind) *store.FileRecord {
	n := fileSeq.Add(1)
	return &store.FileRecord{
		OrgId:     orgId,
		Kind:      kind,
		Status:    store.FileStatusPending,
		ObjectKey: fmt.Sprintf("%s/%s/2026/12/file-%d/content.bin", orgId, kind, n),
		FileName:  fmt.Sprintf("content-%d.bin", n),
	}
}

func createFile(t *testing.T, s store.Engine, f *store.FileRecord) *store.FileRecord {
	t.Helper()
	require.NoError(t, s.CreateFile(context.Background(), f))
	return f
}

func getFile(t *testing.T, s store.Engine, id string) *store.FileRecord {
	t.Helper()
	f, err := s.GetFile(context.Background(), id)
	require.NoError(t, err)
	require.NotNil(t, f)
	return f
}

// assertSameFile compares two records: the metadata as JSON, because a store may give the
// object back with another layout, and everything else exactly.
func assertSameFile(t *testing.T, want, got *store.FileRecord, msgAndArgs ...any) {
	t.Helper()
	require.NotNil(t, got, msgAndArgs...)
	assert.JSONEq(t, string(want.Metadata), string(got.Metadata), msgAndArgs...)
	w, g := *want, *got
	w.Metadata, g.Metadata = nil, nil
	assert.Equal(t, w, g, msgAndArgs...)
}

func fileIds(files []*store.FileRecord) []string {
	ids := make([]string, len(files))
	for i, f := range files {
		ids[i] = f.Id
	}
	return ids
}

func listFiles(t *testing.T, s store.Engine, filter store.FileFilter) []*store.FileRecord {
	t.Helper()
	files, next, err := s.ListFiles(context.Background(), filter)
	require.NoError(t, err)
	require.Empty(t, next, "the test expects one page")
	return files
}

// testFileCredential returns an upload credential for the file that is not stored yet.
func testFileCredential(f *store.FileRecord, purpose store.FileCredentialPurpose, commandId *string) *store.FileCredential {
	n := fileSeq.Add(1)
	return &store.FileCredential{
		FileId:     f.Id,
		OrgId:      f.OrgId,
		CommandId:  commandId,
		Purpose:    purpose,
		Protocol:   store.TransferProtocolFTPS,
		Username:   fmt.Sprintf("u%011d", n),
		SecretHash: ptr(strings.Repeat("ab", 32)),
		ExpiresAt:  fileDay.Add(time.Hour),
	}
}

func createFileCredential(t *testing.T, s store.Engine, c *store.FileCredential) *store.FileCredential {
	t.Helper()
	require.NoError(t, s.CreateFileCredential(context.Background(), c))
	return c
}

func getFileCredential(t *testing.T, s store.Engine, username string) *store.FileCredential {
	t.Helper()
	c, err := s.GetFileCredentialByUsername(context.Background(), username)
	require.NoError(t, err)
	require.NotNil(t, c)
	return c
}

// TestFileStore is the contract of store.FileStore, which every backend that keeps file
// records passes.
func TestFileStore(t *testing.T, newStore func(t *testing.T) store.Engine) {
	ctx := context.Background()

	t.Run("file round trip", func(t *testing.T) {
		s := newStore(t)
		before := time.Now().Add(-time.Minute)

		f := testFile(strings.ToUpper(fileOrgParent), store.FileKindFirmware)
		f.ContentType = ptr("application/octet-stream")
		f.SizeBytes = ptr(int64(1 << 33))
		f.Sha256 = ptr(strings.Repeat("0f", 32))
		f.Metadata = []byte(`{"version": "1.4.2", "nested": {"a": [1, 2]}}`)
		f.CreatedBy = ptr("user-1")
		f.Jti = ptr("jti-1")
		createFile(t, s, f)

		assertUUIDv7(t, f.Id)
		assert.Equal(t, fileOrgParent, f.OrgId, "canonical form")
		assert.Equal(t, store.FileKindFirmware, f.Kind)
		assert.Equal(t, store.FileStatusPending, f.Status)
		assert.JSONEq(t, `{"version": "1.4.2", "nested": {"a": [1, 2]}}`, string(f.Metadata))
		assert.True(t, f.CreatedAt.After(before), "the time of the store")
		assert.Equal(t, time.UTC, f.CreatedAt.Location())
		assert.Nil(t, f.StationKey)
		assert.Nil(t, f.CommandId)
		assert.Nil(t, f.UploadProtocol)
		assert.Nil(t, f.UploadedAt)
		assert.Nil(t, f.ExpiresAt)
		assert.Nil(t, f.DeletedAt)

		assertSameFile(t, f, getFile(t, s, f.Id))
		assertSameFile(t, f, getFile(t, s, strings.ToUpper(f.Id)), "an id is a UUID in any case")
	})

	t.Run("a station upload keeps its station, its command and its times", func(t *testing.T) {
		s := newStore(t)
		madrid := time.FixedZone("CET", 3600)
		createdAt := time.Date(2026, 12, 1, 10, 0, 0, 123456789, madrid)

		f := testFile(fileOrgChild, store.FileKindDiagnostics)
		f.Id = "0193B2C7-0000-7000-8000-0000000F11E1"
		f.StationKey = ptr("cs001")
		f.CommandId = ptr(strings.ToUpper(fileCommandA))
		f.UploadProtocol = ptr(store.TransferProtocolFTP)
		f.CreatedAt = createdAt
		f.ExpiresAt = ptr(createdAt.Add(48 * time.Hour))
		createFile(t, s, f)

		assert.Equal(t, "0193b2c7-0000-7000-8000-0000000f11e1", f.Id, "canonical form")
		assert.Equal(t, ptr(fileCommandA), f.CommandId, "canonical form")
		assert.Equal(t, ptr("cs001"), f.StationKey)
		assert.Equal(t, ptr(store.TransferProtocolFTP), f.UploadProtocol)
		assert.JSONEq(t, `{}`, string(f.Metadata), "a file without metadata has an empty object")
		// UTC, to the microsecond
		assert.Equal(t, time.Date(2026, 12, 1, 9, 0, 0, 123456000, time.UTC), f.CreatedAt)
		assert.Equal(t, ptr(time.Date(2026, 12, 3, 9, 0, 0, 123456000, time.UTC)), f.ExpiresAt)
		assertSameFile(t, f, getFile(t, s, f.Id))
	})

	t.Run("a file that does not exist is not found", func(t *testing.T) {
		s := newStore(t)
		createFile(t, s, testFile(fileOrgParent, store.FileKindFirmware))

		for _, id := range []string{fileUnknown, "", "not-a-uuid", "../" + fileUnknown} {
			f, err := s.GetFile(ctx, id)
			assert.ErrorIs(t, err, store.ErrNotFound, "id %q", id)
			assert.Nil(t, f, "id %q", id)
		}
	})

	t.Run("an id and an object key belong to one file", func(t *testing.T) {
		s := newStore(t)
		first := createFile(t, s, testFile(fileOrgParent, store.FileKindFirmware))

		sameId := testFile(fileOrgOther, store.FileKindLog)
		sameId.Id = strings.ToUpper(first.Id)
		assert.ErrorIs(t, s.CreateFile(ctx, sameId), store.ErrAlreadyExists)

		sameKey := testFile(fileOrgOther, store.FileKindLog)
		sameKey.ObjectKey = first.ObjectKey
		assert.ErrorIs(t, s.CreateFile(ctx, sameKey), store.ErrAlreadyExists)

		// nothing of the first file changed, and nothing else was stored
		assertSameFile(t, first, getFile(t, s, first.Id))
		assert.Equal(t, []string{first.Id}, fileIds(listFiles(t, s, store.FileFilter{OrgIds: []string{fileOrgParent, fileOrgOther}})))
	})

	t.Run("a record that cannot be kept is refused", func(t *testing.T) {
		s := newStore(t)
		for name, change := range map[string]func(f *store.FileRecord){
			"id":                   func(f *store.FileRecord) { f.Id = "not-a-uuid" },
			"org":                  func(f *store.FileRecord) { f.OrgId = "" },
			"org not a UUID":       func(f *store.FileRecord) { f.OrgId = "org001" },
			"kind":                 func(f *store.FileRecord) { f.Kind = "export" },
			"no kind":              func(f *store.FileRecord) { f.Kind = "" },
			"status":               func(f *store.FileRecord) { f.Status = "uploading" },
			"no object key":        func(f *store.FileRecord) { f.ObjectKey = "" },
			"long object key":      func(f *store.FileRecord) { f.ObjectKey = strings.Repeat("k", store.MaxFileObjectKeyLength+1) },
			"object key with NUL":  func(f *store.FileRecord) { f.ObjectKey = "a\x00b" },
			"no file name":         func(f *store.FileRecord) { f.FileName = "" },
			"long file name":       func(f *store.FileRecord) { f.FileName = strings.Repeat("n", store.MaxFileNameLength+1) },
			"file name not UTF-8":  func(f *store.FileRecord) { f.FileName = "a\xffb" },
			"negative size":        func(f *store.FileRecord) { f.SizeBytes = ptr(int64(-1)) },
			"short hash":           func(f *store.FileRecord) { f.Sha256 = ptr("abcd") },
			"hash in upper case":   func(f *store.FileRecord) { f.Sha256 = ptr(strings.Repeat("AB", 32)) },
			"protocol":             func(f *store.FileRecord) { f.UploadProtocol = ptr(store.TransferProtocol("sftp")) },
			"long station key":     func(f *store.FileRecord) { f.StationKey = ptr(strings.Repeat("s", store.MaxFileStationKeyLength+1)) },
			"empty station key":    func(f *store.FileRecord) { f.StationKey = ptr("") },
			"command not a UUID":   func(f *store.FileRecord) { f.CommandId = ptr("command-1") },
			"metadata not JSON":    func(f *store.FileRecord) { f.Metadata = []byte(`{"version":`) },
			"metadata an array":    func(f *store.FileRecord) { f.Metadata = []byte(`["1.4.2"]`) },
			"metadata null":        func(f *store.FileRecord) { f.Metadata = []byte(`null`) },
			"empty content type":   func(f *store.FileRecord) { f.ContentType = ptr("") },
			"created by with NUL":  func(f *store.FileRecord) { f.CreatedBy = ptr("a\x00b") },
			"jti that is too long": func(f *store.FileRecord) { f.Jti = ptr(strings.Repeat("j", store.MaxFileCreatedByLength+1)) },
		} {
			f := testFile(fileOrgParent, store.FileKindFirmware)
			change(f)
			err := s.CreateFile(ctx, f)
			var refused *store.FileError
			assert.ErrorAs(t, err, &refused, name)
		}
		assert.ErrorContains(t, s.CreateFile(ctx, nil), "is required")
		assert.Empty(t, listFiles(t, s, store.FileFilter{OrgIds: []string{fileOrgParent}}))
	})

	t.Run("an update writes what can change and nothing else", func(t *testing.T) {
		s := newStore(t)
		f := testFile(fileOrgChild, store.FileKindDiagnostics)
		f.StationKey = ptr("cs001")
		f.CommandId = ptr(fileCommandA)
		f.CreatedBy = ptr("user-1")
		f.Jti = ptr("jti-1")
		f.ExpiresAt = ptr(fileDay.Add(48 * time.Hour))
		createFile(t, s, f)
		created := *getFile(t, s, f.Id)

		uploadedAt := fileDay.Add(time.Minute).In(time.FixedZone("CET", 3600))
		change := *f
		change.Id = strings.ToUpper(f.Id)
		change.Status = store.FileStatusAvailable
		change.FileName = "diagnostics.tar.gz"
		change.ContentType = ptr("application/gzip")
		change.SizeBytes = ptr(int64(4096))
		change.Sha256 = ptr(strings.Repeat("c1", 32))
		change.Metadata = []byte(`{"lines": 12}`)
		change.UploadProtocol = ptr(store.TransferProtocolHTTPS)
		change.UploadedAt = &uploadedAt
		change.ExpiresAt = ptr(fileDay.Add(720 * time.Hour))
		// what says where the file belongs is not read from the record
		change.OrgId = fileOrgOther
		change.Kind = store.FileKindFirmware
		change.ObjectKey = fileOrgOther + "/firmware/elsewhere.bin"
		change.StationKey = ptr("cs999")
		change.CommandId = ptr(fileCommandB)
		change.CreatedBy = ptr("somebody-else")
		change.Jti = nil
		change.CreatedAt = fileDay.Add(-24 * time.Hour)
		require.NoError(t, s.UpdateFile(ctx, &change))

		want := created
		want.Status = store.FileStatusAvailable
		want.FileName = "diagnostics.tar.gz"
		want.ContentType = ptr("application/gzip")
		want.SizeBytes = ptr(int64(4096))
		want.Sha256 = ptr(strings.Repeat("c1", 32))
		want.Metadata = []byte(`{"lines": 12}`)
		want.UploadProtocol = ptr(store.TransferProtocolHTTPS)
		want.UploadedAt = ptr(fileDay.Add(time.Minute))
		want.ExpiresAt = ptr(fileDay.Add(720 * time.Hour))
		assertSameFile(t, &want, &change, "the stored record is written back")
		assertSameFile(t, &want, getFile(t, s, f.Id))

		// an optional value that is left out is cleared
		cleared := *getFile(t, s, f.Id)
		cleared.ContentType, cleared.ExpiresAt, cleared.Metadata = nil, nil, nil
		require.NoError(t, s.UpdateFile(ctx, &cleared))
		got := getFile(t, s, f.Id)
		assert.Nil(t, got.ContentType)
		assert.Nil(t, got.ExpiresAt)
		assert.JSONEq(t, `{}`, string(got.Metadata))
	})

	t.Run("an update of a file that does not exist is not found", func(t *testing.T) {
		s := newStore(t)
		for _, id := range []string{fileUnknown, "", "not-a-uuid"} {
			f := testFile(fileOrgParent, store.FileKindFirmware)
			f.Id = id
			assert.ErrorIs(t, s.UpdateFile(ctx, f), store.ErrNotFound, "id %q", id)
		}
		assert.Error(t, s.UpdateFile(ctx, nil))
	})

	t.Run("an update that cannot be kept is refused", func(t *testing.T) {
		s := newStore(t)
		f := createFile(t, s, testFile(fileOrgParent, store.FileKindFirmware))
		stored := *getFile(t, s, f.Id)

		for name, change := range map[string]func(f *store.FileRecord){
			"status":        func(f *store.FileRecord) { f.Status = "uploading" },
			"no file name":  func(f *store.FileRecord) { f.FileName = "" },
			"negative size": func(f *store.FileRecord) { f.SizeBytes = ptr(int64(-1)) },
			"hash":          func(f *store.FileRecord) { f.Sha256 = ptr("xyz") },
			"metadata":      func(f *store.FileRecord) { f.Metadata = []byte(`7`) },
		} {
			changed := stored
			change(&changed)
			var refused *store.FileError
			assert.ErrorAs(t, s.UpdateFile(ctx, &changed), &refused, name)
		}
		assertSameFile(t, &stored, getFile(t, s, f.Id))
	})

	t.Run("a file only moves to a status that its status allows", func(t *testing.T) {
		s := newStore(t)
		statuses := []store.FileStatus{store.FileStatusPending, store.FileStatusAvailable, store.FileStatusFailed, store.FileStatusDeleted}
		allowed := map[store.FileStatus][]store.FileStatus{
			store.FileStatusPending:   statuses,
			store.FileStatusAvailable: {store.FileStatusAvailable, store.FileStatusDeleted},
			store.FileStatusFailed:    {store.FileStatusFailed, store.FileStatusDeleted},
			store.FileStatusDeleted:   {store.FileStatusDeleted},
		}
		for _, from := range statuses {
			for _, to := range statuses {
				f := testFile(fileOrgParent, store.FileKindLog)
				f.Status = from
				createFile(t, s, f)

				move := *f
				move.Status = to
				move.FileName = "moved"
				err := s.UpdateFile(ctx, &move)

				stored := getFile(t, s, f.Id)
				if slices.Contains(allowed[from], to) {
					require.NoError(t, err, "%s to %s", from, to)
					assert.Equal(t, to, stored.Status, "%s to %s", from, to)
					assert.Equal(t, "moved", stored.FileName, "%s to %s", from, to)
				} else {
					assert.ErrorIs(t, err, store.ErrInvalidState, "%s to %s", from, to)
					assert.Equal(t, from, stored.Status, "%s to %s: nothing is written", from, to)
					assert.Equal(t, f.FileName, stored.FileName, "%s to %s: nothing is written", from, to)
				}
			}
		}
	})

	t.Run("of the writers that move a pending file at the same time one wins", func(t *testing.T) {
		s := newStore(t)
		const writers = 8
		for round := range 5 {
			f := createFile(t, s, testFile(fileOrgParent, store.FileKindDiagnostics))

			var wg sync.WaitGroup
			errs := make([]error, writers)
			targets := make([]store.FileStatus, writers)
			start := make(chan struct{})
			for i := range writers {
				targets[i] = store.FileStatusAvailable
				if i%2 == 1 {
					targets[i] = store.FileStatusFailed
				}
				wg.Add(1)
				go func() {
					defer wg.Done()
					move := *f
					move.Status = targets[i]
					move.FileName = fmt.Sprintf("writer-%d", i)
					<-start
					errs[i] = s.UpdateFile(ctx, &move)
				}()
			}
			close(start)
			wg.Wait()

			stored := getFile(t, s, f.Id)
			sameStatus := 0
			for i, err := range errs {
				switch {
				case err == nil:
					assert.Equal(t, stored.Status, targets[i], "round %d: a writer that was told it wrote has the status of the file", round)
					sameStatus++
				default:
					assert.ErrorIs(t, err, store.ErrInvalidState, "round %d", round)
				}
			}
			// the writers of the other status all lost; those of the winning status may
			// each have written, one after the other
			assert.GreaterOrEqual(t, sameStatus, 1, "round %d", round)
			assert.NotEqual(t, store.FileStatusPending, stored.Status, "round %d", round)
		}
	})

	t.Run("a list has the files of the owners, the newest first", func(t *testing.T) {
		s := newStore(t)
		add := func(orgId string, kind store.FileKind, minutes int, change func(f *store.FileRecord)) *store.FileRecord {
			f := testFile(orgId, kind)
			f.CreatedAt = fileDay.Add(time.Duration(minutes) * time.Minute)
			if change != nil {
				change(f)
			}
			return createFile(t, s, f)
		}
		parentFirmware := add(fileOrgParent, store.FileKindFirmware, 1, nil)
		parentLog := add(fileOrgParent, store.FileKindLog, 2, func(f *store.FileRecord) { f.StationKey = ptr("cs-parent") })
		childFirmware := add(fileOrgChild, store.FileKindFirmware, 3, func(f *store.FileRecord) { f.Status = store.FileStatusAvailable })
		childDiagnostics := add(fileOrgChild, store.FileKindDiagnostics, 4, func(f *store.FileRecord) { f.StationKey = ptr("cs001") })
		childLog := add(fileOrgChild, store.FileKindLog, 5, func(f *store.FileRecord) { f.StationKey = ptr("cs002") })
		otherFirmware := add(fileOrgOther, store.FileKindFirmware, 6, nil)

		list := func(filter store.FileFilter) []string {
			return fileIds(listFiles(t, s, filter))
		}
		child := []string{fileOrgChild}

		assert.Equal(t, []string{childLog.Id, childDiagnostics.Id, childFirmware.Id}, list(store.FileFilter{OrgIds: child}))
		assert.Equal(t, []string{childLog.Id, childDiagnostics.Id, childFirmware.Id}, list(store.FileFilter{OrgIds: []string{strings.ToUpper(fileOrgChild)}}),
			"an org id is a UUID in any case")
		assert.Equal(t, []string{childLog.Id, childDiagnostics.Id, childFirmware.Id, parentLog.Id, parentFirmware.Id},
			list(store.FileFilter{OrgIds: []string{fileOrgChild, fileOrgParent}}))
		assert.Equal(t, []string{otherFirmware.Id}, list(store.FileFilter{OrgIds: []string{fileOrgOther}}))
		assert.Empty(t, list(store.FileFilter{OrgIds: []string{fileUnknown}}))

		// the filters narrow the list
		assert.Equal(t, []string{childFirmware.Id}, list(store.FileFilter{OrgIds: child, Kind: ptr(store.FileKindFirmware)}))
		assert.Equal(t, []string{childFirmware.Id}, list(store.FileFilter{OrgIds: child, Status: ptr(store.FileStatusAvailable)}))
		assert.Equal(t, []string{childLog.Id, childDiagnostics.Id}, list(store.FileFilter{OrgIds: child, Status: ptr(store.FileStatusPending)}))
		assert.Equal(t, []string{childDiagnostics.Id}, list(store.FileFilter{OrgIds: child, StationKey: ptr("cs001")}))
		assert.Empty(t, list(store.FileFilter{OrgIds: child, StationKey: ptr("cs-parent")}))
		assert.Empty(t, list(store.FileFilter{OrgIds: child, Kind: ptr(store.FileKindLog), StationKey: ptr("cs001")}))

		// no org lists nothing, whatever else the filter says
		assert.Empty(t, list(store.FileFilter{}))
		assert.Empty(t, list(store.FileFilter{Kind: ptr(store.FileKindFirmware)}))
		assert.Empty(t, list(store.FileFilter{OrgIds: []string{}, InheritedFromOrgIds: []string{}}))

		// an org id that is not a UUID is an error, not an org without files
		for _, filter := range []store.FileFilter{
			{OrgIds: []string{"org001"}},
			{OrgIds: child, InheritedFromOrgIds: []string{"*"}},
		} {
			_, _, err := s.ListFiles(ctx, filter)
			assert.Error(t, err)
		}
	})

	t.Run("of the orgs above the caller a list has the firmware and nothing else", func(t *testing.T) {
		s := newStore(t)
		add := func(orgId string, kind store.FileKind, minutes int) *store.FileRecord {
			f := testFile(orgId, kind)
			f.CreatedAt = fileDay.Add(time.Duration(minutes) * time.Minute)
			f.StationKey = ptr("cs001")
			return createFile(t, s, f)
		}
		parentFirmware := add(fileOrgParent, store.FileKindFirmware, 1)
		add(fileOrgParent, store.FileKindDiagnostics, 2)
		add(fileOrgParent, store.FileKindLog, 3)
		childFirmware := add(fileOrgChild, store.FileKindFirmware, 4)
		childLog := add(fileOrgChild, store.FileKindLog, 5)
		add(fileOrgOther, store.FileKindFirmware, 6)
		add(fileOrgOther, store.FileKindLog, 7)

		list := func(filter store.FileFilter) []string {
			return fileIds(listFiles(t, s, filter))
		}
		child, parent := []string{fileOrgChild}, []string{fileOrgParent}

		assert.Equal(t, []string{childLog.Id, childFirmware.Id, parentFirmware.Id},
			list(store.FileFilter{OrgIds: child, InheritedFromOrgIds: parent}))
		assert.Equal(t, []string{parentFirmware.Id}, list(store.FileFilter{InheritedFromOrgIds: parent}),
			"without an owner of its own the caller still has the firmware of the orgs above it")
		assert.Equal(t, []string{childFirmware.Id, parentFirmware.Id},
			list(store.FileFilter{OrgIds: child, InheritedFromOrgIds: parent, Kind: ptr(store.FileKindFirmware)}))

		// asking for another kind never opens the files of the orgs above
		for _, kind := range []store.FileKind{store.FileKindDiagnostics, store.FileKindLog} {
			assert.Empty(t, list(store.FileFilter{InheritedFromOrgIds: parent, Kind: ptr(kind)}), string(kind))
		}
		assert.Equal(t, []string{childLog.Id},
			list(store.FileFilter{OrgIds: child, InheritedFromOrgIds: parent, Kind: ptr(store.FileKindLog)}))
		assert.Equal(t, []string{childLog.Id, childFirmware.Id, parentFirmware.Id},
			list(store.FileFilter{OrgIds: child, InheritedFromOrgIds: parent, StationKey: ptr("cs001")}))

		// the list says nothing about the other direction: the parent does not get the
		// files of the child unless the caller names the child as an owner
		assert.Equal(t, []string{parentFirmware.Id}, list(store.FileFilter{OrgIds: parent, Kind: ptr(store.FileKindFirmware)}))
	})

	t.Run("a list is paged by the time and the id", func(t *testing.T) {
		s := newStore(t)
		var want []string
		// two files share each time: the id decides between them, the last first
		for i := range 7 {
			f := testFile(fileOrgParent, store.FileKindFirmware)
			f.Id = fmt.Sprintf("0193b2c7-0000-7000-8000-0000000000%02x", i)
			f.CreatedAt = fileDay.Add(time.Duration(i/2) * time.Second)
			createFile(t, s, f)
			want = append([]string{f.Id}, want...)
		}
		// a file of another org between them does not show up on any page
		between := testFile(fileOrgOther, store.FileKindFirmware)
		between.CreatedAt = fileDay.Add(time.Second)
		createFile(t, s, between)

		filter := store.FileFilter{OrgIds: []string{fileOrgParent}, Page: store.PageRequest{Limit: 3}}
		var got []string
		pages := 0
		for {
			files, next, err := s.ListFiles(ctx, filter)
			require.NoError(t, err)
			got = append(got, fileIds(files)...)
			pages++
			if next == "" {
				break
			}
			require.Len(t, files, 3)
			require.Less(t, pages, 10)
			filter.Page.Cursor = next
		}
		assert.Equal(t, want, got)
		assert.Equal(t, 3, pages)

		// a page that ends with the last file has no next page
		files, next, err := s.ListFiles(ctx, store.FileFilter{OrgIds: []string{fileOrgParent}, Page: store.PageRequest{Limit: 7}})
		require.NoError(t, err)
		assert.Len(t, files, 7)
		assert.Empty(t, next)

		_, _, err = s.ListFiles(ctx, store.FileFilter{OrgIds: []string{fileOrgParent}, Page: store.PageRequest{Cursor: "not a cursor"}})
		assert.ErrorIs(t, err, store.ErrInvalidCursor)
	})

	t.Run("the expired files are those that are not deleted and whose time has come", func(t *testing.T) {
		s := newStore(t)
		add := func(orgId string, status store.FileStatus, expiresAt *time.Time) *store.FileRecord {
			f := testFile(orgId, store.FileKindDiagnostics)
			f.Status = status
			f.ExpiresAt = expiresAt
			return createFile(t, s, f)
		}
		at := func(minutes int) *time.Time { return ptr(fileDay.Add(time.Duration(minutes) * time.Minute)) }

		second := add(fileOrgParent, store.FileStatusPending, at(-10))
		first := add(fileOrgOther, store.FileStatusAvailable, at(-30))
		third := add(fileOrgChild, store.FileStatusFailed, at(0)) // expires now
		add(fileOrgParent, store.FileStatusDeleted, at(-60))      // deleted already
		add(fileOrgParent, store.FileStatusAvailable, at(1))      // not yet
		add(fileOrgParent, store.FileStatusAvailable, nil)        // kept until it is deleted

		expired, err := s.ListExpiredFiles(ctx, fileDay, 500)
		require.NoError(t, err)
		assert.Equal(t, []string{first.Id, second.Id, third.Id}, fileIds(expired), "of every org, the one that expired first first")

		expired, err = s.ListExpiredFiles(ctx, fileDay, 2)
		require.NoError(t, err)
		assert.Equal(t, []string{first.Id, second.Id}, fileIds(expired))

		// a limit that is not positive is one file, not every file
		expired, err = s.ListExpiredFiles(ctx, fileDay, 0)
		require.NoError(t, err)
		assert.Equal(t, []string{first.Id}, fileIds(expired))

		expired, err = s.ListExpiredFiles(ctx, fileDay.Add(-time.Hour), 500)
		require.NoError(t, err)
		assert.Empty(t, expired)

		// a file that was deleted is not listed again
		gone := *first
		gone.Status = store.FileStatusDeleted
		gone.DeletedAt = &fileDay
		require.NoError(t, s.UpdateFile(ctx, &gone))
		expired, err = s.ListExpiredFiles(ctx, fileDay, 500)
		require.NoError(t, err)
		assert.Equal(t, []string{second.Id, third.Id}, fileIds(expired))
	})

	t.Run("credential round trip", func(t *testing.T) {
		s := newStore(t)
		before := time.Now().Add(-time.Minute)
		f := createFile(t, s, testFile(fileOrgParent, store.FileKindFirmware))

		c := testFileCredential(f, store.FileCredentialDownload, ptr(strings.ToUpper(fileCommandA)))
		c.FileId = strings.ToUpper(f.Id)
		c.OrgId = strings.ToUpper(fileOrgChild) // the org of the station, not the owner
		c.StationKey = ptr("cs001")
		c.ExpiresAt = time.Date(2026, 12, 1, 11, 0, 0, 987654321, time.FixedZone("CET", 3600))
		username := c.Username
		createFileCredential(t, s, c)

		assertUUIDv7(t, c.Id)
		assert.Equal(t, f.Id, c.FileId, "canonical form")
		assert.Equal(t, fileOrgChild, c.OrgId, "canonical form")
		assert.Equal(t, ptr(fileCommandA), c.CommandId, "canonical form")
		assert.Equal(t, ptr("cs001"), c.StationKey)
		assert.Equal(t, store.FileCredentialDownload, c.Purpose)
		assert.Equal(t, store.TransferProtocolFTPS, c.Protocol)
		assert.Equal(t, username, c.Username)
		assert.Equal(t, ptr(strings.Repeat("ab", 32)), c.SecretHash)
		assert.Equal(t, time.Date(2026, 12, 1, 10, 0, 0, 987654000, time.UTC), c.ExpiresAt, "UTC, to the microsecond")
		assert.Nil(t, c.UsedAt)
		assert.True(t, c.CreatedAt.After(before), "the time of the store")
		assert.Equal(t, time.UTC, c.CreatedAt.Location())

		assert.Equal(t, c, getFileCredential(t, s, username))
	})

	t.Run("a credential that does not exist is not found", func(t *testing.T) {
		s := newStore(t)
		f := createFile(t, s, testFile(fileOrgParent, store.FileKindFirmware))
		c := createFileCredential(t, s, testFileCredential(f, store.FileCredentialUpload, nil))

		for _, username := range []string{"", "nobody", strings.ToUpper(c.Username), c.Username + " ", "%"} {
			got, err := s.GetFileCredentialByUsername(ctx, username)
			assert.ErrorIs(t, err, store.ErrNotFound, "user name %q", username)
			assert.Nil(t, got, "user name %q", username)
		}
	})

	t.Run("a user name belongs to one credential, and a credential to a file", func(t *testing.T) {
		s := newStore(t)
		f := createFile(t, s, testFile(fileOrgParent, store.FileKindFirmware))
		other := createFile(t, s, testFile(fileOrgOther, store.FileKindFirmware))
		first := createFileCredential(t, s, testFileCredential(f, store.FileCredentialUpload, nil))

		sameName := testFileCredential(other, store.FileCredentialDownload, nil)
		sameName.Username = first.Username
		sameName.SecretHash = ptr(strings.Repeat("cd", 32))
		assert.ErrorIs(t, s.CreateFileCredential(ctx, sameName), store.ErrAlreadyExists)

		sameId := testFileCredential(other, store.FileCredentialDownload, nil)
		sameId.Id = first.Id
		assert.ErrorIs(t, s.CreateFileCredential(ctx, sameId), store.ErrAlreadyExists)

		noFile := testFileCredential(f, store.FileCredentialUpload, nil)
		noFile.FileId = fileUnknown
		assert.ErrorIs(t, s.CreateFileCredential(ctx, noFile), store.ErrNotFound)
		_, err := s.GetFileCredentialByUsername(ctx, noFile.Username)
		assert.ErrorIs(t, err, store.ErrNotFound)

		// the first credential is what it was
		assert.Equal(t, first, getFileCredential(t, s, first.Username))
	})

	t.Run("a credential that cannot be kept is refused", func(t *testing.T) {
		s := newStore(t)
		f := createFile(t, s, testFile(fileOrgParent, store.FileKindFirmware))
		for name, change := range map[string]func(c *store.FileCredential){
			"id":           func(c *store.FileCredential) { c.Id = "not-a-uuid" },
			"file":         func(c *store.FileCredential) { c.FileId = "" },
			"org":          func(c *store.FileCredential) { c.OrgId = "org001" },
			"purpose":      func(c *store.FileCredential) { c.Purpose = "delete" },
			"https":        func(c *store.FileCredential) { c.Protocol = store.TransferProtocolHTTPS },
			"no protocol":  func(c *store.FileCredential) { c.Protocol = "" },
			"no user name": func(c *store.FileCredential) { c.Username = "" },
			"long user name": func(c *store.FileCredential) {
				c.Username = strings.Repeat("u", store.MaxFileCredentialUsernameLength+1)
			},
			"no hash":            func(c *store.FileCredential) { c.SecretHash = nil },
			"a password":         func(c *store.FileCredential) { c.SecretHash = ptr("correct horse battery staple") },
			"used already":       func(c *store.FileCredential) { c.UsedAt = &fileDay },
			"no expiry":          func(c *store.FileCredential) { c.ExpiresAt = time.Time{} },
			"command not a UUID": func(c *store.FileCredential) { c.CommandId = ptr("command-1") },
			"empty station key":  func(c *store.FileCredential) { c.StationKey = ptr("") },
		} {
			c := testFileCredential(f, store.FileCredentialUpload, nil)
			change(c)
			var refused *store.FileError
			assert.ErrorAs(t, s.CreateFileCredential(ctx, c), &refused, name)
			if c.Username != "" {
				_, err := s.GetFileCredentialByUsername(ctx, c.Username)
				assert.ErrorIs(t, err, store.ErrNotFound, name)
			}
		}
		assert.ErrorContains(t, s.CreateFileCredential(ctx, nil), "is required")
	})

	t.Run("a credential is used once", func(t *testing.T) {
		s := newStore(t)
		f := createFile(t, s, testFile(fileOrgParent, store.FileKindFirmware))
		c := createFileCredential(t, s, testFileCredential(f, store.FileCredentialDownload, ptr(fileCommandA)))
		usedAt := time.Date(2026, 12, 1, 10, 30, 0, 123456789, time.FixedZone("CET", 3600))

		require.NoError(t, s.MarkFileCredentialUsed(ctx, strings.ToUpper(c.Id), usedAt))

		used := getFileCredential(t, s, c.Username)
		assert.Nil(t, used.SecretHash, "a used credential has no hash")
		assert.Equal(t, ptr(time.Date(2026, 12, 1, 9, 30, 0, 123456000, time.UTC)), used.UsedAt)
		want := *c
		want.SecretHash, want.UsedAt = nil, used.UsedAt
		assert.Equal(t, &want, used, "nothing else changed")

		assert.ErrorIs(t, s.MarkFileCredentialUsed(ctx, c.Id, usedAt.Add(time.Minute)), store.ErrInvalidState)
		assert.Equal(t, used, getFileCredential(t, s, c.Username), "the time of the first use stays")

		for _, id := range []string{fileUnknown, "", "not-a-uuid"} {
			assert.ErrorIs(t, s.MarkFileCredentialUsed(ctx, id, usedAt), store.ErrNotFound, "id %q", id)
		}
	})

	t.Run("a credential that has expired or was revoked cannot be used", func(t *testing.T) {
		s := newStore(t)
		f := createFile(t, s, testFile(fileOrgParent, store.FileKindFirmware))

		expiring := createFileCredential(t, s, testFileCredential(f, store.FileCredentialDownload, ptr(fileCommandA)))
		assert.ErrorIs(t, s.MarkFileCredentialUsed(ctx, expiring.Id, expiring.ExpiresAt), store.ErrInvalidState, "at the time it expires")
		assert.ErrorIs(t, s.MarkFileCredentialUsed(ctx, expiring.Id, expiring.ExpiresAt.Add(time.Hour)), store.ErrInvalidState)
		assert.Equal(t, expiring, getFileCredential(t, s, expiring.Username), "nothing is written")
		require.NoError(t, s.MarkFileCredentialUsed(ctx, expiring.Id, expiring.ExpiresAt.Add(-time.Microsecond)))

		revoked := createFileCredential(t, s, testFileCredential(f, store.FileCredentialUpload, ptr(fileCommandB)))
		n, err := s.RevokeFileCredentials(ctx, f.Id, store.FileCredentialUpload, ptr(fileCommandB))
		require.NoError(t, err)
		assert.Equal(t, 1, n)
		assert.ErrorIs(t, s.MarkFileCredentialUsed(ctx, revoked.Id, fileDay), store.ErrInvalidState)
		got := getFileCredential(t, s, revoked.Username)
		assert.Nil(t, got.SecretHash)
		assert.Nil(t, got.UsedAt, "a revoked credential was not used")
	})

	t.Run("of the callers that use a credential at the same time one wins", func(t *testing.T) {
		s := newStore(t)
		f := createFile(t, s, testFile(fileOrgParent, store.FileKindFirmware))
		const callers = 8
		for round := range 5 {
			c := createFileCredential(t, s, testFileCredential(f, store.FileCredentialDownload, nil))

			var wg sync.WaitGroup
			errs := make([]error, callers)
			start := make(chan struct{})
			for i := range callers {
				wg.Add(1)
				go func() {
					defer wg.Done()
					<-start
					errs[i] = s.MarkFileCredentialUsed(ctx, c.Id, fileDay.Add(time.Duration(i)*time.Second))
				}()
			}
			close(start)
			wg.Wait()

			won := 0
			for _, err := range errs {
				if err == nil {
					won++
				} else {
					assert.ErrorIs(t, err, store.ErrInvalidState, "round %d", round)
				}
			}
			assert.Equal(t, 1, won, "round %d", round)
		}
	})

	t.Run("a revocation takes the unused credentials of one file, purpose and command", func(t *testing.T) {
		s := newStore(t)
		f := createFile(t, s, testFile(fileOrgParent, store.FileKindFirmware))
		otherFile := createFile(t, s, testFile(fileOrgParent, store.FileKindFirmware))
		add := func(file *store.FileRecord, purpose store.FileCredentialPurpose, commandId *string) *store.FileCredential {
			return createFileCredential(t, s, testFileCredential(file, purpose, commandId))
		}
		commandA, commandB := ptr(fileCommandA), ptr(fileCommandB)

		target1 := add(f, store.FileCredentialDownload, commandA)
		target2 := add(f, store.FileCredentialDownload, commandA)
		used := add(f, store.FileCredentialDownload, commandA)
		require.NoError(t, s.MarkFileCredentialUsed(ctx, used.Id, fileDay))
		usedBefore := getFileCredential(t, s, used.Username)
		otherPurpose := add(f, store.FileCredentialUpload, commandA)
		otherCommand := add(f, store.FileCredentialDownload, commandB)
		noCommand := add(f, store.FileCredentialDownload, nil)
		ofOtherFile := add(otherFile, store.FileCredentialDownload, commandA)

		n, err := s.RevokeFileCredentials(ctx, strings.ToUpper(f.Id), store.FileCredentialDownload, ptr(strings.ToUpper(fileCommandA)))
		require.NoError(t, err)
		assert.Equal(t, 2, n)

		for _, c := range []*store.FileCredential{target1, target2} {
			got := getFileCredential(t, s, c.Username)
			assert.Nil(t, got.SecretHash, "a revoked credential has no hash")
			assert.Nil(t, got.UsedAt)
		}
		assert.Equal(t, usedBefore, getFileCredential(t, s, used.Username), "a used credential is not touched")
		for _, c := range []*store.FileCredential{otherPurpose, otherCommand, noCommand, ofOtherFile} {
			assert.Equal(t, c, getFileCredential(t, s, c.Username), "another purpose, command or file is not touched")
		}

		// a second revocation finds nothing
		n, err = s.RevokeFileCredentials(ctx, f.Id, store.FileCredentialDownload, commandA)
		require.NoError(t, err)
		assert.Equal(t, 0, n)

		// no command revokes the credentials without a command, and only those
		n, err = s.RevokeFileCredentials(ctx, f.Id, store.FileCredentialDownload, nil)
		require.NoError(t, err)
		assert.Equal(t, 1, n)
		assert.Nil(t, getFileCredential(t, s, noCommand.Username).SecretHash)
		assert.NotNil(t, getFileCredential(t, s, otherCommand.Username).SecretHash)

		// a file that does not exist has no credentials
		for _, id := range []string{fileUnknown, "not-a-uuid"} {
			n, err = s.RevokeFileCredentials(ctx, id, store.FileCredentialDownload, commandA)
			require.NoError(t, err)
			assert.Equal(t, 0, n)
		}
		_, err = s.RevokeFileCredentials(ctx, f.Id, store.FileCredentialDownload, ptr("command-1"))
		assert.Error(t, err)
	})

	t.Run("the credentials that expired before a time are deleted, the oldest first", func(t *testing.T) {
		s := newStore(t)
		f := createFile(t, s, testFile(fileOrgParent, store.FileKindFirmware))
		add := func(orgId string, expiresIn time.Duration) *store.FileCredential {
			c := testFileCredential(f, store.FileCredentialDownload, nil)
			c.OrgId = orgId
			c.ExpiresAt = fileDay.Add(expiresIn)
			return createFileCredential(t, s, c)
		}
		exists := func(c *store.FileCredential) bool {
			_, err := s.GetFileCredentialByUsername(ctx, c.Username)
			if err != nil {
				require.ErrorIs(t, err, store.ErrNotFound)
				return false
			}
			return true
		}
		oldest := add(fileOrgParent, -3*time.Hour)
		older := add(fileOrgOther, -2*time.Hour)
		old := add(fileOrgChild, -time.Hour)
		atTheTime := add(fileOrgParent, 0)
		later := add(fileOrgParent, time.Hour)
		usedOld := add(fileOrgParent, -90*time.Minute)
		require.NoError(t, s.MarkFileCredentialUsed(ctx, usedOld.Id, fileDay.Add(-2*time.Hour)))

		n, err := s.DeleteExpiredFileCredentials(ctx, fileDay, 2)
		require.NoError(t, err)
		assert.Equal(t, 2, n)
		assert.False(t, exists(oldest))
		assert.False(t, exists(older))
		assert.True(t, exists(usedOld))
		assert.True(t, exists(old))

		n, err = s.DeleteExpiredFileCredentials(ctx, fileDay, 1000)
		require.NoError(t, err)
		assert.Equal(t, 2, n, "of every org, used or not")
		assert.False(t, exists(usedOld))
		assert.False(t, exists(old))
		assert.True(t, exists(atTheTime), "a credential that expires at the time is not before it")
		assert.True(t, exists(later))

		n, err = s.DeleteExpiredFileCredentials(ctx, fileDay, 1000)
		require.NoError(t, err)
		assert.Equal(t, 0, n)

		// the user name of a deleted credential is free again
		again := testFileCredential(f, store.FileCredentialDownload, nil)
		again.Username = oldest.Username
		createFileCredential(t, s, again)
	})

	t.Run("the errors of the store do not carry the hash of a credential", func(t *testing.T) {
		s := newStore(t)
		f := createFile(t, s, testFile(fileOrgParent, store.FileKindFirmware))
		const hash = "5e884898da28047151d0e56f8dc6292773603d0d6aabbdd62a11ef721d1542d8"
		first := testFileCredential(f, store.FileCredentialUpload, nil)
		first.SecretHash = ptr(hash)
		createFileCredential(t, s, first)

		second := testFileCredential(f, store.FileCredentialUpload, nil)
		second.Username = first.Username
		second.SecretHash = ptr(hash)
		err := s.CreateFileCredential(ctx, second)
		require.ErrorIs(t, err, store.ErrAlreadyExists)
		assert.NotContains(t, err.Error(), hash)

		badHash := testFileCredential(f, store.FileCredentialUpload, nil)
		badHash.SecretHash = ptr("hunter2-is-not-a-hash")
		err = s.CreateFileCredential(ctx, badHash)
		require.Error(t, err)
		assert.NotContains(t, err.Error(), "hunter2")

		require.NoError(t, s.MarkFileCredentialUsed(ctx, first.Id, fileDay))
		err = s.MarkFileCredentialUsed(ctx, first.Id, fileDay)
		require.True(t, errors.Is(err, store.ErrInvalidState))
		assert.NotContains(t, err.Error(), hash)
	})
}
