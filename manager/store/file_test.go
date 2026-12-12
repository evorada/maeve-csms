// SPDX-License-Identifier: Apache-2.0

package store_test

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thoughtworks/maeve-csms/manager/store"
)

// Firmware is the only kind of file that the orgs below its owner may use. A kind that is
// added later is not inherited unless FileKind.Inherited says so.
func TestFileKinds(t *testing.T) {
	assert.Equal(t, []store.FileKind{store.FileKindFirmware, store.FileKindDiagnostics, store.FileKindLog, store.FileKindExport}, store.FileKinds())
	for _, kind := range store.FileKinds() {
		assert.True(t, kind.Valid(), string(kind))
		assert.Equal(t, kind == store.FileKindFirmware, kind.Inherited(), string(kind))
	}
	for _, kind := range []store.FileKind{"", "report", "Firmware", "firmware "} {
		assert.False(t, kind.Valid(), string(kind))
		assert.False(t, kind.Inherited(), string(kind))
	}
}

func TestFileStatusesBefore(t *testing.T) {
	pending, available, failed, deleted := store.FileStatusPending, store.FileStatusAvailable, store.FileStatusFailed, store.FileStatusDeleted
	assert.Equal(t, []store.FileStatus{pending}, store.FileStatusesBefore(pending))
	assert.Equal(t, []store.FileStatus{pending, available}, store.FileStatusesBefore(available))
	assert.Equal(t, []store.FileStatus{pending, failed}, store.FileStatusesBefore(failed))
	assert.Equal(t, []store.FileStatus{pending, available, failed, deleted}, store.FileStatusesBefore(deleted))
	assert.Empty(t, store.FileStatusesBefore("uploading"), "nothing becomes a status that is not known")
	assert.Empty(t, store.FileStatusesBefore(""))

	for _, status := range []store.FileStatus{pending, available, failed, deleted} {
		assert.True(t, status.Valid())
	}
	assert.False(t, store.FileStatus("").Valid())
}

func TestFileCursor(t *testing.T) {
	at := time.Date(2026, 12, 1, 9, 0, 0, 123456000, time.FixedZone("CET", 3600))
	const id = "0193b2c7-0000-7000-8000-0000000000a1"

	createdAt, gotId, first, err := store.DecodeFileCursor(store.EncodeFileCursor(at, id))
	require.NoError(t, err)
	assert.False(t, first)
	assert.True(t, at.Equal(createdAt))
	assert.Equal(t, time.UTC, createdAt.Location())
	assert.Equal(t, id, gotId)

	_, _, first, err = store.DecodeFileCursor("")
	require.NoError(t, err)
	assert.True(t, first)

	_, _, _, err = store.DecodeFileCursor("not a cursor")
	assert.ErrorIs(t, err, store.ErrInvalidCursor)
}

// A refusal names the field and never repeats what a secret field held.
func TestCheckFileCredentialDoesNotRepeatTheHash(t *testing.T) {
	hash := "hunter2"
	c := &store.FileCredential{
		FileId:     "0193b2c7-0000-7000-8000-0000000000f1",
		OrgId:      "0193b2c7-0000-7000-8000-0000000000a1",
		Purpose:    store.FileCredentialUpload,
		Protocol:   store.TransferProtocolFTP,
		Username:   "u0123456789a",
		SecretHash: &hash,
		ExpiresAt:  time.Now().Add(time.Hour),
	}
	err := store.CheckFileCredential(c)
	var refused *store.FileError
	require.ErrorAs(t, err, &refused)
	assert.Equal(t, "secretHash", refused.Field)
	assert.NotContains(t, err.Error(), "hunter2")

	hash = strings.Repeat("ab", 32)
	assert.NoError(t, store.CheckFileCredential(c))
}

func TestFileTimestamp(t *testing.T) {
	at := time.Date(2026, 12, 1, 10, 0, 0, 123456789, time.FixedZone("CET", 3600))
	assert.Equal(t, time.Date(2026, 12, 1, 9, 0, 0, 123456000, time.UTC), store.FileTimestamp(at))
}
