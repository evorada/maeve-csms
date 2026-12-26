// SPDX-License-Identifier: Apache-2.0

package postgres

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/thoughtworks/maeve-csms/manager/store"
)

// The constraints whose violations the multi-party OCPI store maps to errors of the store.
const (
	ocpiPartyCodeUnique   = "ocpi_tenant_parties_code_unique"
	ocpiPushPendingUnique = "ocpi_push_queue_pending_key"
)

// ocpiPartyCodeLockClass is the first key of the advisory lock that a sync of parties
// holds on each code it writes until its transaction ends (the second key is a hash of
// the code). The number has no meaning; it only has to differ from the first key of other
// two-key advisory locks in the database.
const ocpiPartyCodeLockClass int32 = 1868787811

// ocpiWriteError maps a unique violation to ErrAlreadyExists and a reference to a row that
// does not exist to ErrNotFound. Token values never get into the message: the statements
// carry them as parameters only.
func ocpiWriteError(what string, err error) error {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		switch pgErr.Code {
		case uniqueViolationCode:
			return fmt.Errorf("%s: %s: %w", what, pgErr.ConstraintName, store.ErrAlreadyExists)
		case foreignKeyViolationCode:
			return fmt.Errorf("%s: %s: %w", what, pgErr.ConstraintName, store.ErrNotFound)
		}
	}
	return fmt.Errorf("%s: %w", what, err)
}

// nonNilStrings gives an empty array for nil: a NULL array matches nothing in the statements.
func nonNilStrings(values []string) []string {
	if values == nil {
		return []string{}
	}
	return values
}

// ----- Parties -----

func ocpiTenantPartyFromRow(row *OcpiTenantParty) *store.OcpiTenantParty {
	return &store.OcpiTenantParty{
		Id:          row.ID,
		OrgId:       uuidString(row.OrgID),
		CountryCode: row.CountryCode,
		PartyId:     row.PartyID,
		Internal:    row.Internal,
		BusinessDetails: store.OcpiBusinessDetails{
			Name: row.Name, Website: stringFromText(row.Website), LogoUrl: stringFromText(row.LogoUrl),
		},
		Status:    store.OcpiTenantPartyStatus(row.Status),
		CreatedAt: fromPgTimestamptz(row.CreatedAt),
		UpdatedAt: fromPgTimestamptz(row.UpdatedAt),
	}
}

func (s *Store) SyncOcpiTenantParties(ctx context.Context, orgId string, parties []*store.OcpiTenantParty) error {
	org, err := pgUUID(orgId)
	if err != nil {
		return fmt.Errorf("sync ocpi parties: invalid org id %q: %w", orgId, err)
	}
	ids := make([]string, len(parties))
	codes := make([]string, 0, len(parties))
	for i, p := range parties {
		if err := store.CheckOcpiTenantParty(p); err != nil {
			return fmt.Errorf("sync ocpi parties of %s: %w", orgId, err)
		}
		if p.OrgId != "" {
			if other, err := pgUUID(p.OrgId); err != nil || other != org {
				return fmt.Errorf("sync ocpi parties of %s: the party %s names the org %s", orgId, p.Id, p.OrgId)
			}
		}
		ids[i] = p.Id
		codes = append(codes, p.Code())
	}
	// locked in one order, so that two syncs that write the same codes never wait for
	// each other in a circle
	slices.Sort(codes)
	codes = slices.Compact(codes)

	tx, err := s.begin(ctx)
	if err != nil {
		return fmt.Errorf("sync ocpi parties of %s: begin transaction: %w", orgId, err)
	}
	defer rollback(ctx, tx)
	q := New(tx)
	for _, code := range codes {
		if err := q.LockOcpiTenantPartyCode(ctx, LockOcpiTenantPartyCodeParams{LockClass: ocpiPartyCodeLockClass, Code: code}); err != nil {
			return fmt.Errorf("sync ocpi parties of %s: lock the code %s: %w", orgId, code, err)
		}
	}
	// first, so that a listed party can take the code of a party that is not listed any more
	if err := q.RetireOcpiTenantPartiesNotIn(ctx, RetireOcpiTenantPartiesNotInParams{OrgID: org, Ids: ids}); err != nil {
		return fmt.Errorf("sync ocpi parties of %s: retire: %w", orgId, err)
	}
	for _, p := range parties {
		taken := &store.OcpiPartyCodeTakenError{PartyId: p.Id, Code: p.Code()}
		otherOrg, err := q.OcpiTenantPartyCodeOfOtherOrg(ctx, OcpiTenantPartyCodeOfOtherOrgParams{
			CountryCode: p.CountryCode, PartyID: p.PartyId, OrgID: org,
		})
		switch {
		case err != nil:
			return fmt.Errorf("sync ocpi parties of %s: party %s: look for the code in other orgs: %w", orgId, p.Id, err)
		case otherOrg:
			return fmt.Errorf("sync ocpi parties of %s: %w", orgId, taken)
		}
		_, err = q.UpsertOcpiTenantParty(ctx, UpsertOcpiTenantPartyParams{
			ID: p.Id, OrgID: org, CountryCode: p.CountryCode, PartyID: p.PartyId, Internal: p.Internal,
			Name: p.BusinessDetails.Name, Website: textFromString(p.BusinessDetails.Website),
			LogoUrl: textFromString(p.BusinessDetails.LogoUrl), Status: string(p.Status),
		})
		switch {
		case errors.Is(err, pgx.ErrNoRows):
			return fmt.Errorf("sync ocpi parties of %s: the party %s is a party of another org: %w", orgId, p.Id, store.ErrAlreadyExists)
		case isUniqueViolation(err, ocpiPartyCodeUnique):
			return fmt.Errorf("sync ocpi parties of %s: %w", orgId, taken)
		case err != nil:
			return ocpiWriteError(fmt.Sprintf("sync ocpi parties of %s: party %s", orgId, p.Id), err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("sync ocpi parties of %s: commit: %w", orgId, err)
	}
	return nil
}

func (s *Store) LockOcpiTenantParty(ctx context.Context, id string) error {
	if err := s.writeQueries(ctx).LockOcpiTenantParty(ctx, id); err != nil {
		return fmt.Errorf("lock ocpi party %s: %w", id, err)
	}
	return nil
}

func (s *Store) GetOcpiTenantParty(ctx context.Context, id string) (*store.OcpiTenantParty, error) {
	row, err := s.readQueries(ctx).GetOcpiTenantParty(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get ocpi party %s: %w", id, err)
	}
	return ocpiTenantPartyFromRow(&row), nil
}

func (s *Store) LookupOcpiTenantParty(ctx context.Context, orgId, countryCode, partyId string) (*store.OcpiTenantParty, error) {
	org, err := pgUUID(orgId)
	if err != nil {
		return nil, nil
	}
	row, err := s.readQueries(ctx).LookupOcpiTenantParty(ctx, LookupOcpiTenantPartyParams{
		OrgID: org, CountryCode: countryCode, PartyID: partyId,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("lookup ocpi party %s%s of %s: %w", countryCode, partyId, orgId, err)
	}
	return ocpiTenantPartyFromRow(&row), nil
}

func (s *Store) ListOcpiTenantParties(ctx context.Context, orgId string) ([]*store.OcpiTenantParty, error) {
	org, err := pgUUID(orgId)
	if err != nil {
		return nil, fmt.Errorf("list ocpi parties: invalid org id %q: %w", orgId, err)
	}
	rows, err := s.readQueries(ctx).ListOcpiTenantParties(ctx, org)
	if err != nil {
		return nil, fmt.Errorf("list ocpi parties of %s: %w", orgId, err)
	}
	out := make([]*store.OcpiTenantParty, len(rows))
	for i := range rows {
		out[i] = ocpiTenantPartyFromRow(&rows[i])
	}
	return out, nil
}

// ----- Connections -----

// ocpiConnectionColumns are the columns of a connection that a create and an update write
// besides its id and its times, as the statements take them.
type ocpiConnectionColumns struct {
	roles, endpoints []byte
	keyId            pgtype.Text
	ciphertext       []byte
	disabled         []string
	hash, previous   []byte
}

func ocpiConnectionColumnsOf(conn *store.OcpiConnection) (ocpiConnectionColumns, error) {
	var c ocpiConnectionColumns
	var err error
	roles, endpoints := conn.PeerRoles, conn.PeerEndpoints
	if roles == nil {
		roles = []store.OcpiPeerRole{}
	}
	if endpoints == nil {
		endpoints = []store.OcpiPeerEndpoint{}
	}
	if c.roles, err = json.Marshal(roles); err != nil {
		return c, err
	}
	if c.endpoints, err = json.Marshal(endpoints); err != nil {
		return c, err
	}
	if conn.OutboundToken != nil {
		c.keyId = pgtype.Text{String: conn.OutboundToken.KeyId, Valid: true}
		c.ciphertext = conn.OutboundToken.Ciphertext
	}
	c.disabled = nonNilStrings(conn.DisabledModules)
	if len(conn.InboundTokenHash) > 0 {
		c.hash = conn.InboundTokenHash
	}
	if len(conn.PreviousInboundTokenHash) > 0 {
		c.previous = conn.PreviousInboundTokenHash
	}
	return c, nil
}

// tokenHashTaken refuses the hashes of the connection when another connection has one of
// them, as its current or its previous hash: the unique indexes only compare a column with
// itself. Hashes of random tokens only meet through a mistake, so the check is not
// serialised with other writes.
func (c ocpiConnectionColumns) tokenHashTaken(ctx context.Context, q *Queries, id pgtype.UUID) error {
	var hashes [][]byte
	for _, h := range [][]byte{c.hash, c.previous} {
		if h != nil {
			hashes = append(hashes, h)
		}
	}
	if len(hashes) == 0 {
		return nil
	}
	taken, err := q.OcpiInboundTokenHashTaken(ctx, OcpiInboundTokenHashTakenParams{ID: id, Hashes: hashes})
	if err != nil {
		return err
	}
	if taken {
		return fmt.Errorf("the inbound token is taken: %w", store.ErrAlreadyExists)
	}
	return nil
}

func ocpiConnectionFromRow(row *OcpiConnection) (*store.OcpiConnection, error) {
	conn := &store.OcpiConnection{
		Id:                       uuidString(row.ID),
		OrgId:                    uuidString(row.OrgID),
		PartyRef:                 row.PartyRef,
		Name:                     row.Name,
		Kind:                     store.OcpiConnectionKind(row.Kind),
		Purpose:                  store.OcpiConnectionPurpose(row.Purpose),
		Status:                   store.OcpiConnectionStatus(row.Status),
		InitiatedBy:              store.OcpiConnectionInitiator(row.InitiatedBy),
		Version:                  row.Version.String,
		PeerVersionsUrl:          row.PeerVersionsUrl.String,
		PeerVersionUrl:           row.PeerVersionUrl.String,
		InboundTokenHash:         row.InboundTokenHash,
		PreviousInboundTokenHash: row.PreviousInboundTokenHash,
		DisabledModules:          row.DisabledModules,
		LastError:                stringFromText(row.LastError),
		RegisteredAt:             fromNullTimestamptz(row.RegisteredAt),
		CreatedAt:                fromPgTimestamptz(row.CreatedAt),
		UpdatedAt:                fromPgTimestamptz(row.UpdatedAt),
	}
	if err := json.Unmarshal(row.PeerRoles, &conn.PeerRoles); err != nil {
		return nil, fmt.Errorf("ocpi connection %s: peer roles: %w", conn.Id, err)
	}
	if err := json.Unmarshal(row.PeerEndpoints, &conn.PeerEndpoints); err != nil {
		return nil, fmt.Errorf("ocpi connection %s: peer endpoints: %w", conn.Id, err)
	}
	if row.OutboundTokenKeyID.Valid {
		conn.OutboundToken = &store.SealedSecret{KeyId: row.OutboundTokenKeyID.String, Ciphertext: row.OutboundTokenCiphertext}
	}
	if conn.DisabledModules == nil {
		conn.DisabledModules = []string{}
	}
	return conn, nil
}

func ocpiConnectionsFromRows(rows []OcpiConnection) ([]*store.OcpiConnection, error) {
	out := make([]*store.OcpiConnection, 0, len(rows))
	for i := range rows {
		conn, err := ocpiConnectionFromRow(&rows[i])
		if err != nil {
			return nil, err
		}
		out = append(out, conn)
	}
	return out, nil
}

func (s *Store) CreateOcpiConnection(ctx context.Context, conn *store.OcpiConnection, events ...*store.OutboxEvent) error {
	if err := store.CheckOcpiConnection(conn); err != nil {
		return err
	}
	id, _ := pgUUID(conn.Id)
	org, _ := pgUUID(conn.OrgId)
	columns, err := ocpiConnectionColumnsOf(conn)
	if err != nil {
		return fmt.Errorf("create ocpi connection %s: %w", conn.Id, err)
	}
	now := time.Now()
	createdAt, updatedAt := conn.CreatedAt, conn.UpdatedAt
	if createdAt.IsZero() {
		createdAt = now
	}
	if updatedAt.IsZero() {
		updatedAt = now
	}

	tx, err := s.begin(ctx)
	if err != nil {
		return fmt.Errorf("create ocpi connection %s: begin transaction: %w", conn.Id, err)
	}
	defer rollback(ctx, tx)
	q := New(tx)
	if err := columns.tokenHashTaken(ctx, q, id); err != nil {
		return fmt.Errorf("create ocpi connection %s: %w", conn.Id, err)
	}
	row, err := q.InsertOcpiConnection(ctx, InsertOcpiConnectionParams{
		ID: id, OrgID: org, PartyRef: conn.PartyRef, Name: conn.Name, Kind: string(conn.Kind),
		Purpose: string(conn.Purpose), Status: string(conn.Status), InitiatedBy: string(conn.InitiatedBy),
		Version: toNullableText(conn.Version), PeerVersionsUrl: toNullableText(conn.PeerVersionsUrl),
		PeerVersionUrl: toNullableText(conn.PeerVersionUrl), PeerRoles: columns.roles, PeerEndpoints: columns.endpoints,
		InboundTokenHash: columns.hash, OutboundTokenKeyID: columns.keyId, OutboundTokenCiphertext: columns.ciphertext,
		DisabledModules: columns.disabled, LastError: textFromString(conn.LastError),
		RegisteredAt: toNullTimestamptz(conn.RegisteredAt),
		CreatedAt:    toPgTimestamptz(createdAt.UTC()), UpdatedAt: toPgTimestamptz(updatedAt.UTC()),
		PreviousInboundTokenHash: columns.previous,
	})
	if err != nil {
		return ocpiWriteError("create ocpi connection "+conn.Id, err)
	}
	if len(events) > 0 {
		if err := s.AppendOutboxEvents(withTx(ctx, tx), events...); err != nil {
			return fmt.Errorf("create ocpi connection %s: %w", conn.Id, err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("create ocpi connection %s: commit: %w", conn.Id, err)
	}
	conn.CreatedAt = fromPgTimestamptz(row.CreatedAt)
	conn.UpdatedAt = fromPgTimestamptz(row.UpdatedAt)
	return nil
}

func (s *Store) GetOcpiConnection(ctx context.Context, id string) (*store.OcpiConnection, error) {
	pgId, err := pgUUID(id)
	if err != nil {
		return nil, nil
	}
	row, err := s.readQueries(ctx).GetOcpiConnection(ctx, pgId)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get ocpi connection %s: %w", id, err)
	}
	return ocpiConnectionFromRow(&row)
}

func (s *Store) LookupOcpiConnectionByInboundToken(ctx context.Context, tokenHash []byte) (*store.OcpiConnection, error) {
	if len(tokenHash) == 0 {
		return nil, nil
	}
	// on the primary: a token that was just issued must be found at once
	row, err := s.writeQueries(ctx).GetOcpiConnectionByInboundToken(ctx, tokenHash)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("lookup ocpi connection by inbound token: %w", err)
	}
	return ocpiConnectionFromRow(&row)
}

func (s *Store) ListOcpiConnections(ctx context.Context, filter store.OcpiConnectionFilter) ([]*store.OcpiConnection, error) {
	org, err := pgUUID(filter.OrgId)
	if err != nil {
		return nil, fmt.Errorf("list ocpi connections: invalid org id %q: %w", filter.OrgId, err)
	}
	statuses := make([]string, len(filter.Statuses))
	for i, status := range filter.Statuses {
		statuses[i] = string(status)
	}
	rows, err := s.readQueries(ctx).ListOcpiConnections(ctx, ListOcpiConnectionsParams{
		OrgID: org, PartyRef: textFromString(filter.PartyRef), Statuses: statuses,
	})
	if err != nil {
		return nil, fmt.Errorf("list ocpi connections of %s: %w", filter.OrgId, err)
	}
	return ocpiConnectionsFromRows(rows)
}

func (s *Store) UpdateOcpiConnection(ctx context.Context, conn *store.OcpiConnection, events ...*store.OutboxEvent) error {
	if err := store.CheckOcpiConnection(conn); err != nil {
		return err
	}
	id, _ := pgUUID(conn.Id)
	columns, err := ocpiConnectionColumnsOf(conn)
	if err != nil {
		return fmt.Errorf("update ocpi connection %s: %w", conn.Id, err)
	}

	tx, err := s.begin(ctx)
	if err != nil {
		return fmt.Errorf("update ocpi connection %s: begin transaction: %w", conn.Id, err)
	}
	defer rollback(ctx, tx)
	q := New(tx)
	if err := columns.tokenHashTaken(ctx, q, id); err != nil {
		return fmt.Errorf("update ocpi connection %s: %w", conn.Id, err)
	}
	updatedAt, err := q.UpdateOcpiConnection(ctx, UpdateOcpiConnectionParams{
		ID: id, UpdatedAt: toPgTimestamptz(conn.UpdatedAt.UTC()), Name: conn.Name, Kind: string(conn.Kind),
		Purpose: string(conn.Purpose), Status: string(conn.Status), InitiatedBy: string(conn.InitiatedBy),
		Version: toNullableText(conn.Version), PeerVersionsUrl: toNullableText(conn.PeerVersionsUrl),
		PeerVersionUrl: toNullableText(conn.PeerVersionUrl), PeerRoles: columns.roles, PeerEndpoints: columns.endpoints,
		InboundTokenHash: columns.hash, OutboundTokenKeyID: columns.keyId, OutboundTokenCiphertext: columns.ciphertext,
		DisabledModules: columns.disabled, LastError: textFromString(conn.LastError),
		RegisteredAt: toNullTimestamptz(conn.RegisteredAt), PreviousInboundTokenHash: columns.previous,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		exists, err := q.OcpiConnectionExists(ctx, id)
		if err != nil {
			return fmt.Errorf("update ocpi connection %s: %w", conn.Id, err)
		}
		if !exists {
			return fmt.Errorf("update ocpi connection %s: %w", conn.Id, store.ErrNotFound)
		}
		return fmt.Errorf("update ocpi connection %s: %w", conn.Id, store.ErrOcpiConnectionConflict)
	}
	if err != nil {
		return ocpiWriteError("update ocpi connection "+conn.Id, err)
	}
	if len(events) > 0 {
		if err := s.AppendOutboxEvents(withTx(ctx, tx), events...); err != nil {
			return fmt.Errorf("update ocpi connection %s: %w", conn.Id, err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("update ocpi connection %s: commit: %w", conn.Id, err)
	}
	conn.UpdatedAt = fromPgTimestamptz(updatedAt)
	return nil
}

func (s *Store) FindOcpiConnectionsForPeerParty(ctx context.Context, partyRef, countryCode, partyId string) ([]*store.OcpiConnection, error) {
	q := s.readQueries(ctx)
	direct, err := q.FindOcpiConnectionsByPeerRole(ctx, FindOcpiConnectionsByPeerRoleParams{
		PartyRef: partyRef, CountryCode: countryCode, PartyID: partyId,
	})
	if err != nil {
		return nil, fmt.Errorf("find ocpi connections of %s for %s%s: %w", partyRef, countryCode, partyId, err)
	}
	hubs, err := q.FindOcpiHubConnectionsForParty(ctx, FindOcpiHubConnectionsForPartyParams{
		PartyRef: partyRef, CountryCode: countryCode, PartyID: partyId,
	})
	if err != nil {
		return nil, fmt.Errorf("find ocpi hub connections of %s for %s%s: %w", partyRef, countryCode, partyId, err)
	}
	for _, hub := range hubs {
		if !slices.ContainsFunc(direct, func(c OcpiConnection) bool { return c.ID == hub.ID }) {
			direct = append(direct, hub)
		}
	}
	return ocpiConnectionsFromRows(direct)
}

// ----- Module syncs and hub parties -----

func ocpiModuleSyncFromRow(row *OcpiConnectionModule) *store.OcpiModuleSync {
	return &store.OcpiModuleSync{
		ConnectionId:        uuidString(row.ConnectionID),
		Module:              row.Module,
		Direction:           store.OcpiSyncDirection(row.Direction),
		LastSuccessAt:       fromNullTimestamptz(row.LastSuccessAt),
		LastFailureAt:       fromNullTimestamptz(row.LastFailureAt),
		LastError:           stringFromText(row.LastError),
		ConsecutiveFailures: int(row.ConsecutiveFailures),
	}
}

func (s *Store) RecordOcpiModuleSync(ctx context.Context, connectionId, module string, direction store.OcpiSyncDirection, at time.Time, syncErr *string) (*store.OcpiModuleSync, error) {
	if err := store.CheckOcpiModuleSync(module, direction); err != nil {
		return nil, err
	}
	id, err := pgUUID(connectionId)
	if err != nil {
		return nil, fmt.Errorf("record ocpi module sync: connection %q: %w", connectionId, store.ErrNotFound)
	}
	what := fmt.Sprintf("record ocpi module sync %s/%s of %s", module, direction, connectionId)
	var row OcpiConnectionModule
	if syncErr == nil {
		row, err = s.writeQueries(ctx).RecordOcpiModuleSyncSuccess(ctx, RecordOcpiModuleSyncSuccessParams{
			ConnectionID: id, Module: module, Direction: string(direction), LastSuccessAt: toPgTimestamptz(at.UTC()),
		})
	} else {
		row, err = s.writeQueries(ctx).RecordOcpiModuleSyncFailure(ctx, RecordOcpiModuleSyncFailureParams{
			ConnectionID: id, Module: module, Direction: string(direction), LastFailureAt: toPgTimestamptz(at.UTC()),
			LastError: textFromString(syncErr),
		})
	}
	if err != nil {
		return nil, ocpiWriteError(what, err)
	}
	return ocpiModuleSyncFromRow(&row), nil
}

func (s *Store) ListOcpiModuleSyncs(ctx context.Context, connectionId string) ([]*store.OcpiModuleSync, error) {
	id, err := pgUUID(connectionId)
	if err != nil {
		return []*store.OcpiModuleSync{}, nil
	}
	rows, err := s.readQueries(ctx).ListOcpiModuleSyncs(ctx, id)
	if err != nil {
		return nil, fmt.Errorf("list ocpi module syncs of %s: %w", connectionId, err)
	}
	out := make([]*store.OcpiModuleSync, len(rows))
	for i := range rows {
		out[i] = ocpiModuleSyncFromRow(&rows[i])
	}
	return out, nil
}

func ocpiHubPartyFromRow(row *OcpiHubParty) *store.OcpiHubParty {
	return &store.OcpiHubParty{
		ConnectionId: uuidString(row.ConnectionID),
		CountryCode:  row.CountryCode,
		PartyId:      row.PartyID,
		Role:         row.Role,
		Status:       row.Status,
		LastUpdated:  fromPgTimestamptz(row.LastUpdated),
	}
}

func (s *Store) SetOcpiHubParty(ctx context.Context, party *store.OcpiHubParty) (bool, error) {
	if err := store.CheckOcpiHubParty(party); err != nil {
		return false, err
	}
	id, err := pgUUID(party.ConnectionId)
	if err != nil {
		return false, fmt.Errorf("set ocpi hub party: connection %q: %w", party.ConnectionId, store.ErrNotFound)
	}
	rows, err := s.writeQueries(ctx).UpsertOcpiHubParty(ctx, UpsertOcpiHubPartyParams{
		ConnectionID: id, CountryCode: party.CountryCode, PartyID: party.PartyId, Role: party.Role,
		Status: party.Status, LastUpdated: toPgTimestamptz(party.LastUpdated.UTC()),
	})
	if err != nil {
		return false, ocpiWriteError(fmt.Sprintf("set ocpi hub party %s%s of %s", party.CountryCode, party.PartyId, party.ConnectionId), err)
	}
	return rows > 0, nil
}

func (s *Store) GetOcpiHubParty(ctx context.Context, connectionId, countryCode, partyId, role string) (*store.OcpiHubParty, error) {
	id, err := pgUUID(connectionId)
	if err != nil {
		return nil, nil
	}
	row, err := s.readQueries(ctx).GetOcpiHubParty(ctx, GetOcpiHubPartyParams{
		ConnectionID: id, CountryCode: countryCode, PartyID: partyId, Role: role,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get ocpi hub party %s%s of %s: %w", countryCode, partyId, connectionId, err)
	}
	return ocpiHubPartyFromRow(&row), nil
}

func (s *Store) ListOcpiHubParties(ctx context.Context, connectionId string, offset, limit int) ([]*store.OcpiHubParty, int64, error) {
	id, err := pgUUID(connectionId)
	if err != nil {
		return []*store.OcpiHubParty{}, 0, nil
	}
	skip, err := safeIntToInt32(max(offset, 0))
	if err != nil {
		return nil, 0, fmt.Errorf("list ocpi hub parties of %s: %w", connectionId, err)
	}
	maxRows, err := ocpiMaxRows(limit)
	if err != nil {
		return nil, 0, fmt.Errorf("list ocpi hub parties of %s: %w", connectionId, err)
	}
	q := s.readQueries(ctx)
	rows, err := q.ListOcpiHubParties(ctx, ListOcpiHubPartiesParams{ConnectionID: id, SkipRows: skip, MaxRows: maxRows})
	if err != nil {
		return nil, 0, fmt.Errorf("list ocpi hub parties of %s: %w", connectionId, err)
	}
	total, err := q.CountOcpiHubParties(ctx, id)
	if err != nil {
		return nil, 0, fmt.Errorf("count ocpi hub parties of %s: %w", connectionId, err)
	}
	out := make([]*store.OcpiHubParty, len(rows))
	for i := range rows {
		out[i] = ocpiHubPartyFromRow(&rows[i])
	}
	return out, total, nil
}

func (s *Store) LookupOcpiHubSender(ctx context.Context, connectionId, countryCode, partyId string) (store.OcpiHubSender, error) {
	id, err := pgUUID(connectionId)
	if err != nil {
		return store.OcpiHubSenderNoList, nil
	}
	sender, err := s.writeQueries(ctx).LookupOcpiHubSender(ctx, LookupOcpiHubSenderParams{ConnectionID: id, CountryCode: countryCode, PartyID: partyId})
	if err != nil {
		return "", fmt.Errorf("look up the party %s%s of the hub %s: %w", countryCode, partyId, connectionId, err)
	}
	return store.OcpiHubSender(sender), nil
}

// ----- Push queue -----

func ocpiPushItemFromRow(row *OcpiPushQueue) *store.OcpiPushItem {
	return &store.OcpiPushItem{
		Id:            row.ID,
		ConnectionId:  uuidString(row.ConnectionID),
		Module:        row.Module,
		ObjectKey:     row.ObjectKey,
		Operation:     store.OcpiPushOperation(row.Operation),
		Payload:       row.Payload,
		ToCountryCode: stringFromText(row.ToCountryCode),
		ToPartyId:     stringFromText(row.ToPartyID),
		Status:        store.OcpiPushStatus(row.Status),
		Attempts:      int(row.Attempts),
		NextAttemptAt: fromPgTimestamptz(row.NextAttemptAt),
		ClaimedUntil:  fromNullTimestamptz(row.ClaimedUntil),
		LastError:     stringFromText(row.LastError),
		CreatedAt:     fromPgTimestamptz(row.CreatedAt),
		UpdatedAt:     fromPgTimestamptz(row.UpdatedAt),
	}
}

func ocpiPushItemsFromRows(rows []OcpiPushQueue) []*store.OcpiPushItem {
	out := make([]*store.OcpiPushItem, len(rows))
	for i := range rows {
		out[i] = ocpiPushItemFromRow(&rows[i])
	}
	return out
}

func (s *Store) EnqueueOcpiPush(ctx context.Context, item *store.OcpiPushItem) error {
	if err := store.CheckOcpiPushItem(item); err != nil {
		return err
	}
	id, _ := pgUUID(item.ConnectionId)
	next := item.NextAttemptAt
	if next.IsZero() {
		next = time.Now()
	}
	err := s.writeQueries(ctx).EnqueueOcpiPush(ctx, EnqueueOcpiPushParams{
		ConnectionID: id, Module: item.Module, ObjectKey: item.ObjectKey, Operation: string(item.Operation),
		Payload: item.Payload, ToCountryCode: textFromString(item.ToCountryCode), ToPartyID: textFromString(item.ToPartyId),
		NextAttemptAt: toPgTimestamptz(next.UTC()),
	})
	if err != nil {
		return ocpiWriteError(fmt.Sprintf("enqueue ocpi push %s %s of %s", item.Module, item.ObjectKey, item.ConnectionId), err)
	}
	return nil
}

func (s *Store) ClaimOcpiPushes(ctx context.Context, now time.Time, lease time.Duration, limit, maxPerConnection int, modules ...string) ([]*store.OcpiPushItem, error) {
	if limit < 1 || lease <= 0 {
		return nil, fmt.Errorf("claim ocpi pushes: the limit (%d) and the lease (%s) must be positive", limit, lease)
	}
	maxItems, err := safeIntToInt32(limit)
	if err != nil {
		return nil, fmt.Errorf("claim ocpi pushes: %w", err)
	}
	perConnection, err := safeIntToInt32(maxPerConnection)
	if err != nil {
		return nil, fmt.Errorf("claim ocpi pushes: %w", err)
	}
	rows, err := s.writeQueries(ctx).ClaimOcpiPushes(ctx, ClaimOcpiPushesParams{
		Now: toPgTimestamptz(now.UTC()), ClaimedUntil: toPgTimestamptz(now.Add(lease).UTC()), MaxItems: maxItems,
		MaxPerConnection: perConnection, Modules: modules,
	})
	if err != nil {
		return nil, fmt.Errorf("claim ocpi pushes: %w", err)
	}
	items := ocpiPushItemsFromRows(rows)
	// RETURNING gives no order
	slices.SortFunc(items, func(a, b *store.OcpiPushItem) int {
		return cmp.Or(a.NextAttemptAt.Compare(b.NextAttemptAt), cmp.Compare(a.Id, b.Id))
	})
	return items, nil
}

func (s *Store) CompleteOcpiPush(ctx context.Context, id int64) error {
	n, err := s.writeQueries(ctx).DeleteOcpiPush(ctx, id)
	if err != nil {
		return fmt.Errorf("complete ocpi push %d: %w", id, err)
	}
	if n == 0 {
		return fmt.Errorf("complete ocpi push %d: %w", id, store.ErrNotFound)
	}
	return nil
}

func (s *Store) RetryOcpiPush(ctx context.Context, id int64, operation store.OcpiPushOperation, nextAttemptAt time.Time, errMsg string) error {
	if err := store.CheckOcpiPushOperation(operation); err != nil {
		return err
	}
	// an item of the key that is enqueued between the read and the write makes the write
	// break the unique index of the pending keys: then the retry starts again, and merges
	for attempt := 0; ; attempt++ {
		err := s.retryOcpiPush(ctx, id, operation, nextAttemptAt, errMsg)
		if attempt < 3 && isUniqueViolation(err, ocpiPushPendingUnique) {
			continue
		}
		return err
	}
}

func (s *Store) retryOcpiPush(ctx context.Context, id int64, operation store.OcpiPushOperation, nextAttemptAt time.Time, errMsg string) error {
	tx, err := s.begin(ctx)
	if err != nil {
		return fmt.Errorf("retry ocpi push %d: begin transaction: %w", id, err)
	}
	defer rollback(ctx, tx)
	q := New(tx)
	retried, err := q.GetOcpiPushForUpdate(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("retry ocpi push %d: %w", id, store.ErrNotFound)
	}
	if err != nil {
		return fmt.Errorf("retry ocpi push %d: %w", id, err)
	}
	pending, err := q.GetOtherPendingOcpiPushForUpdate(ctx, GetOtherPendingOcpiPushForUpdateParams{
		ConnectionID: retried.ConnectionID, Module: retried.Module, ObjectKey: retried.ObjectKey, ID: id,
	})
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		err = q.RetryOcpiPush(ctx, RetryOcpiPushParams{
			ID: id, Operation: string(operation), NextAttemptAt: toPgTimestamptz(nextAttemptAt.UTC()),
			LastError: pgtype.Text{String: errMsg, Valid: true},
		})
	case err != nil:
		return fmt.Errorf("retry ocpi push %d: %w", id, err)
	default:
		// the pending item is the newer one: it wins on equal precedence
		op, payload := store.OcpiPushOperation(pending.Operation), pending.Payload
		if store.OcpiPushRank(operation) > store.OcpiPushRank(op) {
			op, payload = operation, retried.Payload
		}
		toCountry, toParty := pending.ToCountryCode, pending.ToPartyID
		if !toCountry.Valid {
			toCountry, toParty = retried.ToCountryCode, retried.ToPartyID
		}
		err = q.MergeRetriedOcpiPush(ctx, MergeRetriedOcpiPushParams{
			ID: pending.ID, Operation: string(op), Payload: payload, ToCountryCode: toCountry, ToPartyID: toParty,
			Attempts: retried.Attempts + 1, NextAttemptAt: toPgTimestamptz(nextAttemptAt.UTC()),
			LastError: pgtype.Text{String: errMsg, Valid: true}, CreatedAt: retried.CreatedAt,
		})
		if err == nil {
			_, err = q.DeleteOcpiPush(ctx, id)
		}
	}
	if err != nil {
		return fmt.Errorf("retry ocpi push %d: %w", id, err)
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("retry ocpi push %d: commit: %w", id, err)
	}
	return nil
}

func (s *Store) FailOcpiPush(ctx context.Context, id int64, errMsg string) error {
	n, err := s.writeQueries(ctx).FailOcpiPush(ctx, FailOcpiPushParams{ID: id, LastError: pgtype.Text{String: errMsg, Valid: true}})
	if err != nil {
		return fmt.Errorf("fail ocpi push %d: %w", id, err)
	}
	if n == 0 {
		return fmt.Errorf("fail ocpi push %d: %w", id, store.ErrNotFound)
	}
	return nil
}

func (s *Store) ListOcpiPushes(ctx context.Context, connectionId string, status store.OcpiPushStatus, limit int) ([]*store.OcpiPushItem, error) {
	id, err := pgUUID(connectionId)
	if err != nil {
		return []*store.OcpiPushItem{}, nil
	}
	var maxItems pgtype.Int4
	if limit > 0 {
		n, err := safeIntToInt32(limit)
		if err != nil {
			return nil, fmt.Errorf("list ocpi pushes of %s: %w", connectionId, err)
		}
		maxItems = pgtype.Int4{Int32: n, Valid: true}
	}
	rows, err := s.readQueries(ctx).ListOcpiPushes(ctx, ListOcpiPushesParams{
		ConnectionID: id, Status: toNullableText(string(status)), MaxItems: maxItems,
	})
	if err != nil {
		return nil, fmt.Errorf("list ocpi pushes of %s: %w", connectionId, err)
	}
	return ocpiPushItemsFromRows(rows), nil
}

func (s *Store) DeleteOcpiPushes(ctx context.Context, connectionId string, modules []string) (int64, error) {
	id, err := pgUUID(connectionId)
	if err != nil {
		return 0, nil
	}
	n, err := s.writeQueries(ctx).DeleteOcpiPushesForConnection(ctx, DeleteOcpiPushesForConnectionParams{
		ConnectionID: id, Modules: nonNilStrings(modules),
	})
	if err != nil {
		return 0, fmt.Errorf("delete ocpi pushes of %s: %w", connectionId, err)
	}
	return n, nil
}

func (s *Store) FailOcpiPushes(ctx context.Context, connectionId string, modules []string, errMsg string) (int64, error) {
	id, err := pgUUID(connectionId)
	if err != nil {
		return 0, nil
	}
	n, err := s.writeQueries(ctx).FailOcpiPushesForConnection(ctx, FailOcpiPushesForConnectionParams{
		ConnectionID: id, Modules: nonNilStrings(modules), LastError: pgtype.Text{String: errMsg, Valid: true},
	})
	if err != nil {
		return 0, fmt.Errorf("fail ocpi pushes of %s: %w", connectionId, err)
	}
	return n, nil
}

func (s *Store) CountDueOcpiPushes(ctx context.Context, now time.Time) (int64, error) {
	n, err := s.readQueries(ctx).CountDueOcpiPushes(ctx, toPgTimestamptz(now.UTC()))
	if err != nil {
		return 0, fmt.Errorf("count due ocpi pushes: %w", err)
	}
	return n, nil
}

func (s *Store) PurgeFailedOcpiPushes(ctx context.Context, olderThan time.Time) (int64, error) {
	n, err := s.writeQueries(ctx).PurgeFailedOcpiPushes(ctx, toPgTimestamptz(olderThan.UTC()))
	if err != nil {
		return 0, fmt.Errorf("purge failed ocpi pushes: %w", err)
	}
	return n, nil
}

// ----- Location index -----

func ocpiLocationIndexFromRow(row *OcpiLocationIndex) *store.OcpiLocationIndexEntry {
	return &store.OcpiLocationIndexEntry{
		LocationId:  row.LocationID,
		OrgId:       uuidString(row.OrgID),
		PartyRef:    row.PartyRef,
		Publish:     row.Publish,
		LastUpdated: fromPgTimestamptz(row.LastUpdated),
	}
}

func (s *Store) TouchOcpiLocation(ctx context.Context, entry *store.OcpiLocationIndexEntry) error {
	if err := store.CheckOcpiLocationIndexEntry(entry); err != nil {
		return err
	}
	org, _ := pgUUID(entry.OrgId)
	err := s.writeQueries(ctx).TouchOcpiLocation(ctx, TouchOcpiLocationParams{
		LocationID: entry.LocationId, OrgID: org, PartyRef: entry.PartyRef, Publish: entry.Publish,
		LastUpdated: toPgTimestamptz(entry.LastUpdated.UTC()),
	})
	if err != nil {
		return ocpiWriteError("touch ocpi location "+entry.LocationId, err)
	}
	return nil
}

func (s *Store) GetOcpiLocationIndex(ctx context.Context, locationId string) (*store.OcpiLocationIndexEntry, error) {
	row, err := s.readQueries(ctx).GetOcpiLocationIndex(ctx, locationId)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get ocpi location index %s: %w", locationId, err)
	}
	return ocpiLocationIndexFromRow(&row), nil
}

func (s *Store) ListOcpiLocationIndex(ctx context.Context, filter store.OcpiLocationIndexFilter, offset, limit int) ([]*store.OcpiLocationIndexEntry, int64, error) {
	skip, err := safeIntToInt32(max(offset, 0))
	if err != nil {
		return nil, 0, fmt.Errorf("list ocpi location index of %s: %w", filter.PartyRef, err)
	}
	var maxRows pgtype.Int4
	if limit > 0 {
		n, err := safeIntToInt32(limit)
		if err != nil {
			return nil, 0, fmt.Errorf("list ocpi location index of %s: %w", filter.PartyRef, err)
		}
		maxRows = pgtype.Int4{Int32: n, Valid: true}
	}
	from, to := toNullTimestamptz(filter.UpdatedFrom), toNullTimestamptz(filter.UpdatedTo)
	q := s.readQueries(ctx)
	rows, err := q.ListOcpiLocationIndex(ctx, ListOcpiLocationIndexParams{
		PartyRef: filter.PartyRef, IncludeUnpublished: filter.IncludeUnpublished, UpdatedFrom: from, UpdatedTo: to,
		SkipRows: skip, MaxRows: maxRows,
	})
	if err != nil {
		return nil, 0, fmt.Errorf("list ocpi location index of %s: %w", filter.PartyRef, err)
	}
	total, err := q.CountOcpiLocationIndex(ctx, CountOcpiLocationIndexParams{
		PartyRef: filter.PartyRef, IncludeUnpublished: filter.IncludeUnpublished, UpdatedFrom: from, UpdatedTo: to,
	})
	if err != nil {
		return nil, 0, fmt.Errorf("count ocpi location index of %s: %w", filter.PartyRef, err)
	}
	out := make([]*store.OcpiLocationIndexEntry, len(rows))
	for i := range rows {
		out[i] = ocpiLocationIndexFromRow(&rows[i])
	}
	return out, total, nil
}
