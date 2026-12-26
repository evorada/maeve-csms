// SPDX-License-Identifier: Apache-2.0

package events

import (
	"strconv"

	"github.com/thoughtworks/maeve-csms/manager/tenancy"
)

// The types of the domain events. They have no product prefix: the relay publishes
// "session.completed" as "cpms.session.completed".
const (
	TypeStationRegistered      = "station.registered"
	TypeStationConnected       = "station.connected"
	TypeStationDisconnected    = "station.disconnected"
	TypeConnectorStatusChanged = "connector.status_changed"
	TypeSessionStarted         = "session.started"
	TypeSessionUpdated         = "session.updated"
	TypeSessionCompleted       = "session.completed"
	TypeCommandCompleted       = "command.completed"
	TypeCommandProgress        = "command.progress"
	TypeLocationUpdated        = "location.updated"
	TypeStationDecommissioned  = "station.decommissioned"
	TypeStationPending         = "station.pending"
	TypeStationApproved        = "station.approved"
	TypeStationApprovalFailed  = "station.approval_failed"
	TypeStationRejected        = "station.rejected"
	TypeStationTransferred     = "station.transferred"
	TypeCdrCreated             = "cdr.created"
	TypeCdrCorrected           = "cdr.corrected"
	TypeTariffUpdated          = "tariff.updated"
	TypeTariffDeleted          = "tariff.deleted"
	TypeSessionRuleTriggered   = "session.rule_triggered"
	TypePkiIntermediateRotated = "pki.intermediate_rotated"
	TypePkiCertificateIssued   = "pki.certificate_issued"
	TypePkiCertificateRevoked  = "pki.certificate_revoked"
	TypeTenantExportCompleted  = "tenant.export_completed"
	TypeTenantExportFailed     = "tenant.export_failed"
	TypeTenantArchiveCompleted = "tenant.archive_completed"
	TypeTenantArchiveFailed    = "tenant.archive_failed"
	TypeTenantPurged           = "tenant.purged"
	TypeTenantPurgeFailed      = "tenant.purge_failed"
	// TypeTenantDefaultTariffChanged is a tenant whose config names another default tariff
	TypeTenantDefaultTariffChanged = "tenant.default_tariff_changed"
	// The OCPI connections of a CPO party of an org (multi-party OCPI)
	TypeOcpiConnectionEstablished = "ocpi.connection.established"
	TypeOcpiConnectionFailed      = "ocpi.connection.failed"
	TypeOcpiConnectionClosed      = "ocpi.connection.closed"
	// TypeOcpiModuleSyncFailed is a module of an OCPI connection whose pushes fail
	TypeOcpiModuleSyncFailed = "ocpi.module.sync_failed"
)

// The types of the resources that the events are about, with the form of their ids.
const (
	ResourceStation   = "station"   // id: station key
	ResourceConnector = "connector" // id: ConnectorResourceId (1.6), EvseConnectorResourceId (2.0.1)
	ResourceSession   = "session"   // id: the id that the transaction is stored with
	ResourceCommand   = "command"   // id: command id
	ResourceLocation  = "location"  // id: asset location id
	ResourceCdr       = "cdr"       // id: CDR id
	ResourceTariff    = "tariff"    // id: tariff id
	ResourceTenant    = "tenant"    // id: the org id of the tenant
	// ResourceSessionRule is a session rule; id: the id of the rule
	ResourceSessionRule = "session_rule"
	// ResourceTrustAnchor is a trust anchor of the station PKI of an org; id: the id of
	// the anchor
	ResourceTrustAnchor = "trust_anchor"
	// ResourceStationCertificate is a certificate that the station PKI of an org issued
	// to one of its charge stations; id: the serial number of the certificate in
	// lowercase hex without leading zeros, which is unique in the org
	ResourceStationCertificate = "station_certificate"
	// ResourceTenantDataJob is a job on the data of a tenant: an export, a legal archive
	// or a purge; id: the id of the job
	ResourceTenantDataJob = "tenant_data_job"
	// ResourceOcpiConnection is an OCPI connection of a CPO party of an org to a peer;
	// id: the id of the connection
	ResourceOcpiConnection = "ocpi_connection"
)

// AllTypes lists every type of the catalogue.
var AllTypes = []string{
	TypeStationRegistered,
	TypeStationConnected,
	TypeStationDisconnected,
	TypeConnectorStatusChanged,
	TypeSessionStarted,
	TypeSessionUpdated,
	TypeSessionCompleted,
	TypeCommandCompleted,
	TypeCommandProgress,
	TypeLocationUpdated,
	TypeStationDecommissioned,
	TypeStationPending,
	TypeStationApproved,
	TypeStationApprovalFailed,
	TypeStationRejected,
	TypeStationTransferred,
	TypeCdrCreated,
	TypeCdrCorrected,
	TypeTariffUpdated,
	TypeTariffDeleted,
	TypeSessionRuleTriggered,
	TypePkiIntermediateRotated,
	TypePkiCertificateIssued,
	TypePkiCertificateRevoked,
	TypeTenantExportCompleted,
	TypeTenantExportFailed,
	TypeTenantArchiveCompleted,
	TypeTenantArchiveFailed,
	TypeTenantPurged,
	TypeTenantPurgeFailed,
	TypeTenantDefaultTariffChanged,
	TypeOcpiConnectionEstablished,
	TypeOcpiConnectionFailed,
	TypeOcpiConnectionClosed,
	TypeOcpiModuleSyncFailed,
}

// The changes that a location.updated event reports.
const (
	LocationChangeCreated = "created"
	LocationChangeUpdated = "updated"
	LocationChangeDeleted = "deleted"
	// LocationChangeTransferred is a location that moved to another org with its charge
	// station: the event is emitted in the old and in the new org.
	LocationChangeTransferred = "transferred"
)

// The changes that a tariff.updated event reports.
const (
	TariffChangeCreated = "created"
	// TariffChangeVersioned is a tariff that got a new version, which is its current one.
	TariffChangeVersioned = "versioned"
	TariffChangeRenamed   = "renamed"
	TariffChangeDeleted   = "deleted"
)

// The ways in which the password of an approved station is set (StationApprovedData).
const (
	// PasswordModeRotate sends a new password of the station to it.
	PasswordModeRotate = "rotate"
	// PasswordModeManual gives the new password of the station to the operator, who sets
	// it on the station.
	PasswordModeManual = "manual"
	// PasswordModeKeepOnboarding keeps the onboarding password of the tenant, which the
	// station connected with.
	PasswordModeKeepOnboarding = "keep_onboarding"
)

// The reasons of an ocpi.connection.established event.
const (
	// OcpiConnectionRegistered is a connection whose registration has just completed.
	OcpiConnectionRegistered = "registered"
	// OcpiConnectionUpdated is a connected connection whose credentials changed: the
	// peer's PUT /credentials, or a rotation of the tokens by us.
	OcpiConnectionUpdated = "updated"
)

// Who closed an OCPI connection (OcpiConnectionClosedData.By).
const (
	OcpiClosedByPeer = "peer"
	OcpiClosedByUs   = "us"
)

// DisconnectReasonStale is the reason of a station.disconnected event when the station
// showed no sign of life for too long and the manager marked it disconnected. The other
// reasons are those of the gateway (transport.DisconnectReason*).
const DisconnectReasonStale = "stale"

// StationId returns the part of a station key after the org key ("k7f2.CP001" →
// "CP001"). A key without an org key is returned unchanged. The key is split at its
// first ".", as tenancy.SplitStationKey does, so in single tenancy mode the id of a
// station whose id has a "." loses the part before it.
func StationId(stationKey string) string {
	_, stationId, _ := tenancy.SplitStationKey(stationKey)
	return stationId
}

// StationActor returns the actor of the changes that a charge station causes.
func StationActor(stationKey string) string {
	return "station:" + stationKey
}

// ConnectorResourceId returns the resource id of a connector of a charge station:
// "<station_key>#<connector_id>".
func ConnectorResourceId(stationKey string, connectorId int) string {
	return stationKey + "#" + strconv.Itoa(connectorId)
}

// EvseConnectorResourceId returns the resource id of a connector of an EVSE of an OCPP
// 2.0.1 charge station: "<station_key>#<evse_id>" for connector 1, which is the only
// connector of most EVSEs, else "<station_key>#<evse_id>.<connector_id>". The id of a
// connector of an EVSE with one connector is then the same as its subject key in the
// usage facts, and no two connectors of a station have the same id.
func EvseConnectorResourceId(stationKey string, evseId, connectorId int) string {
	if connectorId == 1 {
		return ConnectorResourceId(stationKey, evseId)
	}
	return ConnectorResourceId(stationKey, evseId) + "." + strconv.Itoa(connectorId)
}
