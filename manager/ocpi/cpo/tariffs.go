// SPDX-License-Identifier: Apache-2.0

package cpo

import (
	"cmp"
	"net/http"
	"slices"

	"github.com/thoughtworks/maeve-csms/manager/ocpi/render"
	"github.com/thoughtworks/maeve-csms/manager/ocpi/v221"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/tariffs"
)

// listTariffs answers a page of the tariffs of the party that the connection sees,
// ordered by their last update. A party has few tariffs, so they are all read and the
// page is cut here.
func (s *Server) listTariffs(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	party, conn := PartyFrom(ctx), ConnectionFrom(ctx)
	if !s.moduleEnabled(w, conn, v221.ModuleTariffs) {
		return
	}
	req, err := v221.ParsePageRequest(r, s.deps.Config.DefaultLimit, s.deps.Config.MaxLimit)
	if err != nil {
		v221.WriteError(w, s.now(), v221.StatusInvalidParameters, err.Error())
		return
	}
	visible, err := render.VisibleTariffs(ctx, s.deps.Tariffs, conn)
	if err != nil {
		s.internalError(w, r, "list the tariffs", err)
		return
	}
	// the last update of a tariff is the start of its current version
	visible = slices.DeleteFunc(visible, func(t *store.Tariff) bool {
		at := t.Current.CreatedAt
		return (req.DateFrom != nil && at.Before(*req.DateFrom)) || (req.DateTo != nil && !at.Before(*req.DateTo))
	})
	slices.SortFunc(visible, func(a, b *store.Tariff) int {
		return cmp.Or(a.Current.CreatedAt.Compare(b.Current.CreatedAt), cmp.Compare(a.Id, b.Id))
	})
	from := min(req.Offset, len(visible))
	page := visible[from : from+min(req.Limit, len(visible)-from)]
	data := make([]*v221.Tariff, len(page))
	for i, t := range page {
		if data[i], err = tariffs.RenderOcpiTariff(t, t.Current, party.CountryCode, party.PartyId); err != nil {
			s.internalError(w, r, "render a tariff", err)
			return
		}
	}
	s.writePage(w, r, v221.ModuleTariffs, req, int64(len(visible)), len(data), data)
}
