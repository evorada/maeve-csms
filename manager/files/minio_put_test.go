// SPDX-License-Identifier: Apache-2.0

package files_test

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thoughtworks/maeve-csms/manager/files"
)

// fakeObject is an object of fakeObjects: its content, its type and the mark of its
// writer (the header X-Amz-Meta-Write).
type fakeObject struct {
	content     string
	contentType string
	mark        string
}

// fakeObjects is an object store that takes the PUT of an object and tells what it has
// (HEAD), and that can lose a write or the answer to one.
type fakeObjects struct {
	mu      sync.Mutex
	objects map[string]fakeObject
	// loseWrites is how many writes the fake reads and then drops together with their
	// connection, without storing anything.
	loseWrites int
	// loseAnswers is how many writes the fake stores without answering: it closes the
	// connection instead.
	loseAnswers int
	// refuse is the code with which the fake refuses every write, when it is set.
	refuse string
	// puts is the content that each PUT carried, and marks the mark of each.
	puts  []string
	marks []string
}

var fakeLastModified = time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)

const fakeETag = "0123456789abcdef0123456789abcdef"

func newFakeObjects() *fakeObjects {
	return &fakeObjects{objects: map[string]fakeObject{}}
}

// readSentContent returns the content of a request. Over plain HTTP the client sends it
// in signed chunks ("8;chunk-signature=...", the bytes, an empty line, and a chunk of no
// bytes at the end).
func readSentContent(r *http.Request) (string, error) {
	if !strings.HasPrefix(r.Header.Get("X-Amz-Content-Sha256"), "STREAMING-") {
		content, err := io.ReadAll(r.Body)
		return string(content), err
	}
	var content strings.Builder
	body := bufio.NewReader(r.Body)
	for {
		line, err := body.ReadString('\n')
		if err != nil {
			return "", fmt.Errorf("reading the head of a chunk: %w", err)
		}
		hexSize, _, _ := strings.Cut(strings.TrimSpace(line), ";")
		size, err := strconv.ParseInt(hexSize, 16, 64)
		if err != nil {
			return "", fmt.Errorf("the size of a chunk: %w", err)
		}
		if size == 0 {
			_, _ = io.Copy(io.Discard, body)
			return content.String(), nil
		}
		if _, err := io.CopyN(&content, body, size); err != nil {
			return "", fmt.Errorf("reading a chunk: %w", err)
		}
		if _, err := body.Discard(2); err != nil {
			return "", fmt.Errorf("reading the end of a chunk: %w", err)
		}
	}
}

// dropConnection closes the connection of a request without an answer.
func dropConnection(w http.ResponseWriter) {
	conn, _, err := w.(http.Hijacker).Hijack()
	if err == nil {
		_ = conn.Close()
	}
}

func s3Error(w http.ResponseWriter, status int, code string) {
	w.Header().Set("Content-Type", "application/xml")
	w.WriteHeader(status)
	_, _ = w.Write([]byte(`<Error><Code>` + code + `</Code><Message>` + code + `</Message></Error>`))
}

func (f *fakeObjects) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	switch r.Method {
	case http.MethodPut:
		content, err := readSentContent(r)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		f.puts = append(f.puts, content)
		f.marks = append(f.marks, r.Header.Get("X-Amz-Meta-Write"))
		if f.loseWrites > 0 {
			f.loseWrites--
			dropConnection(w)
			return
		}
		if f.refuse != "" {
			s3Error(w, http.StatusForbidden, f.refuse)
			return
		}
		if _, exists := f.objects[r.URL.Path]; exists && r.Header.Get("If-None-Match") == "*" {
			s3Error(w, http.StatusPreconditionFailed, "PreconditionFailed")
			return
		}
		f.objects[r.URL.Path] = fakeObject{content: content, contentType: r.Header.Get("Content-Type"), mark: r.Header.Get("X-Amz-Meta-Write")}
		if f.loseAnswers > 0 {
			f.loseAnswers--
			dropConnection(w)
			return
		}
		w.Header().Set("ETag", `"`+fakeETag+`"`)
		w.WriteHeader(http.StatusOK)
	case http.MethodHead:
		object, exists := f.objects[r.URL.Path]
		if !exists {
			w.Header().Set("X-Minio-Error-Code", "NoSuchKey")
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Length", strconv.Itoa(len(object.content)))
		w.Header().Set("Content-Type", object.contentType)
		w.Header().Set("ETag", `"`+fakeETag+`"`)
		w.Header().Set("Last-Modified", fakeLastModified.Format(http.TimeFormat))
		if object.mark != "" {
			w.Header().Set("X-Amz-Meta-Write", object.mark)
		}
		w.WriteHeader(http.StatusOK)
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

func (f *fakeObjects) object(path string) (fakeObject, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	object, exists := f.objects[path]
	return object, exists
}

func (f *fakeObjects) sent() (puts, marks []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.puts...), append([]string(nil), f.marks...)
}

// The client sends a request again when the connection broke. Neither that nor an answer
// that got lost may show as a failed write or as the object of another writer.
func TestMinioObjectStorePutOverAConnectionThatBreaks(t *testing.T) {
	ctx := context.Background()
	const (
		key  = "0193b2d2-0000-7000-8000-00000000000a/firmware/2026/03/fw.bin"
		path = "/maeve-files/" + key
	)
	start := func(t *testing.T, fake *fakeObjects) *files.MinioObjectStore {
		t.Helper()
		server := httptest.NewServer(fake)
		t.Cleanup(server.Close)
		objects, err := files.NewMinioObjectStore(s3Config(strings.TrimPrefix(server.URL, "http://")), s3Credentials())
		require.NoError(t, err)
		return objects
	}

	for name, size := range map[string]int64{"of a known length": 8, "of a length that is not known": -1} {
		t.Run("a write that did not arrive is sent again with its whole content, "+name, func(t *testing.T) {
			fake := newFakeObjects()
			fake.loseWrites = 1
			objects := start(t, fake)

			info, err := objects.Put(ctx, key, strings.NewReader("firmware"), size, "application/octet-stream")
			require.NoError(t, err)
			assert.EqualValues(t, 8, info.Size)
			assert.Equal(t, fakeETag, info.ETag)

			puts, marks := fake.sent()
			assert.Equal(t, []string{"firmware", "firmware"}, puts)
			require.Len(t, marks, 2)
			assert.NotEmpty(t, marks[0])
			assert.Equal(t, marks[0], marks[1], "the second request is the first one again")
			stored, exists := fake.object(path)
			require.True(t, exists)
			assert.Equal(t, "firmware", stored.content)
		})

		t.Run("a write whose answer got lost is the object of its writer, "+name, func(t *testing.T) {
			fake := newFakeObjects()
			fake.loseAnswers = 1
			objects := start(t, fake)

			info, err := objects.Put(ctx, key, strings.NewReader("firmware"), size, "application/octet-stream")
			require.NoError(t, err, "the object store refused the second request because of the object of the first")
			assert.Equal(t, files.ObjectInfo{
				Key:          key,
				Size:         8,
				ContentType:  "application/octet-stream",
				ETag:         fakeETag,
				LastModified: fakeLastModified,
			}, info)

			puts, _ := fake.sent()
			assert.Equal(t, []string{"firmware", "firmware"}, puts)
			stored, exists := fake.object(path)
			require.True(t, exists)
			assert.Equal(t, "firmware", stored.content)
		})
	}

	t.Run("the object of another writer stays, and the write is refused", func(t *testing.T) {
		for name, mark := range map[string]string{
			"with the mark of another call":                         "the-mark-of-another-call",
			"without a mark, as an upload with a pre-signed URL is": "",
		} {
			fake := newFakeObjects()
			fake.objects[path] = fakeObject{content: "theirs", contentType: "application/octet-stream", mark: mark}
			objects := start(t, fake)

			_, err := objects.Put(ctx, key, strings.NewReader("firmware"), 8, "application/octet-stream")
			require.ErrorIs(t, err, files.ErrObjectExists, name)
			stored, _ := fake.object(path)
			assert.Equal(t, "theirs", stored.content, name)
		}
	})

	t.Run("a write that the object store refuses fails with what it answered", func(t *testing.T) {
		fake := newFakeObjects()
		fake.refuse = "AccessDenied"
		objects := start(t, fake)

		_, err := objects.Put(ctx, key, strings.NewReader("firmware"), 8, "application/octet-stream")
		require.Error(t, err)
		require.NotErrorIs(t, err, files.ErrObjectExists)
		assert.Contains(t, err.Error(), "AccessDenied")
		_, exists := fake.object(path)
		assert.False(t, exists)
	})

	t.Run("every call has a mark of its own", func(t *testing.T) {
		fake := newFakeObjects()
		objects := start(t, fake)

		_, err := objects.Put(ctx, key, strings.NewReader("firmware"), 8, "")
		require.NoError(t, err)
		_, err = objects.Put(ctx, key+".sig", strings.NewReader("signature"), 9, "")
		require.NoError(t, err)

		_, marks := fake.sent()
		require.Len(t, marks, 2)
		assert.NotEmpty(t, marks[0])
		assert.NotEqual(t, marks[0], marks[1])
	})
}
