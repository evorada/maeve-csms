// SPDX-License-Identifier: Apache-2.0

package services_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/thoughtworks/maeve-csms/manager/ocpp/ocpp201"
	"github.com/thoughtworks/maeve-csms/manager/services"
	"github.com/thoughtworks/maeve-csms/manager/sessionrules"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/store/inmemory"
	"github.com/thoughtworks/maeve-csms/manager/tenancy"
	"github.com/thoughtworks/maeve-csms/manager/testutil"
	fakeclock "k8s.io/utils/clock/testing"
)

func makePtr[T any](t T) *T {
	v := t
	return &v
}

func TestOcppTokenAuthServiceAcceptsNoAuthorization(t *testing.T) {
	now := time.Now()
	clock := fakeclock.NewFakePassiveClock(now)
	tokenStore := inmemory.NewStore(clock)

	tokenAuthService := services.OcppTokenAuthService{
		TokenStore:  tokenStore,
		OrgResolver: &tenancy.Resolver{Stations: tokenStore},
		Clock:       clock,
	}

	tracer, exporter := testutil.GetTracer()

	ctx := context.Background()

	func() {
		ctx, span := tracer.Start(ctx, "test")
		defer span.End()

		tokenInfo := tokenAuthService.Authorize(ctx, "cs001", ocpp201.IdTokenType{
			Type:    ocpp201.IdTokenEnumTypeNoAuthorization,
			IdToken: "",
		})

		assert.Equal(t, ocpp201.IdTokenInfoType{
			Status: ocpp201.AuthorizationStatusEnumTypeAccepted,
		}, tokenInfo)
	}()

	testutil.AssertSpan(t, &exporter.GetSpans()[0], "test", map[string]any{
		"token_auth.type":   "NoAuthorization",
		"token_auth.id":     "****",
		"token_auth.status": "Accepted",
	})
}

func TestOcppTokenAuthServiceAcceptsCentral(t *testing.T) {
	now := time.Now()
	clock := fakeclock.NewFakePassiveClock(now)
	tokenStore := inmemory.NewStore(clock)

	tokenAuthService := services.OcppTokenAuthService{
		TokenStore:  tokenStore,
		OrgResolver: &tenancy.Resolver{Stations: tokenStore},
		Clock:       clock,
	}

	tracer, exporter := testutil.GetTracer()

	ctx := context.Background()

	func() {
		ctx, span := tracer.Start(ctx, "test")
		defer span.End()

		tokenInfo := tokenAuthService.Authorize(ctx, "cs001", ocpp201.IdTokenType{
			Type:    ocpp201.IdTokenEnumTypeCentral,
			IdToken: "SomeToken",
		})

		assert.Equal(t, ocpp201.IdTokenInfoType{
			Status: ocpp201.AuthorizationStatusEnumTypeAccepted,
		}, tokenInfo)
	}()

	testutil.AssertSpan(t, &exporter.GetSpans()[0], "test", map[string]any{
		"token_auth.type":   "Central",
		"token_auth.id":     "*****oken",
		"token_auth.status": "Accepted",
	})
}

func TestOcppTokenAuthServiceRejectsLocalAuth(t *testing.T) {
	now := time.Now()
	clock := fakeclock.NewFakePassiveClock(now)
	tokenStore := inmemory.NewStore(clock)

	tokenAuthService := services.OcppTokenAuthService{
		TokenStore:  tokenStore,
		OrgResolver: &tenancy.Resolver{Stations: tokenStore},
		Clock:       clock,
	}

	tracer, exporter := testutil.GetTracer()

	ctx := context.Background()

	func() {
		ctx, span := tracer.Start(ctx, "test")
		defer span.End()

		tokenInfo := tokenAuthService.Authorize(ctx, "cs001", ocpp201.IdTokenType{
			Type:    ocpp201.IdTokenEnumTypeLocal,
			IdToken: "some-local-id",
		})

		assert.Equal(t, ocpp201.IdTokenInfoType{
			Status: ocpp201.AuthorizationStatusEnumTypeInvalid,
		}, tokenInfo)
	}()

	testutil.AssertSpan(t, &exporter.GetSpans()[0], "test", map[string]any{
		"token_auth.type":   "Local",
		"token_auth.id":     "*********l-id",
		"token_auth.status": "Invalid",
	})
}

func TestOcppTokenAuthServiceReturnsUnknownIfNoTokenRegistered(t *testing.T) {
	now := time.Now()
	clock := fakeclock.NewFakePassiveClock(now)
	tokenStore := inmemory.NewStore(clock)

	tokenAuthService := services.OcppTokenAuthService{
		TokenStore:  tokenStore,
		OrgResolver: &tenancy.Resolver{Stations: tokenStore},
		Clock:       clock,
	}

	tracer, exporter := testutil.GetTracer()

	ctx := context.Background()

	func() {
		ctx, span := tracer.Start(ctx, "test")
		defer span.End()

		tokenInfo := tokenAuthService.Authorize(ctx, "cs001", ocpp201.IdTokenType{
			Type:    ocpp201.IdTokenEnumTypeISO14443,
			IdToken: "DEADBEEF",
		})

		assert.Equal(t, ocpp201.IdTokenInfoType{
			Status: ocpp201.AuthorizationStatusEnumTypeUnknown,
		}, tokenInfo)
	}()

	testutil.AssertSpan(t, &exporter.GetSpans()[0], "test", map[string]any{
		"token_auth.type":   "ISO14443",
		"token_auth.id":     "****BEEF",
		"token_auth.status": "Unknown",
	})
}

func TestOcppTokenAuthServiceReturnsInvalidIfTokenIsInvalid(t *testing.T) {
	now := time.Now()
	clock := fakeclock.NewFakePassiveClock(now)
	tokenStore := inmemory.NewStore(clock)

	err := tokenStore.SetToken(context.Background(), &store.Token{
		OrgId:       store.LegacyOrgId,
		CountryCode: "GB",
		PartyId:     "TWK",
		Type:        "RFID",
		Uid:         "DEADBEEF",
		ContractId:  "TWKABC1234",
		Issuer:      "Thoughtworks",
		GroupId:     nil,
		Valid:       false,
		CacheMode:   "ALWAYS",
	})
	require.NoError(t, err)

	tokenAuthService := services.OcppTokenAuthService{
		TokenStore:  tokenStore,
		OrgResolver: &tenancy.Resolver{Stations: tokenStore},
		Clock:       clock,
	}

	tracer, exporter := testutil.GetTracer()

	ctx := context.Background()

	func() {
		ctx, span := tracer.Start(ctx, "test")
		defer span.End()

		tokenInfo := tokenAuthService.Authorize(ctx, "cs001", ocpp201.IdTokenType{
			Type:    ocpp201.IdTokenEnumTypeISO14443,
			IdToken: "DEADBEEF",
		})

		assert.Equal(t, ocpp201.IdTokenInfoType{
			Status: ocpp201.AuthorizationStatusEnumTypeInvalid,
		}, tokenInfo)
	}()

	testutil.AssertSpan(t, &exporter.GetSpans()[0], "test", map[string]any{
		"token_auth.type":   "ISO14443",
		"token_auth.id":     "****BEEF",
		"token_auth.status": "Invalid",
	})
}

func TestOcppTokenAuthServiceReturnsAcceptedIfTokenIsValid(t *testing.T) {
	now := time.Now()
	clock := fakeclock.NewFakePassiveClock(now)
	tokenStore := inmemory.NewStore(clock)

	err := tokenStore.SetToken(context.Background(), &store.Token{
		OrgId:       store.LegacyOrgId,
		CountryCode: "GB",
		PartyId:     "TWK",
		Type:        "RFID",
		Uid:         "DEADBEEF",
		ContractId:  "TWKABC1234",
		Issuer:      "Thoughtworks",
		GroupId:     nil,
		Valid:       true,
		CacheMode:   "ALWAYS",
	})
	require.NoError(t, err)

	tokenAuthService := services.OcppTokenAuthService{
		TokenStore:  tokenStore,
		OrgResolver: &tenancy.Resolver{Stations: tokenStore},
		Clock:       clock,
	}

	tracer, exporter := testutil.GetTracer()

	ctx := context.Background()

	func() {
		ctx, span := tracer.Start(ctx, "test")
		defer span.End()

		tokenInfo := tokenAuthService.Authorize(ctx, "cs001", ocpp201.IdTokenType{
			Type:    ocpp201.IdTokenEnumTypeISO14443,
			IdToken: "DEADBEEF",
		})

		assert.Equal(t, ocpp201.IdTokenInfoType{
			Status: ocpp201.AuthorizationStatusEnumTypeAccepted,
		}, tokenInfo)
	}()

	testutil.AssertSpan(t, &exporter.GetSpans()[0], "test", map[string]any{
		"token_auth.type":   "ISO14443",
		"token_auth.id":     "****BEEF",
		"token_auth.status": "Accepted",
	})
}

func TestOcppTokenAuthServiceIncludesGroupIdIfConfigured(t *testing.T) {
	now := time.Now()
	clock := fakeclock.NewFakePassiveClock(now)
	tokenStore := inmemory.NewStore(clock)

	err := tokenStore.SetToken(context.Background(), &store.Token{
		OrgId:       store.LegacyOrgId,
		CountryCode: "GB",
		PartyId:     "TWK",
		Type:        "RFID",
		Uid:         "DEADBEEF",
		ContractId:  "TWKABC1234",
		Issuer:      "Thoughtworks",
		GroupId:     makePtr("SOMEGROUP"),
		Valid:       true,
		CacheMode:   "ALWAYS",
	})
	require.NoError(t, err)

	tokenAuthService := services.OcppTokenAuthService{
		TokenStore:  tokenStore,
		OrgResolver: &tenancy.Resolver{Stations: tokenStore},
		Clock:       clock,
	}

	tracer, exporter := testutil.GetTracer()

	ctx := context.Background()

	func() {
		ctx, span := tracer.Start(ctx, "test")
		defer span.End()

		tokenInfo := tokenAuthService.Authorize(ctx, "cs001", ocpp201.IdTokenType{
			Type:    ocpp201.IdTokenEnumTypeISO14443,
			IdToken: "DEADBEEF",
		})

		assert.Equal(t, ocpp201.IdTokenInfoType{
			Status: ocpp201.AuthorizationStatusEnumTypeAccepted,
			GroupIdToken: &ocpp201.IdTokenType{
				Type:    ocpp201.IdTokenEnumTypeCentral,
				IdToken: "SOMEGROUP",
			},
		}, tokenInfo)
	}()

	testutil.AssertSpan(t, &exporter.GetSpans()[0], "test", map[string]any{
		"token_auth.type":     "ISO14443",
		"token_auth.id":       "****BEEF",
		"token_auth.status":   "Accepted",
		"token_auth.group_id": "*****ROUP",
	})
}

func TestOcppTokenAuthServiceSetsExpiryTimeToNowIfCacheModeIsNever(t *testing.T) {
	now := time.Now()
	clock := fakeclock.NewFakePassiveClock(now)
	tokenStore := inmemory.NewStore(clock)

	err := tokenStore.SetToken(context.Background(), &store.Token{
		OrgId:       store.LegacyOrgId,
		CountryCode: "GB",
		PartyId:     "TWK",
		Type:        "RFID",
		Uid:         "DEADBEEF",
		ContractId:  "TWKABC1234",
		Issuer:      "Thoughtworks",
		GroupId:     nil,
		Valid:       true,
		CacheMode:   "NEVER",
	})
	require.NoError(t, err)

	tokenAuthService := services.OcppTokenAuthService{
		TokenStore:  tokenStore,
		OrgResolver: &tenancy.Resolver{Stations: tokenStore},
		Clock:       clock,
	}

	tracer, exporter := testutil.GetTracer()

	ctx := context.Background()

	func() {
		ctx, span := tracer.Start(ctx, "test")
		defer span.End()

		tokenInfo := tokenAuthService.Authorize(ctx, "cs001", ocpp201.IdTokenType{
			Type:    ocpp201.IdTokenEnumTypeISO14443,
			IdToken: "DEADBEEF",
		})

		assert.Equal(t, ocpp201.IdTokenInfoType{
			Status:              ocpp201.AuthorizationStatusEnumTypeAccepted,
			CacheExpiryDateTime: makePtr(now.Format(time.RFC3339)),
		}, tokenInfo)
	}()

	testutil.AssertSpan(t, &exporter.GetSpans()[0], "test", map[string]any{
		"token_auth.type":   "ISO14443",
		"token_auth.id":     "****BEEF",
		"token_auth.status": "Accepted",
	})
}

func TestOcppTokenAuthServiceHonoursTheExpiryTimeOfTheToken(t *testing.T) {
	now := time.Date(2026, 11, 27, 13, 30, 0, 0, time.FixedZone("CET", 3600))
	past := now.Add(-time.Second)
	future := time.Date(2027, 1, 31, 8, 0, 0, 0, time.FixedZone("CET", 3600))

	tests := []struct {
		name      string
		valid     bool
		cacheMode string
		expiresAt *time.Time
		want      ocpp201.IdTokenInfoType
	}{
		{
			name:      "expired token is Expired",
			valid:     true,
			cacheMode: store.CacheModeAlways,
			expiresAt: &past,
			want:      ocpp201.IdTokenInfoType{Status: ocpp201.AuthorizationStatusEnumTypeExpired},
		},
		{
			name:      "token that expires exactly now is Expired",
			valid:     true,
			cacheMode: store.CacheModeAlways,
			expiresAt: &now,
			want:      ocpp201.IdTokenInfoType{Status: ocpp201.AuthorizationStatusEnumTypeExpired},
		},
		{
			name:      "token that expires later is Accepted and leaves the cache at its expiry time",
			valid:     true,
			cacheMode: store.CacheModeAlways,
			expiresAt: &future,
			want: ocpp201.IdTokenInfoType{
				Status:              ocpp201.AuthorizationStatusEnumTypeAccepted,
				CacheExpiryDateTime: makePtr("2027-01-31T07:00:00Z"),
			},
		},
		{
			name:      "token that must not be cached expires in the cache now",
			valid:     true,
			cacheMode: store.CacheModeNever,
			expiresAt: &future,
			want: ocpp201.IdTokenInfoType{
				Status:              ocpp201.AuthorizationStatusEnumTypeAccepted,
				CacheExpiryDateTime: makePtr(now.Format(time.RFC3339)),
			},
		},
		{
			name:      "token that is not valid stays Invalid",
			valid:     false,
			cacheMode: store.CacheModeAlways,
			expiresAt: &future,
			want:      ocpp201.IdTokenInfoType{Status: ocpp201.AuthorizationStatusEnumTypeInvalid},
		},
		{
			name:      "token that is not valid and expired stays Invalid",
			valid:     false,
			cacheMode: store.CacheModeAlways,
			expiresAt: &past,
			want:      ocpp201.IdTokenInfoType{Status: ocpp201.AuthorizationStatusEnumTypeInvalid},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			clock := fakeclock.NewFakePassiveClock(now)
			tokenStore := inmemory.NewStore(clock)

			err := tokenStore.SetToken(context.Background(), &store.Token{
				OrgId:       store.LegacyOrgId,
				CountryCode: "GB",
				PartyId:     "TWK",
				Type:        "RFID",
				Uid:         "DEADBEEF",
				ContractId:  "TWKABC1234",
				Issuer:      "Thoughtworks",
				Valid:       tt.valid,
				CacheMode:   tt.cacheMode,
				ExpiresAt:   tt.expiresAt,
			})
			require.NoError(t, err)

			tokenAuthService := services.OcppTokenAuthService{
				TokenStore:  tokenStore,
				OrgResolver: &tenancy.Resolver{Stations: tokenStore},
				Clock:       clock,
			}

			tracer, exporter := testutil.GetTracer()

			func() {
				ctx, span := tracer.Start(context.Background(), "test")
				defer span.End()

				tokenInfo := tokenAuthService.Authorize(ctx, "cs001", ocpp201.IdTokenType{
					Type:    ocpp201.IdTokenEnumTypeISO14443,
					IdToken: "DEADBEEF",
				})

				assert.Equal(t, tt.want, tokenInfo)
			}()

			testutil.AssertSpan(t, &exporter.GetSpans()[0], "test", map[string]any{
				"token_auth.type":   "ISO14443",
				"token_auth.id":     "****BEEF",
				"token_auth.status": string(tt.want.Status),
			})
		})
	}
}

// A token belongs to an org: a charge station is only authorised with the tokens of
// the org that owns it.
func TestOcppTokenAuthServiceOnlyKnowsTheTokensOfTheOrgOfTheStation(t *testing.T) {
	const (
		orgA = "0193b2c4-0000-7000-8000-0000000000a1"
		orgB = "0193b2c4-0000-7000-8000-0000000000b2"
	)
	clock := fakeclock.NewFakePassiveClock(time.Now())
	engine := inmemory.NewStore(clock)
	ctx := context.Background()

	token := func(orgId, uid string, valid bool) *store.Token {
		return &store.Token{
			OrgId:       orgId,
			CountryCode: "GB",
			PartyId:     "TWK",
			Type:        "RFID",
			Uid:         uid,
			ContractId:  "GBTWK012345678V",
			Issuer:      "Thoughtworks",
			Valid:       valid,
			CacheMode:   "ALWAYS",
		}
	}
	require.NoError(t, engine.SetToken(ctx, token(orgB, "ONLYORGB", true)))
	// both orgs have a token with this UID: it is valid in org A and not valid in org B
	require.NoError(t, engine.SetToken(ctx, token(orgA, "BOTHORGS", true)))
	require.NoError(t, engine.SetToken(ctx, token(orgB, "BOTHORGS", false)))
	require.NoError(t, engine.SetChargeStationAuth(ctx, "cs-org-a", &store.ChargeStationAuth{OrgId: orgA}))
	require.NoError(t, engine.SetChargeStationAuth(ctx, "cs-org-b", &store.ChargeStationAuth{OrgId: orgB}))

	tokenAuthService := services.OcppTokenAuthService{
		TokenStore:  engine,
		OrgResolver: &tenancy.Resolver{Stations: engine},
		Clock:       clock,
	}
	status := func(chargeStationId, uid string) ocpp201.AuthorizationStatusEnumType {
		return tokenAuthService.Authorize(ctx, chargeStationId, ocpp201.IdTokenType{
			Type:    ocpp201.IdTokenEnumTypeISO14443,
			IdToken: uid,
		}).Status
	}

	assert.Equal(t, ocpp201.AuthorizationStatusEnumTypeUnknown, status("cs-org-a", "ONLYORGB"))
	assert.Equal(t, ocpp201.AuthorizationStatusEnumTypeAccepted, status("cs-org-b", "ONLYORGB"))
	assert.Equal(t, ocpp201.AuthorizationStatusEnumTypeAccepted, status("cs-org-a", "BOTHORGS"))
	assert.Equal(t, ocpp201.AuthorizationStatusEnumTypeInvalid, status("cs-org-b", "BOTHORGS"))
	// a charge station that is not registered belongs to the default org
	assert.Equal(t, ocpp201.AuthorizationStatusEnumTypeUnknown, status("cs-unknown", "ONLYORGB"))
}

// failingOrgResolver fails every lookup of the org of a charge station.
type failingOrgResolver struct {
	err error
}

func (r failingOrgResolver) OrgIdForStation(context.Context, string) (string, error) {
	return "", r.err
}

func TestOcppTokenAuthServiceReturnsUnknownIfTheOrgOfTheStationIsNotFound(t *testing.T) {
	clock := fakeclock.NewFakePassiveClock(time.Now())
	engine := inmemory.NewStore(clock)
	ctx := context.Background()
	require.NoError(t, engine.SetToken(ctx, &store.Token{
		OrgId:       store.LegacyOrgId,
		CountryCode: "GB",
		PartyId:     "TWK",
		Type:        "RFID",
		Uid:         "DEADBEEF",
		ContractId:  "GBTWK012345678V",
		Issuer:      "Thoughtworks",
		Valid:       true,
		CacheMode:   "ALWAYS",
	}))

	tokenAuthService := services.OcppTokenAuthService{
		TokenStore:  engine,
		OrgResolver: failingOrgResolver{err: errors.New("charge station store is down")},
		Clock:       clock,
	}

	tokenInfo := tokenAuthService.Authorize(ctx, "cs001", ocpp201.IdTokenType{
		Type:    ocpp201.IdTokenEnumTypeISO14443,
		IdToken: "DEADBEEF",
	})

	assert.Equal(t, ocpp201.IdTokenInfoType{Status: ocpp201.AuthorizationStatusEnumTypeUnknown}, tokenInfo)
}

// registryFailure is a registry that cannot be read.
type registryFailure struct {
	store.ChargeStationRegistryStore
}

func (registryFailure) LookupChargeStation(context.Context, string) (*store.ChargeStation, error) {
	return nil, errors.New("database is down")
}

// No token is accepted at a station that may not charge: a pending or decommissioned
// one. An active station, and a station without a record, are not affected.
func TestOcppTokenAuthServiceAcceptsNoTokenAtAStationThatMayNotCharge(t *testing.T) {
	ctx := context.Background()
	const orgId = "0193b2c4-0000-7000-8000-0000000000a1"
	clock := fakeclock.NewFakePassiveClock(time.Now())
	engine := inmemory.NewStore(clock)
	require.NoError(t, engine.SetToken(ctx, &store.Token{
		OrgId: orgId, CountryCode: "GB", PartyId: "TWK", Type: "RFID", Uid: "MYRFIDCARD", ContractId: "GBTWK012345678V",
		Issuer: "Thoughtworks", Valid: true, CacheMode: store.CacheModeAlways,
	}))
	_, err := engine.RecordOnboardingConnection(ctx, "aaaa.PENDING", orgId, store.OnboardingTransportWs, store.OnboardingCredentialOpen, 50, time.Now())
	require.NoError(t, err)
	require.NoError(t, engine.SetChargeStationAuth(ctx, "aaaa.ACTIVE", &store.ChargeStationAuth{OrgId: orgId}))
	require.NoError(t, engine.SetChargeStationAuth(ctx, "aaaa.RETIRED", &store.ChargeStationAuth{OrgId: orgId}))
	require.NoError(t, engine.DecommissionChargeStation(ctx, "aaaa.RETIRED", nil))

	service := services.OcppTokenAuthService{
		TokenStore:  engine,
		OrgResolver: &tenancy.Resolver{Stations: engine},
		Clock:       clock,
		Registry:    engine,
	}
	tokens := []ocpp201.IdTokenType{
		{Type: ocpp201.IdTokenEnumTypeISO14443, IdToken: "MYRFIDCARD"},
		{Type: ocpp201.IdTokenEnumTypeCentral, IdToken: "anything"},
		{Type: ocpp201.IdTokenEnumTypeNoAuthorization},
	}
	for _, token := range tokens {
		for _, station := range []string{"aaaa.PENDING", "aaaa.RETIRED"} {
			assert.Equal(t, ocpp201.IdTokenInfoType{Status: ocpp201.AuthorizationStatusEnumTypeInvalid},
				service.Authorize(ctx, station, token), "%s at %s", token.Type, station)
		}
		assert.Equal(t, ocpp201.AuthorizationStatusEnumTypeAccepted, service.Authorize(ctx, "aaaa.ACTIVE", token).Status, token.Type)
	}

	// the answer at an active station, and at a station without a record, is the one
	// without a registry
	withoutRegistry := service
	withoutRegistry.Registry = nil
	for _, token := range tokens {
		for _, station := range []string{"aaaa.ACTIVE", "aaaa.NEW"} {
			assert.Equal(t, withoutRegistry.Authorize(ctx, station, token), service.Authorize(ctx, station, token), "%s at %s", token.Type, station)
		}
	}

	// a registry that cannot be read accepts nothing
	service.Registry = registryFailure{}
	assert.Equal(t, ocpp201.IdTokenInfoType{Status: ocpp201.AuthorizationStatusEnumTypeUnknown}, service.Authorize(ctx, "aaaa.ACTIVE", tokens[0]))
}

// A token that the org does not know is accepted at a charge station that accepts any
// token, when the service allows that, without a cache expiry. Elsewhere, and when the
// registry cannot be read, it is Unknown.
func TestOcppTokenAuthServiceAcceptsAnyTokenWhereTheStationDoes(t *testing.T) {
	ctx := context.Background()
	const orgId = "0193b2c4-0000-7000-8000-0000000000a1"
	clock := fakeclock.NewFakePassiveClock(time.Now())
	engine := inmemory.NewStore(clock)
	for _, stationKey := range []string{"aaaa.ANY", "aaaa.KNOWN"} {
		require.NoError(t, engine.SetChargeStationAuth(ctx, stationKey, &store.ChargeStationAuth{OrgId: orgId}))
	}
	record, err := engine.LookupChargeStation(ctx, "aaaa.ANY")
	require.NoError(t, err)
	record.AllowAnyToken = true
	require.NoError(t, engine.UpdateChargeStation(ctx, record))
	unknown := ocpp201.IdTokenType{Type: ocpp201.IdTokenEnumTypeISO14443, IdToken: "NOTKNOWN"}

	service := services.OcppTokenAuthService{
		TokenStore: engine, OrgResolver: &tenancy.Resolver{Stations: engine}, Clock: clock, Registry: engine, AllowAnyToken: true,
	}
	assert.Equal(t, ocpp201.IdTokenInfoType{Status: ocpp201.AuthorizationStatusEnumTypeAccepted}, service.Authorize(ctx, "aaaa.ANY", unknown))
	assert.Equal(t, ocpp201.IdTokenInfoType{Status: ocpp201.AuthorizationStatusEnumTypeAccepted},
		service.AuthorizeAt(ctx, "aaaa.ANY", unknown, "start_transaction", makePtr(1)))
	assert.Equal(t, ocpp201.IdTokenInfoType{Status: ocpp201.AuthorizationStatusEnumTypeUnknown}, service.Authorize(ctx, "aaaa.KNOWN", unknown))
	assert.Equal(t, ocpp201.IdTokenInfoType{Status: ocpp201.AuthorizationStatusEnumTypeUnknown}, service.Authorize(ctx, "aaaa.NEW", unknown),
		"a station without a record")

	service.Registry = registryFailure{}
	assert.Equal(t, ocpp201.IdTokenInfoType{Status: ocpp201.AuthorizationStatusEnumTypeUnknown}, service.Authorize(ctx, "aaaa.ANY", unknown))

	service.Registry, service.AllowAnyToken = engine, false
	assert.Equal(t, ocpp201.IdTokenInfoType{Status: ocpp201.AuthorizationStatusEnumTypeUnknown}, service.Authorize(ctx, "aaaa.ANY", unknown),
		"a service that does not allow it")
}

// ruleChecker gives its decision, and remembers what it was asked.
type ruleChecker struct {
	decision sessionrules.AuthDecision
	err      error
	calls    []ruleCheck
}

type ruleCheck struct {
	orgId, stationKey, tokenUid string
	stage                       sessionrules.Stage
	evseId                      *int
}

func (c *ruleChecker) CheckAuthorization(_ context.Context, orgId, stationKey string, tok *store.Token, stage sessionrules.Stage, evseId *int) (sessionrules.AuthDecision, error) {
	c.calls = append(c.calls, ruleCheck{orgId: orgId, stationKey: stationKey, tokenUid: tok.Uid, stage: stage, evseId: evseId})
	return c.decision, c.err
}

// The session rules of the org (the energy limit of a token) refuse a token that the
// token store accepts: Blocked or Invalid, as the rule says, with the current time as
// the cache expiry. They are not asked about a token that is refused already, nor at the
// stage "".
func TestOcppTokenAuthServiceAppliesTheSessionRules(t *testing.T) {
	ctx := context.Background()
	const orgId = "0193b2c4-0000-7000-8000-0000000000a1"
	now := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	clock := fakeclock.NewFakePassiveClock(now)
	engine := inmemory.NewStore(clock)
	require.NoError(t, engine.SetChargeStationAuth(ctx, "aaaa.CS1", &store.ChargeStationAuth{OrgId: orgId}))
	for uid, valid := range map[string]bool{"MYRFIDCARD": true, "BLOCKEDCARD": false} {
		require.NoError(t, engine.SetToken(ctx, &store.Token{
			OrgId: orgId, CountryCode: "GB", PartyId: "TWK", Type: "RFID", Uid: uid, ContractId: "GBTWK0" + uid,
			Issuer: "Thoughtworks", Valid: valid, CacheMode: store.CacheModeAlways,
		}))
	}
	token := ocpp201.IdTokenType{Type: ocpp201.IdTokenEnumTypeISO14443, IdToken: "MYRFIDCARD"}
	expiry := now.Format(time.RFC3339)
	newService := func(rules *ruleChecker) services.OcppTokenAuthService {
		return services.OcppTokenAuthService{
			TokenStore: engine, OrgResolver: &tenancy.Resolver{Stations: engine}, Clock: clock, Registry: engine, SessionRules: rules,
		}
	}

	for name, tc := range map[string]struct {
		decision sessionrules.AuthDecision
		err      error
		want     ocpp201.AuthorizationStatusEnumType
	}{
		"over the energy limit": {decision: sessionrules.AuthDecision{Status: store.RejectStatusBlocked}, want: ocpp201.AuthorizationStatusEnumTypeBlocked},
		"refused as Invalid":    {decision: sessionrules.AuthDecision{Status: store.RejectStatusInvalid}, want: ocpp201.AuthorizationStatusEnumTypeInvalid},
		"the rules fail closed": {decision: sessionrules.AuthDecision{Status: store.RejectStatusInvalid}, err: errors.New("down"), want: ocpp201.AuthorizationStatusEnumTypeInvalid},
	} {
		t.Run(name, func(t *testing.T) {
			rules := &ruleChecker{decision: tc.decision, err: tc.err}
			service := newService(rules)

			info := service.AuthorizeAt(ctx, "aaaa.CS1", token, sessionrules.StageStartTransaction, makePtr(2))

			assert.Equal(t, tc.want, info.Status)
			assert.Equal(t, &expiry, info.CacheExpiryDateTime, "the station does not keep the refusal")
			assert.Equal(t, []ruleCheck{{orgId: orgId, stationKey: "aaaa.CS1", tokenUid: "MYRFIDCARD", stage: sessionrules.StageStartTransaction, evseId: makePtr(2)}}, rules.calls)

			// Authorize is the stage of an Authorize request
			assert.Equal(t, tc.want, service.Authorize(ctx, "aaaa.CS1", token).Status)
			assert.Equal(t, sessionrules.StageAuthorize, rules.calls[1].stage)
			assert.Nil(t, rules.calls[1].evseId)
		})
	}

	t.Run("allowed", func(t *testing.T) {
		rules := &ruleChecker{decision: sessionrules.AuthDecision{Allowed: true}}
		service := newService(rules)
		withoutRules := newService(nil)
		withoutRules.SessionRules = nil
		assert.Equal(t, withoutRules.Authorize(ctx, "aaaa.CS1", token), service.Authorize(ctx, "aaaa.CS1", token))
		assert.Len(t, rules.calls, 1)
	})

	t.Run("not asked", func(t *testing.T) {
		rules := &ruleChecker{decision: sessionrules.AuthDecision{Status: store.RejectStatusBlocked}}
		service := newService(rules)
		assert.Equal(t, ocpp201.AuthorizationStatusEnumTypeAccepted, service.AuthorizeAt(ctx, "aaaa.CS1", token, "", nil).Status, "at the stage \"\"")
		assert.Equal(t, ocpp201.AuthorizationStatusEnumTypeInvalid,
			service.Authorize(ctx, "aaaa.CS1", ocpp201.IdTokenType{Type: ocpp201.IdTokenEnumTypeISO14443, IdToken: "BLOCKEDCARD"}).Status,
			"a token that is refused already")
		assert.Equal(t, ocpp201.AuthorizationStatusEnumTypeUnknown,
			service.Authorize(ctx, "aaaa.CS1", ocpp201.IdTokenType{Type: ocpp201.IdTokenEnumTypeISO14443, IdToken: "NOTKNOWN"}).Status,
			"an unknown token")
		assert.Empty(t, rules.calls)
	})
}
