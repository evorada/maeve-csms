// SPDX-License-Identifier: Apache-2.0

package inmemory

import (
	"context"
	"fmt"
	"math"
	"sort"
	"strings"
	"sync"
	"time"

	"golang.org/x/exp/maps"
	"golang.org/x/exp/slices"
	"k8s.io/utils/clock"

	"github.com/thoughtworks/maeve-csms/manager/store"
)

// Store is an in-memory implementation of the store.Engine interface. As everything
// is stored in memory it is not stateless and cannot be used if running >1 manager
// instances. It is primarily provided to support unit testing.
type Store struct {
	sync.Mutex
	clock                            clock.PassiveClock
	chargeStationAuth                map[string]*store.ChargeStationAuth
	chargeStationSettings            map[string]*store.ChargeStationSettings
	chargeStationInstallCertificates map[string]*store.ChargeStationInstallCertificates
	chargeStationRuntimeDetails      map[string]*store.ChargeStationRuntimeDetails
	chargeStationTriggerMessage      map[string]*store.ChargeStationTriggerMessage
	chargeStationDataTransfer        map[string]*store.ChargeStationDataTransfer
	chargeStationClearCache          map[string]*store.ChargeStationClearCache
	chargeStationChangeAvailability  map[string]*store.ChargeStationChangeAvailability
	chargeStationCertificateQuery    map[string]*store.ChargeStationCertificateQuery
	chargeStationCertificateDeletion map[string]*store.ChargeStationCertificateDeletion
	remoteStartTransactionRequests   map[string]*store.RemoteStartTransactionRequest
	remoteStopTransactionRequests    map[string]*store.RemoteStopTransactionRequest
	tokens                           map[string]*tokenEntry
	tokenSeq                         uint64
	transactions                     map[string]*store.Transaction
	ocpp16TransactionSeq             int
	certificates                     map[certificateKey]string
	registrations                    map[string]*store.OcpiRegistration
	partyDetails                     map[string]*store.OcpiParty
	locations                        map[string]*store.Location
	chargingProfiles                 map[chargingProfileKey]*store.ChargingProfile
	firmwareUpdateStatus             map[string]*store.FirmwareUpdateStatus
	firmwareUpdateRequests           map[string]*store.FirmwareUpdateRequest
	diagnosticsStatus                map[string]*store.DiagnosticsStatus
	publishFirmwareStatus            map[string]*store.PublishFirmwareStatus
	logStatus                        map[string]*store.LogStatus
	localAuthListVersions            map[string]int
	localAuthListEntries             map[string]map[string]*store.LocalAuthListEntry
	reservations                     map[int]*store.Reservation
	meterValues                      map[meterValueKey][]storedMeterValue
	displayMessages                  map[string]map[int]*store.DisplayMessage
	resetRequests                    map[string]*store.ResetRequest
	unlockConnectorRequests          map[string]*store.UnlockConnectorRequest
	diagnosticsRequests              map[string]*store.DiagnosticsRequest
	logRequests                      map[string]*store.LogRequest
	connectorStatuses                map[string]map[evseConnector]*store.ConnectorStatus
	chargeStationStatuses            map[string]*store.ChargeStationStatus
	variableMonitoring               map[string]map[int]*store.VariableMonitoringConfig
	variableMonitoringNextId         int
	chargeStationEvents              map[string][]*store.ChargeStationEvent
	chargeStationEventNextId         int
	deviceReports                    map[string][]*store.DeviceReport
	deviceReportNextId               int
	tenants                          map[string]*store.Tenant // by org id
	tenantsByHost                    map[string]string        // hostname to org id
	tenantsByOrgKey                  map[string]string        // org key to org id
	tenantsBySlug                    map[string]string        // slug to org id
	outbox                           []*store.OutboxEvent     // in Seq order
	outboxSeq                        int64
	outboxPublishedSeq               int64
	relayMu                          sync.Mutex // held by the relay batch that runs
	// commands by the canonical text of their id (see commandKey)
	commands map[string]*store.Command
	// the asset model by the canonical text of the ids (see assetKey); EVSEs are stored
	// without their connectors
	assetLocations  map[string]*store.AssetLocation
	assetEvses      map[string]*store.AssetEvse
	assetConnectors map[string]*store.AssetConnector
	// the registry records by station key, without their org (the org of the auth
	// details) and runtime details (chargeStationRuntimeDetails)
	chargeStations map[string]*store.ChargeStation
	// the tariffs by the canonical text of their id, without their current version, and
	// the versions of each tariff in the order of their numbers (version n at index n-1)
	tariffs        map[string]*store.Tariff
	tariffVersions map[string][]*store.TariffVersion
	// the token groups by the canonical text of their id; the tokens of a group name it
	// (Token.TokenGroupId)
	tokenGroups map[string]*store.TokenGroup
	// the CDRs by the canonical text of their id
	cdrs map[string]*store.Cdr
	// the session rules and the events of the rules by the canonical text of their id,
	// and the id of the event that a rule has for a dedupe key (see sessionRuleDedupeKey)
	sessionRules          map[string]*store.SessionRule
	sessionRuleEvents     map[string]*store.SessionRuleEvent
	sessionRuleDedupeKeys map[string]string
	// the newest entries of the message log, and the id of the last entry
	messageLog    messageLogRing
	messageLogSeq int64
	// the status history by station key, in the order in which the entries were appended,
	// and the id of the last entry
	statusHistory    map[string][]*store.StatusHistoryEntry
	statusHistorySeq int64
	// the rows of the presence ledger by their key
	connectorPresence map[presenceKey]*store.ConnectorPresenceDay
	// the device model by station key, then by DeviceModelKey.String()
	deviceModel map[string]map[string]*store.DeviceModelVariable
	// the report requests of the device model by station key, then by request id
	deviceModelRequests map[string]map[int]*store.DeviceModelReportRequest
	// the station PKI: the issuing CAs and the trust anchors (of every org) by the
	// canonical text of their id, the issued certificates by org and serial number, and
	// the lock of the CA of each org (see WithTenantCALock)
	issuingCAs         map[string]*store.PlatformIssuingCA
	trustAnchors       map[string]*store.TrustAnchor
	issuedCertificates map[issuedCertificateKey]*store.IssuedCertificate
	tenantCALocks      map[string]chan struct{}
	// the file records by the canonical text of their id, the id of the file that has an
	// object key, the file credentials by the canonical text of their id, and the id of
	// the credential that has a user name
	files                   map[string]*store.FileRecord
	fileObjectKeys          map[string]string
	fileCredentials         map[string]*store.FileCredential
	fileCredentialUsernames map[string]string
	// the jobs on the data of the tenants by the canonical text of their id
	tenantDataJobs map[string]*store.TenantDataJob
	// the multi-party OCPI data: the parties by id; the connections, and their module
	// syncs and hub parties, by the canonical text of the connection id; the push queue
	// by id, and the id of the last item; the location index by location id
	ocpiParties        map[string]*store.OcpiTenantParty
	ocpiConnections    map[string]*store.OcpiConnection
	ocpiModuleSyncs    map[string]map[ocpiModuleSyncKey]*store.OcpiModuleSync
	ocpiHubParties     map[string]map[ocpiHubPartyKey]*store.OcpiHubParty
	ocpiPushes         map[int64]*store.OcpiPushItem
	ocpiPushSeq        int64
	ocpiLocationIndex  map[string]*store.OcpiLocationIndexEntry
	ocpiAuthorizations map[string]*store.OcpiAuthorization
	ocpiSessions       map[string]*store.OcpiSessionRecord
	ocpiCdrs           map[string]*store.OcpiCdrRecord
	ocpiTokens         map[ocpiTokenKey]*store.OcpiToken
	ocpiCommands       map[string]*store.OcpiCommand
	ocpiReservations   map[ocpiReservationKey]*store.OcpiReservation
	ocppReservationSeq int
}

// Option configures a Store.
type Option func(*Store)

// DefaultMessageLogCapacity is how many entries of the message log a Store keeps unless
// WithMessageLogCapacity says otherwise.
const DefaultMessageLogCapacity = 10_000

// WithMessageLogCapacity sets how many entries of the message log the store keeps: once
// it holds that many, each new entry replaces the oldest one. n must be at least 1.
func WithMessageLogCapacity(n int) Option {
	if n < 1 {
		panic(fmt.Sprintf("inmemory: the message log capacity must be at least 1, got %d", n))
	}
	return func(s *Store) {
		s.messageLog = messageLogRing{capacity: n}
	}
}

func NewStore(clock clock.PassiveClock, opts ...Option) *Store {
	s := &Store{
		clock:                            clock,
		chargeStationAuth:                make(map[string]*store.ChargeStationAuth),
		chargeStationSettings:            make(map[string]*store.ChargeStationSettings),
		chargeStationInstallCertificates: make(map[string]*store.ChargeStationInstallCertificates),
		chargeStationRuntimeDetails:      make(map[string]*store.ChargeStationRuntimeDetails),
		chargeStationTriggerMessage:      make(map[string]*store.ChargeStationTriggerMessage),
		chargeStationDataTransfer:        make(map[string]*store.ChargeStationDataTransfer),
		chargeStationClearCache:          make(map[string]*store.ChargeStationClearCache),
		chargeStationChangeAvailability:  make(map[string]*store.ChargeStationChangeAvailability),
		chargeStationCertificateQuery:    make(map[string]*store.ChargeStationCertificateQuery),
		chargeStationCertificateDeletion: make(map[string]*store.ChargeStationCertificateDeletion),
		remoteStartTransactionRequests:   make(map[string]*store.RemoteStartTransactionRequest),
		remoteStopTransactionRequests:    make(map[string]*store.RemoteStopTransactionRequest),
		tokens:                           make(map[string]*tokenEntry),
		transactions:                     make(map[string]*store.Transaction),
		certificates:                     make(map[certificateKey]string),
		registrations:                    make(map[string]*store.OcpiRegistration),
		partyDetails:                     make(map[string]*store.OcpiParty),
		locations:                        make(map[string]*store.Location),
		chargingProfiles:                 make(map[chargingProfileKey]*store.ChargingProfile),
		firmwareUpdateStatus:             make(map[string]*store.FirmwareUpdateStatus),
		firmwareUpdateRequests:           make(map[string]*store.FirmwareUpdateRequest),
		diagnosticsStatus:                make(map[string]*store.DiagnosticsStatus),
		publishFirmwareStatus:            make(map[string]*store.PublishFirmwareStatus),
		logStatus:                        make(map[string]*store.LogStatus),
		localAuthListVersions:            make(map[string]int),
		localAuthListEntries:             make(map[string]map[string]*store.LocalAuthListEntry),
		reservations:                     make(map[int]*store.Reservation),
		meterValues:                      make(map[meterValueKey][]storedMeterValue),
		displayMessages:                  make(map[string]map[int]*store.DisplayMessage),
		resetRequests:                    make(map[string]*store.ResetRequest),
		unlockConnectorRequests:          make(map[string]*store.UnlockConnectorRequest),
		diagnosticsRequests:              make(map[string]*store.DiagnosticsRequest),
		logRequests:                      make(map[string]*store.LogRequest),
		connectorStatuses:                make(map[string]map[evseConnector]*store.ConnectorStatus),
		chargeStationStatuses:            make(map[string]*store.ChargeStationStatus),
		variableMonitoring:               make(map[string]map[int]*store.VariableMonitoringConfig),
		variableMonitoringNextId:         1,
		chargeStationEvents:              make(map[string][]*store.ChargeStationEvent),
		chargeStationEventNextId:         1,
		deviceReports:                    make(map[string][]*store.DeviceReport),
		deviceReportNextId:               1,
		tenants:                          make(map[string]*store.Tenant),
		tenantsByHost:                    make(map[string]string),
		tenantsByOrgKey:                  make(map[string]string),
		tenantsBySlug:                    make(map[string]string),
		commands:                         make(map[string]*store.Command),
		assetLocations:                   make(map[string]*store.AssetLocation),
		assetEvses:                       make(map[string]*store.AssetEvse),
		assetConnectors:                  make(map[string]*store.AssetConnector),
		chargeStations:                   make(map[string]*store.ChargeStation),
		tariffs:                          make(map[string]*store.Tariff),
		tariffVersions:                   make(map[string][]*store.TariffVersion),
		tokenGroups:                      make(map[string]*store.TokenGroup),
		cdrs:                             make(map[string]*store.Cdr),
		sessionRules:                     make(map[string]*store.SessionRule),
		sessionRuleEvents:                make(map[string]*store.SessionRuleEvent),
		sessionRuleDedupeKeys:            make(map[string]string),
		messageLog:                       messageLogRing{capacity: DefaultMessageLogCapacity},
		statusHistory:                    make(map[string][]*store.StatusHistoryEntry),
		connectorPresence:                make(map[presenceKey]*store.ConnectorPresenceDay),
		deviceModel:                      make(map[string]map[string]*store.DeviceModelVariable),
		deviceModelRequests:              make(map[string]map[int]*store.DeviceModelReportRequest),
		issuingCAs:                       make(map[string]*store.PlatformIssuingCA),
		trustAnchors:                     make(map[string]*store.TrustAnchor),
		issuedCertificates:               make(map[issuedCertificateKey]*store.IssuedCertificate),
		tenantCALocks:                    make(map[string]chan struct{}),
		files:                            make(map[string]*store.FileRecord),
		fileObjectKeys:                   make(map[string]string),
		fileCredentials:                  make(map[string]*store.FileCredential),
		fileCredentialUsernames:          make(map[string]string),
		tenantDataJobs:                   make(map[string]*store.TenantDataJob),
		ocpiParties:                      make(map[string]*store.OcpiTenantParty),
		ocpiConnections:                  make(map[string]*store.OcpiConnection),
		ocpiModuleSyncs:                  make(map[string]map[ocpiModuleSyncKey]*store.OcpiModuleSync),
		ocpiHubParties:                   make(map[string]map[ocpiHubPartyKey]*store.OcpiHubParty),
		ocpiPushes:                       make(map[int64]*store.OcpiPushItem),
		ocpiLocationIndex:                make(map[string]*store.OcpiLocationIndexEntry),
		ocpiAuthorizations:               make(map[string]*store.OcpiAuthorization),
		ocpiSessions:                     make(map[string]*store.OcpiSessionRecord),
		ocpiCdrs:                         make(map[string]*store.OcpiCdrRecord),
		ocpiTokens:                       make(map[ocpiTokenKey]*store.OcpiToken),
		ocpiCommands:                     make(map[string]*store.OcpiCommand),
		ocpiReservations:                 make(map[ocpiReservationKey]*store.OcpiReservation),
	}
	for _, opt := range opts {
		opt(s)
	}
	return s
}

func (s *Store) SetFirmwareUpdateStatus(_ context.Context, chargeStationId string, status *store.FirmwareUpdateStatus) error {
	s.Lock()
	defer s.Unlock()
	status.ChargeStationId = chargeStationId
	s.firmwareUpdateStatus[chargeStationId] = status
	return nil
}

func (s *Store) GetFirmwareUpdateStatus(_ context.Context, chargeStationId string) (*store.FirmwareUpdateStatus, error) {
	s.Lock()
	defer s.Unlock()
	return s.firmwareUpdateStatus[chargeStationId], nil
}

func (s *Store) SetDiagnosticsStatus(_ context.Context, chargeStationId string, status *store.DiagnosticsStatus) error {
	s.Lock()
	defer s.Unlock()
	status.ChargeStationId = chargeStationId
	s.diagnosticsStatus[chargeStationId] = status
	return nil
}

func (s *Store) GetDiagnosticsStatus(_ context.Context, chargeStationId string) (*store.DiagnosticsStatus, error) {
	s.Lock()
	defer s.Unlock()
	return s.diagnosticsStatus[chargeStationId], nil
}

func (s *Store) SetPublishFirmwareStatus(_ context.Context, chargeStationId string, status *store.PublishFirmwareStatus) error {
	s.Lock()
	defer s.Unlock()
	status.ChargeStationId = chargeStationId
	s.publishFirmwareStatus[chargeStationId] = status
	return nil
}

func (s *Store) GetPublishFirmwareStatus(_ context.Context, chargeStationId string) (*store.PublishFirmwareStatus, error) {
	s.Lock()
	defer s.Unlock()
	return s.publishFirmwareStatus[chargeStationId], nil
}

func (s *Store) SetLogStatus(_ context.Context, chargeStationId string, status *store.LogStatus) error {
	s.Lock()
	defer s.Unlock()
	status.ChargeStationId = chargeStationId
	s.logStatus[chargeStationId] = status
	return nil
}

func (s *Store) GetLogStatus(_ context.Context, chargeStationId string) (*store.LogStatus, error) {
	s.Lock()
	defer s.Unlock()
	return s.logStatus[chargeStationId], nil
}

func (s *Store) SetFirmwareUpdateRequest(_ context.Context, chargeStationId string, request *store.FirmwareUpdateRequest) error {
	s.Lock()
	defer s.Unlock()
	request.ChargeStationId = chargeStationId
	s.firmwareUpdateRequests[chargeStationId] = request
	return nil
}

func (s *Store) GetFirmwareUpdateRequest(_ context.Context, chargeStationId string) (*store.FirmwareUpdateRequest, error) {
	s.Lock()
	defer s.Unlock()
	return s.firmwareUpdateRequests[chargeStationId], nil
}

func (s *Store) DeleteFirmwareUpdateRequest(_ context.Context, chargeStationId string) error {
	s.Lock()
	defer s.Unlock()
	delete(s.firmwareUpdateRequests, chargeStationId)
	return nil
}

func (s *Store) ListFirmwareUpdateRequests(_ context.Context, pageSize int, previousChargeStationId string) ([]*store.FirmwareUpdateRequest, error) {
	s.Lock()
	defer s.Unlock()

	ids := maps.Keys(s.firmwareUpdateRequests)
	sort.Strings(ids)

	var requests []*store.FirmwareUpdateRequest
	count := 0
	startIndex := 0
	if previousChargeStationId != "" {
		startIndex = sort.SearchStrings(ids, previousChargeStationId) + 1
	}

	for i := startIndex; i < len(ids) && count < pageSize; i++ {
		requests = append(requests, s.firmwareUpdateRequests[ids[i]])
		count++
	}

	return requests, nil
}

func (s *Store) SetChargeStationAuth(_ context.Context, chargeStationId string, auth *store.ChargeStationAuth) error {
	s.Lock()
	defer s.Unlock()
	// what is stored is a copy: the auth details of the caller are not changed, and what
	// the caller does with them later does not change what is stored
	stored := *auth
	// what is recorded about the OCPP 1.6 security extension of the charge station is
	// kept: the auth details never set it
	stored.Ocpp16SecurityExtension = nil
	if current := s.chargeStationAuth[chargeStationId]; current != nil {
		stored.Ocpp16SecurityExtension = clonePtr(current.Ocpp16SecurityExtension)
		if stored.OrgId == "" {
			// setting the auth details without an org keeps the org of the charge station
			stored.OrgId = current.OrgId
		}
	}
	s.chargeStationAuth[chargeStationId] = &stored
	s.registerChargeStation(chargeStationId)
	return nil
}

// SetOcpp16SecurityExtension records whether the charge station speaks the certificate
// messages of the OCPP 1.6 security extension (nil: not known). A charge station that is
// not registered is store.ErrNotFound: nothing is created for it.
func (s *Store) SetOcpp16SecurityExtension(_ context.Context, chargeStationId string, supported *bool) error {
	s.Lock()
	defer s.Unlock()
	current := s.chargeStationAuth[chargeStationId]
	if current == nil {
		return fmt.Errorf("charge station %s: %w", chargeStationId, store.ErrNotFound)
	}
	// the auth details are handed out as they are stored, so they are replaced, not
	// changed
	updated := *current
	updated.Ocpp16SecurityExtension = clonePtr(supported)
	s.chargeStationAuth[chargeStationId] = &updated
	return nil
}

// orgIdSet returns the orgs of a filter in their canonical form. An org id that is not a
// UUID is an error, as it is for PostgreSQL.
func orgIdSet(orgIds []string) (map[string]bool, error) {
	orgs := make(map[string]bool, len(orgIds))
	for _, orgId := range orgIds {
		id, err := canonicalOrgId(orgId)
		if err != nil {
			return nil, err
		}
		orgs[id] = true
	}
	return orgs, nil
}

// orgIdForStation returns the org that owns a charge station: the org it was registered
// with, or the legacy org when it has none or is not registered. The caller holds the lock.
func (s *Store) orgIdForStation(chargeStationId string) string {
	if auth := s.chargeStationAuth[chargeStationId]; auth != nil && auth.OrgId != "" {
		return auth.OrgId
	}
	return store.LegacyOrgId
}

func (s *Store) LookupChargeStationAuth(_ context.Context, chargeStationId string) (*store.ChargeStationAuth, error) {
	s.Lock()
	defer s.Unlock()
	return s.chargeStationAuth[chargeStationId], nil
}

func (s *Store) UpdateChargeStationSettings(_ context.Context, chargeStationId string, settings *store.ChargeStationSettings) error {
	s.Lock()
	defer s.Unlock()
	set := s.chargeStationSettings[chargeStationId]
	if set == nil {
		set = &store.ChargeStationSettings{
			ChargeStationId: chargeStationId,
			Settings:        make(map[string]*store.ChargeStationSetting, len(settings.Settings)),
		}
		maps.Copy(set.Settings, settings.Settings)
	} else {
		for k, v := range settings.Settings {
			set.Settings[k] = v
		}
	}
	s.chargeStationSettings[chargeStationId] = set
	return nil
}

func (s *Store) DeleteChargeStationSettings(_ context.Context, chargeStationId string) error {
	s.Lock()
	defer s.Unlock()
	delete(s.chargeStationSettings, chargeStationId)
	return nil
}

func (s *Store) DeleteChargeStationSettingKeys(_ context.Context, chargeStationId string, keys []string) error {
	s.Lock()
	defer s.Unlock()
	if set := s.chargeStationSettings[chargeStationId]; set != nil {
		for _, key := range keys {
			delete(set.Settings, key)
		}
	}
	return nil
}

func (s *Store) LookupChargeStationSettings(_ context.Context, chargeStationId string) (*store.ChargeStationSettings, error) {
	s.Lock()
	defer s.Unlock()
	return s.chargeStationSettings[chargeStationId], nil
}

func (s *Store) ListChargeStationSettings(_ context.Context, pageSize int, previousChargeStationId string) ([]*store.ChargeStationSettings, error) {
	s.Lock()
	defer s.Unlock()

	keys := maps.Keys(s.chargeStationSettings)
	sort.Strings(keys)

	i, found := slices.BinarySearch(keys, previousChargeStationId)
	if !found {
		i = 0
	} else {
		i++
	}

	var settings []*store.ChargeStationSettings
	max := int(math.Min(float64(i+pageSize), float64(len(keys))))
	for _, k := range keys[i:max] {
		settings = append(settings, s.chargeStationSettings[k])
	}
	return settings, nil
}

func (s *Store) UpdateChargeStationInstallCertificates(_ context.Context, chargeStationId string, certificates *store.ChargeStationInstallCertificates) error {
	s.Lock()
	defer s.Unlock()
	certs := s.chargeStationInstallCertificates[chargeStationId]
	if certs == nil {
		certs = &store.ChargeStationInstallCertificates{
			ChargeStationId: chargeStationId,
			Certificates:    slices.Clone(certificates.Certificates),
		}
	} else {
		var newCerts []*store.ChargeStationInstallCertificate
		for _, v := range certificates.Certificates {
			matched := false
			for _, c := range certs.Certificates {
				if v.CertificateId == c.CertificateId {
					c.CertificateData = v.CertificateData
					c.CertificateInstallationStatus = v.CertificateInstallationStatus
					c.CertificateType = v.CertificateType
					matched = true
					break
				}
			}
			if !matched {
				newCerts = append(newCerts, v)
			}
		}
		certs.Certificates = append(certs.Certificates, newCerts...)
	}
	s.chargeStationInstallCertificates[chargeStationId] = certs
	return nil
}

func (s *Store) LookupChargeStationInstallCertificates(_ context.Context, chargeStationId string) (*store.ChargeStationInstallCertificates, error) {
	s.Lock()
	defer s.Unlock()
	return s.chargeStationInstallCertificates[chargeStationId], nil
}

func (s *Store) DeleteChargeStationInstallCertificate(_ context.Context, chargeStationId, certificateId string) error {
	s.Lock()
	defer s.Unlock()
	held := s.chargeStationInstallCertificates[chargeStationId]
	if held == nil {
		return nil
	}
	// a new value: a caller of the lookup may still read the old one
	var kept []*store.ChargeStationInstallCertificate
	for _, c := range held.Certificates {
		if c.CertificateId != certificateId {
			kept = append(kept, c)
		}
	}
	if len(kept) == 0 {
		delete(s.chargeStationInstallCertificates, chargeStationId)
		return nil
	}
	s.chargeStationInstallCertificates[chargeStationId] = &store.ChargeStationInstallCertificates{
		ChargeStationId: chargeStationId,
		Certificates:    kept,
	}
	return nil
}

func (s *Store) ListChargeStationInstallCertificates(_ context.Context, pageSize int, previousChargeStationId string) ([]*store.ChargeStationInstallCertificates, error) {
	s.Lock()
	defer s.Unlock()

	keys := maps.Keys(s.chargeStationInstallCertificates)
	sort.Strings(keys)

	i, found := slices.BinarySearch(keys, previousChargeStationId)
	if !found {
		i = 0
	} else {
		i++
	}

	var installCertificates []*store.ChargeStationInstallCertificates
	max := int(math.Min(float64(i+pageSize), float64(len(keys))))
	for _, k := range keys[i:max] {
		installCertificates = append(installCertificates, s.chargeStationInstallCertificates[k])
	}
	return installCertificates, nil
}

func (s *Store) SetChargeStationRuntimeDetails(_ context.Context, chargeStationId string, details *store.ChargeStationRuntimeDetails) error {
	s.Lock()
	defer s.Unlock()
	s.chargeStationRuntimeDetails[chargeStationId] = copyRuntimeDetails(details)
	return nil
}

func (s *Store) LookupChargeStationRuntimeDetails(_ context.Context, chargeStationId string) (*store.ChargeStationRuntimeDetails, error) {
	s.Lock()
	defer s.Unlock()
	return copyRuntimeDetails(s.chargeStationRuntimeDetails[chargeStationId]), nil
}

func (s *Store) SetChargeStationTriggerMessage(ctx context.Context, chargeStationId string, triggerMessage *store.ChargeStationTriggerMessage) error {
	s.Lock()
	defer s.Unlock()
	s.chargeStationTriggerMessage[chargeStationId] = triggerMessage
	return nil
}

func (s *Store) DeleteChargeStationTriggerMessage(ctx context.Context, chargeStationId string) error {
	s.Lock()
	defer s.Unlock()
	delete(s.chargeStationTriggerMessage, chargeStationId)
	return nil
}

func (s *Store) LookupChargeStationTriggerMessage(ctx context.Context, chargeStationId string) (*store.ChargeStationTriggerMessage, error) {
	s.Lock()
	defer s.Unlock()
	return s.chargeStationTriggerMessage[chargeStationId], nil
}

func (s *Store) ListChargeStationTriggerMessages(ctx context.Context, pageSize int, previousChargeStationId string) ([]*store.ChargeStationTriggerMessage, error) {
	s.Lock()
	defer s.Unlock()

	keys := maps.Keys(s.chargeStationTriggerMessage)
	sort.Strings(keys)

	i, found := slices.BinarySearch(keys, previousChargeStationId)
	if !found {
		i = 0
	} else {
		i++
	}

	var triggerMessages []*store.ChargeStationTriggerMessage
	max := int(math.Min(float64(i+pageSize), float64(len(keys))))
	for _, k := range keys[i:max] {
		triggerMessages = append(triggerMessages, s.chargeStationTriggerMessage[k])
	}
	return triggerMessages, nil
}

// tokenEntry is a stored token and the order in which it was first set.
type tokenEntry struct {
	token *store.Token
	seq   uint64
}

func tokenKey(orgId, countryCode, partyId, uid string) string {
	return orgId + "|" + countryCode + "|" + partyId + "|" + uid
}

// SetToken stores the token, or replaces the token with the same org, country code,
// party id and UID (which keeps its place in the listings and its token group). A new
// token is in no group.
func (s *Store) SetToken(_ context.Context, token *store.Token) error {
	if token.OrgId == "" {
		return fmt.Errorf("token org id is required")
	}
	s.Lock()
	defer s.Unlock()
	token.LastUpdated = s.clock.Now().UTC().Format(time.RFC3339)
	key := tokenKey(token.OrgId, token.CountryCode, token.PartyId, token.Uid)
	if entry, ok := s.tokens[key]; ok {
		token.TokenGroupId = copyOrNil(entry.token.TokenGroupId)
		entry.token = token
		return nil
	}
	token.TokenGroupId = nil
	s.tokenSeq++
	s.tokens[key] = &tokenEntry{token: token, seq: s.tokenSeq}
	return nil
}

// lookupToken returns the token with the UID that matches: a valid token first, then
// the most recently updated one, then the one that was created last. The caller holds
// the lock.
func (s *Store) lookupToken(tokenUid string, matches func(*store.Token) bool) *store.Token {
	var best *tokenEntry
	var bestUpdated time.Time
	for _, entry := range s.tokens {
		if entry.token.Uid != tokenUid || !matches(entry.token) {
			continue
		}
		// a timestamp that cannot be read is the oldest one
		updated, _ := time.Parse(time.RFC3339, entry.token.LastUpdated)
		better := best == nil
		if !better {
			switch {
			case entry.token.Valid != best.token.Valid:
				better = entry.token.Valid
			case !updated.Equal(bestUpdated):
				better = updated.After(bestUpdated)
			default:
				better = entry.seq > best.seq
			}
		}
		if better {
			best, bestUpdated = entry, updated
		}
	}
	if best == nil {
		return nil
	}
	return best.token
}

// LookupToken finds a token by UID, whatever its org.
func (s *Store) LookupToken(_ context.Context, tokenUid string) (*store.Token, error) {
	s.Lock()
	defer s.Unlock()
	return s.lookupToken(tokenUid, func(*store.Token) bool { return true }), nil
}

// LookupTokenForOrg finds a token of one org by UID.
func (s *Store) LookupTokenForOrg(_ context.Context, orgId, tokenUid string) (*store.Token, error) {
	s.Lock()
	defer s.Unlock()
	return s.lookupToken(tokenUid, func(token *store.Token) bool { return token.OrgId == orgId }), nil
}

// listTokens returns a page of the tokens that match, the token that was created last
// first. The caller holds the lock.
func (s *Store) listTokens(offset, limit int, matches func(*store.Token) bool) []*store.Token {
	var entries []*tokenEntry
	for _, entry := range s.tokens {
		if matches(entry.token) {
			entries = append(entries, entry)
		}
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].seq > entries[j].seq })

	tokens := make([]*store.Token, 0)
	for i, entry := range entries {
		if i >= offset && i-offset < limit {
			tokens = append(tokens, entry.token)
		}
	}
	return tokens
}

// ListTokens lists the tokens of all orgs.
func (s *Store) ListTokens(_ context.Context, offset int, limit int) ([]*store.Token, error) {
	s.Lock()
	defer s.Unlock()
	return s.listTokens(offset, limit, func(*store.Token) bool { return true }), nil
}

// DeleteToken deletes the tokens of the org with the UID, of every party.
func (s *Store) DeleteToken(_ context.Context, orgId, tokenUid string) error {
	s.Lock()
	defer s.Unlock()
	for key, entry := range s.tokens {
		if entry.token.Uid == tokenUid && strings.EqualFold(entry.token.OrgId, orgId) {
			delete(s.tokens, key)
		}
	}
	return nil
}

// ListTokensForOrgs lists the tokens of the given orgs.
func (s *Store) ListTokensForOrgs(_ context.Context, orgIds []string, offset, limit int) ([]*store.Token, error) {
	s.Lock()
	defer s.Unlock()
	return s.listTokens(offset, limit, func(token *store.Token) bool {
		return slices.Contains(orgIds, token.OrgId)
	}), nil
}

func transactionKey(chargeStationId, transactionId string) string {
	return fmt.Sprintf("%s:%s", chargeStationId, transactionId)
}

func (s *Store) getTransaction(chargeStationId, transactionId string) *store.Transaction {
	transaction := s.transactions[transactionKey(chargeStationId, transactionId)]
	return transaction
}

// updateTransaction stores a new transaction, which belongs to the org of its charge station.
func (s *Store) updateTransaction(transaction *store.Transaction) {
	key := transactionKey(transaction.ChargeStationId, transaction.TransactionId)
	transaction.OrgId = s.orgIdForStation(transaction.ChargeStationId)
	s.transactions[key] = transaction
}

func (s *Store) Transactions(_ context.Context) ([]*store.Transaction, error) {
	s.Lock()
	defer s.Unlock()

	transactions := make([]*store.Transaction, 0, len(s.transactions))

	for _, transaction := range s.transactions {
		transactions = append(transactions, transaction)
	}

	return transactions, nil
}

func (s *Store) FindTransaction(_ context.Context, chargeStationId, transactionId string) (*store.Transaction, error) {
	s.Lock()
	defer s.Unlock()
	return s.getTransaction(chargeStationId, transactionId), nil
}

// FindTransactionSummary returns a copy of the transaction without its meter values.
func (s *Store) FindTransactionSummary(_ context.Context, chargeStationId, transactionId string) (*store.Transaction, error) {
	s.Lock()
	defer s.Unlock()
	transaction := s.getTransaction(chargeStationId, transactionId)
	if transaction == nil {
		return nil, nil
	}
	summary := *transaction
	summary.MeterValues = nil
	return &summary, nil
}

func (s *Store) FindActiveTransaction(_ context.Context, chargeStationId string) (*store.Transaction, error) {
	s.Lock()
	defer s.Unlock()

	for _, transaction := range s.transactions {
		if transaction.ChargeStationId == chargeStationId && transaction.EndedSeqNo == 0 {
			return transaction, nil
		}
	}

	return nil, nil
}

// FindActiveTransactionForEvse returns the transaction that runs on the EVSE of the charge
// station, without its meter values: of those with the EVSE that have not ended, the one
// that started last (one whose start is not known counts as the oldest).
func (s *Store) FindActiveTransactionForEvse(_ context.Context, chargeStationId string, evseId int) (*store.Transaction, error) {
	s.Lock()
	defer s.Unlock()

	var found *store.Transaction
	var foundStart time.Time
	for _, transaction := range s.transactions {
		if transaction.ChargeStationId != chargeStationId || transaction.EvseId == nil || *transaction.EvseId != evseId {
			continue
		}
		if _, ended := transactionEnd(transaction); ended || transaction.EndedSeqNo > 0 {
			continue
		}
		start, _ := transactionStart(transaction)
		if found == nil || start.After(foundStart) || (start.Equal(foundStart) && transaction.TransactionId > found.TransactionId) {
			found, foundStart = transaction, start
		}
	}
	if found == nil {
		return nil, nil
	}
	summary := *found
	summary.MeterValues = nil
	return &summary, nil
}

func (s *Store) CreateTransaction(_ context.Context, chargeStationId, transactionId, idToken, tokenType string, meterValues []store.MeterValue, seqNo int, offline bool) error {
	s.Lock()
	defer s.Unlock()
	transaction := s.getTransaction(chargeStationId, transactionId)
	if transaction != nil {
		transaction.IdToken = idToken
		transaction.TokenType = tokenType
		transaction.MeterValues = append(transaction.MeterValues, meterValues...)
		transaction.StartSeqNo = seqNo
		transaction.Offline = offline
	} else {
		transaction = &store.Transaction{
			ChargeStationId:   chargeStationId,
			TransactionId:     transactionId,
			IdToken:           idToken,
			TokenType:         tokenType,
			MeterValues:       meterValues,
			StartSeqNo:        seqNo,
			EndedSeqNo:        0,
			UpdatedSeqNoCount: 0,
			Offline:           offline,
		}
		s.updateTransaction(transaction)
	}
	return nil
}

func (s *Store) UpdateTransaction(_ context.Context, chargeStationId, transactionId string, meterValues []store.MeterValue) error {
	s.Lock()
	defer s.Unlock()
	transaction := s.getTransaction(chargeStationId, transactionId)
	if transaction == nil {
		transaction = &store.Transaction{
			ChargeStationId:   chargeStationId,
			TransactionId:     transactionId,
			MeterValues:       meterValues,
			UpdatedSeqNoCount: 1,
		}
		s.updateTransaction(transaction)
	} else {
		transaction.MeterValues = append(transaction.MeterValues, meterValues...)
		transaction.UpdatedSeqNoCount++
	}
	return nil
}

func (s *Store) UpdateTransactionCost(_ context.Context, chargeStationId, transactionId string, totalCost float64) error {
	s.Lock()
	defer s.Unlock()
	transaction := s.getTransaction(chargeStationId, transactionId)
	if transaction == nil {
		// Create a minimal record if the transaction doesn't exist yet
		transaction = &store.Transaction{
			ChargeStationId: chargeStationId,
			TransactionId:   transactionId,
			LastCost:        &totalCost,
		}
		s.updateTransaction(transaction)
	} else {
		cost := totalCost
		transaction.LastCost = &cost
	}
	return nil
}

func (s *Store) EndTransaction(_ context.Context, chargeStationId, transactionId, idToken, tokenType string, meterValues []store.MeterValue, seqNo int) error {
	s.Lock()
	defer s.Unlock()
	transaction := s.getTransaction(chargeStationId, transactionId)

	if transaction == nil {
		transaction = &store.Transaction{
			ChargeStationId: chargeStationId,
			TransactionId:   transactionId,
			IdToken:         idToken,
			TokenType:       tokenType,
			MeterValues:     meterValues,
			EndedSeqNo:      seqNo,
		}
		s.updateTransaction(transaction)
	} else {
		transaction.MeterValues = append(transaction.MeterValues, meterValues...)
		transaction.EndedSeqNo = seqNo
	}
	return nil
}

// UpdateTransactionDetails merges the non-nil fields of details into the stored
// transaction. It returns an error wrapping store.ErrNotFound if the transaction does
// not exist.
func (s *Store) UpdateTransactionDetails(_ context.Context, chargeStationId, transactionId string, details *store.TransactionDetails) error {
	// the id of a token group is a UUID, kept in its canonical form; nothing is written
	// when it is not one
	var tokenGroupId *string
	if details != nil {
		var err error
		if tokenGroupId, err = optionalAssetKey(details.TokenGroupId); err != nil {
			return fmt.Errorf("transaction %s/%s: invalid token group id %q: %w", chargeStationId, transactionId, *details.TokenGroupId, err)
		}
	}

	s.Lock()
	defer s.Unlock()
	transaction := s.getTransaction(chargeStationId, transactionId)
	if transaction == nil {
		return fmt.Errorf("transaction %s/%s: %w", chargeStationId, transactionId, store.ErrNotFound)
	}
	if details == nil {
		return nil
	}

	// the values are copied so that the stored transaction does not alias the caller's pointers
	if details.EvseId != nil {
		transaction.EvseId = copyOf(details.EvseId)
	}
	if details.ConnectorId != nil {
		transaction.ConnectorId = copyOf(details.ConnectorId)
	}
	if details.StartedAt != nil {
		transaction.StartedAt = copyOf(details.StartedAt)
	}
	if details.StoppedAt != nil {
		transaction.StoppedAt = copyOf(details.StoppedAt)
	}
	if details.MeterStartWh != nil {
		transaction.MeterStartWh = copyOf(details.MeterStartWh)
	}
	if details.MeterStopWh != nil {
		transaction.MeterStopWh = copyOf(details.MeterStopWh)
	}
	if details.EnergyWh != nil {
		transaction.EnergyWh = copyOf(details.EnergyWh)
	}
	if details.StopReason != nil {
		transaction.StopReason = copyOf(details.StopReason)
	}
	if details.IdTokenGroup != nil {
		transaction.IdTokenGroup = copyOf(details.IdTokenGroup)
	}
	if details.ReservationId != nil {
		transaction.ReservationId = copyOf(details.ReservationId)
	}
	if tokenGroupId != nil {
		transaction.TokenGroupId = tokenGroupId
	}
	if details.IdToken != nil {
		transaction.IdToken = *details.IdToken
	}
	if details.TokenType != nil {
		transaction.TokenType = *details.TokenType
	}
	if details.RemoteStartId != nil {
		transaction.RemoteStartId = copyOf(details.RemoteStartId)
	}
	if details.ChargingState != nil {
		transaction.ChargingState = copyOf(details.ChargingState)
	}
	return nil
}

// AdvanceTransactionSeqNo stores the seqNo as the last seqNo of the transaction when it
// is above the one stored.
func (s *Store) AdvanceTransactionSeqNo(_ context.Context, chargeStationId, transactionId string, seqNo int) (bool, error) {
	if seqNo < 0 {
		return false, fmt.Errorf("advance the seqNo of transaction %s/%s: %d is not a seqNo", chargeStationId, transactionId, seqNo)
	}
	s.Lock()
	defer s.Unlock()
	transaction := s.getTransaction(chargeStationId, transactionId)
	if transaction == nil {
		return false, fmt.Errorf("transaction %s/%s: %w", chargeStationId, transactionId, store.ErrNotFound)
	}
	if transaction.LastSeqNo != nil && *transaction.LastSeqNo >= seqNo {
		return false, nil
	}
	transaction.LastSeqNo = &seqNo
	return true, nil
}

// SetTransactionTariff stores the tariff version and the tariff source of a transaction
// that has none yet.
func (s *Store) SetTransactionTariff(_ context.Context, chargeStationId, transactionId string, tariffId *string, version *int, source string) error {
	what := fmt.Sprintf("set the tariff of transaction %s/%s", chargeStationId, transactionId)
	if err := store.CheckTransactionTariff(tariffId, version, source); err != nil {
		return fmt.Errorf("%s: %w", what, err)
	}
	id, err := optionalAssetKey(tariffId)
	if err != nil {
		return fmt.Errorf("%s: invalid tariff id %q: %w", what, *tariffId, err)
	}

	s.Lock()
	defer s.Unlock()
	transaction := s.getTransaction(chargeStationId, transactionId)
	if transaction == nil {
		return fmt.Errorf("%s: %w", what, store.ErrNotFound)
	}
	if transaction.TariffSource != nil {
		return fmt.Errorf("%s: the transaction has its tariff: %w", what, store.ErrAlreadyExists)
	}
	transaction.TariffId = id
	transaction.TariffVersion = copyOrNil(version)
	transaction.TariffSource = &source
	return nil
}

// SetTransactionAnalysis stores what was worked out about an ended transaction, in place
// of what was worked out before.
func (s *Store) SetTransactionAnalysis(_ context.Context, chargeStationId, transactionId string, analysis store.TransactionAnalysis) error {
	what := fmt.Sprintf("set the analysis of transaction %s/%s", chargeStationId, transactionId)
	if err := store.CheckTransactionAnalysis(analysis); err != nil {
		return fmt.Errorf("%s: %w", what, err)
	}

	s.Lock()
	defer s.Unlock()
	transaction := s.getTransaction(chargeStationId, transactionId)
	if transaction == nil {
		return fmt.Errorf("%s: %w", what, store.ErrNotFound)
	}
	// the values are copied so that the stored transaction does not alias the caller's
	// pointers, and the times are kept in UTC
	if analysis.IdleStartedAt != nil {
		idleStartedAt := analysis.IdleStartedAt.UTC()
		analysis.IdleStartedAt = &idleStartedAt
	}
	analysis.AveragePowerW = copyOrNil(analysis.AveragePowerW)
	analysis.AnalysedAt = analysis.AnalysedAt.UTC()
	transaction.Analysis = &analysis
	return nil
}

// SetTransactionCost stores what a transaction costs, in place of an earlier cost, and
// its amount with VAT as the last cost. A transaction that has its final cost keeps it
// when the new cost is not final.
func (s *Store) SetTransactionCost(_ context.Context, chargeStationId, transactionId string, cost store.TransactionCost) error {
	what := fmt.Sprintf("set the cost of transaction %s/%s", chargeStationId, transactionId)
	if err := store.CheckTransactionCost(cost); err != nil {
		return fmt.Errorf("%s: %w", what, err)
	}

	s.Lock()
	defer s.Unlock()
	transaction := s.getTransaction(chargeStationId, transactionId)
	if transaction == nil {
		return fmt.Errorf("%s: %w", what, store.ErrNotFound)
	}
	if transaction.Cost != nil && transaction.Cost.Final && !cost.Final {
		return nil
	}
	cost.RatedAt = cost.RatedAt.UTC()
	transaction.Cost = &cost
	inclVat, _ := cost.Total.InclVat.Rat().Float64()
	transaction.LastCost = &inclVat
	return nil
}

// copyOf returns a pointer to a copy of the value that p points to.
func copyOf[T any](p *T) *T {
	v := *p
	return &v
}

// NextOcpp16TransactionId returns the next CSMS-assigned OCPP 1.6 transaction id
// (1..2147483647, wrapping).
func (s *Store) NextOcpp16TransactionId(_ context.Context) (int, error) {
	s.Lock()
	defer s.Unlock()
	if s.ocpp16TransactionSeq >= math.MaxInt32 {
		s.ocpp16TransactionSeq = 0
	}
	s.ocpp16TransactionSeq++
	return s.ocpp16TransactionSeq, nil
}

// ListTransactionsForChargeStation lists a page of the transactions of a charge station
// and counts them. With orgIds, only the transactions of these orgs are listed and
// counted.
func (s *Store) ListTransactionsForChargeStation(_ context.Context, chargeStationId, status string, startDate, endDate *time.Time, limit, offset int, orgIds []string) ([]*store.Transaction, int64, error) {
	orgs, err := orgIdSet(orgIds)
	if err != nil {
		return nil, 0, fmt.Errorf("list transactions: %w", err)
	}

	s.Lock()
	defer s.Unlock()

	var allTransactions []*store.Transaction
	for _, txn := range s.transactions {
		if txn.ChargeStationId == chargeStationId {
			if len(orgs) > 0 && !orgs[stationOrgId(txn.OrgId)] {
				continue
			}
			isActive := txn.EndedSeqNo == 0
			if status == "active" && !isActive {
				continue
			}
			if status == "completed" && isActive {
				continue
			}
			allTransactions = append(allTransactions, txn)
		}
	}

	total := int64(len(allTransactions))

	start := offset
	if start > len(allTransactions) {
		start = len(allTransactions)
	}

	end := start + limit
	if end > len(allTransactions) {
		end = len(allTransactions)
	}

	result := allTransactions[start:end]
	return result, total, nil
}

func (s *Store) SetRemoteStartTransactionRequest(_ context.Context, chargeStationId string, request *store.RemoteStartTransactionRequest) error {
	s.Lock()
	defer s.Unlock()
	s.remoteStartTransactionRequests[chargeStationId] = request
	return nil
}

func (s *Store) GetRemoteStartTransactionRequest(_ context.Context, chargeStationId string) (*store.RemoteStartTransactionRequest, error) {
	s.Lock()
	defer s.Unlock()
	return s.remoteStartTransactionRequests[chargeStationId], nil
}

func (s *Store) DeleteRemoteStartTransactionRequest(_ context.Context, chargeStationId string) error {
	s.Lock()
	defer s.Unlock()
	delete(s.remoteStartTransactionRequests, chargeStationId)
	return nil
}

func (s *Store) ListRemoteStartTransactionRequests(_ context.Context, pageSize int, previousChargeStationId string) ([]*store.RemoteStartTransactionRequest, error) {
	s.Lock()
	defer s.Unlock()
	keys := maps.Keys(s.remoteStartTransactionRequests)
	sort.Strings(keys)
	i, found := slices.BinarySearch(keys, previousChargeStationId)
	if !found {
		i = 0
	} else {
		i++
	}
	var result []*store.RemoteStartTransactionRequest
	max := int(math.Min(float64(i+pageSize), float64(len(keys))))
	for _, k := range keys[i:max] {
		result = append(result, s.remoteStartTransactionRequests[k])
	}
	return result, nil
}

func (s *Store) SetRemoteStopTransactionRequest(_ context.Context, chargeStationId string, request *store.RemoteStopTransactionRequest) error {
	s.Lock()
	defer s.Unlock()
	s.remoteStopTransactionRequests[chargeStationId] = request
	return nil
}

func (s *Store) GetRemoteStopTransactionRequest(_ context.Context, chargeStationId string) (*store.RemoteStopTransactionRequest, error) {
	s.Lock()
	defer s.Unlock()
	return s.remoteStopTransactionRequests[chargeStationId], nil
}

func (s *Store) DeleteRemoteStopTransactionRequest(_ context.Context, chargeStationId string) error {
	s.Lock()
	defer s.Unlock()
	delete(s.remoteStopTransactionRequests, chargeStationId)
	return nil
}

func (s *Store) ListRemoteStopTransactionRequests(_ context.Context, pageSize int, previousChargeStationId string) ([]*store.RemoteStopTransactionRequest, error) {
	s.Lock()
	defer s.Unlock()
	keys := maps.Keys(s.remoteStopTransactionRequests)
	sort.Strings(keys)
	i, found := slices.BinarySearch(keys, previousChargeStationId)
	if !found {
		i = 0
	} else {
		i++
	}
	var result []*store.RemoteStopTransactionRequest
	max := int(math.Min(float64(i+pageSize), float64(len(keys))))
	for _, k := range keys[i:max] {
		result = append(result, s.remoteStopTransactionRequests[k])
	}
	return result, nil
}

// certificateKey is the key of a certificate: each org has its own.
type certificateKey struct {
	orgId string
	hash  string
}

func (s *Store) SetCertificate(_ context.Context, orgId, pemCertificate string) error {
	s.Lock()
	defer s.Unlock()

	b64Hash, err := store.CertificateHash(pemCertificate)
	if err != nil {
		return err
	}

	s.certificates[certificateKey{orgId: orgId, hash: b64Hash}] = pemCertificate

	return nil
}

func (s *Store) LookupCertificate(_ context.Context, certificateHash string) (string, error) {
	s.Lock()
	defer s.Unlock()

	for key, pemCertificate := range s.certificates {
		if key.hash == certificateHash {
			return pemCertificate, nil
		}
	}
	return "", nil
}

func (s *Store) LookupCertificateForOrgs(_ context.Context, orgIds []string, certificateHash string) (string, error) {
	s.Lock()
	defer s.Unlock()

	for _, orgId := range orgIds {
		if pemCertificate, found := s.certificates[certificateKey{orgId: orgId, hash: certificateHash}]; found {
			return pemCertificate, nil
		}
	}
	return "", nil
}

func (s *Store) DeleteCertificate(_ context.Context, orgIds []string, certificateHash string) error {
	s.Lock()
	defer s.Unlock()

	for _, orgId := range orgIds {
		delete(s.certificates, certificateKey{orgId: orgId, hash: certificateHash})
	}

	return nil
}

func (s *Store) SetRegistrationDetails(_ context.Context, token string, registration *store.OcpiRegistration) error {
	s.Lock()
	defer s.Unlock()

	s.registrations[token] = registration

	return nil
}

func (s *Store) GetRegistrationDetails(_ context.Context, token string) (*store.OcpiRegistration, error) {
	s.Lock()
	defer s.Unlock()
	return s.registrations[token], nil
}

func (s *Store) DeleteRegistrationDetails(_ context.Context, token string) error {
	s.Lock()
	defer s.Unlock()

	delete(s.registrations, token)

	return nil
}

func (s *Store) SetPartyDetails(_ context.Context, partyDetails *store.OcpiParty) error {
	s.Lock()
	defer s.Unlock()

	recordId := fmt.Sprintf("%s:%s:%s", partyDetails.Role, partyDetails.CountryCode, partyDetails.PartyId)

	s.partyDetails[recordId] = partyDetails

	return nil
}

func (s *Store) GetPartyDetails(_ context.Context, role, countryCode, partyId string) (*store.OcpiParty, error) {
	s.Lock()
	defer s.Unlock()

	recordId := fmt.Sprintf("%s:%s:%s", role, countryCode, partyId)

	return s.partyDetails[recordId], nil
}

func (s *Store) ListPartyDetailsForRole(_ context.Context, role string) ([]*store.OcpiParty, error) {
	s.Lock()
	defer s.Unlock()
	var parties []*store.OcpiParty
	for _, party := range s.partyDetails {
		if party.Role == role {
			parties = append(parties, party)
		}
	}
	if parties == nil {
		parties = make([]*store.OcpiParty, 0)
	}
	return parties, nil
}

func (s *Store) SetLocation(_ context.Context, location *store.Location) error {
	s.Lock()
	defer s.Unlock()

	if location.OrgId == "" {
		return fmt.Errorf("location org id is required")
	}
	// location ids are global: a location of another org is not replaced
	if current := s.locations[location.Id]; current != nil && current.OrgId != location.OrgId {
		return fmt.Errorf("location %s: %w", location.Id, store.ErrLocationOwnedByAnotherOrg)
	}

	s.locations[location.Id] = location

	return nil
}

func (s *Store) LookupLocation(_ context.Context, locationId string) (*store.Location, error) {
	s.Lock()
	defer s.Unlock()

	return s.locations[locationId], nil
}

func (s *Store) ListLocations(_ context.Context, offset int, limit int) ([]*store.Location, error) {
	s.Lock()
	defer s.Unlock()
	var locations []*store.Location
	count := 0
	for _, location := range s.locations {
		if count >= offset && count < offset+limit {
			locations = append(locations, location)
		}
		count++
	}
	if locations == nil {
		locations = make([]*store.Location, 0)
	}
	return locations, nil
}

func (s *Store) GetLocalListVersion(_ context.Context, chargeStationId string) (int, error) {
	s.Lock()
	defer s.Unlock()
	return s.localAuthListVersions[chargeStationId], nil
}

func (s *Store) UpdateLocalAuthList(_ context.Context, chargeStationId string, version int, updateType string, entries []*store.LocalAuthListEntry) error {
	s.Lock()
	defer s.Unlock()

	if updateType == store.LocalAuthListUpdateTypeFull {
		s.localAuthListEntries[chargeStationId] = make(map[string]*store.LocalAuthListEntry)
		for _, entry := range entries {
			s.localAuthListEntries[chargeStationId][entry.IdTag] = entry
		}
	} else {
		if s.localAuthListEntries[chargeStationId] == nil {
			s.localAuthListEntries[chargeStationId] = make(map[string]*store.LocalAuthListEntry)
		}
		for _, entry := range entries {
			if entry.IdTagInfo == nil {
				delete(s.localAuthListEntries[chargeStationId], entry.IdTag)
			} else {
				s.localAuthListEntries[chargeStationId][entry.IdTag] = entry
			}
		}
	}

	s.localAuthListVersions[chargeStationId] = version
	return nil
}

func (s *Store) GetLocalAuthList(_ context.Context, chargeStationId string) ([]*store.LocalAuthListEntry, error) {
	s.Lock()
	defer s.Unlock()

	entries := make([]*store.LocalAuthListEntry, 0)
	if m, ok := s.localAuthListEntries[chargeStationId]; ok {
		for _, entry := range m {
			entries = append(entries, entry)
		}
	}
	sort.Slice(entries, func(i, j int) bool {
		return entries[i].IdTag < entries[j].IdTag
	})
	return entries, nil
}

func (s *Store) CreateReservation(_ context.Context, reservation *store.Reservation) error {
	s.Lock()
	defer s.Unlock()
	if old := s.reservations[reservation.ReservationId]; old != nil && old.ChargeStationId != reservation.ChargeStationId {
		return fmt.Errorf("create reservation %d: %w", reservation.ReservationId, store.ErrAlreadyExists)
	}
	r := *reservation
	r.OrgId = s.orgIdForStation(r.ChargeStationId)
	s.reservations[reservation.ReservationId] = &r
	return nil
}

func (s *Store) GetReservation(_ context.Context, reservationId int) (*store.Reservation, error) {
	s.Lock()
	defer s.Unlock()
	r, ok := s.reservations[reservationId]
	if !ok {
		return nil, nil
	}
	copy := *r
	return &copy, nil
}

func (s *Store) CancelReservation(_ context.Context, reservationId int) error {
	s.Lock()
	defer s.Unlock()
	r, ok := s.reservations[reservationId]
	if !ok {
		return fmt.Errorf("reservation %d not found", reservationId)
	}
	r.Status = store.ReservationStatusCancelled
	return nil
}

func (s *Store) UpdateReservationStatus(_ context.Context, reservationId int, status store.ReservationStatus) error {
	s.Lock()
	defer s.Unlock()
	r, ok := s.reservations[reservationId]
	if !ok {
		return fmt.Errorf("reservation %d not found", reservationId)
	}
	r.Status = status
	return nil
}

func (s *Store) GetActiveReservations(_ context.Context, chargeStationId string) ([]*store.Reservation, error) {
	s.Lock()
	defer s.Unlock()
	var result []*store.Reservation
	for _, r := range s.reservations {
		if r.ChargeStationId == chargeStationId && r.Status == store.ReservationStatusAccepted {
			copy := *r
			result = append(result, &copy)
		}
	}
	if result == nil {
		result = make([]*store.Reservation, 0)
	}
	return result, nil
}

func (s *Store) GetReservationByConnector(_ context.Context, chargeStationId string, connectorId int) (*store.Reservation, error) {
	s.Lock()
	defer s.Unlock()
	for _, r := range s.reservations {
		if r.ChargeStationId == chargeStationId && r.ConnectorId == connectorId && r.Status == store.ReservationStatusAccepted {
			copy := *r
			return &copy, nil
		}
	}
	return nil, nil
}

func (s *Store) ExpireReservations(_ context.Context) (int, error) {
	s.Lock()
	defer s.Unlock()
	now := s.clock.Now()
	count := 0
	for _, r := range s.reservations {
		if r.Status == store.ReservationStatusAccepted && r.ExpiryDate.Before(now) {
			r.Status = store.ReservationStatusExpired
			count++
		}
	}
	return count, nil
}

// ChargeStationDataTransferStore implementation

func (s *Store) SetChargeStationDataTransfer(_ context.Context, chargeStationId string, dataTransfer *store.ChargeStationDataTransfer) error {
	s.Lock()
	defer s.Unlock()
	if s.chargeStationDataTransfer == nil {
		s.chargeStationDataTransfer = make(map[string]*store.ChargeStationDataTransfer)
	}
	dt := *dataTransfer
	dt.ChargeStationId = chargeStationId
	s.chargeStationDataTransfer[chargeStationId] = &dt
	return nil
}

func (s *Store) LookupChargeStationDataTransfer(_ context.Context, chargeStationId string) (*store.ChargeStationDataTransfer, error) {
	s.Lock()
	defer s.Unlock()
	dt, ok := s.chargeStationDataTransfer[chargeStationId]
	if !ok {
		return nil, nil
	}
	copy := *dt
	return &copy, nil
}

func (s *Store) ListChargeStationDataTransfers(_ context.Context, pageSize int, previousChargeStationId string) ([]*store.ChargeStationDataTransfer, error) {
	s.Lock()
	defer s.Unlock()
	var result []*store.ChargeStationDataTransfer
	for _, dt := range s.chargeStationDataTransfer {
		if previousChargeStationId == "" || dt.ChargeStationId > previousChargeStationId {
			copy := *dt
			result = append(result, &copy)
		}
	}
	sort.Slice(result, func(i, j int) bool {
		return result[i].ChargeStationId < result[j].ChargeStationId
	})
	if len(result) > pageSize {
		result = result[:pageSize]
	}
	if result == nil {
		result = make([]*store.ChargeStationDataTransfer, 0)
	}
	return result, nil
}

func (s *Store) DeleteChargeStationDataTransfer(_ context.Context, chargeStationId string) error {
	s.Lock()
	defer s.Unlock()
	delete(s.chargeStationDataTransfer, chargeStationId)
	return nil
}

// ChargeStationClearCacheStore implementation

func (s *Store) SetChargeStationClearCache(_ context.Context, chargeStationId string, clearCache *store.ChargeStationClearCache) error {
	s.Lock()
	defer s.Unlock()
	if s.chargeStationClearCache == nil {
		s.chargeStationClearCache = make(map[string]*store.ChargeStationClearCache)
	}
	cc := *clearCache
	cc.ChargeStationId = chargeStationId
	s.chargeStationClearCache[chargeStationId] = &cc
	return nil
}

func (s *Store) LookupChargeStationClearCache(_ context.Context, chargeStationId string) (*store.ChargeStationClearCache, error) {
	s.Lock()
	defer s.Unlock()
	cc, ok := s.chargeStationClearCache[chargeStationId]
	if !ok {
		return nil, nil
	}
	copy := *cc
	return &copy, nil
}

func (s *Store) ListChargeStationClearCaches(_ context.Context, pageSize int, previousChargeStationId string) ([]*store.ChargeStationClearCache, error) {
	s.Lock()
	defer s.Unlock()
	var result []*store.ChargeStationClearCache
	for _, cc := range s.chargeStationClearCache {
		if previousChargeStationId == "" || cc.ChargeStationId > previousChargeStationId {
			copy := *cc
			result = append(result, &copy)
		}
	}
	sort.Slice(result, func(i, j int) bool {
		return result[i].ChargeStationId < result[j].ChargeStationId
	})
	if len(result) > pageSize {
		result = result[:pageSize]
	}
	if result == nil {
		result = make([]*store.ChargeStationClearCache, 0)
	}
	return result, nil
}

func (s *Store) DeleteChargeStationClearCache(_ context.Context, chargeStationId string) error {
	s.Lock()
	defer s.Unlock()
	delete(s.chargeStationClearCache, chargeStationId)
	return nil
}

// ChargeStationChangeAvailabilityStore implementation

func (s *Store) SetChargeStationChangeAvailability(_ context.Context, chargeStationId string, changeAvailability *store.ChargeStationChangeAvailability) error {
	s.Lock()
	defer s.Unlock()
	if s.chargeStationChangeAvailability == nil {
		s.chargeStationChangeAvailability = make(map[string]*store.ChargeStationChangeAvailability)
	}
	ca := *changeAvailability
	ca.ChargeStationId = chargeStationId
	s.chargeStationChangeAvailability[chargeStationId] = &ca
	return nil
}

func (s *Store) LookupChargeStationChangeAvailability(_ context.Context, chargeStationId string) (*store.ChargeStationChangeAvailability, error) {
	s.Lock()
	defer s.Unlock()
	ca, ok := s.chargeStationChangeAvailability[chargeStationId]
	if !ok {
		return nil, nil
	}
	copy := *ca
	return &copy, nil
}

func (s *Store) ListChargeStationChangeAvailabilities(_ context.Context, pageSize int, previousChargeStationId string) ([]*store.ChargeStationChangeAvailability, error) {
	s.Lock()
	defer s.Unlock()
	var result []*store.ChargeStationChangeAvailability
	for _, ca := range s.chargeStationChangeAvailability {
		if previousChargeStationId == "" || ca.ChargeStationId > previousChargeStationId {
			copy := *ca
			result = append(result, &copy)
		}
	}
	sort.Slice(result, func(i, j int) bool {
		return result[i].ChargeStationId < result[j].ChargeStationId
	})
	if len(result) > pageSize {
		result = result[:pageSize]
	}
	if result == nil {
		result = make([]*store.ChargeStationChangeAvailability, 0)
	}
	return result, nil
}

func (s *Store) DeleteChargeStationChangeAvailability(_ context.Context, chargeStationId string) error {
	s.Lock()
	defer s.Unlock()
	delete(s.chargeStationChangeAvailability, chargeStationId)
	return nil
}

func (s *Store) SetDisplayMessage(_ context.Context, message *store.DisplayMessage) error {
	s.Lock()
	defer s.Unlock()
	m := message.Normalized()
	now := s.clock.Now()
	m.CreatedAt = now
	if old := s.displayMessages[m.ChargeStationId][m.Id]; old != nil {
		m.CreatedAt = old.CreatedAt
	}
	m.UpdatedAt = now
	s.putDisplayMessage(&m)
	return nil
}

// putDisplayMessage stores a copy of the message with the org of its charge station. The
// caller holds the lock.
func (s *Store) putDisplayMessage(m *store.DisplayMessage) {
	if s.displayMessages[m.ChargeStationId] == nil {
		s.displayMessages[m.ChargeStationId] = make(map[int]*store.DisplayMessage)
	}
	stored := copyDisplayMessage(m)
	stored.OrgId = s.orgIdForStation(m.ChargeStationId)
	s.displayMessages[m.ChargeStationId][m.Id] = stored
}

// copyDisplayMessage returns a copy of the message that shares nothing with it.
func copyDisplayMessage(m *store.DisplayMessage) *store.DisplayMessage {
	c := *m
	c.State = clonePtr(m.State)
	c.StartDateTime = clonePtr(m.StartDateTime)
	c.EndDateTime = clonePtr(m.EndDateTime)
	c.TransactionId = clonePtr(m.TransactionId)
	c.Message.Language = clonePtr(m.Message.Language)
	c.Display = slices.Clone(m.Display)
	c.SyncError = clonePtr(m.SyncError)
	c.CommandId = clonePtr(m.CommandId)
	c.ReportedRequestId = clonePtr(m.ReportedRequestId)
	return &c
}

func (s *Store) GetDisplayMessage(_ context.Context, chargeStationId string, messageId int) (*store.DisplayMessage, error) {
	s.Lock()
	defer s.Unlock()
	message := s.displayMessages[chargeStationId][messageId]
	if message == nil {
		return nil, nil
	}
	return copyDisplayMessage(message), nil
}

func (s *Store) ListDisplayMessages(_ context.Context, chargeStationId string, state *store.MessageState, priority *store.MessagePriority) ([]*store.DisplayMessage, error) {
	s.Lock()
	defer s.Unlock()

	csMessages := s.displayMessages[chargeStationId]
	ids := maps.Keys(csMessages)
	sort.Ints(ids)
	result := make([]*store.DisplayMessage, 0)
	for _, id := range ids {
		msg := csMessages[id]
		// Apply filters if provided
		if state != nil && (msg.State == nil || *msg.State != *state) {
			continue
		}
		if priority != nil && msg.Priority != *priority {
			continue
		}
		result = append(result, copyDisplayMessage(msg))
	}
	return result, nil
}

func (s *Store) DeleteDisplayMessage(_ context.Context, chargeStationId string, messageId int) error {
	s.Lock()
	defer s.Unlock()

	csMessages, ok := s.displayMessages[chargeStationId]
	if !ok {
		return nil
	}

	delete(csMessages, messageId)

	// Clean up empty charge station map
	if len(csMessages) == 0 {
		delete(s.displayMessages, chargeStationId)
	}

	return nil
}

func (s *Store) DeleteAllDisplayMessages(_ context.Context, chargeStationId string) error {
	s.Lock()
	defer s.Unlock()

	delete(s.displayMessages, chargeStationId)
	return nil
}

func (s *Store) NextDisplayMessageId(_ context.Context, stationKey string) (int, error) {
	s.Lock()
	defer s.Unlock()
	next := 1
	for id := range s.displayMessages[stationKey] {
		next = max(next, id+1)
	}
	return next, nil
}

func (s *Store) UpsertStationReportedDisplayMessages(_ context.Context, stationKey string, requestId int, reported []*store.DisplayMessage) error {
	s.Lock()
	defer s.Unlock()
	s.upsertStationReportedDisplayMessages(stationKey, requestId, reported)
	return nil
}

func (s *Store) ReplaceStationReportedDisplayMessages(_ context.Context, stationKey string, reported []*store.DisplayMessage, requestId int) error {
	s.Lock()
	defer s.Unlock()
	s.upsertStationReportedDisplayMessages(stationKey, requestId, reported)
	for id, m := range s.displayMessages[stationKey] {
		if m.ReportedRequestId != nil && *m.ReportedRequestId == requestId {
			continue
		}
		if m.Source == store.DisplayMessageSourceStation {
			delete(s.displayMessages[stationKey], id)
			continue
		}
		m.MissingOnStation = true
	}
	return nil
}

// upsertStationReportedDisplayMessages is UpsertStationReportedDisplayMessages. The caller
// holds the lock.
func (s *Store) upsertStationReportedDisplayMessages(stationKey string, requestId int, reported []*store.DisplayMessage) {
	now := s.clock.Now()
	for _, r := range reported {
		old := s.displayMessages[stationKey][r.Id]
		if old != nil && old.Source != store.DisplayMessageSourceStation {
			old.MissingOnStation = false
			old.ReportedRequestId = &requestId
			continue
		}
		m := *r
		m.ChargeStationId = stationKey
		m.SyncStatus, m.SyncError, m.CommandId = store.DisplayMessageReported, nil, nil
		m.Source = store.DisplayMessageSourceStation
		m.MissingOnStation = false
		m.ReportedRequestId = &requestId
		m.CreatedAt, m.UpdatedAt = now, now
		if old != nil {
			m.CreatedAt = old.CreatedAt
		}
		s.putDisplayMessage(&m)
	}
}

func (s *Store) SetResetRequest(_ context.Context, chargeStationId string, request *store.ResetRequest) error {
	s.Lock()
	defer s.Unlock()
	request.ChargeStationId = chargeStationId
	s.resetRequests[chargeStationId] = request
	return nil
}

func (s *Store) GetResetRequest(_ context.Context, chargeStationId string) (*store.ResetRequest, error) {
	s.Lock()
	defer s.Unlock()
	r, ok := s.resetRequests[chargeStationId]
	if !ok {
		return nil, nil
	}
	return r, nil
}

func (s *Store) DeleteResetRequest(_ context.Context, chargeStationId string) error {
	s.Lock()
	defer s.Unlock()
	delete(s.resetRequests, chargeStationId)
	return nil
}

func (s *Store) SetUnlockConnectorRequest(_ context.Context, chargeStationId string, request *store.UnlockConnectorRequest) error {
	s.Lock()
	defer s.Unlock()
	request.ChargeStationId = chargeStationId
	s.unlockConnectorRequests[chargeStationId] = request
	return nil
}

func (s *Store) GetUnlockConnectorRequest(_ context.Context, chargeStationId string) (*store.UnlockConnectorRequest, error) {
	s.Lock()
	defer s.Unlock()
	r, ok := s.unlockConnectorRequests[chargeStationId]
	if !ok {
		return nil, nil
	}
	return r, nil
}

func (s *Store) DeleteUnlockConnectorRequest(_ context.Context, chargeStationId string) error {
	s.Lock()
	defer s.Unlock()
	delete(s.unlockConnectorRequests, chargeStationId)
	return nil
}

func (s *Store) SetChargeStationCertificateQuery(_ context.Context, chargeStationId string, query *store.ChargeStationCertificateQuery) error {
	s.Lock()
	defer s.Unlock()
	s.chargeStationCertificateQuery[chargeStationId] = query
	return nil
}

func (s *Store) DeleteChargeStationCertificateQuery(_ context.Context, chargeStationId string) error {
	s.Lock()
	defer s.Unlock()
	delete(s.chargeStationCertificateQuery, chargeStationId)
	return nil
}

func (s *Store) LookupChargeStationCertificateQuery(_ context.Context, chargeStationId string) (*store.ChargeStationCertificateQuery, error) {
	s.Lock()
	defer s.Unlock()
	return s.chargeStationCertificateQuery[chargeStationId], nil
}

func (s *Store) ListChargeStationCertificateQueries(_ context.Context, pageSize int, previousChargeStationId string) ([]*store.ChargeStationCertificateQuery, error) {
	s.Lock()
	defer s.Unlock()

	keys := maps.Keys(s.chargeStationCertificateQuery)
	sort.Strings(keys)

	i, found := slices.BinarySearch(keys, previousChargeStationId)
	if !found {
		i = 0
	} else {
		i++
	}

	var queries []*store.ChargeStationCertificateQuery
	max := int(math.Min(float64(i+pageSize), float64(len(keys))))
	for _, k := range keys[i:max] {
		queries = append(queries, s.chargeStationCertificateQuery[k])
	}
	return queries, nil
}

func (s *Store) SetChargeStationCertificateDeletion(_ context.Context, chargeStationId string, deletion *store.ChargeStationCertificateDeletion) error {
	s.Lock()
	defer s.Unlock()
	s.chargeStationCertificateDeletion[chargeStationId] = deletion
	return nil
}

func (s *Store) DeleteChargeStationCertificateDeletion(_ context.Context, chargeStationId string) error {
	s.Lock()
	defer s.Unlock()
	delete(s.chargeStationCertificateDeletion, chargeStationId)
	return nil
}

func (s *Store) LookupChargeStationCertificateDeletion(_ context.Context, chargeStationId string) (*store.ChargeStationCertificateDeletion, error) {
	s.Lock()
	defer s.Unlock()
	return s.chargeStationCertificateDeletion[chargeStationId], nil
}

func (s *Store) ListChargeStationCertificateDeletions(_ context.Context, pageSize int, previousChargeStationId string) ([]*store.ChargeStationCertificateDeletion, error) {
	s.Lock()
	defer s.Unlock()

	keys := maps.Keys(s.chargeStationCertificateDeletion)
	sort.Strings(keys)

	i, found := slices.BinarySearch(keys, previousChargeStationId)
	if !found {
		i = 0
	} else {
		i++
	}

	var deletions []*store.ChargeStationCertificateDeletion
	max := int(math.Min(float64(i+pageSize), float64(len(keys))))
	for _, k := range keys[i:max] {
		deletions = append(deletions, s.chargeStationCertificateDeletion[k])
	}
	return deletions, nil
}

func (s *Store) SetDiagnosticsRequest(_ context.Context, chargeStationId string, request *store.DiagnosticsRequest) error {
	s.Lock()
	defer s.Unlock()
	request.ChargeStationId = chargeStationId
	s.diagnosticsRequests[chargeStationId] = request
	return nil
}

func (s *Store) GetDiagnosticsRequest(_ context.Context, chargeStationId string) (*store.DiagnosticsRequest, error) {
	s.Lock()
	defer s.Unlock()
	return s.diagnosticsRequests[chargeStationId], nil
}

func (s *Store) DeleteDiagnosticsRequest(_ context.Context, chargeStationId string) error {
	s.Lock()
	defer s.Unlock()
	delete(s.diagnosticsRequests, chargeStationId)
	return nil
}

func (s *Store) ListDiagnosticsRequests(_ context.Context, pageSize int, previousChargeStationId string) ([]*store.DiagnosticsRequest, error) {
	s.Lock()
	defer s.Unlock()
	ids := maps.Keys(s.diagnosticsRequests)
	sort.Strings(ids)
	var requests []*store.DiagnosticsRequest
	count := 0
	startIndex := 0
	if previousChargeStationId != "" {
		startIndex = sort.SearchStrings(ids, previousChargeStationId) + 1
	}
	for i := startIndex; i < len(ids) && count < pageSize; i++ {
		requests = append(requests, s.diagnosticsRequests[ids[i]])
		count++
	}
	return requests, nil
}

func (s *Store) SetLogRequest(_ context.Context, chargeStationId string, request *store.LogRequest) error {
	s.Lock()
	defer s.Unlock()
	request.ChargeStationId = chargeStationId
	s.logRequests[chargeStationId] = request
	return nil
}

func (s *Store) GetLogRequest(_ context.Context, chargeStationId string) (*store.LogRequest, error) {
	s.Lock()
	defer s.Unlock()
	return s.logRequests[chargeStationId], nil
}

func (s *Store) DeleteLogRequest(_ context.Context, chargeStationId string) error {
	s.Lock()
	defer s.Unlock()
	delete(s.logRequests, chargeStationId)
	return nil
}

func (s *Store) ListLogRequests(_ context.Context, pageSize int, previousChargeStationId string) ([]*store.LogRequest, error) {
	s.Lock()
	defer s.Unlock()
	ids := maps.Keys(s.logRequests)
	sort.Strings(ids)
	var requests []*store.LogRequest
	count := 0
	startIndex := 0
	if previousChargeStationId != "" {
		startIndex = sort.SearchStrings(ids, previousChargeStationId) + 1
	}
	for i := startIndex; i < len(ids) && count < pageSize; i++ {
		requests = append(requests, s.logRequests[ids[i]])
		count++
	}
	return requests, nil
}

// evseConnector is a connector of an EVSE; the EVSE is 0 for OCPP 1.6.
type evseConnector struct{ evseId, connectorId int }

func (s *Store) SetConnectorStatus(_ context.Context, chargeStationId string, connectorId int, status *store.ConnectorStatus) error {
	s.Lock()
	defer s.Unlock()

	if _, ok := s.connectorStatuses[chargeStationId]; !ok {
		s.connectorStatuses[chargeStationId] = make(map[evseConnector]*store.ConnectorStatus)
	}

	statusCopy := *status
	statusCopy.ConnectorId = connectorId
	statusCopy.UpdatedAt = time.Now()
	s.connectorStatuses[chargeStationId][evseConnector{status.EvseId, connectorId}] = &statusCopy

	return nil
}

func (s *Store) GetConnectorStatus(ctx context.Context, chargeStationId string, connectorId int) (*store.ConnectorStatus, error) {
	return s.GetEvseConnectorStatus(ctx, chargeStationId, 0, connectorId)
}

func (s *Store) GetEvseConnectorStatus(_ context.Context, chargeStationId string, evseId, connectorId int) (*store.ConnectorStatus, error) {
	s.Lock()
	defer s.Unlock()

	status, ok := s.connectorStatuses[chargeStationId][evseConnector{evseId, connectorId}]
	if !ok {
		return nil, fmt.Errorf("connector %d of EVSE %d on charge station %s: %w", connectorId, evseId, chargeStationId, store.ErrNotFound)
	}

	statusCopy := *status
	return &statusCopy, nil
}

func (s *Store) ListConnectorStatuses(_ context.Context, chargeStationId string) ([]*store.ConnectorStatus, error) {
	s.Lock()
	defer s.Unlock()

	connectors := s.connectorStatuses[chargeStationId]
	statuses := make([]*store.ConnectorStatus, 0, len(connectors))
	for _, status := range connectors {
		statusCopy := *status
		statuses = append(statuses, &statusCopy)
	}

	sort.Slice(statuses, func(i, j int) bool {
		if statuses[i].EvseId != statuses[j].EvseId {
			return statuses[i].EvseId < statuses[j].EvseId
		}
		return statuses[i].ConnectorId < statuses[j].ConnectorId
	})

	return statuses, nil
}

// CountConnectorsForOrgs counts the connectors (connector id above 0, of any EVSE) that
// the registered charge stations of the given orgs have reported a status for.
func (s *Store) CountConnectorsForOrgs(_ context.Context, orgIds []string) (int, error) {
	s.Lock()
	defer s.Unlock()

	wanted := make(map[string]bool, len(orgIds))
	for _, orgId := range orgIds {
		wanted[strings.ToLower(orgId)] = true
	}

	count := 0
	for chargeStationId, connectors := range s.connectorStatuses {
		// a status of a charge station that is not registered belongs to no org, and one
		// that is not active has no connectors in use
		if s.chargeStationAuth[chargeStationId] == nil || !wanted[strings.ToLower(s.orgIdForStation(chargeStationId))] {
			continue
		}
		if registered := s.chargeStations[chargeStationId]; registered != nil && registered.State != store.StationStateActive {
			continue
		}
		for connector := range connectors {
			if connector.connectorId > 0 {
				count++
			}
		}
	}
	return count, nil
}

func (s *Store) SetChargeStationStatus(_ context.Context, chargeStationId string, status *store.ChargeStationStatus) error {
	s.Lock()
	defer s.Unlock()

	statusCopy := *status
	statusCopy.UpdatedAt = time.Now()
	// the connectivity fields are written by the ConnectivityStore methods only: like
	// the PostgreSQL upsert, a status without them keeps the stored ones
	if stored, ok := s.chargeStationStatuses[chargeStationId]; ok {
		if statusCopy.LastConnectedAt == nil {
			statusCopy.LastConnectedAt = stored.LastConnectedAt
		}
		if statusCopy.LastDisconnectedAt == nil {
			statusCopy.LastDisconnectedAt = stored.LastDisconnectedAt
		}
		if statusCopy.LastSeenAt == nil {
			statusCopy.LastSeenAt = stored.LastSeenAt
		}
		if statusCopy.ConnectionId == nil {
			statusCopy.ConnectionId = stored.ConnectionId
		}
	}
	s.chargeStationStatuses[chargeStationId] = &statusCopy

	return nil
}

func (s *Store) GetChargeStationStatus(_ context.Context, chargeStationId string) (*store.ChargeStationStatus, error) {
	s.Lock()
	defer s.Unlock()

	status, ok := s.chargeStationStatuses[chargeStationId]
	if !ok {
		return nil, fmt.Errorf("charge station %s %w", chargeStationId, store.ErrNotFound)
	}

	statusCopy := *status
	return &statusCopy, nil
}

func (s *Store) UpdateHeartbeat(_ context.Context, chargeStationId string, timestamp time.Time) error {
	s.Lock()
	defer s.Unlock()

	status, ok := s.chargeStationStatuses[chargeStationId]
	if !ok {
		// Create new status if it doesn't exist
		status = &store.ChargeStationStatus{
			ChargeStationId: chargeStationId,
			Connected:       true,
		}
	}

	status.LastHeartbeat = &timestamp
	status.Connected = true
	status.UpdatedAt = time.Now()
	s.chargeStationStatuses[chargeStationId] = status

	return nil
}

// VariableMonitoringStore implementation

func (s *Store) SetVariableMonitoring(_ context.Context, chargeStationId string, config *store.VariableMonitoringConfig) error {
	s.Lock()
	defer s.Unlock()

	monitors := s.variableMonitoring[chargeStationId]
	now := s.clock.Now()
	if config.Id != 0 {
		old := monitors[config.Id]
		if old == nil {
			return fmt.Errorf("variable monitoring %d of %s: %w", config.Id, chargeStationId, store.ErrNotFound)
		}
		config.CreatedAt = old.CreatedAt
	} else {
		config.Id = s.variableMonitoringNextId
		s.variableMonitoringNextId++
		config.CreatedAt = now
	}
	if config.MonitorId != nil {
		for id, other := range monitors {
			if id != config.Id && other.MonitorId != nil && *other.MonitorId == *config.MonitorId {
				return fmt.Errorf("monitor %d of %s: %w", *config.MonitorId, chargeStationId, store.ErrAlreadyExists)
			}
		}
	}
	config.ChargeStationId = chargeStationId
	config.UpdatedAt = now
	s.putVariableMonitoring(chargeStationId, config)
	return nil
}

// putVariableMonitoring stores a copy of the monitor, with the org of its charge station
// and the defaults of its status and source. The caller holds the lock.
func (s *Store) putVariableMonitoring(chargeStationId string, config *store.VariableMonitoringConfig) {
	if s.variableMonitoring[chargeStationId] == nil {
		s.variableMonitoring[chargeStationId] = make(map[int]*store.VariableMonitoringConfig)
	}
	c := config.Normalized()
	c.OrgId = s.orgIdForStation(chargeStationId)
	config.OrgId = c.OrgId
	s.variableMonitoring[chargeStationId][c.Id] = &c
}

func (s *Store) GetVariableMonitoring(_ context.Context, chargeStationId string, monitorId int) (*store.VariableMonitoringConfig, error) {
	s.Lock()
	defer s.Unlock()

	if m := s.variableMonitoring[chargeStationId][monitorId]; m != nil {
		c := *m
		return &c, nil
	}
	return nil, nil
}

func (s *Store) GetVariableMonitoringByMonitorId(_ context.Context, stationKey string, monitorId int) (*store.VariableMonitoringConfig, error) {
	s.Lock()
	defer s.Unlock()

	if m := s.monitorById(stationKey, monitorId); m != nil {
		c := *m
		return &c, nil
	}
	return nil, fmt.Errorf("monitor %d of %s: %w", monitorId, stationKey, store.ErrNotFound)
}

// monitorById returns the monitor of the charge station with the monitor id, nil when
// there is none. The caller holds the lock.
func (s *Store) monitorById(stationKey string, monitorId int) *store.VariableMonitoringConfig {
	for _, m := range s.variableMonitoring[stationKey] {
		if m.MonitorId != nil && *m.MonitorId == monitorId {
			return m
		}
	}
	return nil
}

func (s *Store) UpsertReportedVariableMonitoring(_ context.Context, stationKey string, configs []*store.VariableMonitoringConfig) error {
	s.Lock()
	defer s.Unlock()

	for _, config := range configs {
		if config.MonitorId == nil {
			return fmt.Errorf("upsert monitors of %s: a monitor without a monitor id", stationKey)
		}
	}
	now := s.clock.Now()
	for _, config := range configs {
		if pending := s.variableMonitoring[stationKey][config.Id]; config.Id != 0 && pending != nil && pending.MonitorId == nil {
			delete(s.variableMonitoring[stationKey], config.Id)
		}
		config.ChargeStationId, config.CreatedAt, config.UpdatedAt = stationKey, now, now
		if old := s.monitorById(stationKey, *config.MonitorId); old != nil {
			config.Id, config.CreatedAt = old.Id, old.CreatedAt
			if config.CommandId == nil {
				config.CommandId = old.CommandId
			}
		} else {
			config.Id = s.variableMonitoringNextId
			s.variableMonitoringNextId++
		}
		s.putVariableMonitoring(stationKey, config)
	}
	return nil
}

func (s *Store) ListVariableMonitoringByCommand(_ context.Context, stationKey, commandId string) ([]*store.VariableMonitoringConfig, error) {
	s.Lock()
	defer s.Unlock()

	result := []*store.VariableMonitoringConfig{}
	for _, m := range s.variableMonitoring[stationKey] {
		if m.CommandId != nil && *m.CommandId == commandId {
			c := *m
			result = append(result, &c)
		}
	}
	sort.Slice(result, func(i, j int) bool { return result[i].Id < result[j].Id })
	return result, nil
}

func (s *Store) DeleteVariableMonitoring(_ context.Context, chargeStationId string, monitorId int) error {
	s.Lock()
	defer s.Unlock()

	monitors := s.variableMonitoring[chargeStationId]
	if monitors != nil {
		delete(monitors, monitorId)
	}
	return nil
}

func (s *Store) ListVariableMonitoring(_ context.Context, chargeStationId string, offset int, limit int) ([]*store.VariableMonitoringConfig, error) {
	s.Lock()
	defer s.Unlock()

	monitors := s.variableMonitoring[chargeStationId]
	ids := maps.Keys(monitors)
	sort.Ints(ids)

	result := []*store.VariableMonitoringConfig{}
	for i, id := range ids {
		if i < offset {
			continue
		}
		if len(result) >= limit {
			break
		}
		c := *monitors[id]
		result = append(result, &c)
	}
	return result, nil
}

// ChargeStationEventStore implementation

func (s *Store) AddChargeStationEvent(_ context.Context, chargeStationId string, event *store.ChargeStationEvent) error {
	s.Lock()
	defer s.Unlock()

	event.Id = s.chargeStationEventNextId
	s.chargeStationEventNextId++
	event.ChargeStationId = chargeStationId
	event.OrgId = s.orgIdForStation(chargeStationId)
	event.CreatedAt = s.clock.Now()

	eventCopy := *event
	if eventCopy.Category == "" {
		eventCopy.Category = store.ChargeStationEventCategoryDevice
	}
	s.chargeStationEvents[chargeStationId] = append(s.chargeStationEvents[chargeStationId], &eventCopy)
	return nil
}

func (s *Store) ListChargeStationEvents(_ context.Context, chargeStationId string, filter store.ChargeStationEventFilter, offset int, limit int) ([]*store.ChargeStationEvent, int, error) {
	s.Lock()
	defer s.Unlock()

	var events []*store.ChargeStationEvent
	for _, e := range s.chargeStationEvents[chargeStationId] {
		if filter.Takes(e) {
			events = append(events, e)
		}
	}
	// the newest first, as the PostgreSQL store lists them
	sort.SliceStable(events, func(i, j int) bool {
		if !events[i].Timestamp.Equal(events[j].Timestamp) {
			return events[i].Timestamp.After(events[j].Timestamp)
		}
		return events[i].Id > events[j].Id
	})
	total := len(events)

	if offset >= total {
		return []*store.ChargeStationEvent{}, total, nil
	}

	end := offset + limit
	if end > total {
		end = total
	}

	return events[offset:end], total, nil
}

// DeviceReportStore implementation

func (s *Store) AddDeviceReport(_ context.Context, chargeStationId string, report *store.DeviceReport) error {
	s.Lock()
	defer s.Unlock()

	report.Id = s.deviceReportNextId
	s.deviceReportNextId++
	report.ChargeStationId = chargeStationId
	report.CreatedAt = s.clock.Now()

	reportCopy := *report
	s.deviceReports[chargeStationId] = append(s.deviceReports[chargeStationId], &reportCopy)
	return nil
}

func (s *Store) ListDeviceReports(_ context.Context, chargeStationId string, offset int, limit int) ([]*store.DeviceReport, int, error) {
	s.Lock()
	defer s.Unlock()

	reports := s.deviceReports[chargeStationId]
	total := len(reports)

	if offset >= total {
		return []*store.DeviceReport{}, total, nil
	}

	end := offset + limit
	if end > total {
		end = total
	}

	return reports[offset:end], total, nil
}
