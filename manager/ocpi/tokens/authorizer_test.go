// SPDX-License-Identifier: Apache-2.0

package tokens

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thoughtworks/maeve-csms/manager/handlers/ocpp16"
	"github.com/thoughtworks/maeve-csms/manager/ocpi/internal/ocpitest"
	"github.com/thoughtworks/maeve-csms/manager/ocpi/v221"
	types16 "github.com/thoughtworks/maeve-csms/manager/ocpp/ocpp16"
	"github.com/thoughtworks/maeve-csms/manager/ocpp/ocpp201"
	"github.com/thoughtworks/maeve-csms/manager/services"
	"github.com/thoughtworks/maeve-csms/manager/sessionrules"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/tenancy"
)

const (
	testStation  = "acme01.CP001"
	authorizeUrl = tokensPath + "/" + testUid + "/authorize"
)

func ptr[T any](v T) *T { return &v }

func (f *fixture) authorizer() *Authorizer {
	return &Authorizer{Client: f.client, Store: f.store, Clock: f.clock, TTL: 10 * time.Minute, RealtimeTimeout: 5 * time.Second, HubFallback: true}
}

// service authorizes the tokens of the OCPP 2.0.1 stations.
func (f *fixture) service(a *Authorizer) *services.OcppTokenAuthService {
	return &services.OcppTokenAuthService{TokenStore: f.store, Registry: f.store, OrgResolver: &tenancy.Resolver{Stations: f.store},
		Clock: f.clock, AllowAnyToken: true, Roaming: a}
}

func rfid(uid string) ocpp201.IdTokenType {
	return ocpp201.IdTokenType{IdToken: uid, Type: ocpp201.IdTokenEnumTypeISO14443}
}

// authorize16 presents the token in an Authorize of OCPP 1.6.
func (f *fixture) authorize16(t *testing.T, a *Authorizer, station, uid string) types16.AuthorizeResponseJsonIdTagInfo {
	t.Helper()
	handler := ocpp16.AuthorizeHandler{TokenStore: f.store, RegistryStore: f.store, OrgResolver: &tenancy.Resolver{Stations: f.store},
		Clock: f.clock, Roaming: a}
	resp, err := handler.HandleCall(context.Background(), station, &types16.AuthorizeJson{IdTag: uid})
	require.NoError(t, err)
	return resp.(*types16.AuthorizeResponseJson).IdTagInfo
}

// pending is the authorization that a session of the token at the station would take.
func (f *fixture) pending(t *testing.T, station, uid string) *store.OcpiAuthorization {
	t.Helper()
	auth, err := f.store.FindOcpiAuthorization(context.Background(), testOrg, station, uid, f.clock.Now())
	require.NoError(t, err)
	return auth
}

func (f *fixture) allow(change func(info *v221.AuthorizationInfo)) ocpitest.Scripted {
	info := &v221.AuthorizationInfo{Allowed: v221.AllowedTypeAllowed, Token: ocpiToken(testUid, func(t *v221.Token) { t.Whitelist = v221.WhitelistNever }),
		AuthorizationReference: ptr("REF-1")}
	if change != nil {
		change(info)
	}
	return ocpitest.Scripted{Data: info}
}

func answers(allowed v221.AllowedType) func(info *v221.AuthorizationInfo) {
	return func(info *v221.AuthorizationInfo) { info.Allowed = allowed }
}

func whitelist(w v221.WhitelistType) func(t *v221.Token) {
	return func(t *v221.Token) { t.Whitelist = w }
}

// The decision table: the token that the eMSP sent and what it answers.
func TestTokensOfTheEmsps(t *testing.T) {
	const (
		direct    = store.OcpiConnectionKindDirect
		hub       = store.OcpiConnectionKindHub
		accepted  = ocpp201.AuthorizationStatusEnumTypeAccepted
		invalid   = ocpp201.AuthorizationStatusEnumTypeInvalid
		elsewhere = ocpp201.AuthorizationStatusEnumTypeNotAtThisLocation
	)
	down := ocpitest.Scripted{HTTPStatus: http.StatusServiceUnavailable}
	f0 := &fixture{}
	for name, tc := range map[string]struct {
		kind   store.OcpiConnectionKind
		token  func(t *v221.Token) // nil: the eMSP sent no token
		answer *ocpitest.Scripted
		change func(t *testing.T, f *fixture, conn *store.OcpiConnection)
		want   ocpp201.AuthorizationStatusEnumType
		want16 types16.AuthorizeResponseJsonIdTagInfoStatus // "" is the same word
		calls  int
		method store.OcpiAuthMethod // of the authorization; "" is none
		cached bool
	}{
		"ALWAYS":          {kind: direct, token: whitelist(v221.WhitelistAlways), want: accepted, method: "WHITELIST", cached: true},
		"ALLOWED":         {kind: direct, token: whitelist(v221.WhitelistAllowed), want: accepted, method: "WHITELIST"},
		"ALLOWED, by hub": {kind: hub, token: whitelist(v221.WhitelistAllowed), want: accepted, method: "WHITELIST"},
		"not valid": {kind: direct, token: func(t *v221.Token) { t.Valid = false; t.Whitelist = v221.WhitelistAlways },
			want: invalid},
		"ALLOWED_OFFLINE, allowed": {kind: direct, token: whitelist(v221.WhitelistAllowedOffline), answer: ptr(f0.allow(nil)),
			want: accepted, calls: 1, method: "AUTH_REQUEST"},
		"ALLOWED_OFFLINE, blocked": {kind: direct, token: whitelist(v221.WhitelistAllowedOffline), answer: ptr(f0.allow(answers(v221.AllowedTypeBlocked))),
			want: ocpp201.AuthorizationStatusEnumTypeBlocked, calls: 1},
		"ALLOWED_OFFLINE, no answer": {kind: direct, token: whitelist(v221.WhitelistAllowedOffline), answer: &down,
			want: accepted, calls: 1, method: "WHITELIST"},
		"ALLOWED_OFFLINE, nobody to ask": {kind: direct, token: whitelist(v221.WhitelistAllowedOffline),
			change: func(t *testing.T, f *fixture, conn *store.OcpiConnection) {
				conn.PeerEndpoints = nil
				require.NoError(t, f.store.UpdateOcpiConnection(context.Background(), conn))
			}, want: accepted, method: "WHITELIST"},
		"NEVER, allowed": {kind: direct, token: whitelist(v221.WhitelistNever), answer: ptr(f0.allow(nil)),
			want: accepted, calls: 1, method: "AUTH_REQUEST"},
		"NEVER, expired": {kind: direct, token: whitelist(v221.WhitelistNever), answer: ptr(f0.allow(answers(v221.AllowedTypeExpired))),
			want: ocpp201.AuthorizationStatusEnumTypeExpired, calls: 1},
		"NEVER, no credit": {kind: direct, token: whitelist(v221.WhitelistNever), answer: ptr(f0.allow(answers(v221.AllowedTypeNoCredit))),
			want: ocpp201.AuthorizationStatusEnumTypeNoCredit, want16: "Invalid", calls: 1},
		"NEVER, not allowed": {kind: direct, token: whitelist(v221.WhitelistNever), answer: ptr(f0.allow(answers(v221.AllowedTypeNotAllowed))),
			want: elsewhere, want16: "Invalid", calls: 1},
		"NEVER, an answer that OCPI does not have": {kind: direct, token: whitelist(v221.WhitelistNever), answer: ptr(f0.allow(answers("MAYBE"))),
			want: invalid, calls: 1},
		"NEVER, no answer": {kind: direct, token: whitelist(v221.WhitelistNever), answer: &down, want: invalid, calls: 1},
		"NEVER, unknown to the eMSP": {kind: direct, token: whitelist(v221.WhitelistNever),
			answer: &ocpitest.Scripted{HTTPStatus: http.StatusNotFound, StatusCode: v221.StatusUnknownToken}, want: invalid, calls: 1},
		"NEVER, refused by the eMSP": {kind: direct, token: whitelist(v221.WhitelistNever),
			answer: &ocpitest.Scripted{StatusCode: v221.StatusInvalidParameters}, want: invalid, calls: 1},
		"NEVER, allowed without an object": {kind: direct, token: whitelist(v221.WhitelistNever), answer: &ocpitest.Scripted{Data: "ALLOWED"},
			want: invalid, calls: 1},
		"NEVER, allowed at another EVSE": {kind: direct, token: whitelist(v221.WhitelistNever), answer: ptr(f0.allow(func(info *v221.AuthorizationInfo) {
			info.Location = &v221.LocationReferences{LocationId: "LOC-party-a", EvseUids: []string{"another"}}
		})), want: elsewhere, want16: "Invalid", calls: 1},
		"NEVER, a reference that does not fit": {kind: direct, token: whitelist(v221.WhitelistNever), answer: ptr(f0.allow(func(info *v221.AuthorizationInfo) {
			info.AuthorizationReference = ptr(strings.Repeat("R", 37))
		})), want: invalid, calls: 1},
		"ALLOWED at a location that is not published": {kind: direct, token: whitelist(v221.WhitelistAllowed), change: unpublish,
			want: elsewhere, want16: "Invalid"},
		"ALLOWED of the platform at a location that is not published": {kind: store.OcpiConnectionKindInternal, token: whitelist(v221.WhitelistAllowed),
			change: unpublish, want: accepted, method: "WHITELIST"},
		"ALLOWED of a suspended connection": {kind: direct, token: whitelist(v221.WhitelistAllowed), change: suspend,
			want: ocpp201.AuthorizationStatusEnumTypeUnknown, want16: "Invalid", cached: true},
		"unknown, without a hub": {kind: direct, want: ocpp201.AuthorizationStatusEnumTypeUnknown, want16: "Invalid", cached: true},
		"unknown, allowed by the hub": {kind: hub, answer: ptr(f0.allow(func(info *v221.AuthorizationInfo) {
			info.Token.CountryCode, info.Token.PartyId = "fr", "abc"
		})), want: accepted, calls: 1, method: "AUTH_REQUEST"},
		"unknown, allowed by the hub without a token": {kind: hub, answer: ptr(f0.allow(func(info *v221.AuthorizationInfo) { info.Token = v221.Token{} })),
			want: invalid, calls: 1},
		"unknown, to the hub too": {kind: hub, answer: &ocpitest.Scripted{HTTPStatus: http.StatusNotFound, StatusCode: v221.StatusUnknownToken},
			want: invalid, calls: 1},
		"unknown, the hub is down": {kind: hub, answer: &down, want: invalid, calls: 1},
	} {
		// the card reader gives the uid in small letters
		presented := strings.ToLower(testUid)
		// a peer is asked about its token as it sent it, a hub about what the reader gave
		asked := testUid
		if tc.token == nil {
			asked = presented
		}
		path := tokensPath + "/" + asked + "/authorize"
		setup := func(t *testing.T) *fixture {
			f := newFixture(t)
			f.station(t, testStation, "party-a", true)
			conn := f.connection(t, tc.kind, nil)
			if tc.token != nil {
				f.storeToken(t, conn, ocpiToken(testUid, tc.token))
			}
			if tc.answer != nil {
				f.emsp.Script(http.MethodPost, path, *tc.answer)
			}
			if tc.change != nil {
				tc.change(t, f, conn)
			}
			return f
		}
		check := func(t *testing.T, f *fixture, expiry *string) {
			assert.Len(t, f.emsp.Requests(), tc.calls)
			assert.Len(t, f.emsp.RequestsTo(http.MethodPost, path), tc.calls)
			if tc.cached {
				assert.Nil(t, expiry)
			} else if assert.NotNil(t, expiry, "the station must not keep the answer") {
				assert.Equal(t, testNow.Format(time.RFC3339), *expiry)
			}
			auth := f.pending(t, testStation, testUid)
			if tc.method == "" {
				assert.Nil(t, auth)
				return
			}
			require.NotNil(t, auth)
			assert.Equal(t, tc.method, auth.AuthMethod)
			assert.Equal(t, testNow.Add(10*time.Minute), auth.ExpiresAt.UTC())
			assert.Equal(t, "LOC-party-a", auth.LocationId)
			if tc.method == store.OcpiAuthMethodAuthRequest {
				assert.Equal(t, ptr("REF-1"), auth.AuthorizationReference)
			} else {
				assert.Nil(t, auth.AuthorizationReference)
			}
		}
		t.Run(name+", OCPP 2.0.1", func(t *testing.T) {
			f := setup(t)
			info := f.service(f.authorizer()).Authorize(context.Background(), testStation, rfid(presented))
			assert.Equal(t, tc.want, info.Status)
			check(t, f, info.CacheExpiryDateTime)
		})
		t.Run(name+", OCPP 1.6", func(t *testing.T) {
			f := setup(t)
			info := f.authorize16(t, f.authorizer(), testStation, presented)
			want := tc.want16
			if want == "" {
				want = types16.AuthorizeResponseJsonIdTagInfoStatus(tc.want)
			}
			assert.Equal(t, want, info.Status)
			check(t, f, info.ExpiryDate)
		})
	}
}

func unpublish(t *testing.T, f *fixture, _ *store.OcpiConnection) {
	evse, err := f.store.LookupAssetEvseByOcpp(context.Background(), testStation, 1)
	require.NoError(t, err)
	loc, err := f.store.LookupAssetLocation(context.Background(), evse.LocationId)
	require.NoError(t, err)
	loc.Publish = false
	require.NoError(t, f.store.UpdateAssetLocation(context.Background(), loc))
}

func suspend(t *testing.T, f *fixture, conn *store.OcpiConnection) {
	conn.Status = store.OcpiConnectionStatusSuspended
	require.NoError(t, f.store.UpdateOcpiConnection(context.Background(), conn))
}

func TestARealtimeAuthorizationSaysWhereAndForWhom(t *testing.T) {
	f := newFixture(t)
	_, evses := f.station(t, testStation, "party-a", true)
	conn := f.connection(t, store.OcpiConnectionKindDirect, nil)
	const uid = "04/C1 D2?type=X"
	f.storeToken(t, conn, ocpiToken(uid, func(t *v221.Token) { t.Whitelist, t.Type = v221.WhitelistNever, v221.TokenTypeOther }))
	f.emsp.Script(http.MethodPost, tokensPath+"/"+uid+"/authorize", f.allow(func(info *v221.AuthorizationInfo) {
		info.Token.Uid, info.Token.GroupId, info.Token.Type = uid, ptr("FLEET-1"), v221.TokenTypeOther
		info.Info = &v221.DisplayText{Language: "en", Text: strings.Repeat("ä", 600)}
	}))

	info := f.service(f.authorizer()).AuthorizeAt(context.Background(), testStation, rfid(uid), sessionrules.StageStartTransaction, ptr(2))

	assert.Equal(t, ocpp201.AuthorizationStatusEnumTypeAccepted, info.Status)
	assert.Equal(t, &ocpp201.IdTokenType{IdToken: "FLEET-1", Type: ocpp201.IdTokenEnumTypeCentral}, info.GroupIdToken)
	require.NotNil(t, info.PersonalMessage)
	assert.Equal(t, strings.Repeat("ä", 512), info.PersonalMessage.Content)
	assert.Equal(t, ptr("en"), info.PersonalMessage.Language)

	require.Len(t, f.emsp.Requests(), 1)
	req := f.emsp.Requests()[0]
	assert.Equal(t, tokensPath+"/"+uid+"/authorize", req.Path, "the uid is one segment of the path")
	assert.Equal(t, "type=OTHER", req.Query)
	assert.JSONEq(t, `{"location_id": "LOC-party-a", "evse_uids": ["`+evses[1].Id+`"]}`, string(req.Body))
	assert.Equal(t, "DE", req.Header.Get("OCPI-from-country-code"))
	assert.Equal(t, "ACM", req.Header.Get("OCPI-from-party-id"))
	assert.Equal(t, "NL", req.Header.Get("OCPI-to-country-code"))
	assert.Equal(t, "EMS", req.Header.Get("OCPI-to-party-id"))

	auth := f.pending(t, testStation, uid)
	require.NotNil(t, auth)
	assert.Equal(t, ptr(evses[1].Id), auth.EvseUid)
	assert.Equal(t, "NL", auth.EmspCountryCode)
	assert.Equal(t, "EMS", auth.EmspPartyId)
	assert.Equal(t, conn.Id, auth.ConnectionId)
}

func TestAHubIsAskedWithoutARecipient(t *testing.T) {
	f := newFixture(t)
	f.station(t, testStation, "party-a", true)
	f.connection(t, store.OcpiConnectionKindHub, nil)
	f.emsp.Script(http.MethodPost, authorizeUrl, f.allow(func(info *v221.AuthorizationInfo) {
		info.Token.CountryCode, info.Token.PartyId = "FR", "ABC"
	}))
	a := f.authorizer()

	info := f.service(a).Authorize(context.Background(), testStation, rfid(testUid))
	require.Equal(t, ocpp201.AuthorizationStatusEnumTypeAccepted, info.Status)
	require.Len(t, f.emsp.Requests(), 1)
	req := f.emsp.Requests()[0]
	assert.Empty(t, req.Header.Values("OCPI-to-country-code"))
	assert.Empty(t, req.Header.Values("OCPI-to-party-id"))
	assert.Equal(t, "type=RFID", req.Query)
	assert.JSONEq(t, `{"location_id": "LOC-party-a"}`, string(req.Body))
	auth := f.pending(t, testStation, testUid)
	require.NotNil(t, auth)
	assert.Equal(t, "FR", auth.EmspCountryCode)
	assert.Equal(t, "ABC", auth.EmspPartyId)

	a.HubFallback = false
	assert.Equal(t, ocpp201.AuthorizationStatusEnumTypeUnknown, f.service(a).Authorize(context.Background(), testStation, rfid("0499")).Status)
	assert.Len(t, f.emsp.Requests(), 1, "hub_fallback = false asks nobody")
}

func TestAPeerThatDoesNotAnswerIsNotAskedForAWhile(t *testing.T) {
	f := newFixture(t)
	f.station(t, testStation, "party-a", true)
	f.station(t, "acme01.CP002", "party-b", true)
	silent := f.connection(t, store.OcpiConnectionKindDirect, nil)
	other := f.connection(t, store.OcpiConnectionKindDirect, func(c *store.OcpiConnection) { c.PartyRef = "party-b" })
	const offlineUid = "04AA"
	f.storeToken(t, silent, ocpiToken(testUid, whitelist(v221.WhitelistNever)))
	f.storeToken(t, silent, ocpiToken(offlineUid, whitelist(v221.WhitelistAllowedOffline)))
	f.storeToken(t, other, ocpiToken(testUid, whitelist(v221.WhitelistNever)))
	f.emsp.Script(http.MethodPost, authorizeUrl, ocpitest.Scripted{Delay: time.Minute, Times: 1})
	f.emsp.Script(http.MethodPost, authorizeUrl, f.allow(nil))
	a := f.authorizer()
	a.RealtimeTimeout = 50 * time.Millisecond
	service := f.service(a)
	ctx := context.Background()

	start := time.Now()
	assert.Equal(t, ocpp201.AuthorizationStatusEnumTypeInvalid, service.Authorize(ctx, testStation, rfid(testUid)).Status)
	assert.Less(t, time.Since(start), 5*time.Second, "the call ends with its own timeout")
	require.Len(t, f.emsp.Requests(), 1)

	a.RealtimeTimeout = 5 * time.Second
	f.clock.Step(29 * time.Second)
	assert.Equal(t, ocpp201.AuthorizationStatusEnumTypeInvalid, service.Authorize(ctx, testStation, rfid(testUid)).Status)
	assert.Equal(t, ocpp201.AuthorizationStatusEnumTypeAccepted, service.Authorize(ctx, testStation, rfid(offlineUid)).Status)
	assert.Len(t, f.emsp.Requests(), 1, "the peer is not asked again, not for another token either")
	assert.Equal(t, ocpp201.AuthorizationStatusEnumTypeAccepted, service.Authorize(ctx, "acme01.CP002", rfid(testUid)).Status)
	assert.Len(t, f.emsp.Requests(), 2, "another connection is asked")

	f.clock.Step(time.Second)
	assert.Equal(t, ocpp201.AuthorizationStatusEnumTypeAccepted, service.Authorize(ctx, testStation, rfid(testUid)).Status)
	assert.Len(t, f.emsp.Requests(), 3, "the pause is over")

	syncs, err := f.store.ListOcpiModuleSyncs(ctx, silent.Id)
	require.NoError(t, err)
	require.Len(t, syncs, 1)
	assert.Equal(t, store.OcpiSyncPush, syncs[0].Direction)
	assert.NotNil(t, syncs[0].LastSuccessAt)
	require.NotNil(t, syncs[0].LastError)
	assert.NotContains(t, *syncs[0].LastError, testUid)
}

func TestAMessageThatEndsDoesNotPauseThePeer(t *testing.T) {
	f := newFixture(t)
	f.station(t, testStation, "party-a", true)
	conn := f.connection(t, store.OcpiConnectionKindDirect, nil)
	f.storeToken(t, conn, ocpiToken(testUid, whitelist(v221.WhitelistNever)))
	f.emsp.Script(http.MethodPost, authorizeUrl, ocpitest.Scripted{Delay: time.Minute})
	a := f.authorizer()
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()

	info := a.AuthorizeRoaming(ctx, services.RoamingRequest{OrgId: testOrg, ChargeStationId: testStation, Token: rfid(testUid), Stage: sessionrules.StageAuthorize})
	require.NotNil(t, info)
	assert.Equal(t, ocpp201.AuthorizationStatusEnumTypeInvalid, info.Status)
	assert.False(t, a.isPaused(conn.Id))
}

func TestAnAuthorizationServesTheStartToo(t *testing.T) {
	f := newFixture(t)
	f.station(t, testStation, "party-a", true)
	conn := f.connection(t, store.OcpiConnectionKindDirect, nil)
	f.storeToken(t, conn, ocpiToken(testUid, whitelist(v221.WhitelistNever)))
	f.emsp.Script(http.MethodPost, authorizeUrl, f.allow(nil))
	service := f.service(f.authorizer())
	ctx := context.Background()

	require.Equal(t, ocpp201.AuthorizationStatusEnumTypeAccepted, service.Authorize(ctx, testStation, rfid(testUid)).Status)
	first := f.pending(t, testStation, testUid)
	require.NotNil(t, first)

	f.clock.Step(9 * time.Minute)
	info := service.AuthorizeAt(ctx, testStation, rfid(testUid), sessionrules.StageStartTransaction, ptr(1))
	assert.Equal(t, ocpp201.AuthorizationStatusEnumTypeAccepted, info.Status)
	assert.Len(t, f.emsp.Requests(), 1, "one call")
	assert.Equal(t, first.Id, f.pending(t, testStation, testUid).Id, "one authorization")

	f.clock.Step(2 * time.Minute)
	info = service.AuthorizeAt(ctx, testStation, rfid(testUid), sessionrules.StageStartTransaction, ptr(1))
	assert.Equal(t, ocpp201.AuthorizationStatusEnumTypeAccepted, info.Status)
	assert.Len(t, f.emsp.Requests(), 2, "it is over: the eMSP is asked again")

	// the authorization is of no use once its connection is suspended
	suspend(t, f, conn)
	assert.Equal(t, ocpp201.AuthorizationStatusEnumTypeUnknown, service.Authorize(ctx, testStation, rfid(testUid)).Status)
}

func TestNobodyIsAskedAboutATokenOfATransaction(t *testing.T) {
	f := newFixture(t)
	f.station(t, testStation, "party-a", true)
	conn := f.connection(t, store.OcpiConnectionKindDirect, nil)
	f.storeToken(t, conn, ocpiToken(testUid, whitelist(v221.WhitelistNever)))
	const listedUid = "04AA"
	f.storeToken(t, conn, ocpiToken(listedUid, whitelist(v221.WhitelistAllowed)))
	service := f.service(f.authorizer())
	ctx := context.Background()
	require.NoError(t, f.store.CreateTransaction(ctx, testStation, "tx-1", testUid, "ISO14443", nil, 0, false))
	require.NoError(t, f.store.UpdateTransactionDetails(ctx, testStation, "tx-1", &store.TransactionDetails{StartedAt: ptr(testNow)}))
	running := services.WithTransaction(ctx, "tx-1")
	at := func(ctx context.Context, uid string, stage sessionrules.Stage) ocpp201.AuthorizationStatusEnumType {
		return service.AuthorizeAt(ctx, testStation, rfid(uid), stage, nil).Status
	}

	assert.Equal(t, ocpp201.AuthorizationStatusEnumTypeInvalid, at(ctx, testUid, ""), "nobody authorized the token that stops")
	assert.Equal(t, ocpp201.AuthorizationStatusEnumTypeInvalid, at(running, testUid, sessionrules.StageStartTransaction))
	assert.Equal(t, ocpp201.AuthorizationStatusEnumTypeAccepted, at(ctx, listedUid, ""))
	assert.Nil(t, f.pending(t, testStation, listedUid), "a stop records nothing")

	// authorized before it started, and long expired now
	token, err := json.Marshal(ocpiToken(testUid, whitelist(v221.WhitelistNever)))
	require.NoError(t, err)
	auth := &store.OcpiAuthorization{Id: "0193b2c4-0000-7000-8000-00000000e001", OrgId: testOrg, PartyRef: "party-a", ConnectionId: conn.Id,
		AuthMethod: store.OcpiAuthMethodAuthRequest, Token: token, TokenUid: testUid, EmspCountryCode: "NL", EmspPartyId: "EMS",
		StationKey: testStation, LocationId: "LOC-party-a", ExpiresAt: testNow.Add(time.Minute)}
	require.NoError(t, f.store.CreateOcpiAuthorization(ctx, auth))
	f.clock.Step(time.Hour)
	assert.Equal(t, ocpp201.AuthorizationStatusEnumTypeAccepted, at(running, testUid, sessionrules.StageStartTransaction))
	assert.Equal(t, ocpp201.AuthorizationStatusEnumTypeAccepted, at(running, testUid, ""))

	// the session took it
	session, err := json.Marshal(v221.Session{CdrToken: v221.CdrToken{CountryCode: "NL", PartyId: "EMS", Uid: testUid, Type: v221.TokenTypeRFID, ContractId: "C"}})
	require.NoError(t, err)
	require.NoError(t, f.store.UpsertOcpiSession(ctx, &store.OcpiSessionRecord{Id: "0193b2c4-0000-7000-8000-00000000f001", OrgId: testOrg,
		PartyRef: "party-a", ConnectionId: conn.Id, EmspCountryCode: "NL", EmspPartyId: "EMS", StationKey: testStation, TransactionId: "tx-1",
		AuthorizationId: &auth.Id, Status: store.OcpiSessionStatusActive, Data: session, LastUpdated: testNow}))
	assert.Equal(t, ocpp201.AuthorizationStatusEnumTypeAccepted, at(running, testUid, sessionrules.StageStartTransaction))
	assert.Empty(t, f.emsp.Requests())
}

// Two eMSPs and two of our parties have a token with the same uid.
func TestATokenIsGoodAtThePartyThatGotIt(t *testing.T) {
	f := newFixture(t)
	f.station(t, testStation, "party-a", true)
	f.station(t, "acme01.CP002", "party-b", true)
	conn := f.connection(t, store.OcpiConnectionKindDirect, nil)
	second := f.connection(t, store.OcpiConnectionKindDirect, func(c *store.OcpiConnection) {
		c.PeerRoles = []store.OcpiPeerRole{{Role: "EMSP", CountryCode: "FR", PartyId: "ABC"}}
	})
	f.storeToken(t, conn, ocpiToken(testUid, nil))
	service := f.service(f.authorizer())
	ctx := context.Background()

	assert.Equal(t, ocpp201.AuthorizationStatusEnumTypeUnknown, service.Authorize(ctx, "acme01.CP002", rfid(testUid)).Status, "party-b did not get it")

	f.storeToken(t, second, ocpiToken(testUid, func(t *v221.Token) {
		t.CountryCode, t.PartyId, t.LastUpdated = "FR", "ABC", v221.DateTime{Time: testNow}
	}))
	require.Equal(t, ocpp201.AuthorizationStatusEnumTypeAccepted, service.Authorize(ctx, testStation, rfid(testUid)).Status)
	assert.Equal(t, second.Id, f.pending(t, testStation, testUid).ConnectionId, "the newest token counts")

	// not the one of a suspended connection
	suspend(t, f, second)
	require.Equal(t, ocpp201.AuthorizationStatusEnumTypeAccepted, service.Authorize(ctx, testStation, rfid(testUid)).Status)
	assert.Equal(t, conn.Id, f.pending(t, testStation, testUid).ConnectionId)
}

func TestTheStateOfTheTenant(t *testing.T) {
	for status, want := range map[store.TenantStatus]ocpp201.AuthorizationStatusEnumType{
		store.TenantStatusSuspended: ocpp201.AuthorizationStatusEnumTypeAccepted,
		store.TenantStatusCancelled: ocpp201.AuthorizationStatusEnumTypeAccepted,
		store.TenantStatusPurging:   ocpp201.AuthorizationStatusEnumTypeUnknown,
	} {
		t.Run(string(status), func(t *testing.T) {
			f := newFixture(t)
			f.station(t, testStation, "party-a", true)
			conn := f.connection(t, store.OcpiConnectionKindDirect, nil)
			f.storeToken(t, conn, ocpiToken(testUid, whitelist(v221.WhitelistNever)))
			f.emsp.Script(http.MethodPost, authorizeUrl, f.allow(nil))
			a := f.authorizer()
			a.Store = tenantStatus{f.store, status}
			assert.Equal(t, want, f.service(a).Authorize(context.Background(), testStation, rfid(testUid)).Status)
			if want == ocpp201.AuthorizationStatusEnumTypeUnknown {
				assert.Empty(t, f.emsp.Requests(), "no call for a tenant whose data is being deleted")
			}
		})
	}
}

type tenantStatus struct {
	store.Engine
	status store.TenantStatus
}

func (s tenantStatus) GetTenant(ctx context.Context, orgId string) (*store.Tenant, error) {
	tenant, err := s.Engine.GetTenant(ctx, orgId)
	if tenant != nil {
		tenant.Status = s.status
	}
	return tenant, err
}

// failingStore fails to store the authorizations, or to find the tokens.
type failingStore struct {
	store.Engine
	find bool
}

func (s failingStore) CreateOcpiAuthorization(context.Context, *store.OcpiAuthorization) error {
	return errors.New("the database is down")
}

func (s failingStore) FindOcpiTokensByUid(ctx context.Context, partyRef, uid string) ([]*store.OcpiToken, error) {
	if s.find {
		return nil, errors.New("the database is down")
	}
	return s.Engine.FindOcpiTokensByUid(ctx, partyRef, uid)
}

func TestOnlyWhatWillBePaidIsAccepted(t *testing.T) {
	for w, want := range map[v221.WhitelistType]ocpp201.AuthorizationStatusEnumType{
		v221.WhitelistAlways:         ocpp201.AuthorizationStatusEnumTypeAccepted,
		v221.WhitelistAllowedOffline: ocpp201.AuthorizationStatusEnumTypeInvalid,
		v221.WhitelistNever:          ocpp201.AuthorizationStatusEnumTypeInvalid,
	} {
		t.Run(string(w), func(t *testing.T) {
			f := newFixture(t)
			f.station(t, testStation, "party-a", true)
			conn := f.connection(t, store.OcpiConnectionKindDirect, nil)
			f.storeToken(t, conn, ocpiToken(testUid, whitelist(w)))
			f.emsp.Script(http.MethodPost, authorizeUrl, f.allow(nil))
			a := f.authorizer()
			a.Store = failingStore{Engine: f.store}
			assert.Equal(t, want, f.service(a).Authorize(context.Background(), testStation, rfid(testUid)).Status)
		})
	}
	t.Run("an error makes the token unknown", func(t *testing.T) {
		f := newFixture(t)
		f.station(t, testStation, "party-a", true)
		a := f.authorizer()
		a.Store = failingStore{Engine: f.store, find: true}
		assert.Equal(t, ocpp201.AuthorizationStatusEnumTypeUnknown, f.service(a).Authorize(context.Background(), testStation, rfid(testUid)).Status)
		assert.Equal(t, types16.AuthorizeResponseJsonIdTagInfoStatusInvalid, f.authorize16(t, a, testStation, testUid).Status)
		assert.Nil(t, a.FindRoamingToken(context.Background(), store.RoamingTokenQuery{OrgId: testOrg, StationKey: testStation, Uid: testUid}))
	})
	t.Run("a station that may not charge", func(t *testing.T) {
		f := newFixture(t)
		f.station(t, testStation, "party-a", true)
		conn := f.connection(t, store.OcpiConnectionKindDirect, nil)
		f.storeToken(t, conn, ocpiToken(testUid, whitelist(v221.WhitelistNever)))
		require.NoError(t, f.store.DecommissionChargeStation(context.Background(), testStation, nil))
		assert.Equal(t, ocpp201.AuthorizationStatusEnumTypeInvalid, f.service(f.authorizer()).Authorize(context.Background(), testStation, rfid(testUid)).Status)
		assert.Equal(t, types16.AuthorizeResponseJsonIdTagInfoStatusInvalid, f.authorize16(t, f.authorizer(), testStation, testUid).Status)
		assert.Empty(t, f.emsp.Requests())
	})
	t.Run("a station without a location", func(t *testing.T) {
		f := newFixture(t)
		require.NoError(t, f.store.SetChargeStationAuth(context.Background(), testStation, &store.ChargeStationAuth{OrgId: testOrg}))
		conn := f.connection(t, store.OcpiConnectionKindDirect, nil)
		f.storeToken(t, conn, ocpiToken(testUid, nil))
		assert.Equal(t, ocpp201.AuthorizationStatusEnumTypeUnknown, f.service(f.authorizer()).Authorize(context.Background(), testStation, rfid(testUid)).Status)
	})
}

func TestAStationThatAcceptsAnyToken(t *testing.T) {
	f := newFixture(t)
	f.station(t, testStation, "party-a", true)
	conn := f.connection(t, store.OcpiConnectionKindDirect, nil)
	f.connection(t, store.OcpiConnectionKindHub, nil)
	const listedUid = "04AA"
	f.storeToken(t, conn, ocpiToken(testUid, whitelist(v221.WhitelistNever)))
	f.storeToken(t, conn, ocpiToken(listedUid, nil))
	f.emsp.Script(http.MethodPost, authorizeUrl, f.allow(answers(v221.AllowedTypeBlocked)))
	ctx := context.Background()
	station, err := f.store.LookupChargeStation(ctx, testStation)
	require.NoError(t, err)
	station.AllowAnyToken = true
	require.NoError(t, f.store.UpdateChargeStation(ctx, station))

	for _, version := range []string{"2.0.1", "1.6"} {
		authorize := func(uid string) (string, *string) {
			if version == "1.6" {
				info := f.authorize16(t, f.authorizer(), testStation, uid)
				return string(info.Status), info.ExpiryDate
			}
			info := f.service(f.authorizer()).Authorize(ctx, testStation, rfid(uid))
			return string(info.Status), info.CacheExpiryDateTime
		}
		status, _ := authorize("0499")
		assert.Equal(t, "Accepted", status, version)
		status, expiry := authorize(testUid)
		assert.Equal(t, "Accepted", status, "its eMSP refuses it, and the station takes any token (%s)", version)
		assert.Nil(t, expiry)
		assert.Nil(t, f.pending(t, testStation, testUid), "nothing is recorded for a token that its eMSP refused")
		status, _ = authorize(listedUid)
		assert.Equal(t, "Accepted", status, version)
		assert.NotNil(t, f.pending(t, testStation, listedUid), "a roaming token is recorded")
	}
	assert.Len(t, f.emsp.Requests(), 2, "the hub is not asked about a token that is accepted anyway")
}

func TestTheTokenStoreGoesFirst(t *testing.T) {
	f := newFixture(t)
	f.station(t, testStation, "party-a", true)
	conn := f.connection(t, store.OcpiConnectionKindDirect, nil)
	f.storeToken(t, conn, ocpiToken(testUid, nil))
	ctx := context.Background()
	require.NoError(t, f.store.SetToken(ctx, &store.Token{OrgId: testOrg, CountryCode: "DE", PartyId: "ACM", Type: "RFID", Uid: testUid,
		ContractId: "DEACM0001", Issuer: "Acme", Valid: false, CacheMode: store.CacheModeAlways}))
	a := f.authorizer()

	assert.Equal(t, ocpp201.AuthorizationStatusEnumTypeInvalid, f.service(a).Authorize(ctx, testStation, rfid(testUid)).Status, "a local refusal is final")
	assert.Equal(t, types16.AuthorizeResponseJsonIdTagInfoStatusBlocked, f.authorize16(t, a, testStation, testUid).Status)
	assert.Nil(t, f.pending(t, testStation, testUid))
	assert.Nil(t, a.FindRoamingToken(ctx, store.RoamingTokenQuery{OrgId: testOrg, StationKey: testStation, Uid: testUid}))
	token, _, err := a.ResolveOcpiToken(ctx, "party-a", testUid)
	require.NoError(t, err)
	assert.Nil(t, token)
}

func TestTheTokenOfASessionWithoutAnAuthorization(t *testing.T) {
	f := newFixture(t)
	f.station(t, testStation, "party-a", true)
	adhoc := f.connection(t, store.OcpiConnectionKindInternal, nil)
	conn := f.connection(t, store.OcpiConnectionKindDirect, nil)
	for uid, w := range map[string]v221.WhitelistType{"01": v221.WhitelistAllowed, "02": v221.WhitelistAllowedOffline, "03": v221.WhitelistNever} {
		f.storeToken(t, conn, ocpiToken(uid, func(t *v221.Token) { t.Whitelist, t.Language = w, ptr("de") }))
	}
	f.storeToken(t, conn, ocpiToken("04", func(t *v221.Token) { t.Valid = false }))
	f.storeToken(t, adhoc, ocpiToken("05", func(t *v221.Token) { t.Type = v221.TokenTypeAdHocUser }))
	a := f.authorizer()
	ctx := context.Background()

	for uid, found := range map[string]bool{"01": true, "02": true, "03": false, "04": false, "05": true, "99": false} {
		token, of, err := a.ResolveOcpiToken(ctx, "party-a", uid)
		require.NoError(t, err)
		roaming := a.FindRoamingToken(ctx, store.RoamingTokenQuery{OrgId: testOrg, StationKey: testStation, Uid: uid})
		if !found {
			assert.Nil(t, token, uid)
			assert.Nil(t, roaming, uid)
			continue
		}
		require.NotNil(t, token, uid)
		require.NotNil(t, of, uid)
		require.NotNil(t, roaming, uid)
		assert.Equal(t, uid == "05", roaming.AdHoc, uid)
	}
	assert.Equal(t, &store.RoamingToken{Uid: "01", Type: "RFID", ContractId: "NL-EMS-C12345678-X", CountryCode: "NL", PartyId: "EMS", Language: ptr("de")},
		a.FindRoamingToken(ctx, store.RoamingTokenQuery{OrgId: testOrg, StationKey: testStation, Uid: "01"}))

	unpublish(t, f, nil)
	assert.Nil(t, a.FindRoamingToken(ctx, store.RoamingTokenQuery{OrgId: testOrg, StationKey: testStation, Uid: "01"}), "its eMSP does not see the location")
	assert.NotNil(t, a.FindRoamingToken(ctx, store.RoamingTokenQuery{OrgId: testOrg, StationKey: testStation, Uid: "05"}), "the platform does")
}

// A station that got its idTag from a START_SESSION may only know the alias of the uid.
func TestTheTokenOfATransactionWithAnAlias(t *testing.T) {
	const uid = "0b6d3c1e-8a51-4c8e-9a43-6f2f6f7f1c11"
	assert.Equal(t, "O64HBF3HAJQQXOW7IPCA", IdTag(uid))
	assert.Equal(t, IdTag(uid), IdTag(strings.ToUpper(uid)), "OCPI ids are the same in any case")
	assert.Equal(t, "12345678901234567890", IdTag("12345678901234567890"), "20 characters fit")

	f := newFixture(t)
	f.station(t, testStation, "party-a", true)
	conn := f.connection(t, store.OcpiConnectionKindInternal, nil)
	ctx := context.Background()
	token := ocpiToken(uid, func(t *v221.Token) { t.Type = v221.TokenTypeAdHocUser })
	data, err := json.Marshal(v221.Session{CdrToken: token.CdrToken()})
	require.NoError(t, err)
	require.NoError(t, f.store.UpsertOcpiSession(ctx, &store.OcpiSessionRecord{Id: uuid.NewString(), OrgId: testOrg, PartyRef: "party-a",
		ConnectionId: conn.Id, EmspCountryCode: "NL", EmspPartyId: "EMS", StationKey: testStation, TransactionId: "tx-1", Status: "COMPLETED",
		Data: data, LastUpdated: testNow}))
	a := f.authorizer()
	q := store.RoamingTokenQuery{OrgId: testOrg, StationKey: testStation, TransactionId: "tx-1", Uid: strings.ToLower(IdTag(uid))}
	assert.Equal(t, &store.RoamingToken{Uid: uid, Type: "AD_HOC_USER", ContractId: "NL-EMS-C12345678-X", CountryCode: "NL", PartyId: "EMS", AdHoc: true},
		a.FindRoamingToken(ctx, q))
	assert.Equal(t, types16.AuthorizeResponseJsonIdTagInfoStatusInvalid, f.authorize16(t, a, testStation, IdTag(uid)).Status, "not without the transaction")
	q.Uid = IdTag("another uid with more than 20 characters")
	assert.Nil(t, a.FindRoamingToken(ctx, q))
}
