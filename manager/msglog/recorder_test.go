// SPDX-License-Identifier: Apache-2.0

package msglog_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/trace"
	clockTest "k8s.io/utils/clock/testing"

	"github.com/thoughtworks/maeve-csms/manager/msglog"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/store/inmemory"
	"github.com/thoughtworks/maeve-csms/manager/transport"
	"github.com/thoughtworks/maeve-csms/manager/transport/tap"
)

const (
	orgA       = "0193b2c4-0000-7000-8000-0000000000a1"
	orgB       = "0193b2c4-0000-7000-8000-0000000000b2"
	stationA   = "aaaa.CP001"
	stationB   = "bbbb.CP001"
	noOrg      = "zzzz.CP001"
	lookupDown = "down.CP001"
)

var recorderNow = time.Date(2026, 12, 5, 10, 0, 0, 123456789, time.UTC)

// orgsByKey is an OrgResolver over a map; it counts its lookups.
type orgsByKey struct {
	mu      sync.Mutex
	lookups map[string]int
}

func (o *orgsByKey) OrgIdForStationKey(_ context.Context, stationKey string) (string, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.lookups == nil {
		o.lookups = make(map[string]int)
	}
	o.lookups[stationKey]++
	switch stationKey {
	case stationA:
		return orgA, nil
	case stationB:
		return orgB, nil
	case lookupDown:
		return "", errors.New("the database is down")
	case "bad-org":
		return "not-a-uuid", nil
	default:
		return "", msglog.ErrUnknownOrg
	}
}

func (o *orgsByKey) count(stationKey string) int {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.lookups[stationKey]
}

// batchStore is a message log that records the batches it is given. Its appends fail
// with err, and wait for release when it is set.
type batchStore struct {
	store.MessageLogStore
	err     error
	release chan struct{}

	mu      sync.Mutex
	batches [][]*store.MessageLogEntry
	calls   int
}

func (s *batchStore) AppendMessageLog(ctx context.Context, entries []*store.MessageLogEntry) error {
	s.mu.Lock()
	s.calls++
	release := s.release
	s.mu.Unlock()
	if release != nil {
		select {
		case <-release:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	if s.err != nil {
		return s.err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.batches = append(s.batches, append([]*store.MessageLogEntry(nil), entries...))
	return nil
}

func (s *batchStore) written() [][]*store.MessageLogEntry {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([][]*store.MessageLogEntry(nil), s.batches...)
}

func (s *batchStore) appendCalls() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls
}

// metric reads a counter of the default registry, which /metrics serves.
func metric(t *testing.T, name string) float64 {
	t.Helper()
	families, err := prometheus.DefaultGatherer.Gather()
	require.NoError(t, err)
	for _, family := range families {
		if family.GetName() == name {
			require.Len(t, family.GetMetric(), 1)
			return family.GetMetric()[0].GetCounter().GetValue()
		}
	}
	t.Fatalf("metric %s is not registered", name)
	return 0
}

// batchCount reads how many batches the histogram of the batches has seen.
func batchCount(t *testing.T) uint64 {
	t.Helper()
	families, err := prometheus.DefaultGatherer.Gather()
	require.NoError(t, err)
	for _, family := range families {
		if family.GetName() == "maeve_message_log_batch_seconds" {
			require.Len(t, family.GetMetric(), 1)
			return family.GetMetric()[0].GetHistogram().GetSampleCount()
		}
	}
	t.Fatal("metric maeve_message_log_batch_seconds is not registered")
	return 0
}

// counters reads the counters of the recorder.
type counters struct{ dropped, unresolved, invalid, writeErrors float64 }

func readCounters(t *testing.T) counters {
	t.Helper()
	return counters{
		dropped:     metric(t, "maeve_message_log_dropped_total"),
		unresolved:  metric(t, "maeve_message_log_unresolved_total"),
		invalid:     metric(t, "maeve_message_log_invalid_total"),
		writeErrors: metric(t, "maeve_message_log_write_errors_total"),
	}
}

func (c counters) since(before counters) counters {
	return counters{
		dropped:     c.dropped - before.dropped,
		unresolved:  c.unresolved - before.unresolved,
		invalid:     c.invalid - before.invalid,
		writeErrors: c.writeErrors - before.writeErrors,
	}
}

func enabled(cfg msglog.RecorderConfig) msglog.RecorderConfig {
	cfg.Enabled = true
	return cfg
}

func call(action, id, payload string) *transport.Message {
	return &transport.Message{MessageType: transport.MessageTypeCall, Action: action, MessageId: id, RequestPayload: json.RawMessage(payload)}
}

func frame(at time.Time, direction tap.Direction, version transport.OcppVersion, stationKey string, msg *transport.Message) tap.Frame {
	return tap.Frame{At: at, Direction: direction, OcppVersion: version, StationKey: stationKey, Message: msg}
}

// runRecorder starts the writer of the recorder and stops it when the test ends.
func runRecorder(t *testing.T, r *msglog.Recorder) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		defer close(done)
		r.Run(context.Background())
	}()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = r.Close(ctx)
		<-done
	})
}

func closeRecorder(t *testing.T, r *msglog.Recorder) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	require.NoError(t, r.Close(ctx))
}

// logOf returns the entries of a station in the in-memory store, oldest first.
func logOf(t *testing.T, s store.MessageLogStore, orgId, stationKey string) []*store.MessageLogEntry {
	t.Helper()
	page, err := s.QueryMessageLog(context.Background(), store.MessageLogQuery{
		OrgId: orgId, StationKey: stationKey,
		From: recorderNow.Add(-time.Hour), To: recorderNow.Add(time.Hour), Limit: store.MaxMessageLogQueryLimit,
	})
	require.NoError(t, err)
	entries := page.Entries
	for i, j := 0, len(entries)-1; i < j; i, j = i+1, j-1 {
		entries[i], entries[j] = entries[j], entries[i]
	}
	return entries
}

func ptr[T any](v T) *T { return &v }

func sha256Hex(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

func TestRecorderMapsTheFrames(t *testing.T) {
	clk := clockTest.NewFakeClock(recorderNow)
	engine := inmemory.NewStore(clk)
	recorder := msglog.NewRecorder(enabled(msglog.RecorderConfig{}), engine, &orgsByKey{}, clk)

	traceId, err := trace.TraceIDFromHex("0af7651916cd43dd8448eb211c80319c")
	require.NoError(t, err)
	spanId, err := trace.SpanIDFromHex("b7ad6b7169203331")
	require.NoError(t, err)
	traced := trace.ContextWithSpanContext(context.Background(), trace.NewSpanContext(trace.SpanContextConfig{TraceID: traceId, SpanID: spanId}))
	paris := time.FixedZone("CET", 3600)

	// an Authorize from the station and its answer, a call to the station that it
	// answers with an error, and one that it answers with a result (to which the gateway
	// attaches the request)
	recorder.ObserveFrame(traced, frame(recorderNow.In(paris), tap.DirectionIn, v16, stationA,
		call("Authorize", "m1", `{"idTag":"04A2B3C4D5"}`)))
	recorder.ObserveFrame(traced, frame(recorderNow.Add(time.Millisecond), tap.DirectionOut, v16, stationA,
		&transport.Message{MessageType: transport.MessageTypeCallResult, Action: "Authorize", MessageId: "m1",
			ResponsePayload: json.RawMessage(`{"idTagInfo":{"status":"Accepted"}}`)}))
	recorder.ObserveFrame(context.Background(), frame(recorderNow.Add(2*time.Millisecond), tap.DirectionOut, v201, stationA,
		call("Reset", "m2", `{"type":"Immediate"}`)))
	recorder.ObserveFrame(context.Background(), frame(recorderNow.Add(3*time.Millisecond), tap.DirectionIn, v201, stationA,
		&transport.Message{MessageType: transport.MessageTypeCallError, Action: "Reset", MessageId: "m2",
			RequestPayload: json.RawMessage(`{"type":"Immediate"}`),
			ErrorCode:      transport.ErrorNotSupported, ErrorDescription: "no reset here"}))
	recorder.ObserveFrame(context.Background(), frame(recorderNow.Add(4*time.Millisecond), tap.DirectionIn, v16, stationA,
		&transport.Message{MessageType: transport.MessageTypeCallResult, Action: "ChangeConfiguration", MessageId: "m3",
			RequestPayload:  json.RawMessage(`{"key":"AuthorizationKey","value":"s3cret"}`),
			ResponsePayload: json.RawMessage(`{"status":"Accepted"}`)}))
	recorder.ObserveFrame(context.Background(), frame(recorderNow.Add(5*time.Millisecond), tap.DirectionOut, v16, stationA,
		&transport.Message{MessageType: transport.MessageTypeCallError, Action: "Heartbeat", MessageId: "m4",
			ErrorCode: transport.ErrorInternalError}))
	// a frame of another org
	recorder.ObserveFrame(context.Background(), frame(recorderNow, tap.DirectionIn, v16, stationB, call("Heartbeat", "m1", `{}`)))
	closeRecorder(t, recorder)

	got := logOf(t, engine, orgA, stationA)
	require.Len(t, got, 6)
	for i, entry := range got {
		assert.Equal(t, orgA, entry.OrgId, i)
		assert.Equal(t, stationA, entry.StationKey, i)
		assert.NotZero(t, entry.Id, i)
		assert.False(t, entry.Truncated, i)
		assert.Nil(t, entry.Reply, i)
		entry.Id, entry.OrgId, entry.StationKey = 0, "", ""
	}
	// to the microsecond, in UTC
	at := time.Date(2026, 12, 5, 10, 0, 0, 123456000, time.UTC)
	assert.Equal(t, []*store.MessageLogEntry{
		{Timestamp: at, OcppVersion: "1.6", Direction: store.MessageDirectionIn, MessageType: store.MessageLogTypeCall,
			Action: "Authorize", MessageId: "m1", Payload: json.RawMessage(`{"idTag":"04A2B3C4D5"}`), PayloadBytes: 22,
			TraceId: ptr("0af7651916cd43dd8448eb211c80319c")},
		{Timestamp: at.Add(time.Millisecond), OcppVersion: "1.6", Direction: store.MessageDirectionOut, MessageType: store.MessageLogTypeCallResult,
			Action: "Authorize", MessageId: "m1", Payload: json.RawMessage(`{"idTagInfo":{"status":"Accepted"}}`), PayloadBytes: 35,
			TraceId: ptr("0af7651916cd43dd8448eb211c80319c")},
		{Timestamp: at.Add(2 * time.Millisecond), OcppVersion: "2.0.1", Direction: store.MessageDirectionOut, MessageType: store.MessageLogTypeCall,
			Action: "Reset", MessageId: "m2", Payload: json.RawMessage(`{"type":"Immediate"}`), PayloadBytes: 20},
		{Timestamp: at.Add(3 * time.Millisecond), OcppVersion: "2.0.1", Direction: store.MessageDirectionIn, MessageType: store.MessageLogTypeCallError,
			Action: "Reset", MessageId: "m2", ErrorCode: ptr("NotSupported"), ErrorDescription: ptr("no reset here")},
		{Timestamp: at.Add(4 * time.Millisecond), OcppVersion: "1.6", Direction: store.MessageDirectionIn, MessageType: store.MessageLogTypeCallResult,
			Action: "ChangeConfiguration", MessageId: "m3", Payload: json.RawMessage(`{"status":"Accepted"}`), PayloadBytes: 21},
		{Timestamp: at.Add(5 * time.Millisecond), OcppVersion: "1.6", Direction: store.MessageDirectionOut, MessageType: store.MessageLogTypeCallError,
			Action: "Heartbeat", MessageId: "m4", ErrorCode: ptr("InternalError")},
	}, got)

	other := logOf(t, engine, orgB, stationB)
	require.Len(t, other, 1)
	assert.Equal(t, "Heartbeat", other[0].Action)
}

func TestRecorderRedactsBeforeItStores(t *testing.T) {
	clk := clockTest.NewFakeClock(recorderNow)
	engine := inmemory.NewStore(clk)
	recorder := msglog.NewRecorder(enabled(msglog.RecorderConfig{}), engine, &orgsByKey{}, clk)

	secret := `{"key":"AuthorizationKey","value":"0123456789abcdef0123"}`
	recorder.ObserveFrame(context.Background(), frame(recorderNow, tap.DirectionOut, v16, stationA, call("ChangeConfiguration", "m1", secret)))
	recorder.ObserveFrame(context.Background(), frame(recorderNow, tap.DirectionOut, v16, stationA, call("ChangeConfiguration", "m2", `{"key":"AuthorizationKey"`)))
	closeRecorder(t, recorder)

	got := logOf(t, engine, orgA, stationA)
	require.Len(t, got, 2)
	assert.JSONEq(t, `{"key":"AuthorizationKey","value":"***"}`, string(got[0].Payload))
	assert.Equal(t, len(secret), got[0].PayloadBytes, "the size of the payload as it was sent")
	assert.False(t, got[0].Truncated)
	assert.JSONEq(t, `{"_redaction_failed":true}`, string(got[1].Payload))
	assert.Equal(t, 25, got[1].PayloadBytes)
}

func TestRecorderCutsALargePayload(t *testing.T) {
	clk := clockTest.NewFakeClock(recorderNow)
	engine := inmemory.NewStore(clk)
	recorder := msglog.NewRecorder(enabled(msglog.RecorderConfig{MaxPayloadBytes: 64}), engine, &orgsByKey{}, clk)

	atLimit := `{"data":"` + strings.Repeat("a", 64-11) + `"}`
	require.Len(t, atLimit, 64)
	overLimit := `{"data":"` + strings.Repeat("a", 64-10) + `"}`
	// a large payload with a secret: what is hashed is the payload without the secret
	secret := `{"configurationKey":[{"key":"AuthorizationKey","value":"s3cret"},{"key":"Other","value":"` + strings.Repeat("b", 64) + `"}]}`

	recorder.ObserveFrame(context.Background(), frame(recorderNow, tap.DirectionIn, v16, stationA, call("DataTransfer", "m1", atLimit)))
	recorder.ObserveFrame(context.Background(), frame(recorderNow, tap.DirectionIn, v16, stationA, call("DataTransfer", "m2", overLimit)))
	recorder.ObserveFrame(context.Background(), frame(recorderNow, tap.DirectionIn, v16, stationA,
		&transport.Message{MessageType: transport.MessageTypeCallResult, Action: "GetConfiguration", MessageId: "m3", ResponsePayload: json.RawMessage(secret)}))
	closeRecorder(t, recorder)

	got := logOf(t, engine, orgA, stationA)
	require.Len(t, got, 3)
	assert.Equal(t, atLimit, string(got[0].Payload))
	assert.False(t, got[0].Truncated)
	assert.Equal(t, 64, got[0].PayloadBytes)

	assert.JSONEq(t, `{"_truncated":true,"bytes":65,"sha256":"`+sha256Hex(overLimit)+`"}`, string(got[1].Payload))
	assert.True(t, got[1].Truncated)
	assert.Equal(t, 65, got[1].PayloadBytes)

	redacted := `{"configurationKey":[{"key":"AuthorizationKey","value":"***"},{"key":"Other","value":"` + strings.Repeat("b", 64) + `"}]}`
	assert.JSONEq(t, `{"_truncated":true,"bytes":`+strconv.Itoa(len(redacted))+`,"sha256":"`+sha256Hex(redacted)+`"}`, string(got[2].Payload))
	assert.True(t, got[2].Truncated)
	assert.Equal(t, len(secret), got[2].PayloadBytes, "the size of the payload as it was received")
}

// The entry does not share the memory of the frame, which belongs to its handler.
func TestRecorderCopiesThePayload(t *testing.T) {
	clk := clockTest.NewFakeClock(recorderNow)
	s := &batchStore{}
	recorder := msglog.NewRecorder(enabled(msglog.RecorderConfig{}), s, &orgsByKey{}, clk)

	msg := call("Heartbeat", "m1", `{"a":1}`)
	recorder.ObserveFrame(context.Background(), frame(recorderNow, tap.DirectionIn, v16, stationA, msg))
	copy(msg.RequestPayload, `{"a":2}`)
	msg.Action, msg.MessageId = "Changed", "changed"
	closeRecorder(t, recorder)

	batches := s.written()
	require.Len(t, batches, 1)
	require.Len(t, batches[0], 1)
	assert.Equal(t, `{"a":1}`, string(batches[0][0].Payload))
	assert.Equal(t, "Heartbeat", batches[0][0].Action)
	assert.Equal(t, "m1", batches[0][0].MessageId)
}

func TestRecorderWritesABatchWhenItIsFullAndWhenItIsDue(t *testing.T) {
	clk := clockTest.NewFakeClock(recorderNow)
	s := &batchStore{}
	recorder := msglog.NewRecorder(enabled(msglog.RecorderConfig{BatchSize: 3, FlushInterval: 250 * time.Millisecond}), s, &orgsByKey{}, clk)
	batchesBefore := batchCount(t)
	runRecorder(t, recorder)

	observe := func(id string) {
		recorder.ObserveFrame(context.Background(), frame(recorderNow, tap.DirectionIn, v16, stationA, call("Heartbeat", id, `{}`)))
	}
	ids := func(batch []*store.MessageLogEntry) []string {
		var out []string
		for _, entry := range batch {
			out = append(out, entry.MessageId)
		}
		return out
	}

	// three frames fill a batch: it is written without waiting
	observe("m1")
	observe("m2")
	observe("m3")
	require.Eventually(t, func() bool { return len(s.written()) == 1 }, 5*time.Second, time.Millisecond)
	assert.Equal(t, []string{"m1", "m2", "m3"}, ids(s.written()[0]))
	assert.False(t, clk.HasWaiters(), "the timer of a batch that was written is stopped")

	// one frame waits for the interval, which starts with it
	observe("m4")
	require.Eventually(t, clk.HasWaiters, 5*time.Second, time.Millisecond)
	clk.Step(249 * time.Millisecond)
	time.Sleep(20 * time.Millisecond)
	assert.Len(t, s.written(), 1, "not yet due")
	clk.Step(time.Millisecond)
	require.Eventually(t, func() bool { return len(s.written()) == 2 }, 5*time.Second, time.Millisecond)
	assert.Equal(t, []string{"m4"}, ids(s.written()[1]))
	assert.False(t, clk.HasWaiters())

	// nothing is written without a frame
	clk.Step(time.Second)
	time.Sleep(20 * time.Millisecond)
	assert.Len(t, s.written(), 2)
	assert.Equal(t, 2, s.appendCalls())
	assert.Equal(t, uint64(2), batchCount(t)-batchesBefore)
}

func TestRecorderAsksForTheOrgOncePerBatch(t *testing.T) {
	clk := clockTest.NewFakeClock(recorderNow)
	s := &batchStore{}
	orgs := &orgsByKey{}
	recorder := msglog.NewRecorder(enabled(msglog.RecorderConfig{}), s, orgs, clk)

	for i := range 5 {
		recorder.ObserveFrame(context.Background(), frame(recorderNow, tap.DirectionIn, v16, stationA, call("Heartbeat", "a"+strconv.Itoa(i), `{}`)))
		recorder.ObserveFrame(context.Background(), frame(recorderNow, tap.DirectionIn, v16, stationB, call("Heartbeat", "b"+strconv.Itoa(i), `{}`)))
		recorder.ObserveFrame(context.Background(), frame(recorderNow, tap.DirectionIn, v16, lookupDown, call("Heartbeat", "d"+strconv.Itoa(i), `{}`)))
	}
	closeRecorder(t, recorder)

	require.Len(t, s.written(), 1)
	assert.Len(t, s.written()[0], 10)
	assert.Equal(t, 1, orgs.count(stationA))
	assert.Equal(t, 1, orgs.count(stationB))
	assert.Equal(t, 1, orgs.count(lookupDown), "a lookup that failed is not repeated for the frames of the batch")
}

func TestRecorderDropsWhenTheBufferIsFull(t *testing.T) {
	clk := clockTest.NewFakeClock(recorderNow)
	engine := inmemory.NewStore(clk)
	recorder := msglog.NewRecorder(enabled(msglog.RecorderConfig{BufferSize: 3}), engine, &orgsByKey{}, clk)
	before := readCounters(t)

	// nothing reads the buffer: the fourth frame and the later ones are dropped, at once
	start := time.Now()
	for i := range 10 {
		recorder.ObserveFrame(context.Background(), frame(recorderNow, tap.DirectionIn, v16, stationA, call("Heartbeat", "m"+strconv.Itoa(i), `{}`)))
	}
	assert.Less(t, time.Since(start), time.Second)
	assert.Equal(t, counters{dropped: 7}, readCounters(t).since(before))

	closeRecorder(t, recorder)
	got := logOf(t, engine, orgA, stationA)
	require.Len(t, got, 3)
	assert.Equal(t, "m0", got[0].MessageId)
	assert.Equal(t, "m2", got[2].MessageId)
	assert.Equal(t, counters{dropped: 7}, readCounters(t).since(before))
}

func TestRecorderDropsWhatHasNoOrgAndWhatTheStoreWouldRefuse(t *testing.T) {
	clk := clockTest.NewFakeClock(recorderNow)
	s := &batchStore{}
	recorder := msglog.NewRecorder(enabled(msglog.RecorderConfig{}), s, &orgsByKey{}, clk)
	before := readCounters(t)

	observe := func(stationKey string, msg *transport.Message) {
		recorder.ObserveFrame(context.Background(), frame(recorderNow, tap.DirectionIn, v16, stationKey, msg))
	}
	observe(stationA, call("Heartbeat", "m1", `{}`))
	observe(noOrg, call("Heartbeat", "m2", `{}`))
	observe(lookupDown, call("Heartbeat", "m3", `{}`))
	observe(noOrg, call("Heartbeat", "m4", `{}`))
	// a payload that is not JSON, an org that is not a UUID, a station key that is too
	// long, a message type that is none
	observe(stationA, call("Heartbeat", "m5", `{not json`))
	observe("bad-org", call("Heartbeat", "m6", `{}`))
	observe(strings.Repeat("k", 81), call("Heartbeat", "m7", `{}`))
	observe(stationA, &transport.Message{MessageType: 9, Action: "Heartbeat", MessageId: "m8"})
	observe(stationA, call("Heartbeat", "m9", `{}`))
	closeRecorder(t, recorder)

	// one bad entry would refuse the whole batch: the good ones are written without it
	require.Len(t, s.written(), 1)
	var ids []string
	for _, entry := range s.written()[0] {
		ids = append(ids, entry.MessageId)
		assert.Equal(t, orgA, entry.OrgId)
	}
	assert.Equal(t, []string{"m1", "m9"}, ids)
	// the station key that is too long has no org either
	assert.Equal(t, counters{unresolved: 4, invalid: 3}, readCounters(t).since(before))
}

func TestRecorderDropsABatchThatCannotBeWritten(t *testing.T) {
	clk := clockTest.NewFakeClock(recorderNow)
	s := &batchStore{err: errors.New("the database is down")}
	recorder := msglog.NewRecorder(enabled(msglog.RecorderConfig{BatchSize: 2}), s, &orgsByKey{}, clk)
	before := readCounters(t)
	runRecorder(t, recorder)

	observe := func(id string) {
		recorder.ObserveFrame(context.Background(), frame(recorderNow, tap.DirectionIn, v16, stationA, call("Heartbeat", id, `{}`)))
	}
	observe("m1")
	observe("m2")
	require.Eventually(t, func() bool { return s.appendCalls() == 1 }, 5*time.Second, time.Millisecond)
	require.Eventually(t, func() bool { return readCounters(t).since(before) == counters{dropped: 2, writeErrors: 1} }, 5*time.Second, time.Millisecond)

	// the batch is not tried again, and the next one is written as usual
	observe("m3")
	observe("m4")
	require.Eventually(t, func() bool { return s.appendCalls() == 2 }, 5*time.Second, time.Millisecond)
	require.Eventually(t, func() bool { return readCounters(t).since(before) == counters{dropped: 4, writeErrors: 2} }, 5*time.Second, time.Millisecond)
	assert.Empty(t, s.written())
}

func TestRecorderStopsWhenTheStoreKeepsNoMessageLog(t *testing.T) {
	clk := clockTest.NewFakeClock(recorderNow)
	s := &batchStore{err: store.ErrNotImplemented}
	orgs := &orgsByKey{}
	recorder := msglog.NewRecorder(enabled(msglog.RecorderConfig{BatchSize: 1, BufferSize: 2}), s, orgs, clk)
	before := readCounters(t)
	runRecorder(t, recorder)

	observe := func(id string) {
		recorder.ObserveFrame(context.Background(), frame(recorderNow, tap.DirectionIn, v16, stationA, call("Heartbeat", id, `{}`)))
	}
	assert.True(t, recorder.Recording())
	observe("m1")
	require.Eventually(t, func() bool { return !recorder.Recording() }, 5*time.Second, time.Millisecond)
	assert.Equal(t, 1, s.appendCalls())
	// what is observed from now on is not even buffered
	for i := range 10 {
		observe("later" + strconv.Itoa(i))
	}
	time.Sleep(20 * time.Millisecond)
	assert.Equal(t, 1, s.appendCalls())
	assert.Equal(t, 1, orgs.count(stationA))
	assert.Equal(t, counters{}, readCounters(t).since(before), "nothing is counted as lost: there is no log")
}

func TestRecorderDisabledRecordsNothing(t *testing.T) {
	clk := clockTest.NewFakeClock(recorderNow)
	s := &batchStore{}
	orgs := &orgsByKey{}
	recorder := msglog.NewRecorder(msglog.RecorderConfig{BufferSize: 1}, s, orgs, clk)
	before := readCounters(t)

	for i := range 5 {
		recorder.ObserveFrame(context.Background(), frame(recorderNow, tap.DirectionIn, v16, stationA, call("Heartbeat", "m"+strconv.Itoa(i), `{}`)))
	}
	closeRecorder(t, recorder)
	assert.Zero(t, s.appendCalls())
	assert.Zero(t, orgs.count(stationA))
	assert.Equal(t, counters{}, readCounters(t).since(before))
}

func TestRecorderCloseWritesWhatIsBuffered(t *testing.T) {
	observeMany := func(recorder *msglog.Recorder, n int) {
		for i := range n {
			recorder.ObserveFrame(context.Background(), frame(recorderNow, tap.DirectionIn, v16, stationA, call("Heartbeat", "m"+strconv.Itoa(i), `{}`)))
		}
	}

	t.Run("while the writer runs", func(t *testing.T) {
		clk := clockTest.NewFakeClock(recorderNow)
		s := &batchStore{}
		recorder := msglog.NewRecorder(enabled(msglog.RecorderConfig{BatchSize: 4}), s, &orgsByKey{}, clk)
		done := make(chan struct{})
		go func() {
			defer close(done)
			recorder.Run(context.Background())
		}()
		observeMany(recorder, 10)
		closeRecorder(t, recorder)
		<-done

		total := 0
		for _, batch := range s.written() {
			assert.LessOrEqual(t, len(batch), 4)
			total += len(batch)
		}
		assert.Equal(t, 10, total)
		// closing again, and running again, do nothing
		closeRecorder(t, recorder)
		recorder.Run(context.Background())
	})

	t.Run("without a writer", func(t *testing.T) {
		clk := clockTest.NewFakeClock(recorderNow)
		s := &batchStore{}
		recorder := msglog.NewRecorder(enabled(msglog.RecorderConfig{BatchSize: 4}), s, &orgsByKey{}, clk)
		observeMany(recorder, 10)
		closeRecorder(t, recorder)

		batches := s.written()
		require.Len(t, batches, 3)
		assert.Len(t, batches[0], 4)
		assert.Len(t, batches[1], 4)
		assert.Len(t, batches[2], 2)
		// a writer that is started afterwards has nothing to do
		recorder.Run(context.Background())
	})

	t.Run("when the context of the writer is done", func(t *testing.T) {
		clk := clockTest.NewFakeClock(recorderNow)
		s := &batchStore{}
		recorder := msglog.NewRecorder(enabled(msglog.RecorderConfig{}), s, &orgsByKey{}, clk)
		observeMany(recorder, 3)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		recorder.Run(ctx)

		total := 0
		for _, batch := range s.written() {
			total += len(batch)
		}
		assert.Equal(t, 3, total)
		closeRecorder(t, recorder)
	})

	t.Run("what is observed after Close is dropped", func(t *testing.T) {
		clk := clockTest.NewFakeClock(recorderNow)
		s := &batchStore{}
		recorder := msglog.NewRecorder(enabled(msglog.RecorderConfig{}), s, &orgsByKey{}, clk)
		closeRecorder(t, recorder)
		before := readCounters(t)
		observeMany(recorder, 2)
		assert.Equal(t, counters{dropped: 2}, readCounters(t).since(before))
		assert.Empty(t, s.written())
	})
}

// A store that does not answer does not hold up Close beyond its context, and what was
// not written is counted.
func TestRecorderCloseGivesUpWhenItsContextIsDone(t *testing.T) {
	clk := clockTest.NewFakeClock(recorderNow)
	s := &batchStore{release: make(chan struct{})}
	recorder := msglog.NewRecorder(enabled(msglog.RecorderConfig{BatchSize: 2}), s, &orgsByKey{}, clk)
	before := readCounters(t)
	done := make(chan struct{})
	go func() {
		defer close(done)
		recorder.Run(context.Background())
	}()

	for i := range 5 {
		recorder.ObserveFrame(context.Background(), frame(recorderNow, tap.DirectionIn, v16, stationA, call("Heartbeat", "m"+strconv.Itoa(i), `{}`)))
	}
	require.Eventually(t, func() bool { return s.appendCalls() == 1 }, 5*time.Second, time.Millisecond)

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	start := time.Now()
	err := recorder.Close(ctx)
	assert.ErrorIs(t, err, context.DeadlineExceeded)
	assert.Less(t, time.Since(start), 2*time.Second)

	// the write under way is ended, and the writer returns without trying the rest
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the writer did not return")
	}
	assert.Equal(t, 1, s.appendCalls())
	assert.Empty(t, s.written())
	assert.Equal(t, counters{dropped: 5, writeErrors: 1}, readCounters(t).since(before))
}

// Observing never waits for the store: a store that does not answer costs frames, not
// time.
func TestRecorderObserveDoesNotWaitForTheStore(t *testing.T) {
	clk := clockTest.NewFakeClock(recorderNow)
	s := &batchStore{release: make(chan struct{})}
	recorder := msglog.NewRecorder(enabled(msglog.RecorderConfig{BatchSize: 1, BufferSize: 5}), s, &orgsByKey{}, clk)
	before := readCounters(t)
	done := make(chan struct{})
	go func() {
		defer close(done)
		recorder.Run(context.Background())
	}()

	observe := func(id string) {
		recorder.ObserveFrame(context.Background(), frame(recorderNow, tap.DirectionIn, v16, stationA, call("Heartbeat", id, `{}`)))
	}
	observe("first")
	require.Eventually(t, func() bool { return s.appendCalls() == 1 }, 5*time.Second, time.Millisecond)

	start := time.Now()
	for i := range 1000 {
		observe("m" + strconv.Itoa(i))
	}
	assert.Less(t, time.Since(start), time.Second)
	assert.Equal(t, counters{dropped: 995}, readCounters(t).since(before))

	close(s.release)
	closeRecorder(t, recorder)
	<-done
	total := 0
	for _, batch := range s.written() {
		total += len(batch)
	}
	assert.Equal(t, 6, total)
}

func TestRecorderConfigDefaults(t *testing.T) {
	clk := clockTest.NewFakeClock(recorderNow)
	recorder := msglog.NewRecorder(msglog.RecorderConfig{Enabled: true, MaxPayloadBytes: -1}, &batchStore{}, &orgsByKey{}, clk)
	assert.Equal(t, msglog.RecorderConfig{
		Enabled:         true,
		MaxPayloadBytes: 131072,
		BufferSize:      10_000,
		BatchSize:       500,
		FlushInterval:   250 * time.Millisecond,
	}, recorder.Config())

	set := msglog.RecorderConfig{Enabled: true, MaxPayloadBytes: 1, BufferSize: 2, BatchSize: 3, FlushInterval: time.Second}
	assert.Equal(t, set, msglog.NewRecorder(set, &batchStore{}, &orgsByKey{}, clk).Config())
}

// A frame of an OCPP version that the manager does not know is stored under its name.
func TestRecorderOtherVersion(t *testing.T) {
	clk := clockTest.NewFakeClock(recorderNow)
	s := &batchStore{}
	recorder := msglog.NewRecorder(enabled(msglog.RecorderConfig{}), s, &orgsByKey{}, clk)
	recorder.ObserveFrame(context.Background(), frame(recorderNow, tap.DirectionIn, transport.OcppVersion("ocpp2.1"), stationA, call("Heartbeat", "m1", `{}`)))
	recorder.ObserveFrame(context.Background(), tap.Frame{At: recorderNow, Direction: tap.DirectionIn, OcppVersion: v16, StationKey: stationA})
	closeRecorder(t, recorder)
	require.Len(t, s.written(), 1)
	require.Len(t, s.written()[0], 1)
	assert.Equal(t, "2.1", s.written()[0][0].OcppVersion)
}
