// SPDX-License-Identifier: Apache-2.0

package files

import (
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/thoughtworks/maeve-csms/manager/store"
)

// URLMode says how the URL of an HTTPS transfer is made.
type URLMode string

const (
	// URLModePresigned hands out a URL that the object store signed: the transfer goes
	// to the object store directly.
	URLModePresigned URLMode = "presigned"
	// URLModeEndpoint hands out a URL of the manager with a token: the transfer goes
	// through the manager.
	URLModeEndpoint URLMode = "endpoint"
)

// MaxURLLifetime is the longest time that a URL or an FTP credential of a file can be
// valid: the limit of a pre-signed URL of S3.
const MaxURLLifetime = 7 * 24 * time.Hour

// Config is what the Service is set up with. The TOML keys that fill it are in the
// section [files] of the configuration of the manager.
type Config struct {
	// PublicBaseURL is the URL under which the charge stations and the operators reach
	// the file endpoints of the manager, without a slash at its end: an upload goes to
	// {PublicBaseURL}/u/{token}, a download to {PublicBaseURL}/d/{token}.
	PublicBaseURL string
	// SigningKey signs the tokens in those URLs: MinSigningKeyLength bytes at least.
	SigningKey Secret
	// KeyPrefix starts every object key (ValidKeyPrefix); "" for none.
	KeyPrefix string
	// MaxFirmwareBytes is the most bytes of a firmware image, and MaxStationUploadBytes
	// of a file that a charge station uploads (diagnostics, logs).
	MaxFirmwareBytes      int64
	MaxStationUploadBytes int64
	// DownloadMode is how the URL of an HTTPS download is made, and OperatorUploadMode
	// how that of the upload of an operator is.
	DownloadMode       URLMode
	OperatorUploadMode URLMode
	// OperatorURLTTL is how long the upload URL of an operator is valid.
	OperatorURLTTL time.Duration
	// Retention says how long the files are kept.
	Retention Retention
	// FTPPublicHostName is the host (with a port when it is not the default one) under
	// which the charge stations reach the FTP ingress. Empty when there is none: no FTP
	// URL is handed out then.
	FTPPublicHostName string
	// FirmwareURLTTL is the least time that the URL of a firmware image in a command is
	// valid, and UploadURLTTL that of the upload URL in a command that asks a charge
	// station for a file (see CommandHooks); 0 is DefaultCommandURLTTL.
	FirmwareURLTTL time.Duration
	UploadURLTTL   time.Duration
	// DownloadProtocols are the protocols of the firmware downloads of a command that
	// names none, by OCPP action (UpdateFirmware, SignedUpdateFirmware), and
	// UploadProtocols those of the uploads (GetDiagnostics, GetLog). An action that is
	// not there takes https, but GetDiagnostics takes ftp when there is an FTP ingress.
	DownloadProtocols map[string]store.TransferProtocol
	UploadProtocols   map[string]store.TransferProtocol
}

// DefaultCommandURLTTL is the least lifetime of the URLs of the commands that move a file
// when the configuration names none.
const DefaultCommandURLTTL = 24 * time.Hour

// commandURLTTL is ttl, or DefaultCommandURLTTL when it is 0.
func commandURLTTL(ttl time.Duration) time.Duration {
	if ttl == 0 {
		return DefaultCommandURLTTL
	}
	return ttl
}

// defaultProtocol returns the protocol of a transfer of a command of the action that
// names none.
func (c Config) defaultProtocol(action string, upload bool) store.TransferProtocol {
	protocols := c.DownloadProtocols
	if upload {
		protocols = c.UploadProtocols
	}
	if protocol, ok := protocols[action]; ok && protocol != "" {
		return protocol
	}
	// the OCPP 1.6 charge stations that upload their diagnostics often know FTP only
	if action == actionGetDiagnostics && c.FTPPublicHostName != "" {
		return store.TransferProtocolFTP
	}
	return store.TransferProtocolHTTPS
}

// Retention says how long the files of each kind are kept after their upload; 0 keeps
// them until they are deleted by hand. Export is for the exports of the data of a tenant,
// counted from when the manager has written them. Pending is how long a file may wait for
// its upload: it is deleted when the upload did not come by then.
type Retention struct {
	Diagnostics time.Duration
	Log         time.Duration
	Firmware    time.Duration
	Export      time.Duration
	Pending     time.Duration
}

// kindRules is what holds for the files of one kind. This is the one place that says how
// long a kind is kept, how large it may be and how it travels: a kind that is added to
// store.FileKinds needs its rules here, or every use of it is ErrUnknownKind.
type kindRules struct {
	// retention is how long a file is kept after its upload; 0 keeps it
	retention time.Duration
	// maxBytes is the most bytes of a file
	maxBytes int64
	// operatorUpload says that an operator uploads the kind, stationUpload that a charge
	// station does
	operatorUpload bool
	stationUpload  bool
	// ftpDownload says that a charge station may download the kind over FTP
	ftpDownload bool
	// managerWritten says that the manager makes the files of the kind itself
	// (WriteManagedFile): nobody uploads one
	managerWritten bool
}

// rules returns the rules of a kind, or ErrUnknownKind: there is no default.
func (c Config) rules(kind store.FileKind) (kindRules, error) {
	switch kind {
	case store.FileKindFirmware:
		return kindRules{retention: c.Retention.Firmware, maxBytes: c.MaxFirmwareBytes, operatorUpload: true, ftpDownload: true}, nil
	case store.FileKindDiagnostics:
		return kindRules{retention: c.Retention.Diagnostics, maxBytes: c.MaxStationUploadBytes, stationUpload: true}, nil
	case store.FileKindLog:
		return kindRules{retention: c.Retention.Log, maxBytes: c.MaxStationUploadBytes, stationUpload: true}, nil
	case store.FileKindExport:
		// as large as an object may be: the export of a tenant is not cut short
		return kindRules{retention: c.Retention.Export, maxBytes: MaxObjectSize, managerWritten: true}, nil
	}
	return kindRules{}, fmt.Errorf("%w: %q", ErrUnknownKind, kind)
}

// MaxBytes returns the most bytes that a file of the kind may have, or ErrUnknownKind.
func (c Config) MaxBytes(kind store.FileKind) (int64, error) {
	rules, err := c.rules(kind)
	if err != nil {
		return 0, err
	}
	return rules.maxBytes, nil
}

// ValidPublicBaseURL reports why a URL cannot be the public base URL of the file
// endpoints: it must be an absolute http or https URL with a host and without
// credentials, a query or a fragment.
func ValidPublicBaseURL(raw string) error {
	u, err := url.Parse(raw)
	switch {
	case raw == "":
		return errors.New("is required")
	case err != nil:
		return errors.New("is not a URL")
	case u.Scheme != "http" && u.Scheme != "https":
		return errors.New("must be an http or https URL")
	case u.Host == "" || u.Hostname() == "":
		return errors.New("has no host")
	case u.User != nil:
		return errors.New("must not hold credentials")
	case u.RawQuery != "" || u.ForceQuery || u.Fragment != "":
		return errors.New("must not have a query or a fragment")
	}
	return nil
}

// ValidFTPPublicHostName reports whether a name can be the public host name of the FTP
// ingress, which the FTP URLs carry: a host, with a port or without, and nothing else.
func ValidFTPPublicHostName(host string) bool {
	u, err := url.Parse("ftp://" + host + "/")
	return err == nil && u.Host == host && u.Hostname() != "" && u.User == nil
}

// Validate checks the configuration. An error names the field; it never holds the
// signing key.
func (c Config) Validate() error {
	if err := ValidPublicBaseURL(c.PublicBaseURL); err != nil {
		return fmt.Errorf("files: the public base URL %w", err)
	}
	switch {
	case strings.HasSuffix(c.PublicBaseURL, "/"):
		return errors.New("files: the public base URL must not end with a slash")
	case len(c.SigningKey) < MinSigningKeyLength:
		return fmt.Errorf("files: the signing key must have at least %d bytes", MinSigningKeyLength)
	case !ValidKeyPrefix(c.KeyPrefix):
		return errors.New(`files: the key prefix must be empty or path segments of letters, digits, ".", "_" and "-" that end with a slash`)
	case c.MaxFirmwareBytes < 1 || c.MaxStationUploadBytes < 1:
		return errors.New("files: the upload limits must be at least 1 byte")
	case c.MaxFirmwareBytes > MaxObjectSize || c.MaxStationUploadBytes > MaxObjectSize:
		return fmt.Errorf("files: the upload limits must be %d bytes at most", MaxObjectSize)
	case c.DownloadMode != URLModePresigned && c.DownloadMode != URLModeEndpoint:
		return fmt.Errorf("files: the download mode must be %q or %q", URLModePresigned, URLModeEndpoint)
	case c.OperatorUploadMode != URLModePresigned && c.OperatorUploadMode != URLModeEndpoint:
		return fmt.Errorf("files: the operator upload mode must be %q or %q", URLModePresigned, URLModeEndpoint)
	case c.OperatorURLTTL <= 0 || c.OperatorURLTTL > MaxURLLifetime:
		return fmt.Errorf("files: the lifetime of an operator URL must be above 0 and %s at most", MaxURLLifetime)
	case c.Retention.Pending <= 0:
		return errors.New("files: the retention of pending files must be above 0")
	case c.OperatorURLTTL > c.Retention.Pending:
		// an upload URL that outlives its pending file could store content for a file
		// that the retention has deleted
		return errors.New("files: the lifetime of an operator URL must not be longer than the retention of pending files")
	case c.Retention.Diagnostics < 0 || c.Retention.Log < 0 || c.Retention.Firmware < 0 || c.Retention.Export < 0:
		return errors.New("files: a retention must not be negative")
	}
	if c.FTPPublicHostName != "" && !ValidFTPPublicHostName(c.FTPPublicHostName) {
		return errors.New("files: the public host name of the FTP ingress must be a host, with a port or without")
	}
	if c.FirmwareURLTTL < 0 || c.FirmwareURLTTL > MaxURLLifetime || c.UploadURLTTL < 0 || c.UploadURLTTL > MaxURLLifetime {
		return fmt.Errorf("files: the lifetime of the URL of a command must be above 0 and %s at most", MaxURLLifetime)
	}
	for _, protocols := range []map[string]store.TransferProtocol{c.DownloadProtocols, c.UploadProtocols} {
		for action, protocol := range protocols {
			switch protocol {
			case store.TransferProtocolHTTPS:
			case store.TransferProtocolFTP, store.TransferProtocolFTPS:
				if c.FTPPublicHostName == "" {
					return fmt.Errorf("files: the default protocol of %s is %s, and there is no FTP ingress", action, protocol)
				}
			default:
				return fmt.Errorf("files: the default protocol of %s must be https, ftp or ftps: %q", action, protocol)
			}
		}
	}
	// every kind that a store keeps has its rules
	for _, kind := range store.FileKinds() {
		if _, err := c.rules(kind); err != nil {
			return fmt.Errorf("files: %w", err)
		}
	}
	return nil
}
