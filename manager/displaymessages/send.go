// SPDX-License-Identifier: Apache-2.0

// Package displaymessages sets display messages on OCPP 2.0.1 charge stations through the
// command queue.
package displaymessages

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/thoughtworks/maeve-csms/manager/ocpp/ocpp201"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"golang.org/x/exp/slog"
)

// Action is the OCPP 2.0.1 action that sets a display message.
const Action = "SetDisplayMessage"

// Queue queues commands for the charge stations (commands.Service).
type Queue interface {
	Enqueue(ctx context.Context, cmd *store.Command) (*store.Command, error)
}

// Send sets msg on the charge station of cmd (an OCPP 2.0.1 charge station) through the
// command queue and returns the queued command. The caller gives the org, the charge
// station and the actor of cmd; Send makes it the SetDisplayMessage of msg, with a new id
// when it has none. A message with id 0 gets the next free id of the charge station
// (NextDisplayMessageId). msg is stored as pending with the command (source csms) before
// the command is queued, replacing a stored message with its id: the result of the command
// makes it accepted or rejected. When the command cannot be queued the stored message is
// put back as it was (or removed) and the error of the queue is returned.
//
// shortcut: two messages without an id sent to a charge station at the same moment can get
// the same id (the later one replaces the earlier); give the store an insert that fails on
// a taken id if callers do that.
func Send(ctx context.Context, st store.DisplayMessageStore, queue Queue, cmd *store.Command, msg *store.DisplayMessage) (*store.Command, error) {
	if msg.Id == 0 {
		id, err := st.NextDisplayMessageId(ctx, cmd.StationKey)
		if err != nil {
			return nil, fmt.Errorf("choosing the id of a display message: %w", err)
		}
		msg.Id = id
	}
	info, err := messageInfo(msg)
	if err != nil {
		return nil, err
	}
	payload, err := json.Marshal(&ocpp201.SetDisplayMessageRequestJson{Message: info})
	if err != nil {
		return nil, fmt.Errorf("building a SetDisplayMessage: %w", err)
	}
	if cmd.Id == "" {
		cmd.Id = uuid.Must(uuid.NewV7()).String()
	}
	cmd.Action, cmd.Payload = Action, payload

	before, err := st.GetDisplayMessage(ctx, cmd.StationKey, msg.Id)
	if err != nil {
		return nil, fmt.Errorf("looking up display message %d: %w", msg.Id, err)
	}
	msg.ChargeStationId = cmd.StationKey
	msg.SyncStatus, msg.SyncError, msg.Source = store.DisplayMessagePending, nil, store.DisplayMessageSourceCsms
	msg.CommandId, msg.MissingOnStation = &cmd.Id, false
	if err := st.SetDisplayMessage(ctx, msg); err != nil {
		return nil, fmt.Errorf("storing display message %d: %w", msg.Id, err)
	}
	queued, err := queue.Enqueue(ctx, cmd)
	if err != nil {
		putBack(context.WithoutCancel(ctx), st, cmd.StationKey, msg.Id, before)
		return nil, err
	}
	return queued, nil
}

// putBack stores the message as it was before a SetDisplayMessage that was not queued
// (nil: removes it). A message that cannot be put back stays pending: it is logged.
func putBack(ctx context.Context, st store.DisplayMessageStore, stationKey string, id int, before *store.DisplayMessage) {
	var err error
	if before != nil {
		err = st.SetDisplayMessage(ctx, before)
	} else {
		err = st.DeleteDisplayMessage(ctx, stationKey, id)
	}
	if err != nil {
		slog.Error("putting back a display message whose command was not queued", "chargeStationId", stationKey, "messageId", id,
			"err", err)
	}
}

// messageInfo is the display message as OCPP 2.0.1 sends it: the start and the end in RFC
// 3339, to the second.
func messageInfo(msg *store.DisplayMessage) (ocpp201.MessageInfoType, error) {
	info := ocpp201.MessageInfoType{
		Id:            msg.Id,
		Priority:      ocpp201.MessagePriorityEnumType(msg.Priority),
		StartDateTime: optionalDateTime(msg.StartDateTime),
		EndDateTime:   optionalDateTime(msg.EndDateTime),
		TransactionId: msg.TransactionId,
		Message: ocpp201.MessageContentType{
			Content:  msg.Message.Content,
			Format:   ocpp201.MessageFormatEnumType(msg.Message.Format),
			Language: msg.Message.Language,
		},
	}
	if msg.State != nil {
		state := ocpp201.MessageStateEnumType(*msg.State)
		info.State = &state
	}
	if len(msg.Display) > 0 {
		info.Display = new(ocpp201.ComponentType)
		if err := json.Unmarshal(msg.Display, info.Display); err != nil {
			return info, fmt.Errorf("the display of message %d is not a component: %w", msg.Id, err)
		}
	}
	return info, nil
}

func optionalDateTime(t *time.Time) *string {
	if t == nil {
		return nil
	}
	formatted := t.Format(time.RFC3339)
	return &formatted
}
