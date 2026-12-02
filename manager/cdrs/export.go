// SPDX-License-Identifier: Apache-2.0

package cdrs

import (
	"context"
	"encoding/csv"
	"fmt"
	"io"
	"math/big"
	"strconv"
	"strings"
	"time"

	"github.com/thoughtworks/maeve-csms/manager/events"
	"github.com/thoughtworks/maeve-csms/manager/money"
	"github.com/thoughtworks/maeve-csms/manager/store"
)

// ExportColumns are the columns of the CDR export (CSV, 44 columns), in their order. A
// column that the manager has nothing for stays empty.
var ExportColumns = [...]string{
	"CDR_ID", "Start_datetime", "End_datetime", "Duration", "Volume",
	"Charge_Point_Address", "Charge_Point_ZIP", "Charge_Point_City", "Charge_Point_Country",
	"Charge_Point_Type", "Product_Type", "Tariff_Type", "Authentication_ID", "Contract_ID",
	"Meter_ID", "OBIS_Code", "Charge_Point_ID", "Service_Provider_ID", "Infra_Provider_ID",
	"Calculated_Cost", "Timezone", "LocalStart_datetime", "LocalEnd_datetime", "Location_ID",
	"OU_Code", "Tariff_Name", "Start_Tariff", "Tariff_kWh", "Token_OU_Code", "Token_OU_Name",
	"OU_Name", "Owner", "Operator", "Sub_Operator", "MeterStart", "MeterStop", "ExternalReference",
	"Charging_Time_Cost", "Parking_Time_Cost", "ConnectorId", "EnergyCosts", "TransactionId",
	"ApprovalStatus", "FirstSuccessfulSync",
}

// SummaryColumns are the columns of the CSV form of the CDR summary, in their order.
var SummaryColumns = [...]string{
	"emsp", "countryCode", "partyId", "currency", "cdrCount", "totalExclVat", "totalInclVat", "totalEnergyKwh",
}

const (
	// ExportDelimiter separates the fields of a line of the CDR export, and of the CSV
	// form of the CDR summary.
	ExportDelimiter = ';'
	// ExportPageSize is how many CDRs an export reads from the store at a time.
	ExportPageSize = store.MaxPageLimit
	// The values of the column ApprovalStatus: a debit CDR, and a credit CDR.
	ExportStatusApproved = "APPROVED"
	ExportStatusCredit   = "CREDIT"
	// NoIssuer stands for the CDRs whose token has no issuer, where an issuer is named as
	// "CC*PID".
	NoIssuer = "none"
	// minExportDecimals is the least number of decimals of an amount of money.
	minExportDecimals = 2
	// The layouts of the times of the export: in UTC, and local with the offset to UTC.
	exportTimeLayout      = "2006-01-02T15:04:05Z"
	exportLocalTimeLayout = "2006-01-02T15:04:05-07:00"
)

// Exporter writes CDRs as the lines of the CDR export. The amounts are those of the CDRs
// as they are stored: nothing is rated again, and nothing is rounded.
//
// An Exporter keeps what it looked up (the orgs, the names of the tariffs) for the lines
// that follow: it is made for one export, and is not for use by several goroutines.
type Exporter struct {
	// Decimals is the number of decimals of the amounts of money: the rounding scale of
	// the manager. An amount always has at least 2 decimals, and never fewer than it
	// needs: a CDR that was stored with another scale keeps every decimal that it has.
	Decimals int
	// Org returns the code and the name that the export gives the org of a CDR (OU_Code
	// and OU_Name). Nil leaves both empty.
	Org func(ctx context.Context, orgId string) (code, name string, err error)
	// TariffName returns the name of a tariff ("" for a tariff that is gone). Nil leaves
	// Tariff_Name empty.
	TariffName func(ctx context.Context, tariffId string) (string, error)

	orgs    map[string][2]string
	tariffs map[string]string
}

// Export writes the CDRs that the filter selects, as the store lists them: by the start
// of their session, then by their id. The first line names the columns. The CDRs are
// read in pages of ExportPageSize and written as they are read, so an export holds no
// more than a page in memory; the page of the filter is not used.
//
// Nothing is written before the first page was read: an error that is returned with
// written false left w untouched. A later error ends an export that is not complete.
func (e *Exporter) Export(ctx context.Context, w io.Writer, cdrs store.CdrStore, filter store.CdrFilter) (written bool, err error) {
	filter.Page = store.PageRequest{Limit: ExportPageSize}
	out := csv.NewWriter(w)
	out.Comma = ExportDelimiter
	for first := true; ; first = false {
		page, next, err := cdrs.ListCdrs(ctx, filter)
		if err != nil {
			return written, fmt.Errorf("export CDRs: %w", err)
		}
		// what a page needs is looked up before the page is written
		rows := make([][]string, len(page))
		for i, cdr := range page {
			if rows[i], err = e.Row(ctx, cdr); err != nil {
				return written, fmt.Errorf("export CDRs: %w", err)
			}
		}

		written = true
		if first {
			if err := out.Write(ExportColumns[:]); err != nil {
				return written, fmt.Errorf("export CDRs: %w", err)
			}
		}
		if err := out.WriteAll(rows); err != nil {
			return written, fmt.Errorf("export CDRs: %w", err)
		}
		if flusher, ok := w.(interface{ Flush() }); ok {
			flusher.Flush()
		}
		if next == "" {
			return written, nil
		}
		if err := ctx.Err(); err != nil {
			return written, fmt.Errorf("export CDRs: %w", err)
		}
		filter.Page.Cursor = next
	}
}

// Row returns the line of a CDR: a value for each of the ExportColumns.
//
// The amounts are without VAT. A credit CDR has the negative amounts that it is stored
// with, and its energy is negative as well, so that the lines of a CDR and of its credit
// CDR add up to nothing. The times of the session are in UTC and, in the local columns,
// in the time zone of the location with its offset (UTC for a CDR without a location).
func (e *Exporter) Row(ctx context.Context, cdr *store.Cdr) ([]string, error) {
	orgCode, orgName, err := e.org(ctx, cdr.OrgId)
	if err != nil {
		return nil, fmt.Errorf("CDR %s: org %s: %w", cdr.Id, cdr.OrgId, err)
	}
	tariffName := ""
	if cdr.TariffId != nil {
		if tariffName, err = e.tariffName(ctx, *cdr.TariffId); err != nil {
			return nil, fmt.Errorf("CDR %s: tariff %s: %w", cdr.Id, *cdr.TariffId, err)
		}
	}

	location := cdr.Location
	if location == nil {
		location = &store.CdrLocation{StationId: events.StationId(cdr.StationKey)}
	}
	zone := time.UTC
	if location.TimeZone != "" {
		if loaded, err := time.LoadLocation(location.TimeZone); err == nil {
			zone = loaded
		}
	}
	status, energyWh := ExportStatusApproved, cdr.TotalEnergyWh
	if cdr.FinancialType == store.CdrFinancialTypeCredit {
		status, energyWh = ExportStatusCredit, -cdr.TotalEnergyWh
	}
	issuerCountry, issuerParty, _ := cdr.Issuer()
	connectorId := ""
	if location.ConnectorId != "" {
		connectorId = location.StationId + "-" + location.ConnectorId
	}
	externalRef := ""
	if len(location.ExternalRefs) > 0 {
		externalRef = location.ExternalRefs[0]
	}

	return []string{
		cdr.OcpiId,
		cdr.StartDateTime.UTC().Format(exportTimeLayout),
		cdr.EndDateTime.UTC().Format(exportTimeLayout),
		exportHours(cdr.TotalTimeS),
		exportKwh(energyWh),
		location.Address,
		text(location.PostalCode),
		location.City,
		location.Country,
		"", // Charge_Point_Type
		"", // Product_Type
		"", // Tariff_Type
		cdr.Token.Uid,
		cdr.Token.ContractId,
		text(cdr.MeterId),
		"", // OBIS_Code
		location.StationId,
		issuerCountry + issuerParty,
		text(cdr.CountryCode) + text(cdr.PartyId),
		e.amount(cdr.TotalCost.ExclVat),
		location.TimeZone,
		cdr.StartDateTime.In(zone).Format(exportLocalTimeLayout),
		cdr.EndDateTime.In(zone).Format(exportLocalTimeLayout),
		location.Id,
		orgCode,
		tariffName,
		e.amount(cdr.TotalFixedCost.ExclVat),
		energyPrice(cdr.Tariff),
		issuerParty,
		"", // Token_OU_Name
		orgName,
		"", // Owner
		"", // Operator
		"", // Sub_Operator
		number(cdr.MeterStartWh),
		number(cdr.MeterStopWh),
		externalRef,
		e.amount(cdr.TotalTimeCost.ExclVat),
		e.amount(cdr.TotalParkingCost.ExclVat),
		connectorId,
		e.amount(cdr.TotalEnergyCost.ExclVat),
		cdr.TransactionId,
		status,
		"", // FirstSuccessfulSync
	}, nil
}

// WriteSummary writes the sums of CDRs as CSV: a line that names the SummaryColumns, and
// a line for each row. The issuer of a row is "CC*PID", or NoIssuer for the CDRs whose
// token has none; the energy is in kWh.
func (e *Exporter) WriteSummary(w io.Writer, rows []store.CdrSummaryRow) error {
	out := csv.NewWriter(w)
	out.Comma = ExportDelimiter
	if err := out.Write(SummaryColumns[:]); err != nil {
		return fmt.Errorf("write the CDR summary: %w", err)
	}
	for _, row := range rows {
		err := out.Write([]string{
			IssuerOf(row.EmspCountryCode, row.EmspPartyId), row.EmspCountryCode, row.EmspPartyId, row.Currency,
			strconv.FormatInt(row.CdrCount, 10), e.amount(row.Total.ExclVat), e.amount(row.Total.InclVat), exportKwh(row.TotalEnergyWh),
		})
		if err != nil {
			return fmt.Errorf("write the CDR summary: %w", err)
		}
	}
	out.Flush()
	if err := out.Error(); err != nil {
		return fmt.Errorf("write the CDR summary: %w", err)
	}
	return nil
}

// IssuerOf names the issuer of tokens with the country code and the party id as "CC*PID",
// and as NoIssuer when it has neither.
func IssuerOf(countryCode, partyId string) string {
	if countryCode == "" && partyId == "" {
		return NoIssuer
	}
	return countryCode + "*" + partyId
}

func (e *Exporter) org(ctx context.Context, orgId string) (code, name string, err error) {
	if e.Org == nil {
		return "", "", nil
	}
	if known, ok := e.orgs[orgId]; ok {
		return known[0], known[1], nil
	}
	if code, name, err = e.Org(ctx, orgId); err != nil {
		return "", "", err
	}
	if e.orgs == nil {
		e.orgs = map[string][2]string{}
	}
	e.orgs[orgId] = [2]string{code, name}
	return code, name, nil
}

func (e *Exporter) tariffName(ctx context.Context, tariffId string) (string, error) {
	if e.TariffName == nil {
		return "", nil
	}
	if name, ok := e.tariffs[tariffId]; ok {
		return name, nil
	}
	name, err := e.TariffName(ctx, tariffId)
	if err != nil {
		return "", err
	}
	if e.tariffs == nil {
		e.tariffs = map[string]string{}
	}
	e.tariffs[tariffId] = name
	return name, nil
}

// amount writes an amount of money with a decimal point: with the decimals of the
// Exporter, at least 2, and with every decimal that the amount has beyond that.
func (e *Exporter) amount(a money.Amount) string {
	decimals := min(max(e.Decimals, minExportDecimals), 4)
	// an amount has 4 decimals as text
	formatted := a.String()
	for cut := 4; cut > decimals && strings.HasSuffix(formatted, "0"); cut-- {
		formatted = strings.TrimSuffix(formatted, "0")
	}
	return formatted
}

// energyPrice returns the price per kWh without VAT of the first energy component of a
// tariff version, with 4 decimals; "" for a session without a tariff, and for a tariff
// that does not charge for energy.
func energyPrice(tariff *store.TariffVersion) string {
	if tariff == nil {
		return ""
	}
	for _, element := range tariff.Elements {
		for _, component := range element.PriceComponents {
			if component.Type == store.PriceComponentEnergy {
				return component.Price.String()
			}
		}
	}
	return ""
}

// exportHours writes a time in seconds as hours with 4 decimals.
func exportHours(seconds int64) string {
	return money.RoundRat(big.NewRat(seconds, 3600), 4, money.RoundHalfUp).String()
}

// exportKwh writes an energy in Wh as kWh with 3 decimals.
func exportKwh(wh int64) string {
	sign := ""
	if wh < 0 {
		sign, wh = "-", -wh
	}
	return fmt.Sprintf("%s%d.%03d", sign, wh/1000, wh%1000)
}

func text(value *string) string {
	if value == nil {
		return ""
	}
	return *value
}

func number(value *int64) string {
	if value == nil {
		return ""
	}
	return strconv.FormatInt(*value, 10)
}
