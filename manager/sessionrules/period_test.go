// SPDX-License-Identifier: Apache-2.0

package sessionrules_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thoughtworks/maeve-csms/manager/sessionrules"
)

func utc(year int, month time.Month, day, hour, minute int) time.Time {
	return time.Date(year, month, day, hour, minute, 0, 0, time.UTC)
}

func TestPeriodBounds(t *testing.T) {
	for name, tc := range map[string]struct {
		now        time.Time
		anchorDay  int
		start, end time.Time
	}{
		"anchor 1 at the first instant of the 1st": {
			now: utc(2026, 12, 1, 0, 0), anchorDay: 1,
			start: utc(2026, 12, 1, 0, 0), end: utc(2027, 1, 1, 0, 0),
		},
		"anchor 1 at the last instant of a month": {
			now: utc(2026, 11, 30, 23, 59), anchorDay: 1,
			start: utc(2026, 11, 1, 0, 0), end: utc(2026, 12, 1, 0, 0),
		},
		"anchor 15 on the 10th is the period of the month before": {
			now: utc(2026, 3, 10, 12, 0), anchorDay: 15,
			start: utc(2026, 2, 15, 0, 0), end: utc(2026, 3, 15, 0, 0),
		},
		"anchor 15 on the 15th": {
			now: utc(2026, 3, 15, 8, 0), anchorDay: 15,
			start: utc(2026, 3, 15, 0, 0), end: utc(2026, 4, 15, 0, 0),
		},
		"anchor 15 in January is the period of December": {
			now: utc(2027, 1, 10, 12, 0), anchorDay: 15,
			start: utc(2026, 12, 15, 0, 0), end: utc(2027, 1, 15, 0, 0),
		},
		"anchor 31 is clamped to 28": {
			now: utc(2026, 2, 28, 12, 0), anchorDay: 31,
			start: utc(2026, 2, 28, 0, 0), end: utc(2026, 3, 28, 0, 0),
		},
		"anchor 31 is clamped to 28, the day before": {
			now: utc(2026, 2, 27, 12, 0), anchorDay: 31,
			start: utc(2026, 1, 28, 0, 0), end: utc(2026, 2, 28, 0, 0),
		},
		"anchor 0 is clamped to 1": {
			now: utc(2026, 2, 27, 12, 0), anchorDay: 0,
			start: utc(2026, 2, 1, 0, 0), end: utc(2026, 3, 1, 0, 0),
		},
		"January ends with February": {
			now: utc(2026, 1, 31, 12, 0), anchorDay: 1,
			start: utc(2026, 1, 1, 0, 0), end: utc(2026, 2, 1, 0, 0),
		},
		"February ends with March": {
			now: utc(2026, 2, 28, 23, 59), anchorDay: 1,
			start: utc(2026, 2, 1, 0, 0), end: utc(2026, 3, 1, 0, 0),
		},
		"March starts after February": {
			now: utc(2026, 3, 1, 0, 0), anchorDay: 1,
			start: utc(2026, 3, 1, 0, 0), end: utc(2026, 4, 1, 0, 0),
		},
	} {
		start, end := sessionrules.PeriodBounds(tc.now, tc.anchorDay, time.UTC)
		assert.Equal(t, tc.start, start, name)
		assert.Equal(t, tc.end, end, name)
	}

	// no time zone is UTC
	start, end := sessionrules.PeriodBounds(utc(2026, 3, 10, 12, 0), 1, nil)
	assert.Equal(t, utc(2026, 3, 1, 0, 0), start)
	assert.Equal(t, utc(2026, 4, 1, 0, 0), end)
}

func TestPeriodBoundsInATimeZoneAcrossADaylightSavingTimeChange(t *testing.T) {
	madrid, err := time.LoadLocation("Europe/Madrid")
	require.NoError(t, err)

	// on 29 March 2026 Madrid goes from CET (UTC+1) to CEST (UTC+2)
	start, end := sessionrules.PeriodBounds(utc(2026, 3, 15, 12, 0), 1, madrid)
	assert.Equal(t, utc(2026, 2, 28, 23, 0), start.UTC(), "midnight of 1 March in CET")
	assert.Equal(t, utc(2026, 3, 31, 22, 0), end.UTC(), "midnight of 1 April in CEST")
	assert.Equal(t, 31*24*time.Hour-time.Hour, end.Sub(start), "the period is an hour shorter")

	// half past midnight in Madrid on 1 March is still the last day of February in UTC
	start, end = sessionrules.PeriodBounds(utc(2026, 2, 28, 23, 30), 1, madrid)
	assert.Equal(t, utc(2026, 2, 28, 23, 0), start.UTC(), "the period of March in Madrid")
	assert.Equal(t, utc(2026, 3, 31, 22, 0), end.UTC())
	// and half an hour before, it is February in Madrid
	start, _ = sessionrules.PeriodBounds(utc(2026, 2, 28, 22, 30), 1, madrid)
	assert.Equal(t, utc(2026, 1, 31, 23, 0), start.UTC())

	// on 25 October 2026 Madrid goes back to CET: that period is an hour longer
	start, end = sessionrules.PeriodBounds(utc(2026, 10, 20, 12, 0), 15, madrid)
	assert.Equal(t, utc(2026, 10, 14, 22, 0), start.UTC())
	assert.Equal(t, utc(2026, 11, 14, 23, 0), end.UTC())
	assert.Equal(t, 31*24*time.Hour+time.Hour, end.Sub(start))
}
