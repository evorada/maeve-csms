// SPDX-License-Identifier: Apache-2.0

package files_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"sync"
	"testing"
	"testing/iotest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thoughtworks/maeve-csms/manager/files"
)

// readObject returns the content of a range of an object.
func readObject(t *testing.T, objects files.ObjectStore, key string, rangeStart, rangeEnd int64) ([]byte, files.ObjectInfo) {
	t.Helper()
	body, info, err := objects.Get(context.Background(), key, rangeStart, rangeEnd)
	require.NoError(t, err)
	defer func() { require.NoError(t, body.Close()) }()
	content, err := io.ReadAll(body)
	require.NoError(t, err)
	return content, info
}

// testObjectStore is what every ObjectStore must do. The keys of a run start with prefix,
// so that runs on a bucket that is kept do not meet.
func testObjectStore(t *testing.T, objects files.ObjectStore, prefix string) {
	ctx := context.Background()
	content := []byte("0123456789abcdefghij")
	key := func(name string) string {
		return prefix + "0193b2d2-0000-7000-8000-00000000000a/firmware/2026/03/" + name
	}

	t.Run("put, stat, get and delete", func(t *testing.T) {
		k := key("round-trip.bin")
		info, err := objects.Put(ctx, k, bytes.NewReader(content), int64(len(content)), "application/octet-stream")
		require.NoError(t, err)
		assert.Equal(t, k, info.Key)
		assert.EqualValues(t, len(content), info.Size)
		assert.NotEmpty(t, info.ETag)

		stat, err := objects.Stat(ctx, k)
		require.NoError(t, err)
		assert.Equal(t, k, stat.Key)
		assert.EqualValues(t, len(content), stat.Size)
		assert.Equal(t, "application/octet-stream", stat.ContentType)
		assert.Equal(t, info.ETag, stat.ETag)
		assert.WithinDuration(t, time.Now(), stat.LastModified, 5*time.Minute)

		got, info := readObject(t, objects, k, -1, -1)
		assert.Equal(t, content, got)
		assert.EqualValues(t, len(content), info.Size)
		assert.Equal(t, "application/octet-stream", info.ContentType)

		require.NoError(t, objects.Delete(ctx, k))
		_, err = objects.Stat(ctx, k)
		require.ErrorIs(t, err, files.ErrObjectNotFound)
		_, _, err = objects.Get(ctx, k, -1, -1)
		require.ErrorIs(t, err, files.ErrObjectNotFound)
		require.NoError(t, objects.Delete(ctx, k), "deleting what is not there is not an error")

		// the key is free again
		_, err = objects.Put(ctx, k, strings.NewReader("again"), 5, "")
		require.NoError(t, err)
		got, _ = readObject(t, objects, k, -1, -1)
		assert.Equal(t, "again", string(got))
	})

	t.Run("ranges", func(t *testing.T) {
		k := key("ranges.bin")
		_, err := objects.Put(ctx, k, bytes.NewReader(content), int64(len(content)), "")
		require.NoError(t, err)

		for _, tc := range []struct {
			start, end int64
			want       string
		}{
			{0, 4, "01234"}, {5, -1, "56789abcdefghij"}, {0, 0, "0"}, {19, 19, "j"}, {19, -1, "j"},
			{10, 500, "abcdefghij"}, {0, 19, string(content)}, {0, -1, string(content)},
		} {
			got, info := readObject(t, objects, k, tc.start, tc.end)
			assert.Equal(t, tc.want, string(got), "%d-%d", tc.start, tc.end)
			assert.EqualValues(t, len(content), info.Size, "the size is that of the whole object")
		}
		for _, r := range [][2]int64{{20, -1}, {20, 30}, {500, -1}, {-1, 5}, {-2, -1}, {5, 4}, {0, -2}} {
			_, _, err := objects.Get(ctx, k, r[0], r[1])
			require.ErrorIs(t, err, files.ErrInvalidRange, "%d-%d", r[0], r[1])
		}
	})

	t.Run("content of a length that is not known", func(t *testing.T) {
		k := key("stream.bin")
		// one byte at a time, as a slow sender would
		info, err := objects.Put(ctx, k, iotest.OneByteReader(bytes.NewReader(content)), -1, "text/plain")
		require.NoError(t, err)
		assert.EqualValues(t, len(content), info.Size)
		got, info := readObject(t, objects, k, -1, -1)
		assert.Equal(t, content, got)
		assert.Equal(t, "text/plain", info.ContentType)
	})

	t.Run("an empty object", func(t *testing.T) {
		for name, size := range map[string]int64{"empty-sized.bin": 0, "empty-stream.bin": -1} {
			k := key(name)
			info, err := objects.Put(ctx, k, strings.NewReader(""), size, "")
			require.NoError(t, err)
			assert.Zero(t, info.Size)
			got, _ := readObject(t, objects, k, -1, -1)
			assert.Empty(t, got)
			_, _, err = objects.Get(ctx, k, 0, -1)
			require.ErrorIs(t, err, files.ErrInvalidRange)
		}
	})

	t.Run("an object is written once", func(t *testing.T) {
		k := key("once.bin")
		_, err := objects.Put(ctx, k, strings.NewReader("first"), 5, "")
		require.NoError(t, err)

		_, err = objects.Put(ctx, k, strings.NewReader("second"), 6, "")
		require.ErrorIs(t, err, files.ErrObjectExists)
		_, err = objects.Put(ctx, k, strings.NewReader("third"), -1, "")
		require.ErrorIs(t, err, files.ErrObjectExists)

		got, _ := readObject(t, objects, k, -1, -1)
		assert.Equal(t, "first", string(got))
	})

	t.Run("of two writers of a key one wins", func(t *testing.T) {
		k := key("race.bin")
		const writers = 8
		var wg sync.WaitGroup
		errs := make([]error, writers)
		for i := 0; i < writers; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				size := int64(-1)
				if i%2 == 0 {
					size = 8
				}
				_, errs[i] = objects.Put(ctx, k, strings.NewReader(strings.Repeat(string(rune('a'+i)), 8)), size, "")
			}()
		}
		wg.Wait()

		winner := -1
		for i, err := range errs {
			if err == nil {
				require.Equal(t, -1, winner, "two writers won")
				winner = i
				continue
			}
			require.ErrorIs(t, err, files.ErrObjectExists)
		}
		require.NotEqual(t, -1, winner, "nobody won")
		got, _ := readObject(t, objects, k, -1, -1)
		assert.Equal(t, strings.Repeat(string(rune('a'+winner)), 8), string(got))
	})

	t.Run("content that fails on the way leaves nothing", func(t *testing.T) {
		failure := errors.New("the sender went away")
		for name, size := range map[string]int64{"broken-sized.bin": 20, "broken-stream.bin": -1} {
			k := key(name)
			broken := io.MultiReader(strings.NewReader("0123456789"), iotest.ErrReader(failure))
			_, err := objects.Put(ctx, k, broken, size, "")
			require.ErrorIs(t, err, failure, name)
			_, err = objects.Stat(ctx, k)
			require.ErrorIs(t, err, files.ErrObjectNotFound, name)
		}
	})

	t.Run("content that is not as long as it was announced leaves nothing", func(t *testing.T) {
		for name, size := range map[string]int64{"short.bin": 30, "long.bin": 10} {
			k := key(name)
			_, err := objects.Put(ctx, k, bytes.NewReader(content), size, "")
			require.Error(t, err, name)
			_, err = objects.Stat(ctx, k)
			require.ErrorIs(t, err, files.ErrObjectNotFound, name)
		}
	})

	t.Run("what is not there", func(t *testing.T) {
		k := key("none.bin")
		_, err := objects.Stat(ctx, k)
		require.ErrorIs(t, err, files.ErrObjectNotFound)
		_, _, err = objects.Get(ctx, k, -1, -1)
		require.ErrorIs(t, err, files.ErrObjectNotFound)
		_, _, err = objects.Get(ctx, k, 0, 10)
		require.ErrorIs(t, err, files.ErrObjectNotFound)
	})

	t.Run("a call that was cancelled", func(t *testing.T) {
		cancelled, cancel := context.WithCancel(ctx)
		cancel()
		k := key("cancelled.bin")
		_, err := objects.Put(cancelled, k, bytes.NewReader(content), int64(len(content)), "")
		require.Error(t, err)
		_, err = objects.Stat(ctx, k)
		require.ErrorIs(t, err, files.ErrObjectNotFound)
	})
}

func TestMemoryObjectStore(t *testing.T) {
	objects := files.NewMemoryObjectStore()
	testObjectStore(t, objects, "")

	t.Run("cannot pre-sign", func(t *testing.T) {
		_, err := objects.PresignGet(context.Background(), "k", time.Minute)
		require.ErrorIs(t, err, files.ErrPresignNotSupported)
		_, _, err = objects.PresignPut(context.Background(), "k", time.Minute)
		require.ErrorIs(t, err, files.ErrPresignNotSupported)
	})

	t.Run("keys", func(t *testing.T) {
		fresh := files.NewMemoryObjectStore()
		assert.Empty(t, fresh.Keys())
		_, err := fresh.Put(context.Background(), "a/b", strings.NewReader("x"), 1, "")
		require.NoError(t, err)
		assert.Equal(t, []string{"a/b"}, fresh.Keys())
	})
}
