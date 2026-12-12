// SPDX-License-Identifier: Apache-2.0

//go:build integration

package files_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"testing/iotest"
	"time"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/wait"

	"github.com/thoughtworks/maeve-csms/manager/files"
	"github.com/thoughtworks/maeve-csms/manager/store"
)

// The object store of the integration tests. Without settings a MinIO server is started in
// a container, which is how the pipeline runs these tests too (the job integration-tests
// of the Manager workflow). TEST_MINIO_IMAGE names another image of MinIO. TEST_S3_ENDPOINT (host:port)
// uses an object store that runs already, as a service container of a pipeline does, with
// TEST_S3_ACCESS_KEY_ID and TEST_S3_SECRET_ACCESS_KEY, and TEST_S3_USE_SSL=true for TLS;
// the tests create a bucket of their own there. The tests of the legal archive make
// buckets with a default encryption: an object store that runs already needs a key for
// that (MINIO_KMS_SECRET_KEY, as the container has it), or those tests are skipped.
const (
	// the image is pinned: the tests rely on a server that refuses a conditional write
	// (If-None-Match: *) of an object that exists, also at the end of a multipart upload
	defaultMinioImage = "bitnamilegacy/minio:2025.7.23-debian-12-r5"
	// test values of the access key of the container, not credentials of anything else
	minioRootUser     = "maeve-test-access-key"
	minioRootPassword = "maeve-test-secret-key-0123456789" // #nosec G101 -- the key of a test container
)

// minioKMSKey is the key with which the test container encrypts: a name and 32 bytes in
// base64. A test value, not the key of anything else.
var minioKMSKey = "maeve-test-key:" + base64.StdEncoding.EncodeToString([]byte("maeve-test-kms-key-0123456789abc"))

var (
	minioEndpoint  string
	minioUseSSL    bool
	minioAccessKey = minioRootUser
	minioSecretKey = minioRootPassword
	minioBucket    string
	// minioAdmin is the client with which the tests set up what the manager never does:
	// the bucket
	minioAdmin *minio.Client
)

func TestMain(m *testing.M) {
	ctx := context.Background()
	terminate := func() {}
	if endpoint := os.Getenv("TEST_S3_ENDPOINT"); endpoint != "" {
		minioEndpoint = endpoint
		minioUseSSL = os.Getenv("TEST_S3_USE_SSL") == "true"
		if key := os.Getenv("TEST_S3_ACCESS_KEY_ID"); key != "" {
			minioAccessKey, minioSecretKey = key, os.Getenv("TEST_S3_SECRET_ACCESS_KEY")
		}
	} else {
		image := os.Getenv("TEST_MINIO_IMAGE")
		if image == "" {
			image = defaultMinioImage
		}
		container, err := testcontainers.GenericContainer(ctx, testcontainers.GenericContainerRequest{
			ContainerRequest: testcontainers.ContainerRequest{
				Image:        image,
				ExposedPorts: []string{"9000/tcp"},
				Env: map[string]string{
					"MINIO_ROOT_USER": minioRootUser, "MINIO_ROOT_PASSWORD": minioRootPassword,
					// a key of the server itself, with which a bucket can have a default
					// encryption: the bucket of a legal archive needs one
					"MINIO_KMS_SECRET_KEY": minioKMSKey,
				},
				// the server itself, whatever start script the image has
				Entrypoint: []string{"minio"},
				Cmd:        []string{"server", "/tmp/minio-data", "--address", ":9000"},
				WaitingFor: wait.ForHTTP("/minio/health/live").WithPort("9000/tcp").WithStartupTimeout(2 * time.Minute),
			},
			Started: true,
		})
		if err != nil {
			log.Fatalf("failed to start the minio container: %s", err)
		}
		terminate = func() {
			if err := container.Terminate(ctx); err != nil {
				log.Printf("failed to terminate the minio container: %s", err)
			}
		}
		host, err := container.Host(ctx)
		if err != nil {
			log.Fatalf("failed to get the host of the minio container: %s", err)
		}
		port, err := container.MappedPort(ctx, "9000")
		if err != nil {
			log.Fatalf("failed to get the port of the minio container: %s", err)
		}
		minioEndpoint = host + ":" + port.Port()
	}

	var err error
	minioAdmin, err = minio.New(minioEndpoint, &minio.Options{
		Creds:  credentials.NewStaticV4(minioAccessKey, minioSecretKey, ""),
		Secure: minioUseSSL,
		Region: "us-east-1",
	})
	if err != nil {
		log.Fatalf("failed to create the minio client: %s", err)
	}
	minioBucket = fmt.Sprintf("maeve-files-test-%d", time.Now().UnixNano())
	if err := minioAdmin.MakeBucket(ctx, minioBucket, minio.MakeBucketOptions{Region: "us-east-1"}); err != nil {
		log.Fatalf("failed to create the bucket of the tests: %s", err)
	}

	code := m.Run()
	terminate()
	os.Exit(code)
}

func minioConfig() files.S3Config {
	return files.S3Config{
		Endpoint:       minioEndpoint,
		UseSSL:         minioUseSSL,
		PublicEndpoint: minioEndpoint,
		PublicUseSSL:   minioUseSSL,
		Region:         "us-east-1",
		Bucket:         minioBucket,
		PathStyle:      true,
	}
}

func minioCredentials() files.Credentials {
	return files.Credentials{AccessKeyID: files.Secret(minioAccessKey), SecretAccessKey: files.Secret(minioSecretKey)}
}

func newMinioObjectStore(t testing.TB) *files.MinioObjectStore {
	t.Helper()
	objects, err := files.NewMinioObjectStore(minioConfig(), minioCredentials())
	require.NoError(t, err)
	require.NoError(t, objects.CheckBucket(context.Background()))
	return objects
}

// runPrefix keeps the keys of one test apart from those of every other test and run.
func runPrefix(t testing.TB) string {
	return fmt.Sprintf("run-%d/", time.Now().UnixNano())
}

// incompleteUploads returns the keys below a prefix that have parts of an upload that was
// neither completed nor aborted.
func incompleteUploads(t testing.TB, prefix string) []string {
	t.Helper()
	var keys []string
	for upload := range minioAdmin.ListIncompleteUploads(context.Background(), minioBucket, prefix, true) {
		require.NoError(t, upload.Err)
		keys = append(keys, upload.Key)
	}
	return keys
}

func randomContent(t testing.TB, size int) ([]byte, string) {
	t.Helper()
	content := make([]byte, size)
	_, err := rand.Read(content)
	require.NoError(t, err)
	sum := sha256.Sum256(content)
	return content, hex.EncodeToString(sum[:])
}

func TestMinioObjectStore(t *testing.T) {
	testObjectStore(t, newMinioObjectStore(t), runPrefix(t))
}

func TestMinioObjectStoreInParts(t *testing.T) {
	ctx := context.Background()
	objects := newMinioObjectStore(t)
	prefix := runPrefix(t)
	// two parts of 8 MiB and a rest
	content, sum := randomContent(t, 2*(8<<20)+12345)

	t.Run("content of a length that is not known", func(t *testing.T) {
		key := prefix + "stream.bin"
		info, err := objects.Put(ctx, key, iotest.HalfReader(bytes.NewReader(content)), -1, "application/octet-stream")
		require.NoError(t, err)
		assert.EqualValues(t, len(content), info.Size)
		assert.NotEmpty(t, info.ETag)

		stat, err := objects.Stat(ctx, key)
		require.NoError(t, err)
		assert.EqualValues(t, len(content), stat.Size)
		assert.Equal(t, "application/octet-stream", stat.ContentType)

		body, _, err := objects.Get(ctx, key, -1, -1)
		require.NoError(t, err)
		hash := sha256.New()
		_, err = io.Copy(hash, body)
		require.NoError(t, err)
		require.NoError(t, body.Close())
		assert.Equal(t, sum, hex.EncodeToString(hash.Sum(nil)))

		// a range over the border of two parts
		got, info := readObject(t, objects, key, (8<<20)-3, (8<<20)+2)
		assert.Equal(t, content[(8<<20)-3:(8<<20)+3], got)
		assert.EqualValues(t, len(content), info.Size)

		t.Run("is written once too", func(t *testing.T) {
			_, err := objects.Put(ctx, key, bytes.NewReader(content[:9<<20]), -1, "")
			require.ErrorIs(t, err, files.ErrObjectExists)
			_, err = objects.Put(ctx, key, strings.NewReader("small"), -1, "")
			require.ErrorIs(t, err, files.ErrObjectExists)
			_, err = objects.Put(ctx, key, strings.NewReader("small"), 5, "")
			require.ErrorIs(t, err, files.ErrObjectExists)
			stat, err := objects.Stat(ctx, key)
			require.NoError(t, err)
			assert.EqualValues(t, len(content), stat.Size)
			assert.Empty(t, incompleteUploads(t, prefix), "the parts of the upload that lost are not kept")
		})
	})

	t.Run("content of exactly one part, and of exactly two", func(t *testing.T) {
		for name, size := range map[string]int{"one-part.bin": 8 << 20, "two-parts.bin": 16 << 20} {
			info, err := objects.Put(ctx, prefix+name, bytes.NewReader(content[:size]), -1, "")
			require.NoError(t, err, name)
			assert.EqualValues(t, size, info.Size)
			stat, err := objects.Stat(ctx, prefix+name)
			require.NoError(t, err)
			assert.EqualValues(t, size, stat.Size)
		}
	})

	t.Run("content of a known length", func(t *testing.T) {
		key := prefix + "sized.bin"
		info, err := objects.Put(ctx, key, bytes.NewReader(content), int64(len(content)), "")
		require.NoError(t, err)
		assert.EqualValues(t, len(content), info.Size)
		got, _ := readObject(t, objects, key, int64(len(content)-5), -1)
		assert.Equal(t, content[len(content)-5:], got)
	})

	t.Run("content that is not as long as it was announced leaves nothing", func(t *testing.T) {
		for name, announced := range map[string]int64{"short.bin": int64(len(content)) + 1, "long.bin": int64(len(content)) - 1, "much-longer.bin": 9 << 20} {
			_, err := objects.Put(ctx, prefix+name, bytes.NewReader(content), announced, "")
			require.Error(t, err, name)
			_, err = objects.Stat(ctx, prefix+name)
			require.ErrorIs(t, err, files.ErrObjectNotFound, name)
		}
		assert.Empty(t, incompleteUploads(t, prefix))
	})

	t.Run("content that fails on the way leaves nothing, and no parts", func(t *testing.T) {
		failure := errors.New("the sender went away")
		key := prefix + "broken.bin"
		_, err := objects.Put(ctx, key, io.MultiReader(bytes.NewReader(content[:10<<20]), iotest.ErrReader(failure)), -1, "")
		require.ErrorIs(t, err, failure)
		_, err = objects.Stat(ctx, key)
		require.ErrorIs(t, err, files.ErrObjectNotFound)
		assert.Empty(t, incompleteUploads(t, prefix))
	})

	t.Run("an upload that is cancelled leaves nothing, and no parts", func(t *testing.T) {
		cancelled, cancel := context.WithCancel(ctx)
		key := prefix + "cancelled.bin"
		reader := io.MultiReader(bytes.NewReader(content[:9<<20]), readerFunc(func([]byte) (int, error) {
			cancel()
			return 0, cancelled.Err()
		}))
		_, err := objects.Put(cancelled, key, reader, -1, "")
		require.ErrorIs(t, err, context.Canceled)
		_, err = objects.Stat(ctx, key)
		require.ErrorIs(t, err, files.ErrObjectNotFound)
		assert.Empty(t, incompleteUploads(t, prefix))
	})
}

// lossyProxy passes the requests of a client on to the object store, and can lose the
// answer to one of them: the object store did what was asked, and the client sees only
// that its connection broke.
type lossyProxy struct {
	target string

	mu sync.Mutex
	// lose says which request loses its answer; it is used once
	lose func(r *http.Request) bool
	lost []string
}

func (p *lossyProxy) loseNext(lose func(r *http.Request) bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.lose, p.lost = lose, nil
}

func (p *lossyProxy) lostAnswers() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.lost...)
}

func (p *lossyProxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	out, err := http.NewRequestWithContext(r.Context(), r.Method, p.target+r.URL.RequestURI(), r.Body)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	out.Header = r.Header.Clone()
	// the signature of the request covers the host that the client named
	out.Host = r.Host
	out.ContentLength = r.ContentLength
	res, err := http.DefaultTransport.RoundTrip(out)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	defer func() { _ = res.Body.Close() }()
	body, err := io.ReadAll(res.Body)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}

	p.mu.Lock()
	lose := p.lose != nil && p.lose(r)
	if lose {
		p.lose = nil
		p.lost = append(p.lost, fmt.Sprintf("%s %d", r.Method, res.StatusCode))
	}
	p.mu.Unlock()
	if lose {
		dropConnection(w)
		return
	}
	for name, values := range res.Header {
		w.Header()[name] = values
	}
	w.WriteHeader(res.StatusCode)
	_, _ = w.Write(body)
}

// The answer to a write that arrived gets lost on its way. The client sends the request
// again, and the object store refuses it because of the object of the first request: the
// writer must get its object, not the error of the second request.
func TestMinioObjectStoreWhenTheAnswerToAWriteGetsLost(t *testing.T) {
	if minioUseSSL {
		t.Skip("the proxy of this test speaks plain HTTP to the object store")
	}
	ctx := context.Background()
	prefix := runPrefix(t)
	direct := newMinioObjectStore(t)
	proxy := &lossyProxy{target: "http://" + minioEndpoint}
	server := httptest.NewServer(proxy)
	t.Cleanup(server.Close)
	cfg := minioConfig()
	cfg.Endpoint = strings.TrimPrefix(server.URL, "http://")
	objects, err := files.NewMinioObjectStore(cfg, minioCredentials())
	require.NoError(t, err)
	require.NoError(t, objects.CheckBucket(ctx))

	t.Run("an object that is sent with one request", func(t *testing.T) {
		key := prefix + "one-request.bin"
		proxy.loseNext(func(r *http.Request) bool {
			return r.Method == http.MethodPut && !r.URL.Query().Has("partNumber")
		})

		info, err := objects.Put(ctx, key, strings.NewReader("firmware"), 8, "application/octet-stream")
		require.NoError(t, err)
		assert.Equal(t, []string{"PUT 200"}, proxy.lostAnswers(), "the object store wrote the object, and its answer did not arrive")
		assert.EqualValues(t, 8, info.Size)

		got, stat := readObject(t, direct, key, -1, -1)
		assert.Equal(t, "firmware", string(got))
		assert.Equal(t, stat.ETag, info.ETag)

		// the object of another writer is still not taken for the own one
		_, err = objects.Put(ctx, key, strings.NewReader("another"), -1, "")
		require.ErrorIs(t, err, files.ErrObjectExists)
		got, _ = readObject(t, direct, key, -1, -1)
		assert.Equal(t, "firmware", string(got))
	})

	t.Run("an object that is sent in parts", func(t *testing.T) {
		key := prefix + "parts.bin"
		content, sum := randomContent(t, 8<<20+4321)
		proxy.loseNext(func(r *http.Request) bool {
			return r.Method == http.MethodPost && r.URL.Query().Has("uploadId")
		})

		info, err := objects.Put(ctx, key, bytes.NewReader(content), -1, "application/octet-stream")
		require.NoError(t, err)
		assert.Equal(t, []string{"POST 200"}, proxy.lostAnswers(), "the object store completed the upload, and its answer did not arrive")
		assert.EqualValues(t, len(content), info.Size)

		got, stat := readObject(t, direct, key, -1, -1)
		gotSum := sha256.Sum256(got)
		assert.Equal(t, sum, hex.EncodeToString(gotSum[:]))
		assert.Equal(t, stat.ETag, info.ETag)
		assert.Empty(t, incompleteUploads(t, prefix))

		// the object of another writer is still not taken for the own one
		_, err = objects.Put(ctx, key, bytes.NewReader(content), int64(len(content)), "")
		require.ErrorIs(t, err, files.ErrObjectExists)
		assert.Empty(t, incompleteUploads(t, prefix))
	})
}

func TestMinioObjectStorePresignedURLs(t *testing.T) {
	ctx := context.Background()
	objects := newMinioObjectStore(t)
	prefix := runPrefix(t)
	client := &http.Client{Timeout: 30 * time.Second}
	send := func(method, rawURL string, headers map[string]string, body string) (int, string) {
		t.Helper()
		request, err := http.NewRequestWithContext(ctx, method, rawURL, strings.NewReader(body))
		require.NoError(t, err)
		for name, value := range headers {
			request.Header.Set(name, value)
		}
		response, err := client.Do(request)
		require.NoError(t, err)
		defer func() { _ = response.Body.Close() }()
		answer, err := io.ReadAll(response.Body)
		require.NoError(t, err)
		return response.StatusCode, string(answer)
	}

	key := prefix + "0193b2d7-0000-7000-8000-00000000000a/firmware/2026/03/fw 1.0.bin"
	putURL, headers, err := objects.PresignPut(ctx, key, time.Minute)
	require.NoError(t, err)
	require.Equal(t, map[string]string{"If-None-Match": "*"}, headers)

	t.Run("a PUT without the signed header is refused", func(t *testing.T) {
		// MinIO answers 400 (a signed header is missing), other stores 403
		status, answer := send(http.MethodPut, putURL, nil, "firmware image")
		assert.Contains(t, []int{http.StatusBadRequest, http.StatusForbidden}, status, answer)
		_, err := objects.Stat(ctx, key)
		require.ErrorIs(t, err, files.ErrObjectNotFound)
	})

	t.Run("a PUT with the URL and its headers stores the object", func(t *testing.T) {
		status, answer := send(http.MethodPut, putURL, headers, "firmware image")
		require.Equal(t, http.StatusOK, status, answer)
		stat, err := objects.Stat(ctx, key)
		require.NoError(t, err)
		assert.EqualValues(t, 14, stat.Size)
	})

	t.Run("a second PUT with the URL does not replace it", func(t *testing.T) {
		status, _ := send(http.MethodPut, putURL, headers, "another image")
		assert.Equal(t, http.StatusPreconditionFailed, status)
		got, _ := readObject(t, objects, key, -1, -1)
		assert.Equal(t, "firmware image", string(got))
	})

	t.Run("the URL of an upload downloads nothing and deletes nothing", func(t *testing.T) {
		for _, method := range []string{http.MethodGet, http.MethodDelete} {
			status, answer := send(method, putURL, headers, "")
			assert.Equal(t, http.StatusForbidden, status, method)
			assert.NotContains(t, answer, "firmware image")
		}
		_, err := objects.Stat(ctx, key)
		require.NoError(t, err)
	})

	t.Run("a GET with the URL of a download returns the object", func(t *testing.T) {
		getURL, err := objects.PresignGet(ctx, key, time.Minute)
		require.NoError(t, err)
		status, answer := send(http.MethodGet, getURL, nil, "")
		require.Equal(t, http.StatusOK, status, answer)
		assert.Equal(t, "firmware image", answer)

		t.Run("and a range of it", func(t *testing.T) {
			status, answer := send(http.MethodGet, getURL, map[string]string{"Range": "bytes=9-13"}, "")
			require.Equal(t, http.StatusPartialContent, status)
			assert.Equal(t, "image", answer)
		})

		t.Run("and writes nothing", func(t *testing.T) {
			status, _ := send(http.MethodPut, getURL, nil, "another image")
			assert.Equal(t, http.StatusForbidden, status)
		})

		t.Run("and is for its object only", func(t *testing.T) {
			other := strings.Replace(getURL, "fw%201.0.bin", "other.bin", 1)
			require.NotEqual(t, getURL, other)
			status, _ := send(http.MethodGet, other, nil, "")
			assert.Equal(t, http.StatusForbidden, status)
		})
	})

	t.Run("a URL ends with its lifetime", func(t *testing.T) {
		getURL, err := objects.PresignGet(ctx, key, time.Second)
		require.NoError(t, err)
		time.Sleep(2500 * time.Millisecond)
		status, answer := send(http.MethodGet, getURL, nil, "")
		assert.Equal(t, http.StatusForbidden, status)
		assert.NotContains(t, answer, "firmware image")
	})

	t.Run("a URL is made for the public endpoint", func(t *testing.T) {
		cfg := minioConfig()
		cfg.PublicEndpoint, cfg.PublicUseSSL = "files-s3.example.com", true
		public, err := files.NewMinioObjectStore(cfg, minioCredentials())
		require.NoError(t, err)
		getURL, err := public.PresignGet(ctx, key, time.Minute)
		require.NoError(t, err)
		parsed, err := url.Parse(getURL)
		require.NoError(t, err)
		assert.Equal(t, "https", parsed.Scheme)
		assert.Equal(t, "files-s3.example.com", parsed.Host)
		// and the object store itself is still reached at its own endpoint
		_, err = public.Stat(ctx, key)
		require.NoError(t, err)
	})
}

func TestMinioObjectStoreCheckBucketAgainstTheServer(t *testing.T) {
	ctx := context.Background()

	t.Run("a bucket that is there", func(t *testing.T) {
		require.NoError(t, newMinioObjectStore(t).CheckBucket(ctx))
	})

	t.Run("a bucket that is not there is an error, and is not created", func(t *testing.T) {
		cfg := minioConfig()
		cfg.Bucket = fmt.Sprintf("maeve-none-%d", time.Now().UnixNano())
		objects, err := files.NewMinioObjectStore(cfg, minioCredentials())
		require.NoError(t, err)
		require.ErrorIs(t, objects.CheckBucket(ctx), files.ErrBucketNotFound)

		// and no call creates it
		_, err = objects.Put(ctx, "a/b", strings.NewReader("x"), 1, "")
		require.Error(t, err)
		_, _, err = objects.PresignPut(ctx, "a/b", time.Minute)
		require.NoError(t, err, "signing asks nothing")
		exists, err := minioAdmin.BucketExists(ctx, cfg.Bucket)
		require.NoError(t, err)
		assert.False(t, exists)
	})

	t.Run("an access key that the object store does not know", func(t *testing.T) {
		const wrongSecret = "not-the-secret-key-of-the-container"
		for name, creds := range map[string]files.Credentials{
			"another secret": {AccessKeyID: files.Secret(minioAccessKey), SecretAccessKey: files.Secret(wrongSecret)},
			"another id":     {AccessKeyID: files.Secret("nobody"), SecretAccessKey: files.Secret(wrongSecret)},
		} {
			objects, err := files.NewMinioObjectStore(minioConfig(), creds)
			require.NoError(t, err)
			err = objects.CheckBucket(ctx)
			require.Error(t, err, name)
			assert.NotErrorIs(t, err, files.ErrBucketNotFound)
			assert.NotErrorIs(t, err, files.ErrObjectStoreUnreachable)
			assert.NotContains(t, err.Error(), wrongSecret)

			_, err = objects.Put(ctx, "a/b", strings.NewReader("x"), 1, "")
			require.Error(t, err, name)
			assert.NotContains(t, err.Error(), wrongSecret)
			_, err = objects.Stat(ctx, "a/b")
			require.Error(t, err, name)
			assert.NotErrorIs(t, err, files.ErrObjectNotFound, "a refusal is not an object that is missing")
		}
	})
}

// The file service on the object store that it is made for: an operator uploads firmware
// with a pre-signed URL, a charge station uploads diagnostics through the manager.
func TestServiceOnMinio(t *testing.T) {
	ctx := context.Background()
	objects := newMinioObjectStore(t)
	prefix := runPrefix(t)
	f := newFixture(t, func(cfg *files.Config, store *files.ObjectStore) {
		cfg.KeyPrefix = prefix
		cfg.MaxFirmwareBytes = 64 << 20
		cfg.MaxStationUploadBytes = 20 << 20
		*store = objects
	})
	client := &http.Client{Timeout: time.Minute}
	put := func(target files.UploadTarget, content []byte) int {
		t.Helper()
		request, err := http.NewRequestWithContext(ctx, target.Method, target.URL, bytes.NewReader(content))
		require.NoError(t, err)
		for name, value := range target.Headers {
			request.Header.Set(name, value)
		}
		response, err := client.Do(request)
		require.NoError(t, err)
		defer func() { _ = response.Body.Close() }()
		_, _ = io.Copy(io.Discard, response.Body)
		return response.StatusCode
	}

	t.Run("firmware that an operator sends to the object store", func(t *testing.T) {
		content, sum := randomContent(t, 3<<20)
		size := int64(len(content))
		record, target, err := f.CreateFirmwareUpload(ctx, files.NewFile{OrgId: orgP, FileName: "fw 3.1.bin", SizeBytes: &size, Sha256: &sum})
		require.NoError(t, err)
		require.True(t, strings.HasPrefix(record.ObjectKey, prefix+orgP+"/firmware/"), record.ObjectKey)
		require.Contains(t, target.URL, "X-Amz-Signature", "a URL of the object store")

		_, err = f.CompleteUpload(ctx, record.Id)
		require.ErrorIs(t, err, files.ErrObjectNotFound, "nothing was sent yet")

		require.Equal(t, http.StatusOK, put(target, content))
		completed, err := f.CompleteUpload(ctx, record.Id)
		require.NoError(t, err)
		assert.Equal(t, store.FileStatusAvailable, completed.Status)
		assert.Equal(t, size, *completed.SizeBytes)
		assert.Equal(t, sum, *completed.Sha256)

		t.Run("is downloaded by a station of an org below, with a pre-signed URL", func(t *testing.T) {
			downloadURL, err := f.DownloadURL(ctx, completed, files.DownloadOptions{ForOrgId: orgG, TTL: time.Minute})
			require.NoError(t, err)
			response, err := client.Get(downloadURL)
			require.NoError(t, err)
			defer func() { _ = response.Body.Close() }()
			require.Equal(t, http.StatusOK, response.StatusCode)
			hash := sha256.New()
			_, err = io.Copy(hash, response.Body)
			require.NoError(t, err)
			assert.Equal(t, sum, hex.EncodeToString(hash.Sum(nil)))
		})

		t.Run("and is gone when it is deleted", func(t *testing.T) {
			require.NoError(t, f.Delete(ctx, record.Id))
			_, err := objects.Stat(ctx, record.ObjectKey)
			require.ErrorIs(t, err, files.ErrObjectNotFound)
			require.NoError(t, f.Delete(ctx, record.Id))
		})
	})

	t.Run("firmware that is not what was announced", func(t *testing.T) {
		content, _ := randomContent(t, 1<<20)
		_, sum := randomContent(t, 16)
		record, target, err := f.CreateFirmwareUpload(ctx, files.NewFile{OrgId: orgP, FileName: "fw.bin", Sha256: &sum})
		require.NoError(t, err)
		require.Equal(t, http.StatusOK, put(target, content))
		_, err = f.CompleteUpload(ctx, record.Id)
		require.ErrorIs(t, err, files.ErrContentMismatch)
		_, err = objects.Stat(ctx, record.ObjectKey)
		require.ErrorIs(t, err, files.ErrObjectNotFound)
	})

	t.Run("firmware that is larger than firmware may be", func(t *testing.T) {
		small := newFixture(t, func(cfg *files.Config, store *files.ObjectStore) {
			cfg.KeyPrefix = prefix
			cfg.MaxFirmwareBytes = 1 << 20
			*store = objects
		})
		content, _ := randomContent(t, (1<<20)+1)
		record, target, err := small.CreateFirmwareUpload(ctx, files.NewFile{OrgId: orgP, FileName: "fw.bin"})
		require.NoError(t, err)
		// the object store does not know the limit: the manager finds it afterwards
		require.Equal(t, http.StatusOK, put(target, content))
		_, err = small.CompleteUpload(ctx, record.Id)
		require.ErrorIs(t, err, files.ErrFileTooLarge)
		_, err = objects.Stat(ctx, record.ObjectKey)
		require.ErrorIs(t, err, files.ErrObjectNotFound)
		assert.Equal(t, store.FileStatusFailed, small.file(t, record.Id).Status)
	})

	t.Run("diagnostics that a station sends through the manager, in parts", func(t *testing.T) {
		content, sum := randomContent(t, (9<<20)+7)
		record, err := f.CreateStationUpload(ctx, orgC1, stationKey, store.FileKindDiagnostics, commandOne)
		require.NoError(t, err)
		received, err := f.ReceiveUpload(ctx, record.Id, bytes.NewReader(content), "application/gzip", "diag.tar.gz")
		require.NoError(t, err)
		assert.EqualValues(t, len(content), *received.SizeBytes)
		assert.Equal(t, sum, *received.Sha256)

		stat, err := objects.Stat(ctx, record.ObjectKey)
		require.NoError(t, err)
		assert.EqualValues(t, len(content), stat.Size)
		assert.Equal(t, "application/gzip", stat.ContentType)

		_, err = f.ReceiveUpload(ctx, record.Id, strings.NewReader("again"), "", "")
		require.ErrorIs(t, err, files.ErrUploadNotAccepted)
		stat, err = objects.Stat(ctx, record.ObjectKey)
		require.NoError(t, err)
		assert.EqualValues(t, len(content), stat.Size)
	})

	t.Run("an upload that is too large is cut off and leaves nothing", func(t *testing.T) {
		content, _ := randomContent(t, (20<<20)+1)
		record, err := f.CreateStationUpload(ctx, orgC1, stationKey, store.FileKindLog, "")
		require.NoError(t, err)
		_, err = f.ReceiveUpload(ctx, record.Id, bytes.NewReader(content), "", "")
		require.ErrorIs(t, err, files.ErrFileTooLarge)
		_, err = objects.Stat(ctx, record.ObjectKey)
		require.ErrorIs(t, err, files.ErrObjectNotFound)
		assert.Empty(t, incompleteUploads(t, prefix))
		assert.Equal(t, store.FileStatusFailed, f.file(t, record.Id).Status)
	})

	t.Run("the retention deletes the objects of the files whose time is over", func(t *testing.T) {
		record, err := f.CreateStationUpload(ctx, orgC1, stationKey, store.FileKindLog, "")
		require.NoError(t, err)
		_, err = f.ReceiveUpload(ctx, record.Id, strings.NewReader("log"), "", "")
		require.NoError(t, err)
		f.clock.Step(721 * time.Hour)
		require.NoError(t, f.EnforceRetention(ctx))
		_, err = objects.Stat(ctx, record.ObjectKey)
		require.ErrorIs(t, err, files.ErrObjectNotFound)
		assert.Equal(t, store.FileStatusDeleted, f.file(t, record.Id).Status)
	})
}
