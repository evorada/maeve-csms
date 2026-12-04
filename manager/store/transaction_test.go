// SPDX-License-Identifier: Apache-2.0

package store_test

import (
	"encoding/base64"
	"math"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	"github.com/thoughtworks/maeve-csms/manager/store"
)

const energyRegister = "Energy.Active.Import.Register"

// sampled is a sampled value with the fields that the options set.
func sampled(value float64, options ...func(*store.SampledValue)) store.SampledValue {
	sv := store.SampledValue{Value: value}
	for _, option := range options {
		option(&sv)
	}
	return sv
}

func measurand(m string) func(*store.SampledValue) {
	return func(sv *store.SampledValue) { sv.Measurand = &m }
}

func location(l string) func(*store.SampledValue) {
	return func(sv *store.SampledValue) { sv.Location = &l }
}

func phase(p string) func(*store.SampledValue) {
	return func(sv *store.SampledValue) { sv.Phase = &p }
}

func sampleContext(c string) func(*store.SampledValue) {
	return func(sv *store.SampledValue) { sv.Context = &c }
}

func unit(u string, multiplier int) func(*store.SampledValue) {
	return func(sv *store.SampledValue) { sv.UnitOfMeasure = &store.UnitOfMeasure{Unit: u, Multipler: multiplier} }
}

// Which sampled values are readings of the energy register of the connector, and what
// they read in Wh.
func TestSampledValueEnergyRegisterWh(t *testing.T) {
	for name, tc := range map[string]struct {
		sample store.SampledValue
		wantWh float64
		wantOk bool
	}{
		"only a value: the register in Wh, by the defaults of OCPP": {sample: sampled(12_500), wantWh: 12_500, wantOk: true},
		"the measurand of the register":                             {sample: sampled(12_500, measurand(energyRegister)), wantWh: 12_500, wantOk: true},
		"Wh":                                                        {sample: sampled(12_500, measurand(energyRegister), unit("Wh", 0)), wantWh: 12_500, wantOk: true},
		"kWh":                                                       {sample: sampled(12.5, measurand(energyRegister), unit("kWh", 0)), wantWh: 12_500, wantOk: true},
		"kWh without a measurand":                                   {sample: sampled(12.5, unit("kWh", 0)), wantWh: 12_500, wantOk: true},
		"a unit without a name is Wh":                               {sample: sampled(12_500, unit("", 0)), wantWh: 12_500, wantOk: true},
		"Wh with the multiplier 3":                                  {sample: sampled(12.5, unit("Wh", 3)), wantWh: 12_500, wantOk: true},
		"Wh with the multiplier -1":                                 {sample: sampled(125_000, unit("Wh", -1)), wantWh: 12_500, wantOk: true},
		"kWh with the multiplier -3":                                {sample: sampled(12_500, unit("kWh", -3)), wantWh: 12_500, wantOk: true},
		"kWh with the multiplier 3":                                 {sample: sampled(0.0125, unit("kWh", 3)), wantWh: 12_500, wantOk: true},
		"at the outlet":                                             {sample: sampled(12_500, location("Outlet")), wantWh: 12_500, wantOk: true},
		"with a context":                                            {sample: sampled(12_500, sampleContext("Transaction.Begin")), wantWh: 12_500, wantOk: true},
		"a fraction of a Wh is kept":                                {sample: sampled(0.0004, unit("kWh", 0)), wantWh: 0.4, wantOk: true},

		"at the inlet":                   {sample: sampled(12_500, measurand(energyRegister), location("Inlet"))},
		"at the body":                    {sample: sampled(12_500, location("Body"))},
		"at the EV":                      {sample: sampled(12_500, location("EV"))},
		"of one phase":                   {sample: sampled(4_200, measurand(energyRegister), phase("L1"))},
		"of one phase, in kWh":           {sample: sampled(4.2, unit("kWh", 0), phase("L2-N"))},
		"the power":                      {sample: sampled(11_000, measurand("Power.Active.Import"), unit("W", 0))},
		"the energy of an interval":      {sample: sampled(500, measurand("Energy.Active.Import.Interval"))},
		"the register of the export":     {sample: sampled(12_500, measurand("Energy.Active.Export.Register"))},
		"a unit that is not of energy":   {sample: sampled(12_500, unit("varh", 0))},
		"the state of charge":            {sample: sampled(80, measurand("SoC"), unit("Percent", 0))},
		"not a number":                   {sample: sampled(math.NaN())},
		"a multiplier beyond any number": {sample: sampled(1, unit("Wh", 400))},
	} {
		t.Run(name, func(t *testing.T) {
			wh, ok := tc.sample.EnergyRegisterWh()
			assert.Equal(t, tc.wantOk, ok)
			assert.InDelta(t, tc.wantWh, wh, 1e-6)
		})
	}
}

// The energy register of a meter value, in whole Wh: for the meter start and the meter
// stop of a transaction.
func TestMeterValueEnergyRegisterWh(t *testing.T) {
	meterValue := func(samples ...store.SampledValue) store.MeterValue {
		return store.MeterValue{Timestamp: "2026-11-28T10:00:00Z", SampledValues: samples}
	}

	for name, tc := range map[string]struct {
		meterValue store.MeterValue
		wantWh     int64
		wantOk     bool
	}{
		"Wh":                     {meterValue: meterValue(sampled(12_500, measurand(energyRegister), unit("Wh", 0))), wantWh: 12_500, wantOk: true},
		"kWh":                    {meterValue: meterValue(sampled(12.5, measurand(energyRegister), unit("kWh", 0))), wantWh: 12_500, wantOk: true},
		"a multiplier":           {meterValue: meterValue(sampled(12.5, measurand(energyRegister), unit("Wh", 3))), wantWh: 12_500, wantOk: true},
		"no measurand":           {meterValue: meterValue(sampled(12.5, unit("kWh", 0))), wantWh: 12_500, wantOk: true},
		"no measurand, no unit":  {meterValue: meterValue(sampled(12_500)), wantWh: 12_500, wantOk: true},
		"a register that is 0":   {meterValue: meterValue(sampled(0, measurand(energyRegister))), wantWh: 0, wantOk: true},
		"above 32 bits, in kWh":  {meterValue: meterValue(sampled(3_000_000.25, unit("kWh", 0))), wantWh: 3_000_000_250, wantOk: true},
		"the first of two":       {meterValue: meterValue(sampled(12.5, unit("kWh", 0)), sampled(12_600, unit("Wh", 0))), wantWh: 12_500, wantOk: true},
		"after other measurands": {meterValue: meterValue(sampled(11_000, measurand("Power.Active.Import"), unit("W", 0)), sampled(80, measurand("SoC")), sampled(12.5, measurand(energyRegister), unit("kWh", 0))), wantWh: 12_500, wantOk: true},
		// the readings of the phases are not the register of the outlet, whatever their order
		"the phases before the outlet": {meterValue: meterValue(
			sampled(4.1, measurand(energyRegister), unit("kWh", 0), phase("L1")),
			sampled(4.2, measurand(energyRegister), unit("kWh", 0), phase("L2")),
			sampled(4.2, measurand(energyRegister), unit("kWh", 0), phase("L3")),
			sampled(12.5, measurand(energyRegister), unit("kWh", 0), location("Outlet")),
		), wantWh: 12_500, wantOk: true},
		"the outlet before a phase": {meterValue: meterValue(
			sampled(12.5, measurand(energyRegister), unit("kWh", 0)),
			sampled(4.1, measurand(energyRegister), unit("kWh", 0), phase("L1")),
		), wantWh: 12_500, wantOk: true},
		// the meter at the inlet counts for the whole charge station
		"the inlet before the outlet": {meterValue: meterValue(
			sampled(98_765.4, measurand(energyRegister), unit("kWh", 0), location("Inlet")),
			sampled(12.5, measurand(energyRegister), unit("kWh", 0), location("Outlet")),
		), wantWh: 12_500, wantOk: true},

		"only the phases":        {meterValue: meterValue(sampled(4.1, unit("kWh", 0), phase("L1")), sampled(4.2, unit("kWh", 0), phase("L2")))},
		"only the inlet":         {meterValue: meterValue(sampled(98_765.4, measurand(energyRegister), unit("kWh", 0), location("Inlet")))},
		"no register at all":     {meterValue: meterValue(sampled(11_000, measurand("Power.Active.Import"), unit("W", 0)), sampled(80, measurand("SoC"), unit("Percent", 0)))},
		"another unit":           {meterValue: meterValue(sampled(12_500, measurand(energyRegister), unit("varh", 0)))},
		"no sampled values":      {meterValue: meterValue()},
		"too large for an int64": {meterValue: meterValue(sampled(1e300, measurand(energyRegister)))},

		// rounded to the nearest Wh, a half away from zero
		"0.9995 kWh is 1000 Wh":                       {meterValue: meterValue(sampled(0.9995, unit("kWh", 0))), wantWh: 1000, wantOk: true},
		"1.0004 kWh is 1000 Wh":                       {meterValue: meterValue(sampled(1.0004, unit("kWh", 0))), wantWh: 1000, wantOk: true},
		"1.0005 kWh is 1001 Wh":                       {meterValue: meterValue(sampled(1.0005, unit("kWh", 0))), wantWh: 1001, wantOk: true},
		"1234.4 Wh is 1234 Wh":                        {meterValue: meterValue(sampled(1234.4, unit("Wh", 0))), wantWh: 1234, wantOk: true},
		"1234.5 Wh is 1235 Wh":                        {meterValue: meterValue(sampled(1234.5, unit("Wh", 0))), wantWh: 1235, wantOk: true},
		"2.01 kWh is not cut to 2009 Wh":              {meterValue: meterValue(sampled(2.01, unit("kWh", 0))), wantWh: 2010, wantOk: true},
		"16.0005 kWh is 16001 Wh":                     {meterValue: meterValue(sampled(16.0005, unit("kWh", 0))), wantWh: 16_001, wantOk: true},
		"a sample that cannot be kept is passed over": {meterValue: meterValue(sampled(1e300), sampled(12.5, unit("kWh", 0))), wantWh: 12_500, wantOk: true},
	} {
		t.Run(name, func(t *testing.T) {
			wh, ok := tc.meterValue.EnergyRegisterWh()
			assert.Equal(t, tc.wantOk, ok)
			assert.Equal(t, tc.wantWh, wh)
		})
	}
}

func TestRoundWh(t *testing.T) {
	for name, tc := range map[string]struct {
		wh     float64
		want   int64
		wantOk bool
	}{
		"a whole number":                     {wh: 12_500, want: 12_500, wantOk: true},
		"below a half":                       {wh: 999.4, want: 999, wantOk: true},
		"a half goes up":                     {wh: 999.5, want: 1000, wantOk: true},
		"a half below zero goes down":        {wh: -999.5, want: -1000, wantOk: true},
		"a hair under a whole Wh":            {wh: 2.01 * 1000, want: 2010, wantOk: true},
		"a hair under a half":                {wh: 16.0005 * 1000, want: 16_001, wantOk: true},
		"just under a half is not a half":    {wh: 999.499, want: 999, wantOk: true},
		"the largest that a float64 is sure": {wh: 9_007_199_254_740_992, want: 9_007_199_254_740_992, wantOk: true},
		"not a number":                       {wh: math.NaN()},
		"infinite":                           {wh: math.Inf(1)},
		"too large":                          {wh: 1e19},
		"too small":                          {wh: -1e19},
	} {
		t.Run(name, func(t *testing.T) {
			got, ok := store.RoundWh(tc.wh)
			assert.Equal(t, tc.wantOk, ok)
			assert.Equal(t, tc.want, got)
		})
	}
}

// The cursor of a list of transactions holds the start, the charge station and the id of
// a transaction, whatever characters they have, and nothing else is a cursor.
func TestTransactionCursor(t *testing.T) {
	start := time.Date(2026, 10, 1, 12, 0, 0, 123456000, time.FixedZone("CEST", 7200))
	for _, after := range []store.TransactionCursor{
		{Start: start, StationKey: "k7f2.CP001", Id: "7f3c2a10-0000-4000-8000-00000000002a"},
		{Start: start, StationKey: `a|b "c",d`, Id: "tx|1"},
		{Start: time.Time{}, StationKey: "cs001", Id: "1"},
	} {
		got, first, err := store.DecodeTransactionCursor(store.EncodeTransactionCursor(after))
		assert.NoError(t, err)
		assert.False(t, first)
		assert.Equal(t, store.TransactionCursor{Start: after.Start.UTC(), StationKey: after.StationKey, Id: after.Id}, got)
		assert.Equal(t, time.UTC, got.Start.Location())
	}

	got, first, err := store.DecodeTransactionCursor("")
	assert.NoError(t, err)
	assert.True(t, first, "no cursor is the first page")
	assert.Equal(t, store.TransactionCursor{}, got)

	encode := func(document string) string {
		return base64.RawURLEncoding.EncodeToString([]byte(document))
	}
	for name, cursor := range map[string]string{
		"not base64":            "%%%",
		"not a list":            encode(`{"start":"2026-10-01T10:00:00Z"}`),
		"two parts":             encode(`["2026-10-01T10:00:00Z","cs001"]`),
		"four parts":            encode(`["2026-10-01T10:00:00Z","cs001","tx-1","more"]`),
		"a start that is none":  encode(`["yesterday","cs001","tx-1"]`),
		"no charge station":     encode(`["2026-10-01T10:00:00Z","","tx-1"]`),
		"no id":                 encode(`["2026-10-01T10:00:00Z","cs001",""]`),
		"a zero byte in a part": encode(`["2026-10-01T10:00:00Z","cs\u0000001","tx-1"]`),
		"a zero byte in the id": encode(`["2026-10-01T10:00:00Z","cs001","tx\u00001"]`),
		"the cursor of a CDR":   store.EncodeCdrCursor(start, "0193b2c6-0000-7000-8000-0000000000c1"),
		"the cursor of an id":   store.EncodeCursor("0193b2c6-0000-7000-8000-0000000000c1"),
	} {
		_, _, err := store.DecodeTransactionCursor(cursor)
		assert.ErrorIs(t, err, store.ErrInvalidCursor, name)
	}
}

func TestCheckTransactionQuery(t *testing.T) {
	for _, status := range []string{store.TransactionStatusActive, store.TransactionStatusCompleted} {
		assert.NoError(t, store.CheckTransactionQuery(store.TransactionQuery{Status: &status}))
	}
	assert.NoError(t, store.CheckTransactionQuery(store.TransactionQuery{}))
	for _, status := range []string{"all", "", "Active"} {
		assert.Error(t, store.CheckTransactionQuery(store.TransactionQuery{Status: &status}), status)
	}
}

func TestCheckCdrFilter(t *testing.T) {
	for _, field := range []string{"", store.CdrPeriodStart, store.CdrPeriodCreated} {
		assert.NoError(t, store.CheckCdrFilter(store.CdrFilter{PeriodField: field}), field)
	}
	for _, field := range []string{"end", "Start", "created_at"} {
		assert.Error(t, store.CheckCdrFilter(store.CdrFilter{PeriodField: field}), field)
	}
}
