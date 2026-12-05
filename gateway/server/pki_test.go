// SPDX-License-Identifier: Apache-2.0

package server

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net/url"
	"strings"
	"testing"
	"time"
)

// CertAuthority is a CA of a PKI that a test makes, with its key.
type CertAuthority struct {
	Cert *x509.Certificate
	Key  *ecdsa.PrivateKey
}

// CertSpec says what a certificate of a test is like. The zero value is a certificate
// for client authentication with a random serial number and a new key, valid from an
// hour ago for two hours.
type CertSpec struct {
	CommonName   string
	Organization []string
	// SerialNumber is random when nil.
	SerialNumber *big.Int
	NotBefore    time.Time
	NotAfter     time.Time
	// ExtKeyUsage is client authentication when nil; an empty list is a certificate
	// without extended key usages. A CA certificate has none.
	ExtKeyUsage []x509.ExtKeyUsage
	// Key is the key of the certificate; a new one when nil.
	Key *ecdsa.PrivateKey
}

// NewRootCA returns a self-signed CA.
func NewRootCA(t testing.TB, spec CertSpec) *CertAuthority {
	t.Helper()
	return newCertAuthority(t, spec, nil)
}

// NewCA returns a CA whose certificate this CA signed.
func (ca *CertAuthority) NewCA(t testing.TB, spec CertSpec) *CertAuthority {
	t.Helper()
	return newCertAuthority(t, spec, ca)
}

// NewLeaf returns a certificate that this CA signed, and its key.
func (ca *CertAuthority) NewLeaf(t testing.TB, spec CertSpec) (*x509.Certificate, *ecdsa.PrivateKey) {
	t.Helper()
	template, key := certTemplate(t, spec)
	template.KeyUsage = x509.KeyUsageDigitalSignature
	template.ExtKeyUsage = spec.ExtKeyUsage
	if spec.ExtKeyUsage == nil {
		template.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}
	}
	return signCert(t, template, ca.Cert, &key.PublicKey, ca.Key), key
}

// TLSCertificate returns the certificate with its key, and after it the chain, as a
// charge station presents it.
func TLSCertificate(leaf *x509.Certificate, key *ecdsa.PrivateKey, chain ...*x509.Certificate) tls.Certificate {
	cert := tls.Certificate{Certificate: [][]byte{leaf.Raw}, PrivateKey: key}
	for _, c := range chain {
		cert.Certificate = append(cert.Certificate, c.Raw)
	}
	return cert
}

// CertPoolOf returns a pool of the certificates.
func CertPoolOf(certs ...*x509.Certificate) *x509.CertPool {
	pool := x509.NewCertPool()
	for _, cert := range certs {
		pool.AddCert(cert)
	}
	return pool
}

// PEMOf returns the certificates as PEM text.
func PEMOf(certs ...*x509.Certificate) string {
	var text strings.Builder
	for _, cert := range certs {
		text.Write(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Raw}))
	}
	return text.String()
}

// HeaderValueOf returns the certificates as a proxy passes them on in X-Client-Cert and
// X-Client-Cert-Chain: PEM, URL-encoded (a space is %20, a "+" stays a "+").
func HeaderValueOf(certs ...*x509.Certificate) string {
	return url.PathEscape(PEMOf(certs...))
}

func newCertAuthority(t testing.TB, spec CertSpec, parent *CertAuthority) *CertAuthority {
	t.Helper()
	template, key := certTemplate(t, spec)
	template.KeyUsage = x509.KeyUsageCertSign | x509.KeyUsageCRLSign
	template.BasicConstraintsValid = true
	template.IsCA = true

	signer, signerKey := template, key
	if parent != nil {
		signer, signerKey = parent.Cert, parent.Key
	}
	return &CertAuthority{Cert: signCert(t, template, signer, &key.PublicKey, signerKey), Key: key}
}

func certTemplate(t testing.TB, spec CertSpec) (*x509.Certificate, *ecdsa.PrivateKey) {
	t.Helper()
	key := spec.Key
	if key == nil {
		var err error
		key, err = ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			t.Fatalf("generating key: %v", err)
		}
	}
	serialNumber := spec.SerialNumber
	if serialNumber == nil {
		var err error
		serialNumber, err = rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 120))
		if err != nil {
			t.Fatalf("generating serial number: %v", err)
		}
	}
	notBefore, notAfter := spec.NotBefore, spec.NotAfter
	if notBefore.IsZero() {
		notBefore = time.Now().Add(-time.Hour)
	}
	if notAfter.IsZero() {
		notAfter = time.Now().Add(time.Hour)
	}
	return &x509.Certificate{
		SerialNumber:          serialNumber,
		Subject:               pkix.Name{CommonName: spec.CommonName, Organization: spec.Organization},
		NotBefore:             notBefore,
		NotAfter:              notAfter,
		BasicConstraintsValid: true,
	}, key
}

func signCert(t testing.TB, template, parent *x509.Certificate, publicKey *ecdsa.PublicKey, signerKey *ecdsa.PrivateKey) *x509.Certificate {
	t.Helper()
	der, err := x509.CreateCertificate(rand.Reader, template, parent, publicKey, signerKey)
	if err != nil {
		t.Fatalf("creating certificate: %v", err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatalf("parsing certificate: %v", err)
	}
	return cert
}
