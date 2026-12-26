// SPDX-License-Identifier: Apache-2.0

package api_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thoughtworks/maeve-csms/manager/api"
	"github.com/thoughtworks/maeve-csms/manager/ocpi"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/store/inmemory"
	"github.com/thoughtworks/maeve-csms/manager/tenancy"
)

// messagesFixture is a multi mode manager whose message log holds an afternoon of the
// charge station of tenant A and one message of the charge station of tenant B.
type messagesFixture struct {
	*multiTenant
	router *chi.Mux
	// start is when the first message of the charge station of A was seen: half an hour
	// before the time of the clock
	start time.Time
}

// stationReader may read the charge stations of tenant A and nothing more.
func stationReader() *tenancy.Principal {
	return &tenancy.Principal{Subject: "user:reader", OrgId: orgA, OrgScope: tenancy.OrgScopeSelf,
		Perms: []string{tenancy.PermStationRead}}
}

// sensitiveReader may also read the identifiers of the tokens in the message log.
func sensitiveReader() *tenancy.Principal {
	return &tenancy.Principal{Subject: "user:support", OrgId: orgA, OrgScope: tenancy.OrgScopeSelf,
		Perms: []string{tenancy.PermStationRead, tenancy.PermMessageLogReadSensitive}}
}

func logEntry(at time.Time, orgId, stationKey string, direction store.MessageDirection, messageType int, action, messageId, payload string) *store.MessageLogEntry {
	e := &store.MessageLogEntry{
		Timestamp:    at,
		OrgId:        orgId,
		StationKey:   stationKey,
		OcppVersion:  "1.6",
		Direction:    direction,
		MessageType:  messageType,
		Action:       action,
		MessageId:    messageId,
		PayloadBytes: len(payload),
	}
	if payload != "" {
		e.Payload = json.RawMessage(payload)
	}
	return e
}

func newMessagesFixture(t *testing.T) *messagesFixture {
	t.Helper()
	m := newMultiTenant(t)
	start := m.clock.Now().Add(-30 * time.Minute)
	in, out := store.MessageDirectionIn, store.MessageDirectionOut

	notSupported, description := "NotSupported", "no remote start"
	remoteStartError := logEntry(start.Add(3*time.Minute+time.Second), orgA, stationOfA, in, store.MessageLogTypeCallError, "RemoteStartTransaction", "m3", "")
	remoteStartError.ErrorCode, remoteStartError.ErrorDescription = &notSupported, &description
	traceId := "0af7651916cd43dd8448eb211c80319c"
	heartbeat := logEntry(start.Add(4*time.Minute), orgA, stationOfA, in, store.MessageLogTypeCall, "Heartbeat", "m4", `{}`)
	heartbeat.TraceId = &traceId

	require.NoError(t, m.engine.AppendMessageLog(context.Background(), []*store.MessageLogEntry{
		logEntry(start, orgA, stationOfA, in, store.MessageLogTypeCall, "BootNotification", "m1",
			`{"chargePointVendor":"Acme","chargePointModel":"One"}`),
		logEntry(start.Add(120*time.Millisecond), orgA, stationOfA, out, store.MessageLogTypeCallResult, "BootNotification", "m1",
			`{"status":"Accepted","currentTime":"2026-01-02T02:34:05Z","interval":300}`),
		logEntry(start.Add(2*time.Minute), orgA, stationOfA, in, store.MessageLogTypeCall, "Authorize", "m2",
			`{"idTag":"04A2B3C4D5"}`),
		logEntry(start.Add(2*time.Minute+80*time.Millisecond+500*time.Microsecond), orgA, stationOfA, out, store.MessageLogTypeCallResult, "Authorize", "m2",
			`{"idTagInfo":{"status":"Accepted","parentIdTag":"PARENT0001"}}`),
		logEntry(start.Add(3*time.Minute), orgA, stationOfA, out, store.MessageLogTypeCall, "RemoteStartTransaction", "m3",
			`{"connectorId":1,"idTag":"04A2B3C4D5"}`),
		remoteStartError,
		heartbeat,
		// the charge station of another tenant, with a message id of the station of A
		logEntry(start.Add(2*time.Minute), orgB, stationOfB, in, store.MessageLogTypeCall, "Authorize", "m2",
			`{"idTag":"B0B0B0B0B0"}`),
	}))
	return &messagesFixture{multiTenant: m, router: m.router(t), start: start}
}

func (f *messagesFixture) list(t *testing.T, p *tenancy.Principal, csId, query string) api.MessageLogPage {
	t.Helper()
	rr := serve(f.router, as(p, http.MethodGet, "/cs/"+csId+"/messages"+query, ""))
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	var page api.MessageLogPage
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &page))
	require.NotNil(t, page.Items, "items is an array, also when it is empty")
	return page
}

// summary is the messages as "direction type action id".
func summary(entries []api.MessageLogEntry) []string {
	lines := []string{}
	for _, e := range entries {
		lines = append(lines, string(e.Direction)+" "+string(e.MessageType)+" "+e.Action+" "+e.MessageId)
	}
	return lines
}

func rfc3339(at time.Time) string {
	return url.QueryEscape(at.UTC().Format(time.RFC3339Nano))
}

func TestListChargeStationMessages(t *testing.T) {
	f := newMessagesFixture(t)

	everything := []string{
		"in call Heartbeat m4",
		"in call_error RemoteStartTransaction m3",
		"out call RemoteStartTransaction m3",
		"out call_result Authorize m2",
		"in call Authorize m2",
		"out call_result BootNotification m1",
		"in call BootNotification m1",
	}

	t.Run("the last 24 hours, the newest first", func(t *testing.T) {
		page := f.list(t, stationReader(), stationOfA, "")
		assert.Equal(t, everything, summary(page.Items))
		assert.Nil(t, page.NextCursor)

		boot := page.Items[6]
		assert.Equal(t, api.MessageLogDirectionIn, boot.Direction)
		assert.Equal(t, api.MessageLogTypeCall, boot.MessageType)
		assert.Equal(t, api.MessageLogOcppVersion16, boot.OcppVersion)
		assert.True(t, boot.Timestamp.Equal(f.start))
		assert.Equal(t, len(`{"chargePointVendor":"Acme","chargePointModel":"One"}`), boot.PayloadBytes)
		assert.False(t, boot.Truncated)
		require.NotNil(t, boot.Payload)
		assert.JSONEq(t, `{"chargePointVendor":"Acme","chargePointModel":"One"}`, string(*boot.Payload))
		assert.Nil(t, boot.Reply)
		assert.Nil(t, boot.LatencyMs)
		id, err := strconv.ParseInt(boot.Id, 10, 64)
		require.NoError(t, err)
		assert.Positive(t, id)

		callError := page.Items[1]
		assert.Equal(t, api.MessageLogTypeCallError, callError.MessageType)
		require.NotNil(t, callError.ErrorCode)
		assert.Equal(t, "NotSupported", *callError.ErrorCode)
		require.NotNil(t, callError.ErrorDescription)
		assert.Equal(t, "no remote start", *callError.ErrorDescription)
		assert.Nil(t, callError.Payload)
		assert.Zero(t, callError.PayloadBytes)

		require.NotNil(t, page.Items[0].TraceId)
		assert.Equal(t, "0af7651916cd43dd8448eb211c80319c", *page.Items[0].TraceId)
	})

	t.Run("what a message does not have is left out", func(t *testing.T) {
		rr := serve(f.router, as(stationReader(), http.MethodGet, "/cs/"+stationOfA+"/messages", ""))
		require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
		var page struct {
			Items      []map[string]any `json:"items"`
			NextCursor *string          `json:"nextCursor"`
		}
		require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &page))
		require.Len(t, page.Items, 7)
		assert.Contains(t, rr.Body.String(), `"nextCursor":null`)

		callError, boot := page.Items[1], page.Items[6]
		assert.NotContains(t, callError, "payload")
		assert.Contains(t, callError, "errorCode")
		for _, key := range []string{"errorCode", "errorDescription", "traceId", "latencyMs", "reply"} {
			assert.NotContains(t, boot, key)
		}
		for _, key := range []string{"id", "timestamp", "direction", "ocppVersion", "messageType", "action", "messageId", "payload", "payloadBytes", "truncated", "masked"} {
			assert.Contains(t, boot, key)
		}
		assert.IsType(t, "", boot["id"], "the id is a string: it does not fit a number of JavaScript")
	})

	for name, tc := range map[string]struct {
		query string
		want  []string
	}{
		"one action": {"?action=Authorize",
			[]string{"out call_result Authorize m2", "in call Authorize m2"}},
		"several actions": {"?action=Heartbeat&action=BootNotification",
			[]string{"in call Heartbeat m4", "out call_result BootNotification m1", "in call BootNotification m1"}},
		"an action that was never seen": {"?action=Reset", []string{}},
		"one type":                      {"?type=call_error", []string{"in call_error RemoteStartTransaction m3"}},
		"several types": {"?type=call_result&type=call_error",
			[]string{"in call_error RemoteStartTransaction m3", "out call_result Authorize m2", "out call_result BootNotification m1"}},
		"what the station sent": {"?direction=in",
			[]string{"in call Heartbeat m4", "in call_error RemoteStartTransaction m3", "in call Authorize m2", "in call BootNotification m1"}},
		"what was sent to the station": {"?direction=out",
			[]string{"out call RemoteStartTransaction m3", "out call_result Authorize m2", "out call_result BootNotification m1"}},
		"a message id": {"?messageId=m3",
			[]string{"in call_error RemoteStartTransaction m3", "out call RemoteStartTransaction m3"}},
		"filters together": {"?direction=out&type=call&action=RemoteStartTransaction&messageId=m3",
			[]string{"out call RemoteStartTransaction m3"}},
		"filters that nothing passes": {"?direction=in&action=RemoteStartTransaction&type=call", []string{}},
	} {
		t.Run(name, func(t *testing.T) {
			page := f.list(t, stationReader(), stationOfA, tc.query)
			assert.Equal(t, tc.want, summary(page.Items))
			assert.Nil(t, page.NextCursor)
		})
	}

	t.Run("a period: from is included, to is not", func(t *testing.T) {
		page := f.list(t, stationReader(), stationOfA, "?from="+rfc3339(f.start.Add(2*time.Minute))+"&to="+rfc3339(f.start.Add(3*time.Minute)))
		assert.Equal(t, []string{"out call_result Authorize m2", "in call Authorize m2"}, summary(page.Items))
	})

	t.Run("from alone: until now", func(t *testing.T) {
		page := f.list(t, stationReader(), stationOfA, "?from="+rfc3339(f.start.Add(3*time.Minute+time.Second)))
		assert.Equal(t, []string{"in call Heartbeat m4", "in call_error RemoteStartTransaction m3"}, summary(page.Items))
	})

	t.Run("to alone: the 24 hours before it", func(t *testing.T) {
		page := f.list(t, stationReader(), stationOfA, "?to="+rfc3339(f.start.Add(time.Second)))
		assert.Equal(t, []string{"out call_result BootNotification m1", "in call BootNotification m1"}, summary(page.Items))

		page = f.list(t, stationReader(), stationOfA, "?to="+rfc3339(f.start.Add(25*time.Hour)))
		assert.Empty(t, page.Items, "the messages are more than 24 hours older")
	})

	t.Run("from a time that is still to come", func(t *testing.T) {
		page := f.list(t, stationReader(), stationOfA, "?from="+rfc3339(f.clock.Now().Add(time.Hour)))
		assert.Empty(t, page.Items)
		assert.Nil(t, page.NextCursor)
	})

	t.Run("a period of 31 days", func(t *testing.T) {
		to := f.clock.Now().Add(time.Minute)
		page := f.list(t, stationReader(), stationOfA, "?from="+rfc3339(to.Add(-31*24*time.Hour))+"&to="+rfc3339(to))
		assert.Equal(t, everything, summary(page.Items))
	})
}

func TestListChargeStationMessagesOlderThanADay(t *testing.T) {
	f := newMessagesFixture(t)
	old := f.clock.Now().Add(-25 * time.Hour)
	require.NoError(t, f.engine.AppendMessageLog(context.Background(), []*store.MessageLogEntry{
		logEntry(old, orgA, stationOfA, store.MessageDirectionIn, store.MessageLogTypeCall, "Heartbeat", "m0", `{}`),
	}))

	page := f.list(t, stationReader(), stationOfA, "?action=Heartbeat")
	assert.Equal(t, []string{"in call Heartbeat m4"}, summary(page.Items), "without a period: the last 24 hours")

	page = f.list(t, stationReader(), stationOfA, "?action=Heartbeat&from="+rfc3339(old))
	assert.Equal(t, []string{"in call Heartbeat m4", "in call Heartbeat m0"}, summary(page.Items))
}

func TestListChargeStationMessagesInPairs(t *testing.T) {
	f := newMessagesFixture(t)

	page := f.list(t, stationReader(), stationOfA, "?pair=true")
	assert.Equal(t, []string{
		"in call Heartbeat m4",
		"out call RemoteStartTransaction m3",
		"in call Authorize m2",
		"in call BootNotification m1",
	}, summary(page.Items), "the calls only")
	heartbeat, remoteStart, authorize, boot := page.Items[0], page.Items[1], page.Items[2], page.Items[3]

	assert.Nil(t, heartbeat.Reply, "a call that was not answered")
	assert.Nil(t, heartbeat.LatencyMs)

	require.NotNil(t, remoteStart.Reply)
	assert.Equal(t, api.MessageLogTypeCallError, remoteStart.Reply.MessageType)
	assert.Equal(t, api.MessageLogDirectionIn, remoteStart.Reply.Direction)
	require.NotNil(t, remoteStart.Reply.ErrorCode)
	assert.Equal(t, "NotSupported", *remoteStart.Reply.ErrorCode)
	require.NotNil(t, remoteStart.LatencyMs)
	assert.Equal(t, int64(1000), *remoteStart.LatencyMs)

	require.NotNil(t, authorize.Reply)
	assert.Equal(t, api.MessageLogTypeCallResult, authorize.Reply.MessageType)
	assert.Equal(t, "m2", authorize.Reply.MessageId)
	assert.Nil(t, authorize.Reply.Reply)
	assert.Nil(t, authorize.Reply.LatencyMs)
	require.NotNil(t, authorize.LatencyMs)
	assert.Equal(t, int64(80), *authorize.LatencyMs, "whole milliseconds")

	require.NotNil(t, boot.Reply)
	require.NotNil(t, boot.LatencyMs)
	assert.Equal(t, int64(120), *boot.LatencyMs)

	t.Run("with the other filters", func(t *testing.T) {
		page := f.list(t, stationReader(), stationOfA, "?pair=true&direction=out")
		require.Equal(t, []string{"out call RemoteStartTransaction m3"}, summary(page.Items))
		assert.NotNil(t, page.Items[0].Reply)

		page = f.list(t, stationReader(), stationOfA, "?pair=true&action=Authorize&action=Heartbeat")
		assert.Equal(t, []string{"in call Heartbeat m4", "in call Authorize m2"}, summary(page.Items))
	})

	t.Run("with a type filter", func(t *testing.T) {
		page := f.list(t, stationReader(), stationOfA, "?pair=true&type=call")
		assert.Len(t, page.Items, 4)
		page = f.list(t, stationReader(), stationOfA, "?pair=true&type=call_result&type=call")
		assert.Len(t, page.Items, 4)

		// the calls are all that is listed in pairs
		page = f.list(t, stationReader(), stationOfA, "?pair=true&type=call_result&type=call_error")
		assert.Empty(t, page.Items)
		assert.Nil(t, page.NextCursor)
	})

	t.Run("pair=false is a plain list", func(t *testing.T) {
		page := f.list(t, stationReader(), stationOfA, "?pair=false")
		assert.Len(t, page.Items, 7)
		for _, e := range page.Items {
			assert.Nil(t, e.Reply)
		}
	})

	t.Run("page by page", func(t *testing.T) {
		first := f.list(t, stationReader(), stationOfA, "?pair=true&limit=3")
		require.Len(t, first.Items, 3)
		require.NotNil(t, first.NextCursor)
		second := f.list(t, stationReader(), stationOfA, "?pair=true&limit=3&cursor="+*first.NextCursor)
		require.Equal(t, []string{"in call BootNotification m1"}, summary(second.Items))
		assert.NotNil(t, second.Items[0].Reply)
		assert.Nil(t, second.NextCursor)
	})
}

func TestListChargeStationMessagesPageByPage(t *testing.T) {
	f := newMessagesFixture(t)
	// messages of the same microsecond, and of the microseconds around it
	at := f.start.Add(10 * time.Minute)
	var burst []*store.MessageLogEntry
	for i := 0; i < 5; i++ {
		burst = append(burst, logEntry(at, orgA, stationOfA, store.MessageDirectionIn, store.MessageLogTypeCall, "MeterValues", "same-"+strconv.Itoa(i), `{}`))
	}
	burst = append(burst,
		logEntry(at.Add(-time.Microsecond), orgA, stationOfA, store.MessageDirectionIn, store.MessageLogTypeCall, "MeterValues", "before", `{}`),
		logEntry(at.Add(time.Microsecond), orgA, stationOfA, store.MessageDirectionIn, store.MessageLogTypeCall, "MeterValues", "after", `{}`),
	)
	require.NoError(t, f.engine.AppendMessageLog(context.Background(), burst))

	whole := f.list(t, stationReader(), stationOfA, "?limit=500")
	require.Len(t, whole.Items, 14)
	assert.Nil(t, whole.NextCursor)

	for _, limit := range []int{1, 2, 3, 5, 13, 14} {
		t.Run("limit "+strconv.Itoa(limit), func(t *testing.T) {
			var got []api.MessageLogEntry
			cursor, pages := "", 0
			for {
				query := "?limit=" + strconv.Itoa(limit)
				if cursor != "" {
					query += "&cursor=" + url.QueryEscape(cursor)
				}
				page := f.list(t, stationReader(), stationOfA, query)
				require.LessOrEqual(t, len(page.Items), limit)
				got = append(got, page.Items...)
				pages++
				require.LessOrEqual(t, pages, 15, "the pages come to an end")
				if page.NextCursor == nil {
					break
				}
				require.Len(t, page.Items, limit, "a page before the last one is full")
				cursor = *page.NextCursor
			}
			assert.Equal(t, whole.Items, got, "every message once, in the order of the whole list")
		})
	}

	t.Run("the cursor keeps its place when the filters stay", func(t *testing.T) {
		first := f.list(t, stationReader(), stationOfA, "?action=MeterValues&limit=4")
		require.NotNil(t, first.NextCursor)
		second := f.list(t, stationReader(), stationOfA, "?action=MeterValues&limit=4&cursor="+*first.NextCursor)
		assert.Len(t, second.Items, 3)
		assert.Nil(t, second.NextCursor)
		assert.Equal(t, "before", second.Items[2].MessageId)
	})
}

func TestListChargeStationMessagesRefusesWhatItCannotAnswer(t *testing.T) {
	f := newMessagesFixture(t)
	now := f.clock.Now()

	for name, tc := range map[string]struct {
		query string
		// want is the error of the answer; "" for a parameter that the spec refuses
		want string
	}{
		"to at from":          {"?from=" + rfc3339(now) + "&to=" + rfc3339(now), "to must be after from"},
		"to before from":      {"?from=" + rfc3339(now) + "&to=" + rfc3339(now.Add(-time.Hour)), "to must be after from"},
		"more than 31 days":   {"?from=" + rfc3339(now.Add(-31*24*time.Hour-time.Second)) + "&to=" + rfc3339(now), "the period from from to to must not be longer than 31 days"},
		"from long ago alone": {"?from=" + rfc3339(now.Add(-32*24*time.Hour)), "the period from from to to must not be longer than 31 days"},
		"not a cursor":        {"?cursor=nonsense", "cursor is not the nextCursor of a page"},
		"the cursor of another list": {"?cursor=" + store.EncodeCdrCursor(now, "0193b2c4-0000-7000-8000-0000000000a1"),
			"cursor is not the nextCursor of a page"},
		"limit 0":                  {"?limit=0", ""},
		"limit 501":                {"?limit=501", ""},
		"limit that is no number":  {"?limit=many", ""},
		"an unknown direction":     {"?direction=sideways", ""},
		"an unknown type":          {"?type=call&type=reply", ""},
		"from that is no time":     {"?from=yesterday", ""},
		"to that is no time":       {"?to=2026-01-02", ""},
		"pair that is no boolean":  {"?pair=maybe", ""},
		"a message id too long":    {"?messageId=" + longText(65), ""},
		"an action too long":       {"?action=" + longText(65), ""},
		"more actions than a list": {"?" + repeatQuery("action", 51), ""},
	} {
		t.Run(name, func(t *testing.T) {
			rr := serve(f.router, as(stationReader(), http.MethodGet, "/cs/"+stationOfA+"/messages"+tc.query, ""))
			require.Equal(t, http.StatusBadRequest, rr.Code, rr.Body.String())
			if tc.want != "" {
				assert.JSONEq(t, `{"status":"Bad Request","error":"`+tc.want+`"}`, rr.Body.String())
			}
		})
	}

	t.Run("the limits themselves are accepted", func(t *testing.T) {
		for _, query := range []string{"?limit=1", "?limit=500", "?messageId=" + longText(64), "?" + repeatQuery("action", 50)} {
			rr := serve(f.router, as(stationReader(), http.MethodGet, "/cs/"+stationOfA+"/messages"+query, ""))
			assert.Equal(t, http.StatusOK, rr.Code, "%s: %s", query, rr.Body.String())
		}
	})
}

func longText(n int) string {
	text := make([]byte, n)
	for i := range text {
		text[i] = 'a'
	}
	return string(text)
}

func repeatQuery(name string, n int) string {
	query := ""
	for i := 0; i < n; i++ {
		if i > 0 {
			query += "&"
		}
		query += name + "=A" + strconv.Itoa(i)
	}
	return query
}

func TestGetChargeStationMessageExchange(t *testing.T) {
	f := newMessagesFixture(t)
	get := func(t *testing.T, p *tenancy.Principal, csId, messageId, query string) *httptest.ResponseRecorder {
		t.Helper()
		return serve(f.router, as(p, http.MethodGet, "/cs/"+csId+"/messages/"+url.PathEscape(messageId)+query, ""))
	}
	exchangeOf := func(t *testing.T, rr *httptest.ResponseRecorder) api.MessageExchange {
		t.Helper()
		require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
		var exchange api.MessageExchange
		require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &exchange))
		return exchange
	}

	t.Run("a call and its result, the oldest first", func(t *testing.T) {
		exchange := exchangeOf(t, get(t, stationReader(), stationOfA, "m2", ""))
		assert.Equal(t, []string{"in call Authorize m2", "out call_result Authorize m2"}, summary(exchange.Messages))
		for _, e := range exchange.Messages {
			assert.Nil(t, e.Reply)
			assert.Nil(t, e.LatencyMs)
		}
	})

	t.Run("a call and its error", func(t *testing.T) {
		exchange := exchangeOf(t, get(t, stationReader(), stationOfA, "m3", ""))
		assert.Equal(t, []string{"out call RemoteStartTransaction m3", "in call_error RemoteStartTransaction m3"}, summary(exchange.Messages))
	})

	t.Run("a call without an answer", func(t *testing.T) {
		exchange := exchangeOf(t, get(t, stationReader(), stationOfA, "m4", ""))
		assert.Equal(t, []string{"in call Heartbeat m4"}, summary(exchange.Messages))
	})

	t.Run("around a time", func(t *testing.T) {
		// a station uses its message ids again: the same id two days earlier
		earlier := f.start.Add(-48 * time.Hour)
		require.NoError(t, f.engine.AppendMessageLog(context.Background(), []*store.MessageLogEntry{
			logEntry(earlier, orgA, stationOfA, store.MessageDirectionIn, store.MessageLogTypeCall, "StatusNotification", "m2", `{}`),
		}))

		exchange := exchangeOf(t, get(t, stationReader(), stationOfA, "m2", "?at="+rfc3339(earlier.Add(10*time.Minute))))
		assert.Equal(t, []string{"in call StatusNotification m2"}, summary(exchange.Messages))

		exchange = exchangeOf(t, get(t, stationReader(), stationOfA, "m2", "?at="+rfc3339(f.start.Add(59*time.Minute))))
		assert.Equal(t, []string{"in call Authorize m2", "out call_result Authorize m2"}, summary(exchange.Messages))

		// within an hour of now, without a time
		exchange = exchangeOf(t, get(t, stationReader(), stationOfA, "m2", ""))
		assert.Len(t, exchange.Messages, 2)
	})

	t.Run("a message id that needs escaping", func(t *testing.T) {
		const messageId = "id with/slash & more?"
		require.NoError(t, f.engine.AppendMessageLog(context.Background(), []*store.MessageLogEntry{
			logEntry(f.start.Add(5*time.Minute), orgA, stationOfA, store.MessageDirectionIn, store.MessageLogTypeCall, "Heartbeat", messageId, `{}`),
		}))
		exchange := exchangeOf(t, get(t, stationReader(), stationOfA, messageId, ""))
		require.Len(t, exchange.Messages, 1)
		assert.Equal(t, messageId, exchange.Messages[0].MessageId)
	})

	t.Run("nothing with the message id around the time", func(t *testing.T) {
		for name, rr := range map[string]*httptest.ResponseRecorder{
			"an id that was never seen":    get(t, stationReader(), stationOfA, "m404", ""),
			"more than an hour later":      get(t, stationReader(), stationOfA, "m4", "?at="+rfc3339(f.start.Add(4*time.Minute+time.Hour+time.Second))),
			"more than an hour earlier":    get(t, stationReader(), stationOfA, "m1", "?at="+rfc3339(f.start.Add(-time.Hour-time.Second))),
			"an id of another station":     get(t, callerOf(orgB, tenancy.OrgScopeSelf), stationOfB, "m3", ""),
			"an id in other capitals":      get(t, stationReader(), stationOfA, "M2", ""),
			"an id of the log of tenant B": get(t, stationReader(), stationOfA, "mB", ""),
		} {
			assert.Equal(t, http.StatusNotFound, rr.Code, "%s: %s", name, rr.Body.String())
			assert.JSONEq(t, notFoundBody, rr.Body.String(), name)
		}
	})

	t.Run("what the spec refuses", func(t *testing.T) {
		assert.Equal(t, http.StatusBadRequest, get(t, stationReader(), stationOfA, "m2", "?at=yesterday").Code)
		assert.Equal(t, http.StatusBadRequest, get(t, stationReader(), stationOfA, longText(65), "").Code)
		assert.Equal(t, http.StatusNotFound, get(t, stationReader(), stationOfA, longText(64), "").Code)
	})
}

func TestMessageLogMasksTheTokensOfTheDrivers(t *testing.T) {
	f := newMessagesFixture(t)

	t.Run("a caller that may read the charge stations", func(t *testing.T) {
		page := f.list(t, stationReader(), stationOfA, "?pair=true&action=Authorize")
		require.Len(t, page.Items, 1)
		call := page.Items[0]
		assert.True(t, call.Masked)
		require.NotNil(t, call.Payload)
		assert.JSONEq(t, `{"idTag":"******C4D5"}`, string(*call.Payload))
		require.NotNil(t, call.Reply)
		assert.True(t, call.Reply.Masked)
		require.NotNil(t, call.Reply.Payload)
		assert.JSONEq(t, `{"idTagInfo":{"status":"Accepted","parentIdTag":"******0001"}}`, string(*call.Reply.Payload))

		page = f.list(t, stationReader(), stationOfA, "")
		for _, e := range page.Items {
			assert.True(t, e.Masked, e.Action)
			if e.Payload != nil {
				assert.NotContains(t, string(*e.Payload), "04A2B3C4D5", e.Action)
				assert.NotContains(t, string(*e.Payload), "PARENT0001", e.Action)
			}
		}
		// what holds no token is as it was sent
		assert.JSONEq(t, `{"chargePointVendor":"Acme","chargePointModel":"One"}`, string(*page.Items[6].Payload))

		rr := serve(f.router, as(stationReader(), http.MethodGet, "/cs/"+stationOfA+"/messages/m3", ""))
		require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
		var exchange api.MessageExchange
		require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &exchange))
		require.Len(t, exchange.Messages, 2)
		assert.True(t, exchange.Messages[0].Masked)
		assert.JSONEq(t, `{"connectorId":1,"idTag":"******C4D5"}`, string(*exchange.Messages[0].Payload))
		assert.True(t, exchange.Messages[1].Masked, "an error has no payload and is marked like the others")
		assert.NotContains(t, rr.Body.String(), "04A2B3C4D5")
	})

	t.Run("a caller that may read the tokens in the log", func(t *testing.T) {
		page := f.list(t, sensitiveReader(), stationOfA, "?pair=true&action=Authorize")
		require.Len(t, page.Items, 1)
		call := page.Items[0]
		assert.False(t, call.Masked)
		assert.JSONEq(t, `{"idTag":"04A2B3C4D5"}`, string(*call.Payload))
		require.NotNil(t, call.Reply)
		assert.False(t, call.Reply.Masked)
		assert.JSONEq(t, `{"idTagInfo":{"status":"Accepted","parentIdTag":"PARENT0001"}}`, string(*call.Reply.Payload))

		rr := serve(f.router, as(sensitiveReader(), http.MethodGet, "/cs/"+stationOfA+"/messages/m3", ""))
		require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
		var exchange api.MessageExchange
		require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &exchange))
		require.Len(t, exchange.Messages, 2)
		assert.False(t, exchange.Messages[0].Masked)
		assert.JSONEq(t, `{"connectorId":1,"idTag":"04A2B3C4D5"}`, string(*exchange.Messages[0].Payload))
		assert.False(t, exchange.Messages[1].Masked)
	})

	t.Run("the permission to read the tokens does not open the log", func(t *testing.T) {
		onlySensitive := &tenancy.Principal{Subject: "user:odd", OrgId: orgA, OrgScope: tenancy.OrgScopeSelf,
			Perms: []string{tenancy.PermMessageLogReadSensitive}}
		for _, path := range []string{"/cs/" + stationOfA + "/messages", "/cs/" + stationOfA + "/messages/m2"} {
			rr := serve(f.router, as(onlySensitive, http.MethodGet, path, ""))
			assert.Equal(t, http.StatusForbidden, rr.Code, "%s: %s", path, rr.Body.String())
		}
	})

	t.Run("no other permission shows the tokens", func(t *testing.T) {
		var others []string
		for _, perm := range tenancy.AllPermissions {
			if perm != tenancy.PermMessageLogReadSensitive {
				others = append(others, perm)
			}
		}
		require.Len(t, others, len(tenancy.AllPermissions)-1)
		p := &tenancy.Principal{Subject: "user:admin", OrgId: orgA, OrgScope: tenancy.OrgScopeSelf, Perms: others}
		page := f.list(t, p, stationOfA, "?action=Authorize&type=call")
		require.Len(t, page.Items, 1)
		assert.True(t, page.Items[0].Masked)
		assert.JSONEq(t, `{"idTag":"******C4D5"}`, string(*page.Items[0].Payload))
	})
}

func TestMessageLogMasksTheDataOfACustomer(t *testing.T) {
	f := newMessagesFixture(t)
	entry := logEntry(f.start.Add(5*time.Minute), orgA, stationOfA, store.MessageDirectionIn, store.MessageLogTypeCall,
		"NotifyCustomerInformation", "m-customer",
		`{"data":"Jane Doe, card 04A2B3C4D5","tbc":false,"seqNo":0,"generatedAt":"2026-02-16T18:20:00Z","requestId":55}`)
	entry.OcppVersion = "2.0.1"
	require.NoError(t, f.engine.AppendMessageLog(context.Background(), []*store.MessageLogEntry{entry}))

	t.Run("a caller that may read the charge stations", func(t *testing.T) {
		page := f.list(t, stationReader(), stationOfA, "?action=NotifyCustomerInformation")
		require.Len(t, page.Items, 1)
		assert.True(t, page.Items[0].Masked)
		require.NotNil(t, page.Items[0].Payload)
		assert.JSONEq(t, `{"data":"[masked]","tbc":false,"seqNo":0,"generatedAt":"2026-02-16T18:20:00Z","requestId":55}`,
			string(*page.Items[0].Payload))

		rr := serve(f.router, as(stationReader(), http.MethodGet, "/cs/"+stationOfA+"/messages/m-customer", ""))
		require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
		assert.NotContains(t, rr.Body.String(), "Jane")
		assert.Contains(t, rr.Body.String(), "[masked]")
	})

	t.Run("a caller that may read the tokens in the log", func(t *testing.T) {
		page := f.list(t, sensitiveReader(), stationOfA, "?action=NotifyCustomerInformation")
		require.Len(t, page.Items, 1)
		assert.False(t, page.Items[0].Masked)
		assert.Contains(t, string(*page.Items[0].Payload), "Jane Doe, card 04A2B3C4D5")
	})
}

func TestMessageLogOfAPayloadThatWasCut(t *testing.T) {
	f := newMessagesFixture(t)
	cut := logEntry(f.start.Add(6*time.Minute), orgA, stationOfA, store.MessageDirectionIn, store.MessageLogTypeCall, "DataTransfer", "big",
		`{"_truncated":true,"bytes":200000,"sha256":"9f86d081884c7d659a2feaa0c55ad015a3bf4f1b2b0b822cd15d6c15b0f00a08"}`)
	cut.PayloadBytes, cut.Truncated = 200_123, true
	require.NoError(t, f.engine.AppendMessageLog(context.Background(), []*store.MessageLogEntry{cut}))

	page := f.list(t, stationReader(), stationOfA, "?messageId=big")
	require.Len(t, page.Items, 1)
	assert.True(t, page.Items[0].Truncated)
	assert.Equal(t, 200_123, page.Items[0].PayloadBytes)
	assert.JSONEq(t, `{"_truncated":true,"bytes":200000,"sha256":"9f86d081884c7d659a2feaa0c55ad015a3bf4f1b2b0b822cd15d6c15b0f00a08"}`,
		string(*page.Items[0].Payload))
}

func TestMessageLogIsScopedToTheOrgOfTheChargeStation(t *testing.T) {
	f := newMessagesFixture(t)
	paths := func(csId string) []string {
		return []string{"/cs/" + csId + "/messages", "/cs/" + csId + "/messages?pair=true", "/cs/" + csId + "/messages/m2"}
	}

	t.Run("the charge station of another tenant is not found", func(t *testing.T) {
		for _, path := range paths(stationOfA) {
			rr := serve(f.router, as(callerOf(orgB, tenancy.OrgScopeSelf), http.MethodGet, path, ""))
			assert.Equal(t, http.StatusNotFound, rr.Code, "%s: %s", path, rr.Body.String())
			assert.JSONEq(t, notFoundBody, rr.Body.String(), path)
		}
		for _, path := range paths(stationOfB) {
			rr := serve(f.router, as(stationReader(), http.MethodGet, path, ""))
			assert.Equal(t, http.StatusNotFound, rr.Code, "%s: %s", path, rr.Body.String())
			assert.JSONEq(t, notFoundBody, rr.Body.String(), path)
		}
	})

	t.Run("nor is a charge station that is not registered", func(t *testing.T) {
		// its frames are recorded under the tenant of its station key all the same
		require.NoError(t, f.engine.AppendMessageLog(context.Background(), []*store.MessageLogEntry{
			logEntry(f.start, orgA, "aaaa.NEW", store.MessageDirectionIn, store.MessageLogTypeCall, "BootNotification", "m2", `{}`),
		}))
		for _, path := range paths("aaaa.NEW") {
			rr := serve(f.router, as(stationReader(), http.MethodGet, path, ""))
			assert.Equal(t, http.StatusNotFound, rr.Code, "%s: %s", path, rr.Body.String())
			assert.JSONEq(t, notFoundBody, rr.Body.String(), path)
		}

		// until it is registered
		require.NoError(t, f.engine.SetChargeStationAuth(context.Background(), "aaaa.NEW",
			&store.ChargeStationAuth{SecurityProfile: store.TLSWithBasicAuth, OrgId: orgA}))
		page := f.list(t, stationReader(), "aaaa.NEW", "")
		assert.Equal(t, []string{"in call BootNotification m2"}, summary(page.Items))
	})

	t.Run("each tenant reads the log of its own station", func(t *testing.T) {
		page := f.list(t, callerOf(orgB, tenancy.OrgScopeSelf), stationOfB, "")
		assert.Equal(t, []string{"in call Authorize m2"}, summary(page.Items))
		assert.False(t, page.Items[0].Masked, "a caller with every permission")
		assert.JSONEq(t, `{"idTag":"B0B0B0B0B0"}`, string(*page.Items[0].Payload))

		page = f.list(t, stationReader(), stationOfA, "?messageId=m2")
		assert.Len(t, page.Items, 2, "the message of the station of B with the same id is not among them")
	})

	t.Run("a caller above the tenants reads both", func(t *testing.T) {
		partner := callerOf(orgPartner, tenancy.OrgScopeSubtree)
		assert.Len(t, f.list(t, partner, stationOfA, "").Items, 7)
		assert.Len(t, f.list(t, partner, stationOfB, "").Items, 1)
	})

	t.Run("without the permission to read charge stations", func(t *testing.T) {
		p := &tenancy.Principal{Subject: "user:finance", OrgId: orgA, OrgScope: tenancy.OrgScopeSelf, Perms: []string{tenancy.PermSessionRead}}
		for _, path := range paths(stationOfA) {
			rr := serve(f.router, as(p, http.MethodGet, path, ""))
			assert.Equal(t, http.StatusForbidden, rr.Code, "%s: %s", path, rr.Body.String())
		}
	})

	t.Run("without a caller", func(t *testing.T) {
		for _, path := range paths(stationOfA) {
			rr := serve(f.router, as(nil, http.MethodGet, path, ""))
			assert.Equal(t, http.StatusUnauthorized, rr.Code, "%s: %s", path, rr.Body.String())
		}
	})
}

func TestMessageLogOfASuspendedTenant(t *testing.T) {
	// reading never depends on the status of a tenant
	f := newMessagesFixture(t)
	f.setTenantStatus(t, orgA, store.TenantStatusSuspended)

	page := f.list(t, stationReader(), stationOfA, "?pair=true")
	assert.Len(t, page.Items, 4)
	rr := serve(f.router, as(stationReader(), http.MethodGet, "/cs/"+stationOfA+"/messages/m2", ""))
	assert.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
}

// notKeepingAMessageLog is a store that keeps no message log, like the Firestore store.
type notKeepingAMessageLog struct {
	*inmemory.Store
}

func (notKeepingAMessageLog) QueryMessageLog(context.Context, store.MessageLogQuery) (*store.MessageLogPage, error) {
	return nil, store.ErrNotImplemented
}

func (notKeepingAMessageLog) GetMessageExchange(context.Context, string, string, string, time.Time, time.Duration) ([]*store.MessageLogEntry, error) {
	return nil, store.ErrNotImplemented
}

func TestMessageLogOperationsOnAStoreThatKeepsNoMessageLog(t *testing.T) {
	m := newMultiTenant(t)
	engine := notKeepingAMessageLog{m.engine}
	r := newRouter(t, engine, m.clock, ocpi.NewOCPI(engine, nil, "GB", "TWK", testOrgId), m.scoper, func(r *http.Request) *tenancy.Principal {
		p, _ := tenancy.FromContext(r.Context())
		return p
	})
	const notImplementedBody = `{"status":"Not Implemented","error":"the storage engine of the manager does not keep a message log"}`

	for _, path := range []string{
		"/cs/" + stationOfA + "/messages",
		"/cs/" + stationOfA + "/messages?pair=true",
		"/cs/" + stationOfA + "/messages?pair=true&type=call_result",
		"/cs/" + stationOfA + "/messages?from=2030-01-01T00:00:00Z",
		"/cs/" + stationOfA + "/messages/m2",
	} {
		rr := serve(r, as(stationReader(), http.MethodGet, path, ""))
		require.Equal(t, http.StatusNotImplemented, rr.Code, "%s: %s", path, rr.Body.String())
		assert.JSONEq(t, notImplementedBody, rr.Body.String(), path)
	}

	// what the request itself gets wrong is still said, and the charge station of another
	// tenant is still not found
	rr := serve(r, as(stationReader(), http.MethodGet, "/cs/"+stationOfA+"/messages?cursor=nonsense", ""))
	assert.Equal(t, http.StatusBadRequest, rr.Code)
	rr = serve(r, as(stationReader(), http.MethodGet, "/cs/"+stationOfB+"/messages", ""))
	assert.Equal(t, http.StatusNotFound, rr.Code)
}

func TestMessageLogInSingleMode(t *testing.T) {
	_, r, engine, c := setupServer(t)
	registerStation(t, engine, "CP001")
	at := c.Now().Add(-time.Minute)
	require.NoError(t, engine.AppendMessageLog(context.Background(), []*store.MessageLogEntry{
		logEntry(at, testOrgId, "CP001", store.MessageDirectionIn, store.MessageLogTypeCall, "Authorize", "m1", `{"idTag":"04A2B3C4D5"}`),
		logEntry(at.Add(40*time.Millisecond), testOrgId, "CP001", store.MessageDirectionOut, store.MessageLogTypeCallResult, "Authorize", "m1",
			`{"idTagInfo":{"status":"Accepted"}}`),
	}))

	var page api.MessageLogPage
	getJson(t, r, "/cs/CP001/messages?pair=true", &page)
	require.Len(t, page.Items, 1)
	assert.False(t, page.Items[0].Masked, "the caller of the test has every permission")
	assert.JSONEq(t, `{"idTag":"04A2B3C4D5"}`, string(*page.Items[0].Payload))
	require.NotNil(t, page.Items[0].LatencyMs)
	assert.Equal(t, int64(40), *page.Items[0].LatencyMs)

	var exchange api.MessageExchange
	getJson(t, r, "/cs/CP001/messages/m1", &exchange)
	assert.Len(t, exchange.Messages, 2)

	rr := serve(r, httptest.NewRequest(http.MethodGet, "/cs/CP404/messages", nil))
	assert.Equal(t, http.StatusNotFound, rr.Code)
}
