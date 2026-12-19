// SPDX-License-Identifier: Apache-2.0

package ftp

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"io"
	"math/big"
	"net"
	"net/textproto"
	"regexp"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// ftpClient is the FTP client of the tests: the commands are sent as they are written, so
// that a test sees every reply of the server.
type ftpClient struct {
	t    *testing.T
	conn net.Conn
	text *textproto.Conn
	// tlsConfig is set after AUTH TLS; protP says that the data connections use TLS
	tlsConfig *tls.Config
	protP     bool
}

const clientTimeout = 10 * time.Second

// dial connects to the control port and returns the client and the greeting.
func dial(t *testing.T, addr string) (*ftpClient, int, string) {
	t.Helper()
	conn, err := net.DialTimeout("tcp", addr, clientTimeout)
	require.NoError(t, err)
	return newClient(t, conn)
}

// dialImplicitTLS connects to the control port of implicit FTPS.
func dialImplicitTLS(t *testing.T, addr string, cfg *tls.Config) (*ftpClient, int, string) {
	t.Helper()
	conn, err := tls.DialWithDialer(&net.Dialer{Timeout: clientTimeout}, "tcp", addr, cfg)
	require.NoError(t, err)
	c, code, msg := newClient(t, conn)
	c.tlsConfig, c.protP = cfg, true
	return c, code, msg
}

func newClient(t *testing.T, conn net.Conn) (*ftpClient, int, string) {
	c := &ftpClient{t: t, conn: conn, text: textproto.NewConn(conn)}
	t.Cleanup(func() { _ = c.conn.Close() })
	code, msg := c.read()
	return c, code, msg
}

func (c *ftpClient) read() (int, string) {
	c.t.Helper()
	require.NoError(c.t, c.conn.SetReadDeadline(time.Now().Add(clientTimeout)))
	code, msg, err := c.text.ReadResponse(0)
	require.NoError(c.t, err)
	return code, msg
}

// cmd sends a command and returns the reply.
func (c *ftpClient) cmd(format string, args ...any) (int, string) {
	c.t.Helper()
	require.NoError(c.t, c.text.PrintfLine(format, args...))
	return c.read()
}

// login sends USER and, when the server asks for it, PASS.
func (c *ftpClient) login(user, pass string) (int, string) {
	c.t.Helper()
	code, msg := c.cmd("USER %s", user)
	if code != 331 {
		return code, msg
	}
	return c.cmd("PASS %s", pass)
}

// authTLS switches the control connection to TLS, and the data connections too.
func (c *ftpClient) authTLS(cfg *tls.Config) {
	c.t.Helper()
	code, msg := c.cmd("AUTH TLS")
	require.Equal(c.t, 234, code, msg)
	tlsConn := tls.Client(c.conn, cfg)
	require.NoError(c.t, tlsConn.Handshake())
	c.conn, c.text, c.tlsConfig = tlsConn, textproto.NewConn(tlsConn), cfg
	code, msg = c.cmd("PBSZ 0")
	require.Equal(c.t, 200, code, msg)
	code, msg = c.cmd("PROT P")
	require.Equal(c.t, 200, code, msg)
	c.protP = true
}

var epsvPort = regexp.MustCompile(`\(\|\|\|(\d+)\|\)`)

// passive asks for a passive data connection and opens it.
func (c *ftpClient) passive() net.Conn {
	c.t.Helper()
	code, msg := c.cmd("EPSV")
	require.Equal(c.t, 229, code, msg)
	match := epsvPort.FindStringSubmatch(msg)
	require.NotNil(c.t, match, msg)
	host, _, err := net.SplitHostPort(c.conn.RemoteAddr().String())
	require.NoError(c.t, err)
	port, err := strconv.Atoi(match[1])
	require.NoError(c.t, err)
	data, err := net.DialTimeout("tcp", net.JoinHostPort(host, strconv.Itoa(port)), clientTimeout)
	require.NoError(c.t, err)
	if c.protP {
		data = tls.Client(data, c.tlsConfig)
	}
	require.NoError(c.t, data.SetDeadline(time.Now().Add(clientTimeout)))
	return data
}

// stor uploads the content and returns the last reply.
func (c *ftpClient) stor(name string, content []byte) (int, string) {
	c.t.Helper()
	data := c.passive()
	defer data.Close()
	code, msg := c.cmd("STOR %s", name)
	if code != 150 {
		return code, msg
	}
	// a server that refuses the rest stops reading
	_, _ = data.Write(content)
	_ = data.Close()
	return c.read()
}

// retr downloads a file and returns its content and the last reply.
func (c *ftpClient) retr(name string) ([]byte, int, string) {
	c.t.Helper()
	data := c.passive()
	defer data.Close()
	code, msg := c.cmd("RETR %s", name)
	if code != 150 {
		return nil, code, msg
	}
	content, err := io.ReadAll(data)
	require.NoError(c.t, err)
	code, msg = c.read()
	return content, code, msg
}

// retrSome reads the first n bytes of a download and then closes the data connection.
func (c *ftpClient) retrSome(name string, n int) []byte {
	c.t.Helper()
	data := c.passive()
	code, msg := c.cmd("RETR %s", name)
	require.Equal(c.t, 150, code, msg)
	content := make([]byte, n)
	_, err := io.ReadFull(data, content)
	require.NoError(c.t, err)
	_ = data.Close()
	code, msg = c.read()
	require.NotEqual(c.t, 226, code, "the download was not cut off: "+msg)
	return content
}

// list returns the listing of LIST and the last reply.
func (c *ftpClient) list(path string) (string, int, string) {
	c.t.Helper()
	data := c.passive()
	defer data.Close()
	code, msg := c.cmd("LIST %s", path)
	if code != 150 {
		return "", code, msg
	}
	listing, err := io.ReadAll(data)
	require.NoError(c.t, err)
	code, msg = c.read()
	return string(listing), code, msg
}

// closedByServer reports whether the server closes the control connection within the
// timeout, without a further command.
func (c *ftpClient) closedByServer(timeout time.Duration) bool {
	c.t.Helper()
	require.NoError(c.t, c.conn.SetReadDeadline(time.Now().Add(timeout)))
	_, err := c.text.ReadLine()
	var netErr net.Error
	return err != nil && !(errors.As(err, &netErr) && netErr.Timeout())
}

// selfSigned returns the TLS configuration of a server with a certificate for
// ftp.example.com and 127.0.0.1, and the configuration of a client that trusts it.
func selfSigned(t *testing.T) (server, client *tls.Config) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: ftpHost},
		DNSNames:     []string{ftpHost},
		IPAddresses:  []net.IP{net.IPv4(127, 0, 0, 1)},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	require.NoError(t, err)
	leaf, err := x509.ParseCertificate(der)
	require.NoError(t, err)
	roots := x509.NewCertPool()
	roots.AddCert(leaf)
	server = &tls.Config{MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key, Leaf: leaf}}}
	client = &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: roots, ServerName: ftpHost, ClientSessionCache: tls.NewLRUClientSessionCache(4)}
	return server, client
}
