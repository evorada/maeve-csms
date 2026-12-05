// SPDX-License-Identifier: Apache-2.0

package tap_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	clockTest "k8s.io/utils/clock/testing"

	"github.com/thoughtworks/maeve-csms/manager/transport"
	"github.com/thoughtworks/maeve-csms/manager/transport/tap"
)

var testNow = time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC)

type ctxKey struct{}

// recorder is an observer that writes what it sees to a shared list of steps.
type recorder struct {
	name   string
	steps  *[]string
	frames []tap.Frame
	ctxs   []context.Context
}

func (r *recorder) ObserveFrame(ctx context.Context, f tap.Frame) {
	*r.steps = append(*r.steps, r.name)
	r.frames = append(r.frames, f)
	r.ctxs = append(r.ctxs, ctx)
}

func TestWrapHandlerObservesBeforeTheHandlerRuns(t *testing.T) {
	var steps []string
	first, second := &recorder{name: "first", steps: &steps}, &recorder{name: "second", steps: &steps}
	clk := clockTest.NewFakePassiveClock(testNow)
	msg := &transport.Message{MessageType: transport.MessageTypeCall, Action: "Heartbeat", MessageId: "m1", RequestPayload: []byte(`{}`)}
	ctx := context.WithValue(context.Background(), ctxKey{}, "ctx")

	var handled []*transport.Message
	inner := transport.MessageHandlerFunc(func(gotCtx context.Context, chargeStationId string, message *transport.Message) {
		steps = append(steps, "handler")
		assert.Same(t, ctx, gotCtx)
		assert.Equal(t, "aaaa.CP001", chargeStationId)
		handled = append(handled, message)
		// the time of what the handler sends in answer is not earlier
		clk.SetTime(testNow.Add(time.Second))
	})

	handler := tap.WrapHandler(inner, transport.OcppVersion201, clk, first, nil, second)
	handler.Handle(ctx, "aaaa.CP001", msg)

	assert.Equal(t, []string{"first", "second", "handler"}, steps)
	require.Len(t, handled, 1)
	assert.Same(t, msg, handled[0])
	want := tap.Frame{At: testNow, Direction: tap.DirectionIn, OcppVersion: transport.OcppVersion201, StationKey: "aaaa.CP001", Message: msg}
	for _, observer := range []*recorder{first, second} {
		require.Len(t, observer.frames, 1, observer.name)
		assert.Equal(t, want, observer.frames[0], observer.name)
		assert.Same(t, msg, observer.frames[0].Message, observer.name)
		assert.Same(t, ctx, observer.ctxs[0], observer.name)
	}
}

func TestWrapEmitterObservesOnlyWhatWasSent(t *testing.T) {
	var steps []string
	first, second := &recorder{name: "first", steps: &steps}, &recorder{name: "second", steps: &steps}
	clk := clockTest.NewFakePassiveClock(testNow)
	msg := &transport.Message{MessageType: transport.MessageTypeCallResult, Action: "Heartbeat", MessageId: "m1", ResponsePayload: []byte(`{}`)}
	ctx := context.WithValue(context.Background(), ctxKey{}, "ctx")

	var emitErr error
	inner := transport.EmitterFunc(func(gotCtx context.Context, ocppVersion transport.OcppVersion, chargeStationId string, message *transport.Message) error {
		steps = append(steps, "emit")
		assert.Same(t, ctx, gotCtx)
		assert.Equal(t, transport.OcppVersion16, ocppVersion)
		assert.Equal(t, "CP001", chargeStationId)
		assert.Same(t, msg, message)
		// the frame is timed when it is given to the emitter, not when it has left
		clk.SetTime(testNow.Add(time.Second))
		return emitErr
	})
	emitter := tap.WrapEmitter(inner, clk, first, second)

	t.Run("a frame that was not sent is not observed", func(t *testing.T) {
		emitErr = errors.New("broker down")
		err := emitter.Emit(ctx, transport.OcppVersion16, "CP001", msg)
		assert.ErrorIs(t, err, emitErr)
		assert.Equal(t, []string{"emit"}, steps)
		assert.Empty(t, first.frames)
		assert.Empty(t, second.frames)
	})

	t.Run("a frame that was sent is observed by all, after it was sent", func(t *testing.T) {
		steps, emitErr = nil, nil
		clk.SetTime(testNow)
		require.NoError(t, emitter.Emit(ctx, transport.OcppVersion16, "CP001", msg))
		assert.Equal(t, []string{"emit", "first", "second"}, steps)
		want := tap.Frame{At: testNow, Direction: tap.DirectionOut, OcppVersion: transport.OcppVersion16, StationKey: "CP001", Message: msg}
		for _, observer := range []*recorder{first, second} {
			require.Len(t, observer.frames, 1, observer.name)
			assert.Equal(t, want, observer.frames[0], observer.name)
			assert.Same(t, ctx, observer.ctxs[0], observer.name)
		}
	})
}

func TestWithoutObserversNothingIsWrapped(t *testing.T) {
	clk := clockTest.NewFakePassiveClock(testNow)
	inner := &countingEmitter{}
	assert.Same(t, transport.Emitter(inner), tap.WrapEmitter(inner, clk))
	assert.Same(t, transport.Emitter(inner), tap.WrapEmitter(inner, clk, nil, nil))

	handler := &countingHandler{}
	assert.Same(t, transport.MessageHandler(handler), tap.WrapHandler(handler, transport.OcppVersion16, clk))
	assert.Same(t, transport.MessageHandler(handler), tap.WrapHandler(handler, transport.OcppVersion16, clk, nil))
}

func TestUnwrap(t *testing.T) {
	clk := clockTest.NewFakePassiveClock(testNow)
	var steps []string
	observer := &recorder{name: "observer", steps: &steps}

	inner := &countingEmitter{}
	emitter := tap.WrapEmitter(inner, clk, observer)
	assert.NotSame(t, transport.Emitter(inner), emitter)
	assert.Same(t, transport.Emitter(inner), tap.UnwrapEmitter(emitter))
	assert.Same(t, transport.Emitter(inner), tap.UnwrapEmitter(inner), "an emitter that is not wrapped is itself")
	assert.Same(t, transport.Emitter(inner), emitter.(*tap.Emitter).Unwrap())

	handler := &countingHandler{}
	wrapped := tap.WrapHandler(handler, transport.OcppVersion16, clk, observer)
	assert.NotSame(t, transport.MessageHandler(handler), wrapped)
	assert.Same(t, transport.MessageHandler(handler), tap.UnwrapHandler(wrapped))
	assert.Same(t, transport.MessageHandler(handler), tap.UnwrapHandler(handler), "a handler that is not wrapped is itself")
	assert.Same(t, transport.MessageHandler(handler), wrapped.(*tap.Handler).Unwrap())
}

func TestAFrameWithoutAMessageIsNotObserved(t *testing.T) {
	clk := clockTest.NewFakePassiveClock(testNow)
	var steps []string
	observer := &recorder{name: "observer", steps: &steps}

	inner := &countingEmitter{}
	require.NoError(t, tap.WrapEmitter(inner, clk, observer).Emit(context.Background(), transport.OcppVersion16, "CP001", nil))
	assert.Equal(t, 1, inner.calls)

	handler := &countingHandler{}
	tap.WrapHandler(handler, transport.OcppVersion16, clk, observer).Handle(context.Background(), "CP001", nil)
	assert.Equal(t, 1, handler.calls)

	assert.Empty(t, observer.frames)
}

func TestObserverFunc(t *testing.T) {
	var got []tap.Frame
	var observer tap.Observer = tap.ObserverFunc(func(_ context.Context, f tap.Frame) { got = append(got, f) })
	observer.ObserveFrame(context.Background(), tap.Frame{StationKey: "CP001"})
	assert.Equal(t, []tap.Frame{{StationKey: "CP001"}}, got)
}

type countingEmitter struct{ calls int }

func (e *countingEmitter) Emit(context.Context, transport.OcppVersion, string, *transport.Message) error {
	e.calls++
	return nil
}

type countingHandler struct{ calls int }

func (h *countingHandler) Handle(context.Context, string, *transport.Message) {
	h.calls++
}
