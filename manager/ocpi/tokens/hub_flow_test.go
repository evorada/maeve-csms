// SPDX-License-Identifier: Apache-2.0

package tokens_test

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thoughtworks/maeve-csms/manager/ocpi/internal/ocpitest"
	"github.com/thoughtworks/maeve-csms/manager/ocpi/v221"
	types "github.com/thoughtworks/maeve-csms/manager/ocpp/ocpp16"
	"github.com/thoughtworks/maeve-csms/manager/store"
)

// A driver of an eMSP behind a hub charges: the hub sends its parties and broadcasts the
// token, and the session and the CDR go through the hub to that eMSP. Both see them, and
// another eMSP of the hub does not.
func TestARoamingSessionThroughAHub(t *testing.T) {
	ctx := context.Background()
	m := newManager(t)
	conn, err := m.Storage.GetOcpiConnection(ctx, flowConn)
	require.NoError(t, err)
	conn.Kind, conn.PeerRoles = store.OcpiConnectionKindHub, []store.OcpiPeerRole{{Role: "HUB", CountryCode: "NL", PartyId: "HUB"}}
	require.NoError(t, m.Storage.UpdateOcpiConnection(ctx, conn))
	call := func(method, path string, body any, headers ...string) *ocpitest.Answer {
		t.Helper()
		answer, err := ocpitest.Call(ctx, ocpitest.ClientTo(m.server), method, "http://acme.ocpi.example.com/DEACM/cpo/2.2.1/"+path,
			"token-of-the-peer", body, headers...)
		require.NoError(t, err)
		require.Equal(t, v221.StatusSuccess, answer.StatusCode, answer.StatusMessage)
		return answer
	}
	from := func(partyId string) []string {
		return []string{"OCPI-from-country-code", "NL", "OCPI-from-party-id", partyId, "OCPI-to-country-code", "DE", "OCPI-to-party-id", "ACM"}
	}
	now := v221.DateTime{Time: time.Now().Add(-time.Hour)}
	for _, partyId := range []string{"EMS", "OTH"} {
		call(http.MethodPut, "hubclientinfo/NL/"+partyId, v221.ClientInfo{CountryCode: "NL", PartyId: partyId, Role: v221.RoleEMSP,
			Status: v221.ConnectionStatusConnected, LastUpdated: now})
	}
	call(http.MethodPut, "tokens/NL/EMS/"+flowUid, v221.Token{CountryCode: "NL", PartyId: "EMS", Uid: flowUid, Type: v221.TokenTypeRFID,
		ContractId: "NL-EMS-C12345678-X", Issuer: "Example Mobility", Valid: true, Whitelist: v221.WhitelistAllowed, LastUpdated: now}, from("HUB")...)

	start := time.Now().Add(-time.Hour).UTC().Truncate(time.Second)
	var started types.StartTransactionResponseJson
	m.call(t, "StartTransaction", types.StartTransactionJson{ConnectorId: 1, IdTag: flowUid, Timestamp: start.Format(time.RFC3339)}, &started)
	require.Equal(t, types.StartTransactionResponseJsonIdTagInfoStatusAccepted, started.IdTagInfo.Status)
	m.push(t)
	var stopped types.StopTransactionResponseJson
	m.call(t, "StopTransaction", types.StopTransactionJson{IdTag: new(flowUid), MeterStop: 10000, TransactionId: started.TransactionId,
		Timestamp: start.Add(time.Hour).Format(time.RFC3339)}, &stopped)
	m.push(t)

	sessions, cdrs := m.toEmsp("", "/2.2.1/sessions/DE/ACM/"), m.toEmsp("", "/2.2.1/cdrs")
	require.Len(t, sessions, 2)
	require.Len(t, cdrs, 1)
	for _, r := range append(sessions, cdrs...) {
		assert.Equal(t, "NL", r.Header.Get("OCPI-to-country-code"))
		assert.Equal(t, "EMS", r.Header.Get("OCPI-to-party-id"), "%s %s", r.Method, r.Path)
		assert.Equal(t, "ACM", r.Header.Get("OCPI-from-party-id"))
	}

	for partyId, want := range map[string]int{"HUB": 1, "EMS": 1, "OTH": 0} {
		for _, module := range []string{"sessions", "cdrs"} {
			var objects []json.RawMessage
			require.NoError(t, call(http.MethodGet, module, nil, from(partyId)...).Decode(&objects))
			assert.Len(t, objects, want, "the %s that %s sees", module, partyId)
		}
	}
}
