// SPDX-License-Identifier: Apache-2.0

package ftp

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	stdslog "log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/exp/slog"
	"k8s.io/utils/clock"
	clocktest "k8s.io/utils/clock/testing"

	"github.com/thoughtworks/maeve-csms/manager/files"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/store/inmemory"
)

// The orgs of the tests: the tenant P with the tenant C1 below it, and the tenant X on its
// own. The charge station of C1 uploads its diagnostics and downloads the firmware of P.
const (
	orgP         = "0193b2e5-0000-7000-8000-0000000000e1"
	orgC1        = "0193b2e5-0000-7000-8000-0000000000e2"
	orgX         = "0193b2e5-0000-7000-8000-0000000000e3"
	stationOfC1  = "cc01.CP001"
	ftpHost      = "ftp.example.com"
	stationLimit = 64
	firmwareName = "fw-1.2.bin"
)

// syncBuffer is a log that the server and the test write at the same time.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

type fixture struct {
	engine *inmemory.Store
	svc    *files.Service
	srv    *Server
	clock  *clocktest.FakePassiveClock
	logs   *syncBuffer
	// secrets are the passwords and URLs that were handed out: no log line may hold one
	secrets []string
}

// newFixture starts the FTP ingress on a file service in memory. configure changes the
// server before it listens.
func newFixture(t *testing.T, configure ...func(*Server)) *fixture {
	t.Helper()
	ctx := context.Background()

	logs := &syncBuffer{}
	previous, previousStd := slog.Default(), stdslog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	stdslog.SetDefault(stdslog.New(stdslog.NewTextHandler(logs, &stdslog.HandlerOptions{Level: stdslog.LevelDebug})))

	engine := inmemory.NewStore(clock.RealClock{})
	parent := orgP
	for _, tenant := range []*store.Tenant{
		{OrgId: orgP, Path: store.OrgPathLabel(orgP), Slug: "tenant-p", OrgKey: "pppp"},
		{OrgId: orgC1, ParentId: &parent, Path: store.OrgPathLabel(orgP) + "." + store.OrgPathLabel(orgC1), Slug: "tenant-c1", OrgKey: "cc01"},
		{OrgId: orgX, Path: store.OrgPathLabel(orgX), Slug: "tenant-x", OrgKey: "xxxx"},
	} {
		tenant.Status = store.TenantStatusActive
		require.NoError(t, engine.PutTenant(ctx, tenant))
	}
	svc, err := files.NewService(engine, files.NewMemoryObjectStore(), engine, clock.RealClock{}, files.Config{
		PublicBaseURL:         "https://files.example.com",
		SigningKey:            files.Secret(strings.Repeat("s", files.MinSigningKeyLength)),
		MaxFirmwareBytes:      64 << 20,
		MaxStationUploadBytes: stationLimit,
		DownloadMode:          files.URLModeEndpoint,
		OperatorUploadMode:    files.URLModeEndpoint,
		OperatorURLTTL:        15 * time.Minute,
		Retention:             files.Retention{Diagnostics: 720 * time.Hour, Log: 720 * time.Hour, Export: 720 * time.Hour, Pending: 48 * time.Hour},
		FTPPublicHostName:     ftpHost,
	})
	require.NoError(t, err)
	provider, err := files.NewProvider(svc)
	require.NoError(t, err)

	fakeClock := clocktest.NewFakePassiveClock(time.Now())
	srv := &Server{
		Files: provider,
		Config: Config{
			ListenAddr:               "127.0.0.1:0",
			PassivePortStart:         30100,
			PassivePortEnd:           30119,
			TLSMode:                  TLSOptional,
			MaxClients:               20,
			IdleTimeout:              30 * time.Second,
			MaxSession:               time.Minute,
			MaxFailedLoginsPerMinute: 10,
		},
		Clock:      fakeClock,
		closeDelay: 100 * time.Millisecond,
	}
	for _, change := range configure {
		change(srv)
	}
	require.NoError(t, srv.Listen())
	serveCtx, stop := context.WithCancel(ctx)
	served := make(chan error, 1)
	go func() { served <- srv.Serve(serveCtx) }()

	f := &fixture{engine: engine, svc: svc, srv: srv, clock: fakeClock, logs: logs}
	t.Cleanup(func() {
		stop()
		assert.NoError(t, <-served)
		slog.SetDefault(previous)
		stdslog.SetDefault(previousStd)
		logged := logs.String()
		for _, secret := range f.secrets {
			assert.NotContains(t, logged, secret, "a password or a URL is in the log")
		}
	})
	return f
}

// credential returns the user name, the password and the path of an FTP URL, and keeps
// the password and the URL as secrets.
func (f *fixture) credential(t *testing.T, ftpURL string) (user, pass, path string) {
	t.Helper()
	u, err := url.Parse(ftpURL)
	require.NoError(t, err)
	require.Equal(t, ftpHost, u.Host)
	pass, ok := u.User.Password()
	require.True(t, ok)
	f.secrets = append(f.secrets, ftpURL, pass)
	return u.User.Username(), pass, u.Path
}

// stationUpload returns a pending upload of the charge station of C1 and the credential of
// its URL.
func (f *fixture) stationUpload(t *testing.T, protocol store.TransferProtocol) (*store.FileRecord, string, string) {
	t.Helper()
	ctx := context.Background()
	file, err := f.svc.CreateStationUpload(ctx, orgC1, stationOfC1, store.FileKindDiagnostics, uuid.NewString())
	require.NoError(t, err)
	uploadURL, err := f.svc.StationUploadURL(ctx, file, protocol, time.Hour)
	require.NoError(t, err)
	user, pass, path := f.credential(t, uploadURL)
	assert.Equal(t, "/", path)
	return file, user, pass
}

// firmware returns an available firmware image of P with the content.
func (f *fixture) firmware(t *testing.T, content []byte) *store.FileRecord {
	t.Helper()
	ctx := context.Background()
	file, _, err := f.svc.CreateFirmwareUpload(ctx, files.NewFile{OrgId: orgP, FileName: firmwareName})
	require.NoError(t, err)
	file, err = f.svc.ReceiveUpload(ctx, file.Id, bytes.NewReader(content), "", "")
	require.NoError(t, err)
	return file
}

// firmwareCredential returns the credential of an FTP URL of the firmware for the
// charge station of C1, and the path of the URL.
func (f *fixture) firmwareCredential(t *testing.T, file *store.FileRecord, protocol store.TransferProtocol) (string, string, string) {
	t.Helper()
	station, command := stationOfC1, uuid.NewString()
	downloadURL, err := f.svc.DownloadURL(context.Background(), file, files.DownloadOptions{
		Protocol: protocol, TTL: time.Hour, MaxLen: 512, ForOrgId: orgC1, StationKey: &station, CommandId: &command,
	})
	require.NoError(t, err)
	return f.credential(t, downloadURL)
}

func (f *fixture) dial(t *testing.T) *ftpClient {
	t.Helper()
	c, code, msg := dial(t, f.srv.Addr())
	require.Equal(t, 220, code, msg)
	return c
}

// login logs in and expects it to work.
func (f *fixture) login(t *testing.T, user, pass string) *ftpClient {
	t.Helper()
	c := f.dial(t)
	code, msg := c.login(user, pass)
	require.Equal(t, 230, code, msg)
	return c
}

// refused logs in and returns the reply, which must be 530.
func (f *fixture) refused(t *testing.T, user, pass string) string {
	t.Helper()
	c := f.dial(t)
	code, msg := c.login(user, pass)
	require.Equal(t, 530, code, msg)
	return msg
}

func (f *fixture) file(t *testing.T, id string) *store.FileRecord {
	t.Helper()
	file, err := f.engine.GetFile(context.Background(), id)
	require.NoError(t, err)
	return file
}

func randomBytes(t *testing.T, n int) []byte {
	t.Helper()
	content := make([]byte, n)
	_, err := rand.Read(content)
	require.NoError(t, err)
	return content
}

func sha256Hex(content []byte) string {
	sum := sha256.Sum256(content)
	return hex.EncodeToString(sum[:])
}

func TestUpload(t *testing.T) {
	f := newFixture(t)
	file, user, pass := f.stationUpload(t, store.TransferProtocolFTP)
	content := []byte("diagnostics of the charge station")

	c := f.login(t, user, pass)
	code, msg := c.stor("diag.zip", content)
	require.Equal(t, 226, code, msg)

	stored := f.file(t, file.Id)
	assert.Equal(t, store.FileStatusAvailable, stored.Status)
	assert.Equal(t, "diag.zip", stored.FileName)
	require.NotNil(t, stored.SizeBytes)
	assert.Equal(t, int64(len(content)), *stored.SizeBytes)
	require.NotNil(t, stored.Sha256)
	assert.Equal(t, sha256Hex(content), *stored.Sha256)
	assert.True(t, strings.HasPrefix(stored.ObjectKey, orgC1+"/diagnostics/"), stored.ObjectKey)

	assert.True(t, c.closedByServer(5*time.Second), "the server closes the connection after the transfer")

	t.Run("the credential works once", func(t *testing.T) {
		f.refused(t, user, pass)
	})
}

func TestUploadIntoTheDirectoriesOfTheStation(t *testing.T) {
	// the connection stays long enough for a second STOR
	f := newFixture(t, func(s *Server) { s.closeDelay = 5 * time.Second })
	file, user, pass := f.stationUpload(t, store.TransferProtocolFTP)

	c := f.login(t, user, pass)
	code, msg := c.cmd("MKD /CP001/")
	assert.Equal(t, 257, code, msg)
	code, msg = c.cmd("CWD /CP001/")
	assert.Equal(t, 250, code, msg)
	listing, code, msg := c.list("")
	assert.Equal(t, 226, code, msg)
	assert.Empty(t, listing)

	for _, command := range []string{"SIZE diag.zip", "MDTM diag.zip", "DELE diag.zip", "RMD /CP001", "RNTO other.zip"} {
		code, msg := c.cmd("%s", command)
		assert.GreaterOrEqual(t, code, 500, command+": "+msg)
	}
	_, code, msg = c.retr("diag.zip")
	assert.Equal(t, 550, code, "RETR: "+msg)
	code, msg = c.cmd("REST 10")
	require.Equal(t, 350, code, msg)
	code, msg = c.stor("diag.zip", []byte("resumed"))
	assert.Equal(t, 550, code, "STOR after REST: "+msg)
	data := c.passive()
	code, msg = c.cmd("APPE diag.zip")
	assert.Equal(t, 550, code, "APPE: "+msg)
	_ = data.Close()
	assert.Equal(t, store.FileStatusPending, f.file(t, file.Id).Status, "nothing was uploaded yet")

	code, msg = c.stor("diag.zip", []byte("log lines"))
	require.Equal(t, 226, code, msg)
	stored := f.file(t, file.Id)
	assert.Equal(t, store.FileStatusAvailable, stored.Status)
	assert.Equal(t, "diag.zip", stored.FileName)

	t.Run("a second STOR is refused", func(t *testing.T) {
		code, msg := c.stor("again.zip", []byte("more"))
		assert.Equal(t, 550, code, msg)
	})
}

func TestRefusedLoginsAllGetTheSameAnswer(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()

	_, user, pass := f.stationUpload(t, store.TransferProtocolFTP)
	wrongPassword := f.refused(t, user, pass+"x")
	unknownUser := f.refused(t, "u0000000000z", pass)

	_, expiringUser, expiringPass := f.stationUpload(t, store.TransferProtocolFTP)
	f.clock.SetTime(time.Now().Add(2 * time.Hour))
	expired := f.refused(t, expiringUser, expiringPass)
	f.clock.SetTime(time.Now())

	notPending, notPendingUser, notPendingPass := f.stationUpload(t, store.TransferProtocolFTP)
	_, err := f.svc.ReceiveUpload(ctx, notPending.Id, strings.NewReader("over HTTPS"), "", "")
	require.NoError(t, err)
	uploadedAlready := f.refused(t, notPendingUser, notPendingPass)

	revoked, revokedUser, revokedPass := f.stationUpload(t, store.TransferProtocolFTP)
	_, err = f.svc.StationUploadURL(ctx, revoked, store.TransferProtocolHTTPS, time.Hour)
	require.NoError(t, err)
	revokedCredential := f.refused(t, revokedUser, revokedPass)

	for name, msg := range map[string]string{"unknown user": unknownUser, "expired": expired, "file not pending": uploadedAlready, "revoked": revokedCredential} {
		assert.Equal(t, wrongPassword, msg, name)
	}
	assert.NotContains(t, wrongPassword, user)
}

func TestUploadLargerThanTheLimit(t *testing.T) {
	f := newFixture(t)
	file, user, pass := f.stationUpload(t, store.TransferProtocolFTP)

	c := f.login(t, user, pass)
	code, msg := c.stor("diag.zip", randomBytes(t, 64<<10))
	assert.Equal(t, 552, code, msg)

	stored := f.file(t, file.Id)
	assert.Equal(t, store.FileStatusFailed, stored.Status)
	_, err := f.svc.Objects.Stat(context.Background(), stored.ObjectKey)
	assert.ErrorIs(t, err, files.ErrObjectNotFound, "nothing is left in the object store")

	t.Run("and at the limit it is taken", func(t *testing.T) {
		file, user, pass := f.stationUpload(t, store.TransferProtocolFTP)
		c := f.login(t, user, pass)
		code, msg := c.stor("diag.zip", randomBytes(t, stationLimit))
		assert.Equal(t, 226, code, msg)
		assert.Equal(t, store.FileStatusAvailable, f.file(t, file.Id).Status)
	})

	t.Run("an empty upload fails the file", func(t *testing.T) {
		file, user, pass := f.stationUpload(t, store.TransferProtocolFTP)
		c := f.login(t, user, pass)
		code, msg := c.stor("diag.zip", nil)
		assert.Equal(t, 550, code, msg)
		assert.Equal(t, store.FileStatusFailed, f.file(t, file.Id).Status)
	})
}

func TestFirmwareDownload(t *testing.T) {
	f := newFixture(t)
	content := randomBytes(t, 100<<10)
	file := f.firmware(t, content)
	user, pass, path := f.firmwareCredential(t, file, store.TransferProtocolFTP)
	assert.Equal(t, "/"+firmwareName, path)

	c := f.login(t, user, pass)
	listing, code, msg := c.list("/")
	require.Equal(t, 226, code, msg)
	lines := strings.Split(strings.TrimSpace(listing), "\n")
	require.Len(t, lines, 1, listing)
	assert.True(t, strings.HasSuffix(strings.TrimSpace(lines[0]), " "+firmwareName), listing)
	assert.Contains(t, lines[0], " "+strconv.Itoa(len(content))+" ")

	code, msg = c.cmd("SIZE %s", path)
	assert.Equal(t, 213, code, msg)
	assert.Equal(t, strconv.Itoa(len(content)), msg)

	code, msg = c.cmd("CWD /firmware")
	assert.Equal(t, 550, code, msg)
	_, code, msg = c.retr("/other.bin")
	assert.Equal(t, 550, code, "another name: "+msg)
	code, msg = c.stor(firmwareName, []byte("replaced"))
	assert.Equal(t, 550, code, "STOR: "+msg)
	for _, command := range []string{"DELE " + firmwareName, "MKD /new", "RMD /", "RNTO other.bin"} {
		code, msg := c.cmd("%s", command)
		assert.GreaterOrEqual(t, code, 500, command+": "+msg)
	}

	downloaded, code, msg := c.retr(path)
	require.Equal(t, 226, code, msg)
	assert.True(t, bytes.Equal(content, downloaded), "the same bytes")
	assert.True(t, c.closedByServer(5*time.Second), "the server closes the connection after the transfer")

	t.Run("the credential works for one complete download", func(t *testing.T) {
		f.refused(t, user, pass)
	})
}

func TestFirmwareDownloadThatBrokeOffResumes(t *testing.T) {
	f := newFixture(t)
	// larger than what the sockets buffer, so that the download is cut off on its way
	content := randomBytes(t, 32<<20)
	file := f.firmware(t, content)
	user, pass, path := f.firmwareCredential(t, file, store.TransferProtocolFTP)

	c := f.login(t, user, pass)
	first := c.retrSome(path, 1000)
	code, msg := c.cmd("QUIT")
	assert.Equal(t, 221, code, msg)

	c = f.login(t, user, pass)
	code, msg = c.cmd("REST %d", len(first))
	require.Equal(t, 350, code, msg)
	rest, code, msg := c.retr(path)
	require.Equal(t, 226, code, msg)
	assert.True(t, bytes.Equal(content, append(first, rest...)), "the resumed download completes the file")

	f.refused(t, user, pass)
}

func TestFirmwareLoginsThatAreRefused(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()

	t.Run("the file was deleted", func(t *testing.T) {
		file := f.firmware(t, []byte("image"))
		user, pass, _ := f.firmwareCredential(t, file, store.TransferProtocolFTP)
		require.NoError(t, f.svc.Delete(ctx, file.Id))
		f.refused(t, user, pass)
	})

	t.Run("the org of the station is no longer below the owner", func(t *testing.T) {
		file := f.firmware(t, []byte("image"))
		user, pass, _ := f.firmwareCredential(t, file, store.TransferProtocolFTP)
		moved, err := f.engine.GetTenant(ctx, orgC1)
		require.NoError(t, err)
		parent := orgX
		moved.ParentId = &parent
		moved.Path = store.OrgPathLabel(orgX) + "." + store.OrgPathLabel(orgC1)
		require.NoError(t, f.engine.PutTenant(ctx, moved))
		t.Cleanup(func() {
			parent := orgP
			moved.ParentId = &parent
			moved.Path = store.OrgPathLabel(orgP) + "." + store.OrgPathLabel(orgC1)
			require.NoError(t, f.engine.PutTenant(ctx, moved))
		})
		f.refused(t, user, pass)
	})

	t.Run("a download credential of a file that is not firmware", func(t *testing.T) {
		diagnostics, _, _ := f.stationUpload(t, store.TransferProtocolFTP)
		_, err := f.svc.ReceiveUpload(ctx, diagnostics.Id, strings.NewReader("log"), "", "")
		require.NoError(t, err)
		password := "Pa55wordPa55word"
		hash := files.HashCredentialPassword(password)
		station := stationOfC1
		require.NoError(t, f.engine.CreateFileCredential(ctx, &store.FileCredential{
			FileId: diagnostics.Id, OrgId: orgC1, StationKey: &station, Purpose: store.FileCredentialDownload,
			Protocol: store.TransferProtocolFTP, Username: "dnotfirmware", SecretHash: &hash, ExpiresAt: time.Now().Add(time.Hour),
		}))
		f.secrets = append(f.secrets, password)
		f.refused(t, "dnotfirmware", password)
	})
}

func TestTenantStatus(t *testing.T) {
	ctx := context.Background()

	for _, status := range []store.TenantStatus{store.TenantStatusSuspended, store.TenantStatusCancelled} {
		t.Run("the stations of a "+string(status)+" tenant upload and download", func(t *testing.T) {
			f := newFixture(t)
			file := f.firmware(t, []byte("image"))
			for _, orgId := range []string{orgP, orgC1} {
				_, err := f.engine.SetTenantStatus(ctx, orgId, status)
				require.NoError(t, err)
			}

			upload, user, pass := f.stationUpload(t, store.TransferProtocolFTP)
			code, msg := f.login(t, user, pass).stor("diag.zip", []byte("log"))
			require.Equal(t, 226, code, msg)
			assert.Equal(t, store.FileStatusAvailable, f.file(t, upload.Id).Status)

			user, pass, path := f.firmwareCredential(t, file, store.TransferProtocolFTP)
			content, code, msg := f.login(t, user, pass).retr(path)
			require.Equal(t, 226, code, msg)
			assert.Equal(t, "image", string(content))
		})
	}

	t.Run("a tenant that is being purged is refused", func(t *testing.T) {
		f := newFixture(t)
		file := f.firmware(t, []byte("image"))
		_, uploadUser, uploadPass := f.stationUpload(t, store.TransferProtocolFTP)
		downloadUser, downloadPass, _ := f.firmwareCredential(t, file, store.TransferProtocolFTP)
		_, err := f.engine.SetTenantStatus(ctx, orgC1, store.TenantStatusCancelled)
		require.NoError(t, err)
		require.NoError(t, f.engine.BeginTenantPurge(ctx, orgC1))

		assert.Equal(t, f.refused(t, "u0000000000z", "nothing"), f.refused(t, uploadUser, uploadPass))
		f.refused(t, downloadUser, downloadPass)
	})
}

func TestTLS(t *testing.T) {
	serverTLS, clientTLS := selfSigned(t)

	t.Run("an FTPS credential needs TLS", func(t *testing.T) {
		f := newFixture(t, func(s *Server) { s.TLS = serverTLS })
		file, user, pass := f.stationUpload(t, store.TransferProtocolFTPS)
		f.refused(t, user, pass)

		c := f.dial(t)
		c.authTLS(clientTLS)
		code, msg := c.login(user, pass)
		require.Equal(t, 230, code, msg)
		code, msg = c.stor("diag.zip", []byte("over TLS"))
		require.Equal(t, 226, code, msg)
		assert.Equal(t, store.FileStatusAvailable, f.file(t, file.Id).Status)
	})

	t.Run("an FTPS credential needs TLS on the data connection too", func(t *testing.T) {
		f := newFixture(t, func(s *Server) { s.TLS = serverTLS })
		file, user, pass := f.stationUpload(t, store.TransferProtocolFTPS)
		c := f.dial(t)
		c.authTLS(clientTLS)
		code, msg := c.login(user, pass)
		require.Equal(t, 230, code, msg)
		code, msg = c.cmd("PROT C")
		require.Equal(t, 200, code, msg)
		c.protP = false
		code, msg = c.stor("diag.zip", []byte("in the clear"))
		assert.Equal(t, 421, code, msg)
		assert.Equal(t, store.FileStatusPending, f.file(t, file.Id).Status)
	})

	t.Run("tls_mode required refuses a plain login", func(t *testing.T) {
		f := newFixture(t, func(s *Server) { s.TLS, s.Config.TLSMode = serverTLS, TLSRequired })
		_, user, pass := f.stationUpload(t, store.TransferProtocolFTP)
		code, msg := f.dial(t).login(user, pass)
		assert.Equal(t, 421, code, msg)

		c := f.dial(t)
		c.authTLS(clientTLS)
		code, msg = c.login(user, pass)
		assert.Equal(t, 230, code, msg)
	})

	t.Run("implicit FTPS", func(t *testing.T) {
		f := newFixture(t, func(s *Server) { s.TLS, s.Config.ImplicitTLSAddr = serverTLS, "127.0.0.1:0" })
		file := f.firmware(t, []byte("image"))
		user, pass, path := f.firmwareCredential(t, file, store.TransferProtocolFTPS)
		c, code, msg := dialImplicitTLS(t, f.srv.ImplicitTLSAddr(), clientTLS)
		require.Equal(t, 220, code, msg)
		code, msg = c.login(user, pass)
		require.Equal(t, 230, code, msg)
		content, code, msg := c.retr(path)
		require.Equal(t, 226, code, msg)
		assert.Equal(t, "image", string(content))
	})

	t.Run("without TLS, AUTH TLS is refused", func(t *testing.T) {
		f := newFixture(t)
		code, msg := f.dial(t).cmd("AUTH TLS")
		assert.GreaterOrEqual(t, code, 500, msg)
	})
}

func TestFailedLoginsFromOneAddress(t *testing.T) {
	f := newFixture(t)
	_, user, pass := f.stationUpload(t, store.TransferProtocolFTP)
	for i := 0; i < 10; i++ {
		f.refused(t, user, "wrong")
	}
	f.refused(t, user, pass)

	f.clock.SetTime(f.clock.Now().Add(time.Minute))
	f.login(t, user, pass)
}

func TestTheFileServiceIsNotReady(t *testing.T) {
	var svc *files.Service
	var mu sync.Mutex
	provider, err := files.NewDeferredProvider(func(context.Context) (*files.Service, error) {
		mu.Lock()
		defer mu.Unlock()
		if svc == nil {
			return nil, errors.New("no secret yet")
		}
		return svc, nil
	}, errors.New("no secret yet"))
	require.NoError(t, err)
	provider.RetryPause, provider.RetryMax = 10*time.Millisecond, 10*time.Millisecond

	f := newFixture(t, func(s *Server) { s.Files = provider })
	_, code, msg := dial(t, f.srv.Addr())
	assert.Equal(t, 421, code, msg)

	rec := httptest.NewRecorder()
	f.srv.HealthHandler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/health", nil))
	assert.Equal(t, http.StatusServiceUnavailable, rec.Code)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	mu.Lock()
	svc = f.svc
	mu.Unlock()
	go provider.Run(ctx)
	require.Eventually(t, provider.Ready, 5*time.Second, 10*time.Millisecond)

	_, user, pass := f.stationUpload(t, store.TransferProtocolFTP)
	f.login(t, user, pass)
}

func TestMaxClients(t *testing.T) {
	f := newFixture(t, func(s *Server) { s.Config.MaxClients = 1 })
	first := f.dial(t)
	_, code, msg := dial(t, f.srv.Addr())
	assert.Equal(t, 421, code, msg)

	code, msg = first.cmd("QUIT")
	require.Equal(t, 221, code, msg)
	require.Eventually(t, func() bool { return f.srv.active.Load() == 0 }, 5*time.Second, 10*time.Millisecond)
	f.dial(t)
}

func TestHealthAndMetrics(t *testing.T) {
	f := newFixture(t)
	handler := f.srv.HealthHandler()

	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/health", nil))
	assert.Equal(t, http.StatusOK, rec.Code)
	assert.JSONEq(t, `{"status":"OK"}`, rec.Body.String())

	f.refused(t, "u0000000000z", "nothing")
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	assert.Equal(t, http.StatusOK, rec.Code)
	for _, metric := range []string{"maeve_ftp_sessions", "maeve_ftp_failed_logins_total", "maeve_ftp_uploads_total", "maeve_ftp_sent_bytes_total"} {
		assert.Contains(t, rec.Body.String(), metric)
	}
}
