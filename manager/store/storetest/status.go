// SPDX-License-Identifier: Apache-2.0

package storetest

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/thoughtworks/maeve-csms/manager/store"
)

// TestCountConnectorsForOrgs checks how a storage backend that stores orgs counts the
// connectors of orgs.
func TestCountConnectorsForOrgs(t *testing.T, newStore func(t *testing.T) store.Engine) {
	ctx := context.Background()
	s := newStore(t)

	report := func(csId string, connectorIds ...int) {
		t.Helper()
		for _, connectorId := range connectorIds {
			require.NoError(t, s.SetConnectorStatus(ctx, csId, connectorId, &store.ConnectorStatus{
				ChargeStationId: csId,
				ConnectorId:     connectorId,
				Status:          store.ConnectorStatusAvailable,
				ErrorCode:       store.ConnectorErrorCodeNoError,
			}))
		}
	}
	count := func(orgIds ...string) int {
		t.Helper()
		got, err := s.CountConnectorsForOrgs(ctx, orgIds)
		require.NoError(t, err)
		return got
	}

	// connector 0 is the charge station as a whole
	for csId, orgId := range map[string]string{"aaaa.CP001": orgA, "aaaa.CP002": orgA, "bbbb.CP001": orgB} {
		require.NoError(t, s.SetChargeStationAuth(ctx, csId, &store.ChargeStationAuth{SecurityProfile: store.TLSWithBasicAuth, OrgId: orgId}))
	}
	report("aaaa.CP001", 0, 1)
	report("aaaa.CP002", 0, 2)
	report("bbbb.CP001", 1)
	// a charge station that reports without being registered belongs to no org
	report("zzzz.CP009", 1, 2)

	assert.Equal(t, 2, count(orgA))
	assert.Equal(t, 1, count(orgB))
	assert.Equal(t, 3, count(orgA, orgB))
	// no charge station is registered for org C
	assert.Equal(t, 3, count(orgB, orgC, orgA))
	assert.Equal(t, 0, count(orgC))
	assert.Equal(t, 0, count())
	assert.Equal(t, 2, count(strings.ToUpper(orgA)), "an org id is a UUID in any case")

	t.Run("a connector that reports again is counted once", func(t *testing.T) {
		report("aaaa.CP001", 1)
		assert.Equal(t, 2, count(orgA))
	})

	t.Run("a new connector is counted", func(t *testing.T) {
		report("bbbb.CP001", 2)
		assert.Equal(t, 2, count(orgB))
		assert.Equal(t, 4, count(orgA, orgB))
	})

	t.Run("a charge station that is registered without connectors counts nothing", func(t *testing.T) {
		require.NoError(t, s.SetChargeStationAuth(ctx, "aaaa.CP003", &store.ChargeStationAuth{SecurityProfile: store.TLSWithBasicAuth, OrgId: orgA}))
		assert.Equal(t, 2, count(orgA))
	})

	t.Run("the connectors of a charge station that is not active are not counted", func(t *testing.T) {
		// a station that connected without being registered reports whatever it likes
		_, err := s.RecordOnboardingConnection(ctx, "aaaa.NEW01", orgA, store.OnboardingTransportWs, store.OnboardingCredentialOpen, 50, time.Now())
		require.NoError(t, err)
		report("aaaa.NEW01", 1, 2, 3, 4, 5, 6, 7, 8)
		require.NoError(t, s.SetChargeStationAuth(ctx, "aaaa.CP004", &store.ChargeStationAuth{SecurityProfile: store.TLSWithBasicAuth, OrgId: orgA}))
		report("aaaa.CP004", 1, 2)
		require.NoError(t, s.SetChargeStationState(ctx, "aaaa.CP004", store.StationStateDecommissioned, nil))
		assert.Equal(t, 2, count(orgA))

		// once it is active its connectors count
		require.NoError(t, s.SetChargeStationState(ctx, "aaaa.NEW01", store.StationStateActive, nil))
		assert.Equal(t, 10, count(orgA))
	})

	t.Run("each connector of each EVSE of a 2.0.1 station is counted once", func(t *testing.T) {
		require.NoError(t, s.SetChargeStationAuth(ctx, "cccc.CP201", &store.ChargeStationAuth{SecurityProfile: store.TLSWithBasicAuth, OrgId: orgC}))
		reportEvse := func(evseId, connectorId int, status store.ConnectorStatusType) {
			t.Helper()
			require.NoError(t, s.SetConnectorStatus(ctx, "cccc.CP201", connectorId, &store.ConnectorStatus{
				ChargeStationId: "cccc.CP201",
				EvseId:          evseId,
				ConnectorId:     connectorId,
				Status:          status,
				ErrorCode:       store.ConnectorErrorCodeNoError,
			}))
		}
		// connector 1 of EVSE 1, connectors 1 and 2 of EVSE 2; connector 0 of an EVSE is
		// the EVSE as a whole
		reportEvse(1, 1, store.ConnectorStatusAvailable)
		reportEvse(2, 1, store.ConnectorStatusAvailable)
		reportEvse(2, 2, store.ConnectorStatusAvailable)
		reportEvse(2, 0, store.ConnectorStatusAvailable)
		assert.Equal(t, 3, count(orgC))

		// reporting again, with another status, counts nothing more
		reportEvse(1, 1, store.ConnectorStatusOccupied)
		reportEvse(2, 2, store.ConnectorStatusFaulted)
		assert.Equal(t, 3, count(orgC))
	})
}

// TestConnectorStatusStore checks how a storage backend keeps the status of the
// connectors of a charge station: those of 1.6 without an EVSE (EvseId 0), those of 2.0.1
// per EVSE.
func TestConnectorStatusStore(t *testing.T, newStore func(t *testing.T) store.Engine) {
	ctx := context.Background()
	s := newStore(t)
	at := time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)

	set := func(csId string, evseId, connectorId int, status store.ConnectorStatusType) {
		t.Helper()
		require.NoError(t, s.SetConnectorStatus(ctx, csId, connectorId, &store.ConnectorStatus{
			ChargeStationId: csId,
			EvseId:          evseId,
			ConnectorId:     connectorId,
			Status:          status,
			ErrorCode:       store.ConnectorErrorCodeNoError,
			Timestamp:       &at,
		}))
	}
	type key struct {
		evseId, connectorId int
		status              store.ConnectorStatusType
	}
	list := func(csId string) []key {
		t.Helper()
		statuses, err := s.ListConnectorStatuses(ctx, csId)
		require.NoError(t, err)
		keys := make([]key, 0, len(statuses))
		for _, status := range statuses {
			assert.Equal(t, csId, status.ChargeStationId)
			keys = append(keys, key{status.EvseId, status.ConnectorId, status.Status})
		}
		return keys
	}

	t.Run("the connectors of each EVSE are kept apart, ordered by EVSE and connector", func(t *testing.T) {
		set("CS201", 2, 1, store.ConnectorStatusAvailable)
		set("CS201", 1, 2, store.ConnectorStatusFaulted)
		set("CS201", 1, 1, store.ConnectorStatusOccupied)
		assert.Equal(t, []key{
			{1, 1, store.ConnectorStatusOccupied},
			{1, 2, store.ConnectorStatusFaulted},
			{2, 1, store.ConnectorStatusAvailable},
		}, list("CS201"))

		got, err := s.GetEvseConnectorStatus(ctx, "CS201", 2, 1)
		require.NoError(t, err)
		assert.Equal(t, 2, got.EvseId)
		assert.Equal(t, 1, got.ConnectorId)
		assert.Equal(t, store.ConnectorStatusAvailable, got.Status)
		require.NotNil(t, got.Timestamp)
		assert.True(t, at.Equal(*got.Timestamp))
	})

	t.Run("a connector that reports again keeps one status", func(t *testing.T) {
		set("CS201", 2, 1, store.ConnectorStatusOccupied)
		got, err := s.GetEvseConnectorStatus(ctx, "CS201", 2, 1)
		require.NoError(t, err)
		assert.Equal(t, store.ConnectorStatusOccupied, got.Status)
		assert.Len(t, list("CS201"), 3)
	})

	t.Run("a 1.6 connector has EVSE 0", func(t *testing.T) {
		set("CS16", 0, 1, store.ConnectorStatusCharging)
		got, err := s.GetConnectorStatus(ctx, "CS16", 1)
		require.NoError(t, err)
		assert.Equal(t, 0, got.EvseId)
		assert.Equal(t, store.ConnectorStatusCharging, got.Status)

		same, err := s.GetEvseConnectorStatus(ctx, "CS16", 0, 1)
		require.NoError(t, err)
		assert.Equal(t, got.Status, same.Status)
	})

	t.Run("a connector without a status is not found", func(t *testing.T) {
		_, err := s.GetEvseConnectorStatus(ctx, "CS201", 3, 1)
		assert.ErrorIs(t, err, store.ErrNotFound)
		// GetConnectorStatus asks for EVSE 0: the connectors of the EVSEs are not it
		_, err = s.GetConnectorStatus(ctx, "CS201", 1)
		assert.ErrorIs(t, err, store.ErrNotFound)
		_, err = s.GetEvseConnectorStatus(ctx, "CS16", 1, 1)
		assert.ErrorIs(t, err, store.ErrNotFound)
		assert.Empty(t, list("CS000"))
	})
}
