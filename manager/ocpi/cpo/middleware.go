// SPDX-License-Identifier: Apache-2.0

package cpo

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	"golang.org/x/exp/slog"

	"github.com/thoughtworks/maeve-csms/manager/ocpi/peer"
	"github.com/thoughtworks/maeve-csms/manager/ocpi/v221"
	"github.com/thoughtworks/maeve-csms/manager/store"
)

var requestsTotal = promauto.NewCounterVec(prometheus.CounterOpts{
	Name: "maeve_ocpi_requests_total",
	Help: "Requests of peers to the multi-party OCPI server by module, method and the OCPI status code of the answer (\"none\" for an answer without one, e.g. an unknown host).",
}, []string{"module", "method", "status_code"})

var partyCodePattern = regexp.MustCompile(`^[A-Za-z]{2}[A-Za-z0-9]{3}$`)

// maxRequestIDLength is the longest X-Request-ID or X-Correlation-ID that is taken from a
// request; a longer one, or one with other than printable ASCII, is replaced.
const maxRequestIDLength = 255

// requestIDs takes X-Request-ID and X-Correlation-ID from the request (new UUIDs when it
// has none) and echoes them on the answer.
func (s *Server) requestIDs(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		state := &requestState{
			requestID:     requestID(r.Header.Get(peer.HeaderRequestID)),
			correlationID: requestID(r.Header.Get(peer.HeaderCorrelationID)),
		}
		w.Header().Set(peer.HeaderRequestID, state.requestID)
		w.Header().Set(peer.HeaderCorrelationID, state.correlationID)
		next.ServeHTTP(w, r.WithContext(withState(r.Context(), state)))
	})
}

func requestID(value string) string {
	if value == "" || len(value) > maxRequestIDLength {
		return uuid.NewString()
	}
	for i := 0; i < len(value); i++ {
		if value[i] < 0x20 || value[i] > 0x7e {
			return uuid.NewString()
		}
	}
	return value
}

// statusRecorder remembers the OCPI status code of the answer for the metrics and the log.
type statusRecorder struct {
	http.ResponseWriter
	ocpiStatus string
	refused    bool
}

func (s *statusRecorder) SetOcpiStatusCode(code int) {
	s.ocpiStatus, s.refused = strconv.Itoa(code), code >= v221.StatusClientError
}

func (s *statusRecorder) Unwrap() http.ResponseWriter { return s.ResponseWriter }

// countRequests counts the requests in maeve_ocpi_requests_total. The labels come from a
// fixed set, so that a peer cannot make up new series. A refusal is logged too: most go
// with HTTP 200, so the log of the requests does not show them.
func (s *Server) countRequests(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		recorder := &statusRecorder{ResponseWriter: w, ocpiStatus: "none"}
		next.ServeHTTP(recorder, r)
		requestsTotal.WithLabelValues(moduleLabel(r.URL.Path), methodLabel(r.Method), recorder.ocpiStatus).Inc()
		if recorder.refused {
			state := stateFrom(r.Context())
			// without the path, which can have the uid of a card
			attrs := []any{"module", moduleLabel(r.URL.Path), "method", methodLabel(r.Method), "ocpi_status", recorder.ocpiStatus,
				"request_id", state.requestID, "correlation_id", state.correlationID}
			if state.connection != nil {
				attrs = append(attrs, "connection_id", state.connection.Id)
			}
			slog.Info("ocpi: a request was refused", attrs...)
		}
	})
}

// moduleLabel is the module of a path /{party}/cpo/versions or /{party}/cpo/2.2.1[/{module}/...]:
// "versions" for the version information, a known module, or "unknown".
func moduleLabel(path string) string {
	segments := strings.Split(strings.TrimPrefix(path, "/"), "/")
	if len(segments) < 3 || segments[1] != "cpo" {
		return "unknown"
	}
	switch {
	case segments[2] == string(v221.ModuleVersions) && len(segments) == 3:
		return string(v221.ModuleVersions)
	case segments[2] != v221.Version221:
		return "unknown"
	case len(segments) == 3 || segments[3] == "":
		return string(v221.ModuleVersions)
	}
	switch module := v221.ModuleID(segments[3]); module {
	case v221.ModuleCdrs, v221.ModuleChargingProfiles, v221.ModuleCommands, v221.ModuleCredentials,
		v221.ModuleHubClientInfo, v221.ModuleLocations, v221.ModuleSessions, v221.ModuleTariffs, v221.ModuleTokens:
		return string(module)
	}
	return "unknown"
}

func methodLabel(method string) string {
	switch method {
	case http.MethodGet, http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete, http.MethodHead, http.MethodOptions:
		return method
	}
	return "OTHER"
}

// bodyLimit caps the body of a request at MaxRequestBytes; decodeJSON answers 413 when a
// body is larger.
func (s *Server) bodyLimit(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Body != nil && s.deps.Config.MaxRequestBytes > 0 {
			r.Body = http.MaxBytesReader(w, r.Body, s.deps.Config.MaxRequestBytes)
		}
		next.ServeHTTP(w, r)
	})
}

// decodeJSON decodes the body of the request into v. When it cannot, it answers 413 with
// the status code 2000 (body too large), 400 with 2001 (not JSON) or 200 with 2001 (JSON of
// another shape: OCPI wants no HTTP error for it) and returns false.
func (s *Server) decodeJSON(w http.ResponseWriter, r *http.Request, v any) bool {
	err := json.NewDecoder(r.Body).Decode(v)
	if err == nil {
		return true
	}
	var tooLarge *http.MaxBytesError
	if errors.As(err, &tooLarge) {
		v221.WriteHTTPError(w, s.now(), http.StatusRequestEntityTooLarge, v221.StatusClientError, "request body too large")
		return false
	}
	var syntax *json.SyntaxError
	if errors.As(err, &syntax) || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		v221.WriteHTTPError(w, s.now(), http.StatusBadRequest, v221.StatusInvalidParameters, "request body is not valid JSON")
		return false
	}
	v221.WriteError(w, s.now(), v221.StatusInvalidParameters, "request body is not JSON of the expected shape")
	return false
}

// resolveParty finds the tenant by the host and our party by the path. An unknown host or
// party, a party that is not active and a tenant whose data is being purged or was purged
// get a plain 404 without an OCPI body: nothing is served there. A suspended or cancelled
// tenant is served, as charging is.
func (s *Server) resolveParty(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		tenant, err := s.deps.Tenants.GetTenantByHost(ctx, store.NormalizeHost(r.Host))
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			slog.Error("ocpi: looking up the tenant of the host", "err", err)
			v221.WriteError(w, s.now(), v221.StatusServerError, "internal error")
			return
		}
		if tenant == nil || tenant.Status.Purged() {
			http.NotFound(w, r)
			return
		}
		code := chi.URLParam(r, "partyCode")
		if !partyCodePattern.MatchString(code) {
			http.NotFound(w, r)
			return
		}
		code = strings.ToUpper(code)
		party, err := s.deps.Parties.LookupOcpiTenantParty(ctx, tenant.OrgId, code[:2], code[2:])
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			slog.Error("ocpi: looking up the party of the path", "org", tenant.OrgId, "err", err)
			v221.WriteError(w, s.now(), v221.StatusServerError, "internal error")
			return
		}
		if party == nil || party.Status != store.OcpiTenantPartyStatusActive {
			http.NotFound(w, r)
			return
		}
		state := stateFrom(ctx)
		state.tenant, state.party = tenant, party
		next.ServeHTTP(w, r)
	})
}

// authenticate finds the connection by the token of the request. The token is bound to
// the party of the path: a token of another party, also of the same tenant, is refused,
// as is the token of a connection that is closed or failed, an expired token A, a token
// A (pending or registering connection) outside the handshake, and the token of a
// suspended connection but for the credentials module (GET, PUT and DELETE: the peer can
// still read, change and end its registration).
func (s *Server) authenticate(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		state := stateFrom(ctx)
		var conn *store.OcpiConnection
		var token string
		for _, candidate := range peer.TokenCandidates(r.Header.Get("Authorization")) {
			found, err := s.deps.Connections.LookupOcpiConnectionByInboundToken(ctx, peer.HashToken(candidate))
			if err != nil && !errors.Is(err, store.ErrNotFound) {
				slog.Error("ocpi: looking up the connection of a token", "party", state.party.Id, "err", err)
				v221.WriteError(w, s.now(), v221.StatusServerError, "internal error")
				return
			}
			if found != nil {
				conn, token = found, candidate
				break
			}
		}
		if reason := s.refusal(r, state, conn); reason != "" {
			if conn != nil {
				slog.Info("ocpi: token refused", "connection_id", conn.Id, "party", state.party.Id, "reason", reason)
			}
			v221.WriteHTTPError(w, s.now(), http.StatusUnauthorized, v221.StatusClientError, "Unauthorized")
			return
		}
		state.connection, state.presentedToken = conn, token
		next.ServeHTTP(w, r)
	})
}

// refusal says why the connection may not make the request, "" when it may.
func (s *Server) refusal(r *http.Request, state *requestState, conn *store.OcpiConnection) string {
	switch {
	case conn == nil:
		return "unknown token"
	case conn.PartyRef != state.party.Id || conn.OrgId != state.tenant.OrgId:
		return "token of another party"
	}
	switch conn.Status {
	case store.OcpiConnectionStatusConnected:
		return ""
	case store.OcpiConnectionStatusSuspended:
		if credentialsRoute(r) && r.Method != http.MethodPost {
			return ""
		}
	case store.OcpiConnectionStatusPending, store.OcpiConnectionStatusRegistering:
		if conn.Status == store.OcpiConnectionStatusPending && s.deps.Config.TokenALifetime > 0 &&
			conn.CreatedAt.Add(s.deps.Config.TokenALifetime).Before(s.now()) {
			return "token A expired"
		}
		if !handshakeRoute(r) {
			return "token A outside the handshake"
		}
		return ""
	}
	return "connection " + string(conn.Status)
}

// handshakeRoute reports whether the request is one that a token A may make: GET of the
// versions or of the version details, and the credentials module (POST registers; the
// other methods answer what the state of the connection allows).
func handshakeRoute(r *http.Request) bool {
	rest := cpoPath(r)
	return credentialsRoute(r) || r.Method == http.MethodGet && (rest == "/versions" || rest == "/"+v221.Version221)
}

// credentialsRoute reports whether the request is one of the credentials module.
func credentialsRoute(r *http.Request) bool {
	return cpoPath(r) == "/"+v221.Version221+"/"+string(v221.ModuleCredentials)
}

// cpoPath is the path of the request below /{party}/cpo.
func cpoPath(r *http.Request) string {
	return strings.TrimPrefix(r.URL.Path, "/"+chi.URLParam(r, "partyCode")+"/cpo")
}

// routingHeaders checks the routing headers of a request of a functional module and sets
// them on the answer: OCPI-from-* is our party, OCPI-to-* the party the request came from.
// A hub passes on the requests of many parties, so it must name the sender, and the sender
// must be one that may send through it (hubs.Parties.MaySend).
func (s *Server) routingHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		state := stateFrom(r.Context())
		party, conn := state.party, state.connection

		toCountry, toParty, ok := headerPair(r.Header, peer.HeaderToCountryCode, peer.HeaderToPartyId)
		if !ok || (toCountry != "" && (toCountry != party.CountryCode || toParty != party.PartyId)) {
			v221.WriteError(w, s.now(), v221.StatusInvalidParameters, "OCPI-to does not match this endpoint")
			return
		}
		fromCountry, fromParty, ok := headerPair(r.Header, peer.HeaderFromCountryCode, peer.HeaderFromPartyId)
		if !ok {
			v221.WriteError(w, s.now(), v221.StatusInvalidParameters, "OCPI-from-country-code and OCPI-from-party-id go together")
			return
		}
		switch {
		case conn.Kind == store.OcpiConnectionKindHub:
			if fromCountry == "" {
				v221.WriteError(w, s.now(), v221.StatusInvalidParameters, "a hub names the sender in OCPI-from-country-code and OCPI-from-party-id")
				return
			}
			ok, err := s.hubs.MaySend(r.Context(), conn, store.OcpiPartyCode{CountryCode: fromCountry, PartyId: fromParty})
			if err != nil {
				s.internalError(w, r, "check the sender of a request", err)
				return
			}
			if !ok {
				v221.WriteError(w, s.now(), v221.StatusInvalidParameters, "unknown sender party")
				return
			}
		case fromCountry == "":
			if role, found := conn.PrimaryPeerRole(); found {
				fromCountry, fromParty = strings.ToUpper(role.CountryCode), strings.ToUpper(role.PartyId)
			}
		case !conn.HasPeerParty(fromCountry, fromParty):
			v221.WriteError(w, s.now(), v221.StatusInvalidParameters, "OCPI-from is not a party of this connection")
			return
		}
		state.peerCountryCode, state.peerPartyId = fromCountry, fromParty

		w.Header().Set(peer.HeaderFromCountryCode, party.CountryCode)
		w.Header().Set(peer.HeaderFromPartyId, party.PartyId)
		if fromCountry != "" {
			w.Header().Set(peer.HeaderToCountryCode, fromCountry)
			w.Header().Set(peer.HeaderToPartyId, fromParty)
		}
		next.ServeHTTP(w, r)
	})
}

// headerPair reads the country code and party id headers upper-cased; ok is false when
// only one of them is set.
func headerPair(h http.Header, countryHeader, partyHeader string) (country, party string, ok bool) {
	country = strings.ToUpper(strings.TrimSpace(h.Get(countryHeader)))
	party = strings.ToUpper(strings.TrimSpace(h.Get(partyHeader)))
	return country, party, (country == "") == (party == "")
}
