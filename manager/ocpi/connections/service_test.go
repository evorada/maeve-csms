// SPDX-License-Identifier: Apache-2.0

package connections_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/exp/slog"
	clockTest "k8s.io/utils/clock/testing"

	"github.com/thoughtworks/maeve-csms/manager/events"
	"github.com/thoughtworks/maeve-csms/manager/events/eventstest"
	"github.com/thoughtworks/maeve-csms/manager/ocpi/connections"
	"github.com/thoughtworks/maeve-csms/manager/ocpi/cpo"
	"github.com/thoughtworks/maeve-csms/manager/ocpi/internal/ocpitest"
	"github.com/thoughtworks/maeve-csms/manager/ocpi/peer"
	"github.com/thoughtworks/maeve-csms/manager/ocpi/v221"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/store/inmemory"
)

const (
	testOrg      = "0193b2c4-0000-7000-8000-000000000001"
	testOtherOrg = "0193b2c4-0000-7000-8000-000000000002"
	testTemplate = "http://{slug}.ocpi.example.com"
	testSuffix   = ".internal.example.com"
	ourVersions  = "http://acme.ocpi.example.com/DEACM/cpo/versions"
	ourCreds     = "http://acme.ocpi.example.com/DEACM/cpo/2.2.1/credentials"
)

var testNow = time.Date(2026, 12, 22, 9, 0, 0, 0, time.UTC)

// env is the service with the inbound server of the manager (reached through client) and
// a fake eMSP. Tenant acme has the active party DE*ACM, the internal identity XX*INT and
// the draft party DE*DRF.
type env struct {
	store  *inmemory.Store
	svc    *connections.Service
	client *http.Client
	emsp   *ocpitest.FakeEMSP
	events *eventstest.Fixture

	mu    sync.Mutex
	hooks []string // ids of the connections that the hook ran for
}

func newEnv(t *testing.T) *env {
	t.Helper()
	ctx := context.Background()
	clk := clockTest.NewFakePassiveClock(testNow)
	s := inmemory.NewStore(clk)
	for _, tenant := range []*store.Tenant{{
		OrgId: testOrg, Path: store.OrgPathLabel(testOrg), Slug: "acme", OrgKey: "acme01", Hostnames: []string{"acme.ocpi.example.com"},
		Parties: []store.TenantParty{
			{Id: "party-a", Role: "CPO", CountryCode: "de", PartyId: "acm", Name: "Acme Charging",
				Website: "https://acme.example.com", LogoUrl: "https://acme.example.com/logo.PNG"},
			{Id: "party-x", Role: "CPO", CountryCode: "XX", PartyId: "INT"},
			{Id: "party-d", Role: "CPO", CountryCode: "DE", PartyId: "DRF", Status: "draft"},
		},
	}, {
		OrgId: testOtherOrg, Path: store.OrgPathLabel(testOtherOrg), Slug: "other", OrgKey: "other1", Hostnames: []string{"other.ocpi.example.com"},
		Parties: []store.TenantParty{{Id: "party-o", Role: "CPO", CountryCode: "DE", PartyId: "OTH"}},
	}} {
		require.NoError(t, s.PutTenant(ctx, tenant))
		require.NoError(t, cpo.SyncTenantParties(ctx, s, tenant))
	}

	sealer, err := peer.NewTokenSealer(map[string][]byte{"k1": bytes.Repeat([]byte{7}, peer.TokenKeySize)}, "k1")
	require.NoError(t, err)
	client, err := peer.NewClient(peer.ClientConfig{AllowHTTP: true, Timeout: 5 * time.Second, MaxResponseBytes: 1 << 20}, sealer)
	require.NoError(t, err)
	fx := eventstest.New(s, testOrg, clk)
	e := &env{store: s, events: fx, emsp: ocpitest.NewFakeEMSP()}
	e.svc = &connections.Service{
		Tenants: s, Parties: s, Connections: s, Pushes: s, Tokens: s, Tx: fx.Tx, Events: fx.Events.Emitter.(*events.OutboxEmitter),
		Peer: client, Sealer: sealer, Clock: clk,
		Config: connections.Config{PublicURLTemplate: testTemplate, InternalHostSuffix: testSuffix, HandshakeTimeout: 5 * time.Second},
		OnConnected: []connections.ConnectedHook{{Module: "tokens", Direction: store.OcpiSyncPull, Run: func(ctx context.Context, c *store.OcpiConnection) error {
			assert.True(t, store.PrimaryReads(ctx), "a replica may not have the new connection yet")
			e.mu.Lock()
			defer e.mu.Unlock()
			e.hooks = append(e.hooks, c.Id)
			return nil
		}}},
	}
	server := httptest.NewServer(cpo.NewServer(cpo.Deps{
		Tenants: s, Parties: s, Connections: s, Credentials: e.svc, Clock: clk,
		Config: cpo.Config{PublicURLTemplate: testTemplate, MaxRequestBytes: 64 << 10, DefaultLimit: 10, MaxLimit: 20, TokenALifetime: 720 * time.Hour},
	}).Handler())
	e.client = ocpitest.ClientTo(server)
	t.Cleanup(func() {
		e.svc.Wait()
		server.Close()
		e.emsp.Close()
	})
	return e
}

func (e *env) hooksRan() []string {
	e.svc.Wait()
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]string(nil), e.hooks...)
}

func (e *env) create(t *testing.T) (*store.OcpiConnection, string) {
	t.Helper()
	conn, tokenA, versionsURL, err := e.svc.Create(context.Background(), connections.CreateInput{
		OrgId: testOrg, PartyRef: "party-a", Name: "Fake eMSP", Kind: store.OcpiConnectionKindDirect,
	})
	require.NoError(t, err)
	require.Equal(t, ourVersions, versionsURL)
	return conn, tokenA
}

// connected is a connection that the fake registered with token A.
func (e *env) connected(t *testing.T) *store.OcpiConnection {
	t.Helper()
	conn, tokenA := e.create(t)
	answer, err := e.emsp.Register(context.Background(), e.client, ourVersions, tokenA)
	require.NoError(t, err)
	require.Equal(t, v221.StatusSuccess, answer.StatusCode, answer.StatusMessage)
	return e.get(t, conn.Id)
}

func (e *env) get(t *testing.T, id string) *store.OcpiConnection {
	t.Helper()
	conn, err := e.store.GetOcpiConnection(context.Background(), id)
	require.NoError(t, err)
	require.NotNil(t, conn)
	return conn
}

func (e *env) call(t *testing.T, method, url, token string, body any) *ocpitest.Answer {
	t.Helper()
	answer, err := ocpitest.Call(context.Background(), e.client, method, url, token, body)
	require.NoError(t, err)
	return answer
}

func (e *env) outbound(t *testing.T, conn *store.OcpiConnection) string {
	t.Helper()
	require.NotNil(t, conn.OutboundToken)
	token, err := e.svc.Sealer.Open(*conn.OutboundToken)
	require.NoError(t, err)
	return token
}

func asError(t *testing.T, err error) *connections.Error {
	t.Helper()
	var refused *connections.Error
	require.True(t, errors.As(err, &refused), "a connections.Error: %v", err)
	return refused
}

func TestPeerRegistersWithToken(t *testing.T) {
	e := newEnv(t)
	conn, tokenA := e.create(t)
	assert.Equal(t, store.OcpiConnectionStatusPending, conn.Status)
	assert.Equal(t, store.OcpiConnectionInitiatorPeer, conn.InitiatedBy)
	assert.Equal(t, peer.HashToken(tokenA), conn.InboundTokenHash, "token A is stored as its hash")

	answer, err := e.emsp.Register(context.Background(), e.client, ourVersions, tokenA)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, answer.HTTPStatus)
	require.Equal(t, v221.StatusSuccess, answer.StatusCode, answer.StatusMessage)
	var ours v221.Credentials
	require.NoError(t, answer.Decode(&ours))
	tokenC := ours.Token
	assert.NotEqual(t, tokenA, tokenC)
	assert.Equal(t, v221.Credentials{Token: tokenC, Url: ourVersions, Roles: []v221.CredentialsRole{{
		Role: v221.RoleCPO, CountryCode: "DE", PartyId: "ACM",
		BusinessDetails: v221.BusinessDetails{Name: "Acme Charging", Website: "https://acme.example.com",
			Logo: &v221.Image{Url: "https://acme.example.com/logo.PNG", Category: "OPERATOR", Type: "png"}},
	}}}, ours)
	assert.Empty(t, answer.Header.Get("OCPI-from-country-code"), "a configuration module has no routing headers")

	conn = e.get(t, conn.Id)
	assert.Equal(t, store.OcpiConnectionStatusConnected, conn.Status)
	assert.Equal(t, v221.Version221, conn.Version)
	assert.Equal(t, e.emsp.VersionsURL(), conn.PeerVersionsUrl)
	assert.Equal(t, e.emsp.VersionURL(), conn.PeerVersionUrl)
	assert.Len(t, conn.PeerEndpoints, 8)
	require.Len(t, conn.PeerRoles, 1)
	assert.Equal(t, "NL", conn.PeerRoles[0].CountryCode)
	assert.Equal(t, "Fake eMSP", conn.PeerRoles[0].BusinessDetails.Name)
	assert.Equal(t, testNow, *conn.RegisteredAt)

	assert.Equal(t, http.StatusUnauthorized, e.call(t, http.MethodGet, ourVersions, tokenA, nil).HTTPStatus, "token A is gone")
	assert.Equal(t, http.StatusOK, e.call(t, http.MethodGet, ourVersions, tokenC, nil).HTTPStatus, "token C works")
	assert.Equal(t, http.StatusUnauthorized,
		e.call(t, http.MethodGet, "http://acme.ocpi.example.com/XXINT/cpo/versions", tokenC, nil).HTTPStatus, "on its party only")

	// the manager calls the peer with its token B
	tokenB := e.outbound(t, conn)
	assert.True(t, e.emsp.Accepts(tokenB))
	_, err = e.svc.Peer.Do(context.Background(), peer.Request{Connection: conn, Module: v221.ModuleVersions, Method: http.MethodGet, URL: e.emsp.VersionsURL()})
	require.NoError(t, err)
	calls := e.emsp.RequestsTo(http.MethodGet, "/versions")
	assert.Equal(t, tokenB, calls[len(calls)-1].Token)

	evs := e.events.Take(t)
	require.Equal(t, []string{events.TypeOcpiConnectionEstablished}, eventstest.Types(evs))
	assert.Equal(t, "cpms.ocpi.connection.established."+testOrg, events.Subject("cpms", evs[0]))
	data := eventstest.Data[events.OcpiConnectionEstablishedData](t, evs[0])
	assert.Equal(t, events.OcpiConnectionEstablishedData{
		ConnectionId: conn.Id, PartyRef: "party-a", PartyCode: "DEACM", PeerName: "Fake eMSP", Kind: "direct", Purpose: "roaming",
		Version: "2.2.1", PeerRoles: []events.OcpiPeerRoleData{{Role: "EMSP", CountryCode: "NL", PartyId: "EMS"}},
		InitiatedBy: "peer", Reason: events.OcpiConnectionRegistered,
	}, data)

	assert.Equal(t, []string{conn.Id}, e.hooksRan(), "the hooks run after the answer")

	t.Run("GET returns our credentials with the token presented", func(t *testing.T) {
		answer := e.call(t, http.MethodGet, ourCreds, tokenC, nil)
		require.Equal(t, v221.StatusSuccess, answer.StatusCode)
		var got v221.Credentials
		require.NoError(t, answer.Decode(&got))
		assert.Equal(t, ours, got)
	})

	t.Run("a second POST is 405", func(t *testing.T) {
		answer, err := e.emsp.SendCredentials(context.Background(), e.client, http.MethodPost, ourCreds, tokenC)
		require.NoError(t, err)
		assert.Equal(t, http.StatusMethodNotAllowed, answer.HTTPStatus)
		assert.Equal(t, v221.StatusClientError, answer.StatusCode)
		assert.Equal(t, store.OcpiConnectionStatusConnected, e.get(t, conn.Id).Status)
	})
}

func TestPendingConnectionRefusesPutAndDelete(t *testing.T) {
	e := newEnv(t)
	_, tokenA := e.create(t)
	answer, err := e.emsp.SendCredentials(context.Background(), e.client, http.MethodPut, ourCreds, tokenA)
	require.NoError(t, err)
	assert.Equal(t, http.StatusMethodNotAllowed, answer.HTTPStatus)
	answer = e.call(t, http.MethodDelete, ourCreds, tokenA, nil)
	assert.Equal(t, http.StatusMethodNotAllowed, answer.HTTPStatus)
	assert.Equal(t, v221.StatusClientError, answer.StatusCode)
	assert.Equal(t, http.StatusOK, e.call(t, http.MethodGet, ourVersions, tokenA, nil).HTTPStatus, "token A still works")
}

func TestPeerRegistrationRefused(t *testing.T) {
	for _, c := range []struct {
		name   string
		setup  func(f *ocpitest.FakeEMSP)
		status int
		code   int
	}{
		{"versions that cannot be read are 3001", func(f *ocpitest.FakeEMSP) {
			f.Script(http.MethodGet, "/versions", ocpitest.Scripted{HTTPStatus: http.StatusServiceUnavailable, StatusCode: 3000})
		}, http.StatusOK, v221.StatusUnableToUseClient},
		{"only 2.1.1 is 3002", func(f *ocpitest.FakeEMSP) {
			f.Versions = []v221.Version{{Version: "2.1.1", Url: f.Server.URL + "/ocpi/2.1.1"}}
		}, http.StatusOK, v221.StatusUnsupportedVersion},
		{"no credentials endpoint is 3003", func(f *ocpitest.FakeEMSP) {
			f.Endpoints = []v221.Endpoint{{Identifier: v221.ModuleLocations, Role: v221.InterfaceRoleReceiver, Url: f.ModuleURL(v221.ModuleLocations)}}
		}, http.StatusOK, v221.StatusNoMatchingEndpoints},
		{"roles without EMSP are 2001", func(f *ocpitest.FakeEMSP) {
			f.Roles = []v221.CredentialsRole{{Role: v221.RoleCPO, CountryCode: "NL", PartyId: "CPO", BusinessDetails: v221.BusinessDetails{Name: "A CPO"}}}
		}, http.StatusOK, v221.StatusInvalidParameters},
		{"a HUB role on a direct connection is 2001", func(f *ocpitest.FakeEMSP) {
			f.Roles = []v221.CredentialsRole{
				{Role: v221.RoleEMSP, CountryCode: "NL", PartyId: "EMS", BusinessDetails: v221.BusinessDetails{Name: "eMSP"}},
				{Role: v221.RoleHUB, CountryCode: "DE", PartyId: "HUB", BusinessDetails: v221.BusinessDetails{Name: "Hub"}},
			}
		}, http.StatusOK, v221.StatusInvalidParameters},
		{"a role without a business name is 2001", func(f *ocpitest.FakeEMSP) {
			f.Roles = []v221.CredentialsRole{{Role: v221.RoleEMSP, CountryCode: "NL", PartyId: "EMS"}}
		}, http.StatusOK, v221.StatusInvalidParameters},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := newEnv(t)
			c.setup(e.emsp)
			conn, tokenA := e.create(t)
			answer, err := e.emsp.SendCredentials(context.Background(), e.client, http.MethodPost, ourCreds, tokenA)
			require.NoError(t, err)
			assert.Equal(t, c.status, answer.HTTPStatus, answer.StatusMessage)
			assert.Equal(t, c.code, answer.StatusCode, answer.StatusMessage)
			after := e.get(t, conn.Id)
			assert.Equal(t, store.OcpiConnectionStatusPending, after.Status, "the connection stays pending")
			assert.Equal(t, conn.InboundTokenHash, after.InboundTokenHash)
			assert.Nil(t, after.LastError)
			assert.Empty(t, e.events.Take(t))
			assert.Empty(t, e.hooksRan())
		})
	}
}

func TestPeerUpdatesItsCredentials(t *testing.T) {
	e := newEnv(t)
	conn := e.connected(t)
	tokenB, tokenC := e.outbound(t, conn), e.emsp.OurToken()
	e.events.Take(t)

	answer, err := e.emsp.SendCredentials(context.Background(), e.client, http.MethodPut, ourCreds, tokenC)
	require.NoError(t, err)
	require.Equal(t, v221.StatusSuccess, answer.StatusCode, answer.StatusMessage)
	tokenC2 := e.emsp.OurToken()
	assert.NotEqual(t, tokenC, tokenC2)
	assert.Equal(t, http.StatusUnauthorized, e.call(t, http.MethodGet, ourVersions, tokenC, nil).HTTPStatus)
	assert.Equal(t, http.StatusOK, e.call(t, http.MethodGet, ourVersions, tokenC2, nil).HTTPStatus)
	conn = e.get(t, conn.Id)
	tokenB2 := e.outbound(t, conn)
	assert.NotEqual(t, tokenB, tokenB2)
	assert.True(t, e.emsp.Accepts(tokenB2))
	evs := e.events.Take(t)
	require.Len(t, evs, 1)
	assert.Equal(t, events.OcpiConnectionUpdated, eventstest.Data[events.OcpiConnectionEstablishedData](t, evs[0]).Reason)

	t.Run("a failed PUT keeps the old tokens", func(t *testing.T) {
		e.emsp.Script(http.MethodGet, "/versions", ocpitest.Scripted{HTTPStatus: http.StatusInternalServerError, StatusCode: 3000, Times: 1})
		answer, err := e.emsp.SendCredentials(context.Background(), e.client, http.MethodPut, ourCreds, tokenC2)
		require.NoError(t, err)
		assert.Equal(t, v221.StatusUnableToUseClient, answer.StatusCode)
		assert.Equal(t, http.StatusOK, answer.HTTPStatus)
		assert.Equal(t, http.StatusOK, e.call(t, http.MethodGet, ourVersions, tokenC2, nil).HTTPStatus)
		after := e.get(t, conn.Id)
		assert.Equal(t, conn.OutboundToken, after.OutboundToken)
		assert.Equal(t, conn.UpdatedAt, after.UpdatedAt, "nothing changed")
		assert.Empty(t, e.events.Take(t))
	})
}

func TestPeerClosesTheConnection(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	conn := e.connected(t)
	e.events.Take(t)
	for _, module := range []string{"locations", "sessions", "tariffs", "commands", "cdrs"} {
		require.NoError(t, e.store.EnqueueOcpiPush(ctx, &store.OcpiPushItem{ConnectionId: conn.Id, Module: module, ObjectKey: "K1", Operation: store.OcpiPushPut}))
	}
	_, err := e.store.UpsertOcpiToken(ctx, &store.OcpiToken{OrgId: conn.OrgId, PartyRef: conn.PartyRef, ConnectionId: conn.Id,
		CountryCode: "NL", PartyId: "EMS", Uid: "UID-1", Type: "RFID", ContractId: "C1", Issuer: "Issuer", Valid: true,
		Whitelist: "ALWAYS", LastUpdated: time.Now()})
	require.NoError(t, err)
	tokenC := e.emsp.OurToken()

	answer := e.call(t, http.MethodDelete, ourCreds, tokenC, nil)
	require.Equal(t, http.StatusOK, answer.HTTPStatus)
	require.Equal(t, v221.StatusSuccess, answer.StatusCode)

	conn = e.get(t, conn.Id)
	assert.Equal(t, store.OcpiConnectionStatusClosed, conn.Status)
	assert.Nil(t, conn.InboundTokenHash)
	assert.Nil(t, conn.OutboundToken)
	pushes, err := e.store.ListOcpiPushes(ctx, conn.Id, "", 0)
	require.NoError(t, err)
	require.Len(t, pushes, 1, "only the CDR is kept")
	assert.Equal(t, "cdrs", pushes[0].Module)
	assert.Equal(t, store.OcpiPushFailed, pushes[0].Status)
	assert.Equal(t, "connection closed by peer", *pushes[0].LastError)
	_, tokens, err := e.store.ListOcpiTokens(ctx, conn.Id, 0, 0)
	require.NoError(t, err)
	assert.Zero(t, tokens, "the tokens of the peer authorize nobody anymore")

	evs := e.events.Take(t)
	require.Equal(t, []string{events.TypeOcpiConnectionClosed}, eventstest.Types(evs))
	assert.Equal(t, events.OcpiConnectionClosedData{ConnectionId: conn.Id, PartyRef: "party-a", PartyCode: "DEACM", PeerName: "Fake eMSP", By: "peer"},
		eventstest.Data[events.OcpiConnectionClosedData](t, evs[0]))
	assert.Equal(t, http.StatusUnauthorized, e.call(t, http.MethodDelete, ourCreds, tokenC, nil).HTTPStatus, "token C is gone")
}

func TestRegisterWithPeer(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	e.emsp.CheckOurVersions = e.client // the peer reads our versions with token B before it answers
	tokenA := e.emsp.IssueTokenA()

	conn, err := e.svc.Register(ctx, connections.RegisterInput{
		CreateInput:     connections.CreateInput{OrgId: testOrg, PartyRef: "party-a", Name: " Fake eMSP ", Kind: store.OcpiConnectionKindDirect},
		PeerVersionsURL: e.emsp.VersionsURL(), PeerToken: tokenA,
	})
	require.NoError(t, err)
	assert.Equal(t, store.OcpiConnectionStatusConnected, conn.Status)
	assert.Equal(t, store.OcpiConnectionInitiatorUs, conn.InitiatedBy)
	assert.Equal(t, "Fake eMSP", conn.Name)
	assert.Len(t, conn.PeerEndpoints, 8)

	tokenC := e.outbound(t, e.get(t, conn.Id))
	assert.NotEqual(t, tokenA, tokenC)
	assert.True(t, e.emsp.Accepts(tokenC), "token C of the peer is sealed")
	assert.False(t, e.emsp.Accepts(tokenA))
	for _, r := range e.emsp.RequestsTo(http.MethodPost, "/2.2.1/credentials") {
		assert.Equal(t, tokenA, r.Token, "the POST goes with token A")
	}
	tokenB := e.emsp.OurToken()
	assert.Equal(t, ourVersions, e.emsp.Ours().Url)
	assert.Equal(t, http.StatusOK, e.call(t, http.MethodGet, ourVersions, tokenB, nil).HTTPStatus, "token B works inbound")

	evs := e.events.Take(t)
	require.Equal(t, []string{events.TypeOcpiConnectionEstablished}, eventstest.Types(evs))
	data := eventstest.Data[events.OcpiConnectionEstablishedData](t, evs[0])
	assert.Equal(t, "us", data.InitiatedBy)
	assert.Equal(t, events.OcpiConnectionRegistered, data.Reason)
	assert.Equal(t, []string{conn.Id}, e.hooksRan())
}

func TestRegisterReadsTheNewVersionsURLWithTokenC(t *testing.T) {
	e := newEnv(t)
	e.emsp.AnswerURL = e.emsp.VersionsURL() + "?v=2"
	conn, err := e.svc.Register(context.Background(), connections.RegisterInput{
		CreateInput:     connections.CreateInput{OrgId: testOrg, PartyRef: "party-a", Name: "Fake eMSP", Kind: store.OcpiConnectionKindDirect},
		PeerVersionsURL: e.emsp.VersionsURL(), PeerToken: e.emsp.IssueTokenA(),
	})
	require.NoError(t, err)
	assert.Equal(t, e.emsp.AnswerURL, conn.PeerVersionsUrl)
	calls := e.emsp.RequestsTo(http.MethodGet, "/versions")
	last := calls[len(calls)-1]
	assert.Equal(t, "v=2", last.Query)
	assert.Equal(t, e.outbound(t, e.get(t, conn.Id)), last.Token)
}

func TestRegisterFails(t *testing.T) {
	e := newEnv(t)
	var logs syncBuffer
	restore := captureLogs(&logs)
	defer restore()
	e.emsp.Script(http.MethodPost, "/2.2.1/credentials", ocpitest.Scripted{StatusCode: v221.StatusInvalidParameters, StatusMessage: "peer-message"})
	tokenA := e.emsp.IssueTokenA()

	conn, err := e.svc.Register(context.Background(), connections.RegisterInput{
		CreateInput:     connections.CreateInput{OrgId: testOrg, PartyRef: "party-a", Name: "Fake eMSP", Kind: store.OcpiConnectionKindDirect},
		PeerVersionsURL: e.emsp.VersionsURL(), PeerToken: tokenA,
	})
	refused := asError(t, err)
	assert.Equal(t, http.StatusBadGateway, refused.HTTPStatus)
	assert.NotContains(t, refused.Message, "peer-message", "the message of the peer is not kept")
	require.NotNil(t, conn, "the failed connection is returned")
	stored := e.get(t, conn.Id)
	assert.Equal(t, store.OcpiConnectionStatusFailed, stored.Status)
	assert.Nil(t, stored.OutboundToken)
	assert.Nil(t, stored.InboundTokenHash)
	require.NotNil(t, stored.LastError)
	assert.Equal(t, refused.Message, *stored.LastError)

	evs := e.events.Take(t)
	require.Equal(t, []string{events.TypeOcpiConnectionFailed}, eventstest.Types(evs))
	data := eventstest.Data[events.OcpiConnectionFailedData](t, evs[0])
	assert.Equal(t, refused.Message, data.Error)
	assert.Empty(t, e.hooksRan())

	posts := e.emsp.RequestsTo(http.MethodPost, "/2.2.1/credentials")
	require.Len(t, posts, 1)
	var ours v221.Credentials
	require.NoError(t, json.Unmarshal(posts[0].Body, &ours))
	for _, token := range []string{tokenA, ours.Token} {
		require.NotEmpty(t, token)
		assert.NotContains(t, logs.String(), token)
		assert.NotContains(t, string(evs[0].Data), token)
		assert.NotContains(t, *stored.LastError, token)
	}
}

// TestTokensNeverLeak runs every operation, failed ones included, and looks for the
// tokens in the log, the events and the last errors.
func TestTokensNeverLeak(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	var logs syncBuffer
	restore := captureLogs(&logs)
	defer restore()
	var tokens []string
	note := func(ts ...string) {
		for _, token := range ts {
			require.NotEmpty(t, token)
		}
		tokens = append(tokens, ts...)
	}

	conn, tokenA := e.create(t)
	note(tokenA)
	_, err := e.emsp.Register(ctx, e.client, ourVersions, tokenA)
	require.NoError(t, err)
	note(e.emsp.OurToken(), e.outbound(t, e.get(t, conn.Id)))
	// a PUT that fails, then a rotation that fails and one that works
	e.emsp.Script(http.MethodGet, "/versions", ocpitest.Scripted{HTTPStatus: http.StatusBadGateway, Times: 1})
	_, err = e.emsp.SendCredentials(ctx, e.client, http.MethodPut, ourCreds, e.emsp.OurToken())
	require.NoError(t, err)
	e.emsp.Script(http.MethodPut, "/2.2.1/credentials", ocpitest.Scripted{StatusCode: 3000, Times: 1})
	_, err = e.svc.RotateToken(ctx, testOrg, conn.Id)
	asError(t, err)
	_, err = e.svc.RotateToken(ctx, testOrg, conn.Id)
	require.NoError(t, err)
	note(e.emsp.OurToken(), e.outbound(t, e.get(t, conn.Id)))
	// a registration that fails, and an unregistration whose DELETE fails
	peerA := e.emsp.IssueTokenA()
	note(peerA)
	e.emsp.Script(http.MethodPost, "/2.2.1/credentials", ocpitest.Scripted{HTTPStatus: http.StatusInternalServerError, StatusCode: 3000, Times: 1})
	failed, err := e.svc.Register(ctx, connections.RegisterInput{
		CreateInput:     connections.CreateInput{OrgId: testOrg, PartyRef: "party-a", Name: "Second", Kind: store.OcpiConnectionKindDirect},
		PeerVersionsURL: e.emsp.VersionsURL(), PeerToken: peerA,
	})
	asError(t, err)
	e.emsp.Script(http.MethodDelete, "/2.2.1/credentials", ocpitest.Scripted{HTTPStatus: http.StatusInternalServerError, StatusCode: 3000})
	_, err = e.svc.Unregister(ctx, testOrg, conn.Id)
	require.NoError(t, err)
	e.svc.Wait()

	evs := e.events.Take(t)
	assert.Equal(t, []string{"ocpi.connection.established", "ocpi.connection.established", "ocpi.connection.failed", "ocpi.connection.closed"},
		eventstest.Types(evs))
	for _, c := range []*store.OcpiConnection{e.get(t, conn.Id), e.get(t, failed.Id)} {
		require.NotNil(t, c.LastError)
	}
	assert.NotEmpty(t, logs.String())
	for _, token := range tokens {
		assert.NotContains(t, logs.String(), token)
		for _, ev := range evs {
			assert.NotContains(t, string(ev.Data), token)
		}
		for _, c := range []*store.OcpiConnection{e.get(t, conn.Id), e.get(t, failed.Id)} {
			assert.NotContains(t, *c.LastError, token)
		}
	}
}

func TestRotateToken(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	conn := e.connected(t)
	tokenB, tokenC := e.emsp.OurToken(), e.outbound(t, conn)
	e.events.Take(t)

	rotated, err := e.svc.RotateToken(ctx, testOrg, conn.Id)
	require.NoError(t, err)
	tokenB2, tokenC2 := e.emsp.OurToken(), e.outbound(t, rotated)
	assert.NotEqual(t, tokenB, tokenB2)
	assert.NotEqual(t, tokenC, tokenC2)
	assert.Nil(t, rotated.PreviousInboundTokenHash)
	assert.Equal(t, http.StatusUnauthorized, e.call(t, http.MethodGet, ourVersions, tokenB, nil).HTTPStatus, "the old token ends with the rotation")
	assert.Equal(t, http.StatusOK, e.call(t, http.MethodGet, ourVersions, tokenB2, nil).HTTPStatus)
	assert.True(t, e.emsp.Accepts(tokenC2))
	puts := e.emsp.RequestsTo(http.MethodPut, "/2.2.1/credentials")
	require.Len(t, puts, 1)
	assert.Equal(t, tokenC, puts[0].Token, "the PUT goes with the old token")
	evs := e.events.Take(t)
	require.Len(t, evs, 1)
	assert.Equal(t, events.OcpiConnectionUpdated, eventstest.Data[events.OcpiConnectionEstablishedData](t, evs[0]).Reason)

	t.Run("only a connected connection rotates", func(t *testing.T) {
		pending, _ := e.create(t)
		_, err := e.svc.RotateToken(ctx, testOrg, pending.Id)
		assert.Equal(t, http.StatusConflict, asError(t, err).HTTPStatus)
		_, err = e.svc.RotateToken(ctx, testOtherOrg, conn.Id)
		assert.Equal(t, http.StatusNotFound, asError(t, err).HTTPStatus, "a connection of another org")
	})
}

// sentToken is the token of our credentials in the last PUT /credentials that the fake got.
func (e *env) sentToken(t *testing.T) string {
	t.Helper()
	puts := e.emsp.RequestsTo(http.MethodPut, "/2.2.1/credentials")
	require.NotEmpty(t, puts)
	var creds v221.Credentials
	require.NoError(t, json.Unmarshal(puts[len(puts)-1].Body, &creds))
	require.NotEmpty(t, creds.Token)
	return creds.Token
}

// works reports whether the manager takes the token.
func (e *env) works(t *testing.T, token string) bool {
	t.Helper()
	return e.call(t, http.MethodGet, ourVersions, token, nil).HTTPStatus == http.StatusOK
}

// rotateUnanswered rotates the token of the connection while the fake does not answer the
// PUT in time, and returns the new token that was sent.
func (e *env) rotateUnanswered(t *testing.T, conn *store.OcpiConnection) string {
	t.Helper()
	e.svc.Config.HandshakeTimeout = 200 * time.Millisecond
	defer func() { e.svc.Config.HandshakeTimeout = 5 * time.Second }()
	e.emsp.Script(http.MethodPut, "/2.2.1/credentials", ocpitest.Scripted{Delay: 5 * time.Second, Times: 1})
	_, err := e.svc.RotateToken(context.Background(), testOrg, conn.Id)
	require.Equal(t, http.StatusBadGateway, asError(t, err).HTTPStatus)
	return e.sentToken(t)
}

func TestRotateTokenRefusedByThePeer(t *testing.T) {
	for _, c := range []struct {
		name   string
		answer ocpitest.Scripted
	}{
		{"an OCPI error status", ocpitest.Scripted{StatusCode: v221.StatusInvalidParameters, Times: 1}},
		{"HTTP 400", ocpitest.Scripted{HTTPStatus: http.StatusBadRequest, StatusCode: v221.StatusClientError, Times: 1}},
		{"HTTP 401", ocpitest.Scripted{HTTPStatus: http.StatusUnauthorized, StatusCode: v221.StatusClientError, Times: 1}},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := newEnv(t)
			conn := e.connected(t)
			tokenB, tokenC := e.emsp.OurToken(), e.outbound(t, conn)
			e.events.Take(t)
			e.emsp.Script(http.MethodPut, "/2.2.1/credentials", c.answer)

			_, err := e.svc.RotateToken(context.Background(), testOrg, conn.Id)
			assert.Equal(t, http.StatusBadGateway, asError(t, err).HTTPStatus)
			tokenB2 := e.sentToken(t)
			assert.True(t, e.works(t, tokenB), "the old token works again")
			assert.False(t, e.works(t, tokenB2), "the new token was refused")
			after := e.get(t, conn.Id)
			assert.Equal(t, store.OcpiConnectionStatusConnected, after.Status)
			assert.Nil(t, after.PreviousInboundTokenHash)
			assert.Equal(t, tokenC, e.outbound(t, after))
			require.NotNil(t, after.LastError)
			assert.NotContains(t, *after.LastError, "both work")
			assert.Empty(t, e.events.Take(t))
		})
	}
}

func TestRotateTokenWithoutAnAnswerKeepsBothTokens(t *testing.T) {
	for _, c := range []struct {
		name   string
		rotate func(t *testing.T, e *env, conn *store.OcpiConnection) string
	}{
		{"a timeout", func(t *testing.T, e *env, conn *store.OcpiConnection) string { return e.rotateUnanswered(t, conn) }},
		{"HTTP 503", func(t *testing.T, e *env, conn *store.OcpiConnection) string {
			e.emsp.Script(http.MethodPut, "/2.2.1/credentials", ocpitest.Scripted{HTTPStatus: http.StatusServiceUnavailable, StatusCode: 3000, Times: 1})
			_, err := e.svc.RotateToken(context.Background(), testOrg, conn.Id)
			require.Equal(t, http.StatusBadGateway, asError(t, err).HTTPStatus)
			return e.sentToken(t)
		}},
		{"an answer without our new token", func(t *testing.T, e *env, conn *store.OcpiConnection) string {
			e.emsp.Script(http.MethodPut, "/2.2.1/credentials", ocpitest.Scripted{Data: map[string]any{"token": ""}, Times: 1})
			_, err := e.svc.RotateToken(context.Background(), testOrg, conn.Id)
			require.Equal(t, http.StatusBadGateway, asError(t, err).HTTPStatus)
			return e.sentToken(t)
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := newEnv(t)
			conn := e.connected(t)
			tokenB, tokenC := e.emsp.OurToken(), e.outbound(t, conn)
			e.events.Take(t)

			tokenB2 := c.rotate(t, e, conn)
			assert.True(t, e.works(t, tokenB), "the old token")
			assert.True(t, e.works(t, tokenB2), "the new token")
			after := e.get(t, conn.Id)
			assert.Equal(t, store.OcpiConnectionStatusConnected, after.Status)
			assert.Equal(t, peer.HashToken(tokenB2), after.InboundTokenHash)
			assert.Equal(t, peer.HashToken(tokenB), after.PreviousInboundTokenHash)
			assert.Equal(t, tokenC, e.outbound(t, after), "our token for the peer is kept")
			require.NotNil(t, after.LastError)
			assert.Contains(t, *after.LastError, "both work")
			for _, token := range []string{tokenB, tokenB2, tokenC} {
				assert.NotContains(t, *after.LastError, token)
			}
			assert.Empty(t, e.events.Take(t))
		})
	}
}

func TestRotationWindowEnds(t *testing.T) {
	t.Run("a second rotation drops the oldest token", func(t *testing.T) {
		e := newEnv(t)
		conn := e.connected(t)
		tokenB := e.emsp.OurToken()
		tokenB2 := e.rotateUnanswered(t, conn)
		tokenB3 := e.rotateUnanswered(t, conn)
		assert.False(t, e.works(t, tokenB))
		assert.True(t, e.works(t, tokenB2))
		assert.True(t, e.works(t, tokenB3))

		rotated, err := e.svc.RotateToken(context.Background(), testOrg, conn.Id)
		require.NoError(t, err)
		assert.Nil(t, rotated.PreviousInboundTokenHash)
		assert.Nil(t, rotated.LastError)
		assert.False(t, e.works(t, tokenB2))
		assert.False(t, e.works(t, tokenB3))
		assert.True(t, e.works(t, e.emsp.OurToken()))
	})

	t.Run("new credentials of the peer, sent with the old token", func(t *testing.T) {
		e := newEnv(t)
		conn := e.connected(t)
		tokenB := e.emsp.OurToken()
		tokenB2 := e.rotateUnanswered(t, conn)
		answer, err := e.emsp.SendCredentials(context.Background(), e.client, http.MethodPut, ourCreds, tokenB)
		require.NoError(t, err)
		require.Equal(t, v221.StatusSuccess, answer.StatusCode, answer.StatusMessage)
		assert.False(t, e.works(t, tokenB))
		assert.False(t, e.works(t, tokenB2))
		assert.True(t, e.works(t, e.emsp.OurToken()))
		assert.Nil(t, e.get(t, conn.Id).PreviousInboundTokenHash)
	})

	t.Run("the peer closes with the new token", func(t *testing.T) {
		e := newEnv(t)
		conn := e.connected(t)
		tokenB := e.emsp.OurToken()
		tokenB2 := e.rotateUnanswered(t, conn)
		require.Equal(t, http.StatusOK, e.call(t, http.MethodDelete, ourCreds, tokenB2, nil).HTTPStatus)
		after := e.get(t, conn.Id)
		assert.Equal(t, store.OcpiConnectionStatusClosed, after.Status)
		assert.Nil(t, after.InboundTokenHash)
		assert.Nil(t, after.PreviousInboundTokenHash)
		assert.False(t, e.works(t, tokenB))
	})

	t.Run("we close", func(t *testing.T) {
		e := newEnv(t)
		conn := e.connected(t)
		tokenB := e.emsp.OurToken()
		tokenB2 := e.rotateUnanswered(t, conn)
		closed, err := e.svc.Unregister(context.Background(), testOrg, conn.Id)
		require.NoError(t, err)
		assert.Nil(t, closed.InboundTokenHash)
		assert.Nil(t, closed.PreviousInboundTokenHash)
		assert.False(t, e.works(t, tokenB))
		assert.False(t, e.works(t, tokenB2))
	})
}

func TestUnregister(t *testing.T) {
	t.Run("tells the peer and closes", func(t *testing.T) {
		e := newEnv(t)
		conn := e.connected(t)
		tokenC := e.outbound(t, conn)
		e.events.Take(t)
		closed, err := e.svc.Unregister(context.Background(), testOrg, conn.Id)
		require.NoError(t, err)
		assert.Equal(t, store.OcpiConnectionStatusClosed, closed.Status)
		assert.Nil(t, closed.LastError)
		assert.True(t, e.emsp.Deleted())
		deletes := e.emsp.RequestsTo(http.MethodDelete, "/2.2.1/credentials")
		require.Len(t, deletes, 1)
		assert.Equal(t, tokenC, deletes[0].Token)
		evs := e.events.Take(t)
		require.Len(t, evs, 1)
		assert.Equal(t, "us", eventstest.Data[events.OcpiConnectionClosedData](t, evs[0]).By)

		again, err := e.svc.Unregister(context.Background(), testOrg, conn.Id)
		require.NoError(t, err)
		assert.Equal(t, closed.UpdatedAt, again.UpdatedAt, "closing a closed connection changes nothing")
		assert.Empty(t, e.events.Take(t))
	})

	t.Run("a DELETE that fails still closes, with the last error", func(t *testing.T) {
		e := newEnv(t)
		conn := e.connected(t)
		e.emsp.Script(http.MethodDelete, "/2.2.1/credentials", ocpitest.Scripted{HTTPStatus: http.StatusInternalServerError, StatusCode: 3000})
		closed, err := e.svc.Unregister(context.Background(), testOrg, conn.Id)
		require.NoError(t, err)
		assert.Equal(t, store.OcpiConnectionStatusClosed, closed.Status)
		require.NotNil(t, closed.LastError)
		assert.Contains(t, *closed.LastError, "the peer was not told")
	})

	t.Run("a pending connection only closes", func(t *testing.T) {
		e := newEnv(t)
		conn, tokenA := e.create(t)
		closed, err := e.svc.Unregister(context.Background(), testOrg, conn.Id)
		require.NoError(t, err)
		assert.Equal(t, store.OcpiConnectionStatusClosed, closed.Status)
		assert.Empty(t, e.emsp.Requests())
		assert.Equal(t, http.StatusUnauthorized, e.call(t, http.MethodGet, ourVersions, tokenA, nil).HTTPStatus)
	})
}

func TestNewConnectionChecks(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	for _, c := range []struct {
		name   string
		in     connections.CreateInput
		status int
	}{
		{"a direct connection of an internal identity is 409",
			connections.CreateInput{OrgId: testOrg, PartyRef: "party-x", Name: "n", Kind: store.OcpiConnectionKindDirect}, http.StatusConflict},
		{"a hub connection of an internal identity is 409",
			connections.CreateInput{OrgId: testOrg, PartyRef: "party-x", Name: "n", Kind: store.OcpiConnectionKindHub}, http.StatusConflict},
		{"adhoc on a direct connection is 400",
			connections.CreateInput{OrgId: testOrg, PartyRef: "party-a", Name: "n", Kind: store.OcpiConnectionKindDirect, Purpose: store.OcpiConnectionPurposeAdhoc}, http.StatusBadRequest},
		{"an unknown kind is 400", connections.CreateInput{OrgId: testOrg, PartyRef: "party-a", Name: "n", Kind: "other"}, http.StatusBadRequest},
		{"no name is 400", connections.CreateInput{OrgId: testOrg, PartyRef: "party-a", Name: " ", Kind: store.OcpiConnectionKindDirect}, http.StatusBadRequest},
		{"a draft party is 409", connections.CreateInput{OrgId: testOrg, PartyRef: "party-d", Name: "n", Kind: store.OcpiConnectionKindDirect}, http.StatusConflict},
		{"a party of another org is 404", connections.CreateInput{OrgId: testOtherOrg, PartyRef: "party-a", Name: "n", Kind: store.OcpiConnectionKindDirect}, http.StatusNotFound},
		{"an unknown party is 404", connections.CreateInput{OrgId: testOrg, PartyRef: "nope", Name: "n", Kind: store.OcpiConnectionKindDirect}, http.StatusNotFound},
	} {
		t.Run(c.name, func(t *testing.T) {
			_, _, _, err := e.svc.Create(ctx, c.in)
			assert.Equal(t, c.status, asError(t, err).HTTPStatus)
			_, err = e.svc.Register(ctx, connections.RegisterInput{CreateInput: c.in, PeerVersionsURL: e.emsp.VersionsURL(), PeerToken: "t"})
			assert.Equal(t, c.status, asError(t, err).HTTPStatus)
		})
	}

	t.Run("register checks the URL and the token of the peer", func(t *testing.T) {
		in := connections.CreateInput{OrgId: testOrg, PartyRef: "party-a", Name: "n", Kind: store.OcpiConnectionKindDirect}
		_, err := e.svc.Register(ctx, connections.RegisterInput{CreateInput: in, PeerVersionsURL: "ftp://emsp.example.com/versions", PeerToken: "t"})
		assert.Equal(t, http.StatusBadRequest, asError(t, err).HTTPStatus)
		_, err = e.svc.Register(ctx, connections.RegisterInput{CreateInput: in, PeerVersionsURL: e.emsp.VersionsURL(), PeerToken: strings.Repeat("t", 65)})
		assert.Equal(t, http.StatusBadRequest, asError(t, err).HTTPStatus)
	})

	t.Run("an internal connection needs a peer of the platform", func(t *testing.T) {
		in := connections.CreateInput{OrgId: testOrg, PartyRef: "party-x", Name: "n", Kind: store.OcpiConnectionKindInternal}
		_, err := e.svc.Register(ctx, connections.RegisterInput{CreateInput: in, PeerVersionsURL: e.emsp.VersionsURL(), PeerToken: "t"})
		assert.Equal(t, http.StatusBadRequest, asError(t, err).HTTPStatus)

		conn, tokenA, _, err := e.svc.Create(ctx, in)
		require.NoError(t, err)
		answer, err := e.emsp.SendCredentials(ctx, e.client, http.MethodPost, "http://acme.ocpi.example.com/XXINT/cpo/2.2.1/credentials", tokenA)
		require.NoError(t, err)
		assert.Equal(t, v221.StatusInvalidParameters, answer.StatusCode, "the URL of the fake is not one of the platform")
		assert.Equal(t, store.OcpiConnectionStatusPending, e.get(t, conn.Id).Status)
	})

	t.Run("the internal kind is refused without a host suffix", func(t *testing.T) {
		e := newEnv(t)
		e.svc.Config.InternalHostSuffix = ""
		in := connections.CreateInput{OrgId: testOrg, PartyRef: "party-x", Name: "n", Kind: store.OcpiConnectionKindInternal}
		_, _, _, err := e.svc.Create(ctx, in)
		assert.Equal(t, http.StatusBadRequest, asError(t, err).HTTPStatus)
		_, err = e.svc.Register(ctx, connections.RegisterInput{CreateInput: in, PeerVersionsURL: "https://emsp.internal.example.com/versions", PeerToken: "t"})
		assert.Equal(t, http.StatusBadRequest, asError(t, err).HTTPStatus)
	})
}

func TestUpdate(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	conn := e.connected(t)
	e.events.Take(t)
	ptr := func(b bool) *bool { return &b }

	name, modules := "Renamed", []string{"tokens", "cdrs", "tokens"}
	updated, err := e.svc.Update(ctx, testOrg, conn.Id, connections.UpdateInput{Name: &name, DisabledModules: &modules})
	require.NoError(t, err)
	assert.Equal(t, "Renamed", updated.Name)
	assert.Equal(t, []string{"cdrs", "tokens"}, updated.DisabledModules)

	bad := []string{"chargingprofiles"}
	_, err = e.svc.Update(ctx, testOrg, conn.Id, connections.UpdateInput{DisabledModules: &bad})
	assert.Equal(t, http.StatusBadRequest, asError(t, err).HTTPStatus)
	empty := ""
	_, err = e.svc.Update(ctx, testOrg, conn.Id, connections.UpdateInput{Name: &empty})
	assert.Equal(t, http.StatusBadRequest, asError(t, err).HTTPStatus)

	suspended, err := e.svc.Update(ctx, testOrg, conn.Id, connections.UpdateInput{Suspended: ptr(true)})
	require.NoError(t, err)
	assert.Equal(t, store.OcpiConnectionStatusSuspended, suspended.Status)
	tokenC := e.emsp.OurToken()
	assert.Equal(t, http.StatusUnauthorized, e.call(t, http.MethodGet, ourVersions, tokenC, nil).HTTPStatus)
	assert.Equal(t, v221.StatusSuccess, e.call(t, http.MethodGet, ourCreds, tokenC, nil).StatusCode, "the credentials stay open")

	resumed, err := e.svc.Update(ctx, testOrg, conn.Id, connections.UpdateInput{Suspended: ptr(false)})
	require.NoError(t, err)
	assert.Equal(t, store.OcpiConnectionStatusConnected, resumed.Status)
	assert.Equal(t, http.StatusOK, e.call(t, http.MethodGet, ourVersions, tokenC, nil).HTTPStatus)
	assert.Empty(t, e.events.Take(t), "suspend and resume emit no event")

	pending, _ := e.create(t)
	_, err = e.svc.Update(ctx, testOrg, pending.Id, connections.UpdateInput{Suspended: ptr(true)})
	assert.Equal(t, http.StatusConflict, asError(t, err).HTTPStatus)
	_, err = e.svc.Update(ctx, testOtherOrg, conn.Id, connections.UpdateInput{Name: &name})
	assert.Equal(t, http.StatusNotFound, asError(t, err).HTTPStatus)
}

func TestFailedHookIsRecorded(t *testing.T) {
	e := newEnv(t)
	e.svc.OnConnected = append(e.svc.OnConnected, connections.ConnectedHook{Module: "hubclientinfo", Direction: store.OcpiSyncPull,
		Run: func(context.Context, *store.OcpiConnection) error { return errors.New("the pull failed") }})
	conn := e.connected(t)
	assert.Equal(t, []string{conn.Id}, e.hooksRan(), "the other hooks run")
	_, syncs, err := e.svc.Get(context.Background(), testOrg, conn.Id)
	require.NoError(t, err)
	require.Len(t, syncs, 1)
	assert.Equal(t, "hubclientinfo", syncs[0].Module)
	assert.Equal(t, "the pull failed", *syncs[0].LastError)
}

func TestListParties(t *testing.T) {
	e := newEnv(t)
	parties, err := e.svc.ListParties(context.Background(), testOrg)
	require.NoError(t, err)
	require.Len(t, parties, 3)
	byId := map[string]connections.Party{}
	for _, p := range parties {
		byId[p.Id] = p
	}
	assert.Equal(t, "http://acme.ocpi.example.com/DEACM/cpo", byId["party-a"].BaseURL)
	assert.Equal(t, ourVersions, byId["party-a"].VersionsURL)
	assert.True(t, byId["party-x"].Internal)
}

// syncBuffer is a buffer that the log handler and the test share.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// captureLogs sends the default log to w at debug level until restore.
func captureLogs(w *syncBuffer) (restore func()) {
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(w, &slog.HandlerOptions{Level: slog.LevelDebug})))
	return func() { slog.SetDefault(old) }
}

func (e *env) roles(partyIds ...string) {
	e.emsp.Roles = nil
	for _, id := range partyIds {
		e.emsp.Roles = append(e.emsp.Roles, v221.CredentialsRole{Role: v221.RoleEMSP, CountryCode: "NL", PartyId: id,
			BusinessDetails: v221.BusinessDetails{Name: "eMSP " + id}})
	}
}

// The sessions, CDRs, tokens and commands of an eMSP belong to its codes: another peer of
// the party cannot take them by naming them in its credentials.
func TestAPeerCannotTakeTheCodesOfAnother(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t)
	victim := e.connected(t) // NL*EMS

	_, tokenA := e.create(t)
	answer, err := e.emsp.Register(ctx, e.client, ourVersions, tokenA)
	require.NoError(t, err)
	assert.Equal(t, v221.StatusInvalidParameters, answer.StatusCode, "a new registration")

	tokenB := e.emsp.IssueTokenA()
	failed, err := e.svc.Register(ctx, connections.RegisterInput{CreateInput: connections.CreateInput{OrgId: testOrg, PartyRef: "party-a",
		Name: "x", Kind: store.OcpiConnectionKindDirect}, PeerVersionsURL: e.emsp.VersionsURL(), PeerToken: tokenB})
	assert.ErrorContains(t, err, "NL*EMS", "the answer to a registration of ours")
	require.NotNil(t, failed)
	assert.Equal(t, store.OcpiConnectionStatusFailed, failed.Status)

	e.roles("BAD")
	attacker := e.connected(t)
	put := func(partyIds ...string) int {
		e.roles(partyIds...)
		answer, err := e.emsp.SendCredentials(ctx, e.client, http.MethodPut, ourCreds, e.emsp.OurToken())
		require.NoError(t, err)
		return answer.StatusCode
	}
	assert.Equal(t, v221.StatusInvalidParameters, put("BAD", "EMS"), "new credentials")
	assert.Equal(t, v221.StatusInvalidParameters, put("BAD", "ems"), "in any case")
	assert.False(t, e.get(t, attacker.Id).HasPeerParty("NL", "EMS"))

	e.roles("BAD", "EMS")
	oldToken := e.emsp.OurToken()
	_, err = e.svc.RotateToken(ctx, testOrg, attacker.Id)
	assert.ErrorContains(t, err, "NL*EMS", "the answer to a rotation of ours")
	assert.Equal(t, http.StatusBadGateway, asError(t, err).HTTPStatus)
	after := e.get(t, attacker.Id)
	assert.False(t, after.HasPeerParty("NL", "EMS"))
	assert.True(t, after.HasPeerParty("NL", "BAD"), "it keeps the roles that it had")
	require.NotNil(t, after.LastError)
	assert.Contains(t, *after.LastError, "NL*EMS")
	assert.True(t, e.emsp.Accepts(e.outbound(t, after)), "we call it with its new token")
	assert.True(t, e.works(t, e.emsp.OurToken()))
	assert.False(t, e.works(t, oldToken), "the rotation is done")

	// what the victim did over its connection stays its own after it closed
	_, err = e.svc.Unregister(ctx, testOrg, victim.Id)
	require.NoError(t, err)
	assert.Equal(t, v221.StatusInvalidParameters, put("BAD", "EMS"), "the codes of a closed connection")
	assert.Equal(t, v221.StatusSuccess, put("BAD", "NEW"), "codes that nobody has")

	e.roles("EMS")
	assert.Equal(t, store.OcpiConnectionStatusConnected, e.connected(t).Status, "the eMSP comes back with a token of the operator")
}
