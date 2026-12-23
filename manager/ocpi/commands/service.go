// SPDX-License-Identifier: Apache-2.0

// Package commands takes the commands of the eMSPs of multi-party OCPI (START_SESSION,
// STOP_SESSION, UNLOCK_CONNECTOR, RESERVE_NOW and CANCEL_RESERVATION): it checks them
// against the assets, the sessions and the reservations of the party and gives them to the
// charge station through the command queue. The state of the tenant plays no part. What it
// logs names the command, the connection and the charge station, never the uid or the
// contract of a driver.
package commands

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/google/uuid"
	"golang.org/x/exp/slog"
	"k8s.io/utils/clock"

	"github.com/thoughtworks/maeve-csms/manager/commands"
	"github.com/thoughtworks/maeve-csms/manager/ocpi/hubs"
	"github.com/thoughtworks/maeve-csms/manager/ocpi/peer"
	"github.com/thoughtworks/maeve-csms/manager/ocpi/render"
	"github.com/thoughtworks/maeve-csms/manager/ocpi/tokens"
	"github.com/thoughtworks/maeve-csms/manager/ocpi/v221"
	"github.com/thoughtworks/maeve-csms/manager/ocpp/ocpp16"
	"github.com/thoughtworks/maeve-csms/manager/ocpp/ocpp201"
	"github.com/thoughtworks/maeve-csms/manager/stations"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/tenancy"
	"github.com/thoughtworks/maeve-csms/manager/transport"
)

const (
	// actorPrefix is the start of the actor of the commands of the eMSPs in the command
	// queue; the id of the connection follows.
	actorPrefix = "ocpi:"
	// unasked is how long after a command its eMSP is not asked about the token, as OCPI
	// says: the least time that the authorization of a command lasts.
	unasked = 15 * time.Minute
	// maxGroupIdLength is the most bytes of an OCPP 1.6 parentIdTag.
	maxGroupIdLength = 20
)

// Config is how the commands are given to the stations.
type Config struct {
	// ResultTimeout is how long after a command its result is known: the eMSP is told so.
	ResultTimeout time.Duration
	// AuthorizationTTL is how long after that a token can start the session of a
	// START_SESSION.
	AuthorizationTTL time.Duration
	// ResponseTimeout is how long the command queue waits for the answer of a station.
	ResponseTimeout time.Duration
}

// Queue is the command queue (*commands.Service).
type Queue interface {
	Enqueue(ctx context.Context, cmd *store.Command) (*store.Command, error)
	Cancel(ctx context.Context, id string) (*store.Command, error)
}

// Service takes the commands of the eMSPs.
type Service struct {
	Store  store.Engine
	Queue  Queue
	Client *peer.Client
	// Hubs says which eMSPs a hub sends for.
	Hubs   *hubs.Parties
	Clock  clock.PassiveClock
	Config Config
}

// Request is a command of an eMSP to one of our parties.
type Request struct {
	Tenant     *store.Tenant
	Party      *store.OcpiTenantParty
	Connection *store.OcpiConnection
	// From is the party of the peer that sends the command. A START_SESSION or RESERVE_NOW
	// of a hub itself becomes one of the eMSP of its token.
	From    store.OcpiPartyCode
	Command v221.CommandType
	Body    json.RawMessage
}

// owns reports whether a session or reservation is one of the sender of the command: one
// of its eMSPs, and through a hub one that came through the same connection.
func (r *Request) owns(connectionId, countryCode, partyId string) bool {
	return (r.Connection.Kind != store.OcpiConnectionKindHub || connectionId == r.Connection.Id) &&
		r.Connection.OwnsParty(r.From, countryCode, partyId)
}

// ErrUnknownLocation is a location, EVSE or connector that the eMSP does not see.
var ErrUnknownLocation = errors.New("unknown location, EVSE or connector")

// InvalidError is a command that is not valid. Its text is for the eMSP.
type InvalidError struct{ Message string }

func (e *InvalidError) Error() string { return e.Message }

func invalid(format string, args ...any) error {
	return &InvalidError{Message: fmt.Sprintf(format, args...)}
}

// refusal is a command that the CPO does not give to the station.
type refusal struct {
	result  v221.CommandResponseType
	message string
}

func (e *refusal) Error() string { return e.message }

func rejected(message string) error {
	return &refusal{result: v221.CommandResponseRejected, message: message}
}

// job is what a command that passed its checks stores and sends.
type job struct {
	stationKey string
	version    transport.OcppVersion
	action     string
	payload    any
	// authorization and reservation are nil when the command makes none; the id of the
	// authorization is set later
	authorization     *store.OcpiAuthorization
	reservation       *store.OcpiReservation
	ocppReservationId *int
}

// Handle checks a command and gives it to the charge station. The result of the station
// goes to the response_url later, and only when the response is ACCEPTED. The error is an
// InvalidError, ErrUnknownLocation or one of our side.
func (s *Service) Handle(ctx context.Context, req Request) (*v221.CommandResponse, error) {
	var prepare func(context.Context, *Request) (*job, error)
	switch req.Command {
	case v221.CommandTypeStartSession:
		prepare = s.startSession
	case v221.CommandTypeStopSession:
		prepare = s.stopSession
	case v221.CommandTypeUnlockConnector:
		prepare = s.unlockConnector
	case v221.CommandTypeReserveNow:
		prepare = s.reserveNow
	case v221.CommandTypeCancelReservation:
		prepare = s.cancelReservation
	default:
		return nil, invalid("unknown command")
	}
	var callback struct {
		ResponseUrl string `json:"response_url"`
	}
	if err := decode(&req, &callback); err != nil {
		return nil, err
	}
	if utf8.RuneCountInString(callback.ResponseUrl) > store.MaxOcpiUrlLength {
		return nil, invalid("response_url must have at most %d characters", store.MaxOcpiUrlLength)
	}
	if err := s.Client.CheckResponseURL(req.Connection, callback.ResponseUrl); err != nil {
		return nil, invalid("response_url: %s", err)
	}

	now := s.Clock.Now()
	command := &store.OcpiCommand{
		Id: uuid.Must(uuid.NewV7()).String(), OrgId: req.Party.OrgId, PartyRef: req.Party.Id, ConnectionId: req.Connection.Id,
		Command: string(req.Command), ResponseUrl: callback.ResponseUrl, DeadlineAt: now.Add(s.Config.ResultTimeout),
	}
	var j *job
	// in a transaction, so that it reads what was written a moment ago from the primary
	err := s.Store.RunInTx(ctx, func(ctx context.Context) (err error) {
		if j, err = prepare(ctx, &req); err != nil {
			return err
		}
		command.EmspCountryCode, command.EmspPartyId = req.From.CountryCode, req.From.PartyId
		command.StationKey, command.OcppReservationId = j.stationKey, j.ocppReservationId
		return s.store(ctx, command, j)
	})
	var refused *refusal
	switch {
	case errors.As(err, &refused):
		return s.response(refused), nil
	case err != nil:
		return nil, err
	}

	// the eMSP may hang up now: the command is stored
	ctx = context.WithoutCancel(ctx)
	if err := s.send(ctx, command, j); err != nil {
		slog.Warn("ocpi commands: a command was not given to the queue, it is rejected", "command", command.Command,
			"command_id", command.Id, "connection_id", command.ConnectionId, "station_key", command.StationKey, "err", err)
		s.drop(ctx, command)
		message := "the charge station cannot take the command"
		if errors.Is(err, commands.ErrStationNotActive) {
			message = "the charge station is not in service"
		}
		return s.response(&refusal{result: v221.CommandResponseRejected, message: message}), nil
	}
	slog.Info("ocpi commands: a command was given to the queue", "command", command.Command, "command_id", command.Id,
		"connection_id", command.ConnectionId, "station_key", command.StationKey)
	return s.response(nil), nil
}

func (s *Service) response(refused *refusal) *v221.CommandResponse {
	response := &v221.CommandResponse{Result: v221.CommandResponseAccepted, Timeout: int(s.Config.ResultTimeout / time.Second)}
	if refused != nil {
		response.Result = refused.result
		response.Message = []v221.DisplayText{{Language: "en", Text: refused.message}}
	}
	return response
}

// store stores the command with its reservation and its authorization, before the queue
// has it: the station can answer at once.
func (s *Service) store(ctx context.Context, command *store.OcpiCommand, j *job) error {
	if j.reservation != nil {
		err := s.Store.SaveOcpiReservation(ctx, j.reservation)
		if errors.Is(err, store.ErrVersionConflict) {
			return rejected("the reservation is changed by another command")
		}
		if err != nil {
			return fmt.Errorf("store the reservation of the command %s: %w", command.Id, err)
		}
	}
	if err := s.Store.CreateOcpiCommand(ctx, command); err != nil {
		return fmt.Errorf("store the command %s: %w", command.Id, err)
	}
	if j.authorization != nil {
		j.authorization.Id = command.Id
		if err := s.Store.CreateOcpiAuthorization(ctx, j.authorization); err != nil {
			return fmt.Errorf("store the authorization of the command %s: %w", command.Id, err)
		}
	}
	return nil
}

// send puts the command in the queue. It must not be called in a transaction.
func (s *Service) send(ctx context.Context, command *store.OcpiCommand, j *job) error {
	payload, err := json.Marshal(j.payload)
	if err != nil {
		return err
	}
	// a station that gets the command later could answer after the deadline
	expires := command.DeadlineAt.Add(-min(s.Config.ResponseTimeout, s.Config.ResultTimeout/2))
	actor := actorPrefix + command.ConnectionId
	_, err = s.Queue.Enqueue(ctx, &store.Command{Id: command.Id, OrgId: command.OrgId, StationKey: command.StationKey,
		OcppVersion: string(j.version), Action: j.action, Payload: payload, Actor: &actor, ExpiresAt: expires})
	return err
}

// drop takes back what was stored for a command that the queue did not take: it was
// rejected already, so it has no result to send and authorizes nothing.
func (s *Service) drop(ctx context.Context, command *store.OcpiCommand) {
	now := s.Clock.Now()
	err := s.Store.RunInTx(ctx, func(ctx context.Context) error {
		if _, err := s.Store.SetOcpiCommandResult(ctx, command.Id, string(v221.CommandResultRejected), nil, now); err != nil {
			return err
		}
		return s.Store.EndOcpiAuthorization(ctx, command.Id, now)
	})
	if err == nil {
		// it may be in the queue all the same, when only the answer of the store was lost
		_, err = s.Queue.Cancel(ctx, command.Id)
	}
	if err != nil && !errors.Is(err, commands.ErrNotCancellable) {
		slog.Error("ocpi commands: a rejected command was not taken back", "command", command.Command, "command_id", command.Id,
			"connection_id", command.ConnectionId, "station_key", command.StationKey, "err", err)
	}
}

func (s *Service) startSession(ctx context.Context, req *Request) (*job, error) {
	var body v221.StartSession
	if err := decode(req, &body); err != nil {
		return nil, err
	}
	if err := checkOptionalId("connector_id", body.ConnectorId); err != nil {
		return nil, err
	}
	token, err := s.token(ctx, req)
	if err != nil {
		return nil, err
	}
	at, err := s.place(ctx, req, body.LocationId, body.EvseUid, false)
	if err != nil {
		return nil, err
	}
	connector, err := at.connector(body.ConnectorId)
	if err != nil {
		return nil, err
	}
	j, err := s.station(ctx, at.stationKey, true)
	if err != nil {
		return nil, err
	}
	if err := s.refuseLocal(ctx, req.Party.OrgId, token.Uid); err != nil {
		return nil, err
	}
	expires := later(s.Clock.Now().Add(s.Config.ResultTimeout+s.Config.AuthorizationTTL), s.Clock.Now().Add(unasked))
	if j.authorization, err = s.authorization(req, token, at, connector, j.version, body.AuthorizationReference, expires); err != nil {
		return nil, err
	}
	if j.version == transport.OcppVersion16 {
		if connector == nil {
			return nil, rejected("connector_id is required")
		}
		j.action = "RemoteStartTransaction"
		j.payload = &ocpp16.RemoteStartTransactionJson{ConnectorId: &at.evse.OcppEvseId, IdTag: j.authorization.TokenUid}
		return j, nil
	}
	j.action = "RequestStartTransaction"
	j.payload = &ocpp201.RequestStartTransactionRequestJson{EvseId: &at.evse.OcppEvseId, IdToken: idToken(token)}
	return j, nil
}

func (s *Service) stopSession(ctx context.Context, req *Request) (*job, error) {
	var body v221.StopSession
	if err := decode(req, &body); err != nil {
		return nil, err
	}
	if err := checkId("session_id", body.SessionId); err != nil {
		return nil, err
	}
	session, err := s.Store.GetOcpiSession(ctx, body.SessionId)
	switch {
	case err != nil:
		return nil, fmt.Errorf("read a session: %w", err)
	case session == nil || session.PartyRef != req.Party.Id || !req.owns(session.ConnectionId, session.EmspCountryCode, session.EmspPartyId):
		return nil, &refusal{result: v221.CommandResponseUnknownSession, message: "unknown session"}
	case session.Status != store.OcpiSessionStatusActive:
		return nil, rejected("the session has ended")
	}
	j, err := s.station(ctx, session.StationKey, false)
	if err != nil {
		return nil, err
	}
	if j.version == transport.OcppVersion16 {
		transactionId, ok := ocpp16.ConvertFromUUID(session.TransactionId)
		if !ok {
			return nil, rejected("the charge station does not know the session")
		}
		j.action = "RemoteStopTransaction"
		j.payload = &ocpp16.RemoteStopTransactionJson{TransactionId: transactionId}
		return j, nil
	}
	j.action = "RequestStopTransaction"
	j.payload = &ocpp201.RequestStopTransactionRequestJson{TransactionId: session.TransactionId}
	return j, nil
}

func (s *Service) unlockConnector(ctx context.Context, req *Request) (*job, error) {
	var body v221.UnlockConnector
	if err := decode(req, &body); err != nil {
		return nil, err
	}
	if err := errors.Join(checkId("evse_uid", body.EvseUid), checkId("connector_id", body.ConnectorId)); err != nil {
		return nil, err
	}
	at, err := s.place(ctx, req, body.LocationId, &body.EvseUid, false)
	if err != nil {
		return nil, err
	}
	connector, err := at.connector(&body.ConnectorId)
	if err != nil {
		return nil, err
	}
	// a station can end the transaction to unlock its connector: nobody stops the session
	// of somebody else that way
	running, err := s.Store.FindActiveTransactionForEvse(ctx, at.stationKey, at.evse.OcppEvseId)
	if err != nil {
		return nil, fmt.Errorf("read the transaction of an EVSE of %s: %w", at.stationKey, err)
	}
	if running != nil {
		session, err := s.Store.LookupOcpiSessionByTransaction(ctx, at.stationKey, running.TransactionId)
		if err != nil {
			return nil, fmt.Errorf("read the session of an EVSE of %s: %w", at.stationKey, err)
		}
		if session == nil || session.PartyRef != req.Party.Id || !req.owns(session.ConnectionId, session.EmspCountryCode, session.EmspPartyId) {
			return nil, rejected("another session is running at the EVSE")
		}
	}
	j, err := s.station(ctx, at.stationKey, false)
	if err != nil {
		return nil, err
	}
	j.action = "UnlockConnector"
	if j.version == transport.OcppVersion16 {
		j.payload = &ocpp16.UnlockConnectorJson{ConnectorId: at.evse.OcppEvseId}
	} else {
		j.payload = &ocpp201.UnlockConnectorRequestJson{EvseId: at.evse.OcppEvseId, ConnectorId: connector.OcppConnectorId}
	}
	return j, nil
}

func (s *Service) reserveNow(ctx context.Context, req *Request) (*job, error) {
	limit := maxReservation(req.Tenant)
	if limit == 0 {
		return nil, &refusal{result: v221.CommandResponseNotSupported, message: "the CPO takes no reservations"}
	}
	var body v221.ReserveNow
	if err := decode(req, &body); err != nil {
		return nil, err
	}
	if err := checkId("reservation_id", body.ReservationId); err != nil {
		return nil, err
	}
	now := s.Clock.Now()
	expiry := body.ExpiryDate.Time
	if !expiry.After(now) {
		return nil, invalid("expiry_date must be in the future")
	}
	token, err := s.token(ctx, req)
	if err != nil {
		return nil, err
	}
	at, err := s.place(ctx, req, body.LocationId, body.EvseUid, true)
	if err != nil {
		return nil, err
	}
	if expiry.After(now.Add(limit)) {
		return nil, rejected(fmt.Sprintf("a reservation can last %s at most", limit))
	}
	j, err := s.station(ctx, at.stationKey, true)
	if err != nil {
		return nil, err
	}
	if err := s.refuseLocal(ctx, req.Party.OrgId, token.Uid); err != nil {
		return nil, err
	}
	if j.authorization, err = s.authorization(req, token, at, nil, j.version, body.AuthorizationReference, later(expiry, now.Add(unasked))); err != nil {
		return nil, err
	}
	if j.reservation, err = s.reservation(ctx, req, body.ReservationId, at, expiry); err != nil {
		return nil, err
	}
	id := j.reservation.OcppReservationId
	j.ocppReservationId = &id
	j.action = "ReserveNow"
	if j.version == transport.OcppVersion16 {
		payload := &ocpp16.ReserveNowJson{ExpiryDate: expiry.UTC().Format(time.RFC3339), IdTag: j.authorization.TokenUid, ReservationId: id}
		if at.evse != nil {
			payload.ConnectorId = at.evse.OcppEvseId
		}
		if token.GroupId != nil && *token.GroupId != "" && len(*token.GroupId) <= maxGroupIdLength {
			payload.ParentIdTag = token.GroupId
		}
		j.payload = payload
		return j, nil
	}
	payload := &ocpp201.ReserveNowRequestJson{Id: id, ExpiryDateTime: expiry.UTC().Format(time.RFC3339), IdToken: idToken(token)}
	if at.evse != nil {
		payload.EvseId = &at.evse.OcppEvseId
	}
	j.payload = payload
	return j, nil
}

// maxReservation is how far ahead a reservation at the tenant may end, 0 when it takes
// none: a reservation costs nothing, and nobody else can use the EVSE.
func maxReservation(tenant *store.Tenant) time.Duration {
	cfg, err := tenancy.ParseConfig(tenant.Config)
	if err != nil {
		// without the error, which can repeat a value of the config
		slog.Error("ocpi commands: the tenant config cannot be read, the default limit of reservations applies",
			"org", tenant.OrgId, "config_version", tenant.ConfigVersion)
	}
	return cfg.EmspMaxReservation()
}

// reservation is the reservation of the id for the EVSE: a new one, or the one that runs
// at the station with its OCPP id, which the station replaces.
func (s *Service) reservation(ctx context.Context, req *Request, id string, at *place, expiry time.Time) (*store.OcpiReservation, error) {
	r := &store.OcpiReservation{OrgId: req.Party.OrgId, PartyRef: req.Party.Id, ConnectionId: req.Connection.Id,
		EmspCountryCode: req.From.CountryCode, EmspPartyId: req.From.PartyId, ReservationId: id, StationKey: at.stationKey, ExpiryDate: expiry}
	if at.evse != nil {
		r.EvseUid = &at.evse.Id
	}
	earlier, err := s.Store.GetOcpiReservation(ctx, r.PartyRef, r.EmspCountryCode, r.EmspPartyId, id)
	if err != nil {
		return nil, fmt.Errorf("read a reservation: %w", err)
	}
	if earlier != nil {
		runs, err := s.runs(ctx, earlier)
		switch {
		case err != nil:
			return nil, err
		case runs && !req.owns(earlier.ConnectionId, earlier.EmspCountryCode, earlier.EmspPartyId):
			return nil, rejected("the reservation_id is in use")
		case runs && earlier.StationKey != at.stationKey:
			return nil, rejected("the reservation is at another charge station: cancel it first")
		case runs:
			r.OcppReservationId = earlier.OcppReservationId
		}
		r.UpdatedAt = earlier.UpdatedAt
	}
	if r.OcppReservationId == 0 {
		// a new id also for one that ended: its state is that of the old OCPP id
		if r.OcppReservationId, err = s.Store.NextOcppReservationId(ctx); err != nil {
			return nil, fmt.Errorf("give a reservation its OCPP id: %w", err)
		}
	}
	return r, nil
}

// runs reports whether the station has the reservation, or may still get it.
func (s *Service) runs(ctx context.Context, r *store.OcpiReservation) (bool, error) {
	made, err := s.Store.ListOcpiReserveCommands(ctx, r.OrgId, r.OcppReservationId)
	if err != nil {
		return false, fmt.Errorf("read the commands of the reservation %d: %w", r.OcppReservationId, err)
	}
	if slices.ContainsFunc(made, func(c *store.OcpiCommand) bool { return c.Result == nil }) {
		return true, nil
	}
	native, err := s.Store.GetReservation(ctx, r.OcppReservationId)
	if err != nil {
		return false, fmt.Errorf("read the reservation %d: %w", r.OcppReservationId, err)
	}
	now := s.Clock.Now()
	if native != nil && native.ChargeStationId == r.StationKey {
		return native.Status == store.ReservationStatusAccepted && native.ExpiryDate.After(now), nil
	}
	// accepted a moment ago, or without an answer in time: the station may have it
	return r.ExpiryDate.After(now) && slices.ContainsFunc(made, func(c *store.OcpiCommand) bool {
		return *c.Result == string(v221.CommandResultAccepted) || *c.Result == string(v221.CommandResultTimeout)
	}), nil
}

func (s *Service) cancelReservation(ctx context.Context, req *Request) (*job, error) {
	var body v221.CancelReservation
	if err := decode(req, &body); err != nil {
		return nil, err
	}
	if err := checkId("reservation_id", body.ReservationId); err != nil {
		return nil, err
	}
	r, err := s.Store.GetOcpiReservation(ctx, req.Party.Id, req.From.CountryCode, req.From.PartyId, body.ReservationId)
	if err != nil {
		return nil, fmt.Errorf("read a reservation: %w", err)
	}
	runs := false
	if r != nil && req.owns(r.ConnectionId, r.EmspCountryCode, r.EmspPartyId) {
		if runs, err = s.runs(ctx, r); err != nil {
			return nil, err
		}
	}
	if !runs {
		return nil, rejected("unknown reservation")
	}
	j, err := s.station(ctx, r.StationKey, false)
	if err != nil {
		return nil, err
	}
	j.ocppReservationId = &r.OcppReservationId
	j.action = "CancelReservation"
	if j.version == transport.OcppVersion16 {
		j.payload = &ocpp16.CancelReservationJson{ReservationId: r.OcppReservationId}
	} else {
		j.payload = &ocpp201.CancelReservationRequestJson{ReservationId: r.OcppReservationId}
	}
	return j, nil
}

// token is the token of the body, which must be one of the sender. Whether it is valid is
// up to the eMSP, which sends the command for it. A hub that sends the command itself
// sends it for the eMSP of the token: that is the sender from here on, so that the session,
// its CDR and the result go to it.
func (s *Service) token(ctx context.Context, req *Request) (*v221.Token, error) {
	var body struct {
		Token json.RawMessage `json:"token"`
	}
	if err := decode(req, &body); err != nil {
		return nil, err
	}
	if len(body.Token) == 0 {
		return nil, invalid("token is missing")
	}
	token, err := tokens.Decode(body.Token)
	if err != nil {
		return nil, invalid("token: %s", err)
	}
	checked, err := tokens.FromPeer(req.Connection, token)
	if err != nil {
		return nil, invalid("%s", err)
	}
	owner := store.OcpiPartyCode{CountryCode: checked.CountryCode, PartyId: checked.PartyId}
	owned, err := s.Hubs.OwnsParty(ctx, req.Connection, req.From, owner)
	if err != nil {
		return nil, err
	}
	if !owned {
		return nil, invalid("the token is not one of this party")
	}
	if req.Connection.Kind == store.OcpiConnectionKindHub {
		req.From = owner
	}
	token.CountryCode, token.PartyId = checked.CountryCode, checked.PartyId
	return token, nil
}

// refuseLocal refuses a uid that a token of the org has too: the station would charge that
// one, and the eMSP would pay for it.
func (s *Service) refuseLocal(ctx context.Context, orgId, uid string) error {
	spellings := []string{uid, strings.ToUpper(uid), strings.ToLower(uid)}
	slices.Sort(spellings)
	for _, uid := range slices.Compact(spellings) {
		local, err := s.Store.LookupTokenForOrg(ctx, orgId, uid)
		if err != nil {
			return fmt.Errorf("look up a token: %w", err)
		}
		if local != nil {
			return rejected("the token cannot be used at this location")
		}
	}
	return nil
}

// authorization is the authorization of the command for the token at the place.
func (s *Service) authorization(req *Request, token *v221.Token, at *place, connector *store.AssetConnector, version transport.OcppVersion,
	reference *string, expires time.Time) (*store.OcpiAuthorization, error) {
	if reference == nil || *reference == "" {
		id := uuid.NewString()
		reference = &id
	} else if err := checkId("authorization_reference", *reference); err != nil {
		return nil, err
	}
	data, err := json.Marshal(token)
	if err != nil {
		return nil, err
	}
	a := &store.OcpiAuthorization{
		OrgId: req.Party.OrgId, PartyRef: req.Party.Id, ConnectionId: req.Connection.Id,
		AuthMethod: store.OcpiAuthMethodCommand, AuthorizationReference: reference, Token: data, TokenUid: token.Uid,
		EmspCountryCode: token.CountryCode, EmspPartyId: token.PartyId, StationKey: at.stationKey, LocationId: at.loc.OcpiId, ExpiresAt: expires,
	}
	if version == transport.OcppVersion16 {
		a.TokenUid = tokens.IdTag(token.Uid)
	}
	if at.evse != nil {
		a.EvseUid = &at.evse.Id
	}
	if connector != nil {
		a.ConnectorId = &connector.OcpiId
	}
	return a, nil
}

// idToken is the OCPP 2.0.1 token: an RFID card that the station knows how to compare, or
// a Central one, which it does not have to authorize again.
func idToken(token *v221.Token) ocpp201.IdTokenType {
	if token.Type == v221.TokenTypeRFID {
		return ocpp201.IdTokenType{IdToken: token.Uid, Type: ocpp201.IdTokenEnumTypeISO14443}
	}
	return ocpp201.IdTokenType{IdToken: token.Uid, Type: ocpp201.IdTokenEnumTypeCentral}
}

// place is what a command is for.
type place struct {
	loc        *store.AssetLocation
	evse       *store.AssetEvse // nil: any EVSE of the station
	stationKey string
}

// place finds the EVSE of the location that the eMSP sees. Without a uid it is the only
// EVSE of the location or, when any of a station will do, the station of all of them.
func (s *Service) place(ctx context.Context, req *Request, locationId string, evseUid *string, anyEvse bool) (*place, error) {
	if err := errors.Join(checkId("location_id", locationId), checkOptionalId("evse_uid", evseUid)); err != nil {
		return nil, err
	}
	loc, err := s.Store.LookupAssetLocationByOcpiId(ctx, req.Party.Id, locationId)
	if err != nil {
		return nil, fmt.Errorf("read a location: %w", err)
	}
	if loc == nil || loc.OrgId != req.Party.OrgId || !render.Visible(req.Connection, loc) {
		return nil, ErrUnknownLocation
	}
	evses, err := s.Store.ListAssetEvsesIncludingDeleted(ctx, loc.Id)
	if err != nil {
		return nil, fmt.Errorf("read the EVSEs of the location %s: %w", loc.Id, err)
	}
	// an EVSE without a connector is not in the location that the eMSP gets
	evses = slices.DeleteFunc(evses, func(e *store.AssetEvse) bool { return len(e.Connectors) == 0 })
	if evseUid != nil {
		i := slices.IndexFunc(evses, func(e *store.AssetEvse) bool { return strings.EqualFold(e.Id, *evseUid) })
		if i < 0 {
			return nil, ErrUnknownLocation
		}
		if !inService(evses[i]) {
			return nil, rejected("the EVSE is not in service")
		}
		return &place{loc: loc, evse: evses[i], stationKey: evses[i].StationKey}, nil
	}
	evses = slices.DeleteFunc(evses, func(e *store.AssetEvse) bool { return !inService(e) })
	switch {
	case len(evses) == 0:
		return nil, rejected("the location has no EVSE in service")
	case len(evses) == 1:
		return &place{loc: loc, evse: evses[0], stationKey: evses[0].StationKey}, nil
	case anyEvse && !slices.ContainsFunc(evses, func(e *store.AssetEvse) bool { return e.StationKey != evses[0].StationKey }):
		return &place{loc: loc, stationKey: evses[0].StationKey}, nil
	}
	return nil, rejected("evse_uid is required")
}

func inService(e *store.AssetEvse) bool {
	return e.DeletedAt == nil && e.Status == store.AssetEvseStatusActive
}

// connector is the connector with the id of the EVSE; without an id the only one, nil when
// there are more.
func (p *place) connector(id *string) (*store.AssetConnector, error) {
	if id == nil {
		if len(p.evse.Connectors) == 1 {
			return p.evse.Connectors[0], nil
		}
		return nil, nil
	}
	for _, c := range p.evse.Connectors {
		if strings.EqualFold(c.OcpiId, *id) {
			return c, nil
		}
	}
	return nil, ErrUnknownLocation
}

// station starts the job for a station that can take a command now. One that is offline
// gets none: what it did later would surprise the driver.
func (s *Service) station(ctx context.Context, stationKey string, charging bool) (*job, error) {
	if charging {
		allowed, err := stations.ChargingAllowed(ctx, s.Store, stationKey)
		if err != nil {
			return nil, fmt.Errorf("read the state of %s: %w", stationKey, err)
		}
		if !allowed {
			return nil, rejected("the charge station is not in service")
		}
	}
	connected, err := commands.StatusStoreConnectivity{Store: s.Store}.IsConnected(ctx, stationKey)
	if err != nil {
		return nil, fmt.Errorf("read the connectivity of %s: %w", stationKey, err)
	}
	if !connected {
		return nil, rejected("the charge station is offline")
	}
	details, err := s.Store.LookupChargeStationRuntimeDetails(ctx, stationKey)
	if err != nil {
		return nil, fmt.Errorf("read the OCPP version of %s: %w", stationKey, err)
	}
	if details != nil {
		if version, ok := commands.VersionFromRuntime(details.OcppVersion); ok {
			return &job{stationKey: stationKey, version: version}, nil
		}
	}
	return nil, rejected("the charge station has not started yet")
}

func decode(req *Request, into any) error {
	if json.Unmarshal(req.Body, into) != nil {
		return invalid("the body is not a %s object", req.Command)
	}
	return nil
}

func checkId(name, id string) error {
	if id == "" || utf8.RuneCountInString(id) > store.MaxOcpiObjectIdLength || strings.ContainsFunc(id, unicode.IsControl) {
		return invalid("%s must have 1 to %d printable characters", name, store.MaxOcpiObjectIdLength)
	}
	return nil
}

func checkOptionalId(name string, id *string) error {
	if id == nil {
		return nil
	}
	return checkId(name, *id)
}

func later(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}
