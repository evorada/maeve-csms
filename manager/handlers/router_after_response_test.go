// SPDX-License-Identifier: Apache-2.0

package handlers_test

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/thoughtworks/maeve-csms/manager/handlers"
	"github.com/thoughtworks/maeve-csms/manager/ocpp"
	"github.com/thoughtworks/maeve-csms/manager/ocpp/ocpp201"
	"github.com/thoughtworks/maeve-csms/manager/schemas"
	"github.com/thoughtworks/maeve-csms/manager/transport"
)

// orderedEmitter records every message in the order in which it was sent. It fails the
// sends of the message types in fail.
type orderedEmitter struct {
	sent []*transport.Message
	fail map[transport.MessageType]error
}

func (e *orderedEmitter) Emit(_ context.Context, _ transport.OcppVersion, _ string, msg *transport.Message) error {
	if err := e.fail[msg.MessageType]; err != nil {
		return err
	}
	e.sent = append(e.sent, msg)
	return nil
}

// followUpHandler answers a Heartbeat and, once the answer is sent, sends a call of its
// own to the charge station.
type followUpHandler struct {
	emitter transport.Emitter
	err     error // what HandleCall fails with
	panics  bool  // AfterResponse panics

	calls       int
	stationId   string
	request     ocpp.Request
	response    ocpp.Response
	ctxErr      error
	ctxValue    any
	sentBefore  int
	handlerDone bool
}

type ctxKey struct{}

func (h *followUpHandler) HandleCall(_ context.Context, _ string, _ ocpp.Request) (ocpp.Response, error) {
	h.handlerDone = true
	if h.err != nil {
		return nil, h.err
	}
	return &ocpp201.HeartbeatResponseJson{CurrentTime: "2026-12-11T10:00:00Z"}, nil
}

func (h *followUpHandler) AfterResponse(ctx context.Context, chargeStationId string, request ocpp.Request, response ocpp.Response) {
	h.calls++
	h.stationId = chargeStationId
	h.request = request
	h.response = response
	h.ctxErr = ctx.Err()
	h.ctxValue = ctx.Value(ctxKey{})
	if emitter, ok := h.emitter.(*orderedEmitter); ok {
		h.sentBefore = len(emitter.sent)
	}
	if h.panics {
		panic("after response")
	}
	_ = h.emitter.Emit(ctx, transport.OcppVersion201, chargeStationId, &transport.Message{
		MessageType:    transport.MessageTypeCall,
		Action:         "FollowUp",
		MessageId:      "follow-up-1",
		RequestPayload: []byte(`{}`),
	})
}

func followUpRouter(emitter transport.Emitter, handler handlers.CallHandler) handlers.Router {
	return handlers.Router{
		Emitter:     emitter,
		SchemaFS:    schemas.OcppSchemas,
		OcppVersion: transport.OcppVersion201,
		CallRoutes: map[string]handlers.CallRoute{
			"Heartbeat": {
				NewRequest:     func() ocpp.Request { return new(ocpp201.HeartbeatRequestJson) },
				RequestSchema:  "ocpp201/HeartbeatRequest.json",
				ResponseSchema: "ocpp201/HeartbeatResponse.json",
				Handler:        handler,
			},
		},
	}
}

func heartbeatCall() *transport.Message {
	return &transport.Message{
		Action:         "Heartbeat",
		MessageType:    transport.MessageTypeCall,
		MessageId:      "hb-1",
		RequestPayload: []byte("{}"),
	}
}

func TestRouterCallsAfterResponseOnceTheCallResultIsSent(t *testing.T) {
	emitter := &orderedEmitter{}
	handler := &followUpHandler{emitter: emitter}
	router := followUpRouter(emitter, handler)

	// the handling of the call ends, and with it its ctx, as a listener with a deadline
	// would end it
	ctx, cancel := context.WithCancel(context.WithValue(context.Background(), ctxKey{}, "trace"))
	cancel()
	router.Handle(ctx, "cs001", heartbeatCall())

	require.Equal(t, 1, handler.calls)
	assert.Equal(t, "cs001", handler.stationId)
	assert.IsType(t, &ocpp201.HeartbeatRequestJson{}, handler.request)
	require.IsType(t, &ocpp201.HeartbeatResponseJson{}, handler.response)
	assert.Equal(t, "2026-12-11T10:00:00Z", handler.response.(*ocpp201.HeartbeatResponseJson).CurrentTime,
		"the hook gets the response that the handler returned")
	assert.Equal(t, 1, handler.sentBefore, "the CallResult was sent before the hook ran")
	assert.NoError(t, handler.ctxErr, "the ctx of the hook is not cancelled with the call")
	assert.Equal(t, "trace", handler.ctxValue, "the ctx of the hook keeps the values of the call")

	// the charge station sees the CallResult first, then the call of the hook
	require.Len(t, emitter.sent, 2)
	assert.Equal(t, transport.MessageTypeCallResult, emitter.sent[0].MessageType)
	assert.Equal(t, "Heartbeat", emitter.sent[0].Action)
	assert.Equal(t, "hb-1", emitter.sent[0].MessageId)
	assert.Equal(t, transport.MessageTypeCall, emitter.sent[1].MessageType)
	assert.Equal(t, "FollowUp", emitter.sent[1].Action)
}

func TestRouterDoesNotCallAfterResponseWhenTheHandlerFails(t *testing.T) {
	emitter := &orderedEmitter{}
	handler := &followUpHandler{emitter: emitter, err: errors.New("handler error")}
	router := followUpRouter(emitter, handler)

	router.Handle(context.Background(), "cs001", heartbeatCall())

	assert.True(t, handler.handlerDone)
	assert.Zero(t, handler.calls)
	// the charge station gets the CallError and nothing else
	require.Len(t, emitter.sent, 1)
	assert.Equal(t, transport.MessageTypeCallError, emitter.sent[0].MessageType)
}

func TestRouterDoesNotCallAfterResponseWhenTheCallResultCannotBeSent(t *testing.T) {
	emitter := &orderedEmitter{fail: map[transport.MessageType]error{
		transport.MessageTypeCallResult: errors.New("transport is down"),
	}}
	handler := &followUpHandler{emitter: emitter}
	router := followUpRouter(emitter, handler)

	router.Handle(context.Background(), "cs001", heartbeatCall())

	assert.True(t, handler.handlerDone)
	assert.Zero(t, handler.calls, "nothing follows a response that was not sent")
	// only the CallError that reports the failure went out
	require.Len(t, emitter.sent, 1)
	assert.Equal(t, transport.MessageTypeCallError, emitter.sent[0].MessageType)
}

func TestRouterDoesNotCallAfterResponseWhenTheRequestIsRefused(t *testing.T) {
	emitter := &orderedEmitter{}
	handler := &followUpHandler{emitter: emitter}
	router := followUpRouter(emitter, handler)
	msg := heartbeatCall()
	msg.RequestPayload = []byte(`{"unexpected":true}`)

	router.Handle(context.Background(), "cs001", msg)

	assert.False(t, handler.handlerDone)
	assert.Zero(t, handler.calls)
	require.Len(t, emitter.sent, 1)
	assert.Equal(t, transport.MessageTypeCallError, emitter.sent[0].MessageType)
}

// A handler that panics after its response does not take the routing down with it: the
// charge station has its answer and gets no CallError on top of it.
func TestRouterSurvivesAPanicAfterTheResponse(t *testing.T) {
	emitter := &orderedEmitter{}
	handler := &followUpHandler{emitter: emitter, panics: true}
	router := followUpRouter(emitter, handler)

	require.NotPanics(t, func() { router.Handle(context.Background(), "cs001", heartbeatCall()) })

	assert.Equal(t, 1, handler.calls)
	require.Len(t, emitter.sent, 1)
	assert.Equal(t, transport.MessageTypeCallResult, emitter.sent[0].MessageType)
}

// A handler without the hook is routed as before.
func TestRouterNeedsNoAfterResponse(t *testing.T) {
	emitter := &orderedEmitter{}
	router := followUpRouter(emitter, handlers.CallHandlerFunc(func(context.Context, string, ocpp.Request) (ocpp.Response, error) {
		return &ocpp201.HeartbeatResponseJson{CurrentTime: "2026-12-11T10:00:00Z"}, nil
	}))

	router.Handle(context.Background(), "cs001", heartbeatCall())

	require.Len(t, emitter.sent, 1)
	assert.Equal(t, transport.MessageTypeCallResult, emitter.sent[0].MessageType)
}
