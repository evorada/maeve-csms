// SPDX-License-Identifier: Apache-2.0

//go:build integration

package ftp

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/wait"
	"k8s.io/utils/clock"

	"github.com/thoughtworks/maeve-csms/manager/files"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/store/postgres"
)

// The containers of the integration test, as the tests of the store and of the object
// store start them: TEST_POSTGRES_CONN uses a database that runs already, and
// TEST_S3_ENDPOINT (with TEST_S3_ACCESS_KEY_ID, TEST_S3_SECRET_ACCESS_KEY and
// TEST_S3_USE_SSL) an object store that runs already.
const (
	integrationPostgresImage = "postgres:16-alpine"
	integrationMinioImage    = "bitnamilegacy/minio:2025.7.23-debian-12-r5"
	// test values of the container, not credentials of anything else
	integrationMinioUser     = "maeve-test-access-key"
	integrationMinioPassword = "maeve-test-secret-key-0123456789" // #nosec G101 -- the key of a test container
)

// startContainer starts a container that the test ends.
func startContainer(t *testing.T, request testcontainers.ContainerRequest) testcontainers.Container {
	t.Helper()
	container, err := testcontainers.GenericContainer(context.Background(), testcontainers.GenericContainerRequest{ContainerRequest: request, Started: true})
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, container.Terminate(context.Background())) })
	return container
}

// integrationStore returns the postgres store of the test, with the migrations run.
func integrationStore(t *testing.T) *postgres.Store {
	t.Helper()
	conn := os.Getenv("TEST_POSTGRES_CONN")
	if conn == "" {
		container := startContainer(t, testcontainers.ContainerRequest{
			Image:        integrationPostgresImage,
			ExposedPorts: []string{"5432/tcp"},
			Env:          map[string]string{"POSTGRES_DB": "maeve_test", "POSTGRES_USER": "test", "POSTGRES_PASSWORD": "test"},
			// no disk sync: only a crash of the server loses data, and the container ends with the test
			Cmd: []string{"postgres", "-c", "fsync=off", "-c", "synchronous_commit=off", "-c", "full_page_writes=off"},
			WaitingFor: wait.ForAll(
				wait.ForLog("database system is ready to accept connections").WithOccurrence(2),
				wait.ForListeningPort("5432/tcp"),
			),
		})
		addr, err := container.PortEndpoint(context.Background(), "5432/tcp", "")
		require.NoError(t, err)
		conn = fmt.Sprintf("postgres://test:test@%s/maeve_test?sslmode=disable", addr)
	}
	require.NoError(t, postgres.RunMigrations(conn, "file://../../store/postgres/migrations"))
	engine, err := postgres.NewStore(context.Background(), conn)
	require.NoError(t, err)
	t.Cleanup(engine.Close)
	return engine
}

// integrationObjects returns the object store of the test on a bucket of its own.
func integrationObjects(t *testing.T) *files.MinioObjectStore {
	t.Helper()
	endpoint, useSSL := os.Getenv("TEST_S3_ENDPOINT"), os.Getenv("TEST_S3_USE_SSL") == "true"
	accessKey, secretKey := integrationMinioUser, integrationMinioPassword
	if endpoint == "" {
		container := startContainer(t, testcontainers.ContainerRequest{
			Image:        integrationMinioImage,
			ExposedPorts: []string{"9000/tcp"},
			Env:          map[string]string{"MINIO_ROOT_USER": integrationMinioUser, "MINIO_ROOT_PASSWORD": integrationMinioPassword},
			Entrypoint:   []string{"minio"},
			Cmd:          []string{"server", "/tmp/minio-data", "--address", ":9000"},
			WaitingFor:   wait.ForHTTP("/minio/health/live").WithPort("9000/tcp").WithStartupTimeout(2 * time.Minute),
		})
		var err error
		endpoint, err = container.PortEndpoint(context.Background(), "9000/tcp", "")
		require.NoError(t, err)
	} else if key := os.Getenv("TEST_S3_ACCESS_KEY_ID"); key != "" {
		accessKey, secretKey = key, os.Getenv("TEST_S3_SECRET_ACCESS_KEY")
	}
	bucket := fmt.Sprintf("maeve-ftp-test-%d", time.Now().UnixNano())
	admin, err := minio.New(endpoint, &minio.Options{Creds: credentials.NewStaticV4(accessKey, secretKey, ""), Secure: useSSL, Region: "us-east-1"})
	require.NoError(t, err)
	require.NoError(t, admin.MakeBucket(context.Background(), bucket, minio.MakeBucketOptions{Region: "us-east-1"}))

	objects, err := files.NewMinioObjectStore(files.S3Config{
		Endpoint: endpoint, UseSSL: useSSL, PublicEndpoint: endpoint, PublicUseSSL: useSSL,
		Region: "us-east-1", Bucket: bucket, PathStyle: true,
	}, files.Credentials{AccessKeyID: files.Secret(accessKey), SecretAccessKey: files.Secret(secretKey)})
	require.NoError(t, err)
	require.NoError(t, objects.CheckBucket(context.Background()))
	return objects
}

// The FTP ingress on what it runs on: the records in PostgreSQL, the content in MinIO.
func TestFTPIngressOnPostgresAndMinio(t *testing.T) {
	ctx := context.Background()
	engine := integrationStore(t)
	objects := integrationObjects(t)

	parent := orgP
	for _, tenant := range []*store.Tenant{
		{OrgId: orgP, Path: store.OrgPathLabel(orgP), Slug: "tenant-p", OrgKey: "pppp", Status: store.TenantStatusActive},
		{OrgId: orgC1, ParentId: &parent, Path: store.OrgPathLabel(orgP) + "." + store.OrgPathLabel(orgC1), Slug: "tenant-c1", OrgKey: "cc01", Status: store.TenantStatusActive},
	} {
		require.NoError(t, engine.PutTenant(ctx, tenant))
	}
	prefix := fmt.Sprintf("run-%d/", time.Now().UnixNano())
	svc, err := files.NewService(engine, objects, engine, clock.RealClock{}, files.Config{
		PublicBaseURL:         "https://files.example.com",
		SigningKey:            files.Secret(strings.Repeat("s", files.MinSigningKeyLength)),
		KeyPrefix:             prefix,
		MaxFirmwareBytes:      64 << 20,
		MaxStationUploadBytes: 16 << 20,
		DownloadMode:          files.URLModeEndpoint,
		OperatorUploadMode:    files.URLModeEndpoint,
		OperatorURLTTL:        15 * time.Minute,
		Retention:             files.Retention{Diagnostics: 720 * time.Hour, Log: 720 * time.Hour, Export: 720 * time.Hour, Pending: 48 * time.Hour},
		FTPPublicHostName:     ftpHost,
	})
	require.NoError(t, err)
	provider, err := files.NewProvider(svc)
	require.NoError(t, err)

	srv := &Server{
		Files: provider,
		Config: Config{
			ListenAddr:               "127.0.0.1:0",
			PassivePortStart:         30140,
			PassivePortEnd:           30149,
			TLSMode:                  TLSDisabled,
			MaxClients:               10,
			IdleTimeout:              30 * time.Second,
			MaxSession:               5 * time.Minute,
			MaxFailedLoginsPerMinute: 10,
		},
	}
	require.NoError(t, srv.Listen())
	serveCtx, stop := context.WithCancel(ctx)
	served := make(chan error, 1)
	go func() { served <- srv.Serve(serveCtx) }()
	t.Cleanup(func() {
		stop()
		assert.NoError(t, <-served)
	})

	credential := func(t *testing.T, ftpURL string) (user, pass, path string) {
		t.Helper()
		u, err := url.Parse(ftpURL)
		require.NoError(t, err)
		pass, _ = u.User.Password()
		return u.User.Username(), pass, u.Path
	}
	login := func(t *testing.T, user, pass string) *ftpClient {
		t.Helper()
		c, code, msg := dial(t, srv.Addr())
		require.Equal(t, 220, code, msg)
		code, msg = c.login(user, pass)
		require.Equal(t, 230, code, msg)
		return c
	}

	t.Run("an upload lands under the diagnostics of the org", func(t *testing.T) {
		file, err := svc.CreateStationUpload(ctx, orgC1, stationOfC1, store.FileKindDiagnostics, uuid.NewString())
		require.NoError(t, err)
		uploadURL, err := svc.StationUploadURL(ctx, file, store.TransferProtocolFTP, time.Hour)
		require.NoError(t, err)
		user, pass, _ := credential(t, uploadURL)
		content := randomBytes(t, 3<<20)

		c := login(t, user, pass)
		code, msg := c.stor("diag.zip", content)
		require.Equal(t, 226, code, msg)

		stored, err := engine.GetFile(ctx, file.Id)
		require.NoError(t, err)
		assert.Equal(t, store.FileStatusAvailable, stored.Status)
		assert.True(t, strings.HasPrefix(stored.ObjectKey, prefix+orgC1+"/diagnostics/"), stored.ObjectKey)
		require.NotNil(t, stored.SizeBytes)
		assert.Equal(t, int64(len(content)), *stored.SizeBytes)
		require.NotNil(t, stored.Sha256)
		assert.Equal(t, sha256Hex(content), *stored.Sha256)

		object, _, err := objects.Get(ctx, stored.ObjectKey, 0, -1)
		require.NoError(t, err)
		defer func() { _ = object.Close() }()
		got, err := io.ReadAll(object)
		require.NoError(t, err)
		assert.True(t, bytes.Equal(content, got), "the object holds what was uploaded")

		used, err := engine.GetFileCredentialByUsername(ctx, user)
		require.NoError(t, err)
		assert.NotNil(t, used.UsedAt, "the credential is used")
	})

	t.Run("is healthy with the database and the bucket there", func(t *testing.T) {
		recorder := httptest.NewRecorder()
		srv.HealthHandler().ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/health", nil))
		assert.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
	})

	t.Run("a firmware download returns the same bytes", func(t *testing.T) {
		content := randomBytes(t, 5<<20)
		file, _, err := svc.CreateFirmwareUpload(ctx, files.NewFile{OrgId: orgP, FileName: firmwareName})
		require.NoError(t, err)
		file, err = svc.ReceiveUpload(ctx, file.Id, bytes.NewReader(content), "", "")
		require.NoError(t, err)
		station, command := stationOfC1, uuid.NewString()
		downloadURL, err := svc.DownloadURL(ctx, file, files.DownloadOptions{
			Protocol: store.TransferProtocolFTP, TTL: time.Hour, MaxLen: 512, ForOrgId: orgC1, StationKey: &station, CommandId: &command,
		})
		require.NoError(t, err)
		user, pass, path := credential(t, downloadURL)
		assert.Equal(t, "/"+firmwareName, path)

		c := login(t, user, pass)
		got, code, msg := c.retr(path)
		require.Equal(t, 226, code, msg)
		assert.Equal(t, sha256Hex(content), sha256Hex(got), "the bytes of the firmware")

		used, err := engine.GetFileCredentialByUsername(ctx, user)
		require.NoError(t, err)
		assert.NotNil(t, used.UsedAt, "the credential is used")
	})
}
