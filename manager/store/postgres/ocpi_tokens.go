// SPDX-License-Identifier: Apache-2.0

package postgres

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/thoughtworks/maeve-csms/manager/store"
)

// The errors of this file do not name the token: its uid identifies a driver.

func ocpiTokenFromRow(row *OcpiToken) *store.OcpiToken {
	return &store.OcpiToken{
		OrgId:              uuidString(row.OrgID),
		PartyRef:           row.PartyRef,
		ConnectionId:       uuidString(row.ConnectionID),
		CountryCode:        row.CountryCode,
		PartyId:            row.PartyID,
		Uid:                row.Uid,
		Type:               row.Type,
		ContractId:         row.ContractID,
		VisualNumber:       stringFromText(row.VisualNumber),
		Issuer:             row.Issuer,
		GroupId:            stringFromText(row.GroupID),
		Valid:              row.Valid,
		Whitelist:          row.Whitelist,
		Language:           stringFromText(row.Language),
		DefaultProfileType: stringFromText(row.DefaultProfileType),
		EnergyContract:     row.EnergyContract,
		LastUpdated:        fromPgTimestamptz(row.LastUpdated),
		CreatedAt:          fromPgTimestamptz(row.CreatedAt),
		UpdatedAt:          fromPgTimestamptz(row.UpdatedAt),
	}
}

func ocpiTokensFromRows(rows []OcpiToken) []*store.OcpiToken {
	tokens := make([]*store.OcpiToken, len(rows))
	for i := range rows {
		tokens[i] = ocpiTokenFromRow(&rows[i])
	}
	return tokens
}

func (s *Store) UpsertOcpiToken(ctx context.Context, t *store.OcpiToken) (bool, error) {
	if err := store.CheckOcpiToken(t); err != nil {
		return false, err
	}
	org, _ := pgUUID(t.OrgId)
	conn, _ := pgUUID(t.ConnectionId)
	what := "upsert ocpi token of connection " + t.ConnectionId
	row, err := s.writeQueries(ctx).UpsertOcpiToken(ctx, UpsertOcpiTokenParams{
		ConnectionID: conn, OrgID: org, PartyRef: t.PartyRef, CountryCode: t.CountryCode, PartyID: t.PartyId, Uid: t.Uid,
		Type: t.Type, ContractID: t.ContractId, VisualNumber: textFromString(t.VisualNumber), Issuer: t.Issuer,
		GroupID: textFromString(t.GroupId), Valid: t.Valid, Whitelist: t.Whitelist, Language: textFromString(t.Language),
		DefaultProfileType: textFromString(t.DefaultProfileType), EnergyContract: t.EnergyContract,
		LastUpdated: toPgTimestamptz(t.LastUpdated.UTC()),
	})
	if err != nil {
		return false, ocpiWriteError(what, err)
	}
	if !row.Connected {
		return false, fmt.Errorf("%s: the connection is closed or does not exist: %w", what, store.ErrNotFound)
	}
	return row.Applied, nil
}

func ocpiTokenOfRow(row OcpiToken, err error) (*store.OcpiToken, error) {
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return ocpiTokenFromRow(&row), nil
}

func (s *Store) GetOcpiToken(ctx context.Context, partyRef, countryCode, partyId, uid, tokenType string) (*store.OcpiToken, error) {
	t, err := ocpiTokenOfRow(s.readQueries(ctx).GetOcpiToken(ctx, GetOcpiTokenParams{
		PartyRef: partyRef, Uid: uid, CountryCode: countryCode, PartyID: partyId, Type: tokenType,
	}))
	if err != nil {
		return nil, fmt.Errorf("get ocpi token of party %s: %w", partyRef, err)
	}
	return t, nil
}

func (s *Store) LockOcpiToken(ctx context.Context, connectionId, partyRef, countryCode, partyId, uid, tokenType string) (*store.OcpiToken, error) {
	conn, err := pgUUID(connectionId)
	if err != nil {
		return nil, nil
	}
	t, err := ocpiTokenOfRow(s.writeQueries(ctx).LockOcpiToken(ctx, LockOcpiTokenParams{
		ConnectionID: conn, PartyRef: partyRef, Uid: uid, CountryCode: countryCode, PartyID: partyId, Type: tokenType,
	}))
	if err != nil {
		return nil, fmt.Errorf("lock ocpi token of party %s: %w", partyRef, err)
	}
	return t, nil
}

func (s *Store) FindOcpiTokensByUid(ctx context.Context, partyRef, uid string) ([]*store.OcpiToken, error) {
	rows, err := s.readQueries(ctx).FindOcpiTokensByUid(ctx, FindOcpiTokensByUidParams{PartyRef: partyRef, Uid: uid})
	if err != nil {
		return nil, fmt.Errorf("find ocpi tokens of party %s: %w", partyRef, err)
	}
	return ocpiTokensFromRows(rows), nil
}

func (s *Store) ListOcpiTokens(ctx context.Context, connectionId string, offset, limit int) ([]*store.OcpiToken, int64, error) {
	conn, err := pgUUID(connectionId)
	if err != nil {
		return []*store.OcpiToken{}, 0, nil
	}
	skip, err := safeIntToInt32(max(offset, 0))
	if err != nil {
		return nil, 0, fmt.Errorf("list ocpi tokens of connection %s: %w", connectionId, err)
	}
	maxRows, err := ocpiMaxRows(limit)
	if err != nil {
		return nil, 0, fmt.Errorf("list ocpi tokens of connection %s: %w", connectionId, err)
	}
	q := s.readQueries(ctx)
	rows, err := q.ListOcpiTokens(ctx, ListOcpiTokensParams{ConnectionID: conn, SkipRows: skip, MaxRows: maxRows})
	if err != nil {
		return nil, 0, fmt.Errorf("list ocpi tokens of connection %s: %w", connectionId, err)
	}
	total, err := q.CountOcpiTokens(ctx, conn)
	if err != nil {
		return nil, 0, fmt.Errorf("count ocpi tokens of connection %s: %w", connectionId, err)
	}
	return ocpiTokensFromRows(rows), total, nil
}

func (s *Store) DeleteOcpiTokens(ctx context.Context, connectionId string) (int64, error) {
	conn, err := pgUUID(connectionId)
	if err != nil {
		return 0, nil
	}
	n, err := s.writeQueries(ctx).DeleteOcpiTokens(ctx, conn)
	if err != nil {
		return 0, fmt.Errorf("delete ocpi tokens of connection %s: %w", connectionId, err)
	}
	return n, nil
}
