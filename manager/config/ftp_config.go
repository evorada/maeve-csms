// SPDX-License-Identifier: Apache-2.0

package config

import (
	"context"
	"errors"
	"fmt"
	stdslog "log/slog"
	"net"
	"net/url"
	"os"
	"time"

	"golang.org/x/exp/slog"
	"k8s.io/utils/clock"

	"github.com/thoughtworks/maeve-csms/manager/commands"
	"github.com/thoughtworks/maeve-csms/manager/files"
	"github.com/thoughtworks/maeve-csms/manager/files/ftp"
	"github.com/thoughtworks/maeve-csms/manager/pki"
	"github.com/thoughtworks/maeve-csms/manager/store"
)

// ftpResolveTimeout bounds the lookup of files.ftp.public_host_name when files.ftp.public_ip
// is empty.
var ftpResolveTimeout = 10 * time.Second

// FilesFTPConfig configures the FTP ingress: the FTP and FTPS server (manager ftp) through
// which the charge stations that cannot use HTTPS upload their diagnostics and logs and
// download firmware. It runs as a process of its own, with one replica. Enabled, the
// manager hands out FTP URLs that name PublicHostName; off, nothing of the section is
// read.
type FilesFTPConfig struct {
	// Enabled turns the FTP ingress on.
	Enabled bool `mapstructure:"enabled" toml:"enabled"`
	// ListenAddr is the address of the control port: plain FTP and explicit FTPS.
	ListenAddr string `mapstructure:"listen_addr" toml:"listen_addr"`
	// PublicHostName is the host, with a port when it is not 21, that the FTP URLs name,
	// e.g. "ftp.example.com". It is required when the FTP ingress is on.
	PublicHostName string `mapstructure:"public_host_name" toml:"public_host_name"`
	// PublicIP is the IPv4 address that a PASV reply announces: the address of the load
	// balancer. Empty, manager ftp looks PublicHostName up when it starts.
	PublicIP string `mapstructure:"public_ip" toml:"public_ip"`
	// PassivePortStart and PassivePortEnd are the first and the last port of the passive
	// data connections; the load balancer forwards each of them.
	PassivePortStart int `mapstructure:"passive_port_start" toml:"passive_port_start"`
	PassivePortEnd   int `mapstructure:"passive_port_end" toml:"passive_port_end"`
	// TLSMode is "optional" (plain FTP and explicit FTPS), "required" (explicit FTPS
	// only) or "disabled" (plain FTP only).
	TLSMode string `mapstructure:"tls_mode" toml:"tls_mode"`
	// TLSCertFile and TLSKeyFile are the PEM files of the certificate and its key, read
	// again when they change. They are not read when TLSMode is "disabled".
	TLSCertFile string `mapstructure:"tls_cert_file" toml:"tls_cert_file"`
	TLSKeyFile  string `mapstructure:"tls_key_file" toml:"tls_key_file"`
	// ImplicitTLSAddr is the address of the control port of implicit FTPS, e.g. ":990";
	// empty starts none.
	ImplicitTLSAddr string `mapstructure:"implicit_tls_addr" toml:"implicit_tls_addr"`
	// MaxClients is the most control connections at the same time.
	MaxClients int `mapstructure:"max_clients" toml:"max_clients"`
	// IdleTimeout ends a control connection without a command for so long, MaxSession
	// one that is open for so long.
	IdleTimeout string `mapstructure:"idle_timeout" toml:"idle_timeout"`
	MaxSession  string `mapstructure:"max_session" toml:"max_session"`
	// MaxFailedLoginsPerMinute is how many logins from one address may fail in a minute
	// before every further login from it is refused until the minute is over.
	MaxFailedLoginsPerMinute int `mapstructure:"max_failed_logins_per_minute" toml:"max_failed_logins_per_minute"`
	// HealthAddr is the address of the HTTP listener of /health and /metrics; empty
	// starts none.
	HealthAddr string `mapstructure:"health_addr" toml:"health_addr"`
}

// parseFilesFTPConfig checks [files.ftp] and returns it as the FTP ingress takes it,
// without looking up the public host name. An error names the key in the TOML file.
func parseFilesFTPConfig(cfg *FilesFTPConfig) (ftp.Config, error) {
	parsed := ftp.Config{
		ListenAddr:               cfg.ListenAddr,
		ImplicitTLSAddr:          cfg.ImplicitTLSAddr,
		PublicIP:                 cfg.PublicIP,
		PassivePortStart:         cfg.PassivePortStart,
		PassivePortEnd:           cfg.PassivePortEnd,
		TLSMode:                  ftp.TLSMode(cfg.TLSMode),
		MaxClients:               cfg.MaxClients,
		MaxFailedLoginsPerMinute: cfg.MaxFailedLoginsPerMinute,
	}
	var err error

	if cfg.ListenAddr == "" {
		return parsed, errors.New(`files.ftp.listen_addr is required: the address of the control port, e.g. ":21"`)
	}
	if err = validListenAddr(cfg.ListenAddr); err != nil {
		return parsed, fmt.Errorf(`files.ftp.listen_addr must be a host and a port, e.g. ":21": %w`, err)
	}
	switch {
	case cfg.PublicHostName == "":
		return parsed, errors.New("files.ftp.public_host_name is required with files.ftp.enabled: the host that the FTP URLs name, e.g. ftp.example.com")
	case !files.ValidFTPPublicHostName(cfg.PublicHostName):
		return parsed, fmt.Errorf("files.ftp.public_host_name must be a host, with a port when it is not 21, e.g. ftp.example.com: %q", cfg.PublicHostName)
	}
	if cfg.PublicIP != "" {
		if ip := net.ParseIP(cfg.PublicIP); ip == nil || ip.To4() == nil || ip.String() != cfg.PublicIP {
			return parsed, fmt.Errorf("files.ftp.public_ip must be empty or an IPv4 address, e.g. 203.0.113.10 (a PASV reply announces IPv4 only): %q", cfg.PublicIP)
		}
	}
	switch {
	case cfg.PassivePortStart < 1024 || cfg.PassivePortStart > 65535:
		return parsed, fmt.Errorf("files.ftp.passive_port_start must be a port of 1024 to 65535: %d", cfg.PassivePortStart)
	case cfg.PassivePortEnd < 1024 || cfg.PassivePortEnd > 65535:
		return parsed, fmt.Errorf("files.ftp.passive_port_end must be a port of 1024 to 65535: %d", cfg.PassivePortEnd)
	case cfg.PassivePortEnd < cfg.PassivePortStart:
		return parsed, fmt.Errorf("files.ftp.passive_port_end (%d) must not be below files.ftp.passive_port_start (%d)", cfg.PassivePortEnd, cfg.PassivePortStart)
	}
	switch parsed.TLSMode {
	case ftp.TLSOptional, ftp.TLSRequired:
		if cfg.TLSCertFile == "" || cfg.TLSKeyFile == "" {
			return parsed, fmt.Errorf(`files.ftp.tls_cert_file and files.ftp.tls_key_file are required with files.ftp.tls_mode %q`, cfg.TLSMode)
		}
	case ftp.TLSDisabled:
	default:
		return parsed, fmt.Errorf(`files.ftp.tls_mode must be "optional", "required" or "disabled": %q`, cfg.TLSMode)
	}
	if err = validListenAddr(cfg.ImplicitTLSAddr); err != nil {
		return parsed, fmt.Errorf(`files.ftp.implicit_tls_addr must be empty or a host and a port, e.g. ":990": %w`, err)
	}
	if cfg.ImplicitTLSAddr != "" && parsed.TLSMode == ftp.TLSDisabled {
		return parsed, errors.New(`files.ftp.implicit_tls_addr needs TLS: it must be empty with files.ftp.tls_mode "disabled"`)
	}
	if cfg.MaxClients < 1 {
		return parsed, fmt.Errorf("files.ftp.max_clients must be at least 1: %d", cfg.MaxClients)
	}
	if parsed.IdleTimeout, err = parsePositiveDuration("files.ftp.idle_timeout", cfg.IdleTimeout, false); err != nil {
		return parsed, err
	}
	// the FTP server counts the idle time in whole seconds
	if parsed.IdleTimeout < time.Second {
		return parsed, fmt.Errorf("files.ftp.idle_timeout must be 1s at least: %s", cfg.IdleTimeout)
	}
	if parsed.MaxSession, err = parsePositiveDuration("files.ftp.max_session", cfg.MaxSession, false); err != nil {
		return parsed, err
	}
	if cfg.MaxFailedLoginsPerMinute < 1 {
		return parsed, fmt.Errorf("files.ftp.max_failed_logins_per_minute must be at least 1: %d", cfg.MaxFailedLoginsPerMinute)
	}
	if err = validListenAddr(cfg.HealthAddr); err != nil {
		return parsed, fmt.Errorf(`files.ftp.health_addr must be empty or a host and a port, e.g. ":9414": %w`, err)
	}
	return parsed, nil
}

// publicFTPAddress returns the IPv4 address that the PASV replies announce: public_ip, or
// the first IPv4 address of public_host_name.
func publicFTPAddress(ctx context.Context, cfg *FilesFTPConfig, resolver *net.Resolver) (string, error) {
	if cfg.PublicIP != "" {
		return cfg.PublicIP, nil
	}
	u, err := url.Parse("ftp://" + cfg.PublicHostName + "/")
	if err != nil {
		return "", fmt.Errorf("files.ftp.public_host_name: %w", err)
	}
	host := u.Hostname()
	if ip := net.ParseIP(host); ip != nil {
		if ip.To4() == nil {
			return "", fmt.Errorf("files.ftp.public_host_name is an IPv6 address: set files.ftp.public_ip to the IPv4 address that the PASV replies announce")
		}
		return ip.String(), nil
	}
	ctx, cancel := context.WithTimeout(ctx, ftpResolveTimeout)
	defer cancel()
	ips, err := resolver.LookupIP(ctx, "ip4", host)
	if err != nil || len(ips) == 0 {
		return "", fmt.Errorf("files.ftp.public_ip is empty and files.ftp.public_host_name %q has no IPv4 address (%v): set files.ftp.public_ip to the address of the load balancer, which the PASV replies announce", host, err)
	}
	return ips[0].String(), nil
}

// FTP is what the FTP ingress (manager ftp) works with.
type FTP struct {
	// Storage keeps the records of the files and their credentials.
	Storage store.Engine
	// Files hands out the file service; it may wait for a secret of Vault, and whoever
	// starts the ingress runs it (Run).
	Files *files.Provider
	// Vault is the connection to Vault, nil without [vault] address. Whoever starts the
	// ingress runs it (Run), which keeps its token renewed.
	Vault *pki.VaultClient
	// Server is how the FTP server listens, with the public address of the PASV
	// replies.
	Server ftp.Config
	// TLSCertFile and TLSKeyFile are the PEM files of FTPS; empty when TLS is disabled.
	TLSCertFile, TLSKeyFile string
	// HealthAddr is the address of /health and /metrics; empty for none.
	HealthAddr string
}

// Close gives the connections of the storage back.
func (f *FTP) Close() {
	if closer, ok := f.Storage.(interface{ Close() }); ok {
		closer.Close()
	}
}

// ConfigureFTP creates what the FTP ingress works with, from the configuration of the
// manager: the log format, the storage, the file service and the settings of [files.ftp].
// Nothing else of the manager is created: no listener, no connection to MQTT or NATS, no
// job.
//
// The ingress needs the postgres storage, which it shares with the manager: in any other
// storage the records of the files that the manager creates are not seen by the ingress.
// It works on the database as it is: the migrations are never run here. [files] and
// [files.ftp] must be enabled.
func ConfigureFTP(ctx context.Context, cfg *BaseConfig) (*FTP, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	if cfg.Storage.Type != "postgres" {
		return nil, fmt.Errorf(`manager ftp needs storage.type "postgres": the ingress reads the records of the files that the manager writes, which the %s storage does not share between processes`, cfg.Storage.Type)
	}
	switch {
	case !cfg.Files.Enabled:
		return nil, errors.New("manager ftp needs files.enabled: the FTP ingress is part of the file service")
	case !cfg.Files.FTP.Enabled:
		return nil, errors.New("manager ftp needs files.ftp.enabled: with it off, the manager hands out no FTP URL")
	}

	// the FTP server logs through log/slog, the ingress through golang.org/x/exp/slog
	switch cfg.Observability.LogFormat {
	case "json":
		slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stdout, nil)))
		stdslog.SetDefault(stdslog.New(stdslog.NewJSONHandler(os.Stdout, nil)))
	case "text":
		slog.SetDefault(slog.New(slog.NewTextHandler(os.Stdout, nil)))
		stdslog.SetDefault(stdslog.New(stdslog.NewTextHandler(os.Stdout, nil)))
	default:
		return nil, fmt.Errorf("unknown log format: %s", cfg.Observability.LogFormat)
	}

	settings, err := parseFilesFTPConfig(&cfg.Files.FTP)
	if err != nil {
		return nil, err
	}
	tenantData, err := parseTenantDataConfig(&cfg.TenantData)
	if err != nil {
		return nil, err
	}
	if settings.PublicIP, err = publicFTPAddress(ctx, &cfg.Files.FTP, net.DefaultResolver); err != nil {
		return nil, err
	}
	vault, err := getVaultClient(&cfg.Vault)
	if err != nil {
		return nil, err
	}

	storage := cfg.Storage
	postgresStorage := *cfg.Storage.PostgresStorage
	postgresStorage.RunMigrations = false
	storage.PostgresStorage = &postgresStorage
	engine, err := getStorage(ctx, &storage, &cfg.MessageLog)
	if err != nil {
		return nil, err
	}
	result := &FTP{Storage: engine, Vault: vault, Server: settings, HealthAddr: cfg.Files.FTP.HealthAddr}
	// an upload that a command asked for completes the command here too: the progress
	// and its event go to the store and its outbox, which the manager relays
	var uploads files.UploadListener
	if cfg.Storage.Type != "firestore" {
		uploads = &commands.Tracker{Store: engine, Tx: engine, Clock: clock.RealClock{},
			Events: getEventEmitter(&cfg.Events, cfg.Storage.Type, engine, nil)}
	}
	result.Files, err = getFilesService(ctx, &cfg.Files, tenantData.exportRetention, cfg.Storage.Type, engine, vault, uploads)
	if err != nil {
		result.Close()
		return nil, err
	}
	if settings.TLSMode != ftp.TLSDisabled {
		result.TLSCertFile, result.TLSKeyFile = cfg.Files.FTP.TLSCertFile, cfg.Files.FTP.TLSKeyFile
	} else {
		slog.Warn("the FTP ingress takes plain FTP only (files.ftp.tls_mode \"disabled\"): the credentials and the files are sent in the clear")
	}
	slog.Info("the FTP ingress is configured", "listen_addr", settings.ListenAddr, "implicit_tls_addr", settings.ImplicitTLSAddr,
		"public_host_name", cfg.Files.FTP.PublicHostName, "public_ip", settings.PublicIP,
		"passive_ports", fmt.Sprintf("%d-%d", settings.PassivePortStart, settings.PassivePortEnd), "tls_mode", settings.TLSMode)
	return result, nil
}
