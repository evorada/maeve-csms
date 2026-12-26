// SPDX-License-Identifier: Apache-2.0

package v221_test

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/thoughtworks/maeve-csms/manager/ocpi/v221"
)

func TestClientInfoFollowsTheSchema(t *testing.T) {
	roundTrip(t, filepath.Join("hubclientinfo", "full.json"), "client_info.schema.json", "ClientInfo", &v221.ClientInfo{})

	doc := func(role, status, more string) []byte {
		return []byte(`{"country_code":"NL","party_id":"EMS","role":"` + role + `","status":"` + status + `"` + more + `}`)
	}
	const at = `,"last_updated":"2026-12-01T10:16:00Z"`
	for _, status := range []v221.ConnectionStatus{v221.ConnectionStatusConnected, v221.ConnectionStatusOffline,
		v221.ConnectionStatusPlanned, v221.ConnectionStatusSuspended} {
		assert.NoError(t, schemaError(t, "client_info.schema.json", "ClientInfo", doc("CPO", string(status), at)))
	}
	for name, info := range map[string][]byte{
		"an unknown role":   doc("DRIVER", "CONNECTED", at),
		"an unknown status": doc("CPO", "ONLINE", at),
		"no last_updated":   doc("CPO", "CONNECTED", ""),
	} {
		assert.Error(t, schemaError(t, "client_info.schema.json", "ClientInfo", info), name)
	}
}
