// SPDX-License-Identifier: Apache-2.0

package postgres

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/thoughtworks/maeve-csms/manager/store"
)

// ----- Commands -----

func ocpiCommandFromRow(row *OcpiCommand) *store.OcpiCommand {
	return &store.OcpiCommand{
		Id:                uuidString(row.ID),
		OrgId:             uuidString(row.OrgID),
		PartyRef:          row.PartyRef,
		ConnectionId:      uuidString(row.ConnectionID),
		EmspCountryCode:   row.EmspCountryCode,
		EmspPartyId:       row.EmspPartyID,
		Command:           row.Command,
		ResponseUrl:       row.ResponseUrl,
		StationKey:        row.StationKey,
		OcppReservationId: fromNullInt32(row.OcppReservationID),
		DeadlineAt:        fromPgTimestamptz(row.DeadlineAt),
		Result:            stringFromText(row.Result),
		ResultMessage:     stringFromText(row.ResultMessage),
		DeliveredAt:       fromNullTimestamptz(row.DeliveredAt),
		CreatedAt:         fromPgTimestamptz(row.CreatedAt),
		UpdatedAt:         fromPgTimestamptz(row.UpdatedAt),
	}
}

func ocpiCommandsFromRows(rows []OcpiCommand) []*store.OcpiCommand {
	out := make([]*store.OcpiCommand, len(rows))
	for i := range rows {
		out[i] = ocpiCommandFromRow(&rows[i])
	}
	return out
}

func (s *Store) CreateOcpiCommand(ctx context.Context, c *store.OcpiCommand) error {
	if err := store.CheckOcpiCommand(c); err != nil {
		return err
	}
	id, _ := pgUUID(c.Id)
	org, _ := pgUUID(c.OrgId)
	conn, _ := pgUUID(c.ConnectionId)
	row, err := s.writeQueries(ctx).InsertOcpiCommand(ctx, InsertOcpiCommandParams{
		ID: id, OrgID: org, PartyRef: c.PartyRef, ConnectionID: conn, EmspCountryCode: c.EmspCountryCode,
		EmspPartyID: c.EmspPartyId, Command: c.Command, ResponseUrl: c.ResponseUrl, StationKey: c.StationKey,
		OcppReservationID: toNullInt32(c.OcppReservationId), DeadlineAt: toPgTimestamptz(c.DeadlineAt.UTC()),
	})
	if err != nil {
		return ocpiWriteError("create ocpi command "+c.Id, err)
	}
	c.Result, c.ResultMessage, c.DeliveredAt = nil, nil, nil
	c.CreatedAt, c.UpdatedAt = fromPgTimestamptz(row.CreatedAt), fromPgTimestamptz(row.UpdatedAt)
	return nil
}

func (s *Store) GetOcpiCommand(ctx context.Context, id string) (*store.OcpiCommand, error) {
	pgId, err := pgUUID(id)
	if err != nil {
		return nil, nil
	}
	row, err := s.readQueries(ctx).GetOcpiCommand(ctx, pgId)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get ocpi command %s: %w", id, err)
	}
	return ocpiCommandFromRow(&row), nil
}

func (s *Store) SetOcpiCommandResult(ctx context.Context, id, result string, message *string, at time.Time) (bool, error) {
	if err := store.CheckOcpiCommandResult(id, result); err != nil {
		return false, err
	}
	pgId, err := pgUUID(id)
	if err != nil {
		return false, nil
	}
	n, err := s.writeQueries(ctx).SetOcpiCommandResult(ctx, SetOcpiCommandResultParams{
		ID: pgId, Result: textFromString(&result), ResultMessage: textFromString(message), UpdatedAt: toPgTimestamptz(at.UTC()),
	})
	if err != nil {
		return false, fmt.Errorf("set the result of ocpi command %s: %w", id, err)
	}
	return n > 0, nil
}

func (s *Store) MarkOcpiCommandDelivered(ctx context.Context, id string, at time.Time) error {
	pgId, err := pgUUID(id)
	if err != nil {
		return fmt.Errorf("mark ocpi command %s delivered: %w", id, store.ErrNotFound)
	}
	n, err := s.writeQueries(ctx).MarkOcpiCommandDelivered(ctx, MarkOcpiCommandDeliveredParams{ID: pgId, DeliveredAt: toPgTimestamptz(at.UTC())})
	if err != nil {
		return fmt.Errorf("mark ocpi command %s delivered: %w", id, err)
	}
	if n == 0 {
		return fmt.Errorf("mark ocpi command %s delivered: %w", id, store.ErrNotFound)
	}
	return nil
}

func (s *Store) ListOverdueOcpiCommands(ctx context.Context, now time.Time, limit int) ([]*store.OcpiCommand, error) {
	maxRows, err := safeIntToInt32(max(limit, 0))
	if err != nil {
		return nil, fmt.Errorf("list overdue ocpi commands: %w", err)
	}
	rows, err := s.readQueries(ctx).ListOverdueOcpiCommands(ctx, ListOverdueOcpiCommandsParams{
		DeadlineAt: toPgTimestamptz(now.UTC()), Limit: maxRows,
	})
	if err != nil {
		return nil, fmt.Errorf("list overdue ocpi commands: %w", err)
	}
	return ocpiCommandsFromRows(rows), nil
}

func (s *Store) ListOcpiReserveCommands(ctx context.Context, orgId string, ocppReservationId int) ([]*store.OcpiCommand, error) {
	org, err := pgUUID(orgId)
	if err != nil {
		return []*store.OcpiCommand{}, nil
	}
	reservation, err := safeIntToInt32(ocppReservationId)
	if err != nil {
		return nil, fmt.Errorf("list the ocpi commands of reservation %d: %w", ocppReservationId, err)
	}
	rows, err := s.readQueries(ctx).ListOcpiReserveCommands(ctx, ListOcpiReserveCommandsParams{OrgID: org, OcppReservationID: reservation})
	if err != nil {
		return nil, fmt.Errorf("list the ocpi commands of reservation %d: %w", ocppReservationId, err)
	}
	return ocpiCommandsFromRows(rows), nil
}

func (s *Store) PurgeOcpiCommands(ctx context.Context, before time.Time) (int64, error) {
	q, at := s.writeQueries(ctx), toPgTimestamptz(before.UTC())
	commands, err := q.PurgeOcpiCommands(ctx, at)
	if err != nil {
		return 0, fmt.Errorf("purge ocpi commands: %w", err)
	}
	reservations, err := q.PurgeOcpiReservations(ctx, at)
	if err != nil {
		return commands, fmt.Errorf("purge ocpi reservations: %w", err)
	}
	return commands + reservations, nil
}

// ----- Reservations -----

func (s *Store) NextOcppReservationId(ctx context.Context) (int, error) {
	// the ids that are taken are few: those that a caller of the API chose in this range
	for range 100 {
		row, err := s.writeQueries(ctx).NextOcppReservationId(ctx)
		if err != nil {
			return 0, fmt.Errorf("next ocpp reservation id: %w", err)
		}
		if !row.Taken {
			return int(row.ID), nil
		}
	}
	return 0, errors.New("next ocpp reservation id: 100 ids in a row are taken")
}

func (s *Store) GetOcpiReservation(ctx context.Context, partyRef, emspCountryCode, emspPartyId, reservationId string) (*store.OcpiReservation, error) {
	row, err := s.readQueries(ctx).GetOcpiReservation(ctx, GetOcpiReservationParams{
		PartyRef: partyRef, EmspCountryCode: emspCountryCode, EmspPartyID: emspPartyId, ReservationID: reservationId,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get ocpi reservation %s of party %s: %w", reservationId, partyRef, err)
	}
	return &store.OcpiReservation{
		OrgId:             uuidString(row.OrgID),
		PartyRef:          row.PartyRef,
		ConnectionId:      uuidString(row.ConnectionID),
		EmspCountryCode:   row.EmspCountryCode,
		EmspPartyId:       row.EmspPartyID,
		ReservationId:     row.ReservationID,
		OcppReservationId: int(row.OcppReservationID),
		StationKey:        row.StationKey,
		EvseUid:           stringFromText(row.EvseUid),
		ExpiryDate:        fromPgTimestamptz(row.ExpiryDate),
		CreatedAt:         fromPgTimestamptz(row.CreatedAt),
		UpdatedAt:         fromPgTimestamptz(row.UpdatedAt),
	}, nil
}

func (s *Store) SaveOcpiReservation(ctx context.Context, r *store.OcpiReservation) error {
	if err := store.CheckOcpiReservation(r); err != nil {
		return err
	}
	org, _ := pgUUID(r.OrgId)
	conn, _ := pgUUID(r.ConnectionId)
	q, what := s.writeQueries(ctx), "save ocpi reservation "+r.ReservationId
	insert := InsertOcpiReservationParams{
		OcppReservationID: int32(r.OcppReservationId), OrgID: org, PartyRef: r.PartyRef, ConnectionID: conn,
		EmspCountryCode: r.EmspCountryCode, EmspPartyID: r.EmspPartyId, ReservationID: r.ReservationId,
		StationKey: r.StationKey, EvseUid: textFromString(r.EvseUid), ExpiryDate: toPgTimestamptz(r.ExpiryDate.UTC()),
	}
	var row InsertOcpiReservationRow
	var err error
	if r.UpdatedAt.IsZero() {
		row, err = q.InsertOcpiReservation(ctx, insert)
	} else {
		var updated UpdateOcpiReservationRow
		updated, err = q.UpdateOcpiReservation(ctx, UpdateOcpiReservationParams{
			OcppReservationID: insert.OcppReservationID, OrgID: org, ConnectionID: conn, ReservationID: r.ReservationId,
			StationKey: r.StationKey, EvseUid: insert.EvseUid, ExpiryDate: insert.ExpiryDate, PartyRef: r.PartyRef,
			EmspCountryCode: r.EmspCountryCode, EmspPartyID: r.EmspPartyId, ReadUpdatedAt: toPgTimestamptz(r.UpdatedAt.UTC()),
		})
		row = InsertOcpiReservationRow(updated)
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("%s: %w", what, store.ErrVersionConflict)
	}
	if err != nil {
		return ocpiWriteError(what, err)
	}
	r.CreatedAt, r.UpdatedAt = fromPgTimestamptz(row.CreatedAt), fromPgTimestamptz(row.UpdatedAt)
	return nil
}
