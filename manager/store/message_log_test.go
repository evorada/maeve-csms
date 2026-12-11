// SPDX-License-Identifier: Apache-2.0

package store_test

import (
	"bytes"
	"encoding/json"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thoughtworks/maeve-csms/manager/store"
)

func TestSanitizeMessageLogPayload(t *testing.T) {
	for name, c := range map[string]struct{ in, want string }{
		"nothing to change":                {`{"a":"b","n":[1,2.5e3,null,true]}`, `{"a":"b","n":[1,2.5e3,null,true]}`},
		"white space is kept":              {"{ \"a\" : \"b\" }\n", "{ \"a\" : \"b\" }\n"},
		"a zero character":                 {`{"a":"x\u0000y"}`, `{"a":"x\ufffdy"}`},
		"zero characters, in keys too":     {`{"\u0000":"\u0000\u0000"}`, `{"\ufffd":"\ufffd\ufffd"}`},
		"other escapes are kept":           {`{"a":"\u0001\u00e9\uFFFF\n\t\"\\\/"}`, `{"a":"\u0001\u00e9\uFFFF\n\t\"\\\/"}`},
		"an escaped backslash":             {`{"a":"\\u0000"}`, `{"a":"\\u0000"}`},
		"an escaped backslash, then zero":  {`{"a":"\\\u0000"}`, `{"a":"\\\ufffd"}`},
		"a surrogate pair":                 {`{"a":"\ud83d\ude00"}`, `{"a":"\ud83d\ude00"}`},
		"a surrogate pair in capitals":     {`{"a":"\uD83D\uDE00"}`, `{"a":"\uD83D\uDE00"}`},
		"a high surrogate alone":           {`{"a":"\ud83dx"}`, `{"a":"\ufffdx"}`},
		"a high surrogate at the end":      {`{"a":"\ud83d"}`, `{"a":"\ufffd"}`},
		"two high surrogates, then a low":  {`{"a":"\ud83d\ud83d\ude00"}`, `{"a":"\ufffd\ud83d\ude00"}`},
		"a high surrogate, then zero":      {`{"a":"\ud83d\u0000"}`, `{"a":"\ufffd\ufffd"}`},
		"a low surrogate alone":            {`{"a":"\ude00"}`, `{"a":"\ufffd"}`},
		"a low surrogate, then a high":     {`{"a":"\ude00\ud83d"}`, `{"a":"\ufffd\ufffd"}`},
		"a top-level string":               {`"\u0000"`, `"\ufffd"`},
		"bytes that are not UTF-8":         {"{\"a\":\"x\xff\xfey\"}", "{\"a\":\"x\uFFFDy\"}"},
		"a string after one with a quote":  {`["\"","\u0000"]`, `["\"","\ufffd"]`},
		"characters that are not escaped":  {"{\"a\":\"\u00e9\U0001F600\"}", "{\"a\":\"\u00e9\U0001F600\"}"},
		"the text of an escape outside it": {`{"u0000":"u0000"}`, `{"u0000":"u0000"}`},
	} {
		t.Run(name, func(t *testing.T) {
			got := store.SanitizeMessageLogPayload(json.RawMessage(c.in))
			assert.Equal(t, c.want, string(got))
			assert.True(t, json.Valid(got))
		})
	}

	t.Run("an empty payload is nil", func(t *testing.T) {
		assert.Nil(t, store.SanitizeMessageLogPayload(nil))
		assert.Nil(t, store.SanitizeMessageLogPayload(json.RawMessage{}))
	})

	t.Run("a payload that needs no change is returned as it is", func(t *testing.T) {
		in := json.RawMessage("{\"a\":\"\u00e9\"}")
		got := store.SanitizeMessageLogPayload(in)
		assert.Same(t, &in[0], &got[0])
	})

	t.Run("the payload that was given is not changed", func(t *testing.T) {
		in := json.RawMessage(`{"a":"\u0000"}`)
		store.SanitizeMessageLogPayload(in)
		assert.Equal(t, `{"a":"\u0000"}`, string(in))
	})
}

// FuzzSanitizeMessageLogPayload: a JSON document stays JSON, is UTF-8, and has nothing
// left that the function would change (no zero escape, no lone surrogate).
func FuzzSanitizeMessageLogPayload(f *testing.F) {
	for _, seed := range []string{
		`{"a":"\u0000"}`, `{"a":"\ud83d\ude00"}`, `["\ud83d", "\ude00"]`, `"\\\u0000"`, "\"\xff\"", `{"\uD800\uD800":1}`,
	} {
		f.Add([]byte(seed))
	}
	f.Fuzz(func(t *testing.T, in []byte) {
		if !json.Valid(in) {
			return
		}
		original := bytes.Clone(in)
		got := store.SanitizeMessageLogPayload(in)
		require.Equal(t, original, in, "the input is not changed")
		require.True(t, json.Valid(got), "%q -> %q", in, got)
		require.True(t, utf8.Valid(got), "%q -> %q", in, got)
		require.Equal(t, string(got), string(store.SanitizeMessageLogPayload(got)), "nothing is left to change")
	})
}

func TestSanitizeMessageLogText(t *testing.T) {
	for name, c := range map[string]struct {
		in   string
		max  int
		want string
	}{
		"nothing to change":         {"BootNotification", 64, "BootNotification"},
		"a zero character":          {"Boot\x00", 64, "Boot\uFFFD"},
		"bytes that are not UTF-8":  {"a\xff\xfeb", 64, "a\uFFFDb"},
		"cut to the width":          {"abcdef", 4, "abcd"},
		"cut by characters":         {"\u00e9\u00e9\u00e9\u00e9\u00e9", 4, "\u00e9\u00e9\u00e9\u00e9"},
		"at the width":              {"abcd", 4, "abcd"},
		"no width":                  {"abcdef", 0, "abcdef"},
		"empty":                     {"", 4, ""},
		"cut after the replacement": {"\x00\x00\x00", 2, "\uFFFD\uFFFD"},
	} {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, c.want, store.SanitizeMessageLogText(c.in, c.max))
		})
	}
}

func TestStorableMessageLogEntry(t *testing.T) {
	paris, err := time.LoadLocation("Europe/Paris")
	require.NoError(t, err)
	e := &store.MessageLogEntry{
		Id:               7,
		Timestamp:        time.Date(2026, 11, 28, 10, 0, 0, 123456789, paris),
		OrgId:            "0193B2C4-0000-7000-8000-0000000000A1",
		StationKey:       "cs001",
		OcppVersion:      "2.0.1",
		Direction:        store.MessageDirectionOut,
		MessageType:      store.MessageLogTypeCallError,
		Action:           "Reset\x00",
		MessageId:        "m1",
		Payload:          json.RawMessage(`{"a":"\u0000"}`),
		ErrorCode:        new("Internal\x00Error"),
		ErrorDescription: new("bad\xff"),
		PayloadBytes:     12,
		Truncated:        true,
		TraceId:          new("abc"),
		Reply:            &store.MessageLogEntry{},
	}
	got := store.StorableMessageLogEntry(e)
	assert.Equal(t, &store.MessageLogEntry{
		Timestamp:        time.Date(2026, 11, 28, 9, 0, 0, 123456000, time.UTC),
		OrgId:            "0193b2c4-0000-7000-8000-0000000000a1",
		StationKey:       "cs001",
		OcppVersion:      "2.0.1",
		Direction:        store.MessageDirectionOut,
		MessageType:      store.MessageLogTypeCallError,
		Action:           "Reset\uFFFD",
		MessageId:        "m1",
		Payload:          json.RawMessage(`{"a":"\ufffd"}`),
		ErrorCode:        new("Internal\uFFFDError"),
		ErrorDescription: new("bad\uFFFD"),
		PayloadBytes:     12,
		Truncated:        true,
		TraceId:          new("abc"),
	}, got)
	assert.NotSame(t, e.TraceId, got.TraceId, "a copy")
	assert.Equal(t, "Reset\x00", e.Action, "the entry that was given stays as it was")
}

func TestMessageLogTimes(t *testing.T) {
	paris, err := time.LoadLocation("Europe/Paris")
	require.NoError(t, err)
	at := time.Date(2026, 11, 29, 0, 30, 0, 999, paris) // 2026-11-28 23:30 UTC
	assert.Equal(t, time.Date(2026, 11, 28, 23, 30, 0, 0, time.UTC), store.MessageLogTimestamp(at))
	assert.Equal(t, time.Date(2026, 11, 28, 0, 0, 0, 0, time.UTC), store.MessageLogDay(at), "the UTC day")
	assert.Equal(t, time.Date(2026, 11, 28, 0, 0, 0, 0, time.UTC), store.MessageLogDay(time.Date(2026, 11, 28, 0, 0, 0, 0, time.UTC)))
}

func TestMessageLogCursor(t *testing.T) {
	// a time as the log stores it, in another zone than UTC
	at := store.MessageLogTimestamp(time.Date(2026, 12, 5, 11, 30, 15, 123456789, time.FixedZone("CET", 3600)))
	require.Equal(t, time.Date(2026, 12, 5, 10, 30, 15, 123456000, time.UTC), at)

	for _, c := range []store.MessageLogCursor{
		{Timestamp: at, Id: 42},
		{Timestamp: at.Truncate(time.Second), Id: 1},
		{Timestamp: at.In(time.FixedZone("CET", 3600)), Id: 9223372036854775807},
		{Timestamp: at, Id: 0},
	} {
		cursor := store.EncodeMessageLogCursor(c)
		got, err := store.DecodeMessageLogCursor(cursor)
		require.NoError(t, err, cursor)
		require.NotNil(t, got)
		assert.True(t, got.Timestamp.Equal(c.Timestamp), cursor)
		assert.Equal(t, time.UTC, got.Timestamp.Location())
		assert.Equal(t, c.Id, got.Id)
		assert.NotContains(t, cursor, "=", "no padding: the cursor goes in a URL")
	}

	first, err := store.DecodeMessageLogCursor("")
	require.NoError(t, err)
	assert.Nil(t, first)

	for _, cursor := range []string{
		"not a cursor",
		store.EncodeKeyCursor("2026-12-05T10:30:15.123456Z"),
		store.EncodeKeyCursor("2026-12-05T10:30:15.123456Z|"),
		store.EncodeKeyCursor("2026-12-05T10:30:15.123456Z|forty-two"),
		store.EncodeKeyCursor("2026-12-05T10:30:15.123456Z|-1"),
		store.EncodeKeyCursor("2026-12-05T10:30:15.123456Z|9223372036854775808"),
		store.EncodeKeyCursor("2026-12-05 10:30:15|42"),
		store.EncodeKeyCursor("|42"),
		store.EncodeCdrCursor(at, "0193b2c4-0000-7000-8000-0000000000a1"),
	} {
		got, err := store.DecodeMessageLogCursor(cursor)
		assert.ErrorIs(t, err, store.ErrInvalidCursor, cursor)
		assert.Nil(t, got, cursor)
	}
}
