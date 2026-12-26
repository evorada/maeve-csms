// SPDX-License-Identifier: Apache-2.0

package render

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/thoughtworks/maeve-csms/manager/ocpi/v221"
	"github.com/thoughtworks/maeve-csms/manager/rating"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/tariffs"
)

// CdrInput is what an OCPI CDR is rendered from: the CDR of the manager, and the OCPI
// session that it is the CDR of.
type CdrInput struct {
	Party   *store.OcpiTenantParty
	Cdr     *store.Cdr
	Session *v221.Session
	// CreditReferenceId is the OCPI id of the CDR that a credit CDR takes back.
	CreditReferenceId *string
	// Tariff is the tariff that the CDR was priced with (Cdr.Tariff is the version); nil
	// for a CDR without one.
	Tariff *store.Tariff
}

// CDR renders the CDR. The token, the way it was authorized and the place come from the
// session as it was sent; the place is the snapshot of the CDR when it has one. A CDR
// without charging periods gets one with its energy and time, as OCPI asks for one at
// least. The tariff is the version that the CDR was priced with, whatever became of it.
func CDR(in CdrInput) (*v221.CDR, error) {
	c, s := in.Cdr, in.Session
	var periods []rating.ChargingPeriod
	if len(c.ChargingPeriods) > 0 && string(c.ChargingPeriods) != "null" {
		if err := json.Unmarshal(c.ChargingPeriods, &periods); err != nil {
			return nil, fmt.Errorf("the charging periods of the CDR %s: %w", c.Id, err)
		}
	}
	var tariffList []v221.Tariff
	tariffOcpiId := ""
	if in.Tariff != nil && c.Tariff != nil {
		tariff, err := tariffs.RenderOcpiTariff(in.Tariff, c.Tariff, in.Party.CountryCode, in.Party.PartyId)
		if err != nil {
			return nil, fmt.Errorf("the tariff of the CDR %s: %w", c.Id, err)
		}
		tariffList, tariffOcpiId = []v221.Tariff{*tariff}, tariff.Id
	}
	sessionId := s.Id
	credit := c.FinancialType == store.CdrFinancialTypeCredit
	out := &v221.CDR{
		CountryCode:            in.Party.CountryCode,
		PartyId:                in.Party.PartyId,
		Id:                     c.OcpiId,
		StartDateTime:          dateTime(c.StartDateTime),
		EndDateTime:            dateTime(c.EndDateTime),
		SessionId:              &sessionId,
		CdrToken:               s.CdrToken,
		AuthMethod:             s.AuthMethod,
		AuthorizationReference: s.AuthorizationReference,
		CdrLocation:            cdrLocation(c.Location, s),
		Currency:               c.Currency,
		Tariffs:                tariffList,
		ChargingPeriods:        ChargingPeriods(periods, tariffOcpiId),
		TotalCost:              price(c.TotalCost),
		TotalFixedCost:         ptr(price(c.TotalFixedCost)),
		TotalEnergy:            kwh(c.TotalEnergyWh),
		TotalEnergyCost:        ptr(price(c.TotalEnergyCost)),
		TotalTime:              hoursOf(c.TotalTimeS),
		TotalTimeCost:          ptr(price(c.TotalTimeCost)),
		TotalParkingTime:       ptr(hoursOf(c.TotalParkingS)),
		TotalParkingCost:       ptr(price(c.TotalParkingCost)),
		Credit:                 &credit,
		LastUpdated:            dateTime(c.CreatedAt),
	}
	if credit {
		out.CreditReferenceId = in.CreditReferenceId
	}
	if out.Currency == "" {
		out.Currency = s.Currency
	}
	if len(out.ChargingPeriods) == 0 {
		out.ChargingPeriods = []v221.ChargingPeriod{{StartDateTime: out.StartDateTime, Dimensions: []v221.CdrDimension{
			{Type: v221.CdrDimensionEnergy, Volume: out.TotalEnergy},
			{Type: v221.CdrDimensionTime, Volume: hoursOf(c.TotalChargingS)},
		}}}
	}
	return out, nil
}

// cdrLocation is the place of the CDR: its snapshot, or the ids that the session was sent
// with when the CDR has none. An EVSE without an eMI3 id is named by its uid.
func cdrLocation(l *store.CdrLocation, s *v221.Session) v221.CdrLocation {
	if l == nil {
		return v221.CdrLocation{Id: s.LocationId, EvseUid: s.EvseUid, EvseId: s.EvseUid, ConnectorId: s.ConnectorId}
	}
	out := v221.CdrLocation{
		Id:                 l.Id,
		Name:               l.Name,
		Address:            l.Address,
		City:               l.City,
		PostalCode:         l.PostalCode,
		State:              l.State,
		Country:            strings.ToUpper(l.Country),
		Coordinates:        v221.GeoLocation{Latitude: coordinate(l.Latitude), Longitude: coordinate(l.Longitude)},
		EvseUid:            l.EvseUid,
		EvseId:             l.EvseId,
		ConnectorId:        l.ConnectorId,
		ConnectorStandard:  v221.ConnectorType(l.ConnectorStandard),
		ConnectorFormat:    v221.ConnectorFormat(l.ConnectorFormat),
		ConnectorPowerType: v221.PowerType(l.ConnectorPowerType),
	}
	if out.Id == "" {
		out.Id = s.LocationId
	}
	if out.EvseUid == "" {
		out.EvseUid = s.EvseUid
	}
	if out.ConnectorId == "" {
		out.ConnectorId = s.ConnectorId
	}
	if out.EvseId == "" {
		out.EvseId = out.EvseUid
	}
	return out
}

func ptr[T any](v T) *T { return &v }
