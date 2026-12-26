// SPDX-License-Identifier: Apache-2.0

package push

import (
	"context"
	"errors"
	"fmt"

	"github.com/thoughtworks/maeve-csms/manager/ocpi/render"
	"github.com/thoughtworks/maeve-csms/manager/ocpi/v221"
	"github.com/thoughtworks/maeve-csms/manager/store"
)

// Syncer sends all the objects of a module to the peer of a connection again.
type Syncer interface {
	Module() v221.ModuleID
	// Sync enqueues the pushes and returns how many.
	Sync(ctx context.Context, conn *store.OcpiConnection) (int, error)
}

// LocationSyncer enqueues a PUT of every location of the party of the connection that the
// connection sees, deleted ones too. A location that is not in the location index yet
// (created before the index existed) is added to it.
type LocationSyncer struct {
	Assets store.AssetStore
	Index  store.OcpiLocationIndexStore
	Pushes store.OcpiPushStore
}

var _ Syncer = (*LocationSyncer)(nil)

func (s *LocationSyncer) Module() v221.ModuleID { return v221.ModuleLocations }

func (s *LocationSyncer) Sync(ctx context.Context, conn *store.OcpiConnection) (int, error) {
	locations, err := s.Assets.ListAssetLocationsByParty(ctx, conn.OrgId, conn.PartyRef)
	if err != nil {
		return 0, fmt.Errorf("list the locations of the party %s: %w", conn.PartyRef, err)
	}
	n := 0
	for _, loc := range locations {
		if !render.Visible(conn, loc) {
			continue
		}
		entry, err := s.Index.GetOcpiLocationIndex(ctx, loc.Id)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return n, fmt.Errorf("read the location index of %s: %w", loc.Id, err)
		}
		if entry == nil {
			err := s.Index.TouchOcpiLocation(ctx, &store.OcpiLocationIndexEntry{
				LocationId: loc.Id, OrgId: loc.OrgId, PartyRef: loc.PartyRef, Publish: loc.Publish, LastUpdated: loc.UpdatedAt,
			})
			if err != nil {
				return n, fmt.Errorf("add the location %s to the index: %w", loc.Id, err)
			}
		}
		err = s.Pushes.EnqueueOcpiPush(ctx, &store.OcpiPushItem{
			ConnectionId: conn.Id, Module: string(v221.ModuleLocations), ObjectKey: loc.Id, Operation: store.OcpiPushPut,
		})
		if err != nil {
			return n, fmt.Errorf("enqueue the location %s: %w", loc.Id, err)
		}
		n++
	}
	return n, nil
}
