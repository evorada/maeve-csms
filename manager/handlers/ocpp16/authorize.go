// SPDX-License-Identifier: Apache-2.0

package ocpp16

import (
	"context"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
	"k8s.io/utils/clock"

	"github.com/thoughtworks/maeve-csms/manager/ocpp"
	types "github.com/thoughtworks/maeve-csms/manager/ocpp/ocpp16"
	"github.com/thoughtworks/maeve-csms/manager/services"
	"github.com/thoughtworks/maeve-csms/manager/sessionrules"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/tenancy"
)

// AuthorizeHandler answers an Authorize.req with what the token store knows about the
// idTag in the org of the charge station. An unknown idTag is accepted when the charge
// station accepts any token (allow_any_token in its registry record). At a charge station
// that may not charge (pending or decommissioned) every idTag is Invalid. A token that the
// token store accepts is refused when a session rule of the org says so (an energy limit
// that the token has reached).
type AuthorizeHandler struct {
	TokenStore store.TokenStore
	// RegistryStore holds the state and allow_any_token of the charge station. When it is
	// nil, every charge station may charge and no unknown idTag is accepted.
	RegistryStore store.ChargeStationRegistryStore
	OrgResolver   tenancy.StationOrgResolver
	Clock         clock.PassiveClock
	// SessionRules applies the session rules of the orgs. Nil: no rules apply.
	SessionRules SessionRuleChecker
	// Roaming authorizes the idTags of the eMSPs. Nil: there are none.
	Roaming services.RoamingAuthorizer
}

func (a AuthorizeHandler) HandleCall(ctx context.Context, chargeStationId string, request ocpp.Request) (ocpp.Response, error) {
	span := trace.SpanFromContext(ctx)

	req := request.(*types.AuthorizeJson)

	allowed, err := chargingAllowed(ctx, a.RegistryStore, chargeStationId)
	if err != nil {
		return nil, err
	}
	if !allowed {
		span.SetAttributes(attribute.String("request.status", idTagStatusInvalid))
		return &types.AuthorizeResponseJson{
			IdTagInfo: types.AuthorizeResponseJsonIdTagInfo{Status: types.AuthorizeResponseJsonIdTagInfoStatusInvalid},
		}, nil
	}

	auth, err := authorizeIdTag(ctx, a.TokenStore, a.RegistryStore, a.OrgResolver, a.Clock, chargeStationId, req.IdTag)
	if err != nil {
		return nil, err
	}
	authorizeRoaming(ctx, a.Roaming, chargeStationId, req.IdTag, &auth, sessionrules.StageAuthorize, nil, "")
	checkSessionRules(ctx, a.SessionRules, a.Clock, chargeStationId, &auth, sessionrules.StageAuthorize, nil)

	span.SetAttributes(attribute.String("request.status", auth.Status))

	return &types.AuthorizeResponseJson{
		IdTagInfo: types.AuthorizeResponseJsonIdTagInfo{
			Status:      types.AuthorizeResponseJsonIdTagInfoStatus(auth.Status),
			ExpiryDate:  auth.ExpiryDate,
			ParentIdTag: auth.ParentIdTag,
		},
	}, nil
}
