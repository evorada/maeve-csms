// SPDX-License-Identifier: Apache-2.0

package config

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"
	"time"

	"golang.org/x/exp/slog"
	"k8s.io/utils/clock"

	"github.com/thoughtworks/maeve-csms/manager/files"
	"github.com/thoughtworks/maeve-csms/manager/pki"
	"github.com/thoughtworks/maeve-csms/manager/store"
)

// filesBucketCheckTimeout bounds the question to the object store whether the bucket of the
// files exists, when the manager starts.
var filesBucketCheckTimeout = 15 * time.Second

// FilesConfig configures the file service: where the firmware images of the operators and
// the uploads of the charge stations (diagnostics, logs) are kept, how they travel and how
// long they are kept. It is off by default.
//
// Nothing secret is written into this section. The signing key and the access key of the
// object store are named by a reference each, which the manager reads when it starts:
// "file:/path" (a file that a Vault agent renders), "env:NAME" or
// "vault-kv://<mount>/<path>#<key>" (read from Vault, see [vault]). A secret that Vault
// does not give does not stop the manager: it starts without the file service and tries
// again until the secret can be read.
type FilesConfig struct {
	// Enabled turns the file service on. Off, nothing of this section is read.
	Enabled bool `mapstructure:"enabled" toml:"enabled"`
	// Backend is where the content of the files is kept: "s3" (an S3 object store, as
	// MinIO is one) or "memory" (in the memory of the manager, for development and tests).
	Backend string `mapstructure:"backend" toml:"backend"`
	// PublicBaseURL is the URL under which the charge stations and the operators reach
	// the file endpoints of the manager, without a slash at its end.
	PublicBaseURL string `mapstructure:"public_base_url" toml:"public_base_url"`
	// HttpAddr is the address of the listener of the file endpoints (GET /d/{token},
	// PUT and POST /u/{token}): plain HTTP, behind an ingress that ends TLS for the
	// public host of PublicBaseURL. Empty starts no listener.
	HttpAddr string `mapstructure:"http_addr" toml:"http_addr"`
	// SigningKey is the reference to the key that signs the tokens in the URLs of the
	// file endpoints: at least 32 bytes.
	SigningKey string `mapstructure:"signing_key" toml:"signing_key"`
	// MaxUploadBytes are the size limits of the files.
	MaxUploadBytes FilesMaxUploadBytesConfig `mapstructure:"max_upload_bytes" toml:"max_upload_bytes"`
	// DownloadMode is how the URL of an HTTPS download is made: "presigned" (signed by
	// the object store, which then serves the download) or "endpoint" (through the
	// manager). OperatorUploadMode is the same for the upload of an operator.
	DownloadMode       string `mapstructure:"download_mode" toml:"download_mode"`
	OperatorUploadMode string `mapstructure:"operator_upload_mode" toml:"operator_upload_mode"`
	// OperatorURLTTL is how long the upload URL of an operator is valid.
	OperatorURLTTL string `mapstructure:"operator_url_ttl" toml:"operator_url_ttl"`
	// Retention says how long the files are kept.
	Retention FilesRetentionConfig `mapstructure:"retention" toml:"retention"`
	// FirmwareURLTTL is how long the URL of a firmware image that a command hands to a
	// charge station is valid after the time from which the charge station downloads it,
	// and UploadURLTTL how long the URL to which a command has a charge station upload
	// its diagnostics or a log is valid before the retries of the charge station. Neither
	// is longer than 168h; a URL that would be is cut to it.
	FirmwareURLTTL string `mapstructure:"firmware_url_ttl" toml:"firmware_url_ttl"`
	UploadURLTTL   string `mapstructure:"upload_url_ttl" toml:"upload_url_ttl"`
	// DefaultUploadProtocol and DefaultDownloadProtocol are the protocols of the
	// transfers of the commands that name none, by OCPP action: "https", "ftp" or "ftps"
	// (these two need files.ftp.enabled).
	DefaultUploadProtocol   FilesUploadProtocolConfig   `mapstructure:"default_upload_protocol" toml:"default_upload_protocol"`
	DefaultDownloadProtocol FilesDownloadProtocolConfig `mapstructure:"default_download_protocol" toml:"default_download_protocol"`
	// S3 is the object store of the backend "s3".
	S3 FilesS3Config `mapstructure:"s3" toml:"s3"`
	// FTP is the FTP ingress (manager ftp), through which the charge stations that cannot
	// use HTTPS upload and download files.
	FTP FilesFTPConfig `mapstructure:"ftp" toml:"ftp"`
}

// FilesMaxUploadBytesConfig are the size limits of the files, in bytes.
type FilesMaxUploadBytesConfig struct {
	// Firmware is the most bytes of a firmware image.
	Firmware int64 `mapstructure:"firmware" toml:"firmware"`
	// Station is the most bytes of a file that a charge station uploads.
	Station int64 `mapstructure:"station" toml:"station"`
}

// FilesRetentionConfig says how long the files of each kind are kept after their upload;
// "0s" keeps them until they are deleted by hand. Pending is how long a file may wait for
// its upload.
type FilesRetentionConfig struct {
	Diagnostics string `mapstructure:"diagnostics" toml:"diagnostics"`
	Log         string `mapstructure:"log" toml:"log"`
	Firmware    string `mapstructure:"firmware" toml:"firmware"`
	Pending     string `mapstructure:"pending" toml:"pending"`
}

// FilesUploadProtocolConfig are the protocols of the uploads of the OCPP 1.6 commands that
// name none. Empty is the default: for GetDiagnostics ftp when files.ftp.enabled is on and
// https otherwise, https for GetLog.
type FilesUploadProtocolConfig struct {
	GetDiagnostics string `mapstructure:"GetDiagnostics" toml:"GetDiagnostics"`
	GetLog         string `mapstructure:"GetLog" toml:"GetLog"`
}

// FilesDownloadProtocolConfig are the protocols of the firmware downloads of the OCPP 1.6
// commands that name none. Empty is https.
type FilesDownloadProtocolConfig struct {
	UpdateFirmware       string `mapstructure:"UpdateFirmware" toml:"UpdateFirmware"`
	SignedUpdateFirmware string `mapstructure:"SignedUpdateFirmware" toml:"SignedUpdateFirmware"`
}

// FilesS3Config says where the bucket of the files is. The manager never creates the
// bucket.
type FilesS3Config struct {
	// Endpoint is the host and the port under which the manager reaches the object
	// store, without a scheme, and UseSSL whether it does so over TLS.
	Endpoint string `mapstructure:"endpoint" toml:"endpoint"`
	UseSSL   bool   `mapstructure:"use_ssl" toml:"use_ssl"`
	// PublicEndpoint is the host under which the charge stations and the browsers of
	// the operators reach the object store, and PublicUseSSL whether they do so over
	// TLS: the pre-signed URLs are made for it.
	PublicEndpoint string `mapstructure:"public_endpoint" toml:"public_endpoint"`
	PublicUseSSL   bool   `mapstructure:"public_use_ssl" toml:"public_use_ssl"`
	Region         string `mapstructure:"region" toml:"region"`
	Bucket         string `mapstructure:"bucket" toml:"bucket"`
	// PathStyle puts the bucket into the path of a URL, as MinIO expects it.
	PathStyle bool `mapstructure:"path_style" toml:"path_style"`
	// KeyPrefix starts every object key, e.g. "maeve/": empty, or path segments that
	// each end with a slash.
	KeyPrefix string `mapstructure:"key_prefix" toml:"key_prefix"`
	// AccessKeyID and SecretAccessKey are the references to the access key.
	AccessKeyID     string `mapstructure:"access_key_id" toml:"access_key_id"`
	SecretAccessKey string `mapstructure:"secret_access_key" toml:"secret_access_key"`
}

// The backends of the file service.
const (
	filesBackendS3     = "s3"
	filesBackendMemory = "memory"
)

// parseFilesURLMode reads a setting that says how a URL is made.
func parseFilesURLMode(key, value string) (files.URLMode, error) {
	switch mode := files.URLMode(value); mode {
	case files.URLModePresigned, files.URLModeEndpoint:
		return mode, nil
	}
	return "", fmt.Errorf(`%s must be "presigned" or "endpoint": %q`, key, value)
}

// parseFilesConfig checks the settings of [files] that are not secrets and not the object
// store, and returns them as the file service takes them, without the signing key. An
// error names the key in the TOML file.
func parseFilesConfig(cfg *FilesConfig) (files.Config, error) {
	var parsed files.Config
	var err error

	if cfg.Backend != filesBackendS3 && cfg.Backend != filesBackendMemory {
		return parsed, fmt.Errorf(`files.backend must be "s3" or "memory": %q`, cfg.Backend)
	}
	if err = files.ValidPublicBaseURL(cfg.PublicBaseURL); err != nil {
		return parsed, fmt.Errorf("files.public_base_url %w (it is the URL under which the charge stations reach the file endpoints, e.g. https://files.example.com)", err)
	}
	if strings.HasSuffix(cfg.PublicBaseURL, "/") {
		return parsed, errors.New("files.public_base_url must not end with a slash")
	}
	parsed.PublicBaseURL = cfg.PublicBaseURL
	if err = validListenAddr(cfg.HttpAddr); err != nil {
		return parsed, fmt.Errorf(`files.http_addr must be empty or a host and a port, e.g. ":9413": %w`, err)
	}

	for _, limit := range []struct {
		key   string
		value int64
		into  *int64
	}{
		{"files.max_upload_bytes.firmware", cfg.MaxUploadBytes.Firmware, &parsed.MaxFirmwareBytes},
		{"files.max_upload_bytes.station", cfg.MaxUploadBytes.Station, &parsed.MaxStationUploadBytes},
	} {
		if limit.value < 1 || limit.value > files.MaxObjectSize {
			return parsed, fmt.Errorf("%s must be between 1 and %d bytes: %d", limit.key, files.MaxObjectSize, limit.value)
		}
		*limit.into = limit.value
	}

	if parsed.DownloadMode, err = parseFilesURLMode("files.download_mode", cfg.DownloadMode); err != nil {
		return parsed, err
	}
	if parsed.OperatorUploadMode, err = parseFilesURLMode("files.operator_upload_mode", cfg.OperatorUploadMode); err != nil {
		return parsed, err
	}

	if parsed.OperatorURLTTL, err = parsePositiveDuration("files.operator_url_ttl", cfg.OperatorURLTTL, false); err != nil {
		return parsed, err
	}
	if parsed.OperatorURLTTL > files.MaxURLLifetime {
		return parsed, fmt.Errorf("files.operator_url_ttl must be %s at most: %s", files.MaxURLLifetime, cfg.OperatorURLTTL)
	}
	for _, retention := range []struct {
		key       string
		value     string
		allowZero bool
		into      *time.Duration
	}{
		{"files.retention.diagnostics", cfg.Retention.Diagnostics, true, &parsed.Retention.Diagnostics},
		{"files.retention.log", cfg.Retention.Log, true, &parsed.Retention.Log},
		{"files.retention.firmware", cfg.Retention.Firmware, true, &parsed.Retention.Firmware},
		// a file that waits for its upload for ever would never be cleaned up
		{"files.retention.pending", cfg.Retention.Pending, false, &parsed.Retention.Pending},
	} {
		if *retention.into, err = parsePositiveDuration(retention.key, retention.value, retention.allowZero); err != nil {
			return parsed, err
		}
	}
	for _, ttl := range []struct {
		key   string
		value string
		into  *time.Duration
	}{
		{"files.firmware_url_ttl", cfg.FirmwareURLTTL, &parsed.FirmwareURLTTL},
		{"files.upload_url_ttl", cfg.UploadURLTTL, &parsed.UploadURLTTL},
	} {
		if *ttl.into, err = parsePositiveDuration(ttl.key, ttl.value, false); err != nil {
			return parsed, err
		}
		if *ttl.into > files.MaxURLLifetime {
			return parsed, fmt.Errorf("%s must be %s at most: %s", ttl.key, files.MaxURLLifetime, ttl.value)
		}
	}
	if parsed.OperatorURLTTL > parsed.Retention.Pending {
		return parsed, fmt.Errorf("files.operator_url_ttl (%s) must not be longer than files.retention.pending (%s): an upload URL would outlive its file",
			cfg.OperatorURLTTL, cfg.Retention.Pending)
	}

	if !files.ValidKeyPrefix(cfg.S3.KeyPrefix) {
		return parsed, fmt.Errorf(`files.s3.key_prefix must be empty or path segments of letters, digits, ".", "_" and "-" that each end with a slash, e.g. "maeve/": %q`, cfg.S3.KeyPrefix)
	}
	parsed.KeyPrefix = cfg.S3.KeyPrefix

	// the manager hands out FTP URLs only when there is an FTP ingress; off, nothing of
	// [files.ftp] is read
	if cfg.FTP.Enabled {
		if _, err = parseFilesFTPConfig(&cfg.FTP); err != nil {
			return parsed, err
		}
		parsed.FTPPublicHostName = cfg.FTP.PublicHostName
	}

	parsed.UploadProtocols = map[string]store.TransferProtocol{}
	parsed.DownloadProtocols = map[string]store.TransferProtocol{}
	for _, protocol := range []struct {
		key, action, value string
		into               map[string]store.TransferProtocol
	}{
		{"files.default_upload_protocol.GetDiagnostics", "GetDiagnostics", cfg.DefaultUploadProtocol.GetDiagnostics, parsed.UploadProtocols},
		{"files.default_upload_protocol.GetLog", "GetLog", cfg.DefaultUploadProtocol.GetLog, parsed.UploadProtocols},
		{"files.default_download_protocol.UpdateFirmware", "UpdateFirmware", cfg.DefaultDownloadProtocol.UpdateFirmware, parsed.DownloadProtocols},
		{"files.default_download_protocol.SignedUpdateFirmware", "SignedUpdateFirmware", cfg.DefaultDownloadProtocol.SignedUpdateFirmware, parsed.DownloadProtocols},
	} {
		if protocol.value == "" {
			continue
		}
		value := store.TransferProtocol(protocol.value)
		switch {
		case !value.Valid():
			return parsed, fmt.Errorf(`%s must be "https", "ftp" or "ftps": %q`, protocol.key, protocol.value)
		case value != store.TransferProtocolHTTPS && !cfg.FTP.Enabled:
			return parsed, fmt.Errorf(`%s is %q, which needs the FTP ingress: turn files.ftp.enabled on, or take "https"`, protocol.key, protocol.value)
		}
		protocol.into[protocol.action] = value
	}
	return parsed, nil
}

// filesVaultSecretError is the error of a secret of [files] that Vault did not give: Vault
// did not answer or refused, or it has no such secret, no such key or no value for it.
// What Vault says can change while the manager runs, so this does not stop the manager:
// it starts without the file service and tries again (files.Provider).
type filesVaultSecretError struct {
	err error
}

func (e *filesVaultSecretError) Error() string { return e.err.Error() }

func (e *filesVaultSecretError) Unwrap() error { return e.err }

// checkFilesSecretReference checks the reference of a key of [files] without reading the
// secret: it must be there, have the form of a reference, and a reference to Vault needs
// the connection of [vault]. What it accepts can only fail because of what it names.
func checkFilesSecretReference(key, ref string, vault *pki.VaultClient) error {
	if ref == "" {
		return fmt.Errorf(`%s is required: a reference "file:/path", "env:NAME" or "vault-kv://<mount>/<path>#<key>" to the secret`, key)
	}
	if files.IsVaultSecretReference(ref) && vault == nil {
		return fmt.Errorf("%s is a vault-kv:// reference, which is read from Vault: set vault.address (the [vault] section), or use a file: or env: reference", key)
	}
	if err := files.CheckSecretReference(ref); err != nil {
		return fmt.Errorf("%s: %w", key, err)
	}
	return nil
}

// resolveFilesSecret reads the secret that the reference of a key of [files] names. A
// reference to Vault needs the connection of [vault]. An error names the key, and the
// reference when it is one, never the secret. A secret that Vault did not give is a
// filesVaultSecretError.
func resolveFilesSecret(ctx context.Context, key, ref string, vault *pki.VaultClient) (files.Secret, error) {
	if err := checkFilesSecretReference(key, ref, vault); err != nil {
		return nil, err
	}
	// not a nil client in an interface that is not nil
	var reader files.KVReader
	if vault != nil {
		reader = vault
	}
	secret, err := files.ResolveSecret(ctx, ref, reader)
	if err != nil {
		err = fmt.Errorf("%s: %w", key, err)
		if files.IsVaultSecretReference(ref) {
			// the reference itself was checked: this is what Vault said, or that it
			// said nothing
			return nil, &filesVaultSecretError{err: err}
		}
		return nil, err
	}
	return secret, nil
}

// checkS3Endpoint checks a host of the object store: a host with or without a port, and
// nothing else. needed names the setting that makes the key required.
func checkS3Endpoint(key, sslKey, endpoint, needed string) error {
	switch {
	case endpoint == "":
		return fmt.Errorf(`%s is required with %s`, key, needed)
	case strings.Contains(endpoint, "://"):
		return fmt.Errorf("%s must be a host and a port without a scheme, e.g. minio.minio.svc:9000 (%s says whether TLS is used): %q", key, sslKey, endpoint)
	case strings.ContainsAny(endpoint, "/?#@ "):
		return fmt.Errorf("%s must be a host and a port, without a path, a query or credentials: %q", key, endpoint)
	}
	return nil
}

// checkFilesObjectStoreConfig checks what [files] says about the object store, without
// reading a secret and without asking the object store: with the backend "s3" the
// endpoints, the bucket, the region and the references to the access key.
func checkFilesObjectStoreConfig(cfg *FilesConfig, vault *pki.VaultClient) error {
	if cfg.Backend == filesBackendMemory {
		return nil
	}
	s3 := &cfg.S3
	const needed = `files.backend "s3"`
	if err := checkS3Endpoint("files.s3.endpoint", "files.s3.use_ssl", s3.Endpoint, needed); err != nil {
		return err
	}
	if err := checkS3Endpoint("files.s3.public_endpoint", "files.s3.public_use_ssl", s3.PublicEndpoint, needed); err != nil {
		return err
	}
	switch {
	case s3.Bucket == "":
		return errors.New(`files.s3.bucket is required with files.backend "s3" (the manager never creates the bucket)`)
	case s3.Region == "":
		return errors.New(`files.s3.region is required with files.backend "s3" (MinIO takes "us-east-1")`)
	}
	if err := checkFilesSecretReference("files.s3.access_key_id", s3.AccessKeyID, vault); err != nil {
		return err
	}
	return checkFilesSecretReference("files.s3.secret_access_key", s3.SecretAccessKey, vault)
}

// getFilesObjectStore creates the object store of the files. With the backend "s3" it reads
// the access key and asks the object store whether the bucket exists: a bucket that does
// not exist, and an access key that the object store refuses, are errors, which stop the
// manager when it starts. An object store that does not answer is none: the manager
// starts, and files cannot be stored or read until the object store is back.
func getFilesObjectStore(ctx context.Context, cfg *FilesConfig, vault *pki.VaultClient) (files.ObjectStore, error) {
	if err := checkFilesObjectStoreConfig(cfg, vault); err != nil {
		return nil, err
	}
	if cfg.Backend == filesBackendMemory {
		slog.Warn("the content of the files is kept in the memory of the manager (files.backend \"memory\"): it is lost when the manager stops, and each replica has its own; use it for development only")
		return files.NewMemoryObjectStore(), nil
	}

	s3 := &cfg.S3
	accessKeyID, err := resolveFilesSecret(ctx, "files.s3.access_key_id", s3.AccessKeyID, vault)
	if err != nil {
		return nil, err
	}
	secretAccessKey, err := resolveFilesSecret(ctx, "files.s3.secret_access_key", s3.SecretAccessKey, vault)
	if err != nil {
		return nil, err
	}

	objects, err := files.NewMinioObjectStore(files.S3Config{
		Endpoint:       s3.Endpoint,
		UseSSL:         s3.UseSSL,
		PublicEndpoint: s3.PublicEndpoint,
		PublicUseSSL:   s3.PublicUseSSL,
		Region:         s3.Region,
		Bucket:         s3.Bucket,
		PathStyle:      s3.PathStyle,
	}, files.Credentials{AccessKeyID: accessKeyID, SecretAccessKey: secretAccessKey})
	if err != nil {
		return nil, fmt.Errorf("files.s3: %w", err)
	}

	checkCtx, cancel := context.WithTimeout(ctx, filesBucketCheckTimeout)
	defer cancel()
	err = objects.CheckBucket(checkCtx)
	switch {
	case err == nil:
	case errors.Is(err, files.ErrObjectStoreUnreachable):
		// like a Vault that cannot be reached: it does not keep the manager, and with it
		// the charge stations, from starting
		slog.Error("the object store of the files cannot be reached: the manager starts, and files cannot be stored or read until it can be; the bucket was not checked",
			"endpoint", s3.Endpoint, "bucket", s3.Bucket, "err", err)
	default:
		return nil, fmt.Errorf("files.s3: %w", err)
	}
	if !s3.PublicUseSSL {
		slog.Warn("the pre-signed URLs of the files are plain HTTP (files.s3.public_use_ssl is false): whoever sees one on its way can use it, and the content is sent in the clear",
			"public_endpoint", s3.PublicEndpoint)
	}
	slog.Info("the files are kept in an S3 object store", "endpoint", s3.Endpoint, "use_ssl", s3.UseSSL,
		"public_endpoint", s3.PublicEndpoint, "bucket", s3.Bucket, "key_prefix", s3.KeyPrefix)
	return objects, nil
}

// buildFilesService makes the file service from a section that was checked: it reads the
// signing key and the access key of the object store, and asks the object store for the
// bucket. It can be called again when Vault did not give a secret. uploads, when not nil,
// is told about the uploads of the charge stations for commands.
func buildFilesService(ctx context.Context, cfg *FilesConfig, settings files.Config, engine store.Engine, vault *pki.VaultClient, uploads files.UploadListener) (*files.Service, error) {
	var err error
	settings.SigningKey, err = resolveFilesSecret(ctx, "files.signing_key", cfg.SigningKey, vault)
	if err != nil {
		return nil, err
	}
	if len(settings.SigningKey) < files.MinSigningKeyLength {
		return nil, fmt.Errorf("files.signing_key names a key that is too short: it must have at least %d bytes", files.MinSigningKeyLength)
	}
	objects, err := getFilesObjectStore(ctx, cfg, vault)
	if err != nil {
		return nil, err
	}
	service, err := files.NewService(engine, objects, engine, clock.RealClock{}, settings)
	if err != nil {
		return nil, err
	}
	service.Uploads = uploads
	return service, nil
}

// getFilesService creates the provider of the file service, or none when [files] is not
// enabled: nothing of the section is checked then and no secret is read. Enabled, it needs
// a storage that keeps the records of the files, which the Firestore storage does not.
//
// What is wrong with the section itself stops the manager, and so does a secret in a file
// or in the environment that cannot be read, a bucket that does not exist and an access
// key that the object store refuses. A secret that Vault does not give (a vault-kv://
// reference: Vault does not answer or refuses, or has no such secret) does not: the
// manager starts without the file service, so that the charge stations are served, and
// the provider tries again until the service is made (files.Provider.Run). Nothing stops
// the manager any more then: a later try that fails for another reason is logged and
// tried again too.
//
// exportRetention is how long the exports of the data of a tenant are kept
// ([tenant_data] export_retention): the file service keeps them, and its retention
// deletes them. uploads, when not nil, is told about the uploads of the charge stations
// for commands.
func getFilesService(ctx context.Context, cfg *FilesConfig, exportRetention time.Duration, storageType string, engine store.Engine, vault *pki.VaultClient, uploads files.UploadListener) (*files.Provider, error) {
	if !cfg.Enabled {
		return nil, nil
	}
	if storageType == "firestore" {
		return nil, errors.New("files.enabled needs a storage that keeps the records of the files: the firestore storage keeps none (use the postgres storage, or turn files.enabled off)")
	}
	settings, err := parseFilesConfig(cfg)
	if err != nil {
		return nil, err
	}
	settings.Retention.Export = exportRetention
	// the section is checked as a whole before a secret is read, so that what is wrong
	// with it is said when the manager starts, whatever Vault says
	if err := checkFilesSecretReference("files.signing_key", cfg.SigningKey, vault); err != nil {
		return nil, err
	}
	if err := checkFilesObjectStoreConfig(cfg, vault); err != nil {
		return nil, err
	}

	if strings.HasPrefix(strings.ToLower(cfg.PublicBaseURL), "http://") {
		slog.Warn("the file endpoints are announced over plain HTTP (files.public_base_url): the tokens in their URLs, and the files, are sent in the clear",
			"public_base_url", cfg.PublicBaseURL)
	}
	if storageType == "in_memory" {
		slog.Warn("the records of the files are kept in the memory of the manager (storage type \"in_memory\"): they are lost when the manager stops, and with them the way to the content of the files")
	}

	build := func(ctx context.Context) (*files.Service, error) {
		return buildFilesService(ctx, cfg, settings, engine, vault, uploads)
	}
	service, err := build(ctx)
	var notGiven *filesVaultSecretError
	switch {
	case err == nil:
		slog.Info("the file service is on", "backend", cfg.Backend, "public_base_url", cfg.PublicBaseURL,
			"download_mode", cfg.DownloadMode, "operator_upload_mode", cfg.OperatorUploadMode)
		return files.NewProvider(service)
	case errors.As(err, &notGiven):
		// like the keys of the station PKI: Vault never keeps the manager, and with it
		// the charge stations, from starting
		slog.Error("the file service is off: Vault did not give a secret of [files]. The manager starts without the file service and tries again until the secret can be read; files cannot be stored or read meanwhile",
			"err", err)
		return files.NewDeferredProvider(build, err)
	default:
		return nil, err
	}
}

// validListenAddr reports why an address cannot be listened on: it must be a host, which
// may be empty, and a port of 0 to 65535. The empty address is valid: nothing listens.
func validListenAddr(addr string) error {
	if addr == "" {
		return nil
	}
	_, port, err := net.SplitHostPort(addr)
	if err != nil {
		return err
	}
	if _, err := strconv.ParseUint(port, 10, 16); err != nil {
		return fmt.Errorf("the port %q is not a number of 0 to 65535", port)
	}
	return nil
}
