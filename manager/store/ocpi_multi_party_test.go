// SPDX-License-Identifier: Apache-2.0

package store_test

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/thoughtworks/maeve-csms/manager/store"
)

func TestOcpiConnectionPeers(t *testing.T) {
	conn := &store.OcpiConnection{
		PeerRoles: []store.OcpiPeerRole{
			{Role: "NSP", CountryCode: "NL", PartyId: "NSP"},
			{Role: "HUB", CountryCode: "DE", PartyId: "HUB"},
			{Role: "EMSP", CountryCode: "NL", PartyId: "EMS"},
		},
		PeerEndpoints: []store.OcpiPeerEndpoint{
			{Identifier: "sessions", Role: "RECEIVER", Url: "https://peer.example.com/sessions"},
			{Identifier: "tokens", Role: "SENDER", Url: "https://peer.example.com/tokens"},
		},
		DisabledModules: []string{"commands"},
	}

	url, ok := conn.Endpoint("sessions", "RECEIVER")
	assert.True(t, ok)
	assert.Equal(t, "https://peer.example.com/sessions", url)
	_, ok = conn.Endpoint("sessions", "SENDER")
	assert.False(t, ok)

	assert.False(t, conn.ModuleEnabled("commands"))
	assert.True(t, conn.ModuleEnabled("sessions"))

	assert.True(t, conn.HasPeerParty("nl", "ems"), "OCPI compares the codes without regard to case")
	assert.False(t, conn.HasPeerParty("NL", "XYZ"))

	role, ok := conn.PrimaryPeerRole()
	assert.True(t, ok)
	assert.Equal(t, "EMSP", role.Role)
	conn.PeerRoles = conn.PeerRoles[:2]
	role, _ = conn.PrimaryPeerRole()
	assert.Equal(t, "HUB", role.Role)
	conn.PeerRoles = conn.PeerRoles[:1]
	role, _ = conn.PrimaryPeerRole()
	assert.Equal(t, "NSP", role.Role)
	conn.PeerRoles = nil
	_, ok = conn.PrimaryPeerRole()
	assert.False(t, ok)
}

func TestOcpiPushRank(t *testing.T) {
	assert.Less(t, store.OcpiPushRank(store.OcpiPushPatch), store.OcpiPushRank(store.OcpiPushPost))
	assert.Less(t, store.OcpiPushRank(store.OcpiPushPost), store.OcpiPushRank(store.OcpiPushPut))
	assert.Less(t, store.OcpiPushRank(store.OcpiPushPut), store.OcpiPushRank(store.OcpiPushDelete))
}

func TestCheckOcpiPushItem(t *testing.T) {
	valid := func() *store.OcpiPushItem {
		return &store.OcpiPushItem{ConnectionId: "0193b2c4-0000-7000-8000-00000000c001", Module: "locations",
			ObjectKey: "LOC1/EVSE1", Operation: store.OcpiPushPatch, Payload: []byte(`{"status":"AVAILABLE"}`)}
	}
	assert.NoError(t, store.CheckOcpiPushItem(valid()))
	to := valid()
	to.ToCountryCode, to.ToPartyId = ptr("NL"), ptr("EMS")
	assert.NoError(t, store.CheckOcpiPushItem(to))

	for name, change := range map[string]func(*store.OcpiPushItem){
		"connection":       func(i *store.OcpiPushItem) { i.ConnectionId = "c1" },
		"module":           func(i *store.OcpiPushItem) { i.Module = "" },
		"object key":       func(i *store.OcpiPushItem) { i.ObjectKey = "" },
		"operation":        func(i *store.OcpiPushItem) { i.Operation = "GET" },
		"payload":          func(i *store.OcpiPushItem) { i.Payload = []byte("{") },
		"half of OCPI-to":  func(i *store.OcpiPushItem) { i.ToCountryCode = ptr("NL") },
		"long country":     func(i *store.OcpiPushItem) { i.ToCountryCode, i.ToPartyId = ptr("NLD"), ptr("EMS") },
		"long object key":  func(i *store.OcpiPushItem) { i.ObjectKey = strings.Repeat("K", 256) },
		"no item to check": nil,
	} {
		item := valid()
		if change == nil {
			item = nil
		} else {
			change(item)
		}
		assert.Error(t, store.CheckOcpiPushItem(item), name)
	}
}
