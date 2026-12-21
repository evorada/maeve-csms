// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"

	"github.com/go-chi/render"
	"github.com/google/uuid"
	"github.com/thoughtworks/maeve-csms/manager/displaymessages"
	"github.com/thoughtworks/maeve-csms/manager/ocpp/ocpp201"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/tenancy"
	"github.com/thoughtworks/maeve-csms/manager/transport"
	"golang.org/x/exp/slog"
)

// errDisplayMessagesNotKept answers an operation on the display messages of a charge
// station on a manager whose storage engine cannot do it.
var errDisplayMessagesNotKept = &ErrResponse{
	HTTPStatusCode: http.StatusNotImplemented,
	StatusText:     http.StatusText(http.StatusNotImplemented),
	ErrorText:      "the storage engine of the manager does not keep the display messages of a charge station this way",
}

// SetDisplayMessage queues a SetDisplayMessage command for an OCPP 2.0.1 charge station
// (displaymessages.Send): the message is stored as pending with the command until the
// charge station answers, and a message without an id gets the next free id of the
// charge station.
func (s *Server) SetDisplayMessage(w http.ResponseWriter, r *http.Request, csId string) {
	req := new(SetDisplayMessageRequest)
	if err := render.Bind(r, req); err != nil {
		_ = render.Render(w, r, ErrInvalidRequest(err))
		return
	}
	if !s.displayMessageQueue(w, r, csId) {
		return
	}
	msg, err := storeDisplayMessage(csId, req.Message)
	if err != nil {
		renderInternalError(w, r, "building a display message", err)
		return
	}
	cmd := s.commandFor(w, r, csId, tenancy.PermStationWrite)
	if cmd == nil {
		return
	}
	queued, err := displaymessages.Send(r.Context(), s.store, s.commands, cmd, msg)
	switch {
	case errors.Is(err, store.ErrNotImplemented):
		_ = render.Render(w, r, errDisplayMessagesNotKept)
		return
	case err != nil:
		renderEnqueueError(w, r, err)
		return
	}
	id, ok := commandUUID(w, r, queued)
	if !ok {
		return
	}
	setCommandLocation(w, queued)
	render.Status(r, http.StatusAccepted)
	render.JSON(w, r, SetDisplayMessageResponse{MessageId: msg.Id, CommandId: id})
}

// storeDisplayMessage is the message of a request as the manager stores it.
func storeDisplayMessage(csId string, in DisplayMessage) (*store.DisplayMessage, error) {
	msg := &store.DisplayMessage{
		ChargeStationId: csId,
		Priority:        store.MessagePriority(in.Priority),
		StartDateTime:   in.StartDateTime,
		EndDateTime:     in.EndDateTime,
		TransactionId:   in.TransactionId,
		Message: store.MessageContent{
			Content:  in.Message.Content,
			Format:   store.MessageFormat(in.Message.Format),
			Language: in.Message.Language,
		},
	}
	if in.Id != nil {
		msg.Id = *in.Id
	}
	if in.State != nil {
		state := store.MessageState(*in.State)
		msg.State = &state
	}
	if in.Display != nil {
		display, err := json.Marshal(ocppComponent(*in.Display))
		if err != nil {
			return nil, err
		}
		msg.Display = display
	}
	return msg, nil
}

// GetDisplayMessages answers the display messages that the manager knows of an OCPP 2.0.1
// charge station (200). With refresh the charge station is also asked for its messages
// with the same filters: a GetDisplayMessages command is queued and answered with the
// messages (202), and the NotifyDisplayMessages of the charge station update them.
// Refreshing sends a command, so it needs the permission of the commands as well.
func (s *Server) GetDisplayMessages(w http.ResponseWriter, r *http.Request, csId string, params GetDisplayMessagesParams) {
	if !s.displayMessageStation(w, r, csId) {
		return
	}
	var state *store.MessageState
	var priority *store.MessagePriority
	payload := &ocpp201.GetDisplayMessagesRequestJson{}
	if params.State != nil {
		st := store.MessageState(*params.State)
		state = &st
		ocppState := ocpp201.MessageStateEnumType(*params.State)
		payload.State = &ocppState
	}
	if params.Priority != nil {
		p := store.MessagePriority(*params.Priority)
		priority = &p
		ocppPriority := ocpp201.MessagePriorityEnumType(*params.Priority)
		payload.Priority = &ocppPriority
	}

	var queued *store.Command
	if params.Refresh != nil && *params.Refresh {
		if _, ok := s.versionQueue(w, r, csId, displayMessagesNeedQueue); !ok {
			return
		}
		if queued = s.enqueueFor(w, r, csId, "GetDisplayMessages", payload); queued == nil {
			return
		}
	}

	messages, err := s.store.ListDisplayMessages(r.Context(), csId, state, priority)
	if err != nil {
		renderInternalError(w, r, "listing the display messages of a charge station", err)
		return
	}
	resp := DisplayMessagesResponse{Messages: make([]StationDisplayMessage, 0, len(messages))}
	for _, m := range messages {
		resp.Messages = append(resp.Messages, apiDisplayMessage(m))
	}
	code := http.StatusOK
	if queued != nil {
		id, ok := commandUUID(w, r, queued)
		if !ok {
			return
		}
		resp.CommandId, resp.RequestId = &id, queued.RequestId
		setCommandLocation(w, queued)
		code = http.StatusAccepted
	}
	render.Status(r, code)
	render.JSON(w, r, resp)
}

// apiDisplayMessage is the display message as the API shows it.
func apiDisplayMessage(m *store.DisplayMessage) StationDisplayMessage {
	n := m.Normalized()
	out := StationDisplayMessage{
		Id:            m.Id,
		Priority:      MessagePriorityEnum(m.Priority),
		StartDateTime: m.StartDateTime,
		EndDateTime:   m.EndDateTime,
		TransactionId: m.TransactionId,
		Message: MessageContent{
			Content:  m.Message.Content,
			Format:   MessageFormatEnum(m.Message.Format),
			Language: m.Message.Language,
		},
		SyncStatus:       StationDisplayMessageSyncStatus(n.SyncStatus),
		SyncError:        m.SyncError,
		Source:           StationDisplayMessageSource(n.Source),
		MissingOnStation: m.MissingOnStation,
	}
	if m.State != nil {
		state := MessageStateEnum(*m.State)
		out.State = &state
	}
	if len(m.Display) > 0 {
		out.Display = new(DeviceModelComponent)
		if err := json.Unmarshal(m.Display, out.Display); err != nil {
			slog.Warn("the display of a display message is not a component", "chargeStationId", m.ChargeStationId,
				"messageId", m.Id, "err", err)
			out.Display = nil
		}
	}
	if m.CommandId != nil {
		if id, err := uuid.Parse(*m.CommandId); err == nil {
			out.CommandId = &id
		}
	}
	return out
}

// ClearDisplayMessage queues a ClearDisplayMessage command for a display message of an
// OCPP 2.0.1 charge station that the manager knows, which is clearing until the charge
// station answers (or as it was when the command cannot be queued).
func (s *Server) ClearDisplayMessage(w http.ResponseWriter, r *http.Request, csId string, messageId int) {
	if !s.displayMessageQueue(w, r, csId) {
		return
	}
	msg, err := s.store.GetDisplayMessage(r.Context(), csId, messageId)
	if err != nil {
		renderInternalError(w, r, "looking up a display message", err)
		return
	}
	if msg == nil {
		_ = render.Render(w, r, ErrNotFound)
		return
	}
	cmd := s.newCommand(w, r, csId, tenancy.PermStationWrite, "ClearDisplayMessage",
		&ocpp201.ClearDisplayMessageRequestJson{Id: messageId})
	if cmd == nil {
		return
	}
	cmd.Id = uuid.Must(uuid.NewV7()).String()
	status, commandId := msg.SyncStatus, msg.CommandId
	msg.SyncStatus, msg.CommandId = store.DisplayMessageClearing, &cmd.Id
	if err := s.store.SetDisplayMessage(r.Context(), msg); err != nil {
		renderInternalError(w, r, "marking a display message as clearing", err)
		return
	}
	queued, err := s.commands.Enqueue(r.Context(), cmd)
	if err != nil {
		msg.SyncStatus, msg.CommandId = status, commandId
		if err := s.store.SetDisplayMessage(context.WithoutCancel(r.Context()), msg); err != nil {
			slog.Error("restoring a display message whose clearing was not queued", "chargeStationId", csId,
				"messageId", messageId, "err", err)
		}
		renderEnqueueError(w, r, err)
		return
	}
	id, ok := commandUUID(w, r, queued)
	if !ok {
		return
	}
	setCommandLocation(w, queued)
	render.Status(r, http.StatusAccepted)
	render.JSON(w, r, DisplayMessageCommandResponse{CommandId: id})
}

// displayMessagesNeedQueue says why a charge station is not sent display messages (409).
const displayMessagesNeedQueue = "only an OCPP 2.0.1 charge station that booted is sent display messages"

// displayMessageStation reports whether the charge station is one whose display messages
// the manager keeps. When it is not, the request is answered: 404 for an unknown charge
// station, 400 for one that booted as OCPP 1.6, which has none.
func (s *Server) displayMessageStation(w http.ResponseWriter, r *http.Request, csId string) bool {
	auth, err := s.store.LookupChargeStationAuth(r.Context(), csId)
	if err != nil {
		renderInternalError(w, r, "looking up a charge station", err)
		return false
	}
	if auth == nil {
		_ = render.Render(w, r, ErrNotFound)
		return false
	}
	version, err := s.bootedVersion(r.Context(), csId)
	if err != nil {
		renderInternalError(w, r, "finding out the OCPP version of a charge station", err)
		return false
	}
	if version == transport.OcppVersion16 {
		_ = render.Render(w, r, ErrInvalidRequest(errors.New(errorStationVersionUnsupported+
			": display messages are only for OCPP 2.0.1 charge stations")))
		return false
	}
	return true
}

// displayMessageQueue reports whether the charge station is sent display messages through
// the command queue: an OCPP 2.0.1 charge station that booted. Any other charge station is
// answered (displayMessageStation; 409 for one that never booted or when the manager keeps
// no commands).
func (s *Server) displayMessageQueue(w http.ResponseWriter, r *http.Request, csId string) bool {
	if !s.displayMessageStation(w, r, csId) {
		return false
	}
	_, ok := s.versionQueue(w, r, csId, displayMessagesNeedQueue)
	return ok
}

// Render implementations

func (s SetDisplayMessageRequest) Bind(r *http.Request) error {
	return nil
}
