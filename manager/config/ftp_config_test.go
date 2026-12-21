// SPDX-License-Identifier: Apache-2.0

package config_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thoughtworks/maeve-csms/manager/config"
)

// ftpFiles returns a [files] section of the memory backend with the FTP ingress on,
// changed by the lines that a test adds.
func ftpFiles(t *testing.T, lines ...string) string {
	t.Helper()
	return memoryFiles(t, append([]string{
		`[files.ftp]`,
		`enabled = true`,
		`public_host_name = "ftp.example.com"`,
	}, lines...)...)
}

func TestConfigureFTPHostOfTheURLs(t *testing.T) {
	t.Run("the FTP URLs name the public host of the ingress", func(t *testing.T) {
		settings, err := config.Configure(context.TODO(), newFilesConfig(t, ftpFiles(t)))
		require.NoError(t, err)
		assert.Equal(t, "ftp.example.com", filesService(t, settings).Config.FTPPublicHostName)
	})

	t.Run("with a port that is not 21", func(t *testing.T) {
		settings, err := config.Configure(context.TODO(), newFilesConfig(t, ftpFiles(t, `public_host_name = "ftp.example.com:2121"`)))
		require.NoError(t, err)
		assert.Equal(t, "ftp.example.com:2121", filesService(t, settings).Config.FTPPublicHostName)
	})

	t.Run("off, there is no FTP URL and nothing of the section is read", func(t *testing.T) {
		settings, err := config.Configure(context.TODO(), newFilesConfig(t, memoryFiles(t,
			`[files.ftp]`, `enabled = false`, `public_host_name = "ftp://not a host"`, `tls_mode = "sometimes"`, `max_clients = -1`)))
		require.NoError(t, err)
		assert.Empty(t, filesService(t, settings).Config.FTPPublicHostName)
	})
}

func TestFTPConfigNamesTheKeyOfWhatItRefuses(t *testing.T) {
	for name, tc := range map[string]struct {
		lines []string
		want  []string
	}{
		"no listen address":                {[]string{`listen_addr = ""`}, []string{"files.ftp.listen_addr is required"}},
		"a listen address without port":    {[]string{`listen_addr = "localhost"`}, []string{"files.ftp.listen_addr must be a host and a port"}},
		"no public host name":              {[]string{`public_host_name = ""`}, []string{"files.ftp.public_host_name is required"}},
		"a public host name with a scheme": {[]string{`public_host_name = "ftp://ftp.example.com"`}, []string{"files.ftp.public_host_name must be a host"}},
		"a public host name with a user":   {[]string{`public_host_name = "u:p@ftp.example.com"`}, []string{"files.ftp.public_host_name must be a host"}},
		"a public host name with a path":   {[]string{`public_host_name = "ftp.example.com/in"`}, []string{"files.ftp.public_host_name must be a host"}},
		"a public IP that is a name":       {[]string{`public_ip = "ftp.example.com"`}, []string{"files.ftp.public_ip must be empty or an IPv4 address"}},
		"a public IP of IPv6":              {[]string{`public_ip = "2001:db8::1"`}, []string{"files.ftp.public_ip must be empty or an IPv4 address"}},
		"a passive port below 1024":        {[]string{`passive_port_start = 1000`}, []string{"files.ftp.passive_port_start must be a port of 1024 to 65535"}},
		"a passive port above 65535":       {[]string{`passive_port_end = 70000`}, []string{"files.ftp.passive_port_end must be a port of 1024 to 65535"}},
		"a passive range that is upside down": {[]string{`passive_port_start = 30010`, `passive_port_end = 30000`},
			[]string{"files.ftp.passive_port_end (30000) must not be below files.ftp.passive_port_start (30010)"}},
		"a TLS mode that is none":           {[]string{`tls_mode = "sometimes"`}, []string{`files.ftp.tls_mode must be "optional", "required" or "disabled"`}},
		"TLS without a certificate":         {[]string{`tls_cert_file = ""`}, []string{"files.ftp.tls_cert_file and files.ftp.tls_key_file are required"}},
		"TLS without a key":                 {[]string{`tls_mode = "required"`, `tls_key_file = ""`}, []string{"files.ftp.tls_cert_file and files.ftp.tls_key_file are required"}},
		"an implicit TLS address of no use": {[]string{`implicit_tls_addr = ":ftps"`}, []string{"files.ftp.implicit_tls_addr must be empty or a host and a port"}},
		"implicit TLS without TLS":          {[]string{`tls_mode = "disabled"`, `implicit_tls_addr = ":990"`}, []string{"files.ftp.implicit_tls_addr needs TLS"}},
		"no client":                         {[]string{`max_clients = 0`}, []string{"files.ftp.max_clients must be at least 1"}},
		"an idle timeout that is none":      {[]string{`idle_timeout = "a while"`}, []string{"files.ftp.idle_timeout"}},
		"an idle timeout below a second":    {[]string{`idle_timeout = "500ms"`}, []string{"files.ftp.idle_timeout must be 1s at least"}},
		"no session":                        {[]string{`max_session = "0s"`}, []string{"files.ftp.max_session must be positive"}},
		"no failed login":                   {[]string{`max_failed_logins_per_minute = 0`}, []string{"files.ftp.max_failed_logins_per_minute must be at least 1"}},
		"a health address without port":     {[]string{`health_addr = "localhost"`}, []string{"files.ftp.health_addr must be empty or a host and a port"}},
	} {
		t.Run(name, func(t *testing.T) {
			settings, err := config.Configure(context.TODO(), newFilesConfig(t, ftpFiles(t, tc.lines...)))
			require.Error(t, err)
			for _, want := range tc.want {
				assert.ErrorContains(t, err, want)
			}
			assert.Nil(t, settings)
		})
	}

	t.Run("plain FTP needs no certificate", func(t *testing.T) {
		_, err := config.Configure(context.TODO(), newFilesConfig(t, ftpFiles(t, `tls_mode = "disabled"`, `tls_cert_file = ""`, `tls_key_file = ""`)))
		assert.NoError(t, err)
	})
}

func TestConfigureFTPRefusesWhatItCannotServe(t *testing.T) {
	postgres := func(cfg *config.BaseConfig) {
		cfg.Storage.Type = "postgres"
		cfg.Storage.PostgresStorage = &config.PostgresStorageConfig{
			Host: "127.0.0.1", Port: 1, Database: "maeve", User: "maeve", Password: "unused", SSLMode: "disable",
		}
	}
	for name, tc := range map[string]struct {
		toml   string
		change func(cfg *config.BaseConfig)
		want   string
	}{
		"the in-memory storage, which no other process sees": {
			toml: ftpFiles(t), change: func(*config.BaseConfig) {}, want: `manager ftp needs storage.type "postgres"`,
		},
		"the file service off": {
			toml: memoryFiles(t, `enabled = false`, `[files.ftp]`, `enabled = true`), change: postgres, want: "manager ftp needs files.enabled",
		},
		"the FTP ingress off": {
			toml: memoryFiles(t), change: postgres, want: "manager ftp needs files.ftp.enabled",
		},
		"a section that is refused": {
			toml: ftpFiles(t, `public_host_name = ""`), change: postgres, want: "files.ftp.public_host_name is required",
		},
	} {
		t.Run(name, func(t *testing.T) {
			cfg := newFilesConfig(t, tc.toml)
			tc.change(cfg)
			ftp, err := config.ConfigureFTP(context.TODO(), cfg)
			require.Error(t, err)
			assert.ErrorContains(t, err, tc.want)
			assert.Nil(t, ftp)
		})
	}
}
