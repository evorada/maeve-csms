// SPDX-License-Identifier: Apache-2.0

// Package connections runs the life of the OCPI 2.2.1 connections of the CPO parties of
// the orgs (multi-party OCPI). The platform creates, registers, changes, rotates and
// closes them through the API; the peers register, update and close them through the
// credentials module. A token is only ever stored sealed (the one we call a peer with) or
// as its hash (the one a peer calls us with); none is logged or put into an error, an
// event or the last error of a connection. Nothing here looks at the status of a tenant:
// the API refuses a new connection of a suspended tenant itself.
package connections

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"golang.org/x/exp/slog"
	"k8s.io/utils/clock"

	"github.com/thoughtworks/maeve-csms/manager/events"
	"github.com/thoughtworks/maeve-csms/manager/ocpi/ocpiurl"
	"github.com/thoughtworks/maeve-csms/manager/ocpi/peer"
	"github.com/thoughtworks/maeve-csms/manager/ocpi/v221"
	"github.com/thoughtworks/maeve-csms/manager/store"
)

const (
	// DefaultHandshakeTimeout bounds the calls to a peer of one registration, update,
	// rotation or unregistration.
	DefaultHandshakeTimeout = 30 * time.Second
	// HookTimeout bounds each OnConnected hook.
	HookTimeout = 2 * time.Minute
	// maxNameLength is the most characters of the name of a connection.
	maxNameLength = 100
	// maxTokenLength is the most characters of a token of OCPI 2.2.1.
	maxTokenLength = 64
)

// ServedModules are the modules that the manager serves as a CPO: the modules that a
// connection can have disabled.
var ServedModules = []string{"locations", "sessions", "cdrs", "tariffs", "tokens", "commands", "hubclientinfo"}

// The pushes of a closed connection: those of the objects that the next connection sends
// again are dropped, the CDRs are kept as failed so that they can be sent again (row 12-3).
var (
	droppedOnClose = []string{"locations", "sessions", "tariffs", "commands"}
	failedOnClose  = []string{"cdrs"}
)

var (
	countryCodePattern = regexp.MustCompile(`^[A-Z]{2}$`)
	partyIdPattern     = regexp.MustCompile(`^[A-Z0-9]{3}$`)
	// errUnchanged tells update that there is nothing to write.
	errUnchanged = errors.New("unchanged")
	// errRoleTaken is a role of a peer with the codes of another peer (checkRoles).
	errRoleTaken = errors.New("roles: a party that this connection may not have")
)

// Config is what the service takes from [ocpi].
type Config struct {
	PublicURLTemplate string
	// InternalHostSuffix is [ocpi.peer] internal_host_suffix: the host of every URL of an
	// internal peer ends with it. Empty refuses the internal kind.
	InternalHostSuffix string
	// HandshakeTimeout bounds the calls to a peer of one operation; 0 is
	// DefaultHandshakeTimeout.
	HandshakeTimeout time.Duration
}

// EventBuilder builds the outbox rows of events, which the store writes in the
// transaction of the change of a connection (*events.OutboxEmitter).
type EventBuilder interface {
	OutboxEvents(ctx context.Context, events ...events.Event) ([]*store.OutboxEvent, error)
}

// ConnectedHook runs after a connection is registered, e.g. the pull of the tokens of the
// peer. A failure is logged and recorded as a failed sync of Module in
// Direction; the peer never sees it.
type ConnectedHook struct {
	Module    string
	Direction store.OcpiSyncDirection
	Run       func(ctx context.Context, conn *store.OcpiConnection) error
}

// Service manages the connections. It must not be copied after first use.
type Service struct {
	Tenants     store.TenantStore
	Parties     store.OcpiPartyStore
	Connections store.OcpiConnectionStore
	Pushes      store.OcpiPushStore
	Tokens      store.OcpiTokenStore
	Tx          store.Transactor
	// Events builds the events of the changes; nil writes none (events disabled).
	Events      EventBuilder
	Peer        *peer.Client
	Sealer      *peer.TokenSealer
	Clock       clock.PassiveClock
	Config      Config
	OnConnected []ConnectedHook

	hooks sync.WaitGroup
}

// Error is a refusal or a failure that has an answer: the OCPI status code for the
// credentials module, the HTTP status for the API. Its message never holds a token.
type Error struct {
	OcpiCode   int // 2000, 2001, 3001, 3002, 3003
	HTTPStatus int // 405 for a credentials call in the wrong state; API: 400, 404, 409, 502
	Message    string
}

func (e *Error) Error() string { return e.Message }

func badRequest(msg string) *Error {
	return &Error{OcpiCode: v221.StatusInvalidParameters, HTTPStatus: http.StatusBadRequest, Message: msg}
}

func notFound(msg string) *Error {
	return &Error{OcpiCode: v221.StatusClientError, HTTPStatus: http.StatusNotFound, Message: msg}
}

func conflict(msg string) *Error {
	return &Error{OcpiCode: v221.StatusClientError, HTTPStatus: http.StatusConflict, Message: msg}
}

func wrongState(msg string) *Error {
	return &Error{OcpiCode: v221.StatusClientError, HTTPStatus: http.StatusMethodNotAllowed, Message: msg}
}

// peerFailed is a peer that cannot be used: code 3001, 3002 or 3003 for the credentials
// module, 502 for the API.
func peerFailed(code int, msg string) *Error {
	return &Error{OcpiCode: code, HTTPStatus: http.StatusBadGateway, Message: msg}
}

type CreateInput struct {
	OrgId, PartyRef, Name string
	Kind                  store.OcpiConnectionKind
	Purpose               store.OcpiConnectionPurpose // "" is roaming
}

type RegisterInput struct {
	CreateInput
	PeerVersionsURL string
	PeerToken       string // the peer's token A
}

type UpdateInput struct {
	Name            *string
	DisabledModules *[]string
	Suspended       *bool
}

// Party is a party of an org with its public URLs.
type Party struct {
	*store.OcpiTenantParty
	BaseURL, VersionsURL string
}

// ----- The API -----

// ListParties returns the parties of the org, retired ones included.
func (s *Service) ListParties(ctx context.Context, orgId string) ([]Party, error) {
	parties, err := s.Parties.ListOcpiTenantParties(ctx, orgId)
	if err != nil || len(parties) == 0 {
		return nil, err
	}
	tenant, err := s.tenant(ctx, orgId)
	if err != nil {
		return nil, err
	}
	out := make([]Party, len(parties))
	for i, p := range parties {
		base := ocpiurl.BaseURL(s.Config.PublicURLTemplate, tenant, p)
		out[i] = Party{OcpiTenantParty: p, BaseURL: base, VersionsURL: ocpiurl.VersionsURL(base)}
	}
	return out, nil
}

// Create makes a pending connection that the peer registers with token A, and returns
// token A (only this once: it is stored as its hash) and the versions URL of the party.
func (s *Service) Create(ctx context.Context, in CreateInput) (conn *store.OcpiConnection, tokenA string, versionsURL string, err error) {
	p, conn, err := s.newConnection(ctx, in)
	if err != nil {
		return nil, "", "", err
	}
	tenant, err := s.tenant(ctx, p.OrgId)
	if err != nil {
		return nil, "", "", err
	}
	if tokenA, err = peer.NewToken(); err != nil {
		return nil, "", "", err
	}
	conn.Status, conn.InitiatedBy = store.OcpiConnectionStatusPending, store.OcpiConnectionInitiatorPeer
	conn.InboundTokenHash = peer.HashToken(tokenA)
	if err := s.Connections.CreateOcpiConnection(ctx, conn); err != nil {
		return nil, "", "", fmt.Errorf("create ocpi connection: %w", err)
	}
	return conn, tokenA, ocpiurl.VersionsURL(ocpiurl.BaseURL(s.Config.PublicURLTemplate, tenant, p)), nil
}

// Register registers with a peer whose versions URL and token A the platform gives. It
// returns the connected connection, or the connection kept as failed and a 502 Error.
// The registration goes on when the caller goes away, so that the connection never stays
// registering.
func (s *Service) Register(ctx context.Context, in RegisterInput) (*store.OcpiConnection, error) {
	p, conn, err := s.newConnection(ctx, in.CreateInput)
	if err != nil {
		return nil, err
	}
	if err := s.checkURL(conn.Kind, in.PeerVersionsURL); err != nil {
		return nil, badRequest("peer_versions_url: " + err.Error())
	}
	if !validToken(in.PeerToken) {
		return nil, badRequest(fmt.Sprintf("peer_token must have 1 to %d printable ASCII characters", maxTokenLength))
	}
	tenant, err := s.tenant(ctx, p.OrgId)
	if err != nil {
		return nil, err
	}
	sealedA, err := s.Sealer.Seal(in.PeerToken)
	if err != nil {
		return nil, err
	}
	tokenB, err := peer.NewToken()
	if err != nil {
		return nil, err
	}
	// the peer may check token B on our versions before it answers: it works from now on
	conn.Status, conn.InitiatedBy = store.OcpiConnectionStatusRegistering, store.OcpiConnectionInitiatorUs
	conn.OutboundToken, conn.InboundTokenHash, conn.PeerVersionsUrl = &sealedA, peer.HashToken(tokenB), in.PeerVersionsURL
	if err := s.Connections.CreateOcpiConnection(ctx, conn); err != nil {
		return nil, fmt.Errorf("create ocpi connection: %w", err)
	}

	ctx = context.WithoutCancel(ctx)
	hctx, cancel := context.WithTimeout(ctx, s.handshakeTimeout())
	defer cancel()
	found, answer, peerErr := s.registerWithPeer(hctx, conn.Kind, in.PeerVersionsURL, in.PeerToken, s.OwnCredentials(tenant, p, tokenB))
	if peerErr != nil {
		return s.fail(ctx, conn, p, peerErr)
	}
	sealedC, err := s.Sealer.Seal(answer.Token)
	if err != nil {
		return nil, err
	}
	registered, err := s.updateRoles(ctx, conn, found.roles, func(c *store.OcpiConnection) error {
		if c.Status != store.OcpiConnectionStatusRegistering {
			return conflict("the connection was changed during its registration: it is " + string(c.Status))
		}
		found.apply(c)
		c.Status, c.OutboundToken = store.OcpiConnectionStatusConnected, &sealedC
		s.markRegistered(c)
		return nil
	}, func(c *store.OcpiConnection) []events.Event {
		return []events.Event{s.established(c, p, events.OcpiConnectionRegistered)}
	})
	if errors.Is(err, errRoleTaken) {
		return s.fail(ctx, conn, p, peerFailed(v221.StatusUnableToUseClient, "the credentials of the peer: "+err.Error()))
	}
	if err != nil {
		return nil, err
	}
	s.StartConnectedHooks(ctx, registered.Id)
	return registered, nil
}

// registerWithPeer runs our side of the registration with token A of the peer: its
// versions, its 2.2.1 endpoints, POST of our credentials. When the peer answers with
// another versions URL, its versions are read again with its token C.
func (s *Service) registerWithPeer(ctx context.Context, kind store.OcpiConnectionKind, versionsURL, tokenA string, ours v221.Credentials) (*discovered, *v221.Credentials, *Error) {
	found, peerErr := s.discover(ctx, kind, versionsURL, tokenA)
	if peerErr != nil {
		return nil, nil, peerErr
	}
	credentialsURL, _ := found.credentialsURL()
	answer, err := s.Peer.PostCredentials(ctx, credentialsURL, tokenA, ours)
	if err != nil {
		return nil, nil, peerFailed(v221.StatusUnableToUseClient, "the peer refused our credentials: "+err.Error())
	}
	return s.acceptAnswer(ctx, kind, found, answer)
}

// acceptAnswer checks the credentials that a peer answered a POST or PUT of ours with,
// and reads its versions again with its new token when its versions URL changed.
func (s *Service) acceptAnswer(ctx context.Context, kind store.OcpiConnectionKind, found *discovered, answer *v221.Credentials) (*discovered, *v221.Credentials, *Error) {
	roles, invalid := s.peerRoles(kind, *answer)
	if invalid != nil {
		return nil, nil, peerFailed(v221.StatusUnableToUseClient, "the credentials of the peer: "+invalid.Message)
	}
	if answer.Url != found.versionsURL {
		var peerErr *Error
		if found, peerErr = s.discover(ctx, kind, answer.Url, answer.Token); peerErr != nil {
			return nil, nil, peerErr
		}
	}
	found.roles = roles
	return found, answer, nil
}

// fail keeps a connection whose registration failed as failed, without tokens, and
// returns it with the 502 Error of the failure.
func (s *Service) fail(ctx context.Context, conn *store.OcpiConnection, p *store.OcpiTenantParty, cause *Error) (*store.OcpiConnection, error) {
	msg := cause.Message
	slog.Warn("ocpi: the registration with a peer failed", "connection_id", conn.Id, "party", p.Id, "err", msg)
	failed, err := s.update(ctx, conn, func(c *store.OcpiConnection) error {
		c.Status, c.LastError, c.OutboundToken, c.InboundTokenHash, c.PreviousInboundTokenHash = store.OcpiConnectionStatusFailed, &msg, nil, nil, nil
		return nil
	}, func(c *store.OcpiConnection) []events.Event {
		return []events.Event{s.event(c, events.TypeOcpiConnectionFailed, events.OcpiConnectionFailedData{
			ConnectionId: c.Id, PartyRef: c.PartyRef, PartyCode: p.Code(), PeerName: c.Name, Kind: string(c.Kind), Error: msg,
		})}
	})
	if err != nil {
		return nil, err
	}
	return failed, &Error{OcpiCode: cause.OcpiCode, HTTPStatus: http.StatusBadGateway, Message: msg}
}

// Get returns the connection of the org and its module syncs; a 404 Error when the org
// has none with the id.
func (s *Service) Get(ctx context.Context, orgId, id string) (*store.OcpiConnection, []*store.OcpiModuleSync, error) {
	conn, err := s.connection(ctx, orgId, id)
	if err != nil {
		return nil, nil, err
	}
	syncs, err := s.Connections.ListOcpiModuleSyncs(ctx, conn.Id)
	if err != nil {
		return nil, nil, err
	}
	return conn, syncs, nil
}

// List returns the connections of the org, of one party when partyRef is set.
func (s *Service) List(ctx context.Context, orgId string, partyRef *string) ([]*store.OcpiConnection, error) {
	return s.Connections.ListOcpiConnections(ctx, store.OcpiConnectionFilter{OrgId: orgId, PartyRef: partyRef})
}

// Update renames a connection, sets its disabled modules, and suspends or resumes it.
// Suspending is only for a connected connection and resuming for a suspended one (409
// otherwise); neither emits an event: the platform made the change.
func (s *Service) Update(ctx context.Context, orgId, id string, in UpdateInput) (*store.OcpiConnection, error) {
	var name string
	if in.Name != nil {
		if name = strings.TrimSpace(*in.Name); !validName(name) {
			return nil, badRequest(fmt.Sprintf("name must have 1 to %d characters", maxNameLength))
		}
	}
	var modules []string
	if in.DisabledModules != nil {
		modules = slices.Compact(slices.Sorted(slices.Values(*in.DisabledModules)))
		for _, m := range modules {
			if !slices.Contains(ServedModules, m) {
				return nil, badRequest(fmt.Sprintf("disabled_modules: %q is not a module that is served (%s)", m, strings.Join(ServedModules, ", ")))
			}
		}
	}
	conn, err := s.connection(ctx, orgId, id)
	if err != nil {
		return nil, err
	}
	return s.update(ctx, conn, func(c *store.OcpiConnection) error {
		if in.Suspended != nil {
			switch {
			case !registered(c):
				return conflict("only a connected connection can be suspended and only a suspended one resumed; it is " + string(c.Status))
			case *in.Suspended:
				c.Status = store.OcpiConnectionStatusSuspended
			default:
				c.Status = store.OcpiConnectionStatusConnected
			}
		}
		if in.Name != nil {
			c.Name = name
		}
		if in.DisabledModules != nil {
			c.DisabledModules = modules
		}
		return nil
	}, nil)
}

// RotateToken gives a connected peer a new token B' of ours and takes its new token C'.
// Both tokens work while the rotation runs, as the peer may check B' on our versions
// before it answers and may still call with B (row 12-34). On success B stops working.
// When the peer refuses (an HTTP 4xx or an OCPI error status) B works again and B' does
// not. When the peer may have taken B' (no answer, a timeout, HTTP 5xx, or an answer that
// cannot be used), both keep working until the next rotation, new credentials of the
// peer or a close, and the old token C stays ours. A rotation that starts while an older
// token still works drops that one. When the peer answers with the codes of another peer
// (checkRoles), the tokens are rotated and it keeps the roles that it had. A failure sets
// the last error and returns a 502 Error.
func (s *Service) RotateToken(ctx context.Context, orgId, id string) (*store.OcpiConnection, error) {
	conn, err := s.connection(ctx, orgId, id)
	if err != nil {
		return nil, err
	}
	if conn.Status != store.OcpiConnectionStatusConnected {
		return nil, conflict("only a connected connection can rotate its token; it is " + string(conn.Status))
	}
	p, tenant, err := s.partyOf(ctx, conn)
	if err != nil {
		return nil, err
	}
	tokenB, err := peer.NewToken()
	if err != nil {
		return nil, err
	}
	newHash := peer.HashToken(tokenB)
	conn, err = s.update(ctx, conn, func(c *store.OcpiConnection) error {
		if c.Status != store.OcpiConnectionStatusConnected {
			return conflict("only a connected connection can rotate its token; it is " + string(c.Status))
		}
		c.PreviousInboundTokenHash, c.InboundTokenHash = c.InboundTokenHash, newHash
		return nil
	}, nil)
	if err != nil {
		return nil, err
	}

	ctx = context.WithoutCancel(ctx)
	hctx, cancel := context.WithTimeout(ctx, s.handshakeTimeout())
	defer cancel()
	found, answer, peerErr, mayHold := s.rotateWithPeer(hctx, conn, s.OwnCredentials(tenant, p, tokenB))
	if peerErr != nil {
		msg := "the rotation of the token failed: " + peerErr.Message
		if mayHold {
			msg += "; the old and the new token both work until the next rotation"
		}
		slog.Warn("ocpi: the rotation of a token failed", "connection_id", conn.Id, "both_tokens_work", mayHold, "err", peerErr.Message)
		if _, err := s.update(ctx, conn, func(c *store.OcpiConnection) error {
			// new credentials that the peer sent during the rotation are kept as they are
			if !mayHold && bytes.Equal(c.InboundTokenHash, newHash) {
				c.InboundTokenHash, c.PreviousInboundTokenHash = c.PreviousInboundTokenHash, nil
			}
			c.LastError = &msg
			return nil
		}, nil); err != nil {
			return nil, err
		}
		return nil, &Error{OcpiCode: peerErr.OcpiCode, HTTPStatus: http.StatusBadGateway, Message: msg}
	}
	sealedC, err := s.Sealer.Seal(answer.Token)
	if err != nil {
		return nil, err
	}
	var refused *string
	change := func(c *store.OcpiConnection) error {
		found.apply(c)
		c.OutboundToken, c.PreviousInboundTokenHash, c.LastError = &sealedC, nil, refused
		return nil
	}
	eventsOf := func(c *store.OcpiConnection) []events.Event {
		return []events.Event{s.established(c, p, events.OcpiConnectionUpdated)}
	}
	rotated, err := s.updateRoles(ctx, conn, found.roles, change, eventsOf)
	if !errors.Is(err, errRoleTaken) {
		return rotated, err
	}
	// the peer takes its new token only by now
	msg := "the token was rotated, but the new roles of the peer were refused: " + err.Error()
	slog.Warn("ocpi: the new roles of a peer were refused", "connection_id", conn.Id, "err", err)
	found.roles, refused = nil, &msg
	if _, err := s.update(ctx, conn, change, eventsOf); err != nil {
		return nil, err
	}
	return nil, &Error{OcpiCode: v221.StatusUnableToUseClient, HTTPStatus: http.StatusBadGateway, Message: msg}
}

// rotateWithPeer puts our new credentials to the peer. With an error, mayHold reports
// whether the peer may have taken them: false only when it was not called or refused them.
func (s *Service) rotateWithPeer(ctx context.Context, conn *store.OcpiConnection, ours v221.Credentials) (found *discovered, answer *v221.Credentials, peerErr *Error, mayHold bool) {
	found = discoveredOf(conn)
	credentialsURL, ok := found.credentialsURL()
	if !ok {
		return nil, nil, peerFailed(v221.StatusNoMatchingEndpoints, "the peer has no credentials endpoint"), false
	}
	outbound, err := s.outboundToken(conn)
	if err != nil {
		return nil, nil, peerFailed(v221.StatusServerError, err.Error()), false
	}
	answer, err = s.Peer.PutCredentials(ctx, credentialsURL, outbound, ours)
	if err != nil {
		return nil, nil, peerFailed(v221.StatusUnableToUseClient, "the peer refused our new credentials: "+err.Error()), !refused(err)
	}
	found, answer, peerErr = s.acceptAnswer(ctx, conn.Kind, found, answer)
	return found, answer, peerErr, true
}

// refused reports whether a call was not taken by the peer: not sent (a URL the client
// does not call), or answered with HTTP 4xx or with an OCPI error status below HTTP 500.
// No answer, a timeout, HTTP 5xx or an answer without an OCPI status leave it open.
func refused(err error) bool {
	if errors.Is(err, peer.ErrInvalidPeerURL) {
		return true
	}
	var answer *peer.AnswerError
	return errors.As(err, &answer) && answer.HTTPStatus < 500 && (answer.HTTPStatus >= 400 || answer.StatusCode != 0)
}

// Unregister closes a connection. A connected or suspended peer is told first (DELETE of
// its credentials); when that fails the connection is closed all the same, with the
// failure as its last error. Closing a closed connection changes nothing.
func (s *Service) Unregister(ctx context.Context, orgId, id string) (*store.OcpiConnection, error) {
	conn, err := s.connection(ctx, orgId, id)
	if err != nil {
		return nil, err
	}
	if conn.Status == store.OcpiConnectionStatusClosed {
		return conn, nil
	}
	var lastError *string
	if registered(conn) {
		if err := s.deleteAtPeer(ctx, conn); err != nil {
			msg := "the peer was not told that the connection is closed: " + err.Error()
			slog.Warn("ocpi: telling a peer that its connection is closed failed", "connection_id", conn.Id, "err", err)
			lastError = &msg
		}
	}
	return s.close(ctx, conn, events.OcpiClosedByUs, lastError, false)
}

func (s *Service) deleteAtPeer(ctx context.Context, conn *store.OcpiConnection) error {
	credentialsURL, ok := discoveredOf(conn).credentialsURL()
	if !ok {
		return errors.New("the peer has no credentials endpoint")
	}
	outbound, err := s.outboundToken(conn)
	if err != nil {
		return err
	}
	hctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), s.handshakeTimeout())
	defer cancel()
	return s.Peer.DeleteCredentials(hctx, credentialsURL, outbound)
}

// ----- The credentials module -----

// OwnCredentials are the credentials of our party with the token: the versions URL of the
// party and its one role CPO, with the business details of the party. The logo goes with
// them only when its type can be told from the extension of its URL.
func (s *Service) OwnCredentials(t *store.Tenant, p *store.OcpiTenantParty, token string) v221.Credentials {
	details := v221.BusinessDetails{Name: cmp.Or(p.BusinessDetails.Name, p.Code())}
	if p.BusinessDetails.Website != nil {
		details.Website = *p.BusinessDetails.Website
	}
	if logo := p.BusinessDetails.LogoUrl; logo != nil {
		if kind := imageType(*logo); kind != "" {
			details.Logo = &v221.Image{Url: *logo, Category: "OPERATOR", Type: kind}
		}
	}
	return v221.Credentials{
		Token: token,
		Url:   ocpiurl.VersionsURL(ocpiurl.BaseURL(s.Config.PublicURLTemplate, t, p)),
		Roles: []v221.CredentialsRole{{
			Role: v221.RoleCPO, CountryCode: strings.ToUpper(p.CountryCode), PartyId: strings.ToUpper(p.PartyId),
			BusinessDetails: details,
		}},
	}
}

// imageType is the OCPI image type of the extension of the URL, "" when it is none of
// png, jpg, jpeg, gif and svg.
func imageType(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	switch ext := strings.ToLower(strings.TrimPrefix(path.Ext(u.Path), ".")); ext {
	case "png", "jpg", "jpeg", "gif", "svg":
		return ext
	}
	return ""
}

// AcceptRegistration answers the POST /credentials of a peer with token A: it reads the
// peer's versions and endpoints with its token B, and answers with our credentials and
// a new token C, which replaces token A. A connection that is not pending is a 405. The
// caller starts the OnConnected hooks once the answer is sent (StartConnectedHooks).
func (s *Service) AcceptRegistration(ctx context.Context, t *store.Tenant, p *store.OcpiTenantParty, conn *store.OcpiConnection, creds v221.Credentials) (v221.Credentials, error) {
	if conn.Status != store.OcpiConnectionStatusPending {
		return v221.Credentials{}, wrongState("the connection is registered already: PUT changes its credentials")
	}
	return s.takeCredentials(ctx, t, p, conn, creds, func(c *store.OcpiConnection) error {
		if c.Status != store.OcpiConnectionStatusPending {
			return wrongState("the connection is registered already: PUT changes its credentials")
		}
		c.Status = store.OcpiConnectionStatusConnected
		s.markRegistered(c)
		return nil
	}, events.OcpiConnectionRegistered)
}

// UpdateRegistration answers the PUT /credentials of a registered peer (connected or
// suspended; else 405): new credentials of the peer, and a new token C of ours. When the
// peer's versions cannot be read nothing changes and the old tokens stay valid.
func (s *Service) UpdateRegistration(ctx context.Context, t *store.Tenant, p *store.OcpiTenantParty, conn *store.OcpiConnection, creds v221.Credentials) (v221.Credentials, error) {
	if !registered(conn) {
		return v221.Credentials{}, wrongState("the connection is not registered: POST registers it")
	}
	return s.takeCredentials(ctx, t, p, conn, creds, func(c *store.OcpiConnection) error {
		if !registered(c) {
			return wrongState("the connection is not registered: POST registers it")
		}
		return nil
	}, events.OcpiConnectionUpdated)
}

// takeCredentials checks the credentials of the peer, reads its versions and endpoints
// with its token, and stores them with a new token C when state accepts the connection
// as it is stored.
func (s *Service) takeCredentials(ctx context.Context, t *store.Tenant, p *store.OcpiTenantParty, conn *store.OcpiConnection,
	creds v221.Credentials, state func(*store.OcpiConnection) error, reason string) (v221.Credentials, error) {
	roles, invalid := s.peerRoles(conn.Kind, creds)
	if invalid != nil {
		return v221.Credentials{}, invalid
	}
	hctx, cancel := context.WithTimeout(ctx, s.handshakeTimeout())
	defer cancel()
	found, peerErr := s.discover(hctx, conn.Kind, creds.Url, creds.Token)
	if peerErr != nil {
		slog.Info("ocpi: the credentials of a peer were refused", "connection_id", conn.Id, "err", peerErr.Message)
		return v221.Credentials{}, peerErr
	}
	found.roles = roles
	sealedB, err := s.Sealer.Seal(creds.Token)
	if err != nil {
		return v221.Credentials{}, err
	}
	tokenC, err := peer.NewToken()
	if err != nil {
		return v221.Credentials{}, err
	}
	if _, err := s.updateRoles(ctx, conn, roles, func(c *store.OcpiConnection) error {
		if err := state(c); err != nil {
			return err
		}
		found.apply(c)
		// new credentials of the peer end a rotation of ours that is under way
		c.OutboundToken, c.InboundTokenHash, c.PreviousInboundTokenHash, c.LastError = &sealedB, peer.HashToken(tokenC), nil, nil
		return nil
	}, func(c *store.OcpiConnection) []events.Event {
		return []events.Event{s.established(c, p, reason)}
	}); errors.Is(err, errRoleTaken) {
		slog.Warn("ocpi: the credentials of a peer were refused", "connection_id", conn.Id, "err", err)
		return v221.Credentials{}, badRequest(err.Error())
	} else if err != nil {
		return v221.Credentials{}, err
	}
	return s.OwnCredentials(t, p, tokenC), nil
}

// RemoveRegistration answers the DELETE /credentials of a registered peer (connected or
// suspended; else 405): the connection is closed and its tokens are gone.
func (s *Service) RemoveRegistration(ctx context.Context, conn *store.OcpiConnection) error {
	if !registered(conn) {
		return wrongState("the connection is not registered")
	}
	_, err := s.close(ctx, conn, events.OcpiClosedByPeer, nil, true)
	return err
}

// StartConnectedHooks runs the OnConnected hooks of the connection in the background,
// one after the other, each with a new context (the correlation id of ctx, no deadline
// of its own but HookTimeout), when the connection is still connected. Wait waits for
// them.
func (s *Service) StartConnectedHooks(ctx context.Context, connectionId string) {
	if len(s.OnConnected) == 0 {
		return
	}
	// a read replica may not have the connection as it was just stored
	base := store.WithPrimaryReads(peer.WithCorrelationID(context.Background(), peer.CorrelationIDFrom(ctx)))
	s.hooks.Add(1)
	go func() {
		defer s.hooks.Done()
		conn, err := s.Connections.GetOcpiConnection(base, connectionId)
		if err != nil || conn == nil || conn.Status != store.OcpiConnectionStatusConnected {
			slog.Warn("ocpi: the hooks of a new connection do not run: it is not connected", "connection_id", connectionId, "err", err)
			return
		}
		for _, hook := range s.OnConnected {
			hctx, cancel := context.WithTimeout(base, HookTimeout)
			err := hook.Run(hctx, conn)
			cancel()
			if err == nil {
				continue
			}
			slog.Warn("ocpi: a hook of a new connection failed", "connection_id", conn.Id, "module", hook.Module, "err", err)
			msg := err.Error()
			if _, err := s.Connections.RecordOcpiModuleSync(base, conn.Id, hook.Module, hook.Direction, s.Clock.Now(), &msg); err != nil {
				slog.Error("ocpi: recording a failed hook of a new connection", "connection_id", conn.Id, "module", hook.Module, "err", err)
			}
		}
	}()
}

// Wait waits for the hooks that run in the background.
func (s *Service) Wait() { s.hooks.Wait() }

// ----- Helpers -----

// newConnection checks what Create and Register share and returns the party and the new
// connection without its status, tokens and initiator.
func (s *Service) newConnection(ctx context.Context, in CreateInput) (*store.OcpiTenantParty, *store.OcpiConnection, error) {
	p, err := s.Parties.GetOcpiTenantParty(ctx, in.PartyRef)
	if err != nil {
		return nil, nil, err
	}
	if p == nil || !strings.EqualFold(p.OrgId, in.OrgId) {
		return nil, nil, notFound("the org has no such party")
	}
	purpose := cmp.Or(in.Purpose, store.OcpiConnectionPurposeRoaming)
	name := strings.TrimSpace(in.Name)
	switch {
	case in.Kind != store.OcpiConnectionKindDirect && in.Kind != store.OcpiConnectionKindHub && in.Kind != store.OcpiConnectionKindInternal:
		return nil, nil, badRequest(`kind must be "direct", "hub" or "internal"`)
	case purpose != store.OcpiConnectionPurposeRoaming && purpose != store.OcpiConnectionPurposeAdhoc:
		return nil, nil, badRequest(`purpose must be "roaming" or "adhoc"`)
	case !validName(name):
		return nil, nil, badRequest(fmt.Sprintf("name must have 1 to %d characters", maxNameLength))
	case p.Status != store.OcpiTenantPartyStatusActive:
		return nil, nil, conflict("the party is " + string(p.Status) + ": only an active party gets connections")
	case p.Internal && in.Kind != store.OcpiConnectionKindInternal:
		return nil, nil, conflict("an internal identity only has internal connections: it is never offered to other peers")
	case purpose == store.OcpiConnectionPurposeAdhoc && in.Kind != store.OcpiConnectionKindInternal:
		return nil, nil, badRequest("an adhoc connection must be internal")
	case in.Kind == store.OcpiConnectionKindInternal && s.Config.InternalHostSuffix == "":
		return nil, nil, badRequest("an internal connection needs [ocpi.peer] internal_host_suffix")
	}
	return p, &store.OcpiConnection{
		Id: uuid.NewString(), OrgId: p.OrgId, PartyRef: p.Id, Name: name, Kind: in.Kind, Purpose: purpose,
	}, nil
}

// connection is the connection of the org with the id; a 404 Error when there is none.
func (s *Service) connection(ctx context.Context, orgId, id string) (*store.OcpiConnection, error) {
	conn, err := s.Connections.GetOcpiConnection(ctx, id)
	if err != nil {
		return nil, err
	}
	if conn == nil || !strings.EqualFold(conn.OrgId, orgId) {
		return nil, notFound("the org has no such connection")
	}
	return conn, nil
}

func (s *Service) tenant(ctx context.Context, orgId string) (*store.Tenant, error) {
	tenant, err := s.Tenants.GetTenant(ctx, orgId)
	if err != nil {
		return nil, err
	}
	if tenant == nil {
		return nil, notFound("the org is not a tenant here")
	}
	return tenant, nil
}

// partyOf is the party of a connection, whatever its status, and its tenant.
func (s *Service) partyOf(ctx context.Context, conn *store.OcpiConnection) (*store.OcpiTenantParty, *store.Tenant, error) {
	p, err := s.Parties.GetOcpiTenantParty(ctx, conn.PartyRef)
	if err != nil {
		return nil, nil, err
	}
	if p == nil {
		return nil, nil, fmt.Errorf("the party %s of connection %s is gone", conn.PartyRef, conn.Id)
	}
	tenant, err := s.tenant(ctx, conn.OrgId)
	return p, tenant, err
}

// update applies change to the connection and stores it with the events of eventsOf
// (nil: none). When the connection changed since it was read, it is read again and change
// applied once more. change refuses the state it finds with an error, or returns
// errUnchanged when there is nothing to write.
func (s *Service) update(ctx context.Context, conn *store.OcpiConnection, change func(*store.OcpiConnection) error,
	eventsOf func(*store.OcpiConnection) []events.Event) (*store.OcpiConnection, error) {
	for attempt := 0; ; attempt++ {
		if err := change(conn); errors.Is(err, errUnchanged) {
			return conn, nil
		} else if err != nil {
			return nil, err
		}
		var outbox []*store.OutboxEvent
		if eventsOf != nil && s.Events != nil {
			var err error
			if outbox, err = s.Events.OutboxEvents(ctx, eventsOf(conn)...); err != nil {
				return nil, err
			}
		}
		err := s.Connections.UpdateOcpiConnection(ctx, conn, outbox...)
		if !errors.Is(err, store.ErrOcpiConnectionConflict) || attempt > 0 {
			if err != nil {
				return nil, fmt.Errorf("update ocpi connection %s: %w", conn.Id, err)
			}
			return conn, nil
		}
		id := conn.Id
		if conn, err = s.Connections.GetOcpiConnection(ctx, id); err != nil {
			return nil, err
		}
		if conn == nil {
			return nil, notFound("the connection is gone")
		}
	}
}

// close closes the connection and forgets its tokens, drops its pending pushes but those
// of CDRs, which it keeps as failed, and emits ocpi.connection.closed, in one transaction.
// onlyRegistered refuses a connection that is not connected or suspended (405); a closed
// connection is left as it is.
func (s *Service) close(ctx context.Context, conn *store.OcpiConnection, by string, lastError *string, onlyRegistered bool) (*store.OcpiConnection, error) {
	p, err := s.Parties.GetOcpiTenantParty(ctx, conn.PartyRef)
	if err != nil {
		return nil, err
	}
	if p == nil {
		return nil, fmt.Errorf("the party %s of connection %s is gone", conn.PartyRef, conn.Id)
	}
	err = s.Tx.RunInTx(ctx, func(ctx context.Context) error {
		closed, err := s.update(ctx, conn, func(c *store.OcpiConnection) error {
			switch {
			case onlyRegistered && !registered(c):
				return wrongState("the connection is not registered")
			case c.Status == store.OcpiConnectionStatusClosed:
				return errUnchanged
			}
			c.Status, c.InboundTokenHash, c.PreviousInboundTokenHash, c.OutboundToken = store.OcpiConnectionStatusClosed, nil, nil, nil
			if lastError != nil {
				c.LastError = lastError
			}
			return nil
		}, func(c *store.OcpiConnection) []events.Event {
			return []events.Event{s.event(c, events.TypeOcpiConnectionClosed, events.OcpiConnectionClosedData{
				ConnectionId: c.Id, PartyRef: c.PartyRef, PartyCode: p.Code(), PeerName: c.Name, By: by,
			})}
		})
		if err != nil {
			return err
		}
		conn = closed
		// a new registration pulls them again
		if _, err := s.Tokens.DeleteOcpiTokens(ctx, conn.Id); err != nil {
			return err
		}
		if _, err := s.Pushes.DeleteOcpiPushes(ctx, conn.Id, droppedOnClose); err != nil {
			return err
		}
		_, err = s.Pushes.FailOcpiPushes(ctx, conn.Id, failedOnClose, "connection closed by "+by)
		return err
	})
	if err != nil {
		return nil, err
	}
	return conn, nil
}

// markRegistered sets the fields of a connection that has just been registered.
func (s *Service) markRegistered(c *store.OcpiConnection) {
	now := s.Clock.Now()
	c.RegisteredAt, c.LastError = &now, nil
}

func (s *Service) established(c *store.OcpiConnection, p *store.OcpiTenantParty, reason string) events.Event {
	roles := make([]events.OcpiPeerRoleData, len(c.PeerRoles))
	for i, r := range c.PeerRoles {
		roles[i] = events.OcpiPeerRoleData{Role: r.Role, CountryCode: r.CountryCode, PartyId: r.PartyId}
	}
	return s.event(c, events.TypeOcpiConnectionEstablished, events.OcpiConnectionEstablishedData{
		ConnectionId: c.Id, PartyRef: c.PartyRef, PartyCode: p.Code(), PeerName: c.Name, Kind: string(c.Kind),
		Purpose: string(c.Purpose), Version: c.Version, PeerRoles: roles, InitiatedBy: string(c.InitiatedBy), Reason: reason,
	})
}

func (s *Service) event(c *store.OcpiConnection, eventType string, data any) events.Event {
	return events.Event{Type: eventType, OrgId: c.OrgId, ResourceType: events.ResourceOcpiConnection, ResourceId: c.Id, Data: data}
}

func (s *Service) outboundToken(conn *store.OcpiConnection) (string, error) {
	if conn.OutboundToken == nil {
		return "", errors.New("the connection has no token for the peer")
	}
	return s.Sealer.Open(*conn.OutboundToken)
}

func (s *Service) handshakeTimeout() time.Duration {
	return cmp.Or(s.Config.HandshakeTimeout, DefaultHandshakeTimeout)
}

// checkURL checks a URL of a peer that the manager is to call: as the client does, and
// for an internal peer the host must end with InternalHostSuffix (and there must be one).
func (s *Service) checkURL(kind store.OcpiConnectionKind, raw string) error {
	u, err := s.Peer.CheckURL(raw)
	if err != nil {
		return err
	}
	suffix := strings.ToLower(s.Config.InternalHostSuffix)
	if kind == store.OcpiConnectionKindInternal && (suffix == "" || !strings.HasSuffix(strings.ToLower(u.Hostname()), suffix)) {
		return fmt.Errorf("%w: the host of an internal peer must end with %q", peer.ErrInvalidPeerURL, s.Config.InternalHostSuffix)
	}
	return nil
}

// peerRoles checks the credentials that a peer sends (2001 Error) and returns its roles
// with upper-case codes: a token of 1 to 64 printable characters, a URL that the
// manager calls, and roles with a role, a country code, a party id and a business name;
// an EMSP role, or a HUB role on a hub connection and only there.
func (s *Service) peerRoles(kind store.OcpiConnectionKind, creds v221.Credentials) ([]store.OcpiPeerRole, *Error) {
	if !validToken(creds.Token) {
		return nil, badRequest(fmt.Sprintf("token must have 1 to %d printable ASCII characters", maxTokenLength))
	}
	if err := s.checkURL(kind, creds.Url); err != nil {
		return nil, badRequest("url: " + err.Error())
	}
	if len(creds.Roles) == 0 {
		return nil, badRequest("roles: at least one role is needed")
	}
	var emsp, hub bool
	roles := make([]store.OcpiPeerRole, len(creds.Roles))
	for i, r := range creds.Roles {
		cc, pid := strings.ToUpper(r.CountryCode), strings.ToUpper(r.PartyId)
		name := strings.TrimSpace(r.BusinessDetails.Name)
		if r.Role == "" || !countryCodePattern.MatchString(cc) || !partyIdPattern.MatchString(pid) || name == "" {
			return nil, badRequest(fmt.Sprintf("roles[%d]: a role needs role, country_code (2 letters), party_id (3 letters or digits) and business_details.name", i))
		}
		emsp, hub = emsp || r.Role == v221.RoleEMSP, hub || r.Role == v221.RoleHUB
		details := &store.OcpiBusinessDetails{Name: name}
		if r.BusinessDetails.Website != "" {
			details.Website = &r.BusinessDetails.Website
		}
		if r.BusinessDetails.Logo != nil && r.BusinessDetails.Logo.Url != "" {
			details.LogoUrl = &r.BusinessDetails.Logo.Url
		}
		roles[i] = store.OcpiPeerRole{Role: string(r.Role), CountryCode: cc, PartyId: pid, BusinessDetails: details}
	}
	switch {
	case kind == store.OcpiConnectionKindHub && !hub:
		return nil, badRequest("roles: a hub connection needs the role HUB")
	case kind != store.OcpiConnectionKindHub && hub:
		return nil, badRequest("roles: the role HUB needs a hub connection")
	case kind != store.OcpiConnectionKindHub && !emsp:
		return nil, badRequest("roles: the role EMSP is needed")
	}
	return roles, nil
}

// updateRoles is update for a change that stores roles that the peer sent: it checks them
// (checkRoles) and writes the change in one transaction, one at a time for a party, so
// that two peers cannot take the same codes at once.
func (s *Service) updateRoles(ctx context.Context, conn *store.OcpiConnection, roles []store.OcpiPeerRole,
	change func(*store.OcpiConnection) error, eventsOf func(*store.OcpiConnection) []events.Event) (updated *store.OcpiConnection, err error) {
	err = s.Tx.RunInTx(ctx, func(ctx context.Context) error {
		if err := s.Parties.LockOcpiTenantParty(ctx, conn.PartyRef); err != nil {
			return err
		}
		if err := s.checkRoles(ctx, conn, roles); err != nil {
			return err
		}
		updated, err = s.update(ctx, conn, change, eventsOf)
		return err
	})
	if err != nil {
		return nil, err
	}
	return updated, nil
}

// checkRoles refuses with errRoleTaken the roles of a direct peer that have the codes of
// another direct or internal peer of the party: the sessions, CDRs, tokens and commands
// of an eMSP belong to its codes, whatever the connection. The codes of a closed
// connection are free for a new registration (the operator gave its token out, so that
// an eMSP can come back), not for a registered peer, which keeps the codes that it has. An
// internal peer is one of the platform, and a hub speaks for the parties of its list.
func (s *Service) checkRoles(ctx context.Context, conn *store.OcpiConnection, roles []store.OcpiPeerRole) error {
	if conn.Kind != store.OcpiConnectionKindDirect {
		return nil
	}
	others, err := s.Connections.ListOcpiConnections(ctx, store.OcpiConnectionFilter{OrgId: conn.OrgId, PartyRef: &conn.PartyRef})
	if err != nil {
		return err
	}
	had := func(role store.OcpiPeerRole) bool {
		return registered(conn) && conn.HasPeerParty(role.CountryCode, role.PartyId)
	}
	for _, other := range others {
		if other.Id == conn.Id || other.Kind == store.OcpiConnectionKindHub {
			continue
		}
		for _, role := range roles {
			if !other.HasPeerParty(role.CountryCode, role.PartyId) || had(role) {
				continue
			}
			if other.Status != store.OcpiConnectionStatusClosed || registered(conn) {
				return fmt.Errorf("%w: %s*%s", errRoleTaken, role.CountryCode, role.PartyId)
			}
		}
	}
	return nil
}

// discovered is what the versions and the version details of a peer say.
type discovered struct {
	versionsURL, versionURL string
	endpoints               []store.OcpiPeerEndpoint
	roles                   []store.OcpiPeerRole // nil keeps those of the connection
}

func discoveredOf(conn *store.OcpiConnection) *discovered {
	return &discovered{versionsURL: conn.PeerVersionsUrl, versionURL: conn.PeerVersionUrl, endpoints: conn.PeerEndpoints}
}

func (d *discovered) apply(c *store.OcpiConnection) {
	c.Version, c.PeerVersionsUrl, c.PeerVersionUrl, c.PeerEndpoints = v221.Version221, d.versionsURL, d.versionURL, d.endpoints
	if d.roles != nil {
		c.PeerRoles = d.roles
	}
}

// credentialsURL is the credentials endpoint of the peer in any role.
func (d *discovered) credentialsURL() (string, bool) {
	for _, e := range d.endpoints {
		if e.Identifier == string(v221.ModuleCredentials) {
			return e.Url, true
		}
	}
	return "", false
}

// discover reads the versions of a peer and the endpoints of its OCPI 2.2.1 with its
// token: 3001 when they cannot be read, 3002 without 2.2.1, 3003 without a credentials
// endpoint. Every URL of an internal peer must be one of the platform.
func (s *Service) discover(ctx context.Context, kind store.OcpiConnectionKind, versionsURL, token string) (*discovered, *Error) {
	versions, err := s.Peer.FetchVersions(ctx, versionsURL, token)
	if err != nil {
		return nil, peerFailed(v221.StatusUnableToUseClient, "the versions of the peer cannot be read: "+err.Error())
	}
	version, ok := peer.SelectVersion(versions, v221.Version221)
	if !ok {
		return nil, peerFailed(v221.StatusUnsupportedVersion, "the peer offers no OCPI 2.2.1")
	}
	if err := s.checkURL(kind, version.Url); err != nil {
		return nil, peerFailed(v221.StatusUnableToUseClient, "the URL of OCPI 2.2.1 of the peer: "+err.Error())
	}
	detail, err := s.Peer.FetchVersionDetails(ctx, version.Url, token)
	if err != nil {
		return nil, peerFailed(v221.StatusUnableToUseClient, "the endpoints of the peer cannot be read: "+err.Error())
	}
	found := &discovered{versionsURL: versionsURL, versionURL: version.Url, endpoints: make([]store.OcpiPeerEndpoint, len(detail.Endpoints))}
	for i, e := range detail.Endpoints {
		if kind == store.OcpiConnectionKindInternal {
			if err := s.checkURL(kind, e.Url); err != nil {
				return nil, peerFailed(v221.StatusUnableToUseClient, fmt.Sprintf("the endpoint %s of the peer: %v", e.Identifier, err))
			}
		}
		found.endpoints[i] = store.OcpiPeerEndpoint{Identifier: string(e.Identifier), Role: string(e.Role), Url: e.Url}
	}
	if _, ok := found.credentialsURL(); !ok {
		return nil, peerFailed(v221.StatusNoMatchingEndpoints, "the peer has no credentials endpoint")
	}
	return found, nil
}

// registered reports whether the peer holds a token of the connection: connected or
// suspended.
func registered(c *store.OcpiConnection) bool {
	return c.Status == store.OcpiConnectionStatusConnected || c.Status == store.OcpiConnectionStatusSuspended
}

func validToken(token string) bool {
	if token == "" || len(token) > maxTokenLength {
		return false
	}
	for i := 0; i < len(token); i++ {
		if token[i] < 0x20 || token[i] > 0x7e {
			return false
		}
	}
	return true
}

func validName(name string) bool {
	return name != "" && len([]rune(name)) <= maxNameLength
}
