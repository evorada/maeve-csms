// SPDX-License-Identifier: Apache-2.0

package sessionrules

import (
	"context"
	"errors"
	"fmt"

	"github.com/thoughtworks/maeve-csms/manager/store"
)

// AssetStationLocator finds where a charge station is in the registry of the charge
// stations and in the asset locations (store.Engine).
type AssetStationLocator struct {
	Registry interface {
		LookupChargeStation(ctx context.Context, stationKey string) (*store.ChargeStation, error)
	}
	Assets interface {
		LookupAssetLocation(ctx context.Context, locationId string) (*store.AssetLocation, error)
	}
}

// LocateStation returns the org of the charge station and its location with the org of
// the location. A charge station that is not registered has neither, and one whose
// location does not exist has no location.
func (l AssetStationLocator) LocateStation(ctx context.Context, stationKey string) (StationLocation, error) {
	cs, err := l.Registry.LookupChargeStation(ctx, stationKey)
	if errors.Is(err, store.ErrNotImplemented) {
		return StationLocation{}, nil
	}
	if err != nil {
		return StationLocation{}, fmt.Errorf("look up charge station %s: %w", stationKey, err)
	}
	if cs == nil {
		return StationLocation{}, nil
	}
	found := StationLocation{OrgId: cs.OrgId}
	if cs.LocationId == nil || *cs.LocationId == "" {
		return found, nil
	}
	loc, err := l.Assets.LookupAssetLocation(ctx, *cs.LocationId)
	if errors.Is(err, store.ErrNotImplemented) {
		return found, nil
	}
	if err != nil {
		return StationLocation{}, fmt.Errorf("look up location %s of charge station %s: %w", *cs.LocationId, stationKey, err)
	}
	if loc != nil {
		found.LocationId, found.LocationOrgId = loc.Id, loc.OrgId
	}
	return found, nil
}

// StatusStoreConnectors reads the status of a connector that the charge station reported
// last (store.StatusStore): only OCPP 1.6 charge stations report it yet.
type StatusStoreConnectors struct {
	Store interface {
		ListConnectorStatuses(ctx context.Context, chargeStationId string) ([]*store.ConnectorStatus, error)
	}
}

// ConnectorStatus returns the status that the connector reported last; "" when it has
// reported none.
func (c StatusStoreConnectors) ConnectorStatus(ctx context.Context, stationKey string, connectorId int) (store.ConnectorStatusType, error) {
	statuses, err := c.Store.ListConnectorStatuses(ctx, stationKey)
	if err != nil {
		return "", fmt.Errorf("connector statuses of %s: %w", stationKey, err)
	}
	for _, status := range statuses {
		if status != nil && status.ConnectorId == connectorId {
			return status.Status, nil
		}
	}
	return "", nil
}
