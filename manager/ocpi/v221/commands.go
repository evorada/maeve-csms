// SPDX-License-Identifier: Apache-2.0

package v221

// The objects of the Commands module (OCPI 2.2.1, part 13): what an eMSP asks a CPO to do
// at a charge station, the answer of the CPO, and the result of the charge station.

// CommandType is a command of the Commands module.
type CommandType string

const (
	CommandTypeCancelReservation CommandType = "CANCEL_RESERVATION"
	CommandTypeReserveNow        CommandType = "RESERVE_NOW"
	CommandTypeStartSession      CommandType = "START_SESSION"
	CommandTypeStopSession       CommandType = "STOP_SESSION"
	CommandTypeUnlockConnector   CommandType = "UNLOCK_CONNECTOR"
)

// StartSession asks to start a session with the token.
type StartSession struct {
	ResponseUrl            string  `json:"response_url"`
	Token                  Token   `json:"token"`
	LocationId             string  `json:"location_id"`
	EvseUid                *string `json:"evse_uid,omitempty"`
	ConnectorId            *string `json:"connector_id,omitempty"`
	AuthorizationReference *string `json:"authorization_reference,omitempty"`
}

// StopSession asks to stop a session.
type StopSession struct {
	ResponseUrl string `json:"response_url"`
	SessionId   string `json:"session_id"`
}

// UnlockConnector asks to unlock a connector, e.g. for a cable that is stuck.
type UnlockConnector struct {
	ResponseUrl string `json:"response_url"`
	LocationId  string `json:"location_id"`
	EvseUid     string `json:"evse_uid"`
	ConnectorId string `json:"connector_id"`
}

// ReserveNow asks to reserve an EVSE, or any EVSE of the location, for the token. A
// reservation with the same id is replaced.
type ReserveNow struct {
	ResponseUrl            string   `json:"response_url"`
	Token                  Token    `json:"token"`
	ExpiryDate             DateTime `json:"expiry_date"`
	ReservationId          string   `json:"reservation_id"`
	LocationId             string   `json:"location_id"`
	EvseUid                *string  `json:"evse_uid,omitempty"`
	AuthorizationReference *string  `json:"authorization_reference,omitempty"`
}

// CancelReservation asks to cancel a reservation.
type CancelReservation struct {
	ResponseUrl   string `json:"response_url"`
	ReservationId string `json:"reservation_id"`
}

// CommandResponse is the answer to a command: whether the CPO gives it to the charge
// station, and how many seconds the eMSP may have to wait for the CommandResult.
type CommandResponse struct {
	Result  CommandResponseType `json:"result"`
	Timeout int                 `json:"timeout"`
	Message []DisplayText       `json:"message,omitempty"`
}

// CommandResponseType is the answer of the CPO.
type CommandResponseType string

const (
	CommandResponseAccepted       CommandResponseType = "ACCEPTED"
	CommandResponseNotSupported   CommandResponseType = "NOT_SUPPORTED"
	CommandResponseRejected       CommandResponseType = "REJECTED"
	CommandResponseUnknownSession CommandResponseType = "UNKNOWN_SESSION"
)

// CommandResult is what came of a command at the charge station; the CPO sends it to the
// response_url of the command.
type CommandResult struct {
	Result  CommandResultType `json:"result"`
	Message []DisplayText     `json:"message,omitempty"`
}

// CommandResultType is the result of the charge station.
type CommandResultType string

const (
	CommandResultAccepted            CommandResultType = "ACCEPTED"
	CommandResultCanceledReservation CommandResultType = "CANCELED_RESERVATION"
	CommandResultEvseOccupied        CommandResultType = "EVSE_OCCUPIED"
	CommandResultEvseInoperative     CommandResultType = "EVSE_INOPERATIVE"
	CommandResultFailed              CommandResultType = "FAILED"
	CommandResultNotSupported        CommandResultType = "NOT_SUPPORTED"
	CommandResultRejected            CommandResultType = "REJECTED"
	CommandResultTimeout             CommandResultType = "TIMEOUT"
	CommandResultUnknownReservation  CommandResultType = "UNKNOWN_RESERVATION"
)
