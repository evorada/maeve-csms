// SPDX-License-Identifier: Apache-2.0

package registry_test

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/thoughtworks/maeve-csms/gateway/registry"
	"golang.org/x/exp/slog"
)

// gatewayIdentity is the URI SAN of the client certificate of the gateway in the tests.
const gatewayIdentity = "spiffe://example.org/maeve-gateway"

// testCA is a CA of a test with its key.
type testCA struct {
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
}

// testPair is a certificate that a testCA issued, with its key.
type testPair struct {
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
}

func newTestCA(t *testing.T, commonName string) *testCA {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	template := &x509.Certificate{
		SerialNumber:          randomSerial(t),
		Subject:               pkix.Name{CommonName: commonName},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	require.NoError(t, err)
	cert, err := x509.ParseCertificate(der)
	require.NoError(t, err)
	return &testCA{cert: cert, key: key}
}

// issue returns a certificate that the CA signed: a server certificate for 127.0.0.1
// when server is true, otherwise a client certificate with the URI SAN of the gateway.
func (ca *testCA) issue(t *testing.T, commonName string, server bool) *testPair {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	template := &x509.Certificate{
		SerialNumber:          randomSerial(t),
		Subject:               pkix.Name{CommonName: commonName},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageDigitalSignature,
	}
	if server {
		template.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}
		template.IPAddresses = []net.IP{net.IPv4(127, 0, 0, 1)}
	} else {
		template.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}
		uri, err := url.Parse(gatewayIdentity)
		require.NoError(t, err)
		template.URIs = []*url.URL{uri}
	}
	der, err := x509.CreateCertificate(rand.Reader, template, ca.cert, &key.PublicKey, ca.key)
	require.NoError(t, err)
	cert, err := x509.ParseCertificate(der)
	require.NoError(t, err)
	return &testPair{cert: cert, key: key}
}

func randomSerial(t *testing.T) *big.Int {
	t.Helper()
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 127))
	require.NoError(t, err)
	return serial.Add(serial, big.NewInt(1))
}

func (p *testPair) certPEM() string {
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: p.cert.Raw}))
}

func (p *testPair) keyPEM(t *testing.T) string {
	t.Helper()
	der, err := x509.MarshalPKCS8PrivateKey(p.key)
	require.NoError(t, err)
	return string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))
}

func (p *testPair) tlsCertificate() tls.Certificate {
	return tls.Certificate{Certificate: [][]byte{p.cert.Raw}, PrivateKey: p.key, Leaf: p.cert}
}

func writeFile(t *testing.T, name, content string) {
	t.Helper()
	require.NoError(t, os.WriteFile(name, []byte(content), 0o600))
}

// writePair writes the certificate and the key to the files, and returns their names.
func writePair(t *testing.T, dir string, pair *testPair) (certFile, keyFile string) {
	t.Helper()
	certFile, keyFile = filepath.Join(dir, "gateway-client.pem"), filepath.Join(dir, "gateway-client.key")
	writeFile(t, certFile, pair.certPEM())
	writeFile(t, keyFile, pair.keyPEM(t))
	return certFile, keyFile
}

// mtlsManager is a stand-in for the internal listener of a manager that needs a client
// certificate of clientCA. It answers every lookup, closes every connection after its
// answer (so that every request makes a handshake) and records the common names of the
// client certificates that it was given, by path.
type mtlsManager struct {
	*httptest.Server
	mu        sync.Mutex
	presented map[string][]string
}

func newMTLSManager(t *testing.T, serverCA, clientCA *testCA) *mtlsManager {
	t.Helper()
	m := &mtlsManager{presented: map[string][]string{}}
	m.Server = httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		m.mu.Lock()
		m.presented[r.URL.Path] = append(m.presented[r.URL.Path], r.TLS.VerifiedChains[0][0].Subject.CommonName)
		m.mu.Unlock()

		w.Header().Set("Connection", "close")
		switch {
		case r.URL.Path == "/_internal/v1/station-auth":
			_, _ = w.Write([]byte(multiTenantStationAuth))
		case r.URL.Path == "/_internal/v1/tenants/0193b2c4-0000-7000-8000-000000000001/trust":
			_, _ = w.Write([]byte(`{"orgId":"0193b2c4-0000-7000-8000-000000000001","anchors":[],"revoked":[]}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	clientCAs := x509.NewCertPool()
	clientCAs.AddCert(clientCA.cert)
	m.TLS = &tls.Config{
		MinVersion:   tls.VersionTLS12,
		ClientAuth:   tls.RequireAndVerifyClientCert,
		ClientCAs:    clientCAs,
		Certificates: []tls.Certificate{serverCA.issue(t, "manager", true).tlsCertificate()},
	}
	m.StartTLS()
	t.Cleanup(m.Close)
	return m
}

func (m *mtlsManager) presentedFor(path string) []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]string{}, m.presented[path]...)
}

func caFile(t *testing.T, dir string, ca *testCA) string {
	t.Helper()
	name := filepath.Join(dir, "internal-ca.pem")
	writeFile(t, name, string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: ca.cert.Raw})))
	return name
}

func TestRemoteRegistryOverMutualTLS(t *testing.T) {
	serverCA, clientCA := newTestCA(t, "Internal Server CA"), newTestCA(t, "Internal Client CA")
	manager := newMTLSManager(t, serverCA, clientCA)
	dir := t.TempDir()
	certFile, keyFile := writePair(t, dir, clientCA.issue(t, "gateway", false))
	managerCA := caFile(t, dir, serverCA)

	reloader, err := registry.NewKeyPairReloader(certFile, keyFile, 0, nil)
	require.NoError(t, err)
	client, err := registry.NewMTLSClient(reloader, managerCA, 5*time.Second)
	require.NoError(t, err)
	assert.Equal(t, 5*time.Second, client.Timeout)

	t.Run("every lookup presents the client certificate", func(t *testing.T) {
		reg := registry.RemoteRegistry{ManagerApiAddr: manager.URL, HTTPClient: client}

		cs, err := reg.LookupChargeStation(context.Background(), "a.example.com", "cs001")
		require.NoError(t, err)
		require.NotNil(t, cs)
		assert.Equal(t, "aaaa.cs001", cs.StationKey)

		cert, err := reg.LookupCertificate(context.Background(), "unknown")
		require.NoError(t, err)
		assert.Nil(t, cert)

		trust, err := reg.LookupTrust(context.Background(), "0193b2c4-0000-7000-8000-000000000001")
		require.NoError(t, err)
		assert.NotNil(t, trust)

		for _, path := range []string{"/_internal/v1/station-auth", "/_internal/v1/certificates/unknown",
			"/_internal/v1/tenants/0193b2c4-0000-7000-8000-000000000001/trust"} {
			assert.Equal(t, []string{"gateway"}, manager.presentedFor(path), path)
		}
	})

	t.Run("without a client certificate the manager refuses the connection", func(t *testing.T) {
		roots := x509.NewCertPool()
		roots.AddCert(serverCA.cert)
		withoutCert := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{
			TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: roots},
		}}
		reg := registry.RemoteRegistry{ManagerApiAddr: manager.URL, HTTPClient: withoutCert}
		cs, err := reg.LookupChargeStation(context.Background(), "a.example.com", "cs001")
		assert.Error(t, err)
		assert.Nil(t, cs)
	})

	t.Run("a manager whose certificate another CA issued is refused", func(t *testing.T) {
		otherCA := caFile(t, t.TempDir(), newTestCA(t, "Other CA"))
		otherClient, err := registry.NewMTLSClient(reloader, otherCA, 5*time.Second)
		require.NoError(t, err)
		reg := registry.RemoteRegistry{ManagerApiAddr: manager.URL, HTTPClient: otherClient}
		cs, err := reg.LookupChargeStation(context.Background(), "a.example.com", "cs001")
		require.Error(t, err)
		assert.ErrorContains(t, err, "certificate")
		assert.Nil(t, cs)
	})

	t.Run("without a CA file the CAs of the system are the roots, never any CA", func(t *testing.T) {
		systemClient, err := registry.NewMTLSClient(reloader, "", 5*time.Second)
		require.NoError(t, err)
		reg := registry.RemoteRegistry{ManagerApiAddr: manager.URL, HTTPClient: systemClient}
		cs, err := reg.LookupChargeStation(context.Background(), "a.example.com", "cs001")
		require.Error(t, err)
		assert.ErrorContains(t, err, "certificate")
		assert.Nil(t, cs)
	})

	t.Run("the client speaks TLS 1.2 or newer", func(t *testing.T) {
		transport, ok := client.Transport.(*http.Transport)
		require.True(t, ok)
		assert.Equal(t, uint16(tls.VersionTLS12), transport.TLSClientConfig.MinVersion)
		assert.False(t, transport.TLSClientConfig.InsecureSkipVerify)
	})
}

func TestKeyPairReloaderUsesARenewedCertificate(t *testing.T) {
	var logged bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logged, nil)))
	defer slog.SetDefault(previous)

	serverCA, clientCA := newTestCA(t, "Internal Server CA"), newTestCA(t, "Internal Client CA")
	manager := newMTLSManager(t, serverCA, clientCA)
	dir := t.TempDir()
	certFile, keyFile := writePair(t, dir, clientCA.issue(t, "gateway-1", false))

	var mu sync.Mutex
	now := time.Now()
	clock := func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		mu.Lock()
		defer mu.Unlock()
		now = now.Add(d)
	}

	reloader, err := registry.NewKeyPairReloader(certFile, keyFile, time.Minute, clock)
	require.NoError(t, err)
	client, err := registry.NewMTLSClient(reloader, caFile(t, dir, serverCA), 5*time.Second)
	require.NoError(t, err)
	reg := registry.RemoteRegistry{ManagerApiAddr: manager.URL, HTTPClient: client}
	presented := func() string {
		t.Helper()
		_, err := reg.LookupChargeStation(context.Background(), "a.example.com", "cs001")
		require.NoError(t, err)
		names := manager.presentedFor("/_internal/v1/station-auth")
		return names[len(names)-1]
	}

	assert.Equal(t, "gateway-1", presented())

	second := clientCA.issue(t, "gateway-2", false)
	writePair(t, dir, second)
	// the files are read at most once a minute
	advance(59 * time.Second)
	assert.Equal(t, "gateway-1", presented())
	advance(time.Second)
	assert.Equal(t, "gateway-2", presented())
	assert.Equal(t, "gateway-2", reloader.Leaf().Subject.CommonName)
	assert.Contains(t, logged.String(), "using the renewed client certificate for the manager")

	// a renewal that is half written: the certificate is new, the key is the old one
	third := clientCA.issue(t, "gateway-3", false)
	writeFile(t, certFile, third.certPEM())
	advance(time.Minute)
	assert.Equal(t, "gateway-2", presented())
	assert.Contains(t, logged.String(), "the client certificate for the manager changed but cannot be used")
	// and done at the next check
	writeFile(t, keyFile, third.keyPEM(t))
	advance(time.Minute)
	assert.Equal(t, "gateway-3", presented())

	// files that are gone never leave the gateway without a certificate
	require.NoError(t, os.Remove(certFile))
	require.NoError(t, os.Remove(keyFile))
	advance(time.Minute)
	assert.Equal(t, "gateway-3", presented())
	assert.Contains(t, logged.String(), "reading the client certificate for the manager again failed")

	// the log names the files, never what they hold
	assert.NotContains(t, logged.String(), "PRIVATE KEY")
	assert.NotContains(t, logged.String(), "BEGIN CERTIFICATE")
}

func TestNewKeyPairReloaderRefusesAPairThatCannotBeUsed(t *testing.T) {
	ca := newTestCA(t, "Internal Client CA")
	dir := t.TempDir()
	certFile, keyFile := writePair(t, dir, ca.issue(t, "gateway", false))
	otherKey := filepath.Join(dir, "other.key")
	writeFile(t, otherKey, ca.issue(t, "other", false).keyPEM(t))
	missing := filepath.Join(dir, "missing.pem")

	for name, test := range map[string]struct {
		certFile, keyFile string
		wantErr           string
	}{
		"no certificate file": {missing, keyFile, "reading the client certificate"},
		"no key file":         {certFile, missing, "reading the client key"},
		"a key that is not the one of the certificate": {certFile, otherKey, "private key does not match public key"},
		"a key file as the certificate":                {keyFile, keyFile, "using the client certificate and key"},
	} {
		t.Run(name, func(t *testing.T) {
			reloader, err := registry.NewKeyPairReloader(test.certFile, test.keyFile, 0, nil)
			require.Error(t, err)
			assert.ErrorContains(t, err, test.wantErr)
			assert.Nil(t, reloader)
		})
	}
}

func TestNewMTLSClientRefusesACAFileThatCannotBeUsed(t *testing.T) {
	ca := newTestCA(t, "Internal Client CA")
	dir := t.TempDir()
	certFile, keyFile := writePair(t, dir, ca.issue(t, "gateway", false))
	reloader, err := registry.NewKeyPairReloader(certFile, keyFile, 0, nil)
	require.NoError(t, err)

	notPEM := filepath.Join(dir, "not-pem.txt")
	writeFile(t, notPEM, "no certificate")
	for _, file := range []string{filepath.Join(dir, "missing.pem"), notPEM} {
		client, err := registry.NewMTLSClient(reloader, file, 5*time.Second)
		require.Error(t, err, file)
		assert.Nil(t, client)
	}

	client, err := registry.NewMTLSClient(nil, "", 5*time.Second)
	require.Error(t, err)
	assert.Nil(t, client)
}
