// SPDX-License-Identifier: Apache-2.0

package store

type Engine interface {
	ChargeStationAuthStore
	ChargeStationSettingsStore
	ChargeStationRuntimeDetailsStore
	ChargeStationInstallCertificatesStore
	ChargeStationTriggerMessageStore
	ChargeStationDataTransferStore
	ChargeStationClearCacheStore
	ChargeStationChangeAvailabilityStore
	ChargeStationCertificateQueryStore
	ChargeStationCertificateDeletionStore
	TokenStore
	TransactionStore
	RemoteTransactionRequestStore
	CertificateStore
	OcpiStore
	LocationStore
	ChargingProfileStore
	FirmwareStore
	FirmwareUpdateRequestStore
	LocalAuthListStore
	ReservationStore
	MeterValuesStore
	DisplayMessageStore
	ResetRequestStore
	UnlockConnectorRequestStore
	DiagnosticsRequestStore
	LogRequestStore
	StatusStore
	ConnectivityStore
	VariableMonitoringStore
	ChargeStationEventStore
	DeviceReportStore
	DeviceModelStore
	TenantStore
	Transactor
	OutboxStore
	CommandStore
	AssetStore
	ChargeStationRegistryStore
	InventoryStore
	TariffStore
	TokenGroupStore
	CdrStore
	SessionRuleStore
	MessageLogStore
	StatusHistoryStore
	PresenceStore
	TrustStore
	FileStore
	TenantDataJobStore
	TenantDataStore
}
