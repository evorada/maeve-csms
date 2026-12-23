// SPDX-License-Identifier: Apache-2.0

package render_test

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thoughtworks/maeve-csms/manager/money"
	"github.com/thoughtworks/maeve-csms/manager/ocpi/render"
	"github.com/thoughtworks/maeve-csms/manager/ocpi/v221"
	"github.com/thoughtworks/maeve-csms/manager/rating"
	"github.com/thoughtworks/maeve-csms/manager/store"
)

var sessionParty = &store.OcpiTenantParty{Id: "party-a", OrgId: orgId, CountryCode: "DE", PartyId: "ACM"}

func sessionInput(tx *store.Transaction) render.SessionInput {
	return render.SessionInput{
		Party: sessionParty, Id: "0193b2c4-0000-7000-8000-00000000d001", Transaction: tx,
		Place:      render.SessionPlace{LocationId: "LOC-1", EvseUid: "0193b2c4-0000-7000-8000-00000000e001", ConnectorId: "1"},
		Token:      v221.CdrToken{CountryCode: "NL", PartyId: "EMS", Uid: "0102030405", Type: "RFID", ContractId: "NL-EMS-C12345678-X"},
		AuthMethod: v221.AuthMethodWhitelist, DefaultCurrency: "EUR", LastUpdated: now,
	}
}

func energyReading(at time.Time, wh float64) store.MeterValue {
	return store.MeterValue{Timestamp: at.Format(time.RFC3339), SampledValues: []store.SampledValue{{Value: wh}}}
}

func TestSessionThatRuns(t *testing.T) {
	started := now.Add(-30 * time.Minute)
	tx := &store.Transaction{ChargeStationId: stationKey, TransactionId: "tx-1", StartedAt: &started, MeterStartWh: ptr[int64](1000),
		MeterValues: []store.MeterValue{energyReading(started, 1000), energyReading(now.Add(-time.Minute), 4500)}}

	t.Run("without a price", func(t *testing.T) {
		s := render.Session(sessionInput(tx))
		validateIn(t, "session.schema.json", "Session", s)
		assert.Equal(t, v221.SessionStatusActive, s.Status)
		assert.Equal(t, started, s.StartDateTime.Time)
		assert.Nil(t, s.EndDateTime)
		assert.Equal(t, 3.5, s.Kwh, "the newest reading less the meter start")
		assert.Equal(t, "EUR", s.Currency)
		assert.Nil(t, s.TotalCost)
		assert.Empty(t, s.ChargingPeriods)
		assert.Equal(t, "DE", s.CountryCode)
		assert.Equal(t, "ACM", s.PartyId)
		assert.Equal(t, "LOC-1", s.LocationId)
		assert.Equal(t, now, s.LastUpdated.Time)
	})

	t.Run("with the cost so far", func(t *testing.T) {
		in := sessionInput(tx)
		in.Rating = &rating.Result{Currency: "CHF", TotalEnergyWh: 3512, ChargingPeriods: []rating.ChargingPeriod{
			{StartDateTime: started, TariffId: "TARIFF-1", Dimensions: []rating.Dimension{{Type: "ENERGY", Volume: 3.51234}, {Type: "TIME", Volume: 0.5}}},
			{StartDateTime: now, Dimensions: nil},
		}, Breakdown: rating.PriceBreakdown{Total: money.Price{ExclVat: 12345, InclVat: 14691}}}
		assert.Nil(t, render.Session(in).ChargingPeriods[0].TariffId, "a tariff that the peer cannot read is left out")
		in.TariffOcpiId = "REGULAR"
		s := render.Session(in)
		validateIn(t, "session.schema.json", "Session", s)
		assert.Equal(t, "CHF", s.Currency)
		assert.Equal(t, 3.512, s.Kwh)
		require.Len(t, s.ChargingPeriods, 1, "a period without dimensions is left out")
		assert.Equal(t, "REGULAR", *s.ChargingPeriods[0].TariffId, "the OCPI id of the tariff, not our own")
		assert.Equal(t, []v221.CdrDimension{{Type: v221.CdrDimensionEnergy, Volume: 3.5123}, {Type: v221.CdrDimensionTime, Volume: 0.5}},
			s.ChargingPeriods[0].Dimensions)
		require.NotNil(t, s.TotalCost)
		assert.Equal(t, 1.2345, s.TotalCost.ExclVat)
		assert.Equal(t, 1.4691, *s.TotalCost.InclVat)
	})
}

func TestSessionThatEnded(t *testing.T) {
	started, stopped := now.Add(-time.Hour), now.Add(-10*time.Minute)
	tx := &store.Transaction{ChargeStationId: stationKey, TransactionId: "tx-1", StartedAt: &started, StoppedAt: &stopped,
		EnergyWh: ptr[int64](7250), EndedSeqNo: 3}
	s := render.Session(sessionInput(tx))
	validateIn(t, "session.schema.json", "Session", s)
	assert.Equal(t, v221.SessionStatusCompleted, s.Status)
	require.NotNil(t, s.EndDateTime)
	assert.Equal(t, stopped, s.EndDateTime.Time)
	assert.Equal(t, 7.25, s.Kwh)

	t.Run("without the time of its end", func(t *testing.T) {
		tx := &store.Transaction{ChargeStationId: stationKey, TransactionId: "tx-2", EndedSeqNo: 2}
		s := render.Session(sessionInput(tx))
		validateIn(t, "session.schema.json", "Session", s)
		assert.Equal(t, v221.SessionStatusCompleted, s.Status)
		assert.Equal(t, now, s.EndDateTime.Time, "the time of the last change")
		assert.Equal(t, now, s.StartDateTime.Time)
		assert.Zero(t, s.Kwh)
	})
}

func TestPatchOfASession(t *testing.T) {
	started := now.Add(-30 * time.Minute)
	in := sessionInput(&store.Transaction{ChargeStationId: stationKey, TransactionId: "tx-1", StartedAt: &started, EnergyWh: ptr[int64](1500)})
	in.Rating = &rating.Result{Currency: "EUR", TotalEnergyWh: 1500, ChargingPeriods: []rating.ChargingPeriod{
		{StartDateTime: started, Dimensions: []rating.Dimension{{Type: "ENERGY", Volume: 1.5}}}}}
	patch := render.PatchOf(render.Session(in))
	validateIn(t, "session.schema.json", "SessionPatch", patch)
	doc, err := json.Marshal(patch)
	require.NoError(t, err)
	var fields map[string]any
	require.NoError(t, json.Unmarshal(doc, &fields))
	assert.ElementsMatch(t, []string{"kwh", "total_cost", "status", "last_updated"}, keysOf(fields),
		"no charging periods, and no end before the session ended")
}

func keysOf(m map[string]any) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

func storedSession(t *testing.T) *v221.Session {
	t.Helper()
	started, stopped := now.Add(-time.Hour), now.Add(-10*time.Minute)
	return render.Session(sessionInput(&store.Transaction{ChargeStationId: stationKey, TransactionId: "tx-1",
		StartedAt: &started, StoppedAt: &stopped, EnergyWh: ptr[int64](7250), EndedSeqNo: 3}))
}

func nativeCdr(t *testing.T) *store.Cdr {
	t.Helper()
	periods, err := json.Marshal([]rating.ChargingPeriod{{StartDateTime: now.Add(-time.Hour), TariffId: "TARIFF-1",
		Dimensions: []rating.Dimension{{Type: "ENERGY", Volume: 7.25}, {Type: "TIME", Volume: 0.8333}}}})
	require.NoError(t, err)
	return &store.Cdr{
		Id: "0193b2c4-0000-7000-8000-00000000f001", OrgId: orgId, OcpiId: "0193b2c4000070008000000000000f001",
		StationKey: stationKey, TransactionId: "tx-1", FinancialType: store.CdrFinancialTypeDebit,
		StartDateTime: now.Add(-time.Hour), EndDateTime: now.Add(-10 * time.Minute), Currency: "EUR",
		Location: &store.CdrLocation{Id: "LOC-1", Name: ptr("Example Garage"), Address: "Example Street 1", City: "Exampletown",
			Country: "deu", Latitude: "52.520000", Longitude: "13.405000", EvseUid: "0193b2c4-0000-7000-8000-00000000e001",
			EvseId: "DE*ACM*E1", ConnectorId: "1", ConnectorStandard: "IEC_62196_T2", ConnectorFormat: "SOCKET",
			ConnectorPowerType: "AC_3_PHASE", TimeZone: "Europe/Berlin", StationId: "CP001"},
		ChargingPeriods: periods, TotalEnergyWh: 7250, TotalTimeS: 3000, TotalChargingS: 3000,
		TotalCost: money.Price{ExclVat: 21750, InclVat: 25883}, TotalEnergyCost: money.Price{ExclVat: 21750, InclVat: 25883},
		CreatedAt: now,
	}
}

func TestCdr(t *testing.T) {
	session := storedSession(t)
	cdr, err := render.CDR(render.CdrInput{Party: sessionParty, Cdr: nativeCdr(t), Session: session})
	require.NoError(t, err)
	validateIn(t, "cdr.schema.json", "CDR", cdr)
	assert.Equal(t, "0193b2c4000070008000000000000f001", cdr.Id)
	assert.Equal(t, session.Id, *cdr.SessionId)
	assert.Equal(t, session.CdrToken, cdr.CdrToken)
	assert.Equal(t, v221.AuthMethodWhitelist, cdr.AuthMethod)
	assert.Equal(t, "DEU", cdr.CdrLocation.Country)
	assert.Equal(t, "DE*ACM*E1", cdr.CdrLocation.EvseId)
	assert.Equal(t, 7.25, cdr.TotalEnergy)
	assert.Equal(t, 0.8333, cdr.TotalTime)
	assert.Equal(t, 2.175, cdr.TotalCost.ExclVat)
	assert.Equal(t, 2.5883, *cdr.TotalCost.InclVat)
	require.Len(t, cdr.ChargingPeriods, 1)
	assert.Nil(t, cdr.ChargingPeriods[0].TariffId)
	assert.Nil(t, cdr.Tariffs, "a CDR that was priced without a tariff has none")
	assert.False(t, *cdr.Credit)
	assert.Nil(t, cdr.CreditReferenceId)
	assert.Equal(t, now, cdr.LastUpdated.Time)

	t.Run("the tariff that the CDR was priced with", func(t *testing.T) {
		c := nativeCdr(t)
		c.Tariff = &store.TariffVersion{Version: 1, Currency: "EUR", CreatedAt: now.Add(-48 * time.Hour),
			Elements: []store.TariffElement{{PriceComponents: []store.PriceComponent{{Type: store.PriceComponentEnergy, Price: 3000, StepSize: 1}}}}}
		cdr, err := render.CDR(render.CdrInput{Party: sessionParty, Cdr: c, Session: session,
			Tariff: &store.Tariff{Id: "TARIFF-1", OcpiId: "REGULAR", CurrentVersion: 2, DeletedAt: ptr(now)}})
		require.NoError(t, err)
		validateIn(t, "cdr.schema.json", "CDR", cdr)
		require.Len(t, cdr.Tariffs, 1, "also when the tariff has a newer version or is deleted since")
		tariff := cdr.Tariffs[0]
		assert.Equal(t, []string{"DE", "ACM", "REGULAR"}, []string{tariff.CountryCode, tariff.PartyId, tariff.Id})
		assert.Equal(t, 0.3, tariff.Elements[0].PriceComponents[0].Price)
		assert.Equal(t, now.Add(-48*time.Hour), tariff.LastUpdated.Time)
		assert.Equal(t, "REGULAR", *cdr.ChargingPeriods[0].TariffId)
	})

	t.Run("a credit CDR names the CDR it takes back", func(t *testing.T) {
		credit := nativeCdr(t)
		credit.Id, credit.OcpiId, credit.FinancialType = "0193b2c4-0000-7000-8000-00000000f002", "0193b2c4000070008000000000000f002", store.CdrFinancialTypeCredit
		credit.TotalCost = money.Price{ExclVat: -21750, InclVat: -25883}
		original := "0193b2c4000070008000000000000f001"
		cdr, err := render.CDR(render.CdrInput{Party: sessionParty, Cdr: credit, Session: session, CreditReferenceId: &original})
		require.NoError(t, err)
		validateIn(t, "cdr.schema.json", "CDR", cdr)
		assert.True(t, *cdr.Credit)
		assert.Equal(t, original, *cdr.CreditReferenceId)
		assert.Equal(t, -2.175, cdr.TotalCost.ExclVat)
	})

	t.Run("a CDR without charging periods gets one", func(t *testing.T) {
		c := nativeCdr(t)
		c.ChargingPeriods = nil
		cdr, err := render.CDR(render.CdrInput{Party: sessionParty, Cdr: c, Session: session})
		require.NoError(t, err)
		validateIn(t, "cdr.schema.json", "CDR", cdr)
		require.Len(t, cdr.ChargingPeriods, 1)
		assert.Equal(t, cdr.StartDateTime, cdr.ChargingPeriods[0].StartDateTime)
		assert.Equal(t, []v221.CdrDimension{{Type: v221.CdrDimensionEnergy, Volume: 7.25}, {Type: v221.CdrDimensionTime, Volume: 0.8333}},
			cdr.ChargingPeriods[0].Dimensions)
	})

	t.Run("an EVSE without an eMI3 id is named by its uid", func(t *testing.T) {
		c := nativeCdr(t)
		c.Location.EvseId = ""
		cdr, err := render.CDR(render.CdrInput{Party: sessionParty, Cdr: c, Session: session})
		require.NoError(t, err)
		assert.Equal(t, c.Location.EvseUid, cdr.CdrLocation.EvseId)
	})

	t.Run("charging periods that cannot be read are an error", func(t *testing.T) {
		c := nativeCdr(t)
		c.ChargingPeriods = json.RawMessage(`{"not":"a list"}`)
		_, err := render.CDR(render.CdrInput{Party: sessionParty, Cdr: c, Session: session})
		assert.Error(t, err)
	})
}
