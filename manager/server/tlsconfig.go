// SPDX-License-Identifier: Apache-2.0

package server

import (
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"os"
	"sync"
	"time"

	"github.com/thoughtworks/maeve-csms/manager/config"
	"golang.org/x/exp/slog"
	"k8s.io/utils/clock"
)

// CertificateReloadInterval is how often at most a listener with TLS (the internal
// listener, the FTP ingress) reads its certificate and key again to see whether they
// changed.
const CertificateReloadInterval = time.Minute

// NewInternalTLSConfig loads the server cert/key and client CAs. Certificates are re-read from disk
// when they change (checked at most once a minute) so cert-manager rotations need no restart.
//
// A client certificate is verified when one is given (the same listener serves /health
// and /metrics to probes without client certificates, and /_control/v1 to the platform
// with tokens); RequireClientIdentity decides who may call the internal API. The client
// CAs are read once: a new CA needs a restart. A file that cannot be read or used is an
// error here, so the manager does not start with it.
func NewInternalTLSConfig(cfg config.InternalTLSSettings) (*tls.Config, error) {
	return newInternalTLSConfig(cfg, clock.RealClock{}, CertificateReloadInterval)
}

func newInternalTLSConfig(cfg config.InternalTLSSettings, clk clock.PassiveClock, interval time.Duration) (*tls.Config, error) {
	certs, err := newCertificateReloader(cfg.CertFile, cfg.KeyFile, "the internal listener", "[api.internal_tls] cert_file and key_file", clk, interval)
	if err != nil {
		return nil, err
	}
	clientCAs, err := loadClientCAs(cfg.ClientCAFiles)
	if err != nil {
		return nil, err
	}
	return &tls.Config{
		MinVersion:     tls.VersionTLS12,
		ClientAuth:     tls.VerifyClientCertIfGiven,
		ClientCAs:      clientCAs,
		GetCertificate: certs.GetCertificate,
	}, nil
}

// NewReloadingTLSConfig returns the TLS configuration of a listener that serves the
// certificate of two PEM files, read again when they change (checked at most once a
// minute), so that cert-manager rotations need no restart. listener names the listener in
// the log, e.g. "the FTP ingress", and keys the settings of the files in an error. A pair
// that cannot be read or used is an error here.
func NewReloadingTLSConfig(certFile, keyFile, listener, keys string) (*tls.Config, error) {
	certs, err := newCertificateReloader(certFile, keyFile, listener, keys, clock.RealClock{}, CertificateReloadInterval)
	if err != nil {
		return nil, err
	}
	return &tls.Config{
		MinVersion:     tls.VersionTLS12,
		GetCertificate: certs.GetCertificate,
	}, nil
}

// loadClientCAs reads the CA certificates of the files. Each file must hold at least one
// certificate.
func loadClientCAs(files []string) (*x509.CertPool, error) {
	if len(files) == 0 {
		return nil, errors.New("[api.internal_tls] client_ca_files: no file")
	}
	pool := x509.NewCertPool()
	for _, file := range files {
		//#nosec G304 - only files specified by the person running the application will be loaded
		pemData, err := os.ReadFile(file)
		if err != nil {
			return nil, fmt.Errorf("[api.internal_tls] client_ca_files: reading %s: %w", file, err)
		}
		if !pool.AppendCertsFromPEM(pemData) {
			return nil, fmt.Errorf("[api.internal_tls] client_ca_files: %s holds no PEM certificate", file)
		}
	}
	return pool, nil
}

// certificateReloader serves the certificate of two PEM files, a certificate (chain) and
// its key. When a TLS handshake asks for the certificate and the files were last read
// interval ago or longer, it reads them again and serves what they hold from then on. A
// pair that cannot be read or used (a file that is half written, a key that does not
// belong to the certificate) is not served: the last pair that could be used stays,
// and a warning is logged.
type certificateReloader struct {
	certFile string
	keyFile  string
	// listener names the listener in the log, keys the settings of the files
	listener string
	keys     string
	clock    clock.PassiveClock
	interval time.Duration

	mu sync.Mutex
	// cert is the pair that is served, certPEM and keyPEM are the file contents it was
	// made of
	cert            *tls.Certificate
	certPEM, keyPEM []byte
	// checkedAt is when the files were last read
	checkedAt time.Time
}

// newCertificateReloader reads the pair for the first time: a pair that cannot be read
// or used is an error.
func newCertificateReloader(certFile, keyFile, listener, keys string, clk clock.PassiveClock, interval time.Duration) (*certificateReloader, error) {
	r := &certificateReloader{certFile: certFile, keyFile: keyFile, listener: listener, keys: keys, clock: clk, interval: interval}
	certPEM, keyPEM, cert, err := r.load()
	if err != nil {
		return nil, fmt.Errorf("%s: %w", keys, err)
	}
	r.cert, r.certPEM, r.keyPEM = cert, certPEM, keyPEM
	r.checkedAt = clk.Now()
	return r, nil
}

// GetCertificate is the tls.Config.GetCertificate of the listener.
func (r *certificateReloader) GetCertificate(*tls.ClientHelloInfo) (*tls.Certificate, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	if now := r.clock.Now(); now.Sub(r.checkedAt) >= r.interval {
		r.checkedAt = now
		r.reload()
	}
	return r.cert, nil
}

// reload reads the files and serves their pair when it changed and can be used. Call it
// with r.mu held.
func (r *certificateReloader) reload() {
	certPEM, keyPEM, err := r.read()
	if err != nil {
		slog.Warn("reading the certificate of "+r.listener+" again failed: the last certificate is served",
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
		slog.Warn("the certificate of "+r.listener+" changed but cannot be used: the last certificate is served",
			"cert_file", r.certFile, "key_file", r.keyFile, "err", err)
		return
	}
	r.cert, r.certPEM, r.keyPEM = cert, certPEM, keyPEM
	slog.Info("serving the renewed certificate of "+r.listener,
		"cert_file", r.certFile, "not_after", cert.Leaf.NotAfter.UTC().Format(time.RFC3339))
}

// load reads the files and makes their pair.
func (r *certificateReloader) load() (certPEM, keyPEM []byte, cert *tls.Certificate, err error) {
	certPEM, keyPEM, err = r.read()
	if err != nil {
		return nil, nil, nil, err
	}
	cert, err = keyPair(certPEM, keyPEM)
	if err != nil {
		return nil, nil, nil, err
	}
	return certPEM, keyPEM, cert, nil
}

func (r *certificateReloader) read() (certPEM, keyPEM []byte, err error) {
	//#nosec G304 - only files specified by the person running the application will be loaded
	certPEM, err = os.ReadFile(r.certFile)
	if err != nil {
		return nil, nil, fmt.Errorf("reading the certificate: %w", err)
	}
	//#nosec G304 - only files specified by the person running the application will be loaded
	keyPEM, err = os.ReadFile(r.keyFile)
	if err != nil {
		return nil, nil, fmt.Errorf("reading the key: %w", err)
	}
	return certPEM, keyPEM, nil
}

// keyPair makes the pair of a certificate and its key, with the parsed leaf.
func keyPair(certPEM, keyPEM []byte) (*tls.Certificate, error) {
	cert, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		return nil, fmt.Errorf("using the certificate and the key: %w", err)
	}
	if cert.Leaf == nil {
		leaf, err := x509.ParseCertificate(cert.Certificate[0])
		if err != nil {
			return nil, fmt.Errorf("parsing the certificate: %w", err)
		}
		cert.Leaf = leaf
	}
	return &cert, nil
}
