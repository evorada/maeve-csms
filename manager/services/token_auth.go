// SPDX-License-Identifier: Apache-2.0

package services

import (
	"context"
	"time"

	"github.com/thoughtworks/maeve-csms/manager/ocpp/ocpp201"
	"github.com/thoughtworks/maeve-csms/manager/privacy"
	"github.com/thoughtworks/maeve-csms/manager/sessionrules"
	"github.com/thoughtworks/maeve-csms/manager/stations"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/tenancy"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
	"k8s.io/utils/clock"
)

type TokenAuthService interface {
	// Authorize gives the authorisation of the token at the charge station, for an
	// Authorize request (sessionrules.StageAuthorize).
	Authorize(ctx context.Context, chargeStationId string, token ocpp201.IdTokenType) ocpp201.IdTokenInfoType
	// AuthorizeAt is Authorize at a stage of a session: the session rules apply as they
	// do there. The stage "" applies no rules. evseId is the EVSE that the token is
	// presented at; nil when that is not known.
	AuthorizeAt(ctx context.Context, chargeStationId string, token ocpp201.IdTokenType, stage sessionrules.Stage, evseId *int) ocpp201.IdTokenInfoType
}

// SessionRuleChecker applies the session rules of the orgs (*sessionrules.Evaluator).
type SessionRuleChecker interface {
	// CheckAuthorization says whether the session rules allow the authorization of a
	// stored token. When the rules cannot be evaluated it returns the error with the
	// decision of its policy, and has logged the error already.
	CheckAuthorization(ctx context.Context, orgId, stationKey string, tok *store.Token, stage sessionrules.Stage, connectorId *int) (sessionrules.AuthDecision, error)
}

// OcppTokenAuthService authorises a token with the tokens of the org that owns the
// charge station: a token that only another org has is Unknown. No token is accepted at
// a charge station that may not charge (see stations.ChargingAllowed): it is Invalid
// there.
//
// What the org of the charge station pays or whether its account is suspended plays no
// part: only the token, the charge station and the session rules decide.
type OcppTokenAuthService struct {
	TokenStore  store.TokenStore
	OrgResolver tenancy.StationOrgResolver
	Clock       clock.PassiveClock
	// Registry holds the state of the charge station. When it is nil every charge station
	// may charge.
	Registry store.ChargeStationRegistryStore
	// AllowAnyToken has a token that the token store does not know accepted at a charge
	// station that accepts any token (stations.AcceptsAnyToken: allow_any_token of its
	// record in Registry), without a cache expiry and without a group. False: such a token
	// is Unknown wherever it is presented.
	AllowAnyToken bool
	// SessionRules refuses a token that the token store accepts when a session rule of the
	// org of the charge station says so: the token is Blocked or Invalid, as the rule
	// says, with the current time as its cache expiry, so that the charge station does not
	// keep the refusal. When the rules cannot be evaluated the decision of their policy
	// stands. Nil: no rules apply.
	SessionRules SessionRuleChecker
	// Roaming authorizes a token that the token store does not know when it is one of an
	// eMSP. A charge station that accepts any token accepts one that its eMSP refuses too.
	// Nil: there are no tokens of eMSPs.
	Roaming RoamingAuthorizer
}

// Authorize authorises the token for an Authorize request.
func (o *OcppTokenAuthService) Authorize(ctx context.Context, chargeStationId string, token ocpp201.IdTokenType) ocpp201.IdTokenInfoType {
	return o.AuthorizeAt(ctx, chargeStationId, token, sessionrules.StageAuthorize, nil)
}

// AuthorizeAt authorises the token at a stage of a session.
func (o *OcppTokenAuthService) AuthorizeAt(ctx context.Context, chargeStationId string, token ocpp201.IdTokenType,
	stage sessionrules.Stage, evseId *int) ocpp201.IdTokenInfoType {
	span := trace.SpanFromContext(ctx)
	span.SetAttributes(
		attribute.String("token_auth.id", privacy.MaskTokenValue(token.IdToken)),
		attribute.String("token_auth.type", string(token.Type)))

	allowed, err := stations.ChargingAllowed(ctx, o.Registry, chargeStationId)
	if err != nil {
		span.RecordError(err)
		span.SetAttributes(attribute.String("token_auth.status", string(ocpp201.AuthorizationStatusEnumTypeUnknown)))
		return ocpp201.IdTokenInfoType{Status: ocpp201.AuthorizationStatusEnumTypeUnknown}
	}
	if !allowed {
		// a pending or decommissioned station: whatever the token, nothing may start
		span.SetAttributes(
			attribute.Bool("token_auth.charging_not_allowed", true),
			attribute.String("token_auth.status", string(ocpp201.AuthorizationStatusEnumTypeInvalid)))
		return ocpp201.IdTokenInfoType{Status: ocpp201.AuthorizationStatusEnumTypeInvalid}
	}

	var tokenInfo *ocpp201.IdTokenInfoType

	switch token.Type {
	case ocpp201.IdTokenEnumTypeNoAuthorization:
		tokenInfo = &ocpp201.IdTokenInfoType{
			Status: ocpp201.AuthorizationStatusEnumTypeAccepted,
		}
	case ocpp201.IdTokenEnumTypeCentral:
		tokenInfo = &ocpp201.IdTokenInfoType{
			Status: ocpp201.AuthorizationStatusEnumTypeAccepted,
		}
	case ocpp201.IdTokenEnumTypeLocal:
		// local auth must be implemented in a different TokenAuthService
		tokenInfo = &ocpp201.IdTokenInfoType{
			Status: ocpp201.AuthorizationStatusEnumTypeInvalid,
		}
	default:
		var foundToken *store.Token
		orgId, err := o.OrgResolver.OrgIdForStation(ctx, chargeStationId)
		if err == nil {
			foundToken, err = o.TokenStore.LookupTokenForOrg(ctx, orgId, token.IdToken)
		}
		if err != nil {
			span.RecordError(err)
			tokenInfo = &ocpp201.IdTokenInfoType{
				Status: ocpp201.AuthorizationStatusEnumTypeUnknown,
			}
		} else if foundToken == nil {
			tokenInfo = &ocpp201.IdTokenInfoType{
				Status: o.unknownTokenStatus(ctx, chargeStationId),
			}
			if roaming := o.authorizeRoaming(ctx, chargeStationId, orgId, token, stage, evseId, tokenInfo.Status); roaming != nil {
				tokenInfo = roaming
			}
		} else {
			status := ocpp201.AuthorizationStatusEnumTypeInvalid
			now := o.Clock.Now()

			if foundToken.Valid {
				status = ocpp201.AuthorizationStatusEnumTypeAccepted
				// the token is no longer accepted once its expiry time is reached
				if foundToken.ExpiresAt != nil && !now.Before(*foundToken.ExpiresAt) {
					status = ocpp201.AuthorizationStatusEnumTypeExpired
				}
			}

			// if the cache mode is never, prevent the charge station
			// from caching the token by setting its expiry time to now
			var cacheExpiryTime *string
			if foundToken.CacheMode == "NEVER" {
				expiryTime := now.Format(time.RFC3339)
				cacheExpiryTime = &expiryTime
			} else if status == ocpp201.AuthorizationStatusEnumTypeAccepted && foundToken.ExpiresAt != nil {
				// an accepted token must leave the authorisation cache when it expires
				expiryTime := foundToken.ExpiresAt.UTC().Format(time.RFC3339)
				cacheExpiryTime = &expiryTime
			}

			var groupIdToken *ocpp201.IdTokenType
			if foundToken.GroupId != nil {
				groupIdToken = &ocpp201.IdTokenType{
					Type:    ocpp201.IdTokenEnumTypeCentral,
					IdToken: *foundToken.GroupId,
				}
				span.SetAttributes(attribute.String("token_auth.group_id", privacy.MaskTokenValue(*foundToken.GroupId)))
			}

			tokenInfo = &ocpp201.IdTokenInfoType{
				Status:              status,
				GroupIdToken:        groupIdToken,
				CacheExpiryDateTime: cacheExpiryTime,
			}
			o.checkSessionRules(ctx, chargeStationId, orgId, foundToken, stage, evseId, tokenInfo)
		}
	}

	span.SetAttributes(
		attribute.String("token_auth.status", string(tokenInfo.Status)))
	return *tokenInfo
}

// unknownTokenStatus returns the status of a token that the token store does not know:
// Accepted at a charge station that accepts any token when AllowAnyToken is set, Unknown
// otherwise, and when the registry cannot be read.
func (o *OcppTokenAuthService) unknownTokenStatus(ctx context.Context, chargeStationId string) ocpp201.AuthorizationStatusEnumType {
	if !o.AllowAnyToken {
		return ocpp201.AuthorizationStatusEnumTypeUnknown
	}
	span := trace.SpanFromContext(ctx)
	allowAny, err := stations.AcceptsAnyToken(ctx, o.Registry, chargeStationId)
	if err != nil {
		span.RecordError(err)
		return ocpp201.AuthorizationStatusEnumTypeUnknown
	}
	if !allowAny {
		return ocpp201.AuthorizationStatusEnumTypeUnknown
	}
	span.SetAttributes(attribute.Bool("token_auth.allow_any_token", true))
	return ocpp201.AuthorizationStatusEnumTypeAccepted
}

// authorizeRoaming returns the answer for a token of an eMSP; nil leaves the token with
// the status of an unknown token.
func (o *OcppTokenAuthService) authorizeRoaming(ctx context.Context, chargeStationId, orgId string, token ocpp201.IdTokenType,
	stage sessionrules.Stage, evseId *int, unknown ocpp201.AuthorizationStatusEnumType) *ocpp201.IdTokenInfoType {
	if o.Roaming == nil {
		return nil
	}
	anyToken := unknown == ocpp201.AuthorizationStatusEnumTypeAccepted
	info := o.Roaming.AuthorizeRoaming(ctx, RoamingRequest{
		OrgId: orgId, ChargeStationId: chargeStationId, Token: token, Stage: stage, EvseId: evseId,
		TransactionId: transactionFrom(ctx), AnyTokenAccepted: anyToken,
	})
	if info == nil || (anyToken && info.Status != ocpp201.AuthorizationStatusEnumTypeAccepted) {
		return nil
	}
	trace.SpanFromContext(ctx).SetAttributes(attribute.Bool("token_auth.roaming", true))
	return info
}

// checkSessionRules refuses a token that the token store accepted when a session rule of
// the org says so at the stage: Blocked or Invalid, as the rule says, with the current
// time as the cache expiry. Without rules, at the stage "" and for a token that is not
// accepted nothing changes.
func (o *OcppTokenAuthService) checkSessionRules(ctx context.Context, chargeStationId, orgId string, tok *store.Token,
	stage sessionrules.Stage, evseId *int, tokenInfo *ocpp201.IdTokenInfoType) {
	if o.SessionRules == nil || stage == "" || tokenInfo.Status != ocpp201.AuthorizationStatusEnumTypeAccepted {
		return
	}
	// an error is logged by the checker, and its decision is the one for an error
	decision, _ := o.SessionRules.CheckAuthorization(ctx, orgId, chargeStationId, tok, stage, evseId)
	if decision.Allowed {
		return
	}
	tokenInfo.Status = ocpp201.AuthorizationStatusEnumTypeInvalid
	if decision.Status == store.RejectStatusBlocked {
		tokenInfo.Status = ocpp201.AuthorizationStatusEnumTypeBlocked
	}
	expiryTime := o.Clock.Now().Format(time.RFC3339)
	tokenInfo.CacheExpiryDateTime = &expiryTime
	trace.SpanFromContext(ctx).SetAttributes(attribute.String("token_auth.session_rule_status", string(tokenInfo.Status)))
}
