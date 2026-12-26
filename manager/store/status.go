// SPDX-License-Identifier: Apache-2.0

package store

import (
	"context"
	"time"
)

// ConnectorStatusType represents the status of a connector
type ConnectorStatusType string

var (
	ConnectorStatusAvailable     ConnectorStatusType = "Available"
	ConnectorStatusCharging      ConnectorStatusType = "Charging"
	ConnectorStatusFaulted       ConnectorStatusType = "Faulted"
	ConnectorStatusFinishing     ConnectorStatusType = "Finishing"
	ConnectorStatusPreparing     ConnectorStatusType = "Preparing"
	ConnectorStatusReserved      ConnectorStatusType = "Reserved"
	ConnectorStatusSuspendedEV   ConnectorStatusType = "SuspendedEV"
	ConnectorStatusSuspendedEVSE ConnectorStatusType = "SuspendedEVSE"
	ConnectorStatusUnavailable   ConnectorStatusType = "Unavailable"
	ConnectorStatusOccupied      ConnectorStatusType = "Occupied"
)

// ConnectorErrorCode represents the error code from StatusNotification
type ConnectorErrorCode string

var (
	ConnectorErrorCodeNoError              ConnectorErrorCode = "NoError"
	ConnectorErrorCodeConnectorLockFailure ConnectorErrorCode = "ConnectorLockFailure"
	ConnectorErrorCodeEVCommunicationError ConnectorErrorCode = "EVCommunicationError"
	ConnectorErrorCodeGroundFailure        ConnectorErrorCode = "GroundFailure"
	ConnectorErrorCodeHighTemperature      ConnectorErrorCode = "HighTemperature"
	ConnectorErrorCodeInternalError        ConnectorErrorCode = "InternalError"
	ConnectorErrorCodeLocalListConflict    ConnectorErrorCode = "LocalListConflict"
	ConnectorErrorCodeOtherError           ConnectorErrorCode = "OtherError"
	ConnectorErrorCodeOverCurrentFailure   ConnectorErrorCode = "OverCurrentFailure"
	ConnectorErrorCodeOverVoltage          ConnectorErrorCode = "OverVoltage"
	ConnectorErrorCodePowerMeterFailure    ConnectorErrorCode = "PowerMeterFailure"
	ConnectorErrorCodePowerSwitchFailure   ConnectorErrorCode = "PowerSwitchFailure"
	ConnectorErrorCodeReaderFailure        ConnectorErrorCode = "ReaderFailure"
	ConnectorErrorCodeResetFailure         ConnectorErrorCode = "ResetFailure"
	ConnectorErrorCodeUnderVoltage         ConnectorErrorCode = "UnderVoltage"
	ConnectorErrorCodeWeakSignal           ConnectorErrorCode = "WeakSignal"
)

// ConnectorStatus represents the current status of a specific connector
type ConnectorStatus struct {
	ChargeStationId string
	// EvseId is the OCPP 2.0.1 EVSE of the connector; 0 for OCPP 1.6, which has no EVSEs.
	EvseId               int
	ConnectorId          int
	Status               ConnectorStatusType
	ErrorCode            ConnectorErrorCode
	Info                 *string
	Timestamp            *time.Time
	VendorErrorCode      *string
	VendorId             *string
	CurrentTransactionId *string
	UpdatedAt            time.Time
}

// OcppEvseId is the EVSE id of the connector as the asset model numbers EVSEs: EvseId,
// or for OCPP 1.6 (EvseId 0) the connector id, since each 1.6 connector is an EVSE of its
// own.
func (c *ConnectorStatus) OcppEvseId() int {
	if c.EvseId == 0 {
		return c.ConnectorId
	}
	return c.EvseId
}

// ChargeStationStatus represents the overall status of a charge station
type ChargeStationStatus struct {
	ChargeStationId string
	Connected       bool
	LastHeartbeat   *time.Time
	FirmwareVersion *string
	Model           *string
	Vendor          *string
	SerialNumber    *string
	UpdatedAt       time.Time
	// LastConnectedAt is when the current (or last) socket of the station opened.
	LastConnectedAt *time.Time
	// LastDisconnectedAt is when the station was last marked disconnected: its socket
	// closed, or it showed no sign of life for too long.
	LastDisconnectedAt *time.Time
	// LastSeenAt is the time of the last connection event or OCPP message of the station.
	LastSeenAt *time.Time
	// ConnectionId is the id that the gateway gave the current (or last) socket.
	ConnectionId *string
}

// StatusStore defines the interface for charge station and connector status tracking
type StatusStore interface {
	// SetConnectorStatus stores the current status of connector connectorId of the EVSE
	// status.EvseId (0 for OCPP 1.6), replacing the one stored before.
	SetConnectorStatus(ctx context.Context, chargeStationId string, connectorId int, status *ConnectorStatus) error
	// GetConnectorStatus returns the status of an OCPP 1.6 connector (EVSE 0). A connector
	// without a status is an error wrapping ErrNotFound.
	GetConnectorStatus(ctx context.Context, chargeStationId string, connectorId int) (*ConnectorStatus, error)
	// GetEvseConnectorStatus returns the status of connector connectorId of EVSE evseId. A
	// connector without a status is an error wrapping ErrNotFound.
	GetEvseConnectorStatus(ctx context.Context, chargeStationId string, evseId, connectorId int) (*ConnectorStatus, error)
	// ListConnectorStatuses returns the statuses of the connectors of a charge station,
	// ordered by EVSE id and connector id.
	ListConnectorStatuses(ctx context.Context, chargeStationId string) ([]*ConnectorStatus, error)
	SetChargeStationStatus(ctx context.Context, chargeStationId string, status *ChargeStationStatus) error
	GetChargeStationStatus(ctx context.Context, chargeStationId string) (*ChargeStationStatus, error)
	UpdateHeartbeat(ctx context.Context, chargeStationId string, timestamp time.Time) error
	// CountConnectorsForOrgs counts the connectors that the charge stations of the given
	// orgs have reported a status for: the distinct (charge station, EVSE, connector)
	// triples with a connector id above 0 (connector 0 is the charge station or the EVSE as
	// a whole). Only registered charge stations that are active count: not one that is
	// pending (it connected without being registered and is not approved) or
	// decommissioned.
	// Firestore stores no org: it returns ErrNotImplemented.
	CountConnectorsForOrgs(ctx context.Context, orgIds []string) (int, error)
}
