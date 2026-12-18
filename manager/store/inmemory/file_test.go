// SPDX-License-Identifier: Apache-2.0

package inmemory_test

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/utils/clock"
	clocktesting "k8s.io/utils/clock/testing"

	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/store/inmemory"
	"github.com/thoughtworks/maeve-csms/manager/store/storetest"
)

func TestFileStore(t *testing.T) {
	storetest.TestFileStore(t, func(t *testing.T) store.Engine {
		return inmemory.NewStore(clock.RealClock{})
	})
}

// The time of a file and of a credential that give none is the time of the clock of the
// store, to the microsecond.
func TestFileStoreUsesTheClockOfTheStore(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 1, 9, 0, 0, 123456789, time.UTC)
	s := inmemory.NewStore(clocktesting.NewFakePassiveClock(now))

	f := &store.FileRecord{
		OrgId:     "0193b2c7-0000-7000-8000-0000000000a1",
		Kind:      store.FileKindLog,
		Status:    store.FileStatusPending,
		ObjectKey: "0193b2c7-0000-7000-8000-0000000000a1/log/a.log",
		FileName:  "a.log",
	}
	require.NoError(t, s.CreateFile(ctx, f))
	assert.Equal(t, now.Truncate(time.Microsecond), f.CreatedAt)

	hash := "5e884898da28047151d0e56f8dc6292773603d0d6aabbdd62a11ef721d1542d8"
	c := &store.FileCredential{
		FileId:     f.Id,
		OrgId:      f.OrgId,
		Purpose:    store.FileCredentialUpload,
		Protocol:   store.TransferProtocolFTP,
		Username:   "u0123456789a",
		SecretHash: &hash,
		ExpiresAt:  now.Add(time.Hour),
	}
	require.NoError(t, s.CreateFileCredential(ctx, c))
	assert.Equal(t, now.Truncate(time.Microsecond), c.CreatedAt)
}

// What the store returns is a copy: changing it changes nothing in the store.
func TestFileStoreReturnsCopies(t *testing.T) {
	ctx := context.Background()
	s := inmemory.NewStore(clock.RealClock{})

	size := int64(10)
	f := &store.FileRecord{
		OrgId:     "0193b2c7-0000-7000-8000-0000000000a1",
		Kind:      store.FileKindFirmware,
		Status:    store.FileStatusPending,
		ObjectKey: "0193b2c7-0000-7000-8000-0000000000a1/firmware/a.bin",
		FileName:  "a.bin",
		SizeBytes: &size,
		Metadata:  []byte(`{"version":"1"}`),
	}
	require.NoError(t, s.CreateFile(ctx, f))

	// neither what was given nor what was read reaches into the store
	size = 99
	*f.SizeBytes = 98
	f.Metadata[2] = 'X'
	got, err := s.GetFile(ctx, f.Id)
	require.NoError(t, err)
	assert.Equal(t, int64(10), *got.SizeBytes)
	assert.JSONEq(t, `{"version":"1"}`, string(got.Metadata))
	*got.SizeBytes = 97
	got.Status = store.FileStatusDeleted
	again, err := s.GetFile(ctx, f.Id)
	require.NoError(t, err)
	assert.Equal(t, int64(10), *again.SizeBytes)
	assert.Equal(t, store.FileStatusPending, again.Status)

	hash := "5e884898da28047151d0e56f8dc6292773603d0d6aabbdd62a11ef721d1542d8"
	c := &store.FileCredential{
		FileId:     f.Id,
		OrgId:      f.OrgId,
		Purpose:    store.FileCredentialUpload,
		Protocol:   store.TransferProtocolFTP,
		Username:   "u0123456789b",
		SecretHash: &hash,
		ExpiresAt:  time.Now().Add(time.Hour),
	}
	require.NoError(t, s.CreateFileCredential(ctx, c))
	read, err := s.GetFileCredentialByUsername(ctx, c.Username)
	require.NoError(t, err)
	*read.SecretHash = "changed"
	readAgain, err := s.GetFileCredentialByUsername(ctx, c.Username)
	require.NoError(t, err)
	assert.Equal(t, hash, *readAgain.SecretHash)
}
