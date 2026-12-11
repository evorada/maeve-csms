// SPDX-License-Identifier: Apache-2.0

package registry

import (
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net/http"
	"os"
	"sync"
	"time"

	"golang.org/x/exp/slog"
)

// DefaultCertificateReloadInterval is how often at most the files of the client
// certificate are read again to see whether they changed.
const DefaultCertificateReloadInterval = time.Minute

// KeyPairReloader gives the TLS client the certificate and the key of two PEM files.
// When the client makes a connection and the files were last read Interval ago or
// longer, it reads them again and uses what they hold from then on, so that a renewed
// certificate (cert-manager, for one) is used without a restart. A pair that cannot be
// read or used (a file that is half written, a key that does not belong to the
// certificate) is not used: the last pair that could be used stays, and a warning is
// logged.
type KeyPairReloader struct {
	certFile string
	keyFile  string
	interval time.Duration
	now      func() time.Time

	mu sync.Mutex
	// cert is the pair that is used, certPEM and keyPEM the file contents it was made of
	cert            *tls.Certificate
	certPEM, keyPEM []byte
	// checkedAt is when the files were last read
	checkedAt time.Time
}

// NewKeyPairReloader reads the certificate and the key for the first time: a pair that
// cannot be read or used is an error. The files are read again at most once per interval
// (DefaultCertificateReloadInterval when it is 0); now gives the time (time.Now when it
// is nil).
func NewKeyPairReloader(certFile, keyFile string, interval time.Duration, now func() time.Time) (*KeyPairReloader, error) {
	if interval <= 0 {
		interval = DefaultCertificateReloadInterval
	}
	if now == nil {
		now = time.Now
	}
	r := &KeyPairReloader{certFile: certFile, keyFile: keyFile, interval: interval, now: now}
	certPEM, keyPEM, err := r.read()
	if err != nil {
		return nil, err
	}
	cert, err := keyPair(certPEM, keyPEM)
	if err != nil {
		return nil, err
	}
	r.cert, r.certPEM, r.keyPEM = cert, certPEM, keyPEM
	r.checkedAt = now()
	return r, nil
}

// GetClientCertificate is the tls.Config.GetClientCertificate of the client. It gives
// the certificate whatever CAs the server names.
func (r *KeyPairReloader) GetClientCertificate(*tls.CertificateRequestInfo) (*tls.Certificate, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	if now := r.now(); now.Sub(r.checkedAt) >= r.interval {
		r.checkedAt = now
		r.reload()
	}
	return r.cert, nil
}

// Leaf returns the certificate that is used now.
func (r *KeyPairReloader) Leaf() *x509.Certificate {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.cert.Leaf
}

// reload reads the files and uses their pair when it changed and can be used. Call it
// with r.mu held.
func (r *KeyPairReloader) reload() {
	certPEM, keyPEM, err := r.read()
	if err != nil {
		slog.Warn("reading the client certificate for the manager again failed: the last certificate is used",
			"cert_file", r.certFile, "key_file", r.keyFile, "err", err)
		return
	}
	if bytes.Equal(certPEM, r.certPEM) && bytes.Equal(keyPEM, r.keyPEM) {
		return
	}
	cert, err := keyPair(certPEM, keyPEM)
	if err != nil {
		// e.g. the files are being replaced and only one of them is new yet: the next
		// check reads them again
		slog.Warn("the client certificate for the manager changed but cannot be used: the last certificate is used",
			"cert_file", r.certFile, "key_file", r.keyFile, "err", err)
		return
	}
	r.cert, r.certPEM, r.keyPEM = cert, certPEM, keyPEM
	slog.Info("using the renewed client certificate for the manager",
		"cert_file", r.certFile, "not_after", cert.Leaf.NotAfter.UTC().Format(time.RFC3339))
}

func (r *KeyPairReloader) read() (certPEM, keyPEM []byte, err error) {
	//#nosec G304 - only files specified by the person running the application will be loaded
	certPEM, err = os.ReadFile(r.certFile)
	if err != nil {
		return nil, nil, fmt.Errorf("reading the client certificate: %w", err)
	}
	//#nosec G304 - only files specified by the person running the application will be loaded
	keyPEM, err = os.ReadFile(r.keyFile)
	if err != nil {
		return nil, nil, fmt.Errorf("reading the client key: %w", err)
	}
	return certPEM, keyPEM, nil
}

// keyPair makes the pair of a certificate and its key, with the parsed leaf.
func keyPair(certPEM, keyPEM []byte) (*tls.Certificate, error) {
	cert, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		return nil, fmt.Errorf("using the client certificate and key: %w", err)
	}
	if cert.Leaf == nil {
		leaf, err := x509.ParseCertificate(cert.Certificate[0])
		if err != nil {
			return nil, fmt.Errorf("parsing the client certificate: %w", err)
		}
		cert.Leaf = leaf
	}
	return &cert, nil
}

// NewMTLSClient returns the client for the internal API of the manager over mutually
// authenticated TLS: it presents the certificate of clientCert, verifies the certificate
// of the manager against the CA certificates of the PEM file caCertFile (the CAs of the
// system when it is ""), speaks TLS 1.2 or newer, and gives up on a request after
// timeout.
func NewMTLSClient(clientCert *KeyPairReloader, caCertFile string, timeout time.Duration) (*http.Client, error) {
	if clientCert == nil {
		return nil, errors.New("no client certificate")
	}
	var roots *x509.CertPool
	if caCertFile != "" {
		//#nosec G304 - only files specified by the person running the application will be loaded
		pemData, err := os.ReadFile(caCertFile)
		if err != nil {
			return nil, fmt.Errorf("reading the CA certificates of the manager: %w", err)
		}
		roots = x509.NewCertPool()
		if !roots.AppendCertsFromPEM(pemData) {
			return nil, fmt.Errorf("the CA certificates of the manager: %s holds no PEM certificate", caCertFile)
		}
	}

	var transport *http.Transport
	if base, ok := http.DefaultTransport.(*http.Transport); ok {
		transport = base.Clone()
	} else {
		transport = &http.Transport{}
	}
	transport.TLSClientConfig = &tls.Config{
		MinVersion:           tls.VersionTLS12,
		RootCAs:              roots,
		GetClientCertificate: clientCert.GetClientCertificate,
	}
	return &http.Client{Timeout: timeout, Transport: transport}, nil
}
