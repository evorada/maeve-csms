// SPDX-License-Identifier: Apache-2.0

package api

import (
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"time"

	"github.com/go-chi/render"
	"golang.org/x/exp/slog"

	"github.com/thoughtworks/maeve-csms/manager/privacy"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/tenancy"
)

const (
	// defaultMessageLogPeriod is the period of a list of OCPP messages that names none.
	defaultMessageLogPeriod = 24 * time.Hour
	// maxMessageLogPeriod is the longest period of a list of OCPP messages: a day of the
	// log is a partition, and a list reads those of its period.
	maxMessageLogPeriod = 31 * 24 * time.Hour
	// defaultMessageLogLimit is the size of a page of OCPP messages that names none.
	defaultMessageLogLimit = 100
)

// errMessageLogNotAvailable answers a message log operation of a manager whose storage
// engine does not keep a message log.
var errMessageLogNotAvailable = &ErrResponse{
	HTTPStatusCode: http.StatusNotImplemented,
	StatusText:     http.StatusText(http.StatusNotImplemented),
	ErrorText:      "the storage engine of the manager does not keep a message log",
}

// renderMessageLogError answers a message log operation whose store call failed: 501 when
// the storage engine keeps no message log, otherwise 500 with the reason in the log.
func renderMessageLogError(w http.ResponseWriter, r *http.Request, doing string, err error) {
	if errors.Is(err, store.ErrNotImplemented) {
		_ = render.Render(w, r, errMessageLogNotAvailable)
		return
	}
	slog.Error(doing, "method", r.Method, "path", r.URL.Path, "err", err)
	_ = render.Render(w, r, errInternal)
}

// ListChargeStationMessages answers a page of the OCPP messages of the charge station,
// the newest first. The org of the station was resolved by the AuthzMiddleware, which
// answers a station of an org that the caller cannot reach like one that does not exist.
// Reading the log does not depend on the status of the tenant.
func (s *Server) ListChargeStationMessages(w http.ResponseWriter, r *http.Request, csId string, params ListChargeStationMessagesParams) {
	p, ok := s.caller(w, r)
	if !ok {
		return
	}
	orgId, ok := s.stationOrg(w, r, csId)
	if !ok {
		return
	}

	query := store.MessageLogQuery{
		OrgId:      orgId,
		StationKey: csId,
		MessageId:  params.MessageId,
		Limit:      defaultMessageLogLimit,
	}

	// the period: the last 24 hours, or 24 hours up to `to`, or from `from` until now
	query.To = s.clock.Now()
	if params.To != nil {
		query.To = *params.To
	}
	query.From = query.To.Add(-defaultMessageLogPeriod)
	if params.From != nil {
		query.From = *params.From
	}
	switch {
	case params.To == nil && !query.From.Before(query.To):
		// from a time that is still to come: the shortest period, which holds nothing yet
		query.To = query.From.Add(time.Microsecond)
	case !query.From.Before(query.To):
		_ = render.Render(w, r, ErrInvalidRequest(errors.New("to must be after from")))
		return
	case query.To.Sub(query.From) > maxMessageLogPeriod:
		_ = render.Render(w, r, ErrInvalidRequest(errors.New("the period from from to to must not be longer than 31 days")))
		return
	}
	if params.Limit != nil {
		if *params.Limit < 1 || *params.Limit > store.MaxMessageLogQueryLimit {
			_ = render.Render(w, r, ErrInvalidRequest(fmt.Errorf("limit must be 1 to %d", store.MaxMessageLogQueryLimit)))
			return
		}
		query.Limit = *params.Limit
	}
	if params.Cursor != nil {
		after, err := store.DecodeMessageLogCursor(*params.Cursor)
		if err != nil {
			_ = render.Render(w, r, ErrInvalidRequest(errors.New("cursor is not the nextCursor of a page")))
			return
		}
		query.After = after
	}
	if params.Action != nil {
		query.Actions = *params.Action
	}
	if params.Direction != nil {
		direction := store.MessageDirection(*params.Direction)
		query.Direction = &direction
	}
	query.Pair = params.Pair != nil && *params.Pair
	// noCalls says that the types leave the calls out, which are all that is listed in pairs
	noCalls := false
	if params.Type != nil {
		for _, t := range *params.Type {
			messageType, known := messageLogTypeIds[t]
			if !known {
				_ = render.Render(w, r, ErrInvalidRequest(fmt.Errorf("type must be %s, %s or %s",
					MessageLogTypeCall, MessageLogTypeCallResult, MessageLogTypeCallError)))
				return
			}
			query.MessageTypes = append(query.MessageTypes, messageType)
		}
		if query.Pair {
			noCalls = !slices.Contains(query.MessageTypes, store.MessageLogTypeCall)
			query.MessageTypes = nil
		}
	}
	if noCalls {
		// the store is asked all the same, for one message: a storage engine that keeps
		// no message log answers as it does for every other list
		query.Limit, query.After = 1, nil
	}

	found, err := s.store.QueryMessageLog(r.Context(), query)
	if err != nil {
		renderMessageLogError(w, r, "listing the OCPP messages of a charge station", err)
		return
	}
	page := MessageLogPage{Items: []MessageLogEntry{}}
	if noCalls {
		render.JSON(w, r, page)
		return
	}
	sensitive := p.Has(tenancy.PermMessageLogReadSensitive)
	for _, entry := range found.Entries {
		page.Items = append(page.Items, apiMessageLogEntry(entry, sensitive))
	}
	if found.Next != nil {
		next := store.EncodeMessageLogCursor(*found.Next)
		page.NextCursor = &next
	}
	render.JSON(w, r, page)
}

// GetChargeStationMessageExchange answers the OCPP messages of the charge station that
// share the message id, the oldest first: those that were seen within an hour of `at`,
// because a charge station uses its message ids again.
func (s *Server) GetChargeStationMessageExchange(w http.ResponseWriter, r *http.Request, csId string, messageId string, params GetChargeStationMessageExchangeParams) {
	p, ok := s.caller(w, r)
	if !ok {
		return
	}
	orgId, ok := s.stationOrg(w, r, csId)
	if !ok {
		return
	}
	at := s.clock.Now()
	if params.At != nil {
		at = *params.At
	}

	found, err := s.store.GetMessageExchange(r.Context(), orgId, csId, messageId, at, store.MessageLogPairWindow)
	if err != nil {
		renderMessageLogError(w, r, "reading an OCPP message exchange of a charge station", err)
		return
	}
	if len(found) == 0 {
		_ = render.Render(w, r, ErrNotFound)
		return
	}
	sensitive := p.Has(tenancy.PermMessageLogReadSensitive)
	exchange := MessageExchange{Messages: make([]MessageLogEntry, len(found))}
	for i, entry := range found {
		exchange.Messages[i] = apiMessageLogEntry(entry, sensitive)
	}
	render.JSON(w, r, exchange)
}

// messageLogTypeIds are the OCPP message type ids of the types of the API.
var messageLogTypeIds = map[MessageLogType]int{
	MessageLogTypeCall:       store.MessageLogTypeCall,
	MessageLogTypeCallResult: store.MessageLogTypeCallResult,
	MessageLogTypeCallError:  store.MessageLogTypeCallError,
}

// messageLogTypeOf is the type of the API of an OCPP message type id.
func messageLogTypeOf(messageType int) MessageLogType {
	switch messageType {
	case store.MessageLogTypeCallResult:
		return MessageLogTypeCallResult
	case store.MessageLogTypeCallError:
		return MessageLogTypeCallError
	default:
		return MessageLogTypeCall
	}
}

// apiMessageLogEntry is an entry of the message log as the API shows it, with the answer
// that it was paired with. The identifiers of the tokens in the payloads are masked
// unless the caller may read them (sensitive).
func apiMessageLogEntry(entry *store.MessageLogEntry, sensitive bool) MessageLogEntry {
	e := MessageLogEntry{
		Id:               strconv.FormatInt(entry.Id, 10),
		Timestamp:        entry.Timestamp,
		Direction:        MessageLogDirection(entry.Direction),
		OcppVersion:      MessageLogOcppVersion(entry.OcppVersion),
		MessageType:      messageLogTypeOf(entry.MessageType),
		Action:           entry.Action,
		MessageId:        entry.MessageId,
		ErrorCode:        entry.ErrorCode,
		ErrorDescription: entry.ErrorDescription,
		PayloadBytes:     entry.PayloadBytes,
		Truncated:        entry.Truncated,
		Masked:           !sensitive,
		TraceId:          entry.TraceId,
	}
	if len(entry.Payload) > 0 {
		payload := entry.Payload
		if !sensitive {
			payload = privacy.MaskTokenFields(payload)
		}
		e.Payload = &payload
	}
	if entry.Reply != nil {
		reply := apiMessageLogEntry(entry.Reply, sensitive)
		e.Reply = &reply
		latency := entry.Reply.Timestamp.Sub(entry.Timestamp).Milliseconds()
		e.LatencyMs = &latency
	}
	return e
}
