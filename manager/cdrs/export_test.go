// SPDX-License-Identifier: Apache-2.0

package cdrs_test

import (
	"bytes"
	"context"
	"encoding/csv"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/utils/clock"

	"github.com/thoughtworks/maeve-csms/manager/cdrs"
	"github.com/thoughtworks/maeve-csms/manager/money"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/store/inmemory"
)

// updateGolden writes the golden file of the export from what the test produces:
// go test ./cdrs/ -run TestExportGolden -update. The file is then to be read line by line.
var updateGolden = flag.Bool("update", false, "write the golden file of the CDR export")

// exportColumns are the 44 columns of the CDR export, in their order.
var exportColumns = []string{
	"CDR_ID", "Start_datetime", "End_datetime", "Duration", "Volume",
	"Charge_Point_Address", "Charge_Point_ZIP", "Charge_Point_City", "Charge_Point_Country",
	"Charge_Point_Type", "Product_Type", "Tariff_Type",
	"Authentication_ID", "Contract_ID", "Meter_ID", "OBIS_Code", "Charge_Point_ID",
	"Service_Provider_ID", "Infra_Provider_ID", "Calculated_Cost", "Timezone",
	"LocalStart_datetime", "LocalEnd_datetime", "Location_ID", "OU_Code", "Tariff_Name",
	"Start_Tariff", "Tariff_kWh", "Token_OU_Code", "Token_OU_Name", "OU_Name",
	"Owner", "Operator", "Sub_Operator", "MeterStart", "MeterStop", "ExternalReference",
	"Charging_Time_Cost", "Parking_Time_Cost", "ConnectorId", "EnergyCosts", "TransactionId",
	"ApprovalStatus", "FirstSuccessfulSync",
}

func TestExportColumns(t *testing.T) {
	assert.Len(t, cdrs.ExportColumns, 44)
	assert.Equal(t, exportColumns, cdrs.ExportColumns[:])
	assert.Equal(t, ';', cdrs.ExportDelimiter)
}

// exporter writes the export of the tests: amounts with the decimals of the default
// rounding, the slug of the tenant as the code and the name of its org, and the names of
// the tariffs of the store.
func (f *fixture) exporter() *cdrs.Exporter {
	return &cdrs.Exporter{
		Decimals: 2,
		Org: func(ctx context.Context, orgId string) (string, string, error) {
			tenant, err := f.engine.GetTenant(ctx, orgId)
			if err != nil || tenant == nil {
				return "", "", err
			}
			return tenant.Slug, tenant.Slug, nil
		},
		TariffName: func(ctx context.Context, tariffId string) (string, error) {
			tariff, err := f.engine.LookupTariff(ctx, tariffId)
			if err != nil || tariff == nil {
				return "", err
			}
			return tariff.Name, nil
		},
	}
}

// rowOf returns the line of a CDR by the names of its columns.
func rowOf(t *testing.T, exporter *cdrs.Exporter, cdr *store.Cdr) map[string]string {
	t.Helper()
	values, err := exporter.Row(context.Background(), cdr)
	require.NoError(t, err)
	require.Len(t, values, len(exportColumns))
	row := map[string]string{}
	for i, column := range exportColumns {
		row[column] = values[i]
	}
	return row
}

// filled returns the columns of a line that are not empty.
func filled(row map[string]string) map[string]string {
	out := map[string]string{}
	for column, value := range row {
		if value != "" {
			out[column] = value
		}
	}
	return out
}

// The line of the CDR of the worked example: 11 kWh in an hour and 100 minutes idle, with
// 0.30 per kWh and 0.50 per 15 minutes of parking after 30 free minutes. It costs 5.80
// without VAT, of which 2.50 are for parking.
func TestExportRowOfTheWorkedExample(t *testing.T) {
	f := newFixture(t)
	f.chargeAndPark(t, "tx-1")
	cdr := f.generate(t, testStation, "tx-1")

	row := rowOf(t, f.exporter(), cdr)
	assert.Equal(t, map[string]string{
		"CDR_ID":               cdr.OcpiId,
		"Start_datetime":       "2026-10-01T10:00:00Z",
		"End_datetime":         "2026-10-01T12:40:00Z",
		"Duration":             "2.6667",
		"Volume":               "11.000",
		"Charge_Point_Address": "Calle Mayor 1",
		"Charge_Point_ZIP":     "28013",
		"Charge_Point_City":    "Madrid",
		"Charge_Point_Country": "ESP",
		"Authentication_ID":    "RFID0001",
		"Contract_ID":          "ES-ABC-C00000001-X",
		"Meter_ID":             "MTR-77",
		"Charge_Point_ID":      "CP001",
		"Service_Provider_ID":  "ESABC",
		"Infra_Provider_ID":    "ESCCM",
		"Calculated_Cost":      "5.80",
		"Timezone":             "Europe/Madrid",
		"LocalStart_datetime":  "2026-10-01T12:00:00+02:00",
		"LocalEnd_datetime":    "2026-10-01T14:40:00+02:00",
		"Location_ID":          "LOC-1",
		"OU_Code":              "tenant-a",
		"Tariff_Name":          "Parking",
		"Start_Tariff":         "0.00",
		"Tariff_kWh":           "0.3000",
		"Token_OU_Code":        "ABC",
		"OU_Name":              "tenant-a",
		"MeterStart":           "100000",
		"MeterStop":            "111000",
		"ExternalReference":    "site-17",
		"Charging_Time_Cost":   "0.00",
		"Parking_Time_Cost":    "2.50",
		"ConnectorId":          "CP001-" + f.evse.Connectors[0].OcpiId,
		"EnergyCosts":          "3.30",
		"TransactionId":        "tx-1",
		"ApprovalStatus":       "APPROVED",
	}, filled(row))
	// the columns that the manager has nothing for
	for _, column := range []string{"Charge_Point_Type", "Product_Type", "Tariff_Type", "OBIS_Code", "Token_OU_Name",
		"Owner", "Operator", "Sub_Operator", "FirstSuccessfulSync"} {
		assert.Empty(t, row[column], column)
	}

	t.Run("its credit CDR has negative amounts and a negative energy", func(t *testing.T) {
		f.withoutParkingFee(t)
		result := f.correct(t, cdrs.CorrectionRequest{CdrId: cdr.Id, Mode: cdrs.CorrectionRerate, Reason: "the parking fee was waived"})

		credit := rowOf(t, f.exporter(), result.Credit)
		want := filled(row)
		for column, value := range map[string]string{
			"CDR_ID": result.Credit.OcpiId, "ApprovalStatus": "CREDIT", "Volume": "-11.000", "Calculated_Cost": "-5.80",
			"Parking_Time_Cost": "-2.50", "EnergyCosts": "-3.30",
		} {
			want[column] = value
		}
		assert.Equal(t, want, filled(credit), "everything else is as in the line of the CDR that it takes back")

		// the new debit CDR charges the session again, without the parking fee
		debit := rowOf(t, f.exporter(), result.Debit)
		assert.Equal(t, "APPROVED", debit["ApprovalStatus"])
		assert.Equal(t, []string{"3.30", "0.00", "3.30", "11.000"},
			[]string{debit["Calculated_Cost"], debit["Parking_Time_Cost"], debit["EnergyCosts"], debit["Volume"]})
		assert.Equal(t, "Parking", debit["Tariff_Name"])
	})
}

// A CDR as the tests of the lines build it by hand: a debit CDR of an hour with 11 kWh.
func handMadeCdr() *store.Cdr {
	start := time.Date(2026, 1, 15, 22, 30, 0, 0, time.UTC)
	return &store.Cdr{
		Id: "0193b2c6-0000-7000-8000-0000000000c1", OrgId: testOrg, OcpiId: "CDR-1", StationKey: testStation, TransactionId: "tx-9",
		FinancialType: store.CdrFinancialTypeDebit, StartDateTime: start, EndDateTime: start.Add(time.Hour),
		AuthMethod: store.CdrAuthMethodAuthRequest, Token: store.CdrToken{Uid: "DEADBEEF", Type: "RFID"}, Currency: "EUR",
		ChargingPeriods: json.RawMessage(`[]`), PriceBreakdown: json.RawMessage(`{}`), RatingInput: json.RawMessage(`{}`),
		TotalEnergyWh: 11_000, TotalTimeS: 3600, TotalChargingS: 3600,
	}
}

func TestExportRow(t *testing.T) {
	f := newFixture(t)
	exporter := f.exporter()

	t.Run("a CDR without a place, an issuer, a tariff and a price", func(t *testing.T) {
		cdr := handMadeCdr()
		cdr.StationKey, cdr.Unpriced = bareStation, true
		assert.Equal(t, map[string]string{
			"CDR_ID": "CDR-1", "Start_datetime": "2026-01-15T22:30:00Z", "End_datetime": "2026-01-15T23:30:00Z", "Duration": "1.0000",
			"Volume": "11.000", "Authentication_ID": "DEADBEEF", "Charge_Point_ID": "CP002", "Calculated_Cost": "0.00",
			// without a time zone the local times are in UTC
			"LocalStart_datetime": "2026-01-15T22:30:00+00:00", "LocalEnd_datetime": "2026-01-15T23:30:00+00:00",
			"OU_Code": "tenant-a", "OU_Name": "tenant-a", "Start_Tariff": "0.00", "Charging_Time_Cost": "0.00", "Parking_Time_Cost": "0.00",
			"EnergyCosts": "0.00", "TransactionId": "tx-9", "ApprovalStatus": "APPROVED",
		}, filled(rowOf(t, exporter, cdr)))
	})

	t.Run("the local times follow the clock of the location", func(t *testing.T) {
		for zone, want := range map[string][2]string{
			"Europe/Madrid":    {"2026-01-15T23:30:00+01:00", "2026-01-16T00:30:00+01:00"}, // winter time, and the next day
			"America/New_York": {"2026-01-15T17:30:00-05:00", "2026-01-15T18:30:00-05:00"},
			"Asia/Kolkata":     {"2026-01-16T04:00:00+05:30", "2026-01-16T05:00:00+05:30"},
			"UTC":              {"2026-01-15T22:30:00+00:00", "2026-01-15T23:30:00+00:00"},
			"Nowhere/Unknown":  {"2026-01-15T22:30:00+00:00", "2026-01-15T23:30:00+00:00"}, // a zone that the time zone database does not have
		} {
			cdr := handMadeCdr()
			cdr.Location = &store.CdrLocation{Id: "LOC-9", TimeZone: zone, StationId: "CP001"}
			row := rowOf(t, exporter, cdr)
			assert.Equal(t, want, [2]string{row["LocalStart_datetime"], row["LocalEnd_datetime"]}, zone)
			assert.Equal(t, zone, row["Timezone"])
			assert.Equal(t, []string{"2026-01-15T22:30:00Z", "2026-01-15T23:30:00Z"}, []string{row["Start_datetime"], row["End_datetime"]}, zone)
		}
		// a session over the night in which the clock is set back
		cdr := handMadeCdr()
		cdr.StartDateTime, cdr.EndDateTime = time.Date(2026, 10, 25, 0, 30, 0, 0, time.UTC), time.Date(2026, 10, 25, 1, 30, 0, 0, time.UTC)
		cdr.Location = &store.CdrLocation{Id: "LOC-9", TimeZone: "Europe/Madrid", StationId: "CP001"}
		row := rowOf(t, exporter, cdr)
		assert.Equal(t, []string{"2026-10-25T02:30:00+02:00", "2026-10-25T02:30:00+01:00"}, []string{row["LocalStart_datetime"], row["LocalEnd_datetime"]})
		// times that are stored in another zone
		cdr.StartDateTime = cdr.StartDateTime.In(time.FixedZone("EST", -5*3600))
		assert.Equal(t, "2026-10-25T00:30:00Z", rowOf(t, exporter, cdr)["Start_datetime"])
	})

	t.Run("the amounts as they are stored", func(t *testing.T) {
		cdr := handMadeCdr()
		cdr.TotalCost = money.Price{ExclVat: 12_3400, InclVat: 14_9314}
		cdr.TotalFixedCost = money.Price{ExclVat: 1_0000}
		cdr.TotalEnergyCost = money.Price{ExclVat: 5_8050}
		cdr.TotalTimeCost = money.Price{ExclVat: 3_1234}
		cdr.TotalParkingCost = money.Price{ExclVat: 2_4116}
		amounts := func(exporter *cdrs.Exporter) []string {
			row := rowOf(t, exporter, cdr)
			return []string{row["Calculated_Cost"], row["Start_Tariff"], row["EnergyCosts"], row["Charging_Time_Cost"], row["Parking_Time_Cost"]}
		}
		// 2 decimals at least, and every decimal that an amount has: nothing is rounded
		for decimals, want := range map[int][]string{
			0: {"12.34", "1.00", "5.805", "3.1234", "2.4116"},
			2: {"12.34", "1.00", "5.805", "3.1234", "2.4116"},
			3: {"12.340", "1.000", "5.805", "3.1234", "2.4116"},
			4: {"12.3400", "1.0000", "5.8050", "3.1234", "2.4116"},
			9: {"12.3400", "1.0000", "5.8050", "3.1234", "2.4116"},
		} {
			assert.Equal(t, want, amounts(&cdrs.Exporter{Decimals: decimals}), "%d decimals", decimals)
		}
		// without VAT: the amounts with VAT are not in the export
		assert.NotContains(t, strings.Join(amounts(exporter), ";"), "14.93")
	})

	t.Run("the duration in hours and the energy in kWh", func(t *testing.T) {
		for _, tc := range []struct {
			seconds, wh      int64
			duration, volume string
		}{
			{0, 0, "0.0000", "0.000"},
			{1, 1, "0.0003", "0.001"},
			{9600, 11_000, "2.6667", "11.000"},
			{5400, 999, "1.5000", "0.999"},
			{6, 1_234_567, "0.0017", "1234.567"},
			{90_000, 100_050, "25.0000", "100.050"},
		} {
			cdr := handMadeCdr()
			cdr.TotalTimeS, cdr.TotalEnergyWh = tc.seconds, tc.wh
			row := rowOf(t, exporter, cdr)
			assert.Equal(t, []string{tc.duration, tc.volume}, []string{row["Duration"], row["Volume"]}, "%d s, %d Wh", tc.seconds, tc.wh)
			cdr.FinancialType, cdr.CreditReferenceId = store.CdrFinancialTypeCredit, ptr("0193b2c6-0000-7000-8000-0000000000c0")
			credit := rowOf(t, exporter, cdr)
			wantVolume := "-" + tc.volume
			if tc.wh == 0 {
				wantVolume = tc.volume
			}
			assert.Equal(t, []string{tc.duration, wantVolume, "CREDIT"}, []string{credit["Duration"], credit["Volume"], credit["ApprovalStatus"]})
		}
	})

	t.Run("the price per kWh of the tariff that the session was rated with", func(t *testing.T) {
		vat := money.Percent(2100)
		for name, tc := range map[string]struct {
			tariff *store.TariffVersion
			want   string
		}{
			"no tariff": {nil, ""},
			"the first energy component": {&store.TariffVersion{Elements: []store.TariffElement{
				{PriceComponents: []store.PriceComponent{{Type: store.PriceComponentFlat, Price: 1_0000}}},
				{PriceComponents: []store.PriceComponent{{Type: store.PriceComponentTime, Price: 2_0000}, {Type: store.PriceComponentEnergy, Price: 3456, Vat: &vat}}},
				{PriceComponents: []store.PriceComponent{{Type: store.PriceComponentEnergy, Price: 5000}}},
			}}, "0.3456"},
			"energy for nothing":        {&store.TariffVersion{Elements: []store.TariffElement{{PriceComponents: []store.PriceComponent{{Type: store.PriceComponentEnergy}}}}}, "0.0000"},
			"a tariff without energy":   {&store.TariffVersion{Elements: []store.TariffElement{{PriceComponents: []store.PriceComponent{{Type: store.PriceComponentParkingTime, Price: 2_0000}}}}}, ""},
			"a tariff without elements": {&store.TariffVersion{}, ""},
		} {
			cdr := handMadeCdr()
			cdr.Tariff = tc.tariff
			assert.Equal(t, tc.want, rowOf(t, exporter, cdr)["Tariff_kWh"], name)
		}
	})

	t.Run("the issuer of the token, and the party of the location", func(t *testing.T) {
		for name, tc := range map[string]struct {
			token               store.CdrToken
			countryCode, party  *string
			provider, tokenCode string
			infra               string
		}{
			"an issuer in small letters":  {store.CdrToken{Uid: "A", CountryCode: "es", PartyId: "abc"}, ptr("ES"), ptr("CCM"), "ESABC", "ABC", "ESCCM"},
			"no issuer":                   {store.CdrToken{Uid: "A"}, nil, nil, "", "", ""},
			"an issuer that is no party":  {store.CdrToken{Uid: "A", CountryCode: "ESP", PartyId: "ABC"}, nil, nil, "", "", ""},
			"a party id of two letters":   {store.CdrToken{Uid: "A", CountryCode: "NL", PartyId: "TN"}, ptr("NL"), ptr("X"), "NLTN", "TN", "NLX"},
			"a contract id is not needed": {store.CdrToken{Uid: "A", ContractId: "NL-TNM-C1", CountryCode: "NL", PartyId: "TNM"}, nil, nil, "NLTNM", "TNM", ""},
		} {
			cdr := handMadeCdr()
			cdr.Token, cdr.CountryCode, cdr.PartyId = tc.token, tc.countryCode, tc.party
			row := rowOf(t, exporter, cdr)
			assert.Equal(t, []string{tc.provider, tc.tokenCode, tc.infra}, []string{row["Service_Provider_ID"], row["Token_OU_Code"], row["Infra_Provider_ID"]}, name)
			assert.Equal(t, tc.token.ContractId, row["Contract_ID"], name)
		}
	})

	t.Run("the place of the session", func(t *testing.T) {
		cdr := handMadeCdr()
		cdr.Location = &store.CdrLocation{
			Id: "LOC-9", Address: "Main St 1; rear", City: `"New" Town`, Country: "USA", TimeZone: "America/New_York",
			StationId: "CP.7", ConnectorId: "2", ExternalRefs: []string{"first", "second"},
		}
		row := rowOf(t, exporter, cdr)
		assert.Equal(t, []string{"Main St 1; rear", "", `"New" Town`, "USA", "CP.7", "LOC-9", "first", "CP.7-2"},
			[]string{row["Charge_Point_Address"], row["Charge_Point_ZIP"], row["Charge_Point_City"], row["Charge_Point_Country"],
				row["Charge_Point_ID"], row["Location_ID"], row["ExternalReference"], row["ConnectorId"]})
		// a place without a connector and without references
		cdr.Location.ConnectorId, cdr.Location.ExternalRefs = "", nil
		row = rowOf(t, exporter, cdr)
		assert.Equal(t, []string{"", ""}, []string{row["ConnectorId"], row["ExternalReference"]})
		// the meter
		assert.Equal(t, []string{"", "", ""}, []string{row["Meter_ID"], row["MeterStart"], row["MeterStop"]})
		cdr.MeterId, cdr.MeterStartWh, cdr.MeterStopWh = ptr("MTR-1"), ptr(int64(0)), ptr(int64(11_000))
		row = rowOf(t, exporter, cdr)
		assert.Equal(t, []string{"MTR-1", "0", "11000"}, []string{row["Meter_ID"], row["MeterStart"], row["MeterStop"]})
	})

	t.Run("the org and the tariff are looked up once", func(t *testing.T) {
		orgs, names := 0, 0
		counting := &cdrs.Exporter{
			Org: func(_ context.Context, orgId string) (string, string, error) {
				orgs++
				return "code-of-" + orgId[len(orgId)-2:], "name-of-" + orgId[len(orgId)-2:], nil
			},
			TariffName: func(_ context.Context, tariffId string) (string, error) {
				names++
				return "tariff " + tariffId, nil
			},
		}
		first, second, other := handMadeCdr(), handMadeCdr(), handMadeCdr()
		first.TariffId, second.TariffId = ptr("t-1"), ptr("t-1")
		other.OrgId, other.TariffId = otherOrg, ptr("t-2")
		for _, cdr := range []*store.Cdr{first, second, other, first, other} {
			row := rowOf(t, counting, cdr)
			assert.Equal(t, []string{"code-of-" + cdr.OrgId[len(cdr.OrgId)-2:], "name-of-" + cdr.OrgId[len(cdr.OrgId)-2:], "tariff " + *cdr.TariffId},
				[]string{row["OU_Code"], row["OU_Name"], row["Tariff_Name"]})
		}
		assert.Equal(t, []int{2, 2}, []int{orgs, names})

		// without them the columns stay empty
		row := rowOf(t, &cdrs.Exporter{}, first)
		assert.Equal(t, []string{"", "", ""}, []string{row["OU_Code"], row["OU_Name"], row["Tariff_Name"]})
		// a lookup that fails fails the line
		failing := &cdrs.Exporter{Org: func(context.Context, string) (string, string, error) { return "", "", errors.New("no tenants") }}
		_, err := failing.Row(context.Background(), first)
		assert.ErrorContains(t, err, "no tenants")
		failing = &cdrs.Exporter{TariffName: func(context.Context, string) (string, error) { return "", errors.New("no tariffs") }}
		_, err = failing.Row(context.Background(), first)
		assert.ErrorContains(t, err, "no tariffs")
	})
}

// pagedCdrs is a CDR store that counts the pages that are read from it, and can fail at
// one of them.
type pagedCdrs struct {
	store.CdrStore
	filters []store.CdrFilter
	failAt  int
}

func (p *pagedCdrs) ListCdrs(ctx context.Context, filter store.CdrFilter) ([]*store.Cdr, string, error) {
	p.filters = append(p.filters, filter)
	if p.failAt == len(p.filters) {
		return nil, "", errors.New("the database is gone")
	}
	return p.CdrStore.ListCdrs(ctx, filter)
}

// flushCounter counts how often what was written was sent on.
type flushCounter struct {
	bytes.Buffer
	flushes int
}

func (f *flushCounter) Flush() {
	f.flushes++
}

// An export reads the CDRs page by page and writes them as it reads them: a line with the
// columns, then a line for each CDR, in the order of the list.
func TestExport(t *testing.T) {
	ctx := context.Background()
	engine := inmemory.NewStore(clock.RealClock{})
	start := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	const total = 2*cdrs.ExportPageSize + 50
	for i := 0; i < total; i++ {
		cdr := handMadeCdr()
		cdr.Id, cdr.OcpiId, cdr.TransactionId = "", fmt.Sprintf("CDR-%04d", i), fmt.Sprintf("tx-%04d", i)
		// in the order of their numbers, some at the same time
		cdr.StartDateTime = start.Add(time.Duration(i/3) * time.Hour)
		cdr.EndDateTime = cdr.StartDateTime.Add(time.Hour)
		cdr.TotalCost = money.Price{ExclVat: money.Amount(10_000 + i), InclVat: money.Amount(12_100 + i)}
		if i%10 == 0 {
			cdr.TotalCost = money.Price{}
		}
		if i%2 == 1 {
			cdr.Token.CountryCode, cdr.Token.PartyId = "ES", "ABC"
		}
		require.NoError(t, engine.CreateCdr(ctx, cdr))
	}
	read := func(t *testing.T, document []byte) [][]string {
		t.Helper()
		reader := csv.NewReader(bytes.NewReader(document))
		reader.Comma = ';'
		lines, err := reader.ReadAll()
		require.NoError(t, err)
		return lines
	}
	filter := store.CdrFilter{OrgIds: []string{testOrg}, IncludeFree: true}

	t.Run("every CDR, in pages", func(t *testing.T) {
		paged := &pagedCdrs{CdrStore: engine}
		out := &flushCounter{}
		// the page of the filter is not that of the export
		withPage := filter
		withPage.Page = store.PageRequest{Limit: 7, Cursor: "not-a-cursor"}
		written, err := (&cdrs.Exporter{Decimals: 2}).Export(ctx, out, paged, withPage)
		require.NoError(t, err)
		assert.True(t, written)

		lines := read(t, out.Bytes())
		require.Len(t, lines, total+1)
		assert.Equal(t, exportColumns, lines[0])
		// by the start of the session, then by the id: the ids are in the order of creation
		for i, line := range lines[1:] {
			require.Len(t, line, 44)
			require.Equal(t, fmt.Sprintf("CDR-%04d", i), line[0], "line %d", i+1)
		}
		assert.Equal(t, "1.0199", lines[200][19], "an amount with the decimals that it has")
		assert.Equal(t, "0.00", lines[1][19])

		require.Len(t, paged.filters, 3, "two full pages and the rest")
		for i, used := range paged.filters {
			assert.Equal(t, cdrs.ExportPageSize, used.Page.Limit, "page %d", i)
			assert.Equal(t, i > 0, used.Page.Cursor != "", "page %d", i)
			assert.True(t, used.IncludeFree)
		}
		assert.Equal(t, 3, out.flushes, "what is written is sent on with every page")
		assert.True(t, strings.HasPrefix(out.String(), "CDR_ID;Start_datetime;End_datetime;Duration;Volume;"), "the fields are separated by ;")
		assert.Equal(t, total+1, strings.Count(out.String(), "\n"))
	})

	t.Run("the filter holds on every page", func(t *testing.T) {
		paged := &pagedCdrs{CdrStore: engine}
		var out bytes.Buffer
		issued := filter
		issued.EmspCountryCode, issued.EmspPartyId = ptr("es"), ptr("abc")
		_, err := (&cdrs.Exporter{}).Export(ctx, &out, paged, issued)
		require.NoError(t, err)
		lines := read(t, out.Bytes())
		require.Len(t, lines, total/2+1)
		for _, line := range lines[1:] {
			require.Equal(t, "ESABC", line[17])
		}
		assert.Len(t, paged.filters, 2)

		// the free CDRs are left out unless they are asked for
		out.Reset()
		charged := filter
		charged.IncludeFree = false
		_, err = (&cdrs.Exporter{}).Export(ctx, &out, engine, charged)
		require.NoError(t, err)
		assert.Len(t, read(t, out.Bytes()), total-total/10+1)
	})

	t.Run("no CDR: the line with the columns", func(t *testing.T) {
		var out bytes.Buffer
		none := filter
		none.StationKey = ptr("aaaa.CP999")
		written, err := (&cdrs.Exporter{}).Export(ctx, &out, engine, none)
		require.NoError(t, err)
		assert.True(t, written)
		assert.Equal(t, strings.Join(exportColumns, ";")+"\n", out.String())
	})

	t.Run("an export that cannot start writes nothing", func(t *testing.T) {
		var out bytes.Buffer
		written, err := (&cdrs.Exporter{}).Export(ctx, &out, &pagedCdrs{CdrStore: engine, failAt: 1}, filter)
		assert.ErrorContains(t, err, "the database is gone")
		assert.False(t, written)
		assert.Zero(t, out.Len())

		// neither does one whose first lines cannot be made
		failing := &cdrs.Exporter{Org: func(context.Context, string) (string, string, error) { return "", "", errors.New("no tenants") }}
		written, err = failing.Export(ctx, &out, engine, filter)
		assert.ErrorContains(t, err, "no tenants")
		assert.False(t, written)
		assert.Zero(t, out.Len())

		// nor one of a backend without CDRs
		written, err = (&cdrs.Exporter{}).Export(ctx, &out, noCdrs{engine}, filter)
		assert.ErrorIs(t, err, store.ErrNotImplemented)
		assert.False(t, written)
	})

	t.Run("an export that fails later says so", func(t *testing.T) {
		var out bytes.Buffer
		written, err := (&cdrs.Exporter{}).Export(ctx, &out, &pagedCdrs{CdrStore: engine, failAt: 2}, filter)
		assert.ErrorContains(t, err, "the database is gone")
		assert.True(t, written)
		assert.Len(t, read(t, out.Bytes()), cdrs.ExportPageSize+1, "the first page was written")
	})

	t.Run("an export that is given up stops", func(t *testing.T) {
		cancelled, cancel := context.WithCancel(ctx)
		cancel()
		paged := &pagedCdrs{CdrStore: engine}
		var out bytes.Buffer
		_, err := (&cdrs.Exporter{}).Export(cancelled, &out, paged, filter)
		assert.ErrorIs(t, err, context.Canceled)
		assert.Len(t, paged.filters, 1, "no page is read for a caller that is gone")
	})
}

// noCdrs is a CDR store of a backend that keeps no CDRs.
type noCdrs struct {
	store.CdrStore
}

func (noCdrs) ListCdrs(context.Context, store.CdrFilter) ([]*store.Cdr, string, error) {
	return nil, "", fmt.Errorf("ListCdrs: %w", store.ErrNotImplemented)
}

// listedCdrs is a CDR store that lists the CDRs that it is given, as they are.
type listedCdrs struct {
	store.CdrStore
	cdrs []*store.Cdr
}

func (l listedCdrs) ListCdrs(context.Context, store.CdrFilter) ([]*store.Cdr, string, error) {
	return l.cdrs, "", nil
}

// goldenCdrs are the CDRs of the golden file: the worked example with its correction, a
// CDR of which little is known, one with every part of a price and amounts of 4 decimals,
// and one whose texts need quoting.
func goldenCdrs() []*store.Cdr {
	vat := money.Percent(2100)
	start := time.Date(2026, 10, 1, 10, 0, 0, 0, time.UTC)
	parking := &store.TariffVersion{Currency: "EUR", Elements: []store.TariffElement{{PriceComponents: []store.PriceComponent{
		{Type: store.PriceComponentEnergy, Price: 3000, Vat: &vat, StepSize: 1},
		{Type: store.PriceComponentParkingTime, Price: 2_0000, Vat: &vat, StepSize: 900, GracePeriodS: ptr(int32(1800)), PricePerStep: ptr(money.Amount(5000))},
	}}}}
	example := &store.Cdr{
		Id: "0193b2c6-0000-7000-8000-0000000000a1", OrgId: testOrg, PartyRef: ptr("party-a"), CountryCode: ptr("ES"), PartyId: ptr("CCM"),
		OcpiId: "0193b2c600007000800000000000a1", StationKey: testStation, TransactionId: "tx-1", FinancialType: store.CdrFinancialTypeDebit,
		StartDateTime: start, EndDateTime: start.Add(160 * time.Minute), AuthMethod: store.CdrAuthMethodAuthRequest,
		Token: store.CdrToken{Uid: "RFID0001", Type: "RFID", ContractId: "ES-ABC-C00000001-X", CountryCode: "ES", PartyId: "ABC"},
		Location: &store.CdrLocation{
			Id: "LOC-1", Name: ptr("Car park"), Address: "Calle Mayor 1", City: "Madrid", PostalCode: ptr("28013"), Country: "ESP",
			Latitude: "40.416775", Longitude: "-3.703790", EvseId: "ES*CCM*E1001*1", ConnectorId: "1", TimeZone: "Europe/Madrid",
			StationId: "CP001", ExternalRefs: []string{"site-17"},
		},
		MeterId: ptr("MTR-77"), MeterStartWh: ptr(int64(100_000)), MeterStopWh: ptr(int64(111_000)), Currency: "EUR",
		TariffId: ptr("0193b2c5-0000-7000-8000-000000000021"), TariffVersion: ptr(1), TariffSource: ptr("connector"), Tariff: parking,
		ChargingPeriods: json.RawMessage(`[]`), PriceBreakdown: json.RawMessage(`{}`), RatingInput: json.RawMessage(`{}`),
		TotalEnergyWh: 11_000, TotalTimeS: 9600, TotalChargingS: 3600, TotalParkingS: 6000,
		TotalCost: money.Price{ExclVat: 5_8000, InclVat: 7_0200}, TotalEnergyCost: money.Price{ExclVat: 3_3000, InclVat: 3_9900},
		TotalParkingCost: money.Price{ExclVat: 2_5000, InclVat: 3_0300},
	}
	credit := *example
	credit.Id, credit.OcpiId = "0193b2c6-0000-7000-8000-0000000000a2", "0193b2c600007000800000000000a2"
	credit.FinancialType, credit.CreditReferenceId = store.CdrFinancialTypeCredit, &example.Id
	credit.TotalCost = money.Price{ExclVat: -5_8000, InclVat: -7_0200}
	credit.TotalEnergyCost = money.Price{ExclVat: -3_3000, InclVat: -3_9900}
	credit.TotalParkingCost = money.Price{ExclVat: -2_5000, InclVat: -3_0300}
	again := *example
	again.Id, again.OcpiId, again.Revision = "0193b2c6-0000-7000-8000-0000000000a3", "0193b2c600007000800000000000a3", 1
	again.TotalCost, again.TotalParkingCost = money.Price{ExclVat: 3_3000, InclVat: 3_9900}, money.Price{}

	bare := &store.Cdr{
		Id: "0193b2c6-0000-7000-8000-0000000000b1", OrgId: testOrg, OcpiId: "0193b2c600007000800000000000b1", StationKey: bareStation,
		TransactionId: "7f3c2a10-0000-4000-8000-00000000002a", FinancialType: store.CdrFinancialTypeDebit,
		StartDateTime: start.Add(24 * time.Hour), EndDateTime: start.Add(24*time.Hour + 90*time.Second), AuthMethod: store.CdrAuthMethodWhitelist,
		Token: store.CdrToken{Uid: "DEADBEEF", Type: "RFID", ContractId: "DEADBEEF"}, Currency: "EUR", Unpriced: true,
		ChargingPeriods: json.RawMessage(`[]`), PriceBreakdown: json.RawMessage(`{}`), RatingInput: json.RawMessage(`{}`),
		TotalTimeS: 90, TotalChargingS: 90,
	}
	full := &store.Cdr{
		Id: "0193b2c6-0000-7000-8000-0000000000c1", OrgId: testOrg, PartyRef: ptr("party-a"), CountryCode: ptr("ES"), PartyId: ptr("CCM"),
		OcpiId: "FULL-1", StationKey: testStation, TransactionId: "tx-2", FinancialType: store.CdrFinancialTypeDebit,
		StartDateTime: time.Date(2026, 12, 31, 22, 45, 0, 0, time.UTC), EndDateTime: time.Date(2027, 1, 1, 1, 15, 30, 0, time.UTC),
		AuthMethod: store.CdrAuthMethodCommand,
		Token:      store.CdrToken{Uid: "app-user-17", Type: "APP_USER", ContractId: "NL-TNM-C00122045-K", CountryCode: "nl", PartyId: "tnm"},
		Location: &store.CdrLocation{
			Id: "LOC-2", Address: `Plaza "Mayor" 3; local 2`, City: "Alcalá de Henares", PostalCode: ptr("28801"), Country: "ESP",
			ConnectorId: "2b", TimeZone: "Europe/Madrid", StationId: "CP001", ExternalRefs: []string{"site;18", "other"},
		},
		MeterStartWh: ptr(int64(0)), MeterStopWh: ptr(int64(42_195)), Currency: "EUR",
		// the price of the manager for sessions without a tariff has no tariff id
		Tariff: &store.TariffVersion{Currency: "EUR", Elements: []store.TariffElement{{PriceComponents: []store.PriceComponent{
			{Type: store.PriceComponentFlat, Price: 1_0000}, {Type: store.PriceComponentEnergy, Price: 3456, StepSize: 1},
		}}}},
		ChargingPeriods: json.RawMessage(`[]`), PriceBreakdown: json.RawMessage(`{}`), RatingInput: json.RawMessage(`{}`),
		TotalEnergyWh: 42_195, TotalTimeS: 9030, TotalChargingS: 7200, TotalParkingS: 1830,
		TotalCost: money.Price{ExclVat: 20_8362, InclVat: 25_2118}, TotalFixedCost: money.Price{ExclVat: 1_0000, InclVat: 1_2100},
		TotalEnergyCost: money.Price{ExclVat: 14_5826, InclVat: 17_6449}, TotalTimeCost: money.Price{ExclVat: 4_0000, InclVat: 4_8400},
		TotalParkingCost: money.Price{ExclVat: 1_2536, InclVat: 1_5169}, Remark: ptr("rated with 4 decimals"),
	}
	return []*store.Cdr{example, &credit, &again, bare, full}
}

// The export of a set of CDRs is the golden file, byte for byte.
func TestExportGolden(t *testing.T) {
	f := newFixture(t)
	exporter := f.exporter()
	exporter.TariffName = func(_ context.Context, tariffId string) (string, error) {
		return map[string]string{"0193b2c5-0000-7000-8000-000000000021": "Parking, 30 min free"}[tariffId], nil
	}
	var out bytes.Buffer
	written, err := exporter.Export(context.Background(), &out, listedCdrs{cdrs: goldenCdrs()}, store.CdrFilter{OrgIds: []string{testOrg}})
	require.NoError(t, err)
	require.True(t, written)

	golden := filepath.Join("testdata", "export_golden.csv")
	if *updateGolden {
		require.NoError(t, os.WriteFile(golden, out.Bytes(), 0o600))
	}
	want, err := os.ReadFile(golden) // #nosec G304 -- a file of the test data
	require.NoError(t, err)
	assert.Equal(t, string(want), out.String())

	// what the golden file says, in words
	reader := csv.NewReader(bytes.NewReader(want))
	reader.Comma = ';'
	lines, err := reader.ReadAll()
	require.NoError(t, err)
	require.Len(t, lines, 6)
	assert.Equal(t, exportColumns, lines[0], "the 44 columns, in their order")
	column := func(line int, name string) string {
		for i, c := range exportColumns {
			if c == name {
				return lines[line][i]
			}
		}
		require.Fail(t, "no such column", name)
		return ""
	}
	// the worked example: 5.80 without VAT, of which 2.50 for parking, for 11 kWh
	assert.Equal(t, []string{"5.80", "2.50", "11.000", "APPROVED"},
		[]string{column(1, "Calculated_Cost"), column(1, "Parking_Time_Cost"), column(1, "Volume"), column(1, "ApprovalStatus")})
	assert.Equal(t, []string{"2026-10-01T12:00:00+02:00", "2026-10-01T14:40:00+02:00"}, []string{column(1, "LocalStart_datetime"), column(1, "LocalEnd_datetime")})
	// its credit CDR takes it back, and the three lines of the session add up to the new price
	assert.Equal(t, []string{"-5.80", "-2.50", "-11.000", "CREDIT"},
		[]string{column(2, "Calculated_Cost"), column(2, "Parking_Time_Cost"), column(2, "Volume"), column(2, "ApprovalStatus")})
	assert.Equal(t, []string{"3.30", "0.00", "11.000", "APPROVED"},
		[]string{column(3, "Calculated_Cost"), column(3, "Parking_Time_Cost"), column(3, "Volume"), column(3, "ApprovalStatus")})
	// a text with the delimiter or with quotes is quoted, and read back as it was
	assert.Equal(t, `Plaza "Mayor" 3; local 2`, column(5, "Charge_Point_Address"))
	assert.Equal(t, "site;18", column(5, "ExternalReference"))
	assert.Equal(t, "Parking, 30 min free", column(1, "Tariff_Name"))
	assert.Contains(t, string(want), `"Plaza ""Mayor"" 3; local 2"`)
	// winter time, over the turn of the year
	assert.Equal(t, []string{"2026-12-31T23:45:00+01:00", "2027-01-01T02:15:30+01:00"}, []string{column(5, "LocalStart_datetime"), column(5, "LocalEnd_datetime")})
	assert.Equal(t, []string{"20.8362", "1.00", "14.5826", "4.00", "1.2536"},
		[]string{column(5, "Calculated_Cost"), column(5, "Start_Tariff"), column(5, "EnergyCosts"), column(5, "Charging_Time_Cost"), column(5, "Parking_Time_Cost")})
}

// The sums of CDRs as CSV: a line with the columns, and a line for each row.
func TestWriteSummary(t *testing.T) {
	rows := []store.CdrSummaryRow{
		{EmspCountryCode: "ES", EmspPartyId: "ABC", Currency: "EUR", CdrCount: 5, Total: money.Price{ExclVat: 9_3050, InclVat: 11_2611}, TotalEnergyWh: 34_500},
		{EmspCountryCode: "NL", EmspPartyId: "TN", Currency: "EUR", CdrCount: 2, Total: money.Price{ExclVat: 3_0000, InclVat: 3_6300}, TotalEnergyWh: 10_000},
		{Currency: "EUR", CdrCount: 1, Total: money.Price{ExclVat: -2_5000, InclVat: -3_0300}, TotalEnergyWh: -11_000},
	}
	var out bytes.Buffer
	require.NoError(t, (&cdrs.Exporter{Decimals: 2}).WriteSummary(&out, rows))
	assert.Equal(t, "emsp;countryCode;partyId;currency;cdrCount;totalExclVat;totalInclVat;totalEnergyKwh\n"+
		"ES*ABC;ES;ABC;EUR;5;9.305;11.2611;34.500\n"+
		"NL*TN;NL;TN;EUR;2;3.00;3.63;10.000\n"+
		"none;;;EUR;1;-2.50;-3.03;-11.000\n", out.String())

	out.Reset()
	require.NoError(t, (&cdrs.Exporter{Decimals: 4}).WriteSummary(&out, rows[:1]))
	assert.Equal(t, "emsp;countryCode;partyId;currency;cdrCount;totalExclVat;totalInclVat;totalEnergyKwh\nES*ABC;ES;ABC;EUR;5;9.3050;11.2611;34.500\n", out.String())
	out.Reset()
	require.NoError(t, (&cdrs.Exporter{}).WriteSummary(&out, nil))
	assert.Equal(t, "emsp;countryCode;partyId;currency;cdrCount;totalExclVat;totalInclVat;totalEnergyKwh\n", out.String())

	assert.Equal(t, "ES*ABC", cdrs.IssuerOf("ES", "ABC"))
	assert.Equal(t, "none", cdrs.IssuerOf("", ""))
	assert.Len(t, cdrs.SummaryColumns, 8)
}
