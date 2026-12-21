// SPDX-License-Identifier: Apache-2.0

package store

import (
	"context"
	"encoding/json"
	"time"
)

// MessagePriority represents the priority of a display message
type MessagePriority string

const (
	MessagePriorityNormalCycle MessagePriority = "NormalCycle"
	MessagePriorityInFront     MessagePriority = "InFront"
	MessagePriorityAlwaysFront MessagePriority = "AlwaysFront"
)

// MessageState represents the charging state when a message should be displayed
type MessageState string

const (
	MessageStateCharging    MessageState = "Charging"
	MessageStateFaulted     MessageState = "Faulted"
	MessageStateIdle        MessageState = "Idle"
	MessageStateUnavailable MessageState = "Unavailable"
)

// MessageFormat represents the content format of a message
type MessageFormat string

const (
	MessageFormatASCII MessageFormat = "ASCII"
	MessageFormatHTML  MessageFormat = "HTML"
	MessageFormatURI   MessageFormat = "URI"
	MessageFormatUTF8  MessageFormat = "UTF8"
)

// MessageContent represents the content of a display message
type MessageContent struct {
	Content  string        `json:"content"`
	Language *string       `json:"language,omitempty"`
	Format   MessageFormat `json:"format"`
}

// The sync status of a display message: what the charge station did with it.
const (
	// DisplayMessagePending is a message of the CSMS whose SetDisplayMessage (CommandId)
	// the charge station has not answered yet.
	DisplayMessagePending = "pending"
	// DisplayMessageAccepted is a message of the CSMS that the charge station accepted.
	// It is the status of a message stored without one.
	DisplayMessageAccepted = "accepted"
	// DisplayMessageRejected is a message of the CSMS that the charge station did not
	// accept: SyncError has its answer.
	DisplayMessageRejected = "rejected"
	// DisplayMessageClearing is a message of the CSMS whose ClearDisplayMessage
	// (CommandId) the charge station has not answered yet.
	DisplayMessageClearing = "clearing"
	// DisplayMessageReported is a message that the charge station reported and the CSMS
	// did not set (source station).
	DisplayMessageReported = "reported"
)

// Where a display message comes from.
const (
	// DisplayMessageSourceCsms is a message that the CSMS set. It is the source of a
	// message stored without one.
	DisplayMessageSourceCsms = "csms"
	// DisplayMessageSourceStation is a message that only a report of the charge station
	// (NotifyDisplayMessages) named.
	DisplayMessageSourceStation = "station"
)

// DisplayMessage represents a message to be displayed on a charge station
type DisplayMessage struct {
	ChargeStationId string          `json:"chargeStationId"`
	Id              int             `json:"id"`
	Priority        MessagePriority `json:"priority"`
	State           *MessageState   `json:"state,omitempty"`
	StartDateTime   *time.Time      `json:"startDateTime,omitempty"`
	EndDateTime     *time.Time      `json:"endDateTime,omitempty"`
	TransactionId   *string         `json:"transactionId,omitempty"`
	Message         MessageContent  `json:"message"`
	// Display is the component of the charge station that shows the message (OCPP
	// ComponentType), nil for any.
	Display json.RawMessage `json:"display,omitempty"`
	// OrgId is the org of the charge station, set by the store when the message is written.
	OrgId string `json:"orgId,omitempty"`
	// SyncStatus is one of the DisplayMessage statuses (pending, accepted, ...).
	SyncStatus string `json:"syncStatus,omitempty"`
	// SyncError is the answer of the charge station to a message that it rejected.
	SyncError *string `json:"syncError,omitempty"`
	// CommandId is the last command that set or clears the message.
	CommandId *string `json:"commandId,omitempty"`
	// Source is DisplayMessageSourceCsms or DisplayMessageSourceStation.
	Source string `json:"source,omitempty"`
	// MissingOnStation says that the last complete report of the charge station did not
	// name this message of the CSMS.
	MissingOnStation bool `json:"missingOnStation,omitempty"`
	// ReportedRequestId is the request id of the last report of the charge station that
	// named the message.
	ReportedRequestId *int      `json:"reportedRequestId,omitempty"`
	CreatedAt         time.Time `json:"createdAt"`
	UpdatedAt         time.Time `json:"updatedAt"`
}

// Normalized returns the message with the defaults of its sync status and its source.
func (m DisplayMessage) Normalized() DisplayMessage {
	if m.SyncStatus == "" {
		m.SyncStatus = DisplayMessageAccepted
	}
	if m.Source == "" {
		m.Source = DisplayMessageSourceCsms
	}
	return m
}

// DisplayMessageStore defines the interface for managing display messages
type DisplayMessageStore interface {
	// SetDisplayMessage stores or updates a display message, with the org of its charge
	// station: every field is written as given (see Normalized).
	SetDisplayMessage(ctx context.Context, message *DisplayMessage) error

	// GetDisplayMessage retrieves a specific display message
	GetDisplayMessage(ctx context.Context, chargeStationId string, messageId int) (*DisplayMessage, error)

	// ListDisplayMessages retrieves all display messages for a charge station
	// Can optionally filter by state and/or priority
	ListDisplayMessages(ctx context.Context, chargeStationId string, state *MessageState, priority *MessagePriority) ([]*DisplayMessage, error)

	// DeleteDisplayMessage removes a display message
	DeleteDisplayMessage(ctx context.Context, chargeStationId string, messageId int) error

	// DeleteAllDisplayMessages removes all display messages for a charge station
	DeleteAllDisplayMessages(ctx context.Context, chargeStationId string) error

	// NextDisplayMessageId returns the highest message id of the charge station plus one,
	// at least 1.
	NextDisplayMessageId(ctx context.Context, stationKey string) (int, error)

	// UpsertStationReportedDisplayMessages stores the messages that the charge station
	// reported in a part of its answer to the GetDisplayMessages with the request id: a
	// message of the CSMS (source csms) with the id of a reported one keeps what the CSMS
	// set and its sync status, and is no longer missing on the station; any other is
	// stored as the charge station reported it (source station, sync status reported).
	// Every message that it names gets the request id (ReportedRequestId).
	UpsertStationReportedDisplayMessages(ctx context.Context, stationKey string, requestId int, reported []*DisplayMessage) error

	// ReplaceStationReportedDisplayMessages stores the last part of an unfiltered report
	// as UpsertStationReportedDisplayMessages does and ends the report: a message that no
	// part of the report named (another ReportedRequestId) is removed when only the
	// charge station had it (source station), and is missing on the station when the CSMS
	// set it. Called only for a report of every message of the charge station.
	ReplaceStationReportedDisplayMessages(ctx context.Context, stationKey string, reported []*DisplayMessage, requestId int) error
}
