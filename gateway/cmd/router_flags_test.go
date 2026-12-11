// SPDX-License-Identifier: Apache-2.0

package cmd

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRouterFlagDefaults(t *testing.T) {
	for flag, want := range map[string]string{
		"router-wss-addr":       "",
		"router-ca-cert":        "[]",
		"router-client-names":   "[]",
		"router-assertion-keys": "",
		"router-issuers":        "[]",
	} {
		f := serveCmd.Flags().Lookup(flag)
		if assert.NotNil(t, f, "flag --%s", flag) {
			assert.Equal(t, want, f.DefValue, "default of --%s", flag)
		}
	}
}

// writeKeySet writes a JWK set with the keys to dir and returns its file:// URL.
func writeKeySet(t *testing.T, dir, name string, keys ...map[string]any) string {
	t.Helper()
	data, err := json.Marshal(map[string]any{"keys": keys})
	require.NoError(t, err)
	return writeFile(t, dir, name, data)
}

// writeFile writes the data to dir and returns its file:// URL.
func writeFile(t *testing.T, dir, name string, data []byte) string {
	t.Helper()
	path := filepath.Join(dir, name)
	require.NoError(t, os.WriteFile(path, data, 0o600))
	return "file://" + path
}

// ed25519JWK returns the public JWK of a new Ed25519 key, with the private part too when
// private is set.
func ed25519JWK(t *testing.T, kid string, private bool) map[string]any {
	t.Helper()
	public, key, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	jwk := map[string]any{"kty": "OKP", "crv": "Ed25519", "kid": kid, "x": base64.RawURLEncoding.EncodeToString(public)}
	if private {
		jwk["d"] = base64.RawURLEncoding.EncodeToString(key.Seed())
	}
	return jwk
}

func TestRouterSettingsValidation(t *testing.T) {
	complete := routerSettings{
		addr:          "0.0.0.0:9313",
		caCerts:       []string{"router-ca.pem"},
		clientNames:   []string{"spiffe://example.org/ocpp-router"},
		assertionKeys: "file:///etc/gateway/router-keys.json",
		issuers:       []string{"router-1"},
	}

	t.Run("complete", func(t *testing.T) {
		assert.NoError(t, complete.validate())
	})

	t.Run("no router listener", func(t *testing.T) {
		logged := captureLog(t)
		assert.NoError(t, routerSettings{}.validate())
		assert.Empty(t, logged.String())
	})

	t.Run("router flags without a router listener are not used, which a warning says", func(t *testing.T) {
		for _, s := range []routerSettings{
			{caCerts: []string{"router-ca.pem"}},
			{clientNames: []string{"router"}},
			{assertionKeys: "file:///keys.json"},
			{issuers: []string{"router-1"}},
		} {
			logged := captureLog(t)
			assert.NoError(t, s.validate())
			assert.Contains(t, logged.String(), "the --router-* flags are not used without --router-wss-addr")
		}
	})

	t.Run("each missing flag is named", func(t *testing.T) {
		cases := map[string]func(*routerSettings){
			"--router-ca-cert":        func(s *routerSettings) { s.caCerts = nil },
			"--router-client-names":   func(s *routerSettings) { s.clientNames = nil },
			"--router-assertion-keys": func(s *routerSettings) { s.assertionKeys = "" },
			"--router-issuers":        func(s *routerSettings) { s.issuers = nil },
		}
		for flag, change := range cases {
			s := complete
			change(&s)
			err := s.validate()
			if assert.Error(t, err, flag) {
				assert.Contains(t, err.Error(), "--router-wss-addr needs "+flag)
			}
		}
		err := routerSettings{addr: ":9313"}.validate()
		require.Error(t, err)
		assert.Contains(t, err.Error(), "--router-wss-addr needs --router-ca-cert, --router-client-names, --router-assertion-keys, --router-issuers")
	})

	t.Run("names and issuers are exact", func(t *testing.T) {
		for _, name := range []string{"", " router", "router "} {
			s := complete
			s.clientNames = []string{"spiffe://example.org/ocpp-router", name}
			err := s.validate()
			if assert.Error(t, err, "%q", name) {
				assert.Contains(t, err.Error(), "--router-client-names")
			}
			s = complete
			s.issuers = []string{"router-1", name}
			err = s.validate()
			if assert.Error(t, err, "%q", name) {
				assert.Contains(t, err.Error(), "--router-issuers")
			}
		}
	})
}

func TestRouterListener(t *testing.T) {
	dir := t.TempDir()
	certFile, keyFile := writeSelfSignedPair(t, dir, "gateway")
	serverCert, err := loadServerCertificate(certFile, keyFile)
	require.NoError(t, err)
	caFile, _ := writeSelfSignedPair(t, dir, "router-ca")
	notPEM := filepath.Join(dir, "not-pem.txt")
	require.NoError(t, os.WriteFile(notPEM, []byte("not a certificate"), 0o600))
	keys := writeKeySet(t, dir, "keys.json", ed25519JWK(t, "key-1", false))

	settings := routerSettings{
		addr:          "127.0.0.1:0",
		caCerts:       []string{caFile},
		clientNames:   []string{"spiffe://example.org/ocpp-router"},
		assertionKeys: keys,
		issuers:       []string{"router-1"},
	}
	ctx := context.Background()

	t.Run("valid", func(t *testing.T) {
		logged := captureLog(t)
		tlsConfig, verifier, err := settings.listener(ctx, serverCert)
		require.NoError(t, err)
		require.NotNil(t, verifier)
		assert.Equal(t, tls.RequireAndVerifyClientCert, tlsConfig.ClientAuth)
		assert.Equal(t, uint16(tls.VersionTLS12), tlsConfig.MinVersion)
		require.NotNil(t, tlsConfig.ClientCAs)
		assert.Equal(t, []tls.Certificate{*serverCert}, tlsConfig.Certificates)
		assert.Contains(t, logged.String(), "the router listener admits routers with a client certificate and a station assertion")
	})

	cases := []struct {
		name    string
		change  func(*routerSettings)
		cert    func() *tls.Certificate
		message string
	}{
		{"no server certificate", nil, func() *tls.Certificate { return nil }, "--router-wss-addr needs --tls-server-cert and --tls-server-key"},
		{"a CA file that is missing", func(s *routerSettings) { s.caCerts = []string{filepath.Join(dir, "missing.pem")} }, nil, "--router-ca-cert: reading"},
		{"a CA file without a certificate", func(s *routerSettings) { s.caCerts = []string{notPEM} }, nil, "--router-ca-cert: " + notPEM + " has no PEM certificate"},
		{"keys over http", func(s *routerSettings) { s.assertionKeys = "http://keys.example.com/jwks.json" }, nil, "--router-assertion-keys"},
		{"keys of an unknown scheme", func(s *routerSettings) { s.assertionKeys = "ftp://keys.example.com/jwks.json" }, nil, "--router-assertion-keys"},
		{"a relative key file", func(s *routerSettings) { s.assertionKeys = "keys.json" }, nil, "--router-assertion-keys"},
		{"a key file that is missing", func(s *routerSettings) { s.assertionKeys = "file://" + filepath.Join(dir, "missing.json") }, nil, "--router-assertion-keys"},
		{"a key file that is not JSON", func(s *routerSettings) { s.assertionKeys = writeFile(t, dir, "not-json.json", []byte("not json")) }, nil, "--router-assertion-keys"},
		{"a key file without an Ed25519 key", func(s *routerSettings) {
			s.assertionKeys = writeKeySet(t, dir, "hmac.json", map[string]any{"kty": "oct", "kid": "key-1", "k": "c2VjcmV0"})
		}, nil, "--router-assertion-keys"},
		{"a key file with a private key", func(s *routerSettings) {
			s.assertionKeys = writeKeySet(t, dir, "private.json", ed25519JWK(t, "key-1", false), ed25519JWK(t, "key-2", true))
		}, nil, "--router-assertion-keys"},
		{"an empty key set", func(s *routerSettings) { s.assertionKeys = writeKeySet(t, dir, "empty.json") }, nil, "--router-assertion-keys"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := settings
			if tc.change != nil {
				tc.change(&s)
			}
			cert := serverCert
			if tc.cert != nil {
				cert = tc.cert()
			}
			tlsConfig, verifier, err := s.listener(ctx, cert)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.message)
			assert.Nil(t, tlsConfig)
			assert.Nil(t, verifier)
		})
	}
}

func TestLoadServerCertificate(t *testing.T) {
	dir := t.TempDir()
	certFile, keyFile := writeSelfSignedPair(t, dir, "gateway")
	otherCert, _ := writeSelfSignedPair(t, dir, "other")

	cert, err := loadServerCertificate(certFile, keyFile)
	require.NoError(t, err)
	assert.Len(t, cert.Certificate, 1)

	for _, tc := range []struct {
		name, cert, key, message string
	}{
		{"no certificate", "", keyFile, "no tls server cert specified (--tls-server-cert)"},
		{"no key", certFile, "", "no tls server key specified (--tls-server-key)"},
		{"a missing certificate", filepath.Join(dir, "missing.pem"), keyFile, "reading tls cert"},
		{"a missing key", certFile, filepath.Join(dir, "missing.key"), "reading tls key"},
		{"a key of another certificate", otherCert, keyFile, "processing tls key pair"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := loadServerCertificate(tc.cert, tc.key)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.message)
		})
	}
}

// shutdownAll shuts the listeners down at the same time and returns every error.
func TestShutdownAll(t *testing.T) {
	var running atomic.Int32
	both := make(chan struct{})
	shutdown := func(err error) func(context.Context) error {
		return func(ctx context.Context) error {
			if running.Add(1) == 2 {
				close(both)
			}
			select {
			case <-both:
				return err
			case <-ctx.Done():
				return ctx.Err()
			}
		}
	}
	first, second := errors.New("first"), errors.New("second")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	err := shutdownAll(shutdown(first), shutdown(second))(ctx)
	assert.ErrorIs(t, err, first)
	assert.ErrorIs(t, err, second)
	assert.NotErrorIs(t, err, context.DeadlineExceeded, "the shutdowns ran one after the other")

	assert.NoError(t, shutdownAll(func(context.Context) error { return nil })(ctx))
}
