// SPDX-License-Identifier: Apache-2.0

package presence

import (
	"context"
	"fmt"

	"github.com/thoughtworks/maeve-csms/manager/assets"
	"github.com/thoughtworks/maeve-csms/manager/stations"
	"github.com/thoughtworks/maeve-csms/manager/status"
	"github.com/thoughtworks/maeve-csms/manager/store"
)

// EvseLister lists the EVSEs of a charge station in the asset model, with their
// connectors (store.AssetStore).
type EvseLister interface {
	ListAssetEvsesForStation(ctx context.Context, stationKey string) ([]*store.AssetEvse, error)
}

// ConnectorStatusLister lists the connectors of a charge station that reported a status
// (store.StatusStore).
type ConnectorStatusLister interface {
	ListConnectorStatuses(ctx context.Context, chargeStationId string) ([]*store.ConnectorStatus, error)
}

// AssetResolver says which charge stations count and which connectors they have, as the
// inventory of an org does: an active station of an org counts, with the connectors of
// its EVSEs in the asset model that are not removed, each under its subject key
// (assets.ConnectorSubjectKey).
//
// It reads the stores each time: nothing is kept, so that a station that moves to
// another org, is decommissioned or gets another connector is seen at its next sighting
// that is written.
type AssetResolver struct {
	// Registry has the record of a charge station: its org and its state.
	Registry store.ChargeStationRegistryStore
	// Assets has the EVSEs of a charge station and their connectors.
	Assets EvseLister
	// Status, when set, has the connectors of a charge station that the asset model has
	// no EVSE of: the ones that reported a status.
	Status ConnectorStatusLister
}

var _ StationResolver = (*AssetResolver)(nil)

// Resolve returns the org of the charge station and its connectors. ok is false for a
// station that is not active (pending, decommissioned) and for one that no org owns: a
// station without a record in the registry.
//
// The connectors are those of the EVSEs of the station in the asset model that are not
// REMOVED, whose ids are the OCPP ids (an OCPP 1.6 connector N is EVSE N with connector
// 1). Only for a station that the asset model has no EVSE at all of are they the
// connectors that reported a status instead, each as an EVSE with one connector.
func (r *AssetResolver) Resolve(ctx context.Context, stationKey string) (string, []store.ConnectorRef, bool, error) {
	record, err := stations.Lookup(ctx, r.Registry, stationKey)
	if err != nil {
		return "", nil, false, err
	}
	if record.State != store.StationStateActive || record.OrgId == "" {
		return "", nil, false, nil
	}

	evses, err := r.Assets.ListAssetEvsesForStation(ctx, stationKey)
	if err != nil {
		return "", nil, false, fmt.Errorf("list the EVSEs of %s: %w", stationKey, err)
	}
	if len(evses) == 0 {
		connectors, err := r.reportedConnectors(ctx, stationKey)
		if err != nil {
			return "", nil, false, err
		}
		return record.OrgId, connectors, true, nil
	}

	var connectors []store.ConnectorRef
	for _, evse := range evses {
		if evse == nil || evse.Status == store.AssetEvseStatusRemoved {
			continue
		}
		for _, connector := range evse.Connectors {
			if connector == nil {
				continue
			}
			connectors = append(connectors, store.ConnectorRef{
				EvseId:      evse.OcppEvseId,
				ConnectorId: connector.OcppConnectorId,
				SubjectKey:  assets.ConnectorSubjectKey(evse, connector),
			})
		}
	}
	return record.OrgId, connectors, true, nil
}

// reportedConnectors returns the connectors of a charge station that reported a status,
// as the asset model would have them: the connector N of an OCPP 1.6 station (EVSE 0 in
// the status store) is EVSE N with its one connector 1; a connector of an OCPP 2.0.1
// station keeps its EVSE and connector ids, and its EVSE has as many connectors as
// reported a status. The station or an EVSE as a whole (connector 0) is no connector.
func (r *AssetResolver) reportedConnectors(ctx context.Context, stationKey string) ([]store.ConnectorRef, error) {
	if r.Status == nil {
		return nil, nil
	}
	statuses, err := r.Status.ListConnectorStatuses(ctx, stationKey)
	if err != nil {
		return nil, fmt.Errorf("list the connector statuses of %s: %w", stationKey, err)
	}
	reported := status.ConnectorRefs(statuses)
	perEvse := map[int]int{}
	for _, c := range reported {
		perEvse[c.EvseId]++
	}
	connectors := make([]store.ConnectorRef, 0, len(reported))
	for _, c := range reported {
		ref := store.ConnectorRef{EvseId: c.ConnectorId, ConnectorId: 1, SubjectKey: store.ConnectorSubjectKey(stationKey, c.ConnectorId, 1, 1)}
		if c.EvseId > 0 {
			ref = store.ConnectorRef{EvseId: c.EvseId, ConnectorId: c.ConnectorId,
				SubjectKey: store.ConnectorSubjectKey(stationKey, c.EvseId, c.ConnectorId, perEvse[c.EvseId])}
		}
		connectors = append(connectors, ref)
	}
	return connectors, nil
}
