// SPDX-License-Identifier: Apache-2.0

package postgres

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/thoughtworks/maeve-csms/manager/store"
)

// ----- Authorizations -----

func ocpiAuthorizationFromRow(row *OcpiAuthorization) *store.OcpiAuthorization {
	a := &store.OcpiAuthorization{
		Id:                     uuidString(row.ID),
		OrgId:                  uuidString(row.OrgID),
		PartyRef:               row.PartyRef,
		ConnectionId:           uuidString(row.ConnectionID),
		AuthMethod:             store.OcpiAuthMethod(row.AuthMethod),
		AuthorizationReference: stringFromText(row.AuthorizationReference),
		Token:                  row.Token,
		TokenUid:               row.TokenUid,
		EmspCountryCode:        row.EmspCountryCode,
		EmspPartyId:            row.EmspPartyID,
		StationKey:             row.StationKey,
		LocationId:             row.LocationID,
		EvseUid:                stringFromText(row.EvseUid),
		ConnectorId:            stringFromText(row.ConnectorID),
		ExpiresAt:              fromPgTimestamptz(row.ExpiresAt),
		CreatedAt:              fromPgTimestamptz(row.CreatedAt),
	}
	if row.ConsumedBySession.Valid {
		id := uuidString(row.ConsumedBySession)
		a.ConsumedBySession = &id
	}
	return a
}

func (s *Store) CreateOcpiAuthorization(ctx context.Context, a *store.OcpiAuthorization) error {
	if err := store.CheckOcpiAuthorization(a); err != nil {
		return err
	}
	id, _ := pgUUID(a.Id)
	org, _ := pgUUID(a.OrgId)
	conn, _ := pgUUID(a.ConnectionId)
	row, err := s.writeQueries(ctx).InsertOcpiAuthorization(ctx, InsertOcpiAuthorizationParams{
		ID: id, OrgID: org, PartyRef: a.PartyRef, ConnectionID: conn, AuthMethod: string(a.AuthMethod),
		AuthorizationReference: textFromString(a.AuthorizationReference), Token: a.Token, TokenUid: a.TokenUid,
		EmspCountryCode: a.EmspCountryCode, EmspPartyID: a.EmspPartyId, StationKey: a.StationKey,
		LocationID: a.LocationId, EvseUid: textFromString(a.EvseUid), ConnectorID: textFromString(a.ConnectorId),
		ExpiresAt: toPgTimestamptz(a.ExpiresAt.UTC()),
	})
	if err != nil {
		return ocpiWriteError("create ocpi authorization "+a.Id, err)
	}
	a.CreatedAt = fromPgTimestamptz(row.CreatedAt)
	a.ConsumedBySession = nil
	return nil
}

func (s *Store) FindOcpiAuthorization(ctx context.Context, orgId, stationKey, tokenUid string, at time.Time) (*store.OcpiAuthorization, error) {
	org, err := pgUUID(orgId)
	if err != nil {
		return nil, nil
	}
	row, err := s.readQueries(ctx).FindOcpiAuthorization(ctx, FindOcpiAuthorizationParams{
		OrgID: org, StationKey: stationKey, TokenUid: tokenUid, ExpiresAt: toPgTimestamptz(at.UTC()),
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		// the token uid stays out of the message
		return nil, fmt.Errorf("find ocpi authorization at %s: %w", stationKey, err)
	}
	return ocpiAuthorizationFromRow(&row), nil
}

func (s *Store) GetOcpiAuthorization(ctx context.Context, id string) (*store.OcpiAuthorization, error) {
	pgId, err := pgUUID(id)
	if err != nil {
		return nil, nil
	}
	row, err := s.readQueries(ctx).GetOcpiAuthorization(ctx, pgId)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get ocpi authorization %s: %w", id, err)
	}
	return ocpiAuthorizationFromRow(&row), nil
}

func (s *Store) EndOcpiAuthorization(ctx context.Context, id string, at time.Time) error {
	pgId, err := pgUUID(id)
	if err != nil {
		return nil
	}
	if err := s.writeQueries(ctx).EndOcpiAuthorization(ctx, EndOcpiAuthorizationParams{ID: pgId, At: toPgTimestamptz(at.UTC())}); err != nil {
		return fmt.Errorf("end ocpi authorization %s: %w", id, err)
	}
	return nil
}

func (s *Store) PurgeOcpiAuthorizations(ctx context.Context, createdBefore time.Time) (int64, error) {
	n, err := s.writeQueries(ctx).PurgeOcpiAuthorizations(ctx, toPgTimestamptz(createdBefore.UTC()))
	if err != nil {
		return 0, fmt.Errorf("purge ocpi authorizations: %w", err)
	}
	return n, nil
}

// ----- Sessions -----

func ocpiSessionFromRow(row *OcpiSession) *store.OcpiSessionRecord {
	s := &store.OcpiSessionRecord{
		Id:              uuidString(row.ID),
		OrgId:           uuidString(row.OrgID),
		PartyRef:        row.PartyRef,
		ConnectionId:    uuidString(row.ConnectionID),
		EmspCountryCode: row.EmspCountryCode,
		EmspPartyId:     row.EmspPartyID,
		StationKey:      row.StationKey,
		TransactionId:   row.TransactionID,
		Status:          row.Status,
		Data:            row.Data,
		LastUpdated:     fromPgTimestamptz(row.LastUpdated),
		LastPushedAt:    fromNullTimestamptz(row.LastPushedAt),
		CreatedAt:       fromPgTimestamptz(row.CreatedAt),
	}
	if row.AuthorizationID.Valid {
		id := uuidString(row.AuthorizationID)
		s.AuthorizationId = &id
	}
	return s
}

// nullUUIDOf gives NULL for nil and for a string that is not a UUID.
func nullUUIDOf(id *string) pgtype.UUID {
	if id == nil {
		return pgtype.UUID{}
	}
	u, err := pgUUID(*id)
	if err != nil {
		return pgtype.UUID{}
	}
	return u
}

func (s *Store) UpsertOcpiSession(ctx context.Context, rec *store.OcpiSessionRecord) error {
	if err := store.CheckOcpiSessionRecord(rec); err != nil {
		return err
	}
	id, _ := pgUUID(rec.Id)
	org, _ := pgUUID(rec.OrgId)
	conn, _ := pgUUID(rec.ConnectionId)
	authorization := nullUUIDOf(rec.AuthorizationId)

	tx, err := s.begin(ctx)
	if err != nil {
		return fmt.Errorf("upsert ocpi session %s: begin transaction: %w", rec.Id, err)
	}
	defer rollback(ctx, tx)
	q := New(tx)
	if authorization.Valid {
		consumer, err := q.ConsumeOcpiAuthorization(ctx, ConsumeOcpiAuthorizationParams{ID: authorization, SessionID: id, OrgID: org})
		if errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("upsert ocpi session %s: authorization %s: %w", rec.Id, *rec.AuthorizationId, store.ErrNotFound)
		}
		if err != nil {
			return fmt.Errorf("upsert ocpi session %s: consume authorization: %w", rec.Id, err)
		}
		if consumer != id {
			return fmt.Errorf("upsert ocpi session %s: authorization %s is consumed by session %s: %w",
				rec.Id, *rec.AuthorizationId, uuidString(consumer), store.ErrAlreadyExists)
		}
	}
	row, err := q.UpsertOcpiSession(ctx, UpsertOcpiSessionParams{
		ID: id, OrgID: org, PartyRef: rec.PartyRef, ConnectionID: conn, EmspCountryCode: rec.EmspCountryCode,
		EmspPartyID: rec.EmspPartyId, StationKey: rec.StationKey, TransactionID: rec.TransactionId,
		AuthorizationID: authorization, Status: rec.Status, Data: rec.Data,
		LastUpdated: toPgTimestamptz(rec.LastUpdated.UTC()), LastPushedAt: toNullTimestamptz(rec.LastPushedAt),
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("upsert ocpi session %s: it ended: %w", rec.Id, store.ErrInvalidState)
	}
	if err != nil {
		return ocpiWriteError("upsert ocpi session "+rec.Id, err)
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("upsert ocpi session %s: commit: %w", rec.Id, err)
	}
	rec.CreatedAt = fromPgTimestamptz(row.CreatedAt)
	return nil
}

func (s *Store) GetOcpiSession(ctx context.Context, id string) (*store.OcpiSessionRecord, error) {
	pgId, err := pgUUID(id)
	if err != nil {
		return nil, nil
	}
	row, err := s.readQueries(ctx).GetOcpiSession(ctx, pgId)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get ocpi session %s: %w", id, err)
	}
	return ocpiSessionFromRow(&row), nil
}

func (s *Store) LookupOcpiSessionByTransaction(ctx context.Context, stationKey, transactionId string) (*store.OcpiSessionRecord, error) {
	row, err := s.readQueries(ctx).LookupOcpiSessionByTransaction(ctx, LookupOcpiSessionByTransactionParams{
		StationKey: stationKey, TransactionID: transactionId,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("lookup ocpi session of transaction %s at %s: %w", transactionId, stationKey, err)
	}
	return ocpiSessionFromRow(&row), nil
}

// ocpiObjectQuery holds the parameters of a filter of sessions or CDRs.
type ocpiObjectQuery struct {
	emspCodes  []string
	connection pgtype.UUID
	from, to   pgtype.Timestamptz
	skip       int32
	maxRows    pgtype.Int4
}

// ocpiEmspCodes gives the country code and party id of each eMSP as one string: the
// statements compare them with the two columns put together.
func ocpiEmspCodes(parties []store.OcpiPartyCode) []string {
	codes := make([]string, len(parties))
	for i, p := range parties {
		codes[i] = p.CountryCode + p.PartyId
	}
	return codes
}

func ocpiMaxRows(limit int) (pgtype.Int4, error) {
	if limit <= 0 {
		return pgtype.Int4{}, nil
	}
	n, err := safeIntToInt32(limit)
	if err != nil {
		return pgtype.Int4{}, err
	}
	return pgtype.Int4{Int32: n, Valid: true}, nil
}

func ocpiObjectQueryOf(f store.OcpiObjectFilter, offset, limit int) (ocpiObjectQuery, error) {
	skip, err := safeIntToInt32(max(offset, 0))
	if err != nil {
		return ocpiObjectQuery{}, err
	}
	maxRows, err := ocpiMaxRows(limit)
	if err != nil {
		return ocpiObjectQuery{}, err
	}
	return ocpiObjectQuery{
		emspCodes: ocpiEmspCodes(f.EmspParties), connection: nullUUIDOf(f.ConnectionId),
		from: toNullTimestamptz(f.UpdatedFrom), to: toNullTimestamptz(f.UpdatedTo), skip: skip, maxRows: maxRows,
	}, nil
}

func (s *Store) ListOcpiSessions(ctx context.Context, f store.OcpiObjectFilter, offset, limit int) ([]*store.OcpiSessionRecord, int64, error) {
	p, err := ocpiObjectQueryOf(f, offset, limit)
	if err != nil {
		return nil, 0, fmt.Errorf("list ocpi sessions of %s: %w", f.PartyRef, err)
	}
	if f.ConnectionId != nil && !p.connection.Valid {
		return []*store.OcpiSessionRecord{}, 0, nil
	}
	q := s.readQueries(ctx)
	rows, err := q.ListOcpiSessions(ctx, ListOcpiSessionsParams{
		PartyRef: f.PartyRef, EmspCodes: p.emspCodes, ConnectionID: p.connection, UpdatedFrom: p.from, UpdatedTo: p.to,
		SkipRows: p.skip, MaxRows: p.maxRows,
	})
	if err != nil {
		return nil, 0, fmt.Errorf("list ocpi sessions of %s: %w", f.PartyRef, err)
	}
	total, err := q.CountOcpiSessions(ctx, CountOcpiSessionsParams{
		PartyRef: f.PartyRef, EmspCodes: p.emspCodes, ConnectionID: p.connection, UpdatedFrom: p.from, UpdatedTo: p.to,
	})
	if err != nil {
		return nil, 0, fmt.Errorf("count ocpi sessions of %s: %w", f.PartyRef, err)
	}
	out := make([]*store.OcpiSessionRecord, len(rows))
	for i := range rows {
		out[i] = ocpiSessionFromRow(&rows[i])
	}
	return out, total, nil
}

func (s *Store) MarkOcpiSessionPushed(ctx context.Context, id string, at time.Time) error {
	pgId, err := pgUUID(id)
	if err != nil {
		return fmt.Errorf("mark ocpi session %s pushed: %w", id, store.ErrNotFound)
	}
	n, err := s.writeQueries(ctx).MarkOcpiSessionPushed(ctx, MarkOcpiSessionPushedParams{ID: pgId, LastPushedAt: toPgTimestamptz(at.UTC())})
	if err != nil {
		return fmt.Errorf("mark ocpi session %s pushed: %w", id, err)
	}
	if n == 0 {
		return fmt.Errorf("mark ocpi session %s pushed: %w", id, store.ErrNotFound)
	}
	return nil
}

// ----- CDRs -----

func ocpiCdrFromRow(row *OcpiCdr) *store.OcpiCdrRecord {
	c := &store.OcpiCdrRecord{
		Id:              row.ID,
		OrgId:           uuidString(row.OrgID),
		PartyRef:        row.PartyRef,
		ConnectionId:    uuidString(row.ConnectionID),
		EmspCountryCode: row.EmspCountryCode,
		EmspPartyId:     row.EmspPartyID,
		Credit:          row.Credit,
		Data:            row.Data,
		LastUpdated:     fromPgTimestamptz(row.LastUpdated),
		DeliveredAt:     fromNullTimestamptz(row.DeliveredAt),
		PeerLocationUrl: stringFromText(row.PeerLocationUrl),
		CreatedAt:       fromPgTimestamptz(row.CreatedAt),
	}
	if row.SessionID.Valid {
		id := uuidString(row.SessionID)
		c.SessionId = &id
	}
	return c
}

func ocpiCdrsFromRows(rows []OcpiCdr) []*store.OcpiCdrRecord {
	out := make([]*store.OcpiCdrRecord, len(rows))
	for i := range rows {
		out[i] = ocpiCdrFromRow(&rows[i])
	}
	return out
}

func (s *Store) CreateOcpiCdr(ctx context.Context, c *store.OcpiCdrRecord) error {
	if err := store.CheckOcpiCdrRecord(c); err != nil {
		return err
	}
	org, _ := pgUUID(c.OrgId)
	conn, _ := pgUUID(c.ConnectionId)
	err := s.writeQueries(ctx).InsertOcpiCdr(ctx, InsertOcpiCdrParams{
		ID: c.Id, OrgID: org, PartyRef: c.PartyRef, ConnectionID: conn, EmspCountryCode: c.EmspCountryCode,
		EmspPartyID: c.EmspPartyId, SessionID: nullUUIDOf(c.SessionId), Credit: c.Credit, Data: c.Data,
		LastUpdated: toPgTimestamptz(c.LastUpdated.UTC()), DeliveredAt: toNullTimestamptz(c.DeliveredAt),
		PeerLocationUrl: textFromString(c.PeerLocationUrl),
	})
	if err != nil {
		return ocpiWriteError("create ocpi cdr "+c.Id, err)
	}
	return nil
}

func (s *Store) GetOcpiCdr(ctx context.Context, id string) (*store.OcpiCdrRecord, error) {
	row, err := s.readQueries(ctx).GetOcpiCdr(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get ocpi cdr %s: %w", id, err)
	}
	return ocpiCdrFromRow(&row), nil
}

func (s *Store) ListOcpiCdrs(ctx context.Context, f store.OcpiObjectFilter, offset, limit int) ([]*store.OcpiCdrRecord, int64, error) {
	p, err := ocpiObjectQueryOf(f, offset, limit)
	if err != nil {
		return nil, 0, fmt.Errorf("list ocpi cdrs of %s: %w", f.PartyRef, err)
	}
	if f.ConnectionId != nil && !p.connection.Valid {
		return []*store.OcpiCdrRecord{}, 0, nil
	}
	q := s.readQueries(ctx)
	rows, err := q.ListOcpiCdrs(ctx, ListOcpiCdrsParams{
		PartyRef: f.PartyRef, EmspCodes: p.emspCodes, ConnectionID: p.connection, UpdatedFrom: p.from, UpdatedTo: p.to,
		SkipRows: p.skip, MaxRows: p.maxRows,
	})
	if err != nil {
		return nil, 0, fmt.Errorf("list ocpi cdrs of %s: %w", f.PartyRef, err)
	}
	total, err := q.CountOcpiCdrs(ctx, CountOcpiCdrsParams{
		PartyRef: f.PartyRef, EmspCodes: p.emspCodes, ConnectionID: p.connection, UpdatedFrom: p.from, UpdatedTo: p.to,
	})
	if err != nil {
		return nil, 0, fmt.Errorf("count ocpi cdrs of %s: %w", f.PartyRef, err)
	}
	return ocpiCdrsFromRows(rows), total, nil
}

func (s *Store) ListUndeliveredOcpiCdrs(ctx context.Context, partyRef string, emsp []store.OcpiPartyCode, limit int) ([]*store.OcpiCdrRecord, error) {
	maxRows, err := ocpiMaxRows(limit)
	if err != nil {
		return nil, fmt.Errorf("list undelivered ocpi cdrs of %s: %w", partyRef, err)
	}
	rows, err := s.readQueries(ctx).ListUndeliveredOcpiCdrs(ctx, ListUndeliveredOcpiCdrsParams{
		PartyRef: partyRef, EmspCodes: ocpiEmspCodes(emsp), MaxRows: maxRows,
	})
	if err != nil {
		return nil, fmt.Errorf("list undelivered ocpi cdrs of %s: %w", partyRef, err)
	}
	return ocpiCdrsFromRows(rows), nil
}

func (s *Store) MarkOcpiCdrDelivered(ctx context.Context, id, connectionId string, at time.Time, peerLocationUrl *string) error {
	conn, err := pgUUID(connectionId)
	if err != nil {
		return fmt.Errorf("mark ocpi cdr %s delivered: connection %s: %w", id, connectionId, store.ErrNotFound)
	}
	n, err := s.writeQueries(ctx).MarkOcpiCdrDelivered(ctx, MarkOcpiCdrDeliveredParams{
		ID: id, DeliveredAt: toPgTimestamptz(at.UTC()), ConnectionID: conn, PeerLocationUrl: textFromString(peerLocationUrl),
	})
	if err != nil {
		return ocpiWriteError("mark ocpi cdr "+id+" delivered", err)
	}
	if n == 0 {
		return fmt.Errorf("mark ocpi cdr %s delivered: %w", id, store.ErrNotFound)
	}
	return nil
}
