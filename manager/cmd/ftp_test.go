// SPDX-License-Identifier: Apache-2.0

package cmd

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestFTPCommandNeedsThePostgresStorage(t *testing.T) {
	file := filepath.Join(t.TempDir(), "config.toml")
	require.NoError(t, os.WriteFile(file, []byte(`
[api.auth]
jwks_url = "https://platform.example.com/.well-known/jwks.json"

[storage]
type = "in_memory"

[files]
enabled = true
backend = "memory"
public_base_url = "https://files.example.com"

[files.ftp]
enabled = true
public_host_name = "ftp.example.com"
`), 0o600))

	err := runFTP(file)
	require.Error(t, err)
	assert.ErrorContains(t, err, `manager ftp needs storage.type "postgres"`)
	assert.ErrorContains(t, err, "in_memory")

	t.Run("it is a command of the manager", func(t *testing.T) {
		found, _, err := rootCmd.Find([]string{"ftp"})
		require.NoError(t, err)
		assert.Same(t, ftpCmd, found)
		assert.Equal(t, "/config/config.toml", found.Flags().Lookup("config-file").DefValue)
	})
}
