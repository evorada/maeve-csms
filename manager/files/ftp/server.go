// SPDX-License-Identifier: Apache-2.0

// Package ftp is the FTP ingress of the file service: the FTP and FTPS server through
// which the charge stations that cannot use HTTPS upload their diagnostics and logs and
// download firmware. It runs as a process of its own (manager ftp), because a passive
// data connection must reach the process that holds its control connection.
//
// A charge station logs in with the credential that files.Service put into its URL: a
// user name and a password that work for one file, one transfer and a short time. The
// server never holds a file itself: an upload goes through files.Service.ReceiveUpload
// into the object store, a download comes from the object store.
package ftp

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	stdslog "log/slog"
	"net"
	"sync"
	"sync/atomic"
	"time"

	ftpserver "github.com/fclairamb/ftpserverlib"
	"golang.org/x/exp/slog"
	"k8s.io/utils/clock"

	"github.com/thoughtworks/maeve-csms/manager/files"
	"github.com/thoughtworks/maeve-csms/manager/store"
)

// TLSMode says whether the control connections use TLS.
type TLSMode string

const (
	// TLSOptional takes plain FTP and explicit FTPS (AUTH TLS).
	TLSOptional TLSMode = "optional"
	// TLSRequired takes explicit FTPS only.
	TLSRequired TLSMode = "required"
	// TLSDisabled takes plain FTP only.
	TLSDisabled TLSMode = "disabled"
)

const (
	// loginTimeout bounds what a login asks the stores.
	loginTimeout = 10 * time.Second
	// closeAfterTransfer is how long the server keeps a control connection after the
	// transfer that its credential was for.
	closeAfterTransfer = 2 * time.Second
	// shutdownGrace is how long a server that stops waits for the transfers that run.
	shutdownGrace = 20 * time.Second
	// refuseTimeout bounds the 421 answer to a connection that is not taken.
	refuseTimeout = 5 * time.Second
)

// errLoginIncorrect is the answer to every login that is refused, whatever the reason, so
// that nobody learns which user names exist.
var errLoginIncorrect = errors.New("login incorrect")

// Config is how the FTP ingress listens and what it allows.
type Config struct {
	// ListenAddr is the address of the control port: plain FTP and explicit FTPS.
	ListenAddr string
	// ImplicitTLSAddr is the address of the control port of implicit FTPS, "" for none.
	ImplicitTLSAddr string
	// PublicIP is the IPv4 address that a PASV reply announces; "" announces the address
	// on which the control connection came in.
	PublicIP string
	// PassivePortStart and PassivePortEnd are the first and the last port of the passive
	// data connections.
	PassivePortStart, PassivePortEnd int
	TLSMode                          TLSMode
	// MaxClients is the most control connections at the same time.
	MaxClients int
	// IdleTimeout ends a control connection without a command for so long, and MaxSession
	// one that is open for so long.
	IdleTimeout time.Duration
	MaxSession  time.Duration
	// MaxFailedLoginsPerMinute is how many logins from one address may fail in a minute:
	// every login after them is refused until the minute is over.
	MaxFailedLoginsPerMinute int
}

// Server is the FTP ingress. Fill its fields, then call ListenAndServe (or Listen and
// Serve). It is not reused after Serve returned.
type Server struct {
	// Files hands out the file service. While it is not ready, every new connection is
	// answered with 421 and closed.
	Files  *files.Provider
	Config Config
	// TLS is the TLS configuration of FTPS; nil when TLSMode is TLSDisabled.
	TLS *tls.Config
	// Clock is the real clock when nil.
	Clock clock.PassiveClock

	// closeDelay is closeAfterTransfer, shorter in the tests
	closeDelay time.Duration

	ctx       context.Context
	cancel    context.CancelFunc
	limiter   *loginLimiter
	listeners []*listener
	// active counts the control connections that were taken and have not ended
	active   atomic.Int64
	mu       sync.Mutex
	sessions map[ftpserver.ClientContext]*session
}

// session is what the server keeps of a control connection.
type session struct {
	cc ftpserver.ClientContext
	// ends the connection after Config.MaxSession
	maxTimer *time.Timer

	mu sync.Mutex
	// ends the connection after its transfer
	closeTimer *time.Timer
}

// closeSoon ends the connection after delay: the reply to the transfer is sent by then.
func (s *session) closeSoon(delay time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closeTimer == nil {
		s.closeTimer = time.AfterFunc(delay, func() { _ = s.cc.Close() })
	}
}

func (s *session) stop() {
	s.maxTimer.Stop()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closeTimer != nil {
		s.closeTimer.Stop()
	}
}

func (s *Server) now() time.Time {
	if s.Clock == nil {
		return time.Now()
	}
	return s.Clock.Now()
}

// Listen opens the control ports. It fails for a configuration that cannot work: no file
// service, or TLS that is asked for without a TLS configuration.
func (s *Server) Listen() error {
	switch {
	case s.Files == nil:
		return errors.New("ftp: no file service")
	case s.TLS == nil && (s.Config.TLSMode == TLSRequired || s.Config.ImplicitTLSAddr != ""):
		return errors.New("ftp: TLS is asked for, but there is no TLS configuration")
	case s.TLS != nil && s.Config.TLSMode == TLSDisabled:
		return errors.New("ftp: TLS is disabled, but there is a TLS configuration")
	}
	if s.closeDelay == 0 {
		s.closeDelay = closeAfterTransfer
	}
	s.ctx, s.cancel = context.WithCancel(context.Background())
	s.limiter = &loginLimiter{max: s.Config.MaxFailedLoginsPerMinute, now: s.now}
	s.sessions = map[ftpserver.ClientContext]*session{}

	err := s.listen(s.Config.ListenAddr, false)
	if err == nil && s.Config.ImplicitTLSAddr != "" {
		err = s.listen(s.Config.ImplicitTLSAddr, true)
	}
	if err != nil {
		s.closeListeners()
		s.cancel()
	}
	return err
}

func (s *Server) listen(addr string, implicitTLS bool) error {
	var lc net.ListenConfig
	ln, err := lc.Listen(context.Background(), "tcp", addr)
	if err != nil {
		return fmt.Errorf("ftp: %w", err)
	}
	l := &listener{Server: s, implicitTLS: implicitTLS, address: ln.Addr().String()}
	if implicitTLS {
		ln = tls.NewListener(ln, s.TLS)
	}
	l.gate = &gate{Listener: ln, s: s}
	l.ftp = ftpserver.NewFtpServer(l)
	// the library logs with the standard slog; it never logs a password
	l.ftp.Logger = stdslog.Default()
	if err := l.ftp.Listen(); err != nil {
		_ = ln.Close()
		return fmt.Errorf("ftp: %w", err)
	}
	s.listeners = append(s.listeners, l)
	slog.Info("the FTP ingress listens", "addr", l.address, "implicit_tls", implicitTLS, "tls_mode", s.Config.TLSMode)
	return nil
}

// Addr returns the address of the control port, after Listen.
func (s *Server) Addr() string {
	return s.addr(false)
}

// ImplicitTLSAddr returns the address of the control port of implicit FTPS after Listen,
// "" when there is none.
func (s *Server) ImplicitTLSAddr() string {
	return s.addr(true)
}

func (s *Server) addr(implicitTLS bool) string {
	for _, l := range s.listeners {
		if l.implicitTLS == implicitTLS {
			return l.address
		}
	}
	return ""
}

func (s *Server) closeListeners() {
	for _, l := range s.listeners {
		if err := l.ftp.Stop(); err != nil {
			slog.Warn("closing an FTP listener", "addr", l.address, "err", err)
		}
	}
}

// Serve serves the control ports that Listen opened until ctx ends or a port fails. Then
// it takes no new connection, waits shutdownGrace at most for the transfers that run, and
// ends the connections that are left.
func (s *Server) Serve(ctx context.Context) error {
	defer s.cancel()
	errCh := make(chan error, len(s.listeners))
	for _, l := range s.listeners {
		go func() { errCh <- l.ftp.Serve() }()
	}
	var err error
	select {
	case <-ctx.Done():
	case err = <-errCh:
		if err == nil {
			err = errors.New("ftp: a listener stopped")
		}
	}
	s.closeListeners()
	s.endSessions(shutdownGrace)
	return err
}

// ListenAndServe is Listen and Serve.
func (s *Server) ListenAndServe(ctx context.Context) error {
	if err := s.Listen(); err != nil {
		return err
	}
	return s.Serve(ctx)
}

// endSessions waits grace at most for the control connections to end, then ends them.
func (s *Server) endSessions(grace time.Duration) {
	deadline := time.Now().Add(grace)
	for s.active.Load() > 0 && time.Now().Before(deadline) {
		time.Sleep(100 * time.Millisecond)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for cc := range s.sessions {
		_ = cc.Close()
	}
}

// admit says why a new control connection is not taken, or "" when it is (and counts it).
func (s *Server) admit() string {
	if !s.Files.Ready() {
		return "The file service is not available now, try again later"
	}
	if s.active.Add(1) > int64(s.Config.MaxClients) {
		s.active.Add(-1)
		return "Too many connections, try again later"
	}
	return ""
}

// gate is the listener of a control port: a connection that is not taken is answered
// with 421 and closed, and the next one is accepted.
type gate struct {
	net.Listener
	s *Server
}

func (g *gate) Accept() (net.Conn, error) {
	for {
		conn, err := g.Listener.Accept()
		if err != nil {
			return nil, err
		}
		reason := g.s.admit()
		if reason == "" {
			return conn, nil
		}
		refusedConnections.Inc()
		slog.Warn("FTP connection refused", "remoteAddr", conn.RemoteAddr().String(), "reason", reason)
		go func() {
			_ = conn.SetDeadline(time.Now().Add(refuseTimeout))
			_, _ = io.WriteString(conn, "421 "+reason+"\r\n")
			_ = conn.Close()
		}()
	}
}

// listener is the driver of one control port.
type listener struct {
	*Server
	implicitTLS bool
	address     string
	gate        *gate
	ftp         *ftpserver.FtpServer
}

func (l *listener) GetSettings() (*ftpserver.Settings, error) {
	settings := &ftpserver.Settings{
		Listener:   l.gate,
		PublicHost: l.Config.PublicIP,
		Banner:     "FTP ingress of the file service",
		PassiveTransferPortRange: ftpserver.PortRange{
			Start: l.Config.PassivePortStart,
			End:   l.Config.PassivePortEnd,
		},
		IdleTimeout: int(l.Config.IdleTimeout / time.Second),
		DisableMFMT: true,
		DisableSite: true,
		DisableSTAT: true,
		// the charge stations are usually behind NAT
		DisableActiveMode: true,
		// the files are binary: a TYPE A transfer is not changed either
		DefaultTransferType:    ftpserver.TransferTypeBinary,
		DisableASCIIConversion: true,
		// a data connection comes from the address of its control connection
		PasvConnectionsCheck: ftpserver.IPMatchRequired,
	}
	switch {
	case l.implicitTLS:
		settings.TLSRequired = ftpserver.ImplicitEncryption
	case l.Config.TLSMode == TLSRequired:
		settings.TLSRequired = ftpserver.MandatoryEncryption
	}
	return settings, nil
}

func (l *listener) GetTLSConfig() (*tls.Config, error) {
	// nil: AUTH TLS is refused
	return l.TLS, nil
}

// ClientConnected greets a control connection that the gate took.
func (s *Server) ClientConnected(cc ftpserver.ClientContext) (string, error) {
	sess := &session{cc: cc}
	sess.maxTimer = time.AfterFunc(s.Config.MaxSession, func() {
		slog.Info("FTP session ended: it was open for the longest time a session may be", "remoteAddr", cc.RemoteAddr().String())
		_ = cc.Close()
	})
	s.mu.Lock()
	s.sessions[cc] = sess
	s.mu.Unlock()
	sessions.Inc()
	return "Ready", nil
}

// ClientDisconnected forgets a control connection.
func (s *Server) ClientDisconnected(cc ftpserver.ClientContext) {
	s.mu.Lock()
	sess := s.sessions[cc]
	delete(s.sessions, cc)
	s.mu.Unlock()
	if sess != nil {
		sess.stop()
		sessions.Dec()
	}
	s.active.Add(-1)
}

func (s *Server) session(cc ftpserver.ClientContext) *session {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.sessions[cc]
}

// remoteIP returns the address of the client without its port.
func remoteIP(cc ftpserver.ClientContext) string {
	addr := cc.RemoteAddr().String()
	if host, _, err := net.SplitHostPort(addr); err == nil {
		return host
	}
	return addr
}

// AuthUser checks a login. The password is compared by files.CheckCredentialPassword
// only, and every login that is refused gets the same answer (530). It never looks at
// whether a tenant is active, suspended or cancelled: only a file of an org that is being
// purged or is purged is refused, like a credential that does not exist.
func (s *Server) AuthUser(cc ftpserver.ClientContext, user, pass string) (ftpserver.ClientDriver, error) {
	ip := remoteIP(cc)
	if !s.limiter.allowed(ip) {
		s.loginFailed(ip, user, "too many failed logins from the address")
		return nil, errLoginIncorrect
	}
	ctx, cancel := context.WithTimeout(s.ctx, loginTimeout)
	defer cancel()
	fs, why, err := s.login(ctx, cc, user, pass)
	switch {
	case err != nil:
		// not the station's fault: not counted against its address
		slog.Error("FTP login could not be checked", "user", user, "remoteIp", ip, "err", err)
		return nil, errLoginIncorrect
	case fs == nil:
		s.loginFailed(ip, user, why)
		return nil, errLoginIncorrect
	}
	slog.Info("FTP login", "user", user, "remoteIp", ip, "purpose", fs.cred.Purpose,
		"protocol", fs.cred.Protocol, "fileId", fs.file.Id, "orgId", fs.file.OrgId)
	return fs, nil
}

func (s *Server) loginFailed(ip, user, why string) {
	s.limiter.failed(ip)
	failedLogins.Inc()
	slog.Warn("FTP login refused", "user", user, "remoteIp", ip, "reason", why)
}

// login returns the file system of a login, or why it is refused, or the error that kept
// it from being checked.
func (s *Server) login(ctx context.Context, cc ftpserver.ClientContext, user, pass string) (*fileFs, string, error) {
	svc, err := s.Files.Service()
	if err != nil {
		return nil, "", err
	}
	cred, err := svc.Store.GetFileCredentialByUsername(ctx, user)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return nil, "", err
	}
	// also for a user name that does not exist: it takes as long
	if !files.CheckCredentialPassword(cred, pass, s.now()) {
		return nil, "no such user, a wrong password, or a credential that was used, revoked or has expired", nil
	}
	if cred.Protocol == store.TransferProtocolFTPS && !cc.HasTLSForControl() {
		return nil, "an FTPS credential on a connection without TLS", nil
	}
	f, err := svc.Store.GetFile(ctx, cred.FileId)
	if errors.Is(err, store.ErrNotFound) {
		return nil, "the file does not exist", nil
	}
	if err != nil {
		return nil, "", err
	}
	for _, orgId := range []string{f.OrgId, cred.OrgId} {
		tenant, err := svc.Tenants.GetTenant(ctx, orgId)
		if err != nil {
			return nil, "", err
		}
		if tenant != nil && tenant.Status.Purged() {
			return nil, "the org is being purged or is purged", nil
		}
	}
	switch cred.Purpose {
	case store.FileCredentialUpload:
		if f.Status != store.FileStatusPending || f.StationKey == nil {
			return nil, "the file takes no upload", nil
		}
	case store.FileCredentialDownload:
		if f.Status != store.FileStatusAvailable || f.Kind != store.FileKindFirmware || f.SizeBytes == nil {
			return nil, "the file cannot be downloaded", nil
		}
		usable, err := files.UsableBy(ctx, svc.Tenants, f, cred.OrgId)
		if err != nil && !errors.Is(err, files.ErrUnknownOrg) {
			return nil, "", err
		}
		if !usable {
			return nil, "the org of the credential may not use the file", nil
		}
	default:
		return nil, "a credential of an unknown purpose", nil
	}
	if cred.Protocol == store.TransferProtocolFTPS {
		// and the data connections too
		if err := cc.SetTLSRequirement(ftpserver.MandatoryEncryption); err != nil {
			return nil, "", err
		}
	}
	sess := s.session(cc)
	if sess == nil {
		return nil, "", errors.New("the session of the connection is not known")
	}
	return &fileFs{s: s, sess: sess, svc: svc, cred: cred, file: f, name: files.SafeName(f.FileName)}, "", nil
}
