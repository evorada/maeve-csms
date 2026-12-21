// SPDX-License-Identifier: Apache-2.0

package commands

import (
	"encoding/json"
	"time"
)

// ProgressState is the state of what follows a command that its station accepted.
type ProgressState string

const (
	ProgressAwaitingTransaction ProgressState = "awaiting_transaction" // RemoteStart accepted
	ProgressTransactionStarted  ProgressState = "transaction_started"
	ProgressNoTransaction       ProgressState = "no_transaction" // window passed
	ProgressAwaitingStop        ProgressState = "awaiting_stop"  // RemoteStop accepted
	ProgressTransactionStopped  ProgressState = "transaction_stopped"
	ProgressStopNotConfirmed    ProgressState = "stop_not_confirmed"
	ProgressScheduled           ProgressState = "scheduled"       // ChangeAvailability Scheduled
	ProgressAwaitingStatus      ProgressState = "awaiting_status" // ChangeAvailability Accepted
	ProgressApplied             ProgressState = "applied"
	ProgressNotApplied          ProgressState = "not_applied"
	// ProgressQueued is the state of a command that moves a stored file until its
	// station reports on the transfer; the states after it are the statuses that the
	// station reports (FirmwareStatusNotification and the like), as OCPP names them.
	ProgressQueued ProgressState = "queued"
	// ProgressReceiving is the state of a command whose station reports what it asked for
	// in parts (an OCPP 2.0.1 GetChargingProfiles or CustomerInformation) while more
	// parts are to come; ProgressComplete once the last part came.
	ProgressReceiving ProgressState = "receiving"
	ProgressComplete  ProgressState = "complete"
)

// Progress is what the station did after it accepted a command, as stored in the
// progress of the command. Each change replaces it whole.
type Progress struct {
	State ProgressState `json:"state"`
	// Deadline is when a state that waits for the station ends without the effect.
	Deadline          *time.Time `json:"deadline,omitempty"`
	TransactionId     string     `json:"transactionId,omitempty"` // stored (UUID) form
	OcppTransactionId *int       `json:"ocppTransactionId,omitempty"`
	ConnectorId       *int       `json:"connectorId,omitempty"`
	ConnectorStatus   string     `json:"connectorStatus,omitempty"`
	StopReason        string     `json:"stopReason,omitempty"`
	// FileId is the stored file that the command moves, and Protocol how it travels.
	FileId   string `json:"fileId,omitempty"`
	Protocol string `json:"protocol,omitempty"`
	// FileMissing says that the station reported an upload that did not arrive.
	FileMissing bool `json:"fileMissing,omitempty"`
	// Source is "upload" when the arrival of the upload, not the station, set the state.
	Source string `json:"source,omitempty"`
	// Notifications are the messages of an OCPP 2.0.1 station that moved the command on,
	// oldest first.
	Notifications []Notification `json:"notifications,omitempty"`
}

// Notification is a message of a station on a command, as it came.
type Notification struct {
	Action  string          `json:"action"`
	At      time.Time       `json:"at"`
	Payload json.RawMessage `json:"payload"`
}
