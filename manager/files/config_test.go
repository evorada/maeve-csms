// SPDX-License-Identifier: Apache-2.0

package files

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thoughtworks/maeve-csms/manager/store"
)

// a signing key of the least length, which is a test value
const configSigningKey = "config-test-signing-key-32-bytes"

func validConfig() Config {
	return Config{
		PublicBaseURL:         "https://files.example.com",
		SigningKey:            Secret(configSigningKey),
		MaxFirmwareBytes:      512 << 20,
		MaxStationUploadBytes: 100 << 20,
		DownloadMode:          URLModePresigned,
		OperatorUploadMode:    URLModePresigned,
		OperatorURLTTL:        15 * time.Minute,
		Retention: Retention{
			Diagnostics: 720 * time.Hour,
			Log:         720 * time.Hour,
			Pending:     48 * time.Hour,
		},
	}
}

func TestConfigValidate(t *testing.T) {
	require.NoError(t, validConfig().Validate())

	t.Run("what else is valid", func(t *testing.T) {
		for name, change := range map[string]func(c *Config){
			"a base URL with a path":       func(c *Config) { c.PublicBaseURL = "https://example.com/files" },
			"a base URL with a port":       func(c *Config) { c.PublicBaseURL = "https://files.example.com:8443" },
			"plain HTTP, for development":  func(c *Config) { c.PublicBaseURL = "http://localhost:9412" },
			"a key prefix":                 func(c *Config) { c.KeyPrefix = "prod/files/" },
			"the endpoint modes":           func(c *Config) { c.DownloadMode, c.OperatorUploadMode = URLModeEndpoint, URLModeEndpoint },
			"an FTP host":                  func(c *Config) { c.FTPPublicHostName = "ftp.example.com" },
			"an FTP host with a port":      func(c *Config) { c.FTPPublicHostName = "ftp.example.com:2121" },
			"firmware with a retention":    func(c *Config) { c.Retention.Firmware = 24 * time.Hour },
			"station uploads kept forever": func(c *Config) { c.Retention.Diagnostics, c.Retention.Log = 0, 0 },
			"the longest URL":              func(c *Config) { c.OperatorURLTTL, c.Retention.Pending = MaxURLLifetime, MaxURLLifetime },
			"a longer signing key":         func(c *Config) { c.SigningKey = Secret(strings.Repeat("k", 64)) },
		} {
			cfg := validConfig()
			change(&cfg)
			assert.NoError(t, cfg.Validate(), name)
		}
	})

	t.Run("what is refused", func(t *testing.T) {
		for name, tc := range map[string]struct {
			change func(c *Config)
			want   string
		}{
			"no base URL":                 {func(c *Config) { c.PublicBaseURL = "" }, "public base URL is required"},
			"a base URL without a scheme": {func(c *Config) { c.PublicBaseURL = "files.example.com" }, "public base URL"},
			"an ftp base URL":             {func(c *Config) { c.PublicBaseURL = "ftp://files.example.com" }, "http or https"},
			"a base URL without a host":   {func(c *Config) { c.PublicBaseURL = "https:///files" }, "no host"},
			"a base URL with a password":  {func(c *Config) { c.PublicBaseURL = "https://user:pw@files.example.com" }, "credentials"},
			"a base URL with a query":     {func(c *Config) { c.PublicBaseURL = "https://files.example.com?x=1" }, "query"},
			"a base URL with a fragment":  {func(c *Config) { c.PublicBaseURL = "https://files.example.com#x" }, "fragment"},
			"a base URL with a slash":     {func(c *Config) { c.PublicBaseURL = "https://files.example.com/" }, "slash"},
			"a key of 31 bytes":           {func(c *Config) { c.SigningKey = Secret(configSigningKey[:31]) }, "at least 32 bytes"},
			"no key":                      {func(c *Config) { c.SigningKey = nil }, "signing key"},
			"a prefix without a slash":    {func(c *Config) { c.KeyPrefix = "prod" }, "key prefix"},
			"a prefix that climbs":        {func(c *Config) { c.KeyPrefix = "../" }, "key prefix"},
			"no firmware limit":           {func(c *Config) { c.MaxFirmwareBytes = 0 }, "upload limits"},
			"a negative station limit":    {func(c *Config) { c.MaxStationUploadBytes = -1 }, "upload limits"},
			"no download mode":            {func(c *Config) { c.DownloadMode = "" }, "download mode"},
			"another upload mode":         {func(c *Config) { c.OperatorUploadMode = "direct" }, "operator upload mode"},
			"no lifetime":                 {func(c *Config) { c.OperatorURLTTL = 0 }, "lifetime of an operator URL"},
			"a lifetime of 8 days": {func(c *Config) {
				c.OperatorURLTTL, c.Retention.Pending = 8*24*time.Hour, 9*24*time.Hour
			}, "lifetime of an operator URL"},
			"a URL that outlives its pending file": {func(c *Config) {
				c.OperatorURLTTL, c.Retention.Pending = time.Hour, time.Minute
			}, "not be longer than the retention of pending files"},
			"pending files kept forever": {func(c *Config) { c.Retention.Pending = 0 }, "pending"},
			"a negative retention":       {func(c *Config) { c.Retention.Log = -time.Hour }, "negative"},
			"an FTP host with a path":    {func(c *Config) { c.FTPPublicHostName = "ftp.example.com/files" }, "FTP"},
			"an FTP host with a user":    {func(c *Config) { c.FTPPublicHostName = "user@ftp.example.com" }, "FTP"},
			"an FTP URL as the host":     {func(c *Config) { c.FTPPublicHostName = "ftp://ftp.example.com" }, "FTP"},
		} {
			cfg := validConfig()
			tc.change(&cfg)
			err := cfg.Validate()
			require.Error(t, err, name)
			assert.ErrorContains(t, err, tc.want, name)
			assert.NotContains(t, err.Error(), configSigningKey[:16], "an error never shows the key")
		}
	})
}

func TestEveryKindHasItsRules(t *testing.T) {
	cfg := validConfig()
	cfg.Retention.Firmware = 0

	for _, kind := range store.FileKinds() {
		rules, err := cfg.rules(kind)
		require.NoError(t, err, kind)
		assert.Positive(t, rules.maxBytes, kind)
		// one of the three makes a file of a kind: an operator, a charge station or the manager
		makers := 0
		for _, makes := range []bool{rules.operatorUpload, rules.stationUpload, rules.managerWritten} {
			if makes {
				makers++
			}
		}
		assert.Equal(t, 1, makers, "%s is uploaded by an operator or by a charge station, or written by the manager", kind)
		// what leaves its org by inheritance is what goes out over FTP
		assert.Equal(t, kind.Inherited(), rules.ftpDownload, kind)
	}

	firmware, _ := cfg.rules(store.FileKindFirmware)
	assert.Equal(t, kindRules{retention: 0, maxBytes: 512 << 20, operatorUpload: true, ftpDownload: true}, firmware)
	diagnostics, _ := cfg.rules(store.FileKindDiagnostics)
	assert.Equal(t, kindRules{retention: 720 * time.Hour, maxBytes: 100 << 20, stationUpload: true}, diagnostics)
	logs, _ := cfg.rules(store.FileKindLog)
	assert.Equal(t, diagnostics, logs)
	// the export of a tenant: written by the manager, kept as long as the configuration
	// says, never uploaded and never offered over FTP
	cfg.Retention.Export = 48 * time.Hour
	export, _ := cfg.rules(store.FileKindExport)
	assert.Equal(t, kindRules{retention: 48 * time.Hour, maxBytes: MaxObjectSize, managerWritten: true}, export)
	assert.False(t, store.FileKindExport.Inherited())

	t.Run("a kind without rules has no default", func(t *testing.T) {
		for _, kind := range []store.FileKind{"report", "", "Firmware", "firmware "} {
			rules, err := cfg.rules(kind)
			require.ErrorIs(t, err, ErrUnknownKind, "%q", kind)
			assert.Zero(t, rules)
		}
	})
}

func TestExpiry(t *testing.T) {
	now := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	assert.Nil(t, expiry(kindRules{retention: 0}, now), "kept until it is deleted by hand")
	at := expiry(kindRules{retention: time.Hour}, now)
	require.NotNil(t, at)
	assert.Equal(t, now.Add(time.Hour), *at)
}

func TestUploadedName(t *testing.T) {
	for name, want := range map[string]string{
		"diag.tar.gz":                   "diag.tar.gz",
		"/var/log/diag.tar.gz":          "diag.tar.gz",
		`C:\logs\diag.zip`:              "diag.zip",
		"../../etc/passwd":              "passwd",
		"with space (1).log":            "with space (1).log",
		"":                              "",
		"/":                             "",
		"dir/":                          "",
		"..":                            "",
		"a/..":                          "",
		".":                             "",
		"a\x00b":                        "",
		"\xff\xfe":                      "",
		strings.Repeat("a", 256):        "",
		strings.Repeat("a", 255):        strings.Repeat("a", 255),
		"x/" + strings.Repeat("é", 255): strings.Repeat("é", 255),
	} {
		assert.Equal(t, want, uploadedName(name), "%q", name)
	}
}
