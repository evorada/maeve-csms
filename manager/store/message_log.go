// SPDX-License-Identifier: Apache-2.0

package store

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
)

// MessageDirection is relative to the CSMS.
type MessageDirection string

const (
	MessageDirectionIn  MessageDirection = "in"  // charge station -> CSMS
	MessageDirectionOut MessageDirection = "out" // CSMS -> charge station
)

// OCPP-J message type ids (same values as transport.MessageType).
const (
	MessageLogTypeCall       = 2
	MessageLogTypeCallResult = 3
	MessageLogTypeCallError  = 4
)

// The widths of the message log columns. The station key and the OCPP version are set by
// the manager and refused when they are longer (CheckMessageLogEntry). The action, the
// message id and the error code come from the charge station for its own frames, so a
// longer one is cut to the width when it is stored (StorableMessageLogEntry).
const (
	MaxMessageLogStationKeyLength  = 80
	MaxMessageLogOcppVersionLength = 8
	MaxMessageLogActionLength      = 64
	MaxMessageLogMessageIdLength   = 64
	MaxMessageLogErrorCodeLength   = 64
	MaxMessageLogTraceIdLength     = 32
)

const (
	// MaxMessageLogQueryLimit is the largest page that QueryMessageLog returns.
	MaxMessageLogQueryLimit = 500
	// MessageLogPairWindow is how long after a Call its CallResult or CallError is paired
	// with it (MessageLogQuery.Pair).
	MessageLogPairWindow = time.Hour
)

type MessageLogEntry struct {
	Id               int64            // assigned by the store
	Timestamp        time.Time        // when the manager saw the frame, UTC (partition key)
	OrgId            string           // a UUID
	StationKey       string           // "{org_key}.{stationId}" (Task 2.2)
	OcppVersion      string           // "1.6" | "2.0.1"
	Direction        MessageDirection // in or out
	MessageType      int              // 2, 3 or 4
	Action           string           // for results: action of the originating call
	MessageId        string           // the message id of the frame
	Payload          json.RawMessage  // Call: request; CallResult: response; CallError: nil
	ErrorCode        *string          // CallError only
	ErrorDescription *string          // CallError only
	PayloadBytes     int              // size of the original payload before redaction/truncation
	Truncated        bool             // the payload was cut before it was given to the store
	TraceId          *string          // OpenTelemetry trace id (hex), if any
	Reply            *MessageLogEntry // filled only by QueryMessageLog with Pair=true
}

// MessageLogCursor is the position of an entry in the order of QueryMessageLog.
type MessageLogCursor struct {
	Timestamp time.Time
	Id        int64
}

type MessageLogQuery struct {
	OrgId        string            // required
	StationKey   string            // required
	From         time.Time         // inclusive, required
	To           time.Time         // exclusive, required
	Actions      []string          // empty = all
	MessageTypes []int             // empty = all; not used with Pair
	MessageId    *string           // exactly as stored
	Direction    *MessageDirection // nil = both
	After        *MessageLogCursor // keyset: entries strictly older than the cursor
	Limit        int               // 1..MaxMessageLogQueryLimit
	Pair         bool              // only Calls, each with its CallResult/CallError in Reply
}

type MessageLogPage struct {
	Entries []*MessageLogEntry // newest first
	Next    *MessageLogCursor  // nil when there are no more rows
}

// MessageLogStore keeps the OCPP frames of the charge stations, both directions, per org
// and station. PostgreSQL keeps them in a table partitioned by the UTC day of their
// timestamp; the in-memory store keeps the newest ones in a ring buffer.
type MessageLogStore interface {
	// AppendMessageLog writes a batch. Every entry must pass CheckMessageLogEntry, or
	// nothing is written. Each entry is stored as StorableMessageLogEntry makes it: what a
	// frame of a charge station holds can neither fail the batch nor be refused. The store
	// assigns the Id of each entry and sets its Timestamp to the stored time (UTC, to the
	// microsecond); the other fields of the entries are left as they were given.
	AppendMessageLog(ctx context.Context, entries []*MessageLogEntry) error
	// QueryMessageLog returns a page of the entries of a station, newest first (by
	// Timestamp, then Id). The query must pass CheckMessageLogQuery. With Pair only the
	// Calls are returned, each with the first CallResult or CallError of the other
	// direction with its message id in the MessageLogPairWindow after it.
	QueryMessageLog(ctx context.Context, q MessageLogQuery) (*MessageLogPage, error)
	// GetMessageExchange returns all frames with this message id within ±window of `around`, oldest first.
	GetMessageExchange(ctx context.Context, orgId, stationKey, messageId string, around time.Time, window time.Duration) ([]*MessageLogEntry, error)
	// EnsureMessageLogPartitions creates daily partitions for [day(from), day(from)+days). Idempotent.
	EnsureMessageLogPartitions(ctx context.Context, from time.Time, days int) error
	// PruneMessageLog removes all data older than the UTC day of `before` (the day itself
	// is kept); returns partitions (Postgres) or rows (in-memory) removed.
	PruneMessageLog(ctx context.Context, before time.Time) (int, error)
	// DeleteMessageLogForOrg is used by the purge in Task 8.5.
	DeleteMessageLogForOrg(ctx context.Context, orgId string) (int64, error)
}

// MessageLogTimestamp is a time as the message log stores it and compares it: UTC, to
// the microsecond (the precision of PostgreSQL), so that a cursor made from an entry that
// was read back matches that entry exactly.
func MessageLogTimestamp(t time.Time) time.Time {
	return t.UTC().Truncate(time.Microsecond)
}

// EncodeMessageLogCursor returns the cursor of a page of the message log that starts after
// the entry at c: the time and the id of that entry, as the cursor of a list of CDRs has
// them (EncodeCdrCursor). The time keeps every digit, so the cursor of an entry that was
// read back is the position of exactly that entry.
func EncodeMessageLogCursor(c MessageLogCursor) string {
	return base64.RawURLEncoding.EncodeToString([]byte(c.Timestamp.UTC().Format(time.RFC3339Nano) + "|" + strconv.FormatInt(c.Id, 10)))
}

// DecodeMessageLogCursor returns the position after which a page of the message log
// starts; it is nil for "", the first page. A cursor that EncodeMessageLogCursor did not
// make is an error wrapping ErrInvalidCursor.
func DecodeMessageLogCursor(cursor string) (*MessageLogCursor, error) {
	if cursor == "" {
		return nil, nil
	}
	raw, err := base64.RawURLEncoding.DecodeString(cursor)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidCursor, err)
	}
	at, rest, found := strings.Cut(string(raw), "|")
	if !found {
		return nil, fmt.Errorf("%w: not a time and an id", ErrInvalidCursor)
	}
	timestamp, err := time.Parse(time.RFC3339Nano, at)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidCursor, err)
	}
	id, err := strconv.ParseInt(rest, 10, 64)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidCursor, err)
	}
	if id < 0 {
		return nil, fmt.Errorf("%w: the id %d is negative", ErrInvalidCursor, id)
	}
	return &MessageLogCursor{Timestamp: timestamp.UTC(), Id: id}, nil
}

// MessageLogDay is the start (midnight UTC) of the UTC day of t: the day of the partition
// that holds an entry of time t.
func MessageLogDay(t time.Time) time.Time {
	t = t.UTC()
	return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC)
}

// CheckMessageLogEntry checks what the manager sets in an entry: a store refuses a batch
// with an entry that does not pass, and writes none of it. What the charge station sends
// (the action, the message id, the error, the payload) is not checked beyond the payload
// being JSON: StorableMessageLogEntry makes it storable.
func CheckMessageLogEntry(e *MessageLogEntry) error {
	if e == nil {
		return errors.New("no entry")
	}
	var problems []string
	if e.Timestamp.IsZero() {
		problems = append(problems, "no timestamp")
	}
	if _, err := uuid.Parse(e.OrgId); err != nil {
		problems = append(problems, fmt.Sprintf("org id %q is not a UUID", e.OrgId))
	}
	if n := utf8.RuneCountInString(e.StationKey); n == 0 || n > MaxMessageLogStationKeyLength || !utf8.ValidString(e.StationKey) {
		problems = append(problems, fmt.Sprintf("station key %q is not 1 to %d characters", e.StationKey, MaxMessageLogStationKeyLength))
	}
	if n := utf8.RuneCountInString(e.OcppVersion); n == 0 || n > MaxMessageLogOcppVersionLength || !utf8.ValidString(e.OcppVersion) {
		problems = append(problems, fmt.Sprintf("OCPP version %q is not 1 to %d characters", e.OcppVersion, MaxMessageLogOcppVersionLength))
	}
	if e.Direction != MessageDirectionIn && e.Direction != MessageDirectionOut {
		problems = append(problems, fmt.Sprintf("direction %q is not %q or %q", e.Direction, MessageDirectionIn, MessageDirectionOut))
	}
	if e.MessageType != MessageLogTypeCall && e.MessageType != MessageLogTypeCallResult && e.MessageType != MessageLogTypeCallError {
		problems = append(problems, fmt.Sprintf("message type %d is not 2, 3 or 4", e.MessageType))
	}
	if e.PayloadBytes < 0 || e.PayloadBytes > math.MaxInt32 {
		problems = append(problems, fmt.Sprintf("payload bytes %d is not 0 to %d", e.PayloadBytes, math.MaxInt32))
	}
	if len(e.Payload) > 0 && !json.Valid(e.Payload) {
		problems = append(problems, "the payload is not JSON")
	}
	if e.TraceId != nil {
		if n := len(*e.TraceId); n == 0 || n > MaxMessageLogTraceIdLength || !isHex(*e.TraceId) {
			problems = append(problems, fmt.Sprintf("trace id %q is not 1 to %d hex digits", *e.TraceId, MaxMessageLogTraceIdLength))
		}
	}
	if len(problems) > 0 {
		return errors.New(strings.Join(problems, "; "))
	}
	return nil
}

func isHex(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') && (c < 'A' || c > 'F') {
			return false
		}
	}
	return true
}

// CheckMessageLogQuery checks the fields of a query that are required and the limit.
func CheckMessageLogQuery(q MessageLogQuery) error {
	var problems []string
	if _, err := uuid.Parse(q.OrgId); err != nil {
		problems = append(problems, fmt.Sprintf("org id %q is not a UUID", q.OrgId))
	}
	if q.StationKey == "" {
		problems = append(problems, "no station key")
	}
	if q.From.IsZero() || q.To.IsZero() {
		problems = append(problems, "no time range")
	}
	if q.Limit < 1 || q.Limit > MaxMessageLogQueryLimit {
		problems = append(problems, fmt.Sprintf("limit %d is not 1 to %d", q.Limit, MaxMessageLogQueryLimit))
	}
	if len(problems) > 0 {
		return errors.New(strings.Join(problems, "; "))
	}
	return nil
}

// StorableMessageLogEntry returns the copy of an entry that passed CheckMessageLogEntry
// that a store keeps: the timestamp as MessageLogTimestamp, the org id in its canonical
// form, and what the charge station sent made storable, so that one frame cannot fail the
// batch it is written with:
//   - the action, the message id, the error code and the error description are valid
//     UTF-8 without a zero character (SanitizeMessageLogText), the first three cut to the
//     width of their columns;
//   - the payload is a JSON document that PostgreSQL can hold (SanitizeMessageLogPayload),
//     nil when it is empty.
//
// PayloadBytes and Truncated are kept as they were given. The copy has no Id and no
// Reply.
func StorableMessageLogEntry(e *MessageLogEntry) *MessageLogEntry {
	c := *e
	c.Id = 0
	c.Reply = nil
	c.Timestamp = MessageLogTimestamp(e.Timestamp)
	if orgId, err := uuid.Parse(e.OrgId); err == nil {
		c.OrgId = orgId.String()
	}
	c.Action = SanitizeMessageLogText(e.Action, MaxMessageLogActionLength)
	c.MessageId = SanitizeMessageLogText(e.MessageId, MaxMessageLogMessageIdLength)
	if e.ErrorCode != nil {
		code := SanitizeMessageLogText(*e.ErrorCode, MaxMessageLogErrorCodeLength)
		c.ErrorCode = &code
	}
	if e.ErrorDescription != nil {
		description := SanitizeMessageLogText(*e.ErrorDescription, 0)
		c.ErrorDescription = &description
	}
	if e.TraceId != nil {
		traceId := *e.TraceId
		c.TraceId = &traceId
	}
	c.Payload = SanitizeMessageLogPayload(e.Payload)
	return &c
}

// SanitizeMessageLogText returns s as valid UTF-8 without the zero character, which a
// PostgreSQL text cannot hold: each byte that is not UTF-8 and each zero character
// becomes U+FFFD. With maxLength > 0 the result is cut to that many characters.
func SanitizeMessageLogText(s string, maxLength int) string {
	if !utf8.ValidString(s) {
		s = strings.ToValidUTF8(s, replacementCharacter)
	}
	if strings.IndexByte(s, 0) >= 0 {
		s = strings.ReplaceAll(s, "\x00", replacementCharacter)
	}
	if maxLength > 0 && utf8.RuneCountInString(s) > maxLength {
		runes := 0
		for i := range s {
			if runes == maxLength {
				return s[:i]
			}
			runes++
		}
	}
	return s
}

const (
	// replacementCharacter (U+FFFD) stands for what the message log cannot store.
	replacementCharacter = "\uFFFD"
	// replacementEscape is the JSON escape of replacementCharacter.
	replacementEscape = `\ufffd`
)

// SanitizeMessageLogPayload returns a JSON document as one that PostgreSQL can store as
// JSONB: a document with the escape \u0000 (JSONB cannot hold the zero character), with a
// UTF-16 surrogate escape that is not one half of a pair, or with bytes that are not
// UTF-8 would fail the whole batch it is written with. Each of them becomes U+FFFD; the
// rest of the document is kept as it is. An empty payload is nil. The payload must be
// JSON (CheckMessageLogEntry).
func SanitizeMessageLogPayload(p json.RawMessage) json.RawMessage {
	if len(p) == 0 {
		return nil
	}
	if !utf8.Valid(p) {
		// outside its strings a JSON document is ASCII: only the strings change
		p = bytes.ToValidUTF8(p, []byte(replacementCharacter))
	}
	var out []byte // nil until something changes
	inString := false
	for i := 0; i < len(p); i++ {
		c := p[i]
		if !inString {
			if c == '"' {
				inString = true
			}
			if out != nil {
				out = append(out, c)
			}
			continue
		}
		switch {
		case c == '"':
			inString = false
		case c == '\\' && i+1 < len(p) && p[i+1] == 'u':
			unit, ok := jsonEscapeUnit(p, i)
			if !ok {
				break // not JSON; CheckMessageLogEntry refuses it before
			}
			keep := 0 // bytes of the escape (or the pair) that stay as they are
			switch {
			case unit == 0:
			case unit >= 0xD800 && unit <= 0xDBFF:
				// a high surrogate is kept only with the low one that follows it
				if low, ok := jsonEscapeUnit(p, i+6); ok && low >= 0xDC00 && low <= 0xDFFF {
					keep = 12
				}
			case unit >= 0xDC00 && unit <= 0xDFFF:
				// a low surrogate without a high one before it (a pair is kept above)
			default:
				keep = 6
			}
			if keep > 0 {
				if out != nil {
					out = append(out, p[i:i+keep]...)
				}
				i += keep - 1
				continue
			}
			if out == nil {
				out = append(make([]byte, 0, len(p)), p[:i]...)
			}
			out = append(out, replacementEscape...)
			i += 5
			continue
		case c == '\\' && i+1 < len(p):
			// any other escape is two bytes, which may be \" or \\
			if out != nil {
				out = append(out, c, p[i+1])
			}
			i++
			continue
		}
		if out != nil {
			out = append(out, c)
		}
	}
	if out == nil {
		return p
	}
	return out
}

// jsonEscapeUnit returns the UTF-16 code unit of the escape \uXXXX at p[i:].
func jsonEscapeUnit(p []byte, i int) (uint16, bool) {
	if i+6 > len(p) || p[i] != '\\' || p[i+1] != 'u' {
		return 0, false
	}
	var unit uint16
	for _, c := range p[i+2 : i+6] {
		var digit byte
		switch {
		case c >= '0' && c <= '9':
			digit = c - '0'
		case c >= 'a' && c <= 'f':
			digit = c - 'a' + 10
		case c >= 'A' && c <= 'F':
			digit = c - 'A' + 10
		default:
			return 0, false
		}
		unit = unit<<4 | uint16(digit)
	}
	return unit, true
}
