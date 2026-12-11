// SPDX-License-Identifier: Apache-2.0

package server

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"net"
	"net/http"
	"time"

	"golang.org/x/exp/slog"
)

type Server struct {
	name string
	srv  *http.Server
	addr string
}

// StationTLSConfig returns the TLS configuration of a listener that charge stations
// connect to, with the certificates of the server.
//
// The listener asks every charge station for a client certificate and accepts any, or
// none, without verifying its chain: which CAs a certificate may chain to depends on the
// org of the charge station, which is only known once its request is read. The websocket
// handler verifies the chain, for a charge station with security profile 3, against the
// trust of its org; nothing else may rely on the client certificate of a connection. What
// the TLS handshake still proves is that the charge station has the key of the
// certificate that it sends. A charge station with another security profile is not
// affected by a certificate that it sends.
func StationTLSConfig(certificates ...tls.Certificate) *tls.Config {
	return &tls.Config{
		Certificates: certificates,
		ClientAuth:   tls.RequestClientCert,
		MinVersion:   tls.VersionTLS12,
	}
}

// RouterTLSConfig returns the TLS configuration of the listener that OCPP routers connect
// to, with the certificates of the server: TLS 1.2 or newer, and every router must
// present a client certificate that chains to one of clientCAs and is for client
// authentication. The handshake verifies the chain; the websocket handler (WithRouterMode)
// then checks the identity of the certificate.
func RouterTLSConfig(clientCAs *x509.CertPool, certificates ...tls.Certificate) *tls.Config {
	return &tls.Config{
		Certificates: certificates,
		ClientAuth:   tls.RequireAndVerifyClientCert,
		ClientCAs:    clientCAs,
		MinVersion:   tls.VersionTLS12,
	}
}

func New(name, addr string, tlsConfig *tls.Config, handler http.Handler) *Server {
	s := &Server{name: name}
	s.srv = &http.Server{Addr: addr, Handler: handler, TLSConfig: tlsConfig, ReadHeaderTimeout: 2 * time.Second}
	return s
}

func (s *Server) Start(errCh chan error) {
	l, err := net.Listen("tcp", s.srv.Addr)
	if err != nil {
		errCh <- err
		return
	}
	s.addr = l.Addr().String()

	slog.Info("listening", "name", s.name, "addr", l.Addr())

	go func() {
		if s.srv.TLSConfig != nil {
			errCh <- s.srv.ServeTLS(l, "", "")
		} else {
			errCh <- s.srv.Serve(l)
		}
	}()
}

func (s *Server) Addr() string {
	return s.addr
}

func (s *Server) Stop(ctx context.Context) error {
	return s.srv.Shutdown(ctx)
}
