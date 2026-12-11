// SPDX-License-Identifier: Apache-2.0

// Package pkitest makes the certificates of a station PKI for tests: a root, the CAs
// below it and the certificates of charge stations, each with a key that only the test
// has. Only tests import it.
package pkitest

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// Certificate is a certificate of a test with its key.
type Certificate struct {
	Cert *x509.Certificate
	Key  *ecdsa.PrivateKey
	// Pem is the certificate as one PEM block.
	Pem string
}

// Option changes the template of a certificate before it is signed.
type Option func(template *x509.Certificate)

// Validity sets the validity of the certificate. Without it a certificate is valid from an
// hour ago for a year.
func Validity(notBefore, notAfter time.Time) Option {
	return func(template *x509.Certificate) {
		template.NotBefore, template.NotAfter = notBefore, notAfter
	}
}

// Serial sets the serial number of the certificate. Without it the serial number is a
// random number of 127 bits.
func Serial(serial *big.Int) Option {
	return func(template *x509.Certificate) {
		template.SerialNumber = serial
	}
}

// Template changes anything else of the template.
func Template(change func(template *x509.Certificate)) Option {
	return Option(change)
}

// NewRoot returns a CA certificate that is signed with its own key.
func NewRoot(t testing.TB, commonName string, opts ...Option) *Certificate {
	t.Helper()
	return sign(t, nil, caTemplate(t, commonName), opts)
}

// NewCA returns a CA certificate that c signed.
func (c *Certificate) NewCA(t testing.TB, commonName string, opts ...Option) *Certificate {
	t.Helper()
	return sign(t, c, caTemplate(t, commonName), opts)
}

// NewCAFor returns a CA certificate that c signed for a key that is kept elsewhere, in a
// key manager for one: the Key of the certificate is nil.
func (c *Certificate) NewCAFor(t testing.TB, commonName string, public crypto.PublicKey, opts ...Option) *Certificate {
	t.Helper()
	template := caTemplate(t, commonName)
	for _, opt := range opts {
		opt(template)
	}
	der, err := x509.CreateCertificate(rand.Reader, template, c.Cert, public, c.Key)
	require.NoError(t, err)
	cert, err := x509.ParseCertificate(der)
	require.NoError(t, err)
	return &Certificate{Cert: cert, Pem: string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))}
}

// NewLeaf returns a certificate that c signed and that is no CA: the certificate of a
// charge station, for TLS client and server authentication.
func (c *Certificate) NewLeaf(t testing.TB, commonName string, opts ...Option) *Certificate {
	t.Helper()
	template := baseTemplate(t, commonName)
	template.KeyUsage = x509.KeyUsageDigitalSignature
	template.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth, x509.ExtKeyUsageServerAuth}
	return sign(t, c, template, opts)
}

func baseTemplate(t testing.TB, commonName string) *x509.Certificate {
	t.Helper()
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 127))
	require.NoError(t, err)
	// a serial number is positive
	serial.Add(serial, big.NewInt(1))
	now := time.Now().UTC().Truncate(time.Second)
	return &x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{CommonName: commonName, Organization: []string{"Test"}},
		NotBefore:             now.Add(-time.Hour),
		NotAfter:              now.AddDate(1, 0, 0),
		BasicConstraintsValid: true,
	}
}

func caTemplate(t testing.TB, commonName string) *x509.Certificate {
	t.Helper()
	template := baseTemplate(t, commonName)
	template.IsCA = true
	template.KeyUsage = x509.KeyUsageCertSign | x509.KeyUsageCRLSign
	return template
}

// sign makes a key for the template and signs the template with the key of parent, or
// with its own key when parent is nil.
func sign(t testing.TB, parent *Certificate, template *x509.Certificate, opts []Option) *Certificate {
	t.Helper()
	for _, opt := range opts {
		opt(template)
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)

	issuer, issuerKey := template, key
	if parent != nil {
		issuer, issuerKey = parent.Cert, parent.Key
	}
	der, err := x509.CreateCertificate(rand.Reader, template, issuer, &key.PublicKey, issuerKey)
	require.NoError(t, err)
	cert, err := x509.ParseCertificate(der)
	require.NoError(t, err)
	return &Certificate{
		Cert: cert,
		Key:  key,
		Pem:  string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})),
	}
}
