// SPDX-License-Identifier: Apache-2.0

package config

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"

	"github.com/go-playground/validator/v10"
	"github.com/pelletier/go-toml/v2"
	"github.com/thoughtworks/maeve-csms/manager/cdrs"
	"github.com/thoughtworks/maeve-csms/manager/commands"
	"github.com/thoughtworks/maeve-csms/manager/connectivity"
	"github.com/thoughtworks/maeve-csms/manager/events"
	"github.com/thoughtworks/maeve-csms/manager/files"
	"github.com/thoughtworks/maeve-csms/manager/jobs"
	"github.com/thoughtworks/maeve-csms/manager/msglog"
	"github.com/thoughtworks/maeve-csms/manager/pki"
	"github.com/thoughtworks/maeve-csms/manager/presence"
	"github.com/thoughtworks/maeve-csms/manager/rating"
	"github.com/thoughtworks/maeve-csms/manager/sessionrules"
	"github.com/thoughtworks/maeve-csms/manager/status"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/store/inmemory"
	"github.com/thoughtworks/maeve-csms/manager/tariffdisplay"
	"github.com/thoughtworks/maeve-csms/manager/usage"
)

// BaseConfig provides the data structures that represent the configuration
// and provides the ability to load the configuration from a TOML file.
type BaseConfig struct {
	Api                       ApiSettingsConfig               `mapstructure:"api" toml:"api" validate:"required"`
	Transport                 TransportConfig                 `mapstructure:"transport" toml:"transport" validate:"required"`
	Ocpp                      OcppSettingsConfig              `mapstructure:"ocpp" toml:"ocpp" validate:"required"`
	Observability             ObservabilitySettingsConfig     `mapstructure:"observability" toml:"observability" validate:"required"`
	Storage                   StorageConfig                   `mapstructure:"storage" toml:"storage" validate:"required"`
	ContractCertValidator     ContractCertValidatorConfig     `mapstructure:"contract_cert_validator" toml:"contract_cert_validator" validate:"required"`
	ContractCertProvider      ContractCertProviderConfig      `mapstructure:"contract_cert_provider" toml:"contract_cert_provider" validate:"required"`
	ChargeStationCertProvider ChargeStationCertProviderConfig `mapstructure:"charge_station_cert_provider" toml:"charge_station_cert_provider" validate:"required"`
	TariffService             TariffServiceConfig             `mapstructure:"tariff_service" toml:"tariff_service" validate:"required"`
	Jobs                      JobsConfig                      `mapstructure:"jobs" toml:"jobs"`
	Tenancy                   TenancyConfig                   `mapstructure:"tenancy" toml:"tenancy"`
	Events                    EventsConfig                    `mapstructure:"events" toml:"events"`
	Connectivity              ConnectivityConfig              `mapstructure:"connectivity" toml:"connectivity"`
	Commands                  CommandsConfig                  `mapstructure:"commands" toml:"commands"`
	Cdr                       CdrConfig                       `mapstructure:"cdr" toml:"cdr"`
	SessionRules              SessionRulesConfig              `mapstructure:"session_rules" toml:"session_rules"`
	Ocpp201                   Ocpp201Config                   `mapstructure:"ocpp201" toml:"ocpp201"`
	ChargingProfiles          ChargingProfilesConfig          `mapstructure:"charging_profiles" toml:"charging_profiles"`
	MessageLog                MessageLogConfig                `mapstructure:"message_log" toml:"message_log"`
	StatusHistory             StatusHistoryConfig             `mapstructure:"status_history" toml:"status_history"`
	Presence                  PresenceConfig                  `mapstructure:"presence" toml:"presence"`
	Usage                     UsageConfig                     `mapstructure:"usage" toml:"usage"`
	Vault                     VaultConfig                     `mapstructure:"vault" toml:"vault"`
	PKI                       PKIConfig                       `mapstructure:"pki" toml:"pki"`
	Files                     FilesConfig                     `mapstructure:"files" toml:"files"`
	TenantData                TenantDataConfig                `mapstructure:"tenant_data" toml:"tenant_data"`
	LegalArchive              LegalArchiveConfig              `mapstructure:"legal_archive" toml:"legal_archive"`
	Ocpi                      *OcpiConfig                     `mapstructure:"ocpi,omitempty" toml:"ocpi,omitempty"`
	// Nats is validated by Validate only when NATS is used.
	Nats *NatsConfig `mapstructure:"nats,omitempty" toml:"nats,omitempty" validate:"-"`
}

// ChargingProfilesConfig configures the charging profiles that the manager sends.
type ChargingProfilesConfig struct {
	// SessionLimitStackLevel is the stack level of the TxProfile that limits a session
	// (PUT /cs/{csId}/transaction/{transactionId}/limit): 0 (the default) or more.
	SessionLimitStackLevel int `mapstructure:"session_limit_stack_level" toml:"session_limit_stack_level"`
}

// DefaultConfig provides the default configuration. The configuration
// read from the TOML file will overlay this configuration.
var DefaultConfig = BaseConfig{
	Api: ApiSettingsConfig{
		Addr:         "localhost:9410",
		InternalAddr: "localhost:9412",
		Host:         "localhost",
		WsPort:       80,
		WssPort:      443,
		OrgName:      "Thoughtworks",
		Auth: AuthConfig{
			Mode:               "jwt",
			Issuer:             "platform",
			Audience:           "maeve",
			MinRefreshInterval: "5m",
			ClockSkew:          "5s",
			MaxTokenLifetime:   "120s",
			Dev: AuthDevConfig{
				OrgScope: "subtree",
			},
		},
	},
	// NATS is the default transport. The MQTT settings stay, so that type = "mqtt"
	// works without further keys.
	Transport: TransportConfig{
		Type: "nats",
		Mqtt: &MqttSettingsConfig{
			Urls:              []string{"mqtt://localhost:1883"},
			Prefix:            "cs",
			Group:             "manager",
			ConnectTimeout:    "10s",
			ConnectRetryDelay: "1s",
			KeepAliveInterval: "10s",
		},
	},
	Ocpp: OcppSettingsConfig{
		HeartbeatInterval: "5m",
		Ocpp16Enabled:     true,
		Ocpp201Enabled:    true,
	},
	Observability: ObservabilitySettingsConfig{
		LogFormat: "text",
	},
	Storage: StorageConfig{
		Type: "in_memory",
	},
	ContractCertValidator: ContractCertValidatorConfig{
		Type: "ocsp",
		Ocsp: &OcspContractCertValidatorConfig{
			RootCertProvider: RootCertProviderConfig{
				Type: "file",
				File: &FileRootCertProviderConfig{
					FileNames: []string{"root_ca.pem"},
				},
			},
			MaxAttempts: 1,
		},
	},
	ContractCertProvider: ContractCertProviderConfig{
		Type: "default",
	},
	ChargeStationCertProvider: ChargeStationCertProviderConfig{
		Type: "default",
	},
	TariffService: TariffServiceConfig{
		Type:                "ocpi",
		FallbackCurrency:    "EUR",
		RoundingScale:       rating.DefaultRounding().Scale,
		RoundingMode:        string(rating.DefaultRounding().Mode),
		RunningCostInterval: DefaultRunningCostInterval.String(),
		IdleDetection: IdleDetectionConfig{
			ChargingPowerShare: rating.DefaultChargingPowerShare,
			MinChargingPowerW:  rating.DefaultMinChargingPowerW,
			TimestampTolerance: rating.DefaultTimestampTolerance.String(),
			FreshSession:       rating.DefaultFreshSession.String(),
		},
	},
	Jobs: JobsConfig{
		Runner:                    "nats_kv",
		LeaseBucket:               jobs.DefaultLeaseBucket,
		LeaseTTL:                  jobs.DefaultLeaseTTL.String(),
		EnsureBucket:              false,
		BucketReplicas:            1,
		SyncInterval:              "1m",
		SyncRetryAfter:            "2m",
		ReservationExpiryInterval: "1m",
	},
	Tenancy: TenancyConfig{
		DefaultOrgId: store.LegacyOrgId,
		Mode:         "single",
		CacheTTL:     "30s",
	},
	Events: EventsConfig{
		Enabled:         true,
		RelayEnabled:    true,
		SubjectPrefix:   events.DefaultSubjectPrefix,
		Stream:          events.DefaultStreamName,
		StreamReplicas:  1,
		StreamMaxAge:    "720h",
		RelayInterval:   "1s",
		RelayBatchSize:  events.DefaultRelayBatchSize,
		OutboxRetention: "720h",
		PurgeInterval:   "1h",
	},
	Connectivity: ConnectivityConfig{
		LastSeenWriteInterval: connectivity.DefaultSeenWriteEvery.String(),
		StaleAfter:            connectivity.DefaultStaleAfter.String(),
		SweepInterval:         connectivity.DefaultSweepInterval.String(),
	},
	Commands: CommandsConfig{
		ResponseTimeout:      commands.DefaultResponseTimeout.String(),
		ConnectDispatchDelay: commands.DefaultConnectDispatchDelay.String(),
		SweepInterval:        commands.DefaultSweepInterval.String(),
		DefaultTTL:           commands.DefaultTTL.String(),
		MaxTTL:               commands.DefaultMaxTTL.String(),
		Retention:            commands.DefaultRetention.String(),
		RemoteStartWindow:    commands.DefaultRemoteStartWindow.String(),
		RemoteStopWindow:     commands.DefaultRemoteStopWindow.String(),
		AvailabilityWindow:   commands.DefaultAvailabilityWindow.String(),
	},
	Cdr: CdrConfig{
		FinalizeDelay: "0s",
		SweepInterval: cdrs.DefaultSweepInterval.String(),
	},
	SessionRules: SessionRulesConfig{
		Enabled:           true,
		FailClosed:        false,
		StopCommandTTL:    sessionrules.DefaultStopCommandTTL.String(),
		TimeLimitInterval: sessionrules.DefaultTimeLimitInterval.String(),
		EventRetention:    sessionrules.DefaultEventRetention.String(),
	},
	Ocpp201: Ocpp201Config{
		CostUpdatedInterval:      DefaultCostUpdatedInterval.String(),
		CostUpdatedMinDelta:      DefaultCostUpdatedMinDelta,
		AutoBaseReport:           true,
		TotalCostFallbackMessage: tariffdisplay.DefaultTotalCostFallbackMessage,
		TariffDisplayMessage:     false,
		TariffDisplayMessageId:   tariffdisplay.DefaultIdleDisplayMessageId,
	},
	MessageLog: MessageLogConfig{
		Enabled:         true,
		MaxPayloadBytes: msglog.DefaultMaxPayloadBytes,
		BufferSize:      msglog.DefaultBufferSize,
		BatchSize:       msglog.DefaultBatchSize,
		FlushInterval:   msglog.DefaultFlushInterval.String(),
		RetentionDays:   msglog.DefaultRetentionDays,
		PrecreateDays:   msglog.DefaultPrecreateDays,
		MemoryCapacity:  inmemory.DefaultMessageLogCapacity,
	},
	StatusHistory: StatusHistoryConfig{
		RetentionDays: status.DefaultRetentionDays,
	},
	Presence: PresenceConfig{
		Throttle:      presence.DefaultThrottle.String(),
		RetentionDays: presence.DefaultRetentionDays,
	},
	Usage: UsageConfig{
		CompletenessLag: usage.DefaultCompletenessLag.String(),
	},
	// no address: the manager has no connection to Vault
	Vault: VaultConfig{ // #nosec G101 -- the name of a file and of an environment variable, not credentials
		AuthMethod:              pki.VaultAuthKubernetes,
		KubernetesRole:          "maeve-manager",
		KubernetesMount:         "kubernetes",
		ServiceAccountTokenFile: "/var/run/secrets/kubernetes.io/serviceaccount/token",
		TokenEnv:                "VAULT_TOKEN",
		RequestTimeout:          pki.DefaultVaultRequestTimeout.String(),
	},
	PKI: PKIConfig{
		KeyBackend:           pki.SchemeVaultTransit,
		TransitMount:         "transit",
		TransitKeyType:       "ecdsa-p256",
		TenantKeyPrefix:      "station-tenant-",
		IntermediateValidity: "43800h",
		RotateBefore:         "4380h",
		AutoProvision:        true,
	},
	// off: nothing of the section is read. The references name the files that a Vault
	// agent renders; nothing secret is in the configuration itself.
	Files: FilesConfig{ // #nosec G101 -- the names of files, not credentials
		Enabled:    false,
		Backend:    filesBackendS3,
		HttpAddr:   ":9413",
		SigningKey: "file:/vault/secrets/maeve-files-signing-key",
		MaxUploadBytes: FilesMaxUploadBytesConfig{
			Firmware: 512 << 20,
			Station:  100 << 20,
		},
		DownloadMode:       string(files.URLModePresigned),
		OperatorUploadMode: string(files.URLModePresigned),
		OperatorURLTTL:     "15m",
		Retention: FilesRetentionConfig{
			Diagnostics: "720h",
			Log:         "720h",
			Firmware:    "0s",
			Pending:     "48h",
		},
		FirmwareURLTTL: "24h",
		UploadURLTTL:   "24h",
		// GetDiagnostics: ftp when the FTP ingress is on, https otherwise
		DefaultUploadProtocol: FilesUploadProtocolConfig{GetLog: string(store.TransferProtocolHTTPS)},
		DefaultDownloadProtocol: FilesDownloadProtocolConfig{
			UpdateFirmware:       string(store.TransferProtocolHTTPS),
			SignedUpdateFirmware: string(store.TransferProtocolHTTPS),
		},
		S3: FilesS3Config{ // #nosec G101 -- the names of files, not credentials
			UseSSL:          true,
			PublicUseSSL:    true,
			Region:          "us-east-1",
			PathStyle:       true,
			AccessKeyID:     "file:/vault/secrets/maeve-files-s3-access-key-id",
			SecretAccessKey: "file:/vault/secrets/maeve-files-s3-secret-access-key",
		},
		// off: the manager hands out no FTP URL. On, public_host_name has no default
		FTP: FilesFTPConfig{
			Enabled:                  false,
			ListenAddr:               ":21",
			PassivePortStart:         30000,
			PassivePortEnd:           30049,
			TLSMode:                  "optional",
			TLSCertFile:              "/tls/tls.crt",
			TLSKeyFile:               "/tls/tls.key",
			MaxClients:               200,
			IdleTimeout:              "60s",
			MaxSession:               "15m",
			MaxFailedLoginsPerMinute: 10,
			// :9413 is files.http_addr
			HealthAddr: ":9414",
		},
	},
	// no export is made until the control plane asks for one, and none without [files]
	TenantData: TenantDataConfig{
		ExportURLTTL:    "24h",
		ExportRetention: "720h",
	},
	// off: nothing connects. The references name the files that a Vault agent renders;
	// nothing secret is in the configuration itself.
	LegalArchive: LegalArchiveConfig{
		Enabled:          false,
		Prefix:           "cpms/",
		DefaultRetention: "87600h",
		S3: LegalArchiveS3Config{ // #nosec G101 -- the names of files, not credentials
			UseSSL:          true,
			Region:          "us-east-1",
			PathStyle:       true,
			AccessKeyID:     "file:/vault/secrets/maeve-legal-archive-s3-access-key-id",
			SecretAccessKey: "file:/vault/secrets/maeve-legal-archive-s3-secret-access-key",
		},
	},
	Nats: &NatsConfig{
		Urls: []string{"nats://localhost:4222"},
	},
}

// Load reads TOML configuration from a reader. A panic of the TOML reader is an error:
// it panics on an integer, such as 0, given for a float.
func (c *BaseConfig) Load(reader io.Reader) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("the configuration could not be read (%v): a number that is a float, such as "+
				"ocpp201.cost_updated_min_delta, needs a decimal point, such as 0.0 instead of 0", r)
		}
	}()
	decoder := toml.NewDecoder(reader)
	err = decoder.Decode(c)
	if err != nil {
		return err
	}
	c.replaceDefaults()
	return nil
}

// LoadFromFile reads TOML configuration from a file.
func (c *BaseConfig) LoadFromFile(configFile string) error {
	//#nosec G304 - only files specified by the person running the application will be loaded
	f, err := os.Open(configFile)
	if err != nil {
		return err
	}
	err = c.Load(bufio.NewReader(f))
	c.replaceDefaults()
	return err
}

// replaceDefaults removes any default configuration (defined in DefaultConfig)
// that has been replaced by configuration loaded from the file: this happens
// when the configured `type` is different from the default
func (c *BaseConfig) replaceDefaults() {
	if c.Ocpi != nil {
		c.Ocpi.applyDefaults()
	}
	switch c.ContractCertValidator.Type {
	case "ocsp":
		if c.ContractCertValidator.Ocsp != nil {
			if c.ContractCertValidator.Ocsp.RootCertProvider.Type != "file" {
				c.ContractCertValidator.Ocsp.RootCertProvider.File = nil
			}
		}
	}
}

// Validate ensures that the configuration is structurally valid.
func (c *BaseConfig) Validate() error {
	if c.TariffService.Type == legacyTariffServiceType {
		return errLegacyTariffService
	}

	// also for a configuration that was built in code, not loaded
	if c.Ocpi != nil {
		c.Ocpi.applyDefaults()
	}

	validate := validator.New()

	err := validate.Struct(c)
	if err != nil {
		return err
	}

	if c.usesNats() {
		if c.Nats == nil {
			switch {
			case c.Transport.Type == "nats":
				return fmt.Errorf("the [nats] section is required with transport type %q", c.Transport.Type)
			case c.relaysEvents():
				return errors.New("the [nats] section is required to relay the domain events to JetStream (events.relay_enabled)")
			default:
				return errors.New(`the [nats] section is required to run the background jobs with jobs runner "nats_kv" (use "local" for a single instance without NATS)`)
			}
		}
		err = validate.Struct(c.Nats)
		if err != nil {
			return err
		}
	}
	return nil
}

// usesNats reports whether something needs the connection to NATS: the NATS transport,
// the relay of the domain events or the leases of the background jobs.
func (c *BaseConfig) usesNats() bool {
	return c.Transport.Type == "nats" || c.relaysEvents() || c.Jobs.usesLeasedRunner()
}
