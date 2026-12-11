// SPDX-License-Identifier: Apache-2.0

// Package tap lets observers see every OCPP frame that the manager receives from a charge
// station or sends to one, whatever the transport: it wraps the one emitter and the
// handlers of the listeners.
package tap

import (
	"context"
	"time"

	"k8s.io/utils/clock"

	"github.com/thoughtworks/maeve-csms/manager/transport"
)

// Direction is relative to the CSMS.
type Direction string

const (
	DirectionIn  Direction = "in"  // charge station -> CSMS
	DirectionOut Direction = "out" // CSMS -> charge station
)

// Frame is one OCPP frame as the manager saw it.
type Frame struct {
	// At is when the manager saw the frame: when its handler was called for a frame of a
	// charge station, when it was given to the emitter for a frame to one. A reply is
	// therefore never earlier than its call.
	At          time.Time
	Direction   Direction
	OcppVersion transport.OcppVersion
	StationKey  string
	// Message is the frame itself. It is shared with whoever handles or sent the frame:
	// an observer must not change it, and copies what it keeps after it returned.
	Message *transport.Message
}

// Observer sees the frames. ObserveFrame is called on the path of the OCPP handling: it
// must return quickly and must not block (enqueue only).
type Observer interface {
	ObserveFrame(ctx context.Context, f Frame)
}

// ObserverFunc lets a function be an Observer.
type ObserverFunc func(ctx context.Context, f Frame)

func (o ObserverFunc) ObserveFrame(ctx context.Context, f Frame) {
	o(ctx, f)
}

// Emitter is the emitter that WrapEmitter returns.
type Emitter struct {
	inner     transport.Emitter
	clock     clock.PassiveClock
	observers []Observer
}

// WrapEmitter returns an emitter that sends with inner and shows every frame that inner
// sent to the observers, in their order: a frame whose Emit failed is not shown. Nil
// observers are left out; without an observer inner itself is returned.
func WrapEmitter(inner transport.Emitter, clk clock.PassiveClock, observers ...Observer) transport.Emitter {
	observers = withoutNil(observers)
	if len(observers) == 0 {
		return inner
	}
	return &Emitter{inner: inner, clock: clk, observers: observers}
}

func (e *Emitter) Emit(ctx context.Context, ocppVersion transport.OcppVersion, chargeStationId string, message *transport.Message) error {
	// before the frame leaves: the answer to it cannot be seen earlier
	at := e.clock.Now()
	if err := e.inner.Emit(ctx, ocppVersion, chargeStationId, message); err != nil {
		return err
	}
	if message == nil {
		return nil
	}
	frame := Frame{At: at, Direction: DirectionOut, OcppVersion: ocppVersion, StationKey: chargeStationId, Message: message}
	for _, observer := range e.observers {
		observer.ObserveFrame(ctx, frame)
	}
	return nil
}

// Unwrap returns the emitter that sends the frames.
func (e *Emitter) Unwrap() transport.Emitter {
	return e.inner
}

// Handler is the handler that WrapHandler returns.
type Handler struct {
	inner     transport.MessageHandler
	version   transport.OcppVersion
	clock     clock.PassiveClock
	observers []Observer
}

// WrapHandler returns a handler of the frames of the charge stations of one OCPP version
// that shows every frame to the observers, in their order, and then hands it to inner:
// what inner sends in answer is seen after the frame that it answers. Nil observers are
// left out; without an observer inner itself is returned.
func WrapHandler(inner transport.MessageHandler, version transport.OcppVersion, clk clock.PassiveClock, observers ...Observer) transport.MessageHandler {
	observers = withoutNil(observers)
	if len(observers) == 0 {
		return inner
	}
	return &Handler{inner: inner, version: version, clock: clk, observers: observers}
}

func (h *Handler) Handle(ctx context.Context, chargeStationId string, message *transport.Message) {
	if message != nil {
		frame := Frame{At: h.clock.Now(), Direction: DirectionIn, OcppVersion: h.version, StationKey: chargeStationId, Message: message}
		for _, observer := range h.observers {
			observer.ObserveFrame(ctx, frame)
		}
	}
	h.inner.Handle(ctx, chargeStationId, message)
}

// Unwrap returns the handler that handles the frames.
func (h *Handler) Unwrap() transport.MessageHandler {
	return h.inner
}

// UnwrapEmitter returns the emitter that WrapEmitter wrapped, and e itself when it is not
// one that WrapEmitter returned.
func UnwrapEmitter(e transport.Emitter) transport.Emitter {
	if wrapped, ok := e.(*Emitter); ok {
		return wrapped.inner
	}
	return e
}

// UnwrapHandler returns the handler that WrapHandler wrapped, and h itself when it is not
// one that WrapHandler returned.
func UnwrapHandler(h transport.MessageHandler) transport.MessageHandler {
	if wrapped, ok := h.(*Handler); ok {
		return wrapped.inner
	}
	return h
}

// withoutNil returns the observers that are not nil.
func withoutNil(observers []Observer) []Observer {
	out := make([]Observer, 0, len(observers))
	for _, observer := range observers {
		if observer != nil {
			out = append(out, observer)
		}
	}
	return out
}
