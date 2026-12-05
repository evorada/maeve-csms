// SPDX-License-Identifier: Apache-2.0

package msglog

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	"go.opentelemetry.io/otel/trace"
	"golang.org/x/exp/slog"
	"k8s.io/utils/clock"

	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/transport"
	"github.com/thoughtworks/maeve-csms/manager/transport/tap"
)

const (
	// DefaultMaxPayloadBytes is the largest payload that is kept as it is.
	DefaultMaxPayloadBytes = 128 * 1024
	// DefaultBufferSize is how many frames wait to be written.
	DefaultBufferSize = 10_000
	// DefaultBatchSize is how many frames are written together at most.
	DefaultBatchSize = 500
	// DefaultFlushInterval is the longest time that a frame waits for its batch to fill.
	DefaultFlushInterval = 250 * time.Millisecond

	// writeTimeout bounds the work on one batch: looking up the orgs of its charge
	// stations and writing it.
	writeTimeout = 10 * time.Second
	// warnEvery is the shortest time between two warnings about the same kind of loss.
	warnEvery = time.Minute
)

var (
	droppedFrames = promauto.NewCounter(prometheus.CounterOpts{
		Name: "maeve_message_log_dropped_total",
		Help: "OCPP frames that were not written to the message log because its buffer was full, their batch could not be written or the recorder had stopped.",
	})
	unresolvedFrames = promauto.NewCounter(prometheus.CounterOpts{
		Name: "maeve_message_log_unresolved_total",
		Help: "OCPP frames that were not written to the message log because the org of their charge station is not known or could not be looked up.",
	})
	invalidFrames = promauto.NewCounter(prometheus.CounterOpts{
		Name: "maeve_message_log_invalid_total",
		Help: "OCPP frames that were not written to the message log because the store would refuse their entry.",
	})
	writeErrors = promauto.NewCounter(prometheus.CounterOpts{
		Name: "maeve_message_log_write_errors_total",
		Help: "Batches of the message log that could not be written; each one drops its frames.",
	})
	batchSeconds = promauto.NewHistogram(prometheus.HistogramOpts{
		Name:    "maeve_message_log_batch_seconds",
		Help:    "How long it took to look up the orgs of a batch of the message log and to write it.",
		Buckets: prometheus.DefBuckets,
	})
)

// RecorderConfig says how a Recorder buffers and writes the frames.
type RecorderConfig struct {
	// Enabled says whether frames are recorded at all.
	Enabled bool
	// MaxPayloadBytes is the largest payload that is kept: of a larger one only its size
	// and its hash are. DefaultMaxPayloadBytes when not positive.
	MaxPayloadBytes int
	// BufferSize is how many frames can wait to be written; a frame that finds the buffer
	// full is dropped. DefaultBufferSize when not positive.
	BufferSize int
	// BatchSize is how many frames are written together at most. DefaultBatchSize when
	// not positive.
	BatchSize int
	// FlushInterval is the longest time that a frame waits for its batch to fill.
	// DefaultFlushInterval when not positive.
	FlushInterval time.Duration
}

// Recorder writes the OCPP frames that it observes to the message log, in the
// background: observing a frame only puts it in a buffer. The log is best effort. A frame
// is dropped, and counted, when the buffer is full, when the org of its charge station is
// not known, and when its batch cannot be written: nothing is tried again, so that the
// log never holds up the handling of OCPP messages.
type Recorder struct {
	cfg   RecorderConfig
	store store.MessageLogStore
	orgs  OrgResolver
	clock clock.Clock

	buffer chan *store.MessageLogEntry
	// stop is closed by Close; done is closed when the writer has returned.
	stop     chan struct{}
	stopOnce sync.Once
	done     chan struct{}
	// started says that Run was called or that Close took its place.
	started atomic.Bool
	// stopped says that Close was called: what is observed later is dropped.
	stopped atomic.Bool
	// disabled says that the store keeps no message log.
	disabled atomic.Bool
	// writeCtx is cancelled when Close gives up waiting, which ends the write under way.
	writeCtx    context.Context
	cancelWrite context.CancelFunc

	warnings warnLimiter
}

var _ tap.Observer = (*Recorder)(nil)

// NewRecorder returns a Recorder that writes to st the frames of the charge stations
// whose org orgs knows. It writes nothing before Run is called.
func NewRecorder(cfg RecorderConfig, st store.MessageLogStore, orgs OrgResolver, clk clock.Clock) *Recorder {
	if cfg.MaxPayloadBytes <= 0 {
		cfg.MaxPayloadBytes = DefaultMaxPayloadBytes
	}
	if cfg.BufferSize <= 0 {
		cfg.BufferSize = DefaultBufferSize
	}
	if cfg.BatchSize <= 0 {
		cfg.BatchSize = DefaultBatchSize
	}
	if cfg.FlushInterval <= 0 {
		cfg.FlushInterval = DefaultFlushInterval
	}
	writeCtx, cancelWrite := context.WithCancel(context.Background())
	return &Recorder{
		cfg:         cfg,
		store:       st,
		orgs:        orgs,
		clock:       clk,
		buffer:      make(chan *store.MessageLogEntry, cfg.BufferSize),
		stop:        make(chan struct{}),
		done:        make(chan struct{}),
		writeCtx:    writeCtx,
		cancelWrite: cancelWrite,
		warnings:    warnLimiter{clock: clk},
	}
}

// Config returns the settings of the recorder, with the defaults filled in.
func (r *Recorder) Config() RecorderConfig {
	return r.cfg
}

// Recording reports whether the frames that are observed now are recorded: the recorder
// is enabled and not closed, and its store keeps a message log.
func (r *Recorder) Recording() bool {
	return r.cfg.Enabled && !r.stopped.Load() && !r.disabled.Load()
}

// ObserveFrame puts the frame in the buffer of the recorder. It never blocks: a frame
// that finds the buffer full is dropped and counted.
//
// The entry is made here, on the path of the OCPP handling: the payload is copied, its
// secrets are replaced (Redact) and a payload over MaxPayloadBytes is replaced by its
// size and hash. Only the payloads of the few actions that can hold a secret are parsed.
func (r *Recorder) ObserveFrame(ctx context.Context, f tap.Frame) {
	if !r.cfg.Enabled || f.Message == nil || r.disabled.Load() {
		return
	}
	// a full buffer is seen before any work is done for the frame. A frame that passes
	// here while Close ends is the one loss that is not counted.
	if r.stopped.Load() || len(r.buffer) == cap(r.buffer) {
		droppedFrames.Inc()
		return
	}
	select {
	case r.buffer <- r.entryOf(ctx, f):
	default:
		droppedFrames.Inc()
	}
}

// entryOf returns the entry of a frame, without its org.
func (r *Recorder) entryOf(ctx context.Context, f tap.Frame) *store.MessageLogEntry {
	msg := f.Message
	entry := &store.MessageLogEntry{
		Timestamp:   f.At.UTC(),
		StationKey:  f.StationKey,
		OcppVersion: versionName(f.OcppVersion),
		Direction:   store.MessageDirection(f.Direction),
		MessageType: int(msg.MessageType),
		Action:      msg.Action,
		MessageId:   msg.MessageId,
	}

	var payload json.RawMessage
	switch msg.MessageType {
	case transport.MessageTypeCall:
		payload = msg.RequestPayload
	case transport.MessageTypeCallResult:
		// the request that the gateway attaches to the answer of a station is the
		// payload of the call, which has its own entry
		payload = msg.ResponsePayload
	case transport.MessageTypeCallError:
		code := string(msg.ErrorCode)
		entry.ErrorCode = &code
		if msg.ErrorDescription != "" {
			description := msg.ErrorDescription
			entry.ErrorDescription = &description
		}
	}
	entry.PayloadBytes = len(payload)
	entry.Payload, entry.Truncated = r.storedPayload(f.OcppVersion, msg, payload)

	if spanContext := trace.SpanContextFromContext(ctx); spanContext.HasTraceID() {
		traceId := spanContext.TraceID().String()
		entry.TraceId = &traceId
	}
	return entry
}

// storedPayload returns what is kept of the payload of a frame, and whether it was cut:
// the payload with its secrets replaced, or only its size and hash when it is larger than
// MaxPayloadBytes. What is returned is never the memory of the frame.
func (r *Recorder) storedPayload(version transport.OcppVersion, msg *transport.Message, payload json.RawMessage) (json.RawMessage, bool) {
	if len(payload) == 0 {
		return nil, false
	}
	stored, redacted := redact(version, msg.Action, msg.MessageType, payload)
	if len(stored) > r.cfg.MaxPayloadBytes {
		return truncatedPayload(stored), true
	}
	if !redacted {
		// the frame belongs to whoever handles or sent it
		stored = bytes.Clone(stored)
	}
	return stored, false
}

// truncatedPayload is what is kept of a payload that is too large: its size and its
// SHA-256, both of the payload after its secrets were replaced.
func truncatedPayload(payload []byte) json.RawMessage {
	sum := sha256.Sum256(payload)
	marker, _ := json.Marshal(struct {
		Truncated bool   `json:"_truncated"`
		Bytes     int    `json:"bytes"`
		Sha256    string `json:"sha256"`
	}{true, len(payload), hex.EncodeToString(sum[:])})
	return marker
}

// versionName is an OCPP version as the message log names it: "1.6" or "2.0.1".
func versionName(version transport.OcppVersion) string {
	switch version {
	case transport.OcppVersion16:
		return "1.6"
	case transport.OcppVersion201:
		return "2.0.1"
	default:
		return strings.TrimPrefix(string(version), "ocpp")
	}
}

// Run writes the frames of the buffer to the store, in batches: a batch is written when
// it holds BatchSize frames, and FlushInterval after its first frame at the latest. It
// returns when ctx is done or Close is called, after it has written what was buffered.
// Only the first call does anything.
func (r *Recorder) Run(ctx context.Context) {
	if !r.started.CompareAndSwap(false, true) {
		return
	}
	defer close(r.done)

	batch := make([]*store.MessageLogEntry, 0, r.cfg.BatchSize)
	var timer clock.Timer
	var flushAt <-chan time.Time
	stopTimer := func() {
		if timer != nil {
			timer.Stop()
			timer, flushAt = nil, nil
		}
	}
	defer stopTimer()

	for {
		select {
		case entry := <-r.buffer:
			batch = append(batch, entry)
			switch {
			case len(batch) >= r.cfg.BatchSize:
				stopTimer()
				r.write(batch)
				batch = batch[:0]
			case timer == nil:
				timer = r.clock.NewTimer(r.cfg.FlushInterval)
				flushAt = timer.C()
			}
		case <-flushAt:
			timer, flushAt = nil, nil
			r.write(batch)
			batch = batch[:0]
		case <-ctx.Done():
			r.drain(batch)
			return
		case <-r.stop:
			r.drain(batch)
			return
		}
	}
}

// Close stops the recorder: it writes what is buffered and returns when that is done, or
// with the error of ctx when ctx is done first; what is not written by then is dropped
// and counted. Frames that are observed after Close are dropped.
func (r *Recorder) Close(ctx context.Context) error {
	r.stopped.Store(true)
	r.stopOnce.Do(func() { close(r.stop) })
	if r.started.CompareAndSwap(false, true) {
		// Run was never called: what was observed is written here
		go func() {
			defer close(r.done)
			r.drain(nil)
		}()
	}
	select {
	case <-r.done:
		return nil
	case <-ctx.Done():
		// ends the write under way; the writer counts what it could not write
		r.cancelWrite()
		return ctx.Err()
	}
}

// drain writes the batch and what the buffer holds. After a write that failed, and once
// Close gave up waiting, the rest is dropped and counted instead: a store that is down
// is not waited for once for each batch.
func (r *Recorder) drain(batch []*store.MessageLogEntry) {
	ok := true
	flush := func() {
		if len(batch) == 0 {
			return
		}
		if ok {
			ok = r.write(batch)
		} else if !r.disabled.Load() {
			droppedFrames.Add(float64(len(batch)))
		}
		batch = batch[:0]
	}
	for {
		select {
		case entry := <-r.buffer:
			batch = append(batch, entry)
			if len(batch) >= r.cfg.BatchSize {
				flush()
			}
		default:
			flush()
			return
		}
	}
}

// write gives each entry of the batch the org of its charge station and writes the batch.
// It reports false when the batch could not be written. Entries without an org, and
// entries that the store would refuse (one of them would refuse the whole batch), are
// left out and counted.
func (r *Recorder) write(batch []*store.MessageLogEntry) bool {
	if len(batch) == 0 || r.disabled.Load() {
		return true
	}
	if r.writeCtx.Err() != nil {
		// Close gave up waiting
		droppedFrames.Add(float64(len(batch)))
		return false
	}
	ctx, cancel := context.WithTimeout(r.writeCtx, writeTimeout)
	defer cancel()
	start := r.clock.Now()
	defer func() { batchSeconds.Observe(r.clock.Since(start).Seconds()) }()

	type resolution struct {
		orgId string
		err   error
	}
	orgs := make(map[string]resolution)
	entries := make([]*store.MessageLogEntry, 0, len(batch))
	for _, entry := range batch {
		org, ok := orgs[entry.StationKey]
		if !ok {
			org.orgId, org.err = r.orgs.OrgIdForStationKey(ctx, entry.StationKey)
			orgs[entry.StationKey] = org
		}
		if org.err != nil {
			unresolvedFrames.Inc()
			r.warnings.warn("unresolved", "message log: dropped the frames of a charge station without a known org",
				"chargeStationId", entry.StationKey, "err", org.err)
			continue
		}
		entry.OrgId = org.orgId
		if err := store.CheckMessageLogEntry(entry); err != nil {
			invalidFrames.Inc()
			r.warnings.warn("invalid", "message log: dropped a frame that the store would refuse",
				"chargeStationId", entry.StationKey, "action", entry.Action, "err", err)
			continue
		}
		entries = append(entries, entry)
	}
	if len(entries) == 0 {
		return true
	}

	err := r.store.AppendMessageLog(ctx, entries)
	switch {
	case err == nil:
		return true
	case errors.Is(err, store.ErrNotImplemented):
		if r.disabled.CompareAndSwap(false, true) {
			slog.Warn("message log: the storage engine keeps no message log, the OCPP frames are not recorded")
		}
		return false
	default:
		writeErrors.Inc()
		droppedFrames.Add(float64(len(entries)))
		r.warnings.warn("write", "message log: dropped a batch of frames that could not be written",
			"frames", len(entries), "err", err)
		return false
	}
}

// warnLimiter logs the first warning of a kind and then at most one every warnEvery, with
// the number of warnings of the kind that were not logged since.
type warnLimiter struct {
	clock clock.PassiveClock

	mu         sync.Mutex
	last       map[string]time.Time
	suppressed map[string]int
}

func (l *warnLimiter) warn(kind, msg string, args ...any) {
	l.mu.Lock()
	now := l.clock.Now()
	if last, ok := l.last[kind]; ok && now.Sub(last) < warnEvery {
		l.suppressed[kind]++
		l.mu.Unlock()
		return
	}
	if l.last == nil {
		l.last, l.suppressed = make(map[string]time.Time), make(map[string]int)
	}
	suppressed := l.suppressed[kind]
	l.last[kind], l.suppressed[kind] = now, 0
	l.mu.Unlock()

	if suppressed > 0 {
		args = append(args, "not_logged_before", suppressed)
	}
	slog.Warn(msg, args...)
}
