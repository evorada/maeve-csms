// SPDX-License-Identifier: Apache-2.0

package sessionrules_test

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thoughtworks/maeve-csms/manager/sessionrules"
	"github.com/thoughtworks/maeve-csms/manager/store"
)

// failingStationLookups is a store whose charge stations and locations cannot be read.
type failingStationLookups struct {
	err error
}

func (f failingStationLookups) LookupChargeStation(context.Context, string) (*store.ChargeStation, error) {
	return nil, f.err
}

func (f failingStationLookups) LookupAssetLocation(context.Context, string) (*store.AssetLocation, error) {
	return nil, f.err
}

func (f failingStationLookups) ListConnectorStatuses(context.Context, string) ([]*store.ConnectorStatus, error) {
	return nil, f.err
}

func TestAssetStationLocator(t *testing.T) {
	f := newFixture(t)
	locator := sessionrules.AssetStationLocator{Registry: f.store, Assets: f.store}
	locate := func(t *testing.T, stationKey string) sessionrules.StationLocation {
		t.Helper()
		found, err := locator.LocateStation(f.ctx, stationKey)
		require.NoError(t, err)
		return found
	}

	assert.Equal(t, sessionrules.StationLocation{}, locate(t, "k7f2.UNKNOWN"), "a charge station that is not registered")
	assert.Equal(t, sessionrules.StationLocation{OrgId: testOrg}, locate(t, testStation), "one without a location")

	locationId := f.location(testOrg, testStation)
	assert.Equal(t, sessionrules.StationLocation{OrgId: testOrg, LocationId: locationId, LocationOrgId: testOrg},
		locate(t, testStation))

	// the charge station and its location move to another org
	_, err := f.store.TransferChargeStation(f.ctx, store.TransferParams{StationKey: testStation, FromOrgId: testOrg,
		ToOrgId: otherOrg, MoveLocation: true, TargetPartyRef: ptr("party-b")})
	require.NoError(t, err)
	assert.Equal(t, sessionrules.StationLocation{OrgId: otherOrg, LocationId: locationId, LocationOrgId: otherOrg},
		locate(t, testStation))

	t.Run("stores that fail", func(t *testing.T) {
		errDown := errors.New("the registry is down")
		_, err := sessionrules.AssetStationLocator{Registry: failingStationLookups{err: errDown}, Assets: f.store}.
			LocateStation(f.ctx, testStation)
		require.ErrorIs(t, err, errDown)
		_, err = sessionrules.AssetStationLocator{Registry: f.store, Assets: failingStationLookups{err: errDown}}.
			LocateStation(f.ctx, testStation)
		require.ErrorIs(t, err, errDown)

		// a store without them knows of no location
		found, err := sessionrules.AssetStationLocator{Registry: f.store, Assets: failingStationLookups{err: store.ErrNotImplemented}}.
			LocateStation(f.ctx, testStation)
		require.NoError(t, err)
		assert.Equal(t, sessionrules.StationLocation{OrgId: otherOrg}, found)
		found, err = sessionrules.AssetStationLocator{Registry: failingStationLookups{err: store.ErrNotImplemented}}.
			LocateStation(f.ctx, testStation)
		require.NoError(t, err)
		assert.Equal(t, sessionrules.StationLocation{}, found)
	})
}

func TestStatusStoreConnectors(t *testing.T) {
	f := newFixture(t)
	connectors := sessionrules.StatusStoreConnectors{Store: f.store}
	status := func(t *testing.T, stationKey string, connectorId int) store.ConnectorStatusType {
		t.Helper()
		found, err := connectors.ConnectorStatus(f.ctx, stationKey, connectorId)
		require.NoError(t, err)
		return found
	}

	assert.Empty(t, status(t, testStation, 1), "a charge station that has reported no status")
	f.connector(testStation, 1, store.ConnectorStatusSuspendedEV)
	f.connector(testStation, 2, store.ConnectorStatusCharging)
	assert.Equal(t, store.ConnectorStatusSuspendedEV, status(t, testStation, 1))
	assert.Equal(t, store.ConnectorStatusCharging, status(t, testStation, 2))
	assert.Empty(t, status(t, testStation, 3), "a connector that has reported no status")
	assert.Empty(t, status(t, otherStation, 2), "the connector of another charge station")

	errDown := errors.New("the database is down")
	_, err := sessionrules.StatusStoreConnectors{Store: failingStationLookups{err: errDown}}.ConnectorStatus(f.ctx, testStation, 1)
	require.ErrorIs(t, err, errDown)
}
