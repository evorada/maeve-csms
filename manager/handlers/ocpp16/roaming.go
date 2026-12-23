// SPDX-License-Identifier: Apache-2.0

package ocpp16

import (
	"context"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
	"golang.org/x/exp/slog"

	"github.com/thoughtworks/maeve-csms/manager/ocpp/ocpp201"
	"github.com/thoughtworks/maeve-csms/manager/services"
	"github.com/thoughtworks/maeve-csms/manager/sessionrules"
)

// authorizeRoaming gives an idTag that the token store does not know the answer of its
// eMSP. OCPP 1.6 has no status for a token without credit or one that may not charge
// here: they are Invalid. An idTag that no eMSP has, and one that its eMSP refuses at a
// charge station that accepts any token, keep what authorizeIdTag said. transactionId is
// the transaction that the idTag stops, "" for any other; a nil roaming knows no idTag.
func authorizeRoaming(ctx context.Context, roaming services.RoamingAuthorizer, chargeStationId, idTag string, auth *idTagAuthorization,
	stage sessionrules.Stage, connectorId *int, transactionId string) {
	if roaming == nil || auth.Token != nil {
		return
	}
	anyToken := auth.Status == idTagStatusAccepted
	info := roaming.AuthorizeRoaming(ctx, services.RoamingRequest{
		OrgId: auth.OrgId, ChargeStationId: chargeStationId,
		Token: ocpp201.IdTokenType{IdToken: idTag, Type: ocpp201.IdTokenEnumTypeISO14443},
		Stage: stage, EvseId: connectorId, TransactionId: transactionId, AnyTokenAccepted: anyToken,
	})
	if info == nil || (anyToken && info.Status != ocpp201.AuthorizationStatusEnumTypeAccepted) {
		return
	}
	switch info.Status {
	case ocpp201.AuthorizationStatusEnumTypeAccepted:
		auth.Status = idTagStatusAccepted
	case ocpp201.AuthorizationStatusEnumTypeBlocked:
		auth.Status = idTagStatusBlocked
	case ocpp201.AuthorizationStatusEnumTypeExpired:
		auth.Status = idTagStatusExpired
	default:
		auth.Status = idTagStatusInvalid
	}
	auth.ExpiryDate = info.CacheExpiryDateTime
	if group := info.GroupIdToken; group != nil {
		if len(group.IdToken) <= idTokenMaxLength {
			auth.ParentIdTag = &group.IdToken
		} else {
			slog.Warn("the group of a roaming token is too long for an OCPP 1.6 parentIdTag, leaving it out",
				slog.String("chargeStationId", chargeStationId))
		}
	}
	trace.SpanFromContext(ctx).SetAttributes(
		attribute.Bool("authorize.roaming", true), attribute.String("authorize.status", auth.Status))
}
