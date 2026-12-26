// SPDX-License-Identifier: Apache-2.0

package commands

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"golang.org/x/exp/slog"

	"github.com/thoughtworks/maeve-csms/manager/commands"
	"github.com/thoughtworks/maeve-csms/manager/ocpi/v221"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/transport"
)

// sweepBatch is the most commands that one sweep gives a result.
const sweepBatch = 500

var (
	_ commands.CompletionHook = (*Service)(nil)
	_ commands.Sweeper        = (*Service)(nil)
)

// results are the results of the statuses that the stations answer (OCPP 1.6 and 2.0.1).
var results = map[v221.CommandType]map[string]v221.CommandResultType{
	v221.CommandTypeStartSession: {"Accepted": v221.CommandResultAccepted, "Rejected": v221.CommandResultRejected},
	v221.CommandTypeStopSession:  {"Accepted": v221.CommandResultAccepted, "Rejected": v221.CommandResultRejected},
	v221.CommandTypeUnlockConnector: {
		"Unlocked": v221.CommandResultAccepted, "UnlockFailed": v221.CommandResultFailed, "NotSupported": v221.CommandResultNotSupported,
		"OngoingAuthorizedTransaction": v221.CommandResultRejected, "UnknownConnector": v221.CommandResultRejected,
	},
	v221.CommandTypeReserveNow: {
		"Accepted": v221.CommandResultAccepted, "Rejected": v221.CommandResultRejected, "Occupied": v221.CommandResultEvseOccupied,
		"Faulted": v221.CommandResultEvseInoperative, "Unavailable": v221.CommandResultEvseInoperative,
	},
	v221.CommandTypeCancelReservation: {"Accepted": v221.CommandResultAccepted, "Rejected": v221.CommandResultUnknownReservation},
}

// resultOf is the result of the command for what became of it in the queue. One that is
// not in the queue never got there, and one without an end is out of time. What a station
// says in a CallError is not for the eMSP.
func resultOf(command v221.CommandType, cmd *store.Command) v221.CommandResultType {
	switch {
	case cmd == nil:
		return v221.CommandResultFailed
	case !cmd.Status.IsTerminal() || cmd.Status == store.CommandStatusTimeout:
		return v221.CommandResultTimeout
	case cmd.Status == store.CommandStatusFailed && cmd.ErrorCode != nil &&
		(*cmd.ErrorCode == string(transport.ErrorNotSupported) || *cmd.ErrorCode == string(transport.ErrorNotImplemented)):
		return v221.CommandResultNotSupported
	case cmd.Status == store.CommandStatusAccepted || cmd.Status == store.CommandStatusRejected:
		var answer struct {
			Status string `json:"status"`
		}
		if json.Unmarshal(cmd.Result, &answer) == nil {
			if result, ok := results[command][answer.Status]; ok {
				return result
			}
		}
	}
	return v221.CommandResultFailed
}

// AfterCompletion gives a command of an eMSP its result. It is told again when a station
// answers after the timeout: the eMSP keeps the first result, and the authorization of a
// start that the station refuses ends all the same. The sweep repairs what fails here.
func (s *Service) AfterCompletion(ctx context.Context, cmd *store.Command) {
	if cmd.Actor == nil || !strings.HasPrefix(*cmd.Actor, actorPrefix) {
		return
	}
	if err := s.finish(ctx, cmd.Id, cmd); err != nil {
		slog.Warn("ocpi commands: store the result of a command", "command_id", cmd.Id, "station_key", cmd.StationKey, "err", err)
	}
}

// Sweep gives the commands without a result after their deadline one: what became of them
// in the queue, or TIMEOUT. It runs in the sweep job of the queue, on every replica.
func (s *Service) Sweep(ctx context.Context) error {
	overdue, err := s.Store.ListOverdueOcpiCommands(ctx, s.Clock.Now(), sweepBatch)
	if err != nil {
		return fmt.Errorf("list the overdue OCPI commands: %w", err)
	}
	var errs []error
	for _, command := range overdue {
		if err := s.expire(ctx, command.Id); err != nil {
			errs = append(errs, fmt.Errorf("give the overdue OCPI command %s a result: %w", command.Id, err))
		}
	}
	return errors.Join(errs...)
}

func (s *Service) expire(ctx context.Context, id string) error {
	var cmd *store.Command
	// in a transaction, so that it reads the primary: a replica may not have the answer yet
	err := s.Store.RunInTx(ctx, func(ctx context.Context) (err error) {
		cmd, err = s.Store.GetCommand(ctx, id)
		return err
	})
	if err != nil {
		return err
	}
	if err := s.finish(ctx, id, cmd); err != nil {
		return err
	}
	if cmd != nil && cmd.Status == store.CommandStatusQueued {
		if _, err := s.Queue.Cancel(ctx, id); err != nil && !errors.Is(err, commands.ErrNotCancellable) {
			return fmt.Errorf("take it out of the queue: %w", err)
		}
	}
	return nil
}

// finish stores the result of a command that has none yet and puts its callback in the
// push queue, and ends the authorizations that the command leaves without a use.
func (s *Service) finish(ctx context.Context, id string, cmd *store.Command) error {
	var command *store.OcpiCommand
	var result v221.CommandResultType
	var set bool
	err := s.Store.RunInTx(ctx, func(ctx context.Context) (err error) {
		if command, err = s.Store.GetOcpiCommand(ctx, id); err != nil || command == nil {
			return err
		}
		now := s.Clock.Now()
		result = resultOf(v221.CommandType(command.Command), cmd)
		if set, err = s.Store.SetOcpiCommandResult(ctx, id, string(result), nil, now); err != nil {
			return err
		}
		if set {
			if err := s.Store.EnqueueOcpiPush(ctx, &store.OcpiPushItem{
				ConnectionId: command.ConnectionId, Module: string(v221.ModuleCommands), ObjectKey: id, Operation: store.OcpiPushPost,
				ToCountryCode: &command.EmspCountryCode, ToPartyId: &command.EmspPartyId, NextAttemptAt: now, CreatedAt: now,
			}); err != nil {
				return err
			}
		}
		return s.endAuthorizations(ctx, command, result, now)
	})
	if err == nil && set {
		slog.Info("ocpi commands: a command has its result", "command", command.Command, "command_id", id,
			"connection_id", command.ConnectionId, "station_key", command.StationKey, "result", result)
	}
	return err
}

// endAuthorizations ends the authorization of a start or a reservation that the station
// did not take (after a timeout it may have), of a reservation that another one replaced,
// and of one that was cancelled. A session that took one keeps it.
func (s *Service) endAuthorizations(ctx context.Context, command *store.OcpiCommand, result v221.CommandResultType, now time.Time) error {
	made := v221.CommandType(command.Command)
	accepted := result == v221.CommandResultAccepted
	if (made == v221.CommandTypeStartSession || made == v221.CommandTypeReserveNow) && !accepted && result != v221.CommandResultTimeout {
		return s.Store.EndOcpiAuthorization(ctx, command.Id, now)
	}
	if command.OcppReservationId == nil || !accepted {
		return nil
	}
	reservations, err := s.Store.ListOcpiReserveCommands(ctx, command.OrgId, *command.OcppReservationId)
	if err != nil {
		return err
	}
	for _, r := range reservations {
		// one that was made after this command is not what it replaced or cancelled
		if r.Id == command.Id || r.CreatedAt.After(command.CreatedAt) {
			continue
		}
		if err := s.Store.EndOcpiAuthorization(ctx, r.Id, now); err != nil {
			return err
		}
	}
	return nil
}
