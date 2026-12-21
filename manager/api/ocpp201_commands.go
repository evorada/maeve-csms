// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"errors"
	"fmt"

	"github.com/thoughtworks/maeve-csms/manager/ocpp/ocpp201"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/tenancy"
)

// The types of the tokens of the token store (OCPI token types) that the CSMS issues
// itself: they are sent to an OCPP 2.0.1 charge station as Central tokens.
const (
	ocpiAppUser   = "APP_USER"
	ocpiAdHocUser = "AD_HOC_USER"
)

// idToken201 is the OCPP 2.0.1 idToken of a token that the manager sends to a charge
// station (tokenType201).
func (s *Server) idToken201(ctx context.Context, uid string) (ocpp201.IdTokenType, error) {
	tokenType, err := s.tokenType201(ctx, uid)
	if err != nil {
		return ocpp201.IdTokenType{}, err
	}
	return ocpp201.IdTokenType{IdToken: uid, Type: tokenType}, nil
}

// tokenType201 is the OCPP 2.0.1 type of the idToken of a token that the manager sends
// to an OCPP 2.0.1 charge station: Central for a token that the CSMS issues (an app user
// or an ad hoc user token of the org of the charge station), ISO14443 for any other
// token and for one that the org does not have.
func (s *Server) tokenType201(ctx context.Context, uid string) (ocpp201.IdTokenEnumType, error) {
	orgId, ok := tenancy.StationOrgFromContext(ctx)
	if !ok || orgId == "" {
		return ocpp201.IdTokenEnumTypeISO14443, nil
	}
	tok, err := s.store.LookupTokenForOrg(ctx, orgId, uid)
	if errors.Is(err, store.ErrNotImplemented) {
		return ocpp201.IdTokenEnumTypeISO14443, nil
	}
	if err != nil {
		return "", fmt.Errorf("looking up the type of token %s: %w", uid, err)
	}
	if tok != nil && (tok.Type == ocpiAppUser || tok.Type == ocpiAdHocUser) {
		return ocpp201.IdTokenEnumTypeCentral, nil
	}
	return ocpp201.IdTokenEnumTypeISO14443, nil
}

// evseOfConnector201 returns the EVSE of a connector of an OCPP 2.0.1 charge station,
// whose connector ids count within each EVSE: evseId when the caller gave one, else the
// EVSE of the asset model of the charge station that has a connector with the id. When
// no EVSE or more than one has it, the request is an invalidRequest: the caller has to
// name the EVSE.
func (s *Server) evseOfConnector201(ctx context.Context, stationKey string, evseId *int, connectorId int) (int, error) {
	if evseId != nil && *evseId > 0 {
		return *evseId, nil
	}
	evses, err := s.store.ListAssetEvsesForStation(ctx, stationKey)
	if err != nil && !errors.Is(err, store.ErrNotImplemented) {
		return 0, fmt.Errorf("looking up the EVSEs of %s: %w", stationKey, err)
	}
	var found []int
	for _, evse := range evses {
		for _, connector := range evse.Connectors {
			if connector != nil && connector.OcppConnectorId == connectorId {
				found = append(found, evse.OcppEvseId)
				break
			}
		}
	}
	if len(found) != 1 {
		return 0, invalidRequest("evseId is required: the connector ids of an OCPP 2.0.1 charge station count "+
			"within each EVSE, and %d EVSEs of the charge station have connector %d", len(found), connectorId)
	}
	return found[0], nil
}
