// SPDX-License-Identifier: Apache-2.0

package api

import (
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/go-chi/render"
	"golang.org/x/exp/slog"

	"github.com/thoughtworks/maeve-csms/manager/store"
)

// errSessionsNotAvailable answers the list of the sessions of a manager whose storage
// engine cannot list the transactions of every charge station.
var errSessionsNotAvailable = &ErrResponse{
	HTTPStatusCode: http.StatusNotImplemented,
	StatusText:     http.StatusText(http.StatusNotImplemented),
	ErrorText:      "the storage engine of the manager does not list the sessions of every charge station",
}

// ListSessions answers a page of the transactions of every charge station that belong to
// the orgs that the caller may reach. A transaction stays with the org that owned its
// charge station when it started: the list is by the org of the transaction, not by the
// org that owns the charge station now.
func (s *Server) ListSessions(w http.ResponseWriter, r *http.Request, params ListSessionsParams) {
	p, ok := s.caller(w, r)
	if !ok {
		return
	}
	limit, ok := pageLimit(w, r, params.Limit)
	if !ok {
		return
	}
	query := store.TransactionQuery{
		StationKey: params.ChargeStationId,
		TokenUid:   params.TokenUid,
		From:       params.From,
		To:         params.To,
		Page:       store.PageRequest{Limit: limit},
	}
	if params.Cursor != nil {
		query.Page.Cursor = *params.Cursor
	}
	if params.LocationId != nil {
		locationId := params.LocationId.String()
		query.LocationId = &locationId
	}
	if params.Status != nil {
		status := string(*params.Status)
		if status != store.TransactionStatusActive && status != store.TransactionStatusCompleted {
			_ = render.Render(w, r, ErrInvalidRequest(fmt.Errorf("status %q is not known: active or completed", status)))
			return
		}
		query.Status = &status
	}
	// the orgs of the sessions are those of the charge stations: with the default org,
	// the sessions of no org are listed too
	var err error
	if query.OrgIds, err = s.stationOrgIds(r.Context(), p); err != nil {
		renderScopeError(w, r, err)
		return
	}

	records, next, err := s.store.QueryTransactions(r.Context(), query)
	switch {
	case errors.Is(err, store.ErrInvalidCursor):
		_ = render.Render(w, r, ErrInvalidRequest(errors.New("cursor is not the nextCursor of a page")))
		return
	case errors.Is(err, store.ErrNotImplemented):
		_ = render.Render(w, r, errSessionsNotAvailable)
		return
	case err != nil:
		slog.Error("listing sessions", "path", r.URL.Path, "err", err)
		_ = render.Render(w, r, errInternal)
		return
	}

	page := SessionPage{Items: make([]Session, len(records))}
	for i, record := range records {
		page.Items[i] = s.apiSession(record)
	}
	if next != "" {
		page.NextCursor = &next
	}
	render.JSON(w, r, page)
}

// apiSession is a transaction of the list of the sessions as the API shows it: what the
// list of the transactions of a charge station shows, with its charge station, its org,
// its location and its CDR.
func (s *Server) apiSession(record *store.TransactionRecord) Session {
	txn := record.Transaction
	summary := apiTransactionSummary(txn)
	// what belongs to no org belongs to the default org, as its charge station does
	orgId := txn.OrgId
	if orgId == "" || orgId == store.LegacyOrgId {
		orgId = strings.ToLower(s.defaultOrgId())
	}
	return Session{
		ChargeStationId: txn.ChargeStationId,
		OrgId:           orgId,
		TransactionId:   summary.TransactionId,
		IdTag:           summary.IdTag,
		Status:          SessionStatus(summary.Status),
		StartTime:       summary.StartTime,
		StopTime:        summary.StopTime,
		MeterStart:      summary.MeterStart,
		MeterStop:       summary.MeterStop,
		ConnectorId:     summary.ConnectorId,
		EvseId:          summary.EvseId,
		LocationId:      record.LocationId,
		StopReason:      summary.StopReason,
		EnergyWh:        summary.EnergyWh,
		IdleStartedAt:   summary.IdleStartedAt,
		IdleS:           summary.IdleS,
		ChargingS:       summary.ChargingS,
		AveragePowerW:   summary.AveragePowerW,
		TariffId:        summary.TariffId,
		TariffVersion:   summary.TariffVersion,
		TariffSource:    txn.TariffSource,
		Cost:            summary.Cost,
		CdrId:           record.CdrId,
	}
}
