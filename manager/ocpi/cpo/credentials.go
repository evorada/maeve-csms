// SPDX-License-Identifier: Apache-2.0

package cpo

import (
	"errors"
	"net/http"

	"golang.org/x/exp/slog"

	"github.com/thoughtworks/maeve-csms/manager/ocpi/connections"
	"github.com/thoughtworks/maeve-csms/manager/ocpi/v221"
)

// The credentials module (/{party}/cpo/2.2.1/credentials), a configuration module: no
// routing headers.

// getCredentials answers our credentials with the token that the peer authenticated
// with: only its hash is stored.
func (s *Server) getCredentials(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	v221.WriteData(w, s.now(), s.deps.Credentials.OwnCredentials(TenantFrom(ctx), PartyFrom(ctx), PresentedToken(ctx)))
}

// postCredentials registers the peer of a pending connection (token A) and answers with
// our credentials and token C. The hooks of the new connection start once the answer is
// sent.
func (s *Server) postCredentials(w http.ResponseWriter, r *http.Request) {
	var creds v221.Credentials
	if !s.decodeJSON(w, r, &creds) {
		return
	}
	ctx := r.Context()
	answer, err := s.deps.Credentials.AcceptRegistration(ctx, TenantFrom(ctx), PartyFrom(ctx), ConnectionFrom(ctx), creds)
	if err != nil {
		s.writeCredentialsError(w, r, err)
		return
	}
	v221.WriteData(w, s.now(), answer)
	_ = http.NewResponseController(w).Flush()
	s.deps.Credentials.StartConnectedHooks(ctx, ConnectionFrom(ctx).Id)
}

// putCredentials takes new credentials of a registered peer and answers with a new token C.
func (s *Server) putCredentials(w http.ResponseWriter, r *http.Request) {
	var creds v221.Credentials
	if !s.decodeJSON(w, r, &creds) {
		return
	}
	ctx := r.Context()
	answer, err := s.deps.Credentials.UpdateRegistration(ctx, TenantFrom(ctx), PartyFrom(ctx), ConnectionFrom(ctx), creds)
	if err != nil {
		s.writeCredentialsError(w, r, err)
		return
	}
	v221.WriteData(w, s.now(), answer)
}

// deleteCredentials closes the connection of a registered peer.
func (s *Server) deleteCredentials(w http.ResponseWriter, r *http.Request) {
	if err := s.deps.Credentials.RemoveRegistration(r.Context(), ConnectionFrom(r.Context())); err != nil {
		s.writeCredentialsError(w, r, err)
		return
	}
	v221.WriteData(w, s.now(), nil)
}

// writeCredentialsError answers a refusal of the connection service with its status code
// (405 for a call in the wrong state) and anything else with 3000.
func (s *Server) writeCredentialsError(w http.ResponseWriter, r *http.Request, err error) {
	var refused *connections.Error
	switch {
	case errors.As(err, &refused) && refused.HTTPStatus == http.StatusMethodNotAllowed:
		v221.WriteHTTPError(w, s.now(), http.StatusMethodNotAllowed, refused.OcpiCode, refused.Message)
	case errors.As(err, &refused):
		v221.WriteError(w, s.now(), refused.OcpiCode, refused.Message)
	default:
		slog.Error("ocpi: the credentials module failed", "method", r.Method, "connection_id", ConnectionFrom(r.Context()).Id, "err", err)
		v221.WriteError(w, s.now(), v221.StatusServerError, "internal error")
	}
}
