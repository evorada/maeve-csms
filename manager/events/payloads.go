// SPDX-License-Identifier: Apache-2.0

package events

import (
	"encoding/json"
	"time"

	"github.com/thoughtworks/maeve-csms/manager/money"
	"github.com/thoughtworks/maeve-csms/manager/store"
)

// The payloads (CloudEvents "data") of the event types. Field names are snake_case,
// times are RFC 3339 in UTC (whoever builds a payload converts them), and nil pointers
// are left out.
//
// The station_id of a payload is StationId of its station_key.

// StationRegisteredData is the payload of station.registered.
type StationRegisteredData struct {
	StationKey      string `json:"station_key"`
	StationId       string `json:"station_id"`
	SecurityProfile int    `json:"security_profile"`
}

// StationConnectedData is the payload of station.connected: a websocket of the station
// opened on a gateway.
type StationConnectedData struct {
	StationKey   string    `json:"station_key"`
	StationId    string    `json:"station_id"`
	OcppVersion  string    `json:"ocpp_version"` // "ocpp1.6" | "ocpp2.0.1"
	ConnectionId string    `json:"connection_id"`
	ConnectedAt  time.Time `json:"connected_at"` // clock of the gateway
}

// StationDisconnectedData is the payload of station.disconnected.
type StationDisconnectedData struct {
	StationKey   string `json:"station_key"`
	StationId    string `json:"station_id"`
	ConnectionId string `json:"connection_id,omitempty"` // not known for "stale"
	// DisconnectedAt is the time of the gateway, or of the manager for "stale".
	DisconnectedAt time.Time `json:"disconnected_at"`
	Reason         string    `json:"reason"` // "closed" | "ping_timeout" | "gateway_shutdown" | "stale"
	// CloseCode is the websocket close status that the gateway reported, -1 when the
	// socket ended without one.
	CloseCode int `json:"close_code,omitempty"`
}

// ConnectorStatusChangedData is the payload of connector.status_changed: the status or
// the error code of a connector changed.
type ConnectorStatusChangedData struct {
	StationKey      string    `json:"station_key"`
	StationId       string    `json:"station_id"`
	EvseId          int       `json:"evse_id"`      // 1.6: equal to connector_id
	ConnectorId     int       `json:"connector_id"` // 0 = whole station (1.6)
	Status          string    `json:"status"`
	PreviousStatus  string    `json:"previous_status,omitempty"` // empty for the first status
	ErrorCode       string    `json:"error_code"`
	Info            *string   `json:"info,omitempty"`
	VendorId        *string   `json:"vendor_id,omitempty"`
	VendorErrorCode *string   `json:"vendor_error_code,omitempty"`
	Timestamp       time.Time `json:"timestamp"` // station timestamp, else receive time
}

// SessionStartedData is the payload of session.started.
type SessionStartedData struct {
	StationKey        string `json:"station_key"`
	StationId         string `json:"station_id"`
	TransactionId     string `json:"transaction_id"`      // id the transaction is stored with
	OcppTransactionId string `json:"ocpp_transaction_id"` // 1.6 integer as decimal string
	OcppVersion       string `json:"ocpp_version"`
	EvseId            *int   `json:"evse_id,omitempty"`
	ConnectorId       *int   `json:"connector_id,omitempty"`
	// IdToken is the token UID in clear: the events stay on the internal NATS. Consumers
	// that show it to people mask it unless the user may read sensitive data.
	IdToken      string    `json:"id_token"`
	TokenType    string    `json:"token_type"`
	IdTokenGroup *string   `json:"id_token_group,omitempty"`
	AuthStatus   string    `json:"auth_status"` // idTagInfo status returned to the station
	StartedAt    time.Time `json:"started_at"`
	MeterStartWh *int64    `json:"meter_start_wh,omitempty"`
	// ReservationId is the reservation that the station says the session terminates.
	ReservationId *int `json:"reservation_id,omitempty"`
	// TariffId and TariffVersion are the tariff version that the session is charged
	// with, and TariffSource the rule that chose it (the sources of the package tariffs).
	// A session without a tariff has only the source. All three are left out when the
	// tariff of the session was not chosen at its start.
	TariffId      *string `json:"tariff_id,omitempty"`
	TariffVersion *int    `json:"tariff_version,omitempty"`
	TariffSource  *string `json:"tariff_source,omitempty"`
}

// SessionCost is what a session costs with its tariff, in session.updated (the cost so
// far, Final false) and session.completed (the cost of the session, Final true). The
// amounts are the total of the price without and with VAT. TariffId and TariffVersion
// are the tariff version that the session was rated with; they are left out for a session
// without a tariff, which was rated with the price of the manager for such sessions.
// EnergyWh, ChargingS and ParkingS are the energy and the charging and idle time, in
// seconds, that the cost is for.
type SessionCost struct {
	Currency      string       `json:"currency"`
	ExclVat       money.Amount `json:"excl_vat"`
	InclVat       money.Amount `json:"incl_vat"`
	Final         bool         `json:"final"`
	TariffId      *string      `json:"tariff_id,omitempty"`
	TariffVersion *int         `json:"tariff_version,omitempty"`
	EnergyWh      int64        `json:"energy_wh"`
	ChargingS     int64        `json:"charging_s"`
	ParkingS      int64        `json:"parking_s"`
}

// SessionUpdatedData is the payload of session.updated: the newest readings that a
// meter values message reported for a session.
type SessionUpdatedData struct {
	StationKey        string    `json:"station_key"`
	StationId         string    `json:"station_id"`
	TransactionId     string    `json:"transaction_id"`
	OcppTransactionId string    `json:"ocpp_transaction_id"`
	EvseId            *int      `json:"evse_id,omitempty"`
	ConnectorId       *int      `json:"connector_id,omitempty"`
	SampledAt         time.Time `json:"sampled_at"`          // time of the newest meter value
	MeterWh           *int64    `json:"meter_wh,omitempty"`  // latest energy register
	EnergyWh          *int64    `json:"energy_wh,omitempty"` // meter_wh − meter_start_wh
	PowerW            *float64  `json:"power_w,omitempty"`   // latest Power.Active.Import (kW × 1000)
	SocPercent        *float64  `json:"soc_percent,omitempty"`
	// Cost is the cost so far, when it was worked out with this message: not with every
	// message, and never for a session without a price.
	Cost *SessionCost `json:"cost,omitempty"`
}

// SessionCompletedData is the payload of session.completed.
type SessionCompletedData struct {
	StationKey        string `json:"station_key"`
	StationId         string `json:"station_id"`
	TransactionId     string `json:"transaction_id"`
	OcppTransactionId string `json:"ocpp_transaction_id"`
	EvseId            *int   `json:"evse_id,omitempty"`
	ConnectorId       *int   `json:"connector_id,omitempty"`
	// IdToken is the token UID in clear: the events stay on the internal NATS. Consumers
	// that show it to people mask it unless the user may read sensitive data.
	IdToken      string     `json:"id_token"`
	TokenType    string     `json:"token_type"`
	IdTokenGroup *string    `json:"id_token_group,omitempty"`
	StartedAt    *time.Time `json:"started_at,omitempty"`
	StoppedAt    time.Time  `json:"stopped_at"`
	DurationS    *int64     `json:"duration_s,omitempty"`
	MeterStartWh *int64     `json:"meter_start_wh,omitempty"`
	MeterStopWh  *int64     `json:"meter_stop_wh,omitempty"`
	EnergyWh     *int64     `json:"energy_wh,omitempty"`
	StopReason   string     `json:"stop_reason"`
	// Cost is the cost of the session; left out for a session without a price, and when
	// the cost could not be worked out in time.
	Cost *SessionCost `json:"cost,omitempty"`
}

// CommandCompletedData is the payload of command.completed, which the dispatcher of the
// commands to the stations emits each time a command reaches a final status: accepted,
// rejected, failed, timeout or cancelled. A result that arrives after the command timed
// out moves it once more, to accepted, rejected or failed, with Late set.
type CommandCompletedData struct {
	CommandId        string          `json:"command_id"`
	StationKey       string          `json:"station_key"`
	StationId        string          `json:"station_id"`
	Action           string          `json:"action"`
	Status           string          `json:"status"` // final status of the command
	ErrorCode        string          `json:"error_code,omitempty"`
	ErrorDescription string          `json:"error_description,omitempty"`
	Result           json.RawMessage `json:"result,omitempty"` // CallResult payload
	CompletedAt      time.Time       `json:"completed_at"`
	OrgId            string          `json:"org_id"`
	OcppVersion      string          `json:"ocpp_version"` // "ocpp1.6" | "ocpp2.0.1"
	Actor            *string         `json:"actor,omitempty"`
	Jti              *string         `json:"jti,omitempty"` // of the token that created the command
	CreatedAt        time.Time       `json:"created_at"`
	SentAt           *time.Time      `json:"sent_at,omitempty"`
	Late             bool            `json:"late"`
}

// CommandProgressData is the payload of command.progress, which follows a command that
// its station accepted to its effect: the transaction that a remote start began, the
// end of the transaction that a remote stop asked for, the connector status that a
// change of availability led to. One event per change of the progress.
type CommandProgressData struct {
	CommandId  string `json:"command_id"`
	OrgId      string `json:"org_id"`
	StationId  string `json:"station_id"`
	StationKey string `json:"station_key"`
	Action     string `json:"action"`
	Status     string `json:"status"` // status of the command, accepted
	// Progress is the progress as stored on the command, e.g.
	// {"state":"transaction_started","transactionId":"…","ocppTransactionId":42,"connectorId":1}.
	Progress   json.RawMessage `json:"progress"`
	ProgressAt time.Time       `json:"progress_at"`
}

// LocationUpdatedData is the payload of location.updated: a location, an EVSE at it or a
// connector of such an EVSE was created, changed or deleted. Change is what happened to
// the connector when ConnectorUid is set, otherwise to the EVSE when EvseUid is set,
// otherwise to the location. The location fields are those that the location has after
// the change (before it, for a location that was deleted).
type LocationUpdatedData struct {
	LocationId   string `json:"location_id"`
	OcpiId       string `json:"ocpi_id"`
	PartyRef     string `json:"party_ref"`
	Change       string `json:"change"` // LocationChange*
	EvseUid      string `json:"evse_uid,omitempty"`
	ConnectorUid string `json:"connector_uid,omitempty"`
	// Publish is whether the location is published through OCPI, and PublishChanged
	// whether the change turned it on or off.
	Publish        bool `json:"publish"`
	PublishChanged bool `json:"publish_changed"`
}

// StationDecommissionedData is the payload of station.decommissioned: the station was
// taken out of service. Its EVSEs are REMOVED, it can no longer connect, and its record
// is kept. LocationId is the location of the station and Reason the reason given for the
// decommissioning, both null when there is none; Actor is who decommissioned it.
type StationDecommissionedData struct {
	StationKey string  `json:"station_key"`
	StationId  string  `json:"station_id"`
	LocationId *string `json:"location_id"`
	Reason     *string `json:"reason"`
	Actor      string  `json:"actor"`
}

// StationPendingData is the payload of station.pending: a station that is not registered
// connected, booted and waits for approval; it cannot charge until then. It is emitted at
// the first BootNotification of the station while it is pending. Vendor, model and the
// optional fields are what the station reported in that BootNotification; FirstSeenAt,
// Transport ("ws" | "wss") and Credential ("open" | "onboarding_password" |
// "pending_password") are those of its connections.
type StationPendingData struct {
	StationKey      string    `json:"station_key"`
	StationId       string    `json:"station_id"`
	Vendor          string    `json:"vendor"`
	Model           string    `json:"model"`
	SerialNumber    *string   `json:"serial_number,omitempty"`
	FirmwareVersion *string   `json:"firmware_version,omitempty"`
	Iccid           *string   `json:"iccid,omitempty"`
	Imsi            *string   `json:"imsi,omitempty"`
	FirstSeenAt     time.Time `json:"first_seen_at"`
	Transport       string    `json:"transport"`
	Credential      string    `json:"credential"`
}

// StationApprovedData is the payload of station.approved: an operator approved a pending
// station, which is active now and may charge. LocationId is where it is,
// EvseCount and ConnectorCount what it was given; PasswordMode is how its password was
// set (PasswordMode*) and SharedCredentials whether it is the onboarding password of the
// tenant. Actor is who approved it.
type StationApprovedData struct {
	StationKey        string `json:"station_key"`
	StationId         string `json:"station_id"`
	LocationId        string `json:"location_id"`
	EvseCount         int    `json:"evse_count"`
	ConnectorCount    int    `json:"connector_count"`
	PasswordMode      string `json:"password_mode"`
	SharedCredentials bool   `json:"shared_credentials"`
	Actor             string `json:"actor"`
}

// StationApprovalFailedData is the payload of station.approval_failed: a pending station
// did not take the new password of its approval, and stays pending. CommandId is the
// command that sent the password; Result is what came of it: the status the station
// answered (e.g. "Rejected", "NotSupported"), the error code of its CallError, "timeout"
// or "cancelled"; Error describes it, or is null.
type StationApprovalFailedData struct {
	StationKey string  `json:"station_key"`
	StationId  string  `json:"station_id"`
	CommandId  string  `json:"command_id"`
	Result     string  `json:"result"`
	Error      *string `json:"error"`
}

// StationRejectedData is the payload of station.rejected: an operator refused a pending
// station, which is decommissioned and can no longer connect. Reason is the reason given,
// or null; Actor is who rejected it.
type StationRejectedData struct {
	StationKey string  `json:"station_key"`
	StationId  string  `json:"station_id"`
	Reason     *string `json:"reason"`
	Actor      string  `json:"actor"`
}

// StationTransferredData is the payload of station.transferred: a charge station moved
// from one org to another, with its EVSEs and their connectors, and with its location
// when LocationMoved. It is emitted in both orgs. The station key does not change; the
// history of the station (transactions, meter values) stays with the old org.
// LocationId is where the station and its EVSEs are now (null without a location),
// ClearedTariffRefs the tariffs of the old org that the connectors, and the location
// when it moved, lost, Reason the reason given (or null) and Actor who transferred the
// station.
type StationTransferredData struct {
	StationKey        string   `json:"station_key"`
	StationId         string   `json:"station_id"`
	FromOrgId         string   `json:"from_org_id"`
	ToOrgId           string   `json:"to_org_id"`
	LocationId        *string  `json:"location_id"`
	LocationMoved     bool     `json:"location_moved"`
	EvsesMoved        int      `json:"evses_moved"`
	ConnectorsMoved   int      `json:"connectors_moved"`
	ClearedTariffRefs []string `json:"cleared_tariff_refs"`
	Actor             string   `json:"actor"`
	Reason            *string  `json:"reason"`
}

// CdrToken is the token of a session in the CDR events: its UID in clear (the events stay
// on the internal NATS), its OCPI type and contract id, and the party that issued it,
// which is empty for a token that the token store does not have.
type CdrToken struct {
	Uid         string `json:"uid"`
	Type        string `json:"type"` // AD_HOC_USER | APP_USER | OTHER | RFID
	ContractId  string `json:"contract_id"`
	CountryCode string `json:"country_code"`
	PartyId     string `json:"party_id"`
}

// CdrCreatedData is the payload of cdr.created: a CDR was stored, which never changes
// afterwards. It is emitted in the org of the CDR, which is the org of its transaction,
// also when the charge station has moved to another org since.
//
// Revision is 0 and FinancialType "DEBIT" for the first CDR of a transaction;
// CreditReferenceId is the CDR that a credit CDR takes back, and null otherwise.
// PartyRef is the party of the org that the location of the session belongs to, and
// CountryCode and PartyId its OCPI ids; LocationId and EvseUid are the location and the
// EVSE in the asset model. All five are null when they are not known. TotalCost is the
// total without and with VAT in Currency, TotalEnergyKwh the energy and
// TotalParkingTimeH the idle time in hours, to 4 decimals. Unpriced says that the cost of
// zero is not a price: the session had no tariff, or could not be rated.
type CdrCreatedData struct {
	CdrId             string      `json:"cdr_id"`
	OcpiId            string      `json:"ocpi_id"`
	Revision          int         `json:"revision"`
	FinancialType     string      `json:"financial_type"` // "DEBIT" | "CREDIT"
	CreditReferenceId *string     `json:"credit_reference_id"`
	PartyRef          *string     `json:"party_ref"`
	CountryCode       *string     `json:"country_code"`
	PartyId           *string     `json:"party_id"`
	StationKey        string      `json:"station_key"`
	StationId         string      `json:"station_id"`
	TransactionId     string      `json:"transaction_id"`
	LocationId        *string     `json:"location_id"`
	EvseUid           *string     `json:"evse_uid"`
	StartDateTime     time.Time   `json:"start_date_time"`
	EndDateTime       time.Time   `json:"end_date_time"`
	Token             CdrToken    `json:"token"`
	Currency          string      `json:"currency"`
	TotalCost         money.Price `json:"total_cost"`
	TotalEnergyKwh    float64     `json:"total_energy_kwh"`
	TotalParkingTimeH float64     `json:"total_parking_time_h"`
	Unpriced          bool        `json:"unpriced"`
}

// CdrCorrectedData is the payload of cdr.corrected: a CDR was corrected. The CDR itself
// stays as it was; a credit CDR takes it back and, unless the correction only takes back,
// a new debit CDR charges the session again. It is emitted in the org of the CDRs, in the
// database transaction that stores them, after the cdr.created events of the new CDRs.
//
// OriginalCdrId is the CDR that was corrected, CreditCdrId the credit CDR and DebitCdrId
// the new debit CDR, which is null for a correction that only takes back. OriginalTotal is
// the total of the corrected CDR, NewTotal that of the new debit CDR (zero without one),
// and Delta the new total less the original one: negative when the session got cheaper.
// All three are amounts without and with VAT in Currency. Mode is "rerate", "manual" or
// "credit_only", Reason the reason that was given and Actor who asked for the correction.
// Token is the token of the session as the CDR recorded it, and Adhoc says whether the
// session is one of ad hoc payment by that token: its type is AD_HOC_USER, or its issuer
// is one of the parties of ad hoc payment of the tenant. No money is moved by the manager:
// a consumer of the event decides what follows from the correction.
type CdrCorrectedData struct {
	OriginalCdrId string      `json:"original_cdr_id"`
	CreditCdrId   string      `json:"credit_cdr_id"`
	DebitCdrId    *string     `json:"debit_cdr_id"`
	StationKey    string      `json:"station_key"`
	StationId     string      `json:"station_id"`
	TransactionId string      `json:"transaction_id"`
	Currency      string      `json:"currency"`
	OriginalTotal money.Price `json:"original_total"`
	NewTotal      money.Price `json:"new_total"`
	Delta         money.Price `json:"delta"`
	Mode          string      `json:"mode"` // "rerate" | "manual" | "credit_only"
	Reason        string      `json:"reason"`
	Actor         string      `json:"actor"`
	Token         CdrToken    `json:"token"`
	Adhoc         bool        `json:"adhoc"`
}

// LocationUpdated is the location.updated event of a change of the location in the org; an
// empty actor is the one of the context (Emitter).
func LocationUpdated(loc *store.AssetLocation, orgId, change, actor string) Event {
	return Event{
		Type:         TypeLocationUpdated,
		OrgId:        orgId,
		ResourceType: ResourceLocation,
		ResourceId:   loc.Id,
		Actor:        actor,
		Data: LocationUpdatedData{
			LocationId: loc.Id,
			OcpiId:     loc.OcpiId,
			PartyRef:   loc.PartyRef,
			Change:     change,
			Publish:    loc.Publish,
		},
	}
}

// TariffUpdatedData is the payload of tariff.updated: a tariff of an org was created, got
// a new version, got a new name or was deleted. It is emitted in the org of the tariff,
// in the database transaction of the change.
//
// OcpiId is the OCPI id of the tariff and PartyRef the party of the org that publishes
// it. Version is the current version of the tariff after the change: 1 for a new tariff,
// the new version for one that got it, and the version that it had for a tariff that was
// renamed or deleted. Change is "created", "versioned", "renamed" or "deleted". The
// content of the tariff is not in the event: a consumer reads the tariff when it needs
// it. A session that runs keeps the version that it started with.
type TariffUpdatedData struct {
	TariffId string `json:"tariff_id"`
	OcpiId   string `json:"ocpi_id"`
	PartyRef string `json:"party_ref"`
	Version  int    `json:"version"`
	Change   string `json:"change"` // TariffChange*
}

// TariffDeletedData is the payload of tariff.deleted: a tariff of an org was deleted. It
// is emitted in the org of the tariff, in the database transaction of the delete, next to
// tariff.updated with the change "deleted". OcpiId is the OCPI id that the tariff was
// published with and PartyRef the party of the org that published it.
type TariffDeletedData struct {
	TariffId string `json:"tariff_id"`
	OcpiId   string `json:"ocpi_id"`
	PartyRef string `json:"party_ref"`
}

// TenantDefaultTariffChangedData is the payload of tenant.default_tariff_changed: the
// config of a tenant names another default tariff, or none any more. It is emitted in the
// org of the tenant, in the database transaction that stores the config. TariffId is the
// new default tariff and PreviousTariffId the one before, as the configs name them; null
// is none.
type TenantDefaultTariffChangedData struct {
	TariffId         *string `json:"tariff_id"`
	PreviousTariffId *string `json:"previous_tariff_id"`
}

// SessionRuleTriggeredData is the payload of session.rule_triggered: a session rule of an
// org refused a token, warned of a session that comes close to its limit or asked a
// charge station to stop a session. It is emitted in the org of the rule, in the database
// transaction that records the trigger, and once for each trigger: a refusal once for
// each token, period and rule, a stop once for each session and rule (and each again when
// the rule changes between dry run and enforcement). A rule in dry run (DryRun) only
// records what it would do: it refuses and stops nothing.
//
// Kind is the kind of the rule ("energy_limit", "time_limit") and Stage what it did
// ("reject", "warn", "stop": store.SessionRuleStage). StationKey and StationId are the
// charge station, ConnectorId its connector when known, TransactionId the id that the
// transaction is stored with (only for a session that runs), TokenUid the token in clear
// (the events stay on the internal NATS) and LocationId the location of the session, when
// they are known.
//
// An energy limit fills ConsumedWh (the energy that counts against the limit: that of the
// ended sessions of the period, and for a stop also that of the running session), LimitWh,
// the period (PeriodStart, PeriodEnd, in UTC), BudgetMode ("per_token", "shared") and, for
// a shared budget, TokenGroupId. A time limit fills ElapsedS and LimitS. The command that
// asks the charge station to stop a session is not in the event: it is recorded with the
// trigger, and a consumer of the event follows it with command.completed.
type SessionRuleTriggeredData struct {
	RuleId        string     `json:"rule_id"`
	OrgId         string     `json:"org_id"`
	Kind          string     `json:"kind"`
	Stage         string     `json:"stage"` // "reject" | "warn" | "stop"
	DryRun        bool       `json:"dry_run"`
	StationKey    string     `json:"station_key"`
	StationId     string     `json:"station_id"`
	ConnectorId   *int       `json:"connector_id,omitempty"`
	TransactionId *string    `json:"transaction_id,omitempty"`
	TokenUid      *string    `json:"token_uid,omitempty"`
	LocationId    *string    `json:"location_id,omitempty"`
	ConsumedWh    *int64     `json:"consumed_wh,omitempty"`
	LimitWh       *int64     `json:"limit_wh,omitempty"`
	PeriodStart   *time.Time `json:"period_start,omitempty"`
	PeriodEnd     *time.Time `json:"period_end,omitempty"`
	BudgetMode    *string    `json:"budget_mode,omitempty"`    // "per_token" | "shared"
	TokenGroupId  *string    `json:"token_group_id,omitempty"` // shared budgets
	ElapsedS      *int64     `json:"elapsed_s,omitempty"`      // time limits
	LimitS        *int64     `json:"limit_s,omitempty"`        // time limits
	OccurredAt    time.Time  `json:"occurred_at"`
}

// PkiIntermediateRotatedData is the payload of pki.intermediate_rotated: an org got a new
// signing intermediate of its station CA, which signs the certificates of its charge
// stations from now on. It is the first one of the org or the next generation, after a
// rotation or a revocation. It is emitted in the org of the CA, in the database
// transaction that stores the intermediate.
//
// AnchorId is the id of the intermediate as a trust anchor of the org, Generation counts
// the intermediates of the org (1, 2, ...), FingerprintSHA256 is the SHA-256 of the
// certificate in lowercase hex and NotAfter the end of its validity. Reason says why:
// "created" (the first one), "expiring" (the one before expires soon), "issuing_ca_changed"
// (the platform has a new issuing CA), "revoked" (the one before was revoked), "manual",
// or the text that an operator gave. The certificate is not in the event: the trust
// anchors of the org have it. The intermediate that signed before stays a trust anchor
// until it expires, unless it was revoked.
type PkiIntermediateRotatedData struct {
	OrgId             string    `json:"org_id"`
	AnchorId          string    `json:"anchor_id"`
	Generation        int       `json:"generation"`
	FingerprintSHA256 string    `json:"fingerprint_sha256"`
	NotAfter          time.Time `json:"not_after"`
	Reason            string    `json:"reason"`
}

// PkiCertificateIssuedData is the payload of pki.certificate_issued: the station PKI of an
// org signed a certificate for one of its charge stations, with the CA of the org (the
// charge station certificate provider tenant_local). It is emitted in the org of the CA,
// in the database transaction that records the certificate in the register of the issued
// certificates, before the certificate is handed to the charge station: a certificate that
// is not recorded is never handed out.
//
// StationKey and StationId are the charge station that asked for it, SerialNumber the
// serial number of the certificate in lowercase hex without leading zeros, and
// IssuerFingerprintSHA256 the SHA-256 of the certificate of the CA that signed it: the
// two together name the certificate in the revoked certificates of the org.
// FingerprintSHA256 is the SHA-256 of the certificate itself, NotBefore and NotAfter its
// validity. The certificate is not in the event.
type PkiCertificateIssuedData struct {
	OrgId                   string    `json:"org_id"`
	StationKey              string    `json:"station_key"`
	StationId               string    `json:"station_id"`
	SerialNumber            string    `json:"serial_number"`
	IssuerFingerprintSHA256 string    `json:"issuer_fingerprint_sha256"`
	FingerprintSHA256       string    `json:"fingerprint_sha256"`
	NotBefore               time.Time `json:"not_before"`
	NotAfter                time.Time `json:"not_after"`
}

// PkiCertificateRevokedData is the payload of pki.certificate_revoked: a certificate that
// the station PKI of an org issued to one of its charge stations was revoked. It is
// emitted in the org of the certificate, in the database transaction that records the
// revocation. The gateway refuses the certificate when the charge station connects again,
// once it has read the trust of the org again; a connection that is open is not closed.
//
// The fields that name the certificate are those of pki.certificate_issued. Reason is why
// it was revoked ("keyCompromise", "cessationOfOperation", "superseded", "unspecified"),
// RevokedAt when, and RevokedBy who: the subject of the caller, followed by ";act=" and
// whoever acted as the subject when somebody did.
type PkiCertificateRevokedData struct {
	OrgId                   string    `json:"org_id"`
	StationKey              string    `json:"station_key"`
	StationId               string    `json:"station_id"`
	SerialNumber            string    `json:"serial_number"`
	IssuerFingerprintSHA256 string    `json:"issuer_fingerprint_sha256"`
	FingerprintSHA256       string    `json:"fingerprint_sha256"`
	NotBefore               time.Time `json:"not_before"`
	NotAfter                time.Time `json:"not_after"`
	Reason                  string    `json:"reason"`
	RevokedAt               time.Time `json:"revoked_at"`
	RevokedBy               string    `json:"revoked_by"`
}

// TenantExportCompletedData is the payload of tenant.export_completed: the export of the
// data of a tenant that was asked for through the control plane is written. It is emitted
// in the org of the tenant; its resource is the job.
//
// FileId is the record of the file in the file store, ObjectKey where its content is in
// the object store, Sha256 the SHA-256 of the file in lowercase hex and SizeBytes its
// size. Counts is the number of rows per dataset, Masked whether the identifiers of
// tokens are masked in it, and ExpiresAt when the file is deleted. There is no URL in the
// event: the job of the control plane gives one, to who may ask for it.
type TenantExportCompletedData struct {
	JobId     string           `json:"job_id"`
	OrgId     string           `json:"org_id"`
	FileId    string           `json:"file_id"`
	ObjectKey string           `json:"object_key"`
	Sha256    string           `json:"sha256"`
	SizeBytes int64            `json:"size_bytes"`
	Counts    map[string]int64 `json:"counts"`
	Masked    bool             `json:"masked"`
	ExpiresAt *time.Time       `json:"expires_at,omitempty"`
}

// TenantExportFailedData is the payload of tenant.export_failed: the export of the data
// of a tenant ended without a file. It is emitted in the org of the tenant; its resource
// is the job. Error says why in words that hold no secret and no data of the tenant. A
// new request makes a new job.
type TenantExportFailedData struct {
	JobId string `json:"job_id"`
	OrgId string `json:"org_id"`
	Error string `json:"error"`
}

// TenantArchiveCompletedData is the payload of tenant.archive_completed: the legal archive
// of a cancelled tenant that was asked for through the control plane is written to the
// object store of the legal archive, where it cannot be changed or deleted until
// RetainUntil. It is emitted in the org of the tenant; its resource is the job.
//
// ManifestKey is where the manifest of the archive is in the bucket of the legal archive;
// the manifest names the other files, which are beside it. Sha256 is the SHA-256 of the
// manifest in lowercase hex and SizeBytes its size. Counts is the number of rows per file
// of the archive: cdrs, sessions and tariff_versions. There is no URL in the event, and
// not the reason that the request gave.
type TenantArchiveCompletedData struct {
	JobId       string           `json:"job_id"`
	OrgId       string           `json:"org_id"`
	ManifestKey string           `json:"manifest_key"`
	Sha256      string           `json:"sha256"`
	SizeBytes   int64            `json:"size_bytes"`
	RetainUntil time.Time        `json:"retain_until"`
	Counts      map[string]int64 `json:"counts"`
}

// TenantArchiveFailedData is the payload of tenant.archive_failed: the legal archive of a
// tenant ended without a manifest, so there is no archive. It is emitted in the org of the
// tenant; its resource is the job. Error says why in words that hold no secret and no data
// of the tenant. Nothing is deleted: what was written before it failed stays in the bucket
// until its retention ends, and no job points to it. A new request makes a new job.
type TenantArchiveFailedData struct {
	JobId string `json:"job_id"`
	OrgId string `json:"org_id"`
	Error string `json:"error"`
}

// TenantPurgedData is the payload of tenant.purged: the data of a cancelled tenant whose
// legal archive is complete was deleted, as it was asked for through the control plane.
// It is emitted in the org of the tenant; its resource is the job. It cannot be undone.
//
// Counts is the number of rows that were deleted per dataset, and per table for the
// tables that are no dataset: cdrs for the CDRs, legacy_sessions for the sessions without
// an org of their own that went with their CDRs, and file_objects for the files whose
// content was deleted from the file store. The legal archive is not touched. The event
// itself stays in the outbox until it is published and goes with the retention of the
// outbox.
type TenantPurgedData struct {
	JobId  string           `json:"job_id"`
	OrgId  string           `json:"org_id"`
	Counts map[string]int64 `json:"counts"`
}

// TenantPurgeFailedData is the payload of tenant.purge_failed: a purge of a tenant ended
// without the tenant being purged. It is emitted in the org of the tenant; its resource
// is the job. Error says why: the code with which the purge was refused when the job
// found that it may not run (as tenant_not_cancelled or archive_stale; nothing was
// deleted then and the tenant is cancelled as before), or words that hold no secret and
// no data of the tenant. A purge that failed after it began to delete leaves the tenant
// purging; a new request goes on with it.
type TenantPurgeFailedData struct {
	JobId string `json:"job_id"`
	OrgId string `json:"org_id"`
	Error string `json:"error"`
}

// OcpiPeerRoleData is a role of the peer of an OCPI connection.
type OcpiPeerRoleData struct {
	Role        string `json:"role"`
	CountryCode string `json:"country_code"`
	PartyId     string `json:"party_id"`
}

// OcpiConnectionEstablishedData is the payload of ocpi.connection.established: an OCPI
// connection of a CPO party of the org was registered (Reason "registered", by the peer's
// POST /credentials or by our registration with the peer), or its credentials changed
// (Reason "updated": the peer's PUT /credentials or a rotation of the tokens by us). It
// is emitted in the org of the party; its resource is the connection. PartyRef is the id
// of our party, PartyCode its country code and party id ("DEACM"), PeerName the name
// that the platform gave the connection. No token is part of it.
type OcpiConnectionEstablishedData struct {
	ConnectionId string             `json:"connection_id"`
	PartyRef     string             `json:"party_ref"`
	PartyCode    string             `json:"party_code"`
	PeerName     string             `json:"peer_name"`
	Kind         string             `json:"kind"`    // direct | hub | internal
	Purpose      string             `json:"purpose"` // roaming | adhoc
	Version      string             `json:"version"`
	PeerRoles    []OcpiPeerRoleData `json:"peer_roles"`
	InitiatedBy  string             `json:"initiated_by"` // peer | us
	Reason       string             `json:"reason"`       // registered | updated
}

// OcpiConnectionFailedData is the payload of ocpi.connection.failed: our registration
// with a peer failed, and the connection is kept as failed. Error says why in words that
// hold no token.
type OcpiConnectionFailedData struct {
	ConnectionId string `json:"connection_id"`
	PartyRef     string `json:"party_ref"`
	PartyCode    string `json:"party_code"`
	PeerName     string `json:"peer_name"`
	Kind         string `json:"kind"`
	Error        string `json:"error"`
}

// OcpiConnectionClosedData is the payload of ocpi.connection.closed: an OCPI connection
// was closed, by the peer (DELETE /credentials) or by us (through the API).
type OcpiConnectionClosedData struct {
	ConnectionId string `json:"connection_id"`
	PartyRef     string `json:"party_ref"`
	PartyCode    string `json:"party_code"`
	PeerName     string `json:"peer_name"`
	By           string `json:"by"` // peer | us
}

// OcpiModuleSyncFailedData is the payload of ocpi.module.sync_failed: a push of an object
// of a module to the peer of an OCPI connection failed for good, or the pushes of the
// module failed ConsecutiveFailures times in a row. It is emitted in the org of the party;
// its resource is the connection. Error says why in words that hold no token.
type OcpiModuleSyncFailedData struct {
	ConnectionId        string `json:"connection_id"`
	PartyRef            string `json:"party_ref"`
	Module              string `json:"module"`
	Direction           string `json:"direction"` // push
	ObjectKey           string `json:"object_key"`
	ConsecutiveFailures int    `json:"consecutive_failures"`
	Error               string `json:"error"`
}
