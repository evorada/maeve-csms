// SPDX-License-Identifier: Apache-2.0

package api

import (
	"errors"
	"fmt"
	"math"
	"net/http"
	"strconv"
	"time"

	"github.com/go-chi/render"
	"golang.org/x/exp/slog"

	"github.com/thoughtworks/maeve-csms/manager/status"
	"github.com/thoughtworks/maeve-csms/manager/store"
)

const (
	// defaultStatusHistoryPeriod is the period of a list of the status history that names
	// none.
	defaultStatusHistoryPeriod = 7 * 24 * time.Hour
	// maxStatusHistoryPeriod is the longest period of a list of the status history and of
	// a report of the availability: a leap year.
	maxStatusHistoryPeriod = 366 * 24 * time.Hour
	// defaultStatusHistoryLimit is the size of a page of the status history that names
	// none.
	defaultStatusHistoryLimit = 200
	// defaultAvailabilityPeriod is the period of a report of the availability that names
	// none.
	defaultAvailabilityPeriod = 30 * 24 * time.Hour
)

// errStatusHistoryNotAvailable answers a status history operation of a manager whose
// storage engine does not keep a status history.
var errStatusHistoryNotAvailable = &ErrResponse{
	HTTPStatusCode: http.StatusNotImplemented,
	StatusText:     http.StatusText(http.StatusNotImplemented),
	ErrorText:      "the storage engine of the manager does not keep a status history",
}

// renderStatusHistoryError answers a status history operation whose store call failed:
// 501 when the storage engine keeps no status history, otherwise 500 with the reason in
// the log.
func renderStatusHistoryError(w http.ResponseWriter, r *http.Request, doing string, err error) {
	if errors.Is(err, store.ErrNotImplemented) {
		_ = render.Render(w, r, errStatusHistoryNotAvailable)
		return
	}
	slog.Error(doing, "method", r.Method, "path", r.URL.Path, "err", err)
	_ = render.Render(w, r, errInternal)
}

// listPeriod works out the period that an operation is about from its `from` and `to`:
// the default period up to now without them, the default period up to `to`, or from
// `from` until now. A `from` that is still to come, without a `to`, gives the shortest
// period, which holds nothing yet. The error says what the caller got wrong: a `to` that
// is not after `from`, or a period longer than the maximum.
func (s *Server) listPeriod(from, to *time.Time, defaultPeriod, maxPeriod time.Duration) (time.Time, time.Time, error) {
	end := s.clock.Now()
	if to != nil {
		end = *to
	}
	start := end.Add(-defaultPeriod)
	if from != nil {
		start = *from
	}
	switch {
	case to == nil && !start.Before(end):
		end = start.Add(time.Microsecond)
	case !start.Before(end):
		return time.Time{}, time.Time{}, errors.New("to must be after from")
	case end.Sub(start) > maxPeriod:
		return time.Time{}, time.Time{}, fmt.Errorf("the period from from to to must not be longer than %d days", int(maxPeriod/(24*time.Hour)))
	}
	return start, end, nil
}

// connectorFilter checks an EVSE id or a connector id of a query.
func connectorFilter(name string, id *int) error {
	if id != nil && (*id < 0 || *id > math.MaxInt32) {
		return fmt.Errorf("%s must be 0 to %d", name, math.MaxInt32)
	}
	return nil
}

// ListStatusHistory answers a page of the status history of the charge station, the
// newest first: the changes that were recorded while the station belonged to the org that
// owns it now. The org of the station was resolved by the AuthzMiddleware, which answers
// a station of an org that the caller cannot reach like one that does not exist. Reading
// the history does not depend on the status of the tenant.
func (s *Server) ListStatusHistory(w http.ResponseWriter, r *http.Request, csId string, params ListStatusHistoryParams) {
	orgId, ok := s.stationOrg(w, r, csId)
	if !ok {
		return
	}

	from, to, err := s.listPeriod(params.From, params.To, defaultStatusHistoryPeriod, maxStatusHistoryPeriod)
	if err != nil {
		_ = render.Render(w, r, ErrInvalidRequest(err))
		return
	}
	query := store.StatusHistoryQuery{
		OrgId:       orgId,
		StationKey:  csId,
		EvseId:      params.EvseId,
		ConnectorId: params.ConnectorId,
		From:        from,
		To:          to,
		Limit:       defaultStatusHistoryLimit,
	}
	if err := errors.Join(connectorFilter("evseId", params.EvseId), connectorFilter("connectorId", params.ConnectorId)); err != nil {
		_ = render.Render(w, r, ErrInvalidRequest(err))
		return
	}
	if params.Kind != nil {
		kind := store.StatusHistoryKind(*params.Kind)
		if kind != store.StatusHistoryKindConnector && kind != store.StatusHistoryKindConnectivity {
			_ = render.Render(w, r, ErrInvalidRequest(fmt.Errorf("kind must be %s or %s",
				store.StatusHistoryKindConnector, store.StatusHistoryKindConnectivity)))
			return
		}
		query.Kind = &kind
	}
	if params.Limit != nil {
		if *params.Limit < 1 || *params.Limit > store.MaxStatusHistoryQueryLimit {
			_ = render.Render(w, r, ErrInvalidRequest(fmt.Errorf("limit must be 1 to %d", store.MaxStatusHistoryQueryLimit)))
			return
		}
		query.Limit = *params.Limit
	}
	if params.Cursor != nil {
		after, err := store.DecodeStatusHistoryCursor(*params.Cursor)
		if err != nil {
			_ = render.Render(w, r, ErrInvalidRequest(errors.New("cursor is not the nextCursor of a page")))
			return
		}
		query.After = after
	}

	found, err := s.store.ListStatusHistory(r.Context(), query)
	if err != nil {
		renderStatusHistoryError(w, r, "listing the status history of a charge station", err)
		return
	}
	page := StatusHistoryPage{Items: make([]StatusHistoryEntry, 0, len(found.Entries))}
	for _, entry := range found.Entries {
		page.Items = append(page.Items, apiStatusHistoryEntry(entry))
	}
	if found.Next != nil {
		next := store.EncodeStatusHistoryCursor(*found.Next)
		page.NextCursor = &next
	}
	render.JSON(w, r, page)
}

// apiStatusHistoryEntry is an entry of the status history as the API shows it.
func apiStatusHistoryEntry(entry *store.StatusHistoryEntry) StatusHistoryEntry {
	return StatusHistoryEntry{
		Id:               strconv.FormatInt(entry.Id, 10),
		Kind:             StatusHistoryKind(entry.Kind),
		EvseId:           entry.EvseId,
		ConnectorId:      entry.ConnectorId,
		Status:           entry.Status,
		ErrorCode:        entry.ErrorCode,
		Info:             entry.Info,
		VendorId:         entry.VendorId,
		VendorErrorCode:  entry.VendorErrorCode,
		StationTimestamp: entry.StationTimestamp,
		EffectiveAt:      entry.EffectiveAt,
		RecordedAt:       entry.RecordedAt,
	}
}

// GetChargeStationAvailability answers how long the connectors of the charge station were
// in each state in a period, from the status history of the org that owns the station:
// the report of one connector, or one for each connector that has a status. Like the
// history, it does not depend on the status of the tenant.
func (s *Server) GetChargeStationAvailability(w http.ResponseWriter, r *http.Request, csId string, params GetChargeStationAvailabilityParams) {
	orgId, ok := s.stationOrg(w, r, csId)
	if !ok {
		return
	}

	from, to, err := s.listPeriod(params.From, params.To, defaultAvailabilityPeriod, maxStatusHistoryPeriod)
	if err != nil {
		_ = render.Render(w, r, ErrInvalidRequest(err))
		return
	}
	if err := errors.Join(connectorFilter("evseId", params.EvseId), connectorFilter("connectorId", params.ConnectorId)); err != nil {
		_ = render.Render(w, r, ErrInvalidRequest(err))
		return
	}

	var connectors []status.ConnectorRef
	if params.ConnectorId != nil {
		connector := status.ConnectorRef{ConnectorId: *params.ConnectorId}
		if params.EvseId != nil {
			connector.EvseId = *params.EvseId
		}
		connectors = []status.ConnectorRef{connector}
	} else {
		current, err := s.store.ListConnectorStatuses(r.Context(), csId)
		if err != nil {
			slog.Error("listing the connectors of a charge station", "method", r.Method, "path", r.URL.Path, "err", err)
			_ = render.Render(w, r, errInternal)
			return
		}
		for _, connector := range status.ConnectorRefs(current) {
			if params.EvseId == nil || connector.EvseId == *params.EvseId {
				connectors = append(connectors, connector)
			}
		}
	}

	reports, err := status.StationAvailability(r.Context(), s.store, orgId, csId, connectors, from, to, s.clock.Now())
	if err != nil {
		renderStatusHistoryError(w, r, "working out the availability of a charge station", err)
		return
	}
	answer := AvailabilityReports{Reports: make([]AvailabilityReport, 0, len(reports))}
	for _, report := range reports {
		answer.Reports = append(answer.Reports, AvailabilityReport{
			EvseId:           report.EvseId,
			ConnectorId:      report.ConnectorId,
			From:             report.From,
			To:               report.To,
			TotalSeconds:     report.TotalSeconds,
			UnknownSeconds:   report.UnknownSeconds,
			OfflineSeconds:   report.OfflineSeconds,
			StatusSeconds:    report.StatusSeconds,
			AvailableSeconds: report.AvailableSeconds,
			OccupiedSeconds:  report.OccupiedSeconds,
			AvailabilityPct:  report.AvailabilityPct,
			OccupancyPct:     report.OccupancyPct,
		})
	}
	render.JSON(w, r, answer)
}
