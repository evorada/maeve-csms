// SPDX-License-Identifier: Apache-2.0

package config

import (
	"context"
	"net"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPublicFTPAddress(t *testing.T) {
	ctx := context.Background()
	for name, tc := range map[string]struct {
		cfg  FilesFTPConfig
		want string
	}{
		"the public IP that is set":   {FilesFTPConfig{PublicHostName: "ftp.example.com", PublicIP: "203.0.113.10"}, "203.0.113.10"},
		"a host name that is an IPv4": {FilesFTPConfig{PublicHostName: "198.51.100.7:2121"}, "198.51.100.7"},
		"a host name that is looked up": {
			FilesFTPConfig{PublicHostName: "localhost"}, "127.0.0.1",
		},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := publicFTPAddress(ctx, &tc.cfg, net.DefaultResolver)
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}

	t.Run("a host name without an IPv4 address stops the ingress", func(t *testing.T) {
		_, err := publicFTPAddress(ctx, &FilesFTPConfig{PublicHostName: "ftp.nothing.invalid"}, net.DefaultResolver)
		require.Error(t, err)
		assert.ErrorContains(t, err, "files.ftp.public_ip is empty")
		assert.ErrorContains(t, err, `"ftp.nothing.invalid"`)
	})

	t.Run("an IPv6 host needs the public IP", func(t *testing.T) {
		_, err := publicFTPAddress(ctx, &FilesFTPConfig{PublicHostName: "[2001:db8::1]"}, net.DefaultResolver)
		assert.ErrorContains(t, err, "set files.ftp.public_ip")
	})
}
