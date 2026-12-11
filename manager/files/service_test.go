// SPDX-License-Identifier: Apache-2.0

package files_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"testing"
	"testing/iotest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	clocktest "k8s.io/utils/clock/testing"

	"github.com/thoughtworks/maeve-csms/manager/files"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/store/inmemory"
)

const (
	// a signing key of the least length, which is a test value
	serviceSigningKey = "service-test-signing-key-32bytes"
	publicBaseURL     = "https://files.example.com"
	ftpHost           = "ftp.example.com:2121"
	stationKey        = "aaaa-CS001"
	commandOne        = "0193b2d5-0000-7000-8000-0000000000c1"
	commandTwo        = "0193b2d5-0000-7000-8000-0000000000c2"
)

var serviceStart = time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)

// presigningStore is the object store in memory with URLs as an S3 store signs them.
type presigningStore struct {
	*files.MemoryObjectStore
	gets, puts int
}

func presignedURL(key string, ttl time.Duration) string {
	return fmt.Sprintf("https://s3.example.com/bucket/%s?X-Amz-Algorithm=AWS4-HMAC-SHA256&X-Amz-Expires=%d&X-Amz-Signature=%s",
		key, int(ttl.Seconds()), strings.Repeat("ab", 32))
}

func (p *presigningStore) PresignGet(_ context.Context, key string, ttl time.Duration) (string, error) {
	p.gets++
	return presignedURL(key, ttl), nil
}

func (p *presigningStore) PresignPut(_ context.Context, key string, ttl time.Duration) (string, map[string]string, error) {
	p.puts++
	return presignedURL(key, ttl), map[string]string{"If-None-Match": "*"}, nil
}

// brokenDeletes is an object store that cannot delete the keys that contain a text.
type brokenDeletes struct {
	files.ObjectStore
	mu      sync.Mutex
	failFor string
}

func (b *brokenDeletes) Delete(ctx context.Context, key string) error {
	b.mu.Lock()
	failFor := b.failFor
	b.mu.Unlock()
	if failFor != "" && strings.Contains(key, failFor) {
		return errors.New("the object store is down")
	}
	return b.ObjectStore.Delete(ctx, key)
}

type serviceFixture struct {
	*files.Service
	engine  *inmemory.Store
	objects *files.MemoryObjectStore
	clock   *clocktest.FakeClock
}

type fixtureOption func(cfg *files.Config, objects *files.ObjectStore)

func withConfig(change func(cfg *files.Config)) fixtureOption {
	return func(cfg *files.Config, _ *files.ObjectStore) { change(cfg) }
}

func withObjects(wrap func(memory *files.MemoryObjectStore) files.ObjectStore) fixtureOption {
	return func(_ *files.Config, objects *files.ObjectStore) {
		*objects = wrap((*objects).(*files.MemoryObjectStore))
	}
}

func serviceConfig() files.Config {
	return files.Config{
		PublicBaseURL:         publicBaseURL,
		SigningKey:            files.Secret(serviceSigningKey),
		MaxFirmwareBytes:      64,
		MaxStationUploadBytes: 32,
		DownloadMode:          files.URLModePresigned,
		OperatorUploadMode:    files.URLModePresigned,
		OperatorURLTTL:        15 * time.Minute,
		Retention: files.Retention{
			Diagnostics: 720 * time.Hour,
			Log:         240 * time.Hour,
			Firmware:    0,
			Pending:     48 * time.Hour,
		},
		FTPPublicHostName: ftpHost,
	}
}

func newFixture(t testing.TB, opts ...fixtureOption) *serviceFixture {
	t.Helper()
	fakeClock := clocktest.NewFakeClock(serviceStart)
	engine := inmemory.NewStore(fakeClock)
	putTenants(t, engine)
	memory := files.NewMemoryObjectStore()
	var objects files.ObjectStore = memory
	cfg := serviceConfig()
	for _, opt := range opts {
		opt(&cfg, &objects)
	}
	service, err := files.NewService(engine, objects, engine, fakeClock, cfg)
	require.NoError(t, err)
	return &serviceFixture{Service: service, engine: engine, objects: memory, clock: fakeClock}
}

func (f *serviceFixture) file(t testing.TB, id string) *store.FileRecord {
	t.Helper()
	record, err := f.engine.GetFile(context.Background(), id)
	require.NoError(t, err)
	return record
}

func sha256Hex(content string) string {
	sum := sha256.Sum256([]byte(content))
	return hex.EncodeToString(sum[:])
}

// tokenOf returns the id of the file that the token of an endpoint URL is for.
func tokenOf(t testing.TB, rawURL string, purpose files.Purpose, now time.Time) string {
	t.Helper()
	prefix := publicBaseURL + "/" + string(rune(purpose)) + "/"
	require.True(t, strings.HasPrefix(rawURL, prefix), rawURL)
	fileId, err := files.VerifyToken([]byte(serviceSigningKey), strings.TrimPrefix(rawURL, prefix), purpose, now)
	require.NoError(t, err)
	return fileId
}

// firmware creates a firmware image of an org that is available, with the content.
func (f *serviceFixture) firmware(t testing.TB, orgId, name, content string) *store.FileRecord {
	t.Helper()
	ctx := context.Background()
	record, _, err := f.CreateFirmwareUpload(ctx, files.NewFile{OrgId: orgId, FileName: name})
	require.NoError(t, err)
	record, err = f.ReceiveUpload(ctx, record.Id, strings.NewReader(content), "application/octet-stream", "")
	require.NoError(t, err)
	return record
}

// stationUpload creates a file of a kind that a charge station of an org has uploaded.
func (f *serviceFixture) stationUpload(t testing.TB, orgId string, kind store.FileKind, content string) *store.FileRecord {
	t.Helper()
	ctx := context.Background()
	record, err := f.CreateStationUpload(ctx, orgId, stationKey, kind, "")
	require.NoError(t, err)
	record, err = f.ReceiveUpload(ctx, record.Id, strings.NewReader(content), "", "")
	require.NoError(t, err)
	return record
}

func TestNewService(t *testing.T) {
	engine := inmemory.NewStore(clocktest.NewFakeClock(serviceStart))
	objects := files.NewMemoryObjectStore()
	fakeClock := clocktest.NewFakeClock(serviceStart)

	_, err := files.NewService(engine, objects, engine, fakeClock, serviceConfig())
	require.NoError(t, err)

	_, err = files.NewService(nil, objects, engine, fakeClock, serviceConfig())
	require.Error(t, err)
	_, err = files.NewService(engine, nil, engine, fakeClock, serviceConfig())
	require.Error(t, err)
	_, err = files.NewService(engine, objects, nil, fakeClock, serviceConfig())
	require.Error(t, err)
	_, err = files.NewService(engine, objects, engine, nil, serviceConfig())
	require.Error(t, err)

	cfg := serviceConfig()
	cfg.SigningKey = files.Secret("too-short")
	_, err = files.NewService(engine, objects, engine, fakeClock, cfg)
	require.ErrorContains(t, err, "signing key")
	assert.NotContains(t, err.Error(), "too-short")
}

func TestCreateFirmwareUpload(t *testing.T) {
	ctx := context.Background()

	t.Run("through the endpoint of the manager when the object store cannot pre-sign", func(t *testing.T) {
		f := newFixture(t)
		createdBy, jti := "user:alice", "jti-1"
		record, target, err := f.CreateFirmwareUpload(ctx, files.NewFile{
			OrgId: orgC1, FileName: "fw 1.0.bin", Metadata: []byte(`{"version":"1.0"}`), CreatedBy: &createdBy, Jti: &jti,
		})
		require.NoError(t, err)

		assert.Equal(t, orgC1, record.OrgId)
		assert.Equal(t, store.FileKindFirmware, record.Kind)
		assert.Equal(t, store.FileStatusPending, record.Status)
		assert.Equal(t, "fw 1.0.bin", record.FileName)
		assert.Equal(t, orgC1+"/firmware/2026/03/"+record.Id+"/fw_1.0.bin", record.ObjectKey)
		assert.Equal(t, serviceStart, record.CreatedAt)
		require.NotNil(t, record.ExpiresAt)
		assert.Equal(t, serviceStart.Add(48*time.Hour), *record.ExpiresAt, "deleted when the upload does not come")
		assert.Equal(t, &createdBy, record.CreatedBy)
		assert.Equal(t, &jti, record.Jti)
		assert.Nil(t, record.StationKey)
		assert.Equal(t, record, f.file(t, record.Id))

		assert.Equal(t, "PUT", target.Method)
		assert.Empty(t, target.Headers)
		assert.Equal(t, serviceStart.Add(15*time.Minute), target.ExpiresAt)
		assert.Equal(t, record.Id, tokenOf(t, target.URL, files.PurposeUpload, serviceStart))
		_, err = files.VerifyToken([]byte(serviceSigningKey), strings.TrimPrefix(target.URL, publicBaseURL+"/u/"), files.PurposeUpload, target.ExpiresAt)
		require.ErrorIs(t, err, files.ErrTokenExpired, "the token ends with the URL")
		assert.Empty(t, f.objects.Keys(), "nothing is stored before the upload")
	})

	t.Run("to a pre-signed URL of the object store", func(t *testing.T) {
		presigning := &presigningStore{}
		f := newFixture(t, withObjects(func(memory *files.MemoryObjectStore) files.ObjectStore {
			presigning.MemoryObjectStore = memory
			return presigning
		}))
		record, target, err := f.CreateFirmwareUpload(ctx, files.NewFile{OrgId: orgP, FileName: "fw.bin"})
		require.NoError(t, err)
		assert.Equal(t, presignedURL(record.ObjectKey, 15*time.Minute), target.URL)
		assert.Equal(t, map[string]string{"If-None-Match": "*"}, target.Headers, "the upload cannot replace an object")
		assert.Equal(t, "PUT", target.Method)
		assert.Equal(t, serviceStart.Add(15*time.Minute), target.ExpiresAt)
	})

	t.Run("through the endpoint when the mode says so", func(t *testing.T) {
		presigning := &presigningStore{}
		f := newFixture(t,
			withConfig(func(cfg *files.Config) { cfg.OperatorUploadMode = files.URLModeEndpoint }),
			withObjects(func(memory *files.MemoryObjectStore) files.ObjectStore {
				presigning.MemoryObjectStore = memory
				return presigning
			}))
		record, target, err := f.CreateFirmwareUpload(ctx, files.NewFile{OrgId: orgP, FileName: "fw.bin"})
		require.NoError(t, err)
		assert.Equal(t, record.Id, tokenOf(t, target.URL, files.PurposeUpload, serviceStart))
		assert.Zero(t, presigning.puts)
	})

	t.Run("with a key prefix", func(t *testing.T) {
		f := newFixture(t, withConfig(func(cfg *files.Config) { cfg.KeyPrefix = "prod/files/" }))
		record, _, err := f.CreateFirmwareUpload(ctx, files.NewFile{OrgId: orgP, FileName: "../../x"})
		require.NoError(t, err)
		assert.True(t, strings.HasPrefix(record.ObjectKey, "prod/files/"+orgP+"/firmware/"), record.ObjectKey)
		assert.NotContains(t, record.ObjectKey, "..")
	})

	t.Run("what is announced is kept, the hash in lower case", func(t *testing.T) {
		f := newFixture(t)
		size, sum, contentType := int64(5), strings.ToUpper(sha256Hex("hello")), "application/x-firmware"
		record, _, err := f.CreateFirmwareUpload(ctx, files.NewFile{OrgId: orgP, FileName: "fw.bin", SizeBytes: &size, Sha256: &sum, ContentType: &contentType})
		require.NoError(t, err)
		assert.EqualValues(t, 5, *record.SizeBytes)
		assert.Equal(t, sha256Hex("hello"), *record.Sha256)
		assert.Equal(t, "application/x-firmware", *record.ContentType)
	})

	t.Run("refuses a file that cannot be", func(t *testing.T) {
		f := newFixture(t)
		tooLarge, zero, negative, largest := int64(65), int64(0), int64(-1), int64(64)
		badSum, shortSum := strings.Repeat("z", 64), "abc"
		for name, tc := range map[string]struct {
			in   files.NewFile
			want error
		}{
			"larger than firmware may be": {files.NewFile{OrgId: orgP, FileName: "fw.bin", SizeBytes: &tooLarge}, files.ErrFileTooLarge},
			"no bytes":                    {files.NewFile{OrgId: orgP, FileName: "fw.bin", SizeBytes: &zero}, files.ErrInvalidFile},
			"a negative size":             {files.NewFile{OrgId: orgP, FileName: "fw.bin", SizeBytes: &negative}, files.ErrInvalidFile},
			"a hash that is no hex":       {files.NewFile{OrgId: orgP, FileName: "fw.bin", Sha256: &badSum}, files.ErrInvalidFile},
			"a hash that is too short":    {files.NewFile{OrgId: orgP, FileName: "fw.bin", Sha256: &shortSum}, files.ErrInvalidFile},
			"no name":                     {files.NewFile{OrgId: orgP}, files.ErrInvalidFile},
			"a name that is too long":     {files.NewFile{OrgId: orgP, FileName: strings.Repeat("a", 256)}, files.ErrInvalidFile},
			"no org":                      {files.NewFile{FileName: "fw.bin"}, files.ErrInvalidFile},
			"an org that is no id":        {files.NewFile{OrgId: "../" + orgP, FileName: "fw.bin"}, files.ErrInvalidFile},
			"metadata that is no object":  {files.NewFile{OrgId: orgP, FileName: "fw.bin", Metadata: []byte(`[1]`)}, files.ErrInvalidFile},
		} {
			record, target, err := f.CreateFirmwareUpload(ctx, tc.in)
			require.ErrorIs(t, err, tc.want, name)
			assert.Nil(t, record, name)
			assert.Zero(t, target, name)
		}
		// the limit itself is allowed
		_, _, err := f.CreateFirmwareUpload(ctx, files.NewFile{OrgId: orgP, FileName: "fw.bin", SizeBytes: &largest})
		require.NoError(t, err)
		listed, _, err := f.engine.ListFiles(ctx, store.FileFilter{OrgIds: []string{orgP}})
		require.NoError(t, err)
		assert.Len(t, listed, 1, "a file that was refused leaves no record")
	})
}

func TestCompleteUpload(t *testing.T) {
	ctx := context.Background()
	newPresigning := func(t *testing.T) *serviceFixture {
		return newFixture(t, withObjects(func(memory *files.MemoryObjectStore) files.ObjectStore {
			return &presigningStore{MemoryObjectStore: memory}
		}))
	}
	// what the operator does with the pre-signed URL
	put := func(t *testing.T, f *serviceFixture, record *store.FileRecord, content, contentType string) {
		t.Helper()
		_, err := f.objects.Put(ctx, record.ObjectKey, strings.NewReader(content), int64(len(content)), contentType)
		require.NoError(t, err)
	}

	t.Run("makes the file available with its size and its hash", func(t *testing.T) {
		f := newPresigning(t)
		record, _, err := f.CreateFirmwareUpload(ctx, files.NewFile{OrgId: orgP, FileName: "fw.bin"})
		require.NoError(t, err)
		put(t, f, record, "firmware image", "application/x-firmware")
		f.clock.Step(time.Minute)

		completed, err := f.CompleteUpload(ctx, record.Id)
		require.NoError(t, err)
		assert.Equal(t, store.FileStatusAvailable, completed.Status)
		assert.EqualValues(t, 14, *completed.SizeBytes)
		assert.Equal(t, sha256Hex("firmware image"), *completed.Sha256)
		assert.Equal(t, "application/x-firmware", *completed.ContentType, "what the object store says, when nothing was announced")
		assert.Equal(t, serviceStart.Add(time.Minute), *completed.UploadedAt)
		assert.Nil(t, completed.ExpiresAt, "firmware is kept until it is deleted")
		assert.Equal(t, "fw.bin", completed.FileName)
		assert.Equal(t, completed, f.file(t, record.Id))

		t.Run("and doing it again changes nothing", func(t *testing.T) {
			f.clock.Step(time.Hour)
			again, err := f.CompleteUpload(ctx, record.Id)
			require.NoError(t, err)
			assert.Equal(t, completed, again)
		})
	})

	t.Run("with what was announced, when the content is that", func(t *testing.T) {
		f := newPresigning(t)
		size, sum, contentType := int64(5), sha256Hex("hello"), "application/x-announced"
		record, _, err := f.CreateFirmwareUpload(ctx, files.NewFile{OrgId: orgP, FileName: "fw.bin", SizeBytes: &size, Sha256: &sum, ContentType: &contentType})
		require.NoError(t, err)
		put(t, f, record, "hello", "application/x-sent")
		completed, err := f.CompleteUpload(ctx, record.Id)
		require.NoError(t, err)
		assert.Equal(t, "application/x-announced", *completed.ContentType)
	})

	t.Run("content that has not arrived leaves the file waiting", func(t *testing.T) {
		f := newPresigning(t)
		record, _, err := f.CreateFirmwareUpload(ctx, files.NewFile{OrgId: orgP, FileName: "fw.bin"})
		require.NoError(t, err)
		_, err = f.CompleteUpload(ctx, record.Id)
		require.ErrorIs(t, err, files.ErrObjectNotFound)
		assert.Equal(t, store.FileStatusPending, f.file(t, record.Id).Status)

		// and it can still be completed when the content is there
		put(t, f, record, "late", "")
		completed, err := f.CompleteUpload(ctx, record.Id)
		require.NoError(t, err)
		assert.Equal(t, store.FileStatusAvailable, completed.Status)
		assert.Nil(t, completed.ContentType)
	})

	t.Run("content that is not what was announced fails the file and is deleted", func(t *testing.T) {
		size, otherSize, sum := int64(5), int64(6), sha256Hex("hello")
		for name, tc := range map[string]struct {
			in      files.NewFile
			content string
			want    error
		}{
			"another hash":                {files.NewFile{Sha256: &sum}, "hullo", files.ErrContentMismatch},
			"another size":                {files.NewFile{SizeBytes: &otherSize}, "hello", files.ErrContentMismatch},
			"the size but not the hash":   {files.NewFile{SizeBytes: &size, Sha256: &sum}, "hullo", files.ErrContentMismatch},
			"larger than firmware may be": {files.NewFile{}, strings.Repeat("x", 65), files.ErrFileTooLarge},
			"nothing":                     {files.NewFile{}, "", files.ErrEmptyUpload},
		} {
			t.Run(name, func(t *testing.T) {
				f := newPresigning(t)
				tc.in.OrgId, tc.in.FileName = orgP, "fw.bin"
				record, _, err := f.CreateFirmwareUpload(ctx, tc.in)
				require.NoError(t, err)
				put(t, f, record, tc.content, "")

				_, err = f.CompleteUpload(ctx, record.Id)
				require.ErrorIs(t, err, tc.want)
				assert.Equal(t, store.FileStatusFailed, f.file(t, record.Id).Status)
				assert.Empty(t, f.objects.Keys(), "what does not belong to the file is not kept")

				_, err = f.CompleteUpload(ctx, record.Id)
				require.ErrorIs(t, err, files.ErrUploadNotAccepted, "a file that failed is not completed later")
			})
		}
	})

	t.Run("the largest firmware that may be", func(t *testing.T) {
		f := newPresigning(t)
		record, _, err := f.CreateFirmwareUpload(ctx, files.NewFile{OrgId: orgP, FileName: "fw.bin"})
		require.NoError(t, err)
		put(t, f, record, strings.Repeat("x", 64), "")
		completed, err := f.CompleteUpload(ctx, record.Id)
		require.NoError(t, err)
		assert.EqualValues(t, 64, *completed.SizeBytes)
	})

	t.Run("a file that is not there, and one that was deleted", func(t *testing.T) {
		f := newPresigning(t)
		_, err := f.CompleteUpload(ctx, "0193b2d5-0000-7000-8000-00000000dead")
		require.ErrorIs(t, err, store.ErrNotFound)
		_, err = f.CompleteUpload(ctx, "not-an-id")
		require.ErrorIs(t, err, store.ErrNotFound)

		record, _, err := f.CreateFirmwareUpload(ctx, files.NewFile{OrgId: orgP, FileName: "fw.bin"})
		require.NoError(t, err)
		require.NoError(t, f.Delete(ctx, record.Id))
		_, err = f.CompleteUpload(ctx, record.Id)
		require.ErrorIs(t, err, files.ErrUploadNotAccepted)
	})
}

func TestStationUploadIsReceived(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)

	record, err := f.CreateStationUpload(ctx, orgC1, stationKey, store.FileKindDiagnostics, commandOne)
	require.NoError(t, err)
	assert.Equal(t, orgC1, record.OrgId)
	assert.Equal(t, store.FileKindDiagnostics, record.Kind)
	assert.Equal(t, store.FileStatusPending, record.Status)
	assert.Equal(t, "aaaa-CS001-diagnostics-20260301T120000", record.FileName)
	assert.Equal(t, orgC1+"/diagnostics/2026/03/"+record.Id+"/aaaa-CS001-diagnostics-20260301T120000", record.ObjectKey)
	assert.Equal(t, stationKey, *record.StationKey)
	assert.Equal(t, commandOne, *record.CommandId)
	assert.Equal(t, serviceStart.Add(48*time.Hour), *record.ExpiresAt)
	assert.Nil(t, record.SizeBytes)

	f.clock.Step(10 * time.Minute)
	const content = "diagnostics of the station"
	received, err := f.ReceiveUpload(ctx, record.Id, iotest.OneByteReader(strings.NewReader(content)), "application/gzip", "/var/log/diag-2026.tar.gz")
	require.NoError(t, err)
	assert.Equal(t, store.FileStatusAvailable, received.Status)
	assert.EqualValues(t, len(content), *received.SizeBytes)
	assert.Equal(t, sha256Hex(content), *received.Sha256)
	assert.Equal(t, "diag-2026.tar.gz", received.FileName, "the name that the station gave, without its folders")
	assert.Equal(t, "application/gzip", *received.ContentType)
	assert.Equal(t, serviceStart.Add(10*time.Minute), *received.UploadedAt)
	assert.Equal(t, serviceStart.Add(10*time.Minute+720*time.Hour), *received.ExpiresAt, "kept as long as diagnostics are")
	assert.Equal(t, record.ObjectKey, received.ObjectKey, "the key does not follow the name")
	assert.Equal(t, received, f.file(t, record.Id))

	stored, info := readObject(t, f.objects, record.ObjectKey, -1, -1)
	assert.Equal(t, content, string(stored))
	assert.Equal(t, "application/gzip", info.ContentType)

	t.Run("a second upload is not accepted and changes nothing", func(t *testing.T) {
		_, err := f.ReceiveUpload(ctx, record.Id, strings.NewReader("something else"), "text/plain", "other.txt")
		require.ErrorIs(t, err, files.ErrUploadNotAccepted)
		assert.Equal(t, received, f.file(t, record.Id))
		stored, _ := readObject(t, f.objects, record.ObjectKey, -1, -1)
		assert.Equal(t, content, string(stored))
	})

	t.Run("a log is kept as long as logs are, and keeps its name when the station gives none", func(t *testing.T) {
		logFile, err := f.CreateStationUpload(ctx, orgC1, stationKey, store.FileKindLog, "")
		require.NoError(t, err)
		assert.Nil(t, logFile.CommandId)
		received, err := f.ReceiveUpload(ctx, logFile.Id, strings.NewReader("log"), "", "")
		require.NoError(t, err)
		assert.Equal(t, logFile.FileName, received.FileName)
		assert.Nil(t, received.ContentType)
		assert.Equal(t, f.clock.Now().Add(240*time.Hour), *received.ExpiresAt)
	})

	t.Run("a name that cannot be kept is not taken", func(t *testing.T) {
		for _, name := range []string{"..", "/", "dir/", "a\x00b", strings.Repeat("n", 300)} {
			file, err := f.CreateStationUpload(ctx, orgC1, stationKey, store.FileKindLog, "")
			require.NoError(t, err)
			received, err := f.ReceiveUpload(ctx, file.Id, strings.NewReader("log"), strings.Repeat("t", 300), name)
			require.NoError(t, err, "%q", name)
			assert.Equal(t, file.FileName, received.FileName)
			assert.Nil(t, received.ContentType, "and neither a content type that is too long")
		}
	})

	t.Run("a file that is not there", func(t *testing.T) {
		_, err := f.ReceiveUpload(ctx, "0193b2d5-0000-7000-8000-00000000dead", strings.NewReader("x"), "", "")
		require.ErrorIs(t, err, store.ErrNotFound)
	})
}

func TestCreateStationUploadRefuses(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	for name, tc := range map[string]struct {
		orgId, station, command string
		kind                    store.FileKind
		want                    error
	}{
		"firmware, which an operator uploads": {orgP, stationKey, "", store.FileKindFirmware, files.ErrInvalidFile},
		"a kind that is not known":            {orgP, stationKey, "", "export", files.ErrUnknownKind},
		"no kind":                             {orgP, stationKey, "", "", files.ErrUnknownKind},
		"no charge station":                   {orgP, "", "", store.FileKindLog, files.ErrInvalidFile},
		"a station key that is too long":      {orgP, strings.Repeat("s", 81), "", store.FileKindLog, files.ErrInvalidFile},
		"an org that is no id":                {"p", stationKey, "", store.FileKindLog, files.ErrInvalidFile},
		"a command that is no id":             {orgP, stationKey, "42", store.FileKindLog, files.ErrInvalidFile},
	} {
		record, err := f.CreateStationUpload(ctx, tc.orgId, tc.station, tc.kind, tc.command)
		require.ErrorIs(t, err, tc.want, name)
		assert.Nil(t, record, name)
	}

	t.Run("the name of a station cannot leave the org in the key", func(t *testing.T) {
		record, err := f.CreateStationUpload(ctx, orgP, "../../"+orgX+"/CS1", store.FileKindLog, "")
		require.NoError(t, err)
		assert.True(t, strings.HasPrefix(record.ObjectKey, orgP+"/log/2026/03/"+record.Id+"/"), record.ObjectKey)
		assert.NotContains(t, record.ObjectKey, "..")
		assert.Equal(t, 5, strings.Count(record.ObjectKey, "/"))
	})
}

func TestReceiveUploadLimitsTheSizePerKind(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t) // 64 bytes of firmware, 32 bytes of a station upload

	upload := func(kind store.FileKind, size int) (*store.FileRecord, error) {
		var record *store.FileRecord
		var err error
		if kind == store.FileKindFirmware {
			record, _, err = f.CreateFirmwareUpload(ctx, files.NewFile{OrgId: orgP, FileName: "fw.bin"})
		} else {
			record, err = f.CreateStationUpload(ctx, orgP, stationKey, kind, "")
		}
		require.NoError(t, err)
		_, err = f.ReceiveUpload(ctx, record.Id, strings.NewReader(strings.Repeat("x", size)), "", "")
		return f.file(t, record.Id), err
	}

	for _, tc := range []struct {
		kind store.FileKind
		size int
		ok   bool
	}{
		{store.FileKindDiagnostics, 32, true}, {store.FileKindDiagnostics, 33, false},
		{store.FileKindLog, 32, true}, {store.FileKindLog, 33, false}, {store.FileKindLog, 5000, false},
		{store.FileKindFirmware, 33, true}, {store.FileKindFirmware, 64, true}, {store.FileKindFirmware, 65, false},
	} {
		record, err := upload(tc.kind, tc.size)
		if tc.ok {
			require.NoError(t, err, "%s of %d bytes", tc.kind, tc.size)
			assert.Equal(t, store.FileStatusAvailable, record.Status)
			continue
		}
		require.ErrorIs(t, err, files.ErrFileTooLarge, "%s of %d bytes", tc.kind, tc.size)
		assert.Equal(t, store.FileStatusFailed, record.Status)
		assert.Nil(t, record.SizeBytes)
		_, err = f.objects.Stat(ctx, record.ObjectKey)
		require.ErrorIs(t, err, files.ErrObjectNotFound, "what arrived of a file that is too large is deleted")
	}

	t.Run("an upload without an end is cut off at the limit", func(t *testing.T) {
		record, err := f.CreateStationUpload(ctx, orgP, stationKey, store.FileKindLog, "")
		require.NoError(t, err)
		endless := &countingReader{}
		_, err = f.ReceiveUpload(ctx, record.Id, endless, "", "")
		require.ErrorIs(t, err, files.ErrFileTooLarge)
		assert.LessOrEqual(t, endless.read, int64(33), "one byte more than the limit is read, and no more")
	})
}

// countingReader gives zeros without an end and counts them.
type countingReader struct{ read int64 }

func (c *countingReader) Read(p []byte) (int, error) {
	clear(p)
	c.read += int64(len(p))
	return len(p), nil
}

func TestReceiveUploadFailsTheFile(t *testing.T) {
	ctx := context.Background()

	t.Run("without content", func(t *testing.T) {
		f := newFixture(t)
		record, err := f.CreateStationUpload(ctx, orgP, stationKey, store.FileKindLog, "")
		require.NoError(t, err)
		_, err = f.ReceiveUpload(ctx, record.Id, strings.NewReader(""), "", "")
		require.ErrorIs(t, err, files.ErrEmptyUpload)
		assert.Equal(t, store.FileStatusFailed, f.file(t, record.Id).Status)
		assert.Empty(t, f.objects.Keys())
	})

	t.Run("when the sender goes away, and takes no second upload", func(t *testing.T) {
		f := newFixture(t)
		record, err := f.CreateStationUpload(ctx, orgP, stationKey, store.FileKindLog, "")
		require.NoError(t, err)
		gone := errors.New("connection reset")
		_, err = f.ReceiveUpload(ctx, record.Id, io.MultiReader(strings.NewReader("half of"), iotest.ErrReader(gone)), "", "")
		require.ErrorIs(t, err, gone)
		failed := f.file(t, record.Id)
		assert.Equal(t, store.FileStatusFailed, failed.Status)
		assert.Nil(t, failed.SizeBytes)
		assert.Nil(t, failed.Sha256)
		assert.NotNil(t, failed.ExpiresAt, "the retention still deletes its record")
		assert.Empty(t, f.objects.Keys())

		_, err = f.ReceiveUpload(ctx, record.Id, strings.NewReader("the whole file"), "", "")
		require.ErrorIs(t, err, files.ErrUploadNotAccepted)
		assert.Empty(t, f.objects.Keys())
	})

	t.Run("when the request is cancelled, the file is still put right", func(t *testing.T) {
		f := newFixture(t)
		record, err := f.CreateStationUpload(ctx, orgP, stationKey, store.FileKindLog, "")
		require.NoError(t, err)
		cancelled, cancel := context.WithCancel(ctx)
		// the sender goes away after the first bytes
		reader := io.MultiReader(strings.NewReader("half of"), readerFunc(func([]byte) (int, error) {
			cancel()
			return 0, cancelled.Err()
		}))
		_, err = f.ReceiveUpload(cancelled, record.Id, reader, "", "")
		require.ErrorIs(t, err, context.Canceled)
		assert.Equal(t, store.FileStatusFailed, f.file(t, record.Id).Status)
		assert.Empty(t, f.objects.Keys())
	})

	t.Run("with content that is not what was announced", func(t *testing.T) {
		f := newFixture(t, withConfig(func(cfg *files.Config) { cfg.OperatorUploadMode = files.URLModeEndpoint }))
		size, sum := int64(5), sha256Hex("hello")
		for name, content := range map[string]string{"another hash": "hullo", "another size": "hello!"} {
			record, _, err := f.CreateFirmwareUpload(ctx, files.NewFile{OrgId: orgP, FileName: "fw.bin", SizeBytes: &size, Sha256: &sum})
			require.NoError(t, err)
			_, err = f.ReceiveUpload(ctx, record.Id, strings.NewReader(content), "", "")
			require.ErrorIs(t, err, files.ErrContentMismatch, name)
			assert.Equal(t, store.FileStatusFailed, f.file(t, record.Id).Status)
			assert.Empty(t, f.objects.Keys())
		}
		record, _, err := f.CreateFirmwareUpload(ctx, files.NewFile{OrgId: orgP, FileName: "fw.bin", SizeBytes: &size, Sha256: &sum})
		require.NoError(t, err)
		received, err := f.ReceiveUpload(ctx, record.Id, strings.NewReader("hello"), "", "")
		require.NoError(t, err)
		assert.Equal(t, store.FileStatusAvailable, received.Status)
	})
}

type readerFunc func(p []byte) (int, error)

func (r readerFunc) Read(p []byte) (int, error) { return r(p) }

func TestReceiveUploadTakesOneUpload(t *testing.T) {
	ctx := context.Background()

	t.Run("of uploads at the same time one is accepted", func(t *testing.T) {
		f := newFixture(t)
		record, err := f.CreateStationUpload(ctx, orgP, stationKey, store.FileKindLog, "")
		require.NoError(t, err)

		const uploads = 12
		var wg sync.WaitGroup
		errs := make([]error, uploads)
		for i := 0; i < uploads; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				_, errs[i] = f.ReceiveUpload(ctx, record.Id, strings.NewReader(fmt.Sprintf("content of upload %02d", i)), "", "")
			}()
		}
		wg.Wait()

		winner := -1
		for i, err := range errs {
			if err == nil {
				require.Equal(t, -1, winner, "two uploads were accepted")
				winner = i
				continue
			}
			require.ErrorIs(t, err, files.ErrUploadNotAccepted)
		}
		require.NotEqual(t, -1, winner)
		available := f.file(t, record.Id)
		assert.Equal(t, store.FileStatusAvailable, available.Status)
		content := fmt.Sprintf("content of upload %02d", winner)
		assert.Equal(t, sha256Hex(content), *available.Sha256, "the hash is that of the content that is stored")
		stored, _ := readObject(t, f.objects, record.ObjectKey, -1, -1)
		assert.Equal(t, content, string(stored))
	})

	t.Run("content that waits to be completed is not replaced", func(t *testing.T) {
		f := newFixture(t, withObjects(func(memory *files.MemoryObjectStore) files.ObjectStore {
			return &presigningStore{MemoryObjectStore: memory}
		}))
		record, _, err := f.CreateFirmwareUpload(ctx, files.NewFile{OrgId: orgP, FileName: "fw.bin"})
		require.NoError(t, err)
		_, err = f.objects.Put(ctx, record.ObjectKey, strings.NewReader("sent to the object store"), -1, "")
		require.NoError(t, err)

		_, err = f.ReceiveUpload(ctx, record.Id, strings.NewReader("sent to the endpoint"), "", "")
		require.ErrorIs(t, err, files.ErrUploadNotAccepted)
		assert.Equal(t, store.FileStatusPending, f.file(t, record.Id).Status, "the file is not failed: its content is there")

		completed, err := f.CompleteUpload(ctx, record.Id)
		require.NoError(t, err)
		assert.Equal(t, sha256Hex("sent to the object store"), *completed.Sha256)
	})

	t.Run("an upload that ends after its file was deleted leaves nothing", func(t *testing.T) {
		f := newFixture(t)
		record, err := f.CreateStationUpload(ctx, orgP, stationKey, store.FileKindLog, "")
		require.NoError(t, err)

		// the file is deleted while the content is on its way
		reader := io.MultiReader(strings.NewReader("the first half, "), readerFunc(func([]byte) (int, error) {
			require.NoError(t, f.Delete(ctx, record.Id))
			return 0, io.EOF
		}))
		_, err = f.ReceiveUpload(ctx, record.Id, reader, "", "")
		require.ErrorIs(t, err, files.ErrUploadNotAccepted)
		assert.Equal(t, store.FileStatusDeleted, f.file(t, record.Id).Status)
		assert.Empty(t, f.objects.Keys(), "no object without a file")
	})

	t.Run("an upload that ends after another upload failed the file leaves nothing", func(t *testing.T) {
		f := newFixture(t)
		record, err := f.CreateStationUpload(ctx, orgP, stationKey, store.FileKindLog, "")
		require.NoError(t, err)

		reader := io.MultiReader(strings.NewReader("the first half, "), readerFunc(func([]byte) (int, error) {
			_, err := f.ReceiveUpload(ctx, record.Id, strings.NewReader(""), "", "")
			require.ErrorIs(t, err, files.ErrEmptyUpload)
			return 0, io.EOF
		}))
		_, err = f.ReceiveUpload(ctx, record.Id, reader, "", "")
		require.ErrorIs(t, err, files.ErrUploadNotAccepted)
		assert.Equal(t, store.FileStatusFailed, f.file(t, record.Id).Status)
		assert.Empty(t, f.objects.Keys())
	})

	t.Run("an upload that fails after another one was accepted does not take its content", func(t *testing.T) {
		f := newFixture(t)
		record, err := f.CreateStationUpload(ctx, orgP, stationKey, store.FileKindLog, "")
		require.NoError(t, err)

		gone := errors.New("connection reset")
		reader := io.MultiReader(strings.NewReader("the first half, "), readerFunc(func([]byte) (int, error) {
			_, err := f.ReceiveUpload(ctx, record.Id, strings.NewReader("the one that made it"), "", "")
			require.NoError(t, err)
			return 0, gone
		}))
		_, err = f.ReceiveUpload(ctx, record.Id, reader, "", "")
		require.ErrorIs(t, err, gone)
		available := f.file(t, record.Id)
		assert.Equal(t, store.FileStatusAvailable, available.Status)
		stored, _ := readObject(t, f.objects, record.ObjectKey, -1, -1)
		assert.Equal(t, "the one that made it", string(stored))
	})
}

func TestStationUploadURL(t *testing.T) {
	ctx := context.Background()

	t.Run("https is the endpoint of the manager with a token", func(t *testing.T) {
		f := newFixture(t)
		record, err := f.CreateStationUpload(ctx, orgC1, stationKey, store.FileKindDiagnostics, commandOne)
		require.NoError(t, err)

		uploadURL, err := f.StationUploadURL(ctx, record, store.TransferProtocolHTTPS, 2*time.Hour)
		require.NoError(t, err)
		assert.Equal(t, record.Id, tokenOf(t, uploadURL, files.PurposeUpload, serviceStart.Add(2*time.Hour-time.Second)))
		_, err = files.VerifyToken([]byte(serviceSigningKey), strings.TrimPrefix(uploadURL, publicBaseURL+"/u/"), files.PurposeUpload, serviceStart.Add(2*time.Hour))
		require.ErrorIs(t, err, files.ErrTokenExpired)
		_, err = files.VerifyToken([]byte(serviceSigningKey), strings.TrimPrefix(uploadURL, publicBaseURL+"/u/"), files.PurposeDownload, serviceStart)
		require.ErrorIs(t, err, files.ErrTokenInvalid, "a token for an upload downloads nothing")
		assert.LessOrEqual(t, len(uploadURL), 255, "fits into the location of a command")

		require.NotNil(t, record.UploadProtocol, "the record of the caller is updated")
		assert.Equal(t, store.TransferProtocolHTTPS, *record.UploadProtocol)
		assert.Equal(t, store.TransferProtocolHTTPS, *f.file(t, record.Id).UploadProtocol)
	})

	for _, protocol := range []store.TransferProtocol{store.TransferProtocolFTP, store.TransferProtocolFTPS} {
		t.Run(string(protocol)+" carries a credential of which the store has the hash only", func(t *testing.T) {
			f := newFixture(t)
			record, err := f.CreateStationUpload(ctx, orgC1, stationKey, store.FileKindDiagnostics, commandOne)
			require.NoError(t, err)

			uploadURL, err := f.StationUploadURL(ctx, record, protocol, time.Hour)
			require.NoError(t, err)
			parsed, err := url.Parse(uploadURL)
			require.NoError(t, err)
			assert.Equal(t, string(protocol), parsed.Scheme)
			assert.Equal(t, ftpHost, parsed.Host)
			assert.Equal(t, "/", parsed.Path)
			username := parsed.User.Username()
			password, _ := parsed.User.Password()
			assert.Regexp(t, regexp.MustCompile(`^u[a-z0-9]{11}$`), username)
			assert.Regexp(t, regexp.MustCompile(`^[A-Za-z0-9]{16}$`), password)
			assert.Equal(t, fmt.Sprintf("%s://%s:%s@%s/", protocol, username, password, ftpHost), uploadURL, "nothing in it is escaped")
			assert.Equal(t, protocol, *record.UploadProtocol)

			credential, err := f.engine.GetFileCredentialByUsername(ctx, username)
			require.NoError(t, err)
			assert.Equal(t, record.Id, credential.FileId)
			assert.Equal(t, orgC1, credential.OrgId)
			assert.Equal(t, stationKey, *credential.StationKey)
			assert.Equal(t, commandOne, *credential.CommandId)
			assert.Equal(t, store.FileCredentialUpload, credential.Purpose)
			assert.Equal(t, protocol, credential.Protocol)
			assert.Equal(t, serviceStart.Add(time.Hour), credential.ExpiresAt)
			assert.Nil(t, credential.UsedAt)
			require.NotNil(t, credential.SecretHash)
			assert.Equal(t, files.HashCredentialPassword(password), *credential.SecretHash)
			assert.NotContains(t, fmt.Sprintf("%+v", *credential), password, "the store has the hash and not the password")
			assert.True(t, files.CheckCredentialPassword(credential, password, serviceStart))
			assert.False(t, files.CheckCredentialPassword(credential, password, serviceStart.Add(time.Hour)), "not after its time")

			t.Run("and the next URL revokes it", func(t *testing.T) {
				nextURL, err := f.StationUploadURL(ctx, record, protocol, time.Hour)
				require.NoError(t, err)
				next, err := url.Parse(nextURL)
				require.NoError(t, err)
				assert.NotEqual(t, username, next.User.Username())
				nextPassword, _ := next.User.Password()
				assert.NotEqual(t, password, nextPassword)

				revoked, err := f.engine.GetFileCredentialByUsername(ctx, username)
				require.NoError(t, err)
				assert.Nil(t, revoked.SecretHash, "a revoked credential has no hash")
				assert.False(t, files.CheckCredentialPassword(revoked, password, serviceStart))
				require.ErrorIs(t, f.engine.MarkFileCredentialUsed(ctx, revoked.Id, serviceStart), store.ErrInvalidState)

				current, err := f.engine.GetFileCredentialByUsername(ctx, next.User.Username())
				require.NoError(t, err)
				assert.True(t, files.CheckCredentialPassword(current, nextPassword, serviceStart))
			})

			t.Run("and so does an https URL", func(t *testing.T) {
				latestURL, err := f.StationUploadURL(ctx, record, protocol, time.Hour)
				require.NoError(t, err)
				latest, err := url.Parse(latestURL)
				require.NoError(t, err)
				_, err = f.StationUploadURL(ctx, record, store.TransferProtocolHTTPS, time.Hour)
				require.NoError(t, err)
				revoked, err := f.engine.GetFileCredentialByUsername(ctx, latest.User.Username())
				require.NoError(t, err)
				assert.Nil(t, revoked.SecretHash)
			})
		})
	}

	t.Run("the user names of many URLs differ", func(t *testing.T) {
		f := newFixture(t)
		seen := map[string]bool{}
		for i := 0; i < 50; i++ {
			record, err := f.CreateStationUpload(ctx, orgC1, stationKey, store.FileKindLog, "")
			require.NoError(t, err)
			uploadURL, err := f.StationUploadURL(ctx, record, store.TransferProtocolFTP, time.Hour)
			require.NoError(t, err)
			parsed, err := url.Parse(uploadURL)
			require.NoError(t, err)
			require.False(t, seen[parsed.User.Username()])
			seen[parsed.User.Username()] = true
		}
	})

	t.Run("refuses", func(t *testing.T) {
		f := newFixture(t)
		pending, err := f.CreateStationUpload(ctx, orgC1, stationKey, store.FileKindLog, "")
		require.NoError(t, err)

		for name, ttl := range map[string]time.Duration{"no lifetime": 0, "a negative lifetime": -time.Second, "more than a week": 8 * 24 * time.Hour} {
			_, err := f.StationUploadURL(ctx, pending, store.TransferProtocolHTTPS, ttl)
			require.ErrorIs(t, err, files.ErrInvalidLifetime, name)
			_, err = f.StationUploadURL(ctx, pending, store.TransferProtocolFTP, ttl)
			require.ErrorIs(t, err, files.ErrInvalidLifetime, name)
		}
		for _, protocol := range []store.TransferProtocol{"", "http", "sftp", "HTTPS"} {
			_, err := f.StationUploadURL(ctx, pending, protocol, time.Hour)
			require.ErrorIs(t, err, files.ErrProtocolNotAvailable, "%q", protocol)
		}
		_, err = f.StationUploadURL(ctx, nil, store.TransferProtocolHTTPS, time.Hour)
		require.Error(t, err)

		uploaded := f.stationUpload(t, orgC1, store.FileKindLog, "log")
		firmware, _, err := f.CreateFirmwareUpload(ctx, files.NewFile{OrgId: orgC1, FileName: "fw.bin"})
		require.NoError(t, err)
		deleted, err := f.CreateStationUpload(ctx, orgC1, stationKey, store.FileKindLog, "")
		require.NoError(t, err)
		require.NoError(t, f.Delete(ctx, deleted.Id))
		for name, record := range map[string]*store.FileRecord{
			"a file that has its upload":         uploaded,
			"a file that an operator uploads":    firmware,
			"a file that was deleted":            deleted,
			"a record that claims to be pending": {Id: uploaded.Id, Status: store.FileStatusPending, StationKey: uploaded.StationKey},
			"a file that is not there":           {Id: "0193b2d5-0000-7000-8000-00000000dead"},
		} {
			for _, protocol := range []store.TransferProtocol{store.TransferProtocolHTTPS, store.TransferProtocolFTP} {
				_, err := f.StationUploadURL(ctx, record, protocol, time.Hour)
				require.Error(t, err, name)
				if record.Id != "0193b2d5-0000-7000-8000-00000000dead" {
					require.ErrorIs(t, err, files.ErrUploadNotAccepted, name)
				} else {
					require.ErrorIs(t, err, store.ErrNotFound, name)
				}
			}
		}
		_, err = f.engine.GetFileCredentialByUsername(ctx, "u")
		require.ErrorIs(t, err, store.ErrNotFound)
	})

	t.Run("no FTP without an FTP ingress", func(t *testing.T) {
		f := newFixture(t, withConfig(func(cfg *files.Config) { cfg.FTPPublicHostName = "" }))
		record, err := f.CreateStationUpload(ctx, orgC1, stationKey, store.FileKindLog, "")
		require.NoError(t, err)
		for _, protocol := range []store.TransferProtocol{store.TransferProtocolFTP, store.TransferProtocolFTPS} {
			_, err := f.StationUploadURL(ctx, record, protocol, time.Hour)
			require.ErrorIs(t, err, files.ErrProtocolNotAvailable)
		}
		assert.Nil(t, f.file(t, record.Id).UploadProtocol)
		_, err = f.StationUploadURL(ctx, record, store.TransferProtocolHTTPS, time.Hour)
		require.NoError(t, err)
	})
}

func TestDownloadURLOverHTTPS(t *testing.T) {
	ctx := context.Background()

	t.Run("the endpoint of the manager when the object store cannot pre-sign", func(t *testing.T) {
		f := newFixture(t)
		firmware := f.firmware(t, orgP, "fw.bin", "image")
		downloadURL, err := f.DownloadURL(ctx, firmware, files.DownloadOptions{ForOrgId: orgP, TTL: time.Hour, MaxLen: 255})
		require.NoError(t, err)
		assert.Equal(t, firmware.Id, tokenOf(t, downloadURL, files.PurposeDownload, serviceStart.Add(time.Hour-time.Second)))
		_, err = files.VerifyToken([]byte(serviceSigningKey), strings.TrimPrefix(downloadURL, publicBaseURL+"/d/"), files.PurposeUpload, serviceStart)
		require.ErrorIs(t, err, files.ErrTokenInvalid, "a token for a download uploads nothing")
	})

	presigning := func(t *testing.T, opts ...fixtureOption) (*serviceFixture, *presigningStore) {
		signer := &presigningStore{}
		opts = append(opts, withObjects(func(memory *files.MemoryObjectStore) files.ObjectStore {
			signer.MemoryObjectStore = memory
			return signer
		}))
		return newFixture(t, opts...), signer
	}

	t.Run("pre-signed by the object store", func(t *testing.T) {
		f, _ := presigning(t)
		firmware := f.firmware(t, orgP, "fw.bin", "image")
		downloadURL, err := f.DownloadURL(ctx, firmware, files.DownloadOptions{ForOrgId: orgP, TTL: time.Hour})
		require.NoError(t, err)
		assert.Equal(t, presignedURL(firmware.ObjectKey, time.Hour), downloadURL)

		// with room enough for it
		downloadURL, err = f.DownloadURL(ctx, firmware, files.DownloadOptions{Protocol: store.TransferProtocolHTTPS, ForOrgId: orgP, TTL: time.Hour, MaxLen: len(downloadURL)})
		require.NoError(t, err)
		assert.Equal(t, presignedURL(firmware.ObjectKey, time.Hour), downloadURL)
	})

	t.Run("the endpoint when the pre-signed URL is too long for the station", func(t *testing.T) {
		f, _ := presigning(t)
		firmware := f.firmware(t, orgP, "fw.bin", "image")
		require.Greater(t, len(presignedURL(firmware.ObjectKey, time.Hour)), 255)
		downloadURL, err := f.DownloadURL(ctx, firmware, files.DownloadOptions{ForOrgId: orgP, TTL: time.Hour, MaxLen: 255})
		require.NoError(t, err)
		assert.Equal(t, firmware.Id, tokenOf(t, downloadURL, files.PurposeDownload, serviceStart))
		assert.LessOrEqual(t, len(downloadURL), 255)
	})

	t.Run("the endpoint when the mode says so", func(t *testing.T) {
		f, signer := presigning(t, withConfig(func(cfg *files.Config) { cfg.DownloadMode = files.URLModeEndpoint }))
		firmware := f.firmware(t, orgP, "fw.bin", "image")
		downloadURL, err := f.DownloadURL(ctx, firmware, files.DownloadOptions{ForOrgId: orgP, TTL: time.Hour})
		require.NoError(t, err)
		assert.Equal(t, firmware.Id, tokenOf(t, downloadURL, files.PurposeDownload, serviceStart))
		assert.Zero(t, signer.gets)
	})

	t.Run("no URL fits", func(t *testing.T) {
		f, _ := presigning(t)
		firmware := f.firmware(t, orgP, "fw.bin", "image")
		_, err := f.DownloadURL(ctx, firmware, files.DownloadOptions{ForOrgId: orgP, TTL: time.Hour, MaxLen: 40})
		require.ErrorIs(t, err, files.ErrURLTooLong)
	})

	t.Run("a lifetime that is none", func(t *testing.T) {
		f := newFixture(t)
		firmware := f.firmware(t, orgP, "fw.bin", "image")
		for _, ttl := range []time.Duration{0, -time.Minute, 8 * 24 * time.Hour} {
			_, err := f.DownloadURL(ctx, firmware, files.DownloadOptions{ForOrgId: orgP, TTL: ttl})
			require.ErrorIs(t, err, files.ErrInvalidLifetime)
		}
	})

	t.Run("a protocol that is none", func(t *testing.T) {
		f := newFixture(t)
		firmware := f.firmware(t, orgP, "fw.bin", "image")
		for _, protocol := range []store.TransferProtocol{"http", "sftp", "file"} {
			_, err := f.DownloadURL(ctx, firmware, files.DownloadOptions{Protocol: protocol, ForOrgId: orgP, TTL: time.Hour})
			require.ErrorIs(t, err, files.ErrProtocolNotAvailable)
		}
	})
}

func TestDownloadURLIsForThoseWhoMayUseTheFile(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	firmwareP := f.firmware(t, orgP, "fw-p.bin", "image of p")
	firmwareC1 := f.firmware(t, orgC1, "fw-c1.bin", "image of c1")
	diagnosticsP := f.stationUpload(t, orgP, store.FileKindDiagnostics, "diagnostics of p")
	logC1 := f.stationUpload(t, orgC1, store.FileKindLog, "log of c1")
	all := []string{orgP, orgC1, orgC2, orgG, orgX, orgNone}

	for name, tc := range map[string]struct {
		file     *store.FileRecord
		usableBy []string
	}{
		"firmware of the top org":    {firmwareP, []string{orgP, orgC1, orgC2, orgG}},
		"firmware of a child":        {firmwareC1, []string{orgC1, orgG}},
		"diagnostics of the top org": {diagnosticsP, []string{orgP}},
		"a log of a child":           {logC1, []string{orgC1}},
	} {
		t.Run(name, func(t *testing.T) {
			for _, protocol := range []store.TransferProtocol{store.TransferProtocolHTTPS, store.TransferProtocolFTP, store.TransferProtocolFTPS} {
				for _, orgId := range all {
					downloadURL, err := f.DownloadURL(ctx, tc.file, files.DownloadOptions{Protocol: protocol, ForOrgId: orgId, TTL: time.Hour})
					usable := strings.Contains(strings.Join(tc.usableBy, " "), orgId)
					switch {
					case !usable:
						require.ErrorIs(t, err, files.ErrFileNotUsable, "%s for %s", protocol, orgId)
						assert.Empty(t, downloadURL)
					case protocol != store.TransferProtocolHTTPS && tc.file.Kind != store.FileKindFirmware:
						require.ErrorIs(t, err, files.ErrProtocolNotAvailable, "only firmware goes out over FTP")
						assert.Empty(t, downloadURL)
					default:
						require.NoError(t, err, "%s for %s", protocol, orgId)
						assert.NotEmpty(t, downloadURL)
					}
				}
			}
		})
	}

	t.Run("no credential was made for who may not use a file", func(t *testing.T) {
		for _, record := range []*store.FileRecord{firmwareP, firmwareC1, diagnosticsP, logC1} {
			// the credentials that exist act for orgs that may use the file
			n, err := f.engine.RevokeFileCredentials(ctx, record.Id, store.FileCredentialDownload, nil)
			require.NoError(t, err)
			switch record.Id {
			case firmwareP.Id:
				assert.Equal(t, 1, n, "each new one revoked the one before, for the same command")
			case firmwareC1.Id:
				assert.Equal(t, 1, n)
			default:
				assert.Zero(t, n)
			}
		}
	})

	t.Run("what the caller holds does not decide", func(t *testing.T) {
		forged := *diagnosticsP
		forged.OrgId, forged.Kind = orgC1, store.FileKindFirmware
		_, err := f.DownloadURL(ctx, &forged, files.DownloadOptions{ForOrgId: orgC1, TTL: time.Hour})
		require.ErrorIs(t, err, files.ErrFileNotUsable)
	})

	t.Run("a file that is not available is not usable, by its owner either", func(t *testing.T) {
		pending, _, err := f.CreateFirmwareUpload(ctx, files.NewFile{OrgId: orgP, FileName: "fw.bin"})
		require.NoError(t, err)
		failed, err := f.CreateStationUpload(ctx, orgP, stationKey, store.FileKindLog, "")
		require.NoError(t, err)
		_, err = f.ReceiveUpload(ctx, failed.Id, strings.NewReader(""), "", "")
		require.ErrorIs(t, err, files.ErrEmptyUpload)
		deleted := f.firmware(t, orgP, "old.bin", "old image")
		require.NoError(t, f.Delete(ctx, deleted.Id))
		// the record still says available
		require.Equal(t, store.FileStatusAvailable, deleted.Status)

		for name, record := range map[string]*store.FileRecord{
			"pending": pending, "failed": failed, "deleted": deleted,
			"not there": {Id: "0193b2d5-0000-7000-8000-00000000dead", OrgId: orgP, Kind: store.FileKindFirmware, Status: store.FileStatusAvailable},
			"no id":     {Id: "x", OrgId: orgP, Kind: store.FileKindFirmware, Status: store.FileStatusAvailable},
		} {
			for _, protocol := range []store.TransferProtocol{store.TransferProtocolHTTPS, store.TransferProtocolFTP} {
				_, err := f.DownloadURL(ctx, record, files.DownloadOptions{Protocol: protocol, ForOrgId: orgP, TTL: time.Hour})
				require.ErrorIs(t, err, files.ErrFileNotUsable, name)
			}
		}
	})

	t.Run("an org that is no id", func(t *testing.T) {
		for _, orgId := range []string{"", "*", "p"} {
			downloadURL, err := f.DownloadURL(ctx, firmwareP, files.DownloadOptions{ForOrgId: orgId, TTL: time.Hour})
			require.Error(t, err)
			assert.Empty(t, downloadURL)
		}
	})

	t.Run("a tenant store that fails hands out nothing", func(t *testing.T) {
		failure := errors.New("store is down")
		broken, err := files.NewService(f.engine, f.objects, &countingTenants{TenantStore: f.engine, err: failure}, f.clock, serviceConfig())
		require.NoError(t, err)
		for _, protocol := range []store.TransferProtocol{store.TransferProtocolHTTPS, store.TransferProtocolFTP} {
			downloadURL, err := broken.DownloadURL(ctx, firmwareP, files.DownloadOptions{Protocol: protocol, ForOrgId: orgC1, TTL: time.Hour})
			require.ErrorIs(t, err, failure)
			assert.Empty(t, downloadURL)
		}
		// the owner does not need the tenants
		_, err = broken.DownloadURL(ctx, firmwareP, files.DownloadOptions{ForOrgId: orgP, TTL: time.Hour})
		require.NoError(t, err)
	})
}

func TestDownloadURLOverFTP(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	firmware := f.firmware(t, orgP, "fw 2.0 (final).bin", "image")
	station, command := "bbbb-CS7", commandOne

	downloadURL, err := f.DownloadURL(ctx, firmware, files.DownloadOptions{
		Protocol: store.TransferProtocolFTP, TTL: 30 * time.Minute, ForOrgId: orgC1, StationKey: &station, CommandId: &command,
	})
	require.NoError(t, err)
	parsed, err := url.Parse(downloadURL)
	require.NoError(t, err)
	assert.Equal(t, "ftp", parsed.Scheme)
	assert.Equal(t, ftpHost, parsed.Host)
	assert.Equal(t, "/fw_2.0__final_.bin", parsed.Path, "the name of the file, as a station can ask for it")
	username := parsed.User.Username()
	password, _ := parsed.User.Password()
	assert.Regexp(t, regexp.MustCompile(`^d[a-z0-9]{11}$`), username)
	assert.Equal(t, fmt.Sprintf("ftp://%s:%s@%s/fw_2.0__final_.bin", username, password, ftpHost), downloadURL)

	credential, err := f.engine.GetFileCredentialByUsername(ctx, username)
	require.NoError(t, err)
	assert.Equal(t, firmware.Id, credential.FileId)
	assert.Equal(t, orgC1, credential.OrgId, "the credential acts for the org of the station, not for the owner")
	assert.Equal(t, station, *credential.StationKey)
	assert.Equal(t, command, *credential.CommandId)
	assert.Equal(t, store.FileCredentialDownload, credential.Purpose)
	assert.Equal(t, store.TransferProtocolFTP, credential.Protocol)
	assert.Equal(t, serviceStart.Add(30*time.Minute), credential.ExpiresAt)
	assert.Equal(t, files.HashCredentialPassword(password), *credential.SecretHash)
	assert.True(t, files.CheckCredentialPassword(credential, password, serviceStart))

	t.Run("a credential is used once", func(t *testing.T) {
		other := commandTwo
		onceURL, err := f.DownloadURL(ctx, firmware, files.DownloadOptions{Protocol: store.TransferProtocolFTPS, TTL: time.Hour, ForOrgId: orgG, CommandId: &other})
		require.NoError(t, err)
		once, err := url.Parse(onceURL)
		require.NoError(t, err)
		assert.Equal(t, "ftps", once.Scheme)
		oncePassword, _ := once.User.Password()
		stored, err := f.engine.GetFileCredentialByUsername(ctx, once.User.Username())
		require.NoError(t, err)
		require.True(t, files.CheckCredentialPassword(stored, oncePassword, serviceStart))
		require.NoError(t, f.engine.MarkFileCredentialUsed(ctx, stored.Id, serviceStart))
		require.ErrorIs(t, f.engine.MarkFileCredentialUsed(ctx, stored.Id, serviceStart), store.ErrInvalidState)

		used, err := f.engine.GetFileCredentialByUsername(ctx, once.User.Username())
		require.NoError(t, err)
		assert.Nil(t, used.SecretHash, "a used credential has no hash")
		assert.False(t, files.CheckCredentialPassword(used, oncePassword, serviceStart))

		// the credential of the other command is not touched by that
		untouched, err := f.engine.GetFileCredentialByUsername(ctx, username)
		require.NoError(t, err)
		assert.True(t, files.CheckCredentialPassword(untouched, password, serviceStart))
	})

	t.Run("the next URL for the command revokes the one before, and no other", func(t *testing.T) {
		other := commandTwo
		otherURL, err := f.DownloadURL(ctx, firmware, files.DownloadOptions{Protocol: store.TransferProtocolFTP, TTL: time.Hour, ForOrgId: orgC2, CommandId: &other})
		require.NoError(t, err)
		otherParsed, err := url.Parse(otherURL)
		require.NoError(t, err)

		nextURL, err := f.DownloadURL(ctx, firmware, files.DownloadOptions{Protocol: store.TransferProtocolFTP, TTL: time.Hour, ForOrgId: orgC1, CommandId: &command})
		require.NoError(t, err)
		next, err := url.Parse(nextURL)
		require.NoError(t, err)
		assert.NotEqual(t, username, next.User.Username())

		revoked, err := f.engine.GetFileCredentialByUsername(ctx, username)
		require.NoError(t, err)
		assert.Nil(t, revoked.SecretHash)
		kept, err := f.engine.GetFileCredentialByUsername(ctx, otherParsed.User.Username())
		require.NoError(t, err)
		assert.NotNil(t, kept.SecretHash, "the credential of another command stays")
	})

	t.Run("an upload credential of a file downloads nothing, by its purpose", func(t *testing.T) {
		pending, err := f.CreateStationUpload(ctx, orgC1, stationKey, store.FileKindLog, "")
		require.NoError(t, err)
		uploadURL, err := f.StationUploadURL(ctx, pending, store.TransferProtocolFTP, time.Hour)
		require.NoError(t, err)
		parsed, err := url.Parse(uploadURL)
		require.NoError(t, err)
		stored, err := f.engine.GetFileCredentialByUsername(ctx, parsed.User.Username())
		require.NoError(t, err)
		assert.Equal(t, store.FileCredentialUpload, stored.Purpose)
	})

	t.Run("refuses", func(t *testing.T) {
		diagnostics := f.stationUpload(t, orgP, store.FileKindDiagnostics, "diagnostics")
		logFile := f.stationUpload(t, orgP, store.FileKindLog, "log")
		for _, record := range []*store.FileRecord{diagnostics, logFile} {
			_, err := f.DownloadURL(ctx, record, files.DownloadOptions{Protocol: store.TransferProtocolFTP, TTL: time.Hour, ForOrgId: orgP})
			require.ErrorIs(t, err, files.ErrProtocolNotAvailable, "what a station uploaded is not offered over FTP")
		}

		// the sibling of the owner, and the parent of the owner
		firmwareC1 := f.firmware(t, orgC1, "fw-c1.bin", "image of c1")
		for _, orgId := range []string{orgC2, orgP, orgX} {
			_, err := f.DownloadURL(ctx, firmwareC1, files.DownloadOptions{Protocol: store.TransferProtocolFTP, TTL: time.Hour, ForOrgId: orgId, CommandId: &command})
			require.ErrorIs(t, err, files.ErrFileNotUsable)
		}
		n, err := f.engine.RevokeFileCredentials(ctx, firmwareC1.Id, store.FileCredentialDownload, &command)
		require.NoError(t, err)
		assert.Zero(t, n, "and no credential was made")

		notACommand := "42"
		_, err = f.DownloadURL(ctx, firmware, files.DownloadOptions{Protocol: store.TransferProtocolFTP, TTL: time.Hour, ForOrgId: orgP, CommandId: &notACommand})
		require.Error(t, err)

		_, err = f.DownloadURL(ctx, firmware, files.DownloadOptions{Protocol: store.TransferProtocolFTP, TTL: time.Hour, ForOrgId: orgP, MaxLen: 40})
		require.ErrorIs(t, err, files.ErrURLTooLong)
		n, err = f.engine.RevokeFileCredentials(ctx, firmware.Id, store.FileCredentialDownload, nil)
		require.NoError(t, err)
		assert.Zero(t, n, "no credential for a URL that does not fit")
	})

	t.Run("no FTP without an FTP ingress", func(t *testing.T) {
		without := newFixture(t, withConfig(func(cfg *files.Config) { cfg.FTPPublicHostName = "" }))
		firmware := without.firmware(t, orgP, "fw.bin", "image")
		_, err := without.DownloadURL(ctx, firmware, files.DownloadOptions{Protocol: store.TransferProtocolFTP, TTL: time.Hour, ForOrgId: orgP})
		require.ErrorIs(t, err, files.ErrProtocolNotAvailable)
	})
}

func TestDelete(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	firmware := f.firmware(t, orgP, "fw.bin", "image")
	kept := f.firmware(t, orgP, "kept.bin", "kept image")
	f.clock.Step(time.Hour)

	require.NoError(t, f.Delete(ctx, firmware.Id))
	deleted := f.file(t, firmware.Id)
	assert.Equal(t, store.FileStatusDeleted, deleted.Status)
	assert.Equal(t, serviceStart.Add(time.Hour), *deleted.DeletedAt)
	assert.Equal(t, firmware.Sha256, deleted.Sha256, "the record stays, with what it knew")
	assert.Equal(t, []string{kept.ObjectKey}, f.objects.Keys())

	t.Run("again does nothing", func(t *testing.T) {
		f.clock.Step(time.Hour)
		require.NoError(t, f.Delete(ctx, firmware.Id))
		assert.Equal(t, deleted, f.file(t, firmware.Id))
	})

	t.Run("a file that waits for its upload takes none afterwards", func(t *testing.T) {
		pending, err := f.CreateStationUpload(ctx, orgP, stationKey, store.FileKindLog, "")
		require.NoError(t, err)
		require.NoError(t, f.Delete(ctx, pending.Id))
		_, err = f.ReceiveUpload(ctx, pending.Id, strings.NewReader("late"), "", "")
		require.ErrorIs(t, err, files.ErrUploadNotAccepted)
		assert.Equal(t, []string{kept.ObjectKey}, f.objects.Keys())
	})

	t.Run("a file that is not there", func(t *testing.T) {
		require.ErrorIs(t, f.Delete(ctx, "0193b2d5-0000-7000-8000-00000000dead"), store.ErrNotFound)
		require.ErrorIs(t, f.Delete(ctx, "../"+firmware.Id), store.ErrNotFound)
	})

	t.Run("when the object store fails the file stays, and deleting again finishes", func(t *testing.T) {
		broken := &brokenDeletes{}
		g := newFixture(t, withObjects(func(memory *files.MemoryObjectStore) files.ObjectStore {
			broken.ObjectStore = memory
			return broken
		}))
		firmware := g.firmware(t, orgP, "fw.bin", "image")
		broken.failFor = firmware.Id
		require.Error(t, g.Delete(ctx, firmware.Id))
		assert.Equal(t, store.FileStatusAvailable, g.file(t, firmware.Id).Status)

		broken.failFor = ""
		require.NoError(t, g.Delete(ctx, firmware.Id))
		assert.Equal(t, store.FileStatusDeleted, g.file(t, firmware.Id).Status)
		assert.Empty(t, g.objects.Keys())
	})
}

func TestServiceKeepsTheSecretsOutOfItsErrors(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	var errs []error
	collect := func(err error) {
		if err != nil {
			errs = append(errs, err)
		}
	}
	_, _, err := f.CreateFirmwareUpload(ctx, files.NewFile{OrgId: "x", FileName: "fw.bin"})
	collect(err)
	_, err = f.CompleteUpload(ctx, "x")
	collect(err)
	_, err = f.ReceiveUpload(ctx, "x", bytes.NewReader(nil), "", "")
	collect(err)
	pending, err := f.CreateStationUpload(ctx, orgP, stationKey, store.FileKindLog, "")
	require.NoError(t, err)
	_, err = f.StationUploadURL(ctx, pending, "sftp", time.Hour)
	collect(err)
	_, err = f.DownloadURL(ctx, pending, files.DownloadOptions{ForOrgId: orgP, TTL: time.Hour})
	collect(err)
	_, err = f.DownloadURL(ctx, pending, files.DownloadOptions{ForOrgId: orgP, TTL: time.Hour, MaxLen: 1})
	collect(err)
	require.Len(t, errs, 6)
	for _, err := range errs {
		assert.NotContains(t, err.Error(), serviceSigningKey)
		assert.NotContains(t, err.Error(), serviceSigningKey[:12])
	}
	assert.NotContains(t, fmt.Sprintf("%+v %v", f.Service, f.Service.Config), serviceSigningKey)
}
