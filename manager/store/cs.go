// SPDX-License-Identifier: Apache-2.0

package store

import (
	"context"
	"time"
)

type SecurityProfile int8

const (
	UnsecuredTransportWithBasicAuth SecurityProfile = iota
	TLSWithBasicAuth
	TLSWithClientSideCertificates
)

type ChargeStationAuth struct {
	SecurityProfile      SecurityProfile
	Base64SHA256Password string
	// PendingBase64SHA256Password is the hash of the new password of a station while the
	// station is being told to use it; the station may connect with either password
	// until then. Firestore does not store it: it always reads as "".
	PendingBase64SHA256Password string
	InvalidUsernameAllowed      bool
	// OrgId is the org (UUID) that owns the charge station. Setting the auth details
	// without an org registers a new charge station in LegacyOrgId and leaves the org
	// of a charge station that is already registered as it is. Firestore does not
	// store the org: it always reads as "".
	OrgId string
	// Ocpp16SecurityExtension says whether the charge station speaks the certificate
	// messages of the OCPP 1.6 security extension (SignCertificate, CertificateSigned,
	// InstallCertificate, ExtendedTriggerMessage): nil when that is not known. It is only
	// read: SetChargeStationAuth ignores it and keeps what is stored, and
	// SetOcpp16SecurityExtension changes it. Firestore does not store it: it always reads
	// as nil.
	Ocpp16SecurityExtension *bool
}

type ChargeStationAuthStore interface {
	SetChargeStationAuth(ctx context.Context, chargeStationId string, auth *ChargeStationAuth) error
	LookupChargeStationAuth(ctx context.Context, chargeStationId string) (*ChargeStationAuth, error)
	// SetOcpp16SecurityExtension records whether an OCPP 1.6 charge station speaks the
	// certificate messages of the security extension (nil: not known). It never creates a
	// charge station: for one that is not registered it returns ErrNotFound and changes
	// nothing. Firestore returns ErrNotImplemented.
	SetOcpp16SecurityExtension(ctx context.Context, chargeStationId string, supported *bool) error
}

type ChargeStationSettingStatus string

var (
	ChargeStationSettingStatusPending        ChargeStationSettingStatus = "Pending"
	ChargeStationSettingStatusAccepted       ChargeStationSettingStatus = "Accepted"
	ChargeStationSettingStatusRejected       ChargeStationSettingStatus = "Rejected"
	ChargeStationSettingStatusRebootRequired ChargeStationSettingStatus = "RebootRequired"
	ChargeStationSettingStatusNotSupported   ChargeStationSettingStatus = "NotSupported"
)

type ChargeStationSetting struct {
	Value     string
	Status    ChargeStationSettingStatus
	SendAfter time.Time
}

type ChargeStationSettings struct {
	ChargeStationId string
	Settings        map[string]*ChargeStationSetting
}

type ChargeStationSettingsStore interface {
	UpdateChargeStationSettings(ctx context.Context, chargeStationId string, settings *ChargeStationSettings) error
	LookupChargeStationSettings(ctx context.Context, chargeStationId string) (*ChargeStationSettings, error)
	ListChargeStationSettings(ctx context.Context, pageSize int, previousChargeStationId string) ([]*ChargeStationSettings, error)
	DeleteChargeStationSettings(ctx context.Context, chargeStationId string) error
	// DeleteChargeStationSettingKeys removes the settings with the keys from the settings
	// of the charge station and keeps the others. A key that is not there is no error.
	DeleteChargeStationSettingKeys(ctx context.Context, chargeStationId string, keys []string) error
}

// ChargeStationRuntimeDetails is what a charge station reported about itself when it
// last booted. Firestore stores the OCPP version only.
type ChargeStationRuntimeDetails struct {
	OcppVersion     string
	FirmwareVersion *string
	Model           *string
	Vendor          *string
	SerialNumber    *string
	// Iccid and Imsi identify the SIM card of the modem of the station.
	Iccid             *string
	Imsi              *string
	MeterSerialNumber *string
	MeterType         *string
	// LastBootAt is when the CSMS received the last BootNotification of the station.
	LastBootAt *time.Time
}

type ChargeStationRuntimeDetailsStore interface {
	SetChargeStationRuntimeDetails(ctx context.Context, chargeStationId string, details *ChargeStationRuntimeDetails) error
	LookupChargeStationRuntimeDetails(ctx context.Context, chargeStationId string) (*ChargeStationRuntimeDetails, error)
}

type CertificateType string

var (
	CertificateTypeChargeStation CertificateType = "ChargeStation"
	CertificateTypeEVCC          CertificateType = "EVCC"
	CertificateTypeV2G           CertificateType = "V2G"
	CertificateTypeMO            CertificateType = "MO"
	CertificateTypeMF            CertificateType = "MF"
	CertificateTypeCSMS          CertificateType = "CSMS"
)

type CertificateInstallationStatus string

var (
	CertificateInstallationPending  CertificateInstallationStatus = "Pending"
	CertificateInstallationAccepted CertificateInstallationStatus = "Accepted"
	CertificateInstallationRejected CertificateInstallationStatus = "Rejected"
)

type ChargeStationInstallCertificate struct {
	CertificateType               CertificateType
	CertificateId                 string
	CertificateData               string
	CertificateInstallationStatus CertificateInstallationStatus
	SendAfter                     time.Time
}

type ChargeStationInstallCertificates struct {
	ChargeStationId string
	Certificates    []*ChargeStationInstallCertificate
}

type ChargeStationInstallCertificatesStore interface {
	UpdateChargeStationInstallCertificates(ctx context.Context, chargeStationId string, certificates *ChargeStationInstallCertificates) error
	LookupChargeStationInstallCertificates(ctx context.Context, chargeStationId string) (*ChargeStationInstallCertificates, error)
	ListChargeStationInstallCertificates(ctx context.Context, pageSize int, previousChargeStationId string) ([]*ChargeStationInstallCertificates, error)
	// DeleteChargeStationInstallCertificate removes one certificate of the charge station;
	// it is no error when there is none.
	DeleteChargeStationInstallCertificate(ctx context.Context, chargeStationId, certificateId string) error
}

type TriggerStatus string

var (
	TriggerStatusPending        TriggerStatus = "Pending"
	TriggerStatusAccepted       TriggerStatus = "Accepted"
	TriggerStatusRejected       TriggerStatus = "Rejected"
	TriggerStatusNotImplemented TriggerStatus = "NotImplemented"
)

type TriggerMessage string

var (
	TriggerMessageBootNotification                  TriggerMessage = "BootNotification"
	TriggerMessageHeartbeat                         TriggerMessage = "Heartbeat"
	TriggerMessageStatusNotification                TriggerMessage = "StatusNotification"
	TriggerMessageFirmwareStatusNotification        TriggerMessage = "FirmwareStatusNotification"
	TriggerMessageDiagnosticStatusNotification      TriggerMessage = "DiagnosticsStatusNotification"
	TriggerMessageMeterValues                       TriggerMessage = "MeterValues"
	TriggerMessageSignChargingStationCertificate    TriggerMessage = "SignChargingStationCertificate"
	TriggerMessageSignV2GCertificate                TriggerMessage = "SignV2GCertificate"
	TriggerMessageSignCombinedCertificate           TriggerMessage = "SignCombinedCertificate"
	TriggerMessagePublishFirmwareStatusNotification TriggerMessage = "PublishFirmwareStatusNotification"
	TriggerMessageNotifyReport                      TriggerMessage = "NotifyReport"
	TriggerMessageNotifyMonitoringReport            TriggerMessage = "NotifyMonitoringReport"
	TriggerMessageLogStatusNotification             TriggerMessage = "LogStatusNotification"
)

type ChargeStationTriggerMessage struct {
	ChargeStationId string
	TriggerMessage  TriggerMessage
	ConnectorId     *int
	TriggerStatus   TriggerStatus
	SendAfter       time.Time
}

type ChargeStationTriggerMessageStore interface {
	SetChargeStationTriggerMessage(ctx context.Context, chargeStationId string, triggerMessage *ChargeStationTriggerMessage) error
	DeleteChargeStationTriggerMessage(ctx context.Context, chargeStationId string) error
	LookupChargeStationTriggerMessage(ctx context.Context, chargeStationId string) (*ChargeStationTriggerMessage, error)
	ListChargeStationTriggerMessages(ctx context.Context, pageSize int, previousChargeStationId string) ([]*ChargeStationTriggerMessage, error)
}

// DataTransferStatus represents the status of a data transfer request
type DataTransferStatus string

var (
	DataTransferStatusPending          DataTransferStatus = "Pending"
	DataTransferStatusAccepted         DataTransferStatus = "Accepted"
	DataTransferStatusRejected         DataTransferStatus = "Rejected"
	DataTransferStatusUnknownMessageId DataTransferStatus = "UnknownMessageId"
	DataTransferStatusUnknownVendorId  DataTransferStatus = "UnknownVendorId"
)

// ChargeStationDataTransfer represents a pending data transfer request
type ChargeStationDataTransfer struct {
	ChargeStationId string
	VendorId        string
	MessageId       *string
	Data            *string
	Status          DataTransferStatus
	ResponseData    *string
	SendAfter       time.Time
}

type ChargeStationDataTransferStore interface {
	SetChargeStationDataTransfer(ctx context.Context, chargeStationId string, dataTransfer *ChargeStationDataTransfer) error
	LookupChargeStationDataTransfer(ctx context.Context, chargeStationId string) (*ChargeStationDataTransfer, error)
	ListChargeStationDataTransfers(ctx context.Context, pageSize int, previousChargeStationId string) ([]*ChargeStationDataTransfer, error)
	DeleteChargeStationDataTransfer(ctx context.Context, chargeStationId string) error
}

// ClearCacheStatus represents the status of a clear cache request
type ClearCacheStatus string

var (
	ClearCacheStatusPending  ClearCacheStatus = "Pending"
	ClearCacheStatusAccepted ClearCacheStatus = "Accepted"
	ClearCacheStatusRejected ClearCacheStatus = "Rejected"
)

// ChargeStationClearCache represents a pending clear cache request
type ChargeStationClearCache struct {
	ChargeStationId string
	Status          ClearCacheStatus
	SendAfter       time.Time
}

type ChargeStationClearCacheStore interface {
	SetChargeStationClearCache(ctx context.Context, chargeStationId string, clearCache *ChargeStationClearCache) error
	LookupChargeStationClearCache(ctx context.Context, chargeStationId string) (*ChargeStationClearCache, error)
	ListChargeStationClearCaches(ctx context.Context, pageSize int, previousChargeStationId string) ([]*ChargeStationClearCache, error)
	DeleteChargeStationClearCache(ctx context.Context, chargeStationId string) error
}

// AvailabilityType represents the requested availability state
type AvailabilityType string

var (
	AvailabilityTypeOperative   AvailabilityType = "Operative"
	AvailabilityTypeInoperative AvailabilityType = "Inoperative"
)

// AvailabilityStatus represents the status of a change availability request
type AvailabilityStatus string

var (
	AvailabilityStatusPending   AvailabilityStatus = "Pending"
	AvailabilityStatusAccepted  AvailabilityStatus = "Accepted"
	AvailabilityStatusRejected  AvailabilityStatus = "Rejected"
	AvailabilityStatusScheduled AvailabilityStatus = "Scheduled"
)

// ChargeStationChangeAvailability represents a pending change availability request
type ChargeStationChangeAvailability struct {
	ChargeStationId string
	ConnectorId     *int // nil or 0 = entire station
	EvseId          *int // OCPP 2.0.1 only
	Type            AvailabilityType
	Status          AvailabilityStatus
	SendAfter       time.Time
}

type ChargeStationChangeAvailabilityStore interface {
	SetChargeStationChangeAvailability(ctx context.Context, chargeStationId string, changeAvailability *ChargeStationChangeAvailability) error
	LookupChargeStationChangeAvailability(ctx context.Context, chargeStationId string) (*ChargeStationChangeAvailability, error)
	ListChargeStationChangeAvailabilities(ctx context.Context, pageSize int, previousChargeStationId string) ([]*ChargeStationChangeAvailability, error)
	DeleteChargeStationChangeAvailability(ctx context.Context, chargeStationId string) error
}

type ResetType string

var (
	ResetTypeSoft ResetType = "Soft"
	ResetTypeHard ResetType = "Hard"
)

type ResetRequestStatus string

var (
	ResetRequestStatusPending  ResetRequestStatus = "Pending"
	ResetRequestStatusAccepted ResetRequestStatus = "Accepted"
	ResetRequestStatusRejected ResetRequestStatus = "Rejected"
)

type ResetRequest struct {
	ChargeStationId string
	Type            ResetType
	Status          ResetRequestStatus
	CreatedAt       time.Time
	UpdatedAt       time.Time
}

type ResetRequestStore interface {
	SetResetRequest(ctx context.Context, chargeStationId string, request *ResetRequest) error
	GetResetRequest(ctx context.Context, chargeStationId string) (*ResetRequest, error)
	DeleteResetRequest(ctx context.Context, chargeStationId string) error
}

type UnlockConnectorRequestStatus string

var (
	UnlockConnectorRequestStatusPending   UnlockConnectorRequestStatus = "Pending"
	UnlockConnectorRequestStatusUnlocked  UnlockConnectorRequestStatus = "Unlocked"
	UnlockConnectorRequestStatusNotLocked UnlockConnectorRequestStatus = "NotLocked"
	UnlockConnectorRequestStatusFailed    UnlockConnectorRequestStatus = "Failed"
)

type UnlockConnectorRequest struct {
	ChargeStationId string
	ConnectorId     int
	Status          UnlockConnectorRequestStatus
	CreatedAt       time.Time
	UpdatedAt       time.Time
}

type UnlockConnectorRequestStore interface {
	SetUnlockConnectorRequest(ctx context.Context, chargeStationId string, request *UnlockConnectorRequest) error
	GetUnlockConnectorRequest(ctx context.Context, chargeStationId string) (*UnlockConnectorRequest, error)
	DeleteUnlockConnectorRequest(ctx context.Context, chargeStationId string) error
}

type CertificateQueryStatus string

var (
	CertificateQueryStatusPending  CertificateQueryStatus = "Pending"
	CertificateQueryStatusAccepted CertificateQueryStatus = "Accepted"
	CertificateQueryStatusRejected CertificateQueryStatus = "Rejected"
)

type ChargeStationCertificateQuery struct {
	ChargeStationId string
	CertificateType *string
	QueryStatus     CertificateQueryStatus
	SendAfter       time.Time
}

type ChargeStationCertificateQueryStore interface {
	SetChargeStationCertificateQuery(ctx context.Context, chargeStationId string, query *ChargeStationCertificateQuery) error
	DeleteChargeStationCertificateQuery(ctx context.Context, chargeStationId string) error
	LookupChargeStationCertificateQuery(ctx context.Context, chargeStationId string) (*ChargeStationCertificateQuery, error)
	ListChargeStationCertificateQueries(ctx context.Context, pageSize int, previousChargeStationId string) ([]*ChargeStationCertificateQuery, error)
}

type CertificateDeletionStatus string

var (
	CertificateDeletionStatusPending  CertificateDeletionStatus = "Pending"
	CertificateDeletionStatusAccepted CertificateDeletionStatus = "Accepted"
	CertificateDeletionStatusRejected CertificateDeletionStatus = "Rejected"
	CertificateDeletionStatusNotFound CertificateDeletionStatus = "NotFound"
)

type ChargeStationCertificateDeletion struct {
	ChargeStationId string
	HashAlgorithm   string
	IssuerNameHash  string
	IssuerKeyHash   string
	SerialNumber    string
	DeletionStatus  CertificateDeletionStatus
	SendAfter       time.Time
}

type ChargeStationCertificateDeletionStore interface {
	SetChargeStationCertificateDeletion(ctx context.Context, chargeStationId string, deletion *ChargeStationCertificateDeletion) error
	DeleteChargeStationCertificateDeletion(ctx context.Context, chargeStationId string) error
	LookupChargeStationCertificateDeletion(ctx context.Context, chargeStationId string) (*ChargeStationCertificateDeletion, error)
	ListChargeStationCertificateDeletions(ctx context.Context, pageSize int, previousChargeStationId string) ([]*ChargeStationCertificateDeletion, error)
}
