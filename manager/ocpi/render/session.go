// SPDX-License-Identifier: Apache-2.0

package render

import (
	"math"
	"time"

	"github.com/thoughtworks/maeve-csms/manager/money"
	"github.com/thoughtworks/maeve-csms/manager/ocpi/v221"
	"github.com/thoughtworks/maeve-csms/manager/rating"
	"github.com/thoughtworks/maeve-csms/manager/store"
)

// SessionPlace is where a session takes place, with the OCPI ids that the locations
// module publishes.
type SessionPlace struct {
	LocationId  string // AssetLocation.OcpiId
	EvseUid     string // AssetEvse.Id
	ConnectorId string // AssetConnector.OcpiId
}

// SessionInput is what an OCPI session is rendered from: the transaction is the source of
// truth, the rest comes from the attribution of its token and from the rating.
type SessionInput struct {
	Party                  *store.OcpiTenantParty
	Id                     string // the OCPI session id
	Transaction            *store.Transaction
	Place                  SessionPlace
	Token                  v221.CdrToken
	AuthMethod             v221.AuthMethod
	AuthorizationReference *string
	// Rating is the cost so far, or the final cost of a session that ended; nil when the
	// session has no price.
	Rating *rating.Result
	// TariffOcpiId is the OCPI id of the tariff of the rating; "" when it has none or the
	// peer does not see it.
	TariffOcpiId string
	// DefaultCurrency is the currency of a session without a price.
	DefaultCurrency string
	// LastUpdated is the time of the last change; it is also the end of a session that
	// ended without a time of its end.
	LastUpdated time.Time
}

// Ended reports whether the record of a transaction says that it has ended.
func Ended(tx *store.Transaction) bool {
	return tx.StoppedAt != nil || tx.EndedSeqNo > 0
}

// Session renders the session. Its status is COMPLETED once the transaction has ended,
// else ACTIVE.
func Session(in SessionInput) *v221.Session {
	tx := in.Transaction
	start, stop, startKnown := rating.TransactionTimes(tx)
	if !startKnown {
		start = in.LastUpdated
	}
	out := &v221.Session{
		CountryCode:            in.Party.CountryCode,
		PartyId:                in.Party.PartyId,
		Id:                     in.Id,
		StartDateTime:          dateTime(start),
		Kwh:                    kwh(sessionEnergyWh(tx, in.Rating)),
		CdrToken:               in.Token,
		AuthMethod:             in.AuthMethod,
		AuthorizationReference: in.AuthorizationReference,
		LocationId:             in.Place.LocationId,
		EvseUid:                in.Place.EvseUid,
		ConnectorId:            in.Place.ConnectorId,
		Currency:               in.DefaultCurrency,
		Status:                 v221.SessionStatusActive,
		LastUpdated:            dateTime(in.LastUpdated),
	}
	if Ended(tx) {
		out.Status = v221.SessionStatusCompleted
		end := in.LastUpdated
		if stop != nil {
			end = *stop
		}
		endTime := dateTime(end)
		out.EndDateTime = &endTime
	}
	if r := in.Rating; r != nil {
		if r.Currency != "" {
			out.Currency = r.Currency
		}
		out.ChargingPeriods = ChargingPeriods(r.ChargingPeriods, in.TariffOcpiId)
		total := price(r.Breakdown.Total)
		out.TotalCost = &total
	}
	return out
}

// PatchOf is what a PATCH of the session sends.
func PatchOf(s *v221.Session) v221.SessionPatch {
	return v221.SessionPatch{Kwh: s.Kwh, TotalCost: s.TotalCost, Status: s.Status, EndDateTime: s.EndDateTime, LastUpdated: s.LastUpdated}
}

// sessionEnergyWh is the energy of the session: what the rating worked out, else the
// energy of an ended transaction, else the newest reading of the energy register less
// the meter start (less the first reading when the meter start is not known).
func sessionEnergyWh(tx *store.Transaction, r *rating.Result) int64 {
	switch {
	case r != nil:
		return r.TotalEnergyWh
	case tx.EnergyWh != nil && *tx.EnergyWh >= 0:
		return *tx.EnergyWh
	case tx.MeterStartWh != nil && tx.MeterStopWh != nil && *tx.MeterStopWh >= *tx.MeterStartWh:
		return *tx.MeterStopWh - *tx.MeterStartWh
	}
	var first, last *int64
	for _, mv := range tx.MeterValues {
		wh, ok := mv.EnergyRegisterWh()
		if !ok {
			continue
		}
		if first == nil {
			first = &wh
		}
		last = &wh
	}
	if last == nil {
		return 0
	}
	base := *first
	if tx.MeterStartWh != nil {
		base = *tx.MeterStartWh
	}
	return max(*last-base, 0)
}

// ChargingPeriods renders the charging periods of a rating. Their tariff is the one of the
// rating, which the peer knows by its OCPI id; "" leaves it out.
func ChargingPeriods(periods []rating.ChargingPeriod, tariffOcpiId string) []v221.ChargingPeriod {
	out := make([]v221.ChargingPeriod, 0, len(periods))
	for _, p := range periods {
		period := v221.ChargingPeriod{StartDateTime: dateTime(p.StartDateTime), Dimensions: []v221.CdrDimension{}}
		if p.TariffId != "" && tariffOcpiId != "" {
			period.TariffId = &tariffOcpiId
		}
		for _, d := range p.Dimensions {
			period.Dimensions = append(period.Dimensions, v221.CdrDimension{Type: v221.CdrDimensionType(d.Type), Volume: round4(d.Volume)})
		}
		if len(period.Dimensions) > 0 {
			out = append(out, period)
		}
	}
	return out
}

func dateTime(t time.Time) v221.DateTime {
	return v221.DateTime{Time: t.UTC().Truncate(time.Second)}
}

// round4 rounds to the 4 decimals that OCPI numbers are sent with.
func round4(f float64) float64 {
	return math.Round(f*10000) / 10000
}

func kwh(wh int64) float64 {
	return round4(float64(wh) / 1000)
}

func hoursOf(seconds int64) float64 {
	return round4(float64(seconds) / 3600)
}

// amount is an amount of money as an OCPI number (it has 4 decimals already).
func amount(a money.Amount) float64 {
	return round4(float64(a) / 10000)
}

func price(p money.Price) v221.Price {
	inclVat := amount(p.InclVat)
	return v221.Price{ExclVat: amount(p.ExclVat), InclVat: &inclVat}
}
