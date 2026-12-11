// SPDX-License-Identifier: Apache-2.0

package cmd

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/exp/slog"
)

func TestManagerClientFlagDefaults(t *testing.T) {
	for flag, want := range map[string]string{
		"manager-api-addr":        "http://127.0.0.1:9412",
		"manager-client-cert":     "",
		"manager-client-key":      "",
		"manager-ca-cert":         "",
		"manager-request-timeout": "5s",
	} {
		f := serveCmd.Flags().Lookup(flag)
		if assert.NotNil(t, f, "flag --%s", flag) {
			assert.Equal(t, want, f.DefValue, "default of --%s", flag)
		}
	}
}

// writeSelfSignedPair writes a self-signed certificate and its key to dir, and returns
// the names of the files.
func writeSelfSignedPair(t *testing.T, dir, name string) (certFile, keyFile string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	template := &x509.Certificate{
		SerialNumber:          big.NewInt(time.Now().UnixNano()),
		Subject:               pkix.Name{CommonName: name},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	require.NoError(t, err)
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	require.NoError(t, err)
	certFile, keyFile = filepath.Join(dir, name+".pem"), filepath.Join(dir, name+".key")
	require.NoError(t, os.WriteFile(certFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600))
	require.NoError(t, os.WriteFile(keyFile, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER}), 0o600))
	return certFile, keyFile
}

// captureLog sends the log to a buffer until the test ends.
func captureLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var logged bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logged, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	return &logged
}

func TestManagerClientSettings(t *testing.T) {
	dir := t.TempDir()
	certFile, keyFile := writeSelfSignedPair(t, dir, "gateway")
	caFile, _ := writeSelfSignedPair(t, dir, "internal-ca")
	otherCert, _ := writeSelfSignedPair(t, dir, "other")
	missing := filepath.Join(dir, "missing.pem")

	t.Run("https with a client certificate: mutual TLS", func(t *testing.T) {
		for _, ca := range []string{caFile, ""} {
			logged := captureLog(t)
			client, err := managerClientSettings{
				addr: "https://manager:9412", clientCert: certFile, clientKey: keyFile, caCert: ca, requestTimeout: 3 * time.Second,
			}.httpClient()
			require.NoError(t, err, ca)
			assert.Equal(t, 3*time.Second, client.Timeout)
			transport, ok := client.Transport.(*http.Transport)
			require.True(t, ok)
			tlsConfig := transport.TLSClientConfig
			require.NotNil(t, tlsConfig)
			assert.Equal(t, uint16(tls.VersionTLS12), tlsConfig.MinVersion)
			assert.False(t, tlsConfig.InsecureSkipVerify)
			require.NotNil(t, tlsConfig.GetClientCertificate)
			cert, err := tlsConfig.GetClientCertificate(&tls.CertificateRequestInfo{})
			require.NoError(t, err)
			assert.Equal(t, "gateway", cert.Leaf.Subject.CommonName)
			if ca == "" {
				// the CAs of the system
				assert.Nil(t, tlsConfig.RootCAs)
				assert.Contains(t, logged.String(), "the CAs of the system")
			} else {
				require.NotNil(t, tlsConfig.RootCAs)
			}
			assert.Contains(t, logged.String(), "calling the manager over mutually authenticated TLS")
			assert.NotContains(t, logged.String(), "level=WARN")
		}
	})

	t.Run("http: no TLS, the timeout and a warning", func(t *testing.T) {
		logged := captureLog(t)
		client, err := managerClientSettings{addr: "http://manager:9412", requestTimeout: 5 * time.Second}.httpClient()
		require.NoError(t, err)
		assert.Equal(t, 5*time.Second, client.Timeout)
		assert.Nil(t, client.Transport)
		assert.Equal(t, 1, strings.Count(logged.String(), "level=WARN"))
		assert.Contains(t, logged.String(), "not encrypted and not authenticated")
	})

	t.Run("http with client certificate flags: they are not used, and that is said", func(t *testing.T) {
		for _, settings := range []managerClientSettings{
			{addr: "http://manager:9412", clientCert: certFile, clientKey: keyFile, requestTimeout: time.Second},
			{addr: "http://manager:9412", caCert: caFile, requestTimeout: time.Second},
			// not even read
			{addr: "http://manager:9412", clientCert: missing, requestTimeout: time.Second},
		} {
			logged := captureLog(t)
			client, err := settings.httpClient()
			require.NoError(t, err)
			assert.Nil(t, client.Transport)
			assert.Equal(t, 2, strings.Count(logged.String(), "level=WARN"))
			assert.Contains(t, logged.String(), "are not used: --manager-api-addr is http://")
		}
	})

	for name, test := range map[string]struct {
		settings managerClientSettings
		wantErr  string
	}{
		"https without a client certificate": {
			managerClientSettings{addr: "https://manager:9412", clientKey: keyFile, caCert: caFile, requestTimeout: time.Second},
			"needs --manager-client-cert and --manager-client-key",
		},
		"https without a client key": {
			managerClientSettings{addr: "https://manager:9412", clientCert: certFile, caCert: caFile, requestTimeout: time.Second},
			"needs --manager-client-cert and --manager-client-key",
		},
		"https without any client certificate flag": {
			managerClientSettings{addr: "https://manager:9412", requestTimeout: time.Second},
			"needs --manager-client-cert and --manager-client-key",
		},
		"a client certificate that cannot be read": {
			managerClientSettings{addr: "https://manager:9412", clientCert: missing, clientKey: keyFile, requestTimeout: time.Second},
			"--manager-client-cert and --manager-client-key: reading the client certificate",
		},
		"a key that is not the one of the certificate": {
			managerClientSettings{addr: "https://manager:9412", clientCert: otherCert, clientKey: keyFile, requestTimeout: time.Second},
			"--manager-client-cert and --manager-client-key",
		},
		"a CA file that cannot be read": {
			managerClientSettings{addr: "https://manager:9412", clientCert: certFile, clientKey: keyFile, caCert: missing, requestTimeout: time.Second},
			"--manager-ca-cert",
		},
		"another scheme": {
			managerClientSettings{addr: "ftp://manager:9412", requestTimeout: time.Second},
			"must start with https:// or http://",
		},
		"no scheme": {
			managerClientSettings{addr: "manager:9412", requestTimeout: time.Second},
			"--manager-api-addr",
		},
		"no host": {
			managerClientSettings{addr: "https://", clientCert: certFile, clientKey: keyFile, requestTimeout: time.Second},
			"is not an address",
		},
		"no timeout": {
			managerClientSettings{addr: "http://manager:9412"},
			"--manager-request-timeout must be positive",
		},
		"a negative timeout": {
			managerClientSettings{addr: "http://manager:9412", requestTimeout: -time.Second},
			"--manager-request-timeout must be positive",
		},
	} {
		t.Run(name, func(t *testing.T) {
			client, err := test.settings.httpClient()
			require.Error(t, err)
			assert.ErrorContains(t, err, test.wantErr)
			assert.Nil(t, client)
		})
	}
}
