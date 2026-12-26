// SPDX-License-Identifier: Apache-2.0

package api_test

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/thoughtworks/maeve-csms/manager/api"
	"github.com/thoughtworks/maeve-csms/manager/tenancy"
)

func TestEnqueueCommandOfAnOcpp201ChargeStation(t *testing.T) {
	f := newWrappersFixture(t)

	t.Run("the action is one of OCPP 2.0.1", func(t *testing.T) {
		got := f.mustEnqueue(t, stationOfA201, `{"action":"Reset","payload":{"type":"OnIdle"}}`)
		assert.Equal(t, "ocpp2.0.1", string(got.OcppVersion))
		assert.Nil(t, got.RequestId, "Reset has no request id")

		rr := f.enqueue(commandCaller(), stationOfA201, "", resetSoft)
		require.Equal(t, http.StatusBadRequest, rr.Code, rr.Body.String())
		assert.Contains(t, rr.Body.String(), "invalid_payload", "Soft is a reset type of OCPP 1.6")
		rr = f.enqueue(commandCaller(), stationOfA201, "", `{"action":"RemoteStartTransaction","payload":{"idTag":"DEADBEEF"}}`)
		require.Equal(t, http.StatusBadRequest, rr.Code, rr.Body.String())
		assert.Contains(t, rr.Body.String(), "unknown_action")
	})

	t.Run("the request id that the manager gives the command is answered", func(t *testing.T) {
		got := f.mustEnqueue(t, stationOfA201, `{"action":"GetBaseReport","payload":{"requestId":0,"reportBase":"FullInventory"}}`)
		require.NotNil(t, got.RequestId)
		assert.NotZero(t, *got.RequestId)
		var payload struct {
			RequestId int `json:"requestId"`
		}
		require.NoError(t, json.Unmarshal(got.Payload, &payload))
		assert.Equal(t, *got.RequestId, payload.RequestId)

		got = f.mustEnqueue(t, stationOfA201, `{"action":"GetReport","payload":{"requestId":42}}`)
		require.NotNil(t, got.RequestId)
		assert.Equal(t, 42, *got.RequestId, "the request id of the caller is kept")

		rr := f.call(commandCaller(), http.MethodGet, "/commands/"+got.Id.String(), "")
		require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
		read := decodeCommand(t, rr)
		require.NotNil(t, read.RequestId)
		assert.Equal(t, 42, *read.RequestId)
	})

	t.Run("an action that only the manager sends is refused", func(t *testing.T) {
		before := f.storedCommands(t)
		for _, body := range []string{
			`{"action":"CostUpdated","payload":{"totalCost":1.5,"transactionId":"tx-1"}}`,
			`{"action":"CertificateSigned","payload":{"certificateChain":"-----BEGIN CERTIFICATE-----"}}`,
		} {
			rr := f.enqueue(commandCaller(), stationOfA201, "", body)
			require.Equal(t, http.StatusBadRequest, rr.Code, rr.Body.String())
			assert.Contains(t, rr.Body.String(), "internal_action")
		}
		assert.Equal(t, before, f.storedCommands(t))
	})
}

func TestTheTokensOfACommandAreMaskedWithoutThePermissionToReadThem(t *testing.T) {
	f := newWrappersFixture(t)
	queued := f.mustEnqueue(t, stationOfA201,
		`{"action":"RequestStartTransaction","payload":{"idToken":{"idToken":"04A2B3C4D5","type":"ISO14443"},"remoteStartId":7}}`)
	assert.False(t, queued.Masked, "the caller may read the tokens")
	assert.Contains(t, string(queued.Payload), `"04A2B3C4D5"`)

	reader := withPerms(commandCaller(), tenancy.PermStationRead)
	sensitiveReader := withPerms(commandCaller(), tenancy.PermStationRead, tenancy.PermMessageLogReadSensitive)

	read := func(p *tenancy.Principal, path string) []api.Command {
		t.Helper()
		rr := f.call(p, http.MethodGet, path, "")
		require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
		if path == "/commands/"+queued.Id.String() {
			return []api.Command{decodeCommand(t, rr)}
		}
		var list api.CommandList
		require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &list), rr.Body.String())
		return list.Commands
	}

	for _, path := range []string{"/commands/" + queued.Id.String(), "/cs/" + stationOfA201 + "/commands"} {
		masked := read(reader, path)
		require.Len(t, masked, 1, path)
		assert.True(t, masked[0].Masked, path)
		assert.Contains(t, string(masked[0].Payload), `"******C4D5"`, path)
		assert.NotContains(t, string(masked[0].Payload), "04A2B3C4D5", path)
		require.NotNil(t, masked[0].RequestId, path)
		assert.Equal(t, 7, *masked[0].RequestId, path)

		unmasked := read(sensitiveReader, path)
		require.Len(t, unmasked, 1, path)
		assert.False(t, unmasked[0].Masked, path)
		assert.Contains(t, string(unmasked[0].Payload), `"04A2B3C4D5"`, path)
	}
}

func TestTheCustomerDataOfACommandIsMaskedWithoutThePermissionToReadIt(t *testing.T) {
	f := newWrappersFixture(t)
	queued := f.mustEnqueue(t, stationOfA201, `{"action":"CustomerInformation","payload":{"requestId":55,"report":true,"clear":false,`+
		`"idToken":{"idToken":"04A2B3C4D5","type":"ISO14443"}}}`)
	assert.Equal(t, "ocpp2.0.1", string(queued.OcppVersion))
	require.NotNil(t, queued.RequestId)
	assert.Equal(t, 55, *queued.RequestId)
	// the fragments that the charge station reported, as the command tracker keeps them
	at := time.Date(2026, 2, 16, 18, 20, 0, 0, time.UTC)
	_, err := f.engine.SetCommandProgress(context.Background(), queued.Id.String(), json.RawMessage(`{"state":"complete","notifications":[`+
		`{"action":"NotifyCustomerInformation","at":"2026-02-16T18:20:00Z","payload":{"data":"Jane Doe, card 04A2B3C4D5","tbc":true,"seqNo":0,"generatedAt":"2026-02-16T18:20:00Z","requestId":55}},`+
		`{"action":"NotifyCustomerInformation","at":"2026-02-16T18:20:01Z","payload":{"data":"jane@example.com","seqNo":1,"generatedAt":"2026-02-16T18:20:01Z","requestId":55}}]}`),
		at, nil)
	require.NoError(t, err)

	reader := withPerms(commandCaller(), tenancy.PermStationRead)
	sensitiveReader := withPerms(commandCaller(), tenancy.PermStationRead, tenancy.PermMessageLogReadSensitive)
	read := func(p *tenancy.Principal, path string) api.Command {
		t.Helper()
		rr := f.call(p, http.MethodGet, path, "")
		require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
		if path == "/commands/"+queued.Id.String() {
			return decodeCommand(t, rr)
		}
		var list api.CommandList
		require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &list), rr.Body.String())
		require.Len(t, list.Commands, 1)
		return list.Commands[0]
	}

	for _, path := range []string{"/commands/" + queued.Id.String(), "/cs/" + stationOfA201 + "/commands"} {
		masked := read(reader, path)
		assert.True(t, masked.Masked, path)
		require.NotNil(t, masked.Progress, path)
		progress := string(*masked.Progress)
		assert.NotContains(t, progress, "Jane", path)
		assert.NotContains(t, progress, "jane@example.com", path)
		assert.NotContains(t, string(masked.Payload), "04A2B3C4D5", path)
		var got struct {
			State         string `json:"state"`
			Notifications []struct {
				Action  string         `json:"action"`
				Payload map[string]any `json:"payload"`
			} `json:"notifications"`
		}
		require.NoError(t, json.Unmarshal(*masked.Progress, &got), progress)
		assert.Equal(t, "complete", got.State, path)
		require.Len(t, got.Notifications, 2, path)
		for i, n := range got.Notifications {
			assert.Equal(t, "[masked]", n.Payload["data"], path)
			assert.Equal(t, float64(i), n.Payload["seqNo"], "the rest of the fragment is kept: %s", path)
			assert.Equal(t, float64(55), n.Payload["requestId"], path)
		}

		unmasked := read(sensitiveReader, path)
		assert.False(t, unmasked.Masked, path)
		require.NotNil(t, unmasked.Progress, path)
		assert.Contains(t, string(*unmasked.Progress), "Jane Doe, card 04A2B3C4D5", path)
		assert.Contains(t, string(*unmasked.Progress), "jane@example.com", path)
	}
}
