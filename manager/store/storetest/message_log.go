// SPDX-License-Identifier: Apache-2.0

package storetest

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thoughtworks/maeve-csms/manager/store"
)

const (
	logStation      = "k7f2.cs001"
	logOtherStation = "k7f2.cs002"
)

// logDay is the first day of the message log tests; the frames of a test are on that day
// and the next one.
var logDay = time.Date(2026, 11, 28, 0, 0, 0, 0, time.UTC)

// logAt is a time on the first day of the tests.
func logAt(hour, minute, second int) time.Time {
	return logDay.Add(time.Duration(hour)*time.Hour + time.Duration(minute)*time.Minute + time.Duration(second)*time.Second)
}

// logFrame is a frame of orgA's station logStation over OCPP 1.6.
func logFrame(ts time.Time, direction store.MessageDirection, messageType int, action, messageId, payload string) *store.MessageLogEntry {
	e := &store.MessageLogEntry{
		Timestamp:   ts,
		OrgId:       orgA,
		StationKey:  logStation,
		OcppVersion: "1.6",
		Direction:   direction,
		MessageType: messageType,
		Action:      action,
		MessageId:   messageId,
	}
	if payload != "" {
		e.Payload = json.RawMessage(payload)
		e.PayloadBytes = len(payload)
	}
	return e
}

func logCall(ts time.Time, direction store.MessageDirection, action, messageId string) *store.MessageLogEntry {
	return logFrame(ts, direction, store.MessageLogTypeCall, action, messageId, `{"call":"`+messageId+`"}`)
}

func logResult(ts time.Time, direction store.MessageDirection, action, messageId string) *store.MessageLogEntry {
	return logFrame(ts, direction, store.MessageLogTypeCallResult, action, messageId, `{"result":"`+messageId+`"}`)
}

func logError(ts time.Time, direction store.MessageDirection, action, messageId string) *store.MessageLogEntry {
	e := logFrame(ts, direction, store.MessageLogTypeCallError, action, messageId, "")
	e.ErrorCode = ptr("NotSupported")
	e.ErrorDescription = ptr("no " + action)
	return e
}

// logQuery is a query of every frame of orgA's station logStation on the two days of the
// tests.
func logQuery() store.MessageLogQuery {
	return store.MessageLogQuery{
		OrgId:      orgA,
		StationKey: logStation,
		From:       logDay,
		To:         logDay.AddDate(0, 0, 2),
		Limit:      store.MaxMessageLogQueryLimit,
	}
}

// logKeys names the entries by their message ids and types, as "<message id>/<type>".
func logKeys(entries []*store.MessageLogEntry) []string {
	keys := make([]string, len(entries))
	for i, e := range entries {
		keys[i] = fmt.Sprintf("%s/%d", e.MessageId, e.MessageType)
	}
	return keys
}

func appendLog(t *testing.T, s store.Engine, entries ...*store.MessageLogEntry) {
	t.Helper()
	require.NoError(t, s.AppendMessageLog(context.Background(), entries))
}

func queryLog(t *testing.T, s store.Engine, q store.MessageLogQuery) *store.MessageLogPage {
	t.Helper()
	page, err := s.QueryMessageLog(context.Background(), q)
	require.NoError(t, err)
	require.NotNil(t, page)
	require.NotNil(t, page.Entries)
	return page
}

// TestMessageLogStore tests store.MessageLogStore.
func TestMessageLogStore(t *testing.T, newStore func(t *testing.T) store.Engine) {
	ctx := context.Background()

	t.Run("an appended batch is read back, the newest first", func(t *testing.T) {
		s := newStore(t)
		// a time in another zone, with nanoseconds: stored in UTC, to the microsecond
		paris, err := time.LoadLocation("Europe/Paris")
		require.NoError(t, err)
		late := time.Date(2026, 11, 29, 1, 30, 0, 123456789, paris) // 2026-11-29 00:30:00.123456789 UTC
		boot := logCall(logAt(23, 59, 59), store.MessageDirectionIn, "BootNotification", "m1")
		boot.TraceId = ptr("4bf92f3577b34da6a3ce929d0e0e4736")
		boot.PayloadBytes = 999
		boot.Truncated = true
		accepted := logResult(late, store.MessageDirectionOut, "BootNotification", "m1")
		failed := logError(logAt(10, 0, 0), store.MessageDirectionOut, "DataTransfer", "m0")
		batch := []*store.MessageLogEntry{boot, accepted, failed}
		require.NoError(t, s.AppendMessageLog(ctx, batch))

		for _, e := range batch {
			assert.NotZero(t, e.Id)
			assert.Equal(t, time.UTC, e.Timestamp.Location())
		}
		assert.Less(t, boot.Id, accepted.Id, "the ids follow the batch")
		assert.Less(t, accepted.Id, failed.Id, "the ids follow the batch")
		assert.Equal(t, time.Date(2026, 11, 29, 0, 30, 0, 123456000, time.UTC), accepted.Timestamp)

		// frames of another station and of another org with the same station key
		other := logCall(logAt(12, 0, 0), store.MessageDirectionIn, "Heartbeat", "x1")
		other.StationKey = logOtherStation
		otherOrg := logCall(logAt(12, 0, 0), store.MessageDirectionIn, "Heartbeat", "x2")
		otherOrg.OrgId = orgB
		appendLog(t, s, other, otherOrg)

		page := queryLog(t, s, logQuery())
		assert.Nil(t, page.Next)
		require.Equal(t, []string{"m1/3", "m1/2", "m0/4"}, logKeys(page.Entries))

		got := page.Entries[1]
		assert.Equal(t, boot.Id, got.Id)
		assert.Equal(t, logAt(23, 59, 59), got.Timestamp)
		assert.Equal(t, orgA, got.OrgId)
		assert.Equal(t, logStation, got.StationKey)
		assert.Equal(t, "1.6", got.OcppVersion)
		assert.Equal(t, store.MessageDirectionIn, got.Direction)
		assert.Equal(t, store.MessageLogTypeCall, got.MessageType)
		assert.Equal(t, "BootNotification", got.Action)
		assert.JSONEq(t, `{"call":"m1"}`, string(got.Payload))
		assert.Equal(t, 999, got.PayloadBytes)
		assert.True(t, got.Truncated)
		assert.Equal(t, ptr("4bf92f3577b34da6a3ce929d0e0e4736"), got.TraceId)
		assert.Nil(t, got.ErrorCode)
		assert.Nil(t, got.ErrorDescription)
		assert.Nil(t, got.Reply)

		assert.Equal(t, accepted.Timestamp, page.Entries[0].Timestamp, "read back as stored")
		assert.Equal(t, accepted.Id, page.Entries[0].Id)

		errorFrame := page.Entries[2]
		assert.Nil(t, errorFrame.Payload)
		assert.Zero(t, errorFrame.PayloadBytes)
		assert.False(t, errorFrame.Truncated)
		assert.Nil(t, errorFrame.TraceId)
		assert.Equal(t, ptr("NotSupported"), errorFrame.ErrorCode)
		assert.Equal(t, ptr("no DataTransfer"), errorFrame.ErrorDescription)

		// an org id in capitals is the same org
		q := logQuery()
		q.OrgId = strings.ToUpper(orgA)
		assert.Equal(t, []string{"m1/3", "m1/2", "m0/4"}, logKeys(queryLog(t, s, q).Entries))
		q = logQuery()
		q.StationKey = logOtherStation
		assert.Equal(t, []string{"x1/2"}, logKeys(queryLog(t, s, q).Entries))
		q = logQuery()
		q.OrgId = orgB
		assert.Equal(t, []string{"x2/2"}, logKeys(queryLog(t, s, q).Entries))

		// an empty batch writes nothing
		require.NoError(t, s.AppendMessageLog(ctx, nil))
		require.NoError(t, s.AppendMessageLog(ctx, []*store.MessageLogEntry{}))
		assert.Len(t, queryLog(t, s, logQuery()).Entries, 3)
	})

	t.Run("filters", func(t *testing.T) {
		s := newStore(t)
		appendLog(t, s,
			logCall(logAt(9, 0, 0), store.MessageDirectionIn, "Authorize", "a1"),
			logResult(logAt(9, 0, 1), store.MessageDirectionOut, "Authorize", "a1"),
			logCall(logAt(10, 0, 0), store.MessageDirectionOut, "Reset", "r1"),
			logError(logAt(10, 0, 1), store.MessageDirectionIn, "Reset", "r1"),
			logCall(logAt(11, 0, 0), store.MessageDirectionIn, "Heartbeat", "h1"),
			logResult(logAt(11, 0, 1), store.MessageDirectionOut, "Heartbeat", "h1"),
			logCall(logDay.AddDate(0, 0, 1), store.MessageDirectionIn, "Heartbeat", "h2"),
		)
		for name, c := range map[string]struct {
			change func(q *store.MessageLogQuery)
			want   []string
		}{
			"none": {func(q *store.MessageLogQuery) {},
				[]string{"h2/2", "h1/3", "h1/2", "r1/4", "r1/2", "a1/3", "a1/2"}},
			"actions": {func(q *store.MessageLogQuery) { q.Actions = []string{"Reset", "Heartbeat"} },
				[]string{"h2/2", "h1/3", "h1/2", "r1/4", "r1/2"}},
			"an action that no frame has": {func(q *store.MessageLogQuery) { q.Actions = []string{"Unknown"} },
				[]string{}},
			"message types": {func(q *store.MessageLogQuery) { q.MessageTypes = []int{3, 4} },
				[]string{"h1/3", "r1/4", "a1/3"}},
			"a message type that no frame has": {func(q *store.MessageLogQuery) { q.MessageTypes = []int{9} },
				[]string{}},
			"message id": {func(q *store.MessageLogQuery) { q.MessageId = ptr("r1") },
				[]string{"r1/4", "r1/2"}},
			"direction in": {func(q *store.MessageLogQuery) { q.Direction = ptr(store.MessageDirectionIn) },
				[]string{"h2/2", "h1/2", "r1/4", "a1/2"}},
			"direction out": {func(q *store.MessageLogQuery) { q.Direction = ptr(store.MessageDirectionOut) },
				[]string{"h1/3", "r1/2", "a1/3"}},
			"from is in, to is out": {func(q *store.MessageLogQuery) { q.From, q.To = logAt(9, 0, 1), logAt(11, 0, 0) },
				[]string{"r1/4", "r1/2", "a1/3"}},
			"the first day": {func(q *store.MessageLogQuery) { q.To = logDay.AddDate(0, 0, 1) },
				[]string{"h1/3", "h1/2", "r1/4", "r1/2", "a1/3", "a1/2"}},
			"the second day": {func(q *store.MessageLogQuery) { q.From = logDay.AddDate(0, 0, 1) },
				[]string{"h2/2"}},
			"an empty range": {func(q *store.MessageLogQuery) { q.From, q.To = logAt(10, 0, 0), logAt(10, 0, 0) },
				[]string{}},
			"together": {func(q *store.MessageLogQuery) {
				q.Actions = []string{"Heartbeat", "Reset"}
				q.MessageTypes = []int{2}
				q.Direction = ptr(store.MessageDirectionIn)
				q.To = logDay.AddDate(0, 0, 1)
			}, []string{"h1/2"}},
			"another org": {func(q *store.MessageLogQuery) { q.OrgId = orgB }, []string{}},
		} {
			t.Run(name, func(t *testing.T) {
				q := logQuery()
				c.change(&q)
				assert.Equal(t, c.want, logKeys(queryLog(t, s, q).Entries))
			})
		}
	})

	t.Run("pages", func(t *testing.T) {
		s := newStore(t)
		// 250 frames, five at each time, so that the id decides within a time
		var batch []*store.MessageLogEntry
		for i := range 250 {
			batch = append(batch, logCall(logAt(8, i/5, 0), store.MessageDirectionIn, "Heartbeat", fmt.Sprintf("h%03d", i)))
		}
		appendLog(t, s, batch...)

		var seen []string
		q := logQuery()
		q.Limit = 100
		for page := 1; ; page++ {
			got := queryLog(t, s, q)
			switch page {
			case 1, 2:
				require.Len(t, got.Entries, 100, "page %d", page)
				require.NotNil(t, got.Next, "page %d", page)
				last := got.Entries[len(got.Entries)-1]
				assert.Equal(t, store.MessageLogCursor{Timestamp: last.Timestamp, Id: last.Id}, *got.Next)
			default:
				require.Len(t, got.Entries, 50)
				assert.Nil(t, got.Next)
			}
			seen = append(seen, logKeys(got.Entries)...)
			if got.Next == nil {
				break
			}
			q.After = got.Next
		}
		want := make([]string, 250)
		for i := range want {
			want[i] = fmt.Sprintf("h%03d/2", 249-i)
		}
		assert.Equal(t, want, seen, "no frame twice, none left out, the newest first")

		// a page that ends on the last frame tells no next page
		q = logQuery()
		q.Limit = 250
		assert.Nil(t, queryLog(t, s, q).Next)
		// a cursor made from a frame that was read back starts right after it
		q = logQuery()
		q.Limit = 1
		first := queryLog(t, s, q)
		q.After = &store.MessageLogCursor{Timestamp: first.Entries[0].Timestamp, Id: first.Entries[0].Id}
		assert.Equal(t, []string{"h248/2"}, logKeys(queryLog(t, s, q).Entries))
	})

	t.Run("pairs", func(t *testing.T) {
		s := newStore(t)
		call := func(ts time.Time, direction store.MessageDirection, action, messageId string) *store.MessageLogEntry {
			return logCall(ts, direction, action, messageId)
		}
		replyFromOtherOrg := logResult(logAt(13, 0, 1), store.MessageDirectionOut, "Heartbeat", "p6")
		replyFromOtherOrg.OrgId = orgB
		appendLog(t, s,
			// an inbound call and its outbound result
			call(logAt(8, 0, 0), store.MessageDirectionIn, "Authorize", "p1"),
			logResult(logAt(8, 0, 1), store.MessageDirectionOut, "Authorize", "p1"),
			// an outbound call and the inbound error
			call(logAt(9, 0, 0), store.MessageDirectionOut, "Reset", "p2"),
			logError(logAt(9, 0, 2), store.MessageDirectionIn, "Reset", "p2"),
			// a call without a reply
			call(logAt(10, 0, 0), store.MessageDirectionIn, "Heartbeat", "p3"),
			// replies at the end of the hour: the one at the end is not in it
			call(logAt(11, 0, 0), store.MessageDirectionIn, "Heartbeat", "p4"),
			logResult(logAt(12, 0, 0), store.MessageDirectionOut, "Heartbeat", "p4"),
			call(logAt(11, 30, 0), store.MessageDirectionIn, "Heartbeat", "p5"),
			logResult(logAt(12, 30, 0).Add(-time.Microsecond), store.MessageDirectionOut, "Heartbeat", "p5"),
			// a reply of another org (same station key and message id), and a reply in the
			// direction of the call
			call(logAt(13, 0, 0), store.MessageDirectionIn, "Heartbeat", "p6"),
			replyFromOtherOrg,
			logResult(logAt(13, 0, 2), store.MessageDirectionIn, "Heartbeat", "p6"),
			// two replies: the first one; a reply before the call does not count
			logResult(logAt(13, 59, 0), store.MessageDirectionOut, "Heartbeat", "p7"),
			call(logAt(14, 0, 0), store.MessageDirectionIn, "Heartbeat", "p7"),
			logError(logAt(14, 0, 2), store.MessageDirectionOut, "Heartbeat", "p7"),
			logResult(logAt(14, 0, 1), store.MessageDirectionOut, "Heartbeat", "p7"),
		)

		q := logQuery()
		q.Pair = true
		q.MessageTypes = []int{store.MessageLogTypeCallResult} // not used with Pair
		page := queryLog(t, s, q)
		require.Equal(t, []string{"p7/2", "p6/2", "p5/2", "p4/2", "p3/2", "p2/2", "p1/2"}, logKeys(page.Entries))
		replies := map[string]string{}
		for _, e := range page.Entries {
			if e.Reply == nil {
				replies[e.MessageId] = "none"
				continue
			}
			assert.Nil(t, e.Reply.Reply)
			replies[e.MessageId] = fmt.Sprintf("%d %s %s", e.Reply.MessageType, e.Reply.Direction, e.Reply.Timestamp.Format("15:04:05.000000"))
		}
		assert.Equal(t, map[string]string{
			"p1": "3 out 08:00:01.000000",
			"p2": "4 in 09:00:02.000000",
			"p3": "none",
			"p4": "none",
			"p5": "3 out 12:29:59.999999",
			"p6": "none",
			"p7": "3 out 14:00:01.000000",
		}, replies)

		// the reply as stored
		reply := page.Entries[5].Reply
		require.NotNil(t, reply)
		assert.NotZero(t, reply.Id)
		assert.Equal(t, orgA, reply.OrgId)
		assert.Equal(t, logStation, reply.StationKey)
		assert.Equal(t, "1.6", reply.OcppVersion)
		assert.Equal(t, "Reset", reply.Action)
		assert.Equal(t, "p2", reply.MessageId)
		assert.Nil(t, reply.Payload)
		assert.Equal(t, ptr("NotSupported"), reply.ErrorCode)
		assert.Equal(t, ptr("no Reset"), reply.ErrorDescription)
		result := page.Entries[6].Reply
		require.NotNil(t, result)
		assert.JSONEq(t, `{"result":"p1"}`, string(result.Payload))
		assert.Equal(t, len(`{"result":"p1"}`), result.PayloadBytes)

		// the filters apply to the calls
		q.Actions = []string{"Reset", "Authorize"}
		assert.Equal(t, []string{"p2/2", "p1/2"}, logKeys(queryLog(t, s, q).Entries))
		q.Actions = nil
		q.Direction = ptr(store.MessageDirectionOut)
		assert.Equal(t, []string{"p2/2"}, logKeys(queryLog(t, s, q).Entries))
		q.Direction = nil
		q.MessageId = ptr("p7")
		assert.Equal(t, []string{"p7/2"}, logKeys(queryLog(t, s, q).Entries))
		q.MessageId = nil
		// pages
		q.Limit = 4
		first := queryLog(t, s, q)
		assert.Equal(t, []string{"p7/2", "p6/2", "p5/2", "p4/2"}, logKeys(first.Entries))
		require.NotNil(t, first.Next)
		q.After = first.Next
		second := queryLog(t, s, q)
		assert.Equal(t, []string{"p3/2", "p2/2", "p1/2"}, logKeys(second.Entries))
		assert.Nil(t, second.Next)
		require.NotNil(t, second.Entries[1].Reply)
		assert.Equal(t, store.MessageLogTypeCallError, second.Entries[1].Reply.MessageType)
	})

	t.Run("exchange", func(t *testing.T) {
		s := newStore(t)
		otherOrg := logResult(logAt(10, 0, 1), store.MessageDirectionOut, "Reset", "e1")
		otherOrg.OrgId = orgB
		otherStation := logResult(logAt(10, 0, 1), store.MessageDirectionOut, "Reset", "e1")
		otherStation.StationKey = logOtherStation
		appendLog(t, s,
			logResult(logAt(10, 0, 3), store.MessageDirectionIn, "Reset", "e1"),
			logCall(logAt(10, 0, 0), store.MessageDirectionOut, "Reset", "e1"),
			logCall(logAt(10, 0, 0), store.MessageDirectionOut, "Reset", "e2"),
			logCall(logAt(9, 0, 0), store.MessageDirectionOut, "Reset", "e1"),
			otherOrg, otherStation,
		)
		exchange := func(around time.Time, window time.Duration) []string {
			t.Helper()
			frames, err := s.GetMessageExchange(ctx, orgA, logStation, "e1", around, window)
			require.NoError(t, err)
			require.NotNil(t, frames)
			keys := make([]string, len(frames))
			for i, f := range frames {
				keys[i] = fmt.Sprintf("%d %s", f.MessageType, f.Timestamp.Format("15:04:05"))
			}
			return keys
		}
		assert.Equal(t, []string{"2 10:00:00", "3 10:00:03"}, exchange(logAt(10, 0, 0), time.Minute))
		assert.Equal(t, []string{"2 10:00:00", "3 10:00:03"}, exchange(logAt(10, 0, 0), 3*time.Second), "both ends are in")
		assert.Equal(t, []string{"2 10:00:00"}, exchange(logAt(10, 0, 0), 2*time.Second))
		assert.Equal(t, []string{"2 09:00:00", "2 10:00:00", "3 10:00:03"}, exchange(logAt(9, 30, 0), time.Hour))
		assert.Equal(t, []string{}, exchange(logAt(20, 0, 0), time.Minute))

		frames, err := s.GetMessageExchange(ctx, strings.ToUpper(orgB), logStation, "e1", logAt(10, 0, 0), time.Minute)
		require.NoError(t, err)
		require.Len(t, frames, 1)
		assert.Equal(t, orgB, frames[0].OrgId)

		_, err = s.GetMessageExchange(ctx, orgA, logStation, "e1", logAt(10, 0, 0), -time.Second)
		assert.Error(t, err, "a negative window")
		_, err = s.GetMessageExchange(ctx, "not-a-uuid", logStation, "e1", logAt(10, 0, 0), time.Minute)
		assert.Error(t, err)
	})

	t.Run("prune keeps the day of the cutoff", func(t *testing.T) {
		s := newStore(t)
		appendLog(t, s,
			logCall(logDay.AddDate(0, 0, -2), store.MessageDirectionIn, "Heartbeat", "d-2"),
			logCall(logDay.AddDate(0, 0, -1).Add(24*time.Hour-time.Microsecond), store.MessageDirectionIn, "Heartbeat", "d-1"),
			logCall(logDay, store.MessageDirectionIn, "Heartbeat", "d0"),
			logCall(logAt(23, 0, 0), store.MessageDirectionIn, "Heartbeat", "d0-late"),
			logCall(logDay.AddDate(0, 0, 1), store.MessageDirectionIn, "Heartbeat", "d1"),
		)
		removed, err := s.PruneMessageLog(ctx, logAt(15, 0, 0))
		require.NoError(t, err)
		assert.Positive(t, removed)

		q := logQuery()
		q.From = logDay.AddDate(0, 0, -3)
		assert.Equal(t, []string{"d1/2", "d0-late/2", "d0/2"}, logKeys(queryLog(t, s, q).Entries))

		_, err = s.PruneMessageLog(ctx, time.Time{})
		assert.Error(t, err, "no time")
	})

	t.Run("delete the log of an org", func(t *testing.T) {
		s := newStore(t)
		ofOrgB := func(e *store.MessageLogEntry) *store.MessageLogEntry {
			e.OrgId = orgB
			return e
		}
		appendLog(t, s,
			logCall(logAt(8, 0, 0), store.MessageDirectionIn, "Heartbeat", "a1"),
			logCall(logDay.AddDate(0, 0, 1), store.MessageDirectionIn, "Heartbeat", "a2"),
			ofOrgB(logCall(logAt(8, 0, 0), store.MessageDirectionIn, "Heartbeat", "b1")),
		)
		deleted, err := s.DeleteMessageLogForOrg(ctx, strings.ToUpper(orgA))
		require.NoError(t, err)
		assert.Equal(t, int64(2), deleted)
		assert.Empty(t, queryLog(t, s, logQuery()).Entries)
		q := logQuery()
		q.OrgId = orgB
		assert.Equal(t, []string{"b1/2"}, logKeys(queryLog(t, s, q).Entries))

		deleted, err = s.DeleteMessageLogForOrg(ctx, orgA)
		require.NoError(t, err)
		assert.Zero(t, deleted)
		_, err = s.DeleteMessageLogForOrg(ctx, "not-a-uuid")
		assert.Error(t, err)
	})

	t.Run("a batch with an entry that the manager set wrong is refused", func(t *testing.T) {
		valid := func() *store.MessageLogEntry {
			return logCall(logAt(8, 0, 0), store.MessageDirectionIn, "Heartbeat", "v1")
		}
		for name, change := range map[string]func(e *store.MessageLogEntry){
			"no timestamp":           func(e *store.MessageLogEntry) { e.Timestamp = time.Time{} },
			"an org id not a UUID":   func(e *store.MessageLogEntry) { e.OrgId = "org-a" },
			"no org id":              func(e *store.MessageLogEntry) { e.OrgId = "" },
			"no station key":         func(e *store.MessageLogEntry) { e.StationKey = "" },
			"a long station key":     func(e *store.MessageLogEntry) { e.StationKey = strings.Repeat("s", 81) },
			"no OCPP version":        func(e *store.MessageLogEntry) { e.OcppVersion = "" },
			"a long OCPP version":    func(e *store.MessageLogEntry) { e.OcppVersion = "2.0.1.1.1" },
			"no direction":           func(e *store.MessageLogEntry) { e.Direction = "" },
			"an unknown direction":   func(e *store.MessageLogEntry) { e.Direction = "both" },
			"message type 1":         func(e *store.MessageLogEntry) { e.MessageType = 1 },
			"message type 5":         func(e *store.MessageLogEntry) { e.MessageType = 5 },
			"negative payload bytes": func(e *store.MessageLogEntry) { e.PayloadBytes = -1 },
			"a payload not JSON":     func(e *store.MessageLogEntry) { e.Payload = json.RawMessage(`{"a":`) },
			"an empty trace id":      func(e *store.MessageLogEntry) { e.TraceId = ptr("") },
			"a long trace id":        func(e *store.MessageLogEntry) { e.TraceId = ptr(strings.Repeat("a", 33)) },
			"a trace id not hex":     func(e *store.MessageLogEntry) { e.TraceId = ptr("4bf92f3577b34da6a3ce929d0e0e473x") },
		} {
			t.Run(name, func(t *testing.T) {
				s := newStore(t)
				bad := valid()
				change(bad)
				first := valid()
				err := s.AppendMessageLog(ctx, []*store.MessageLogEntry{first, bad, valid()})
				require.Error(t, err)
				assert.ErrorContains(t, err, "entry 1")
				assert.Zero(t, first.Id, "nothing is written")
				assert.Empty(t, queryLog(t, s, logQuery()).Entries, "nothing is written")
			})
		}
		t.Run("no entry", func(t *testing.T) {
			s := newStore(t)
			err := s.AppendMessageLog(ctx, []*store.MessageLogEntry{valid(), nil})
			assert.ErrorContains(t, err, "entry 1")
			assert.Empty(t, queryLog(t, s, logQuery()).Entries)
		})
	})

	t.Run("what a charge station sends cannot fail the batch", func(t *testing.T) {
		s := newStore(t)
		frame := func(messageId, payload string) *store.MessageLogEntry {
			e := logCall(logAt(8, 0, 0), store.MessageDirectionIn, "DataTransfer", messageId)
			e.Payload = json.RawMessage(payload)
			e.PayloadBytes = 1000 + len(payload)
			return e
		}
		zero := frame("n1", `{"data":"a\u0000b","list":["\u0000"]}`)
		surrogates := frame("n2", `{"high":"\ud800x","low":"\udc00","pair":"\ud83d\ude00","both":"\ud800\ud83d\ude00"}`)
		notUTF8 := frame("n3", "{\"data\":\"a\xffb\"}")
		escaped := frame("n4", `{"data":"\\u0000","quote":"\"\\","plain":"\u00e9\u0041"}`)
		longAction := frame("n5", `{}`)
		longAction.Action = strings.Repeat("A", 70)
		longId := frame(strings.Repeat("9", 70), `{}`)
		zeroText := logError(logAt(8, 0, 0), store.MessageDirectionIn, "Data\x00Transfer", "n6\x00")
		zeroText.ErrorCode = ptr(strings.Repeat("E", 63) + "\x00ignored")
		zeroText.ErrorDescription = ptr("bad \xff\x00 text")
		valid := frame("n7", `{"ok":true}`)
		batch := []*store.MessageLogEntry{zero, surrogates, notUTF8, escaped, longAction, longId, zeroText, valid}
		require.NoError(t, s.AppendMessageLog(ctx, batch))

		page := queryLog(t, s, logQuery())
		require.Len(t, page.Entries, len(batch), "every frame of the batch is stored")
		byId := map[int64]*store.MessageLogEntry{}
		for _, e := range page.Entries {
			byId[e.Id] = e
		}
		stored := func(e *store.MessageLogEntry) *store.MessageLogEntry {
			t.Helper()
			got := byId[e.Id]
			require.NotNil(t, got, e.MessageId)
			return got
		}

		assert.JSONEq(t, `{"data":"a\ufffdb","list":["\ufffd"]}`, string(stored(zero).Payload))
		assert.Equal(t, zero.PayloadBytes, stored(zero).PayloadBytes, "the size of the payload that was sent")
		assert.JSONEq(t, `{"high":"\ufffdx","low":"\ufffd","pair":"😀","both":"\ufffd😀"}`, string(stored(surrogates).Payload))
		assert.JSONEq(t, `{"data":"a\ufffdb"}`, string(stored(notUTF8).Payload))
		assert.JSONEq(t, `{"data":"\\u0000","quote":"\"\\","plain":"éA"}`, string(stored(escaped).Payload), "an escaped backslash is no escape")
		assert.Equal(t, strings.Repeat("A", 64), stored(longAction).Action)
		assert.Equal(t, strings.Repeat("9", 64), stored(longId).MessageId)
		assert.Equal(t, "Data\ufffdTransfer", stored(zeroText).Action)
		assert.Equal(t, "n6\ufffd", stored(zeroText).MessageId)
		assert.Equal(t, ptr(strings.Repeat("E", 63)+"\ufffd"), stored(zeroText).ErrorCode)
		assert.Equal(t, ptr("bad \ufffd\ufffd text"), stored(zeroText).ErrorDescription)
		assert.JSONEq(t, `{"ok":true}`, string(stored(valid).Payload))

		// the entries that were given keep what they had
		assert.Equal(t, json.RawMessage(`{"data":"a\u0000b","list":["\u0000"]}`), zero.Payload)
		assert.Equal(t, strings.Repeat("A", 70), longAction.Action)
	})

	t.Run("a query must name the org, the station and the time range, with a limit", func(t *testing.T) {
		s := newStore(t)
		for name, change := range map[string]func(q *store.MessageLogQuery){
			"no org":                 func(q *store.MessageLogQuery) { q.OrgId = "" },
			"an org id not a UUID":   func(q *store.MessageLogQuery) { q.OrgId = "org-a" },
			"no station":             func(q *store.MessageLogQuery) { q.StationKey = "" },
			"no from":                func(q *store.MessageLogQuery) { q.From = time.Time{} },
			"no to":                  func(q *store.MessageLogQuery) { q.To = time.Time{} },
			"limit 0":                func(q *store.MessageLogQuery) { q.Limit = 0 },
			"a limit above the most": func(q *store.MessageLogQuery) { q.Limit = store.MaxMessageLogQueryLimit + 1 },
		} {
			t.Run(name, func(t *testing.T) {
				q := logQuery()
				change(&q)
				_, err := s.QueryMessageLog(ctx, q)
				assert.Error(t, err)
				q.Pair = true
				_, err = s.QueryMessageLog(ctx, q)
				assert.Error(t, err)
			})
		}
		q := logQuery()
		q.Limit = 1
		queryLog(t, s, q)
	})

	t.Run("ensure partitions", func(t *testing.T) {
		s := newStore(t)
		require.NoError(t, s.EnsureMessageLogPartitions(ctx, logDay, 3))
		require.NoError(t, s.EnsureMessageLogPartitions(ctx, logDay, 3), "a second time does nothing")
		assert.Error(t, s.EnsureMessageLogPartitions(ctx, logDay, 0))
		assert.Error(t, s.EnsureMessageLogPartitions(ctx, time.Time{}, 1))
	})
}
