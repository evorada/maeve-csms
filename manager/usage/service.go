// SPDX-License-Identifier: Apache-2.0

// Package usage answers what an org used on a UTC day, as the facts that the platform
// bills from: for a meter, one row for each subject that counts on that day.
//
// The facts are read by billing, and read again: the platform pulls a day more than once
// and compares what it got. So the answer for the same data is the same, byte for byte
// (the rows are in one total order and each subject is answered once), and a day is only
// said to be complete once nothing can add a row to it.
package usage

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"k8s.io/utils/clock"

	"github.com/thoughtworks/maeve-csms/manager/events"
	"github.com/thoughtworks/maeve-csms/manager/presence"
	"github.com/thoughtworks/maeve-csms/manager/store"
)

const (
	// MeterActiveConnectors counts the connectors that were registered to an org on a UTC
	// day while their charge station was connected to the manager or talked to it: one
	// fact with the quantity 1 for each connector and day, read from the presence ledger.
	MeterActiveConnectors = "cpms.active_connectors"

	// DefaultCompletenessLag is how long after the end of a UTC day the day is answered
	// as complete.
	DefaultCompletenessLag = 10 * time.Minute
)

var (
	// ErrUnknownMeter says that the meter is not one of Meters.
	ErrUnknownMeter = errors.New("unknown meter")
	// ErrFutureDate says that the day has not begun yet (UTC).
	ErrFutureDate = errors.New("date is in the future")
	// ErrExpiredDate says that the day is older than the days that the ledger keeps.
	ErrExpiredDate = errors.New("date is older than the ledger retention")
)

// Meter describes a meter to the platform, as the manifest lists it.
type Meter struct {
	// Key names the meter, with the product: "cpms.active_connectors".
	Key string
	// Unit is what one unit of the quantity of a fact is.
	Unit string
	// Aggregation says how the facts of a period add up.
	Aggregation string
}

// Meters returns the meters that Service.Usage answers.
func Meters() []Meter {
	return []Meter{
		{Key: MeterActiveConnectors, Unit: "connector-day", Aggregation: "subject_days"},
	}
}

// IsMeter reports whether key names one of Meters.
func IsMeter(key string) bool {
	return slices.ContainsFunc(Meters(), func(m Meter) bool { return m.Key == key })
}

// CheckCompletenessLag returns an error unless a day that is answered as complete lag
// after its end can no longer change: lag must be longer than presence.MaxWriteDelay,
// the time after the end of a day within which the presence ledger can still write a row
// of that day. What lag has above it covers the difference between the clocks of the
// instances of the manager.
func CheckCompletenessLag(lag time.Duration) error {
	if lag <= presence.MaxWriteDelay {
		return fmt.Errorf("must be longer than %s, the time that a row of a finished day can still be written to the presence ledger: %s",
			presence.MaxWriteDelay, lag)
	}
	return nil
}

// Row is one fact: what a subject of an org used on the day of its Report.
type Row struct {
	OrgId string `json:"org_id"`
	// SubjectKey names what was used. A Report has one Row for each subject key.
	SubjectKey string `json:"subject_key"`
	Quantity   int64  `json:"quantity"`
	// Attrs describes the subject. It is never nil, and its JSON has the keys in order.
	Attrs map[string]any `json:"attrs"`
}

// Report is the usage of an org for one meter and one UTC day.
type Report struct {
	Meter string `json:"meter"`
	// Date is the UTC day, YYYY-MM-DD.
	Date string `json:"date"`
	// Complete says that the day has ended and that nothing can add a row to it or
	// change one any more. A Report that is not complete is a state of the day at AsOf.
	Complete bool `json:"complete"`
	// AsOf is the time of the clock of the manager before it read the rows, in UTC.
	AsOf time.Time `json:"as_of"`
	// Rows are the facts, ordered byte by byte by subject key. Never nil.
	Rows []Row `json:"rows"`
}

// Service answers the usage of the orgs from the presence ledger.
type Service struct {
	// Presence is the presence ledger.
	Presence store.PresenceStore
	// Tx, when it is not nil, runs the read of the ledger in a storage transaction. A
	// store with read replicas then reads where the ledger is written, so that a day
	// that is answered as complete has every row that was written, whatever the replicas
	// have by then.
	Tx store.Transactor
	// Clock is nil for the real clock.
	Clock clock.PassiveClock
	// CompletenessLag is how long after the end of a UTC day the day is complete. It
	// must pass CheckCompletenessLag.
	CompletenessLag time.Duration
	// RetentionDays is how many days the ledger keeps besides today (the retention of
	// presence.Retention): an older day is answered with ErrExpiredDate, whether its rows
	// are already removed or not.
	RetentionDays int
}

// Usage returns the facts of the meter for the org and the UTC day of day.
//
// For MeterActiveConnectors that is one Row with the quantity 1 for each subject key
// that the presence ledger has for the org and the day, in the order of the ledger. Two
// rows of the ledger with one subject key (the one connector of an EVSE was replaced by
// a connector with another id that day) are one fact: the same socket is not counted
// twice. Its attrs have the earliest first_seen, the latest last_seen and the ids of the
// row that was seen last.
//
// It returns ErrUnknownMeter for a meter that is not one of Meters, ErrFutureDate for a
// day after today (UTC) and ErrExpiredDate for a day before the days that the ledger
// keeps. An org without rows, also one that the manager does not know, has no facts: the
// Rows are empty, not nil. The error of a store without a presence ledger is
// store.ErrNotImplemented.
func (s *Service) Usage(ctx context.Context, orgId, meter string, day time.Time) (*Report, error) {
	if !IsMeter(meter) {
		return nil, fmt.Errorf("%w: %q", ErrUnknownMeter, meter)
	}
	// a service that is not set up right answers nothing, rather than a day that is
	// complete too early or an expiry that is not the one of the ledger
	if err := CheckCompletenessLag(s.CompletenessLag); err != nil {
		return nil, fmt.Errorf("usage: the completeness lag %w", err)
	}
	if s.RetentionDays < 1 {
		return nil, fmt.Errorf("usage: the retention must be at least 1 day, got %d", s.RetentionDays)
	}

	// the time is taken before the rows are read: what is complete by it was written
	// before the read
	now := time.Now()
	if s.Clock != nil {
		now = s.Clock.Now()
	}
	now = now.UTC()
	today := store.PresenceDay(now)
	day = store.PresenceDay(day)
	if day.After(today) {
		return nil, ErrFutureDate
	}
	if day.Before(today.AddDate(0, 0, -s.RetentionDays)) {
		return nil, ErrExpiredDate
	}

	var ledger []*store.ConnectorPresenceDay
	list := func(ctx context.Context) error {
		var err error
		ledger, err = s.Presence.ListConnectorPresence(ctx, orgId, day)
		return err
	}
	var err error
	if s.Tx != nil {
		err = s.Tx.RunInTx(ctx, list)
	} else {
		err = list(ctx)
	}
	if err != nil {
		return nil, fmt.Errorf("usage: list the presence of the connectors: %w", err)
	}

	return &Report{
		Meter:    meter,
		Date:     day.Format(time.DateOnly),
		Complete: !now.Before(day.AddDate(0, 0, 1).Add(s.CompletenessLag)),
		AsOf:     now,
		Rows:     activeConnectorRows(ledger),
	}, nil
}

// activeConnectorRows returns the facts of MeterActiveConnectors for the rows of the
// presence ledger of one org and day: one for each subject key, in the order in which
// the ledger has the subject keys.
func activeConnectorRows(ledger []*store.ConnectorPresenceDay) []Row {
	// the rows of the ledger by subject key; position says where a subject key is in it
	subjects := make([]store.ConnectorPresenceDay, 0, len(ledger))
	position := make(map[string]int, len(ledger))
	for _, row := range ledger {
		if row == nil {
			continue
		}
		at, seen := position[row.SubjectKey]
		if !seen {
			position[row.SubjectKey] = len(subjects)
			subjects = append(subjects, *row)
			continue
		}
		subject := &subjects[at]
		first := subject.FirstSeen
		if row.FirstSeen.Before(first) {
			first = row.FirstSeen
		}
		// the ids of the row that was seen last; of two that were seen at the same time,
		// those of the later one in the order of the ledger
		if !row.LastSeen.Before(subject.LastSeen) {
			*subject = *row
		}
		subject.FirstSeen = first
	}

	rows := make([]Row, len(subjects))
	for i, subject := range subjects {
		rows[i] = Row{
			OrgId:      subject.OrgId,
			SubjectKey: subject.SubjectKey,
			Quantity:   1,
			Attrs: map[string]any{
				"station":      events.StationId(subject.StationKey),
				"station_key":  subject.StationKey,
				"evse_id":      subject.EvseId,
				"connector_id": subject.ConnectorId,
				"first_seen":   timestamp(subject.FirstSeen),
				"last_seen":    timestamp(subject.LastSeen),
			},
		}
	}
	return rows
}

// timestamp is a time of the presence ledger as a fact has it: RFC 3339 in UTC, to the
// microsecond that the ledger keeps, without the zeros at the end of the fraction.
func timestamp(t time.Time) string {
	return store.PresenceTimestamp(t).Format(time.RFC3339Nano)
}
