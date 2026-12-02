// SPDX-License-Identifier: Apache-2.0

package storetest

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/thoughtworks/maeve-csms/manager/money"
	"github.com/thoughtworks/maeve-csms/manager/store"
)

// sessionStation is a charge station of orgB in the tests of the transaction list, next
// to the two charge stations of orgA of the asset tests.
const sessionStation = "m3x9.CP001"

// listedSession stores a transaction of the charge station that started so many minutes
// after cdrStart on the EVSE, for the token, and ended so many minutes after cdrStart when
// stopMinutes is not negative.
func listedSession(t *testing.T, s store.Engine, stationKey, transactionId, tokenUid string, evseId, startMinutes, stopMinutes int) {
	t.Helper()
	ctx := context.Background()
	start := cdrStart.Add(time.Duration(startMinutes) * time.Minute)
	require.NoError(t, s.CreateTransaction(ctx, stationKey, transactionId, tokenUid, "ISO14443",
		[]store.MeterValue{analysisMeterValue(start, 100_000)}, 0, false))
	require.NoError(t, s.UpdateTransactionDetails(ctx, stationKey, transactionId, &store.TransactionDetails{
		StartedAt: &start, ConnectorId: &evseId, EvseId: &evseId, MeterStartWh: ptr(int64(100_000)),
	}))
	if stopMinutes < 0 {
		return
	}
	stop := cdrStart.Add(time.Duration(stopMinutes) * time.Minute)
	require.NoError(t, s.EndTransaction(ctx, stationKey, transactionId, tokenUid, "ISO14443",
		[]store.MeterValue{analysisMeterValue(stop, 111_000)}, 1))
	require.NoError(t, s.UpdateTransactionDetails(ctx, stationKey, transactionId, &store.TransactionDetails{
		StoppedAt: &stop, MeterStopWh: ptr(int64(111_000)), EnergyWh: ptr(int64(11_000)),
	}))
}

func recordKeys(records []*store.TransactionRecord) []string {
	keys := make([]string, len(records))
	for i, record := range records {
		keys[i] = record.Transaction.ChargeStationId + "/" + record.Transaction.TransactionId
	}
	return keys
}

// TestQueryTransactions is the contract of TransactionStore.QueryTransactions. newStore
// returns an empty store.
func TestQueryTransactions(t *testing.T, newStore func(t *testing.T) store.Engine) {
	ctx := context.Background()
	at := func(minutes int) time.Time { return cdrStart.Add(time.Duration(minutes) * time.Minute) }
	query := func(t *testing.T, s store.Engine, q store.TransactionQuery) []*store.TransactionRecord {
		t.Helper()
		if q.OrgIds == nil {
			q.OrgIds = []string{orgA}
		}
		q.Page.Limit = 100
		records, next, err := s.QueryTransactions(ctx, q)
		require.NoError(t, err)
		require.Empty(t, next)
		require.NotNil(t, records)
		return records
	}

	// the transactions of the tests: two charge stations of orgA with an EVSE each at two
	// locations, and a charge station of orgB
	setup := func(t *testing.T) (s store.Engine, plaza, garage *store.AssetLocation) {
		t.Helper()
		s = newStore(t)
		registerAssetStations(t, s)
		registerStation(t, s, sessionStation, orgB)
		plaza = createAssetLocation(t, s, testAssetLocation("Plaza"))
		other := testAssetLocation("Garage")
		other.OcpiId = "GARAGE"
		garage = createAssetLocation(t, s, other)
		createAssetEvse(t, s, testAssetEvse(plaza.Id, assetStationA, 1, 1))
		createAssetEvse(t, s, testAssetEvse(garage.Id, assetStationB, 1, 1))

		listedSession(t, s, assetStationA, "tx-1", "TAG1", 1, 0, 30)
		listedSession(t, s, assetStationA, "tx-2", "TAG2", 1, 60, 90)
		listedSession(t, s, assetStationA, "tx-3", "TAG1", 2, 120, -1) // an EVSE that the asset model does not have
		listedSession(t, s, assetStationB, "tx-1", "TAG1", 1, 60, 75)  // the id of a transaction of the other charge station
		listedSession(t, s, assetStationB, "tx-9", "tag1", 1, 180, -1)
		listedSession(t, s, sessionStation, "tx-b", "TAG1", 1, 60, 80)
		return s, plaza, garage
	}
	const (
		a1, a2, a3 = assetStationA + "/tx-1", assetStationA + "/tx-2", assetStationA + "/tx-3"
		b1, b9     = assetStationB + "/tx-1", assetStationB + "/tx-9"
		ofB        = sessionStation + "/tx-b"
	)

	t.Run("the transactions of the orgs, the one that started last first", func(t *testing.T) {
		s, plaza, garage := setup(t)

		records := query(t, s, store.TransactionQuery{})
		// two started at the same time: the charge station decides, the last first
		assert.Equal(t, []string{b9, a3, b1, a2, a1}, recordKeys(records))
		assert.Equal(t, []string{ofB}, recordKeys(query(t, s, store.TransactionQuery{OrgIds: []string{orgB}})))
		assert.Equal(t, []string{b9, a3, ofB, b1, a2, a1}, recordKeys(query(t, s, store.TransactionQuery{OrgIds: []string{strings.ToUpper(orgB), orgA}})))
		assert.Empty(t, query(t, s, store.TransactionQuery{OrgIds: []string{"0193b2c4-0000-7000-8000-0000000000c3"}}))

		// what a record has: the transaction without its meter values, and its location
		byKey := map[string]*store.TransactionRecord{}
		for _, record := range records {
			byKey[record.Transaction.ChargeStationId+"/"+record.Transaction.TransactionId] = record
		}
		first := byKey[a1]
		assert.Nil(t, first.Transaction.MeterValues)
		assert.Equal(t, "TAG1", first.Transaction.IdToken)
		assert.Equal(t, orgA, first.Transaction.OrgId)
		assert.Equal(t, ptr(at(0)), first.Transaction.StartedAt)
		assert.Equal(t, ptr(at(30)), first.Transaction.StoppedAt)
		assert.Equal(t, ptr(1), first.Transaction.EvseId)
		assert.Equal(t, ptr(int64(11_000)), first.Transaction.EnergyWh)
		assert.Positive(t, first.Transaction.EndedSeqNo, "it has ended")
		assert.Equal(t, &plaza.Id, first.LocationId)
		assert.Equal(t, &garage.Id, byKey[b1].LocationId)
		assert.Nil(t, byKey[a3].LocationId, "no EVSE of the asset model")
		running := byKey[b9]
		assert.Zero(t, running.Transaction.EndedSeqNo)
		assert.Nil(t, running.Transaction.StoppedAt)
		assert.Equal(t, ptr(at(180)), running.Transaction.StartedAt)
		for key, record := range byKey {
			assert.Nil(t, record.CdrId, key)
		}

		// nothing of the store is given away with a record
		first.Transaction.IdToken = "changed"
		assert.Equal(t, "TAG1", query(t, s, store.TransactionQuery{StationKey: ptr(assetStationA), TokenUid: ptr("TAG1"), To: ptr(at(1))})[0].Transaction.IdToken)
	})

	t.Run("the list is filtered", func(t *testing.T) {
		s, plaza, garage := setup(t)
		for name, tc := range map[string]struct {
			q    store.TransactionQuery
			want []string
		}{
			"of a charge station":                      {store.TransactionQuery{StationKey: ptr(assetStationA)}, []string{a3, a2, a1}},
			"of a charge station of another org":       {store.TransactionQuery{StationKey: ptr(sessionStation)}, []string{}},
			"of a charge station that is none":         {store.TransactionQuery{StationKey: ptr("k7f2.CP999")}, []string{}},
			"at a location":                            {store.TransactionQuery{LocationId: &plaza.Id}, []string{a2, a1}},
			"at another location":                      {store.TransactionQuery{LocationId: &garage.Id}, []string{b9, b1}},
			"at a location, however its id is written": {store.TransactionQuery{LocationId: ptr(strings.ToUpper(plaza.Id))}, []string{a2, a1}},
			"at a location without EVSEs":              {store.TransactionQuery{LocationId: ptr(testAssetId(77))}, []string{}},
			"at a location that is none":               {store.TransactionQuery{LocationId: ptr("not-a-uuid")}, []string{}},
			"that run":                                 {store.TransactionQuery{Status: ptr(store.TransactionStatusActive)}, []string{b9, a3}},
			"that have ended":                          {store.TransactionQuery{Status: ptr(store.TransactionStatusCompleted)}, []string{b1, a2, a1}},
			"of a token":                               {store.TransactionQuery{TokenUid: ptr("TAG1")}, []string{a3, b1, a1}},
			"of a token, as it is written":             {store.TransactionQuery{TokenUid: ptr("tag1")}, []string{b9}},
			"of a token that is none":                  {store.TransactionQuery{TokenUid: ptr("TAG")}, []string{}},
			"from a start, which is in":                {store.TransactionQuery{From: ptr(at(120))}, []string{b9, a3}},
			"to a start, which is out":                 {store.TransactionQuery{To: ptr(at(60))}, []string{a1}},
			"in a period":                              {store.TransactionQuery{From: ptr(at(60)), To: ptr(at(180))}, []string{a3, b1, a2}},
			"in a period of another time zone": {store.TransactionQuery{
				From: ptr(at(60).In(time.FixedZone("CEST", 7200))), To: ptr(at(180).In(time.FixedZone("EST", -5*3600))),
			}, []string{a3, b1, a2}},
			"in an empty period": {store.TransactionQuery{From: ptr(at(60)), To: ptr(at(60))}, []string{}},
			"every filter together": {store.TransactionQuery{
				StationKey: ptr(assetStationA), LocationId: &plaza.Id, Status: ptr(store.TransactionStatusCompleted), TokenUid: ptr("TAG2"),
				From: ptr(at(60)), To: ptr(at(61)),
			}, []string{a2}},
		} {
			assert.Equal(t, tc.want, recordKeys(query(t, s, tc.q)), name)
		}

		_, _, err := s.QueryTransactions(ctx, store.TransactionQuery{OrgIds: []string{orgA}, Status: ptr("all")})
		assert.Error(t, err, "a status that is none")
		_, _, err = s.QueryTransactions(ctx, store.TransactionQuery{OrgIds: []string{"org-a"}})
		assert.Error(t, err, "an org id that is not a UUID")
		records, next, err := s.QueryTransactions(ctx, store.TransactionQuery{})
		require.NoError(t, err)
		assert.Empty(t, records, "no org lists nothing")
		assert.NotNil(t, records)
		assert.Empty(t, next)
	})

	t.Run("a transaction stays with its org, and its location is one of that org", func(t *testing.T) {
		s, _, _ := setup(t)
		// the charge station of orgB gets an EVSE of orgA, as a charge station has after
		// it moved: its transactions of before are not at a location of the other org
		elsewhere := createAssetLocation(t, s, &store.AssetLocation{
			OrgId: orgA, PartyRef: assetPartyA, OcpiId: "ELSEWHERE", Address: "Calle Mayor 2", City: "Madrid", Country: "ESP",
			Latitude: "40.416775", Longitude: "-3.703790", TimeZone: "Europe/Madrid",
		})
		createAssetEvse(t, s, testAssetEvse(elsewhere.Id, sessionStation, 1, 1))

		records := query(t, s, store.TransactionQuery{OrgIds: []string{orgB}})
		require.Equal(t, []string{ofB}, recordKeys(records))
		assert.Equal(t, orgB, records[0].Transaction.OrgId)
		assert.Nil(t, records[0].LocationId, "the EVSE belongs to another org than the transaction")
		assert.Empty(t, query(t, s, store.TransactionQuery{OrgIds: []string{orgB}, LocationId: &elsewhere.Id}))
		assert.Empty(t, query(t, s, store.TransactionQuery{LocationId: &elsewhere.Id}), "and the org of the EVSE has no transaction there")
		assert.Empty(t, query(t, s, store.TransactionQuery{StationKey: ptr(sessionStation)}), "nor at the charge station")
	})

	t.Run("the debit CDR of a transaction that stands", func(t *testing.T) {
		s, _, _ := setup(t)
		cdrOf := func(t *testing.T, key string) *string {
			t.Helper()
			for _, record := range query(t, s, store.TransactionQuery{}) {
				if record.Transaction.ChargeStationId+"/"+record.Transaction.TransactionId == key {
					return record.CdrId
				}
			}
			require.Fail(t, "no such transaction", key)
			return nil
		}

		first := createCdr(t, s, testCdr(assetStationA, "tx-1"))
		assert.Equal(t, &first.Id, cdrOf(t, a1))
		assert.Nil(t, cdrOf(t, b1), "the transaction of another charge station with the same id")
		assert.Nil(t, cdrOf(t, a2))

		// a correction: the new debit CDR stands
		credit, next := correctionOf(first)
		require.NoError(t, s.CreateCdrCorrection(ctx, credit, next))
		assert.Equal(t, &next.Id, cdrOf(t, a1))
		// corrected again, and then only taken back: no CDR stands
		credit, last := correctionOf(next)
		require.NoError(t, s.CreateCdrCorrection(ctx, credit, last))
		assert.Equal(t, &last.Id, cdrOf(t, a1))
		credit, _ = correctionOf(last)
		require.NoError(t, s.CreateCdrCorrection(ctx, credit, nil))
		assert.Nil(t, cdrOf(t, a1))
	})

	t.Run("the list comes in pages, also of transactions that started at the same time", func(t *testing.T) {
		s := newStore(t)
		registerAssetStations(t, s)
		// nine transactions, six of which started at the same time at two charge stations
		var want []string
		listedSession(t, s, assetStationA, "tx-late", "TAG1", 1, 50, -1)
		want = append(want, assetStationA+"/tx-late")
		for _, stationKey := range []string{assetStationB, assetStationA} {
			for _, id := range []string{"tx-c", "tx-b", "tx-a"} {
				want = append(want, stationKey+"/"+id)
			}
		}
		for _, key := range []string{want[5], want[2], want[4], want[1], want[6], want[3]} {
			stationKey, id, _ := strings.Cut(key, "/")
			listedSession(t, s, stationKey, id, "TAG1", 1, 20, -1)
		}
		listedSession(t, s, assetStationB, "tx-early", "TAG1", 1, 10, 15)
		listedSession(t, s, assetStationA, "tx-early", "TAG1", 1, 10, 15)
		want = append(want, assetStationB+"/tx-early", assetStationA+"/tx-early")

		for _, limit := range []int{1, 2, 3, 4, 8, 9, 10} {
			var got []string
			cursor := ""
			for pages := 0; ; pages++ {
				require.Less(t, pages, 12, "limit %d", limit)
				records, next, err := s.QueryTransactions(ctx, store.TransactionQuery{
					OrgIds: []string{orgA}, Page: store.PageRequest{Limit: limit, Cursor: cursor},
				})
				require.NoError(t, err)
				got = append(got, recordKeys(records)...)
				if next == "" {
					break
				}
				assert.Len(t, records, limit, "a page before the last one is full")
				cursor = next
			}
			assert.Equal(t, want, got, "limit %d", limit)
		}

		// a filter holds on every page
		records, next, err := s.QueryTransactions(ctx, store.TransactionQuery{
			OrgIds: []string{orgA}, StationKey: ptr(assetStationA), Page: store.PageRequest{Limit: 3},
		})
		require.NoError(t, err)
		assert.Equal(t, []string{assetStationA + "/tx-late", assetStationA + "/tx-c", assetStationA + "/tx-b"}, recordKeys(records))
		records, next, err = s.QueryTransactions(ctx, store.TransactionQuery{
			OrgIds: []string{orgA}, StationKey: ptr(assetStationA), Page: store.PageRequest{Limit: 3, Cursor: next},
		})
		require.NoError(t, err)
		assert.Equal(t, []string{assetStationA + "/tx-a", assetStationA + "/tx-early"}, recordKeys(records))
		assert.Empty(t, next)

		// the default and the largest page
		records, _, err = s.QueryTransactions(ctx, store.TransactionQuery{OrgIds: []string{orgA}})
		require.NoError(t, err)
		assert.Len(t, records, 9)

		for _, cursor := range []string{"%%%", "bm90LWEtY3Vyc29y", store.EncodeCursor(testAssetId(1)), store.EncodeCdrCursor(cdrStart, testAssetId(1))} {
			_, _, err := s.QueryTransactions(ctx, store.TransactionQuery{OrgIds: []string{orgA}, Page: store.PageRequest{Cursor: cursor}})
			assert.ErrorIs(t, err, store.ErrInvalidCursor, cursor)
		}
	})
}

// TestCdrSummary is the contract of CdrStore.SummarizeCdrs, and of the filters of the
// CDRs by the time at which they were stored and by having no issuer. newStore returns
// an empty store.
func TestCdrSummary(t *testing.T, newStore func(t *testing.T) store.Engine) {
	ctx := context.Background()
	at := func(minutes int) time.Time { return cdrStart.Add(time.Duration(minutes) * time.Minute) }
	issuer := func(countryCode, partyId string) store.CdrToken {
		return store.CdrToken{Uid: "04" + countryCode + partyId, Type: "RFID", ContractId: countryCode + "-" + partyId + "-C1", CountryCode: countryCode, PartyId: partyId}
	}
	add := func(t *testing.T, s store.Engine, name string, minutes int, token store.CdrToken, exclVat, inclVat money.Amount, energyWh int64, change func(cdr *store.Cdr)) *store.Cdr {
		t.Helper()
		cdr := testCdr(cdrStation, name)
		cdr.OcpiId = name
		cdr.StartDateTime, cdr.EndDateTime = at(minutes), at(minutes+30)
		cdr.Token = token
		cdr.TotalCost = money.Price{ExclVat: exclVat, InclVat: inclVat}
		cdr.TotalEnergyWh = energyWh
		if change != nil {
			change(cdr)
		}
		return createCdr(t, s, cdr)
	}
	row := func(countryCode, partyId, currency string, count int64, exclVat, inclVat money.Amount, energyWh int64) store.CdrSummaryRow {
		return store.CdrSummaryRow{
			EmspCountryCode: countryCode, EmspPartyId: partyId, Currency: currency, CdrCount: count,
			Total: money.Price{ExclVat: exclVat, InclVat: inclVat}, TotalEnergyWh: energyWh,
		}
	}

	t.Run("the sums for each issuer and currency, the row with the most CDRs first", func(t *testing.T) {
		s := newStore(t)
		abc, xyz := issuer("ES", "ABC"), issuer("de", "xyz")
		none := store.CdrToken{Uid: "DEADBEEF", Type: "RFID", ContractId: "DEADBEEF"}
		first := add(t, s, "abc-1", 0, abc, 3_3000, 3_9900, 11_000, nil)
		add(t, s, "abc-2", 10, abc, 5_8000, 7_0200, 20_000, nil)
		add(t, s, "abc-3", 20, abc, 1_0050, 1_2161, 3_500, nil)
		// a correction: the credit CDR takes the first one back, the new debit CDR charges less
		add(t, s, "abc-1-credit", 0, abc, -3_3000, -3_9900, 11_000, func(cdr *store.Cdr) {
			cdr.TransactionId = "abc-1"
			cdr.FinancialType, cdr.CreditReferenceId = store.CdrFinancialTypeCredit, &first.Id
		})
		add(t, s, "abc-1-again", 0, abc, 2_5000, 3_0250, 11_000, func(cdr *store.Cdr) {
			cdr.TransactionId, cdr.Revision = "abc-1", 1
		})
		add(t, s, "abc-chf", 30, abc, 4_0000, 4_3240, 8_000, func(cdr *store.Cdr) { cdr.Currency = "CHF" })
		add(t, s, "xyz-1", 40, xyz, 2_0000, 2_3800, 7_000, nil)
		add(t, s, "xyz-2", 50, xyz, 1_0000, 1_1900, 3_000, nil)
		add(t, s, "none-1", 60, none, 6_0000, 7_2600, 15_000, nil)
		add(t, s, "none-2", 70, store.CdrToken{Uid: "04DDDD", Type: "RFID", CountryCode: "ESP", PartyId: "ABC"}, 1_0000, 1_2100, 2_000, nil)
		add(t, s, "free", 80, abc, 0, 0, 500, nil)
		add(t, s, "of-org-b", 90, abc, 9_0000, 10_8900, 30_000, func(cdr *store.Cdr) { cdr.OrgId = orgB })

		summary, err := s.SummarizeCdrs(ctx, store.CdrFilter{OrgIds: []string{orgA}})
		require.NoError(t, err)
		assert.Equal(t, []store.CdrSummaryRow{
			// the credit and the new debit CDR are CDRs too: 5 rows, 9.35 = 3.30 + 5.80 + 1.005 - 3.30 + 2.50
			row("ES", "ABC", "EUR", 5, 9_3050, 11_2611, 34_500),
			row("DE", "XYZ", "EUR", 2, 3_0000, 3_5700, 10_000),
			row("", "", "EUR", 2, 7_0000, 8_4700, 17_000),
			row("ES", "ABC", "CHF", 1, 4_0000, 4_3240, 8_000),
		}, summary)

		for name, tc := range map[string]struct {
			filter store.CdrFilter
			want   []store.CdrSummaryRow
		}{
			"with the free ones": {store.CdrFilter{IncludeFree: true, EmspPartyId: ptr("abc")},
				[]store.CdrSummaryRow{row("ES", "ABC", "EUR", 6, 9_3050, 11_2611, 35_000), row("ES", "ABC", "CHF", 1, 4_0000, 4_3240, 8_000)}},
			"of an issuer":      {store.CdrFilter{EmspCountryCode: ptr("de"), EmspPartyId: ptr("XYZ")}, []store.CdrSummaryRow{row("DE", "XYZ", "EUR", 2, 3_0000, 3_5700, 10_000)}},
			"without an issuer": {store.CdrFilter{NoEmsp: true}, []store.CdrSummaryRow{row("", "", "EUR", 2, 7_0000, 8_4700, 17_000)}},
			"the debit CDRs":    {store.CdrFilter{FinancialType: ptr(store.CdrFinancialTypeDebit), EmspPartyId: ptr("ABC"), To: ptr(at(25))}, []store.CdrSummaryRow{row("ES", "ABC", "EUR", 4, 12_6050, 15_2511, 45_500)}},
			"the credit CDRs":   {store.CdrFilter{FinancialType: ptr(store.CdrFinancialTypeCredit)}, []store.CdrSummaryRow{row("ES", "ABC", "EUR", 1, -3_3000, -3_9900, -11_000)}},
			"in a period":       {store.CdrFilter{From: ptr(at(30)), To: ptr(at(50))}, []store.CdrSummaryRow{row("DE", "XYZ", "EUR", 1, 2_0000, 2_3800, 7_000), row("ES", "ABC", "CHF", 1, 4_0000, 4_3240, 8_000)}},
			"of a transaction":  {store.CdrFilter{TransactionId: ptr("abc-1")}, []store.CdrSummaryRow{row("ES", "ABC", "EUR", 3, 2_5000, 3_0250, 11_000)}},
			"of a contract":     {store.CdrFilter{ContractIdPrefix: ptr("de-xyz")}, []store.CdrSummaryRow{row("DE", "XYZ", "EUR", 2, 3_0000, 3_5700, 10_000)}},
			"of nothing":        {store.CdrFilter{StationKey: ptr(cdrOtherStation)}, []store.CdrSummaryRow{}},
			"at no location":    {store.CdrFilter{LocationId: ptr("not-a-uuid")}, []store.CdrSummaryRow{}},
			"the page is not used": {store.CdrFilter{EmspPartyId: ptr("XYZ"), Page: store.PageRequest{Limit: 1, Cursor: "not-a-cursor"}},
				[]store.CdrSummaryRow{row("DE", "XYZ", "EUR", 2, 3_0000, 3_5700, 10_000)}},
		} {
			tc.filter.OrgIds = []string{orgA}
			summary, err := s.SummarizeCdrs(ctx, tc.filter)
			require.NoError(t, err, name)
			assert.Equal(t, tc.want, summary, name)
			assert.NotNil(t, summary, name)
		}

		// the orgs
		summary, err = s.SummarizeCdrs(ctx, store.CdrFilter{OrgIds: []string{orgB}})
		require.NoError(t, err)
		assert.Equal(t, []store.CdrSummaryRow{row("ES", "ABC", "EUR", 1, 9_0000, 10_8900, 30_000)}, summary)
		summary, err = s.SummarizeCdrs(ctx, store.CdrFilter{OrgIds: []string{orgA, strings.ToUpper(orgB)}, EmspPartyId: ptr("ABC"), To: ptr(at(25))})
		require.NoError(t, err)
		assert.Equal(t, []store.CdrSummaryRow{row("ES", "ABC", "EUR", 5, 9_3050, 11_2611, 34_500)}, summary)
		summary, err = s.SummarizeCdrs(ctx, store.CdrFilter{})
		require.NoError(t, err)
		assert.Empty(t, summary, "no org sums nothing")
		assert.NotNil(t, summary)
		_, err = s.SummarizeCdrs(ctx, store.CdrFilter{OrgIds: []string{"org-a"}})
		assert.Error(t, err, "an org id that is not a UUID")
		_, err = s.SummarizeCdrs(ctx, store.CdrFilter{OrgIds: []string{orgA}, PeriodField: "end"})
		assert.Error(t, err, "a period field that is none")
	})

	t.Run("rows with the same number of CDRs: by issuer, those without one last, then by currency", func(t *testing.T) {
		s := newStore(t)
		for i, token := range []store.CdrToken{
			{Uid: "DEADBEEF", Type: "RFID"}, issuer("NL", "ZZZ"), issuer("NL", "AAA"), issuer("BE", "ZZZ"),
		} {
			for j, currency := range []string{"SEK", "EUR"} {
				add(t, s, fmt.Sprintf("cdr-%d-%d", i, j), i*10+j, token, 1_0000, 1_2100, 1_000, func(cdr *store.Cdr) { cdr.Currency = currency })
			}
		}
		summary, err := s.SummarizeCdrs(ctx, store.CdrFilter{OrgIds: []string{orgA}})
		require.NoError(t, err)
		var order []string
		for _, r := range summary {
			order = append(order, r.EmspCountryCode+r.EmspPartyId+"/"+r.Currency)
		}
		assert.Equal(t, []string{"BEZZZ/EUR", "BEZZZ/SEK", "NLAAA/EUR", "NLAAA/SEK", "NLZZZ/EUR", "NLZZZ/SEK", "/EUR", "/SEK"}, order)
	})

	t.Run("the CDRs without an issuer", func(t *testing.T) {
		s := newStore(t)
		withIssuer := add(t, s, "with", 0, issuer("ES", "ABC"), 1_0000, 1_2100, 1_000, nil)
		noIssuer := add(t, s, "without", 10, store.CdrToken{Uid: "DEADBEEF", Type: "RFID", ContractId: "DEADBEEF"}, 1_0000, 1_2100, 1_000, nil)
		// a token whose issuer is not an OCPI party has none
		longCountry := add(t, s, "long-country", 20, store.CdrToken{Uid: "04DDDD", Type: "RFID", CountryCode: "ESP", PartyId: "ABC"}, 1_0000, 1_2100, 1_000, nil)
		onlyCountry := add(t, s, "only-country", 30, store.CdrToken{Uid: "04EEEE", Type: "RFID", CountryCode: "ES"}, 1_0000, 1_2100, 1_000, nil)

		list := func(filter store.CdrFilter) []string {
			filter.OrgIds = []string{orgA}
			cdrs, _, err := s.ListCdrs(ctx, filter)
			require.NoError(t, err)
			return cdrIds(cdrs)
		}
		assert.Equal(t, []string{noIssuer.Id, longCountry.Id, onlyCountry.Id}, list(store.CdrFilter{NoEmsp: true}))
		assert.Equal(t, []string{withIssuer.Id, noIssuer.Id, longCountry.Id, onlyCountry.Id}, list(store.CdrFilter{}))
		assert.Equal(t, []string{longCountry.Id}, list(store.CdrFilter{NoEmsp: true, From: ptr(at(15)), To: ptr(at(25))}))
		assert.Empty(t, list(store.CdrFilter{NoEmsp: true, EmspCountryCode: ptr("ES")}), "an issuer and none at once")
		assert.Empty(t, list(store.CdrFilter{NoEmsp: true, EmspPartyId: ptr("ABC")}))
	})

	t.Run("a period of the time at which the CDRs were stored", func(t *testing.T) {
		s := newStore(t)
		// the sessions start in the order c, b, a; their CDRs are stored in the order a, b, c
		var stored []*store.Cdr
		for i, name := range []string{"a", "b", "c"} {
			if i > 0 {
				// the time of a CDR is that of the store, to the microsecond
				time.Sleep(5 * time.Millisecond)
			}
			stored = append(stored, add(t, s, name, 30-10*i, issuer("ES", "ABC"), 1_0000, 1_2100, 1_000, nil))
		}
		a, b, c := stored[0], stored[1], stored[2]
		require.True(t, a.CreatedAt.Before(b.CreatedAt) && b.CreatedAt.Before(c.CreatedAt))

		list := func(filter store.CdrFilter) []string {
			filter.OrgIds = []string{orgA}
			cdrs, _, err := s.ListCdrs(ctx, filter)
			require.NoError(t, err)
			return cdrIds(cdrs)
		}
		created := func(from, to *time.Time) store.CdrFilter {
			return store.CdrFilter{PeriodField: store.CdrPeriodCreated, From: from, To: to}
		}
		// by the start of the session whatever the period is about
		assert.Equal(t, []string{c.Id, b.Id, a.Id}, list(created(nil, nil)))
		assert.Equal(t, []string{c.Id, b.Id}, list(created(&b.CreatedAt, nil)), "from a time, which is in")
		assert.Equal(t, []string{a.Id}, list(created(nil, &b.CreatedAt)), "to a time, which is out")
		assert.Equal(t, []string{b.Id}, list(created(&b.CreatedAt, &c.CreatedAt)))
		assert.Equal(t, []string{b.Id}, list(created(ptr(b.CreatedAt.In(time.FixedZone("CEST", 7200))), ptr(c.CreatedAt.In(time.FixedZone("EST", -5*3600))))))
		assert.Empty(t, list(created(&b.CreatedAt, &b.CreatedAt)))
		assert.Empty(t, list(created(nil, ptr(at(1000)))), "the sessions were long before their CDRs were stored")

		// the same times as a period of the start of the session, which is the default
		for _, field := range []string{"", store.CdrPeriodStart} {
			assert.Empty(t, list(store.CdrFilter{PeriodField: field, From: &b.CreatedAt}), "period field %q", field)
			assert.Equal(t, []string{c.Id, b.Id, a.Id}, list(store.CdrFilter{PeriodField: field, To: &b.CreatedAt}), "period field %q", field)
			assert.Equal(t, []string{b.Id, a.Id}, list(store.CdrFilter{PeriodField: field, From: ptr(at(20))}), "period field %q", field)
		}
		_, _, err := s.ListCdrs(ctx, store.CdrFilter{OrgIds: []string{orgA}, PeriodField: "end"})
		assert.Error(t, err, "a period field that is none")

		// the pages of a list are by the start of the session there too
		page, next, err := s.ListCdrs(ctx, store.CdrFilter{OrgIds: []string{orgA}, PeriodField: store.CdrPeriodCreated, From: &a.CreatedAt, Page: store.PageRequest{Limit: 2}})
		require.NoError(t, err)
		assert.Equal(t, []string{c.Id, b.Id}, cdrIds(page))
		page, next, err = s.ListCdrs(ctx, store.CdrFilter{OrgIds: []string{orgA}, PeriodField: store.CdrPeriodCreated, From: &a.CreatedAt, Page: store.PageRequest{Limit: 2, Cursor: next}})
		require.NoError(t, err)
		assert.Equal(t, []string{a.Id}, cdrIds(page))
		assert.Empty(t, next)

		// and the sums
		summary, err := s.SummarizeCdrs(ctx, store.CdrFilter{OrgIds: []string{orgA}, PeriodField: store.CdrPeriodCreated, From: &b.CreatedAt})
		require.NoError(t, err)
		assert.Equal(t, []store.CdrSummaryRow{row("ES", "ABC", "EUR", 2, 2_0000, 2_4200, 2_000)}, summary)
		summary, err = s.SummarizeCdrs(ctx, store.CdrFilter{OrgIds: []string{orgA}, From: &b.CreatedAt})
		require.NoError(t, err)
		assert.Empty(t, summary)
	})
}
