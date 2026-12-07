// SPDX-License-Identifier: Apache-2.0

package sessionrules

import (
	"time"

	"github.com/thoughtworks/maeve-csms/manager/store"
)

// PeriodBounds returns the monthly period that contains now: it starts on anchorDay at
// 00:00 in loc and ends one calendar month later, on the same day at 00:00 in loc. The
// anchor day is clamped to the days that every month has (store.MinAnchorDay to
// store.MaxAnchorDay). A nil loc is UTC. The bounds are in loc: a period that spans a
// change of daylight saving time is an hour shorter or longer than its calendar days.
func PeriodBounds(now time.Time, anchorDay int, loc *time.Location) (start, end time.Time) {
	if loc == nil {
		loc = time.UTC
	}
	anchorDay = min(max(anchorDay, store.MinAnchorDay), store.MaxAnchorDay)

	year, month, day := now.In(loc).Date()
	if day < anchorDay {
		// the period started in the month before
		month--
	}
	start = time.Date(year, month, anchorDay, 0, 0, 0, 0, loc)
	end = time.Date(year, month+1, anchorDay, 0, 0, 0, 0, loc)
	return start, end
}
