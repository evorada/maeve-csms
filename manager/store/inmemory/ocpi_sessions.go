// SPDX-License-Identifier: Apache-2.0

package inmemory

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/thoughtworks/maeve-csms/manager/store"
)

// canonicalUUID is the lowercase text of a UUID, or "" when id is not one.
func canonicalUUID(id string) string {
	parsed, err := uuid.Parse(id)
	if err != nil {
		return ""
	}
	return parsed.String()
}

// ocpiConnectionOfOrgLocked reports whether the connection is one of the org.
func (s *Store) ocpiConnectionOfOrgLocked(id, org string) bool {
	c := s.ocpiConnections[id]
	return c != nil && canonicalUUID(c.OrgId) == org
}

func canonicalUUIDOrNil(id *string) *string {
	if id == nil {
		return nil
	}
	v := canonicalUUID(*id)
	return &v
}

// ----- Authorizations -----

func copyOcpiAuthorization(a *store.OcpiAuthorization) *store.OcpiAuthorization {
	c := *a
	c.AuthorizationReference = copyOrNil(a.AuthorizationReference)
	c.Token = slices.Clone(a.Token)
	c.EvseUid = copyOrNil(a.EvseUid)
	c.ConnectorId = copyOrNil(a.ConnectorId)
	c.ConsumedBySession = copyOrNil(a.ConsumedBySession)
	return &c
}

func (s *Store) CreateOcpiAuthorization(_ context.Context, a *store.OcpiAuthorization) error {
	if err := store.CheckOcpiAuthorization(a); err != nil {
		return err
	}
	stored := copyOcpiAuthorization(a)
	stored.Id = canonicalUUID(a.Id)
	stored.OrgId = canonicalUUID(a.OrgId)
	stored.ConnectionId = canonicalUUID(a.ConnectionId)
	stored.ExpiresAt = ocpiTime(a.ExpiresAt)
	stored.ConsumedBySession = nil
	stored.CreatedAt = ocpiTime(time.Now())

	s.Lock()
	defer s.Unlock()
	if s.ocpiAuthorizations[stored.Id] != nil {
		return fmt.Errorf("create ocpi authorization %s: %w", a.Id, store.ErrAlreadyExists)
	}
	if !s.ocpiConnectionOfOrgLocked(stored.ConnectionId, stored.OrgId) || !s.ocpiPartyOfOrgLocked(a.PartyRef, stored.OrgId) {
		return fmt.Errorf("create ocpi authorization %s: connection or party: %w", a.Id, store.ErrNotFound)
	}
	s.ocpiAuthorizations[stored.Id] = stored
	a.CreatedAt = stored.CreatedAt
	a.ConsumedBySession = nil
	return nil
}

func (s *Store) FindOcpiAuthorization(_ context.Context, orgId, stationKey, tokenUid string, at time.Time) (*store.OcpiAuthorization, error) {
	org := canonicalUUID(orgId)
	s.Lock()
	defer s.Unlock()
	var found *store.OcpiAuthorization
	for _, a := range s.ocpiAuthorizations {
		if a.OrgId != org || a.StationKey != stationKey || !strings.EqualFold(a.TokenUid, tokenUid) || a.ConsumedBySession != nil || !a.ExpiresAt.After(at) {
			continue
		}
		if found == nil || cmp.Or(a.CreatedAt.Compare(found.CreatedAt), cmp.Compare(a.Id, found.Id)) > 0 {
			found = a
		}
	}
	if found == nil {
		return nil, nil
	}
	return copyOcpiAuthorization(found), nil
}

func (s *Store) GetOcpiAuthorization(_ context.Context, id string) (*store.OcpiAuthorization, error) {
	s.Lock()
	defer s.Unlock()
	if a := s.ocpiAuthorizations[canonicalUUID(id)]; a != nil {
		return copyOcpiAuthorization(a), nil
	}
	return nil, nil
}

func (s *Store) EndOcpiAuthorization(_ context.Context, id string, at time.Time) error {
	s.Lock()
	defer s.Unlock()
	if a := s.ocpiAuthorizations[canonicalUUID(id)]; a != nil && a.ConsumedBySession == nil && a.ExpiresAt.After(at) {
		a.ExpiresAt = ocpiTime(at)
	}
	return nil
}

func (s *Store) PurgeOcpiAuthorizations(_ context.Context, createdBefore time.Time) (int64, error) {
	s.Lock()
	defer s.Unlock()
	var n int64
	for id, a := range s.ocpiAuthorizations {
		if !a.CreatedAt.Before(createdBefore) {
			continue
		}
		delete(s.ocpiAuthorizations, id)
		n++
		for _, rec := range s.ocpiSessions {
			if rec.AuthorizationId != nil && *rec.AuthorizationId == id {
				rec.AuthorizationId = nil
			}
		}
	}
	return n, nil
}

// ----- Sessions -----

func copyOcpiSessionRecord(rec *store.OcpiSessionRecord) *store.OcpiSessionRecord {
	c := *rec
	c.AuthorizationId = copyOrNil(rec.AuthorizationId)
	c.Data = slices.Clone(rec.Data)
	c.LastPushedAt = copyOrNil(rec.LastPushedAt)
	return &c
}

func (s *Store) UpsertOcpiSession(_ context.Context, rec *store.OcpiSessionRecord) error {
	if err := store.CheckOcpiSessionRecord(rec); err != nil {
		return err
	}
	stored := copyOcpiSessionRecord(rec)
	stored.Id = canonicalUUID(rec.Id)
	stored.OrgId = canonicalUUID(rec.OrgId)
	stored.ConnectionId = canonicalUUID(rec.ConnectionId)
	stored.AuthorizationId = canonicalUUIDOrNil(rec.AuthorizationId)
	stored.LastUpdated = ocpiTime(rec.LastUpdated)
	stored.LastPushedAt = ocpiTimeOrNil(rec.LastPushedAt)

	s.Lock()
	defer s.Unlock()
	for _, other := range s.ocpiSessions {
		if other.Id != stored.Id && other.StationKey == stored.StationKey && other.TransactionId == stored.TransactionId {
			return fmt.Errorf("upsert ocpi session %s: transaction %s has session %s: %w", rec.Id, rec.TransactionId, other.Id, store.ErrAlreadyExists)
		}
	}
	if !s.ocpiConnectionOfOrgLocked(stored.ConnectionId, stored.OrgId) || !s.ocpiPartyOfOrgLocked(rec.PartyRef, stored.OrgId) {
		return fmt.Errorf("upsert ocpi session %s: connection or party: %w", rec.Id, store.ErrNotFound)
	}
	var authorization *store.OcpiAuthorization
	if stored.AuthorizationId != nil {
		authorization = s.ocpiAuthorizations[*stored.AuthorizationId]
		if authorization == nil || authorization.OrgId != stored.OrgId {
			return fmt.Errorf("upsert ocpi session %s: authorization %s: %w", rec.Id, *rec.AuthorizationId, store.ErrNotFound)
		}
		if authorization.ConsumedBySession != nil && *authorization.ConsumedBySession != stored.Id {
			return fmt.Errorf("upsert ocpi session %s: authorization %s is consumed by session %s: %w",
				rec.Id, *rec.AuthorizationId, *authorization.ConsumedBySession, store.ErrAlreadyExists)
		}
	}
	stored.CreatedAt = ocpiTime(time.Now())
	if old := s.ocpiSessions[stored.Id]; old != nil {
		if old.Status != store.OcpiSessionStatusActive && stored.Status == store.OcpiSessionStatusActive {
			return fmt.Errorf("upsert ocpi session %s: it ended: %w", rec.Id, store.ErrInvalidState)
		}
		stored.CreatedAt = old.CreatedAt
		if old.LastPushedAt != nil && (stored.LastPushedAt == nil || old.LastPushedAt.After(*stored.LastPushedAt)) {
			stored.LastPushedAt = old.LastPushedAt
		}
	}
	if authorization != nil {
		authorization.ConsumedBySession = &stored.Id
	}
	s.ocpiSessions[stored.Id] = stored
	rec.CreatedAt = stored.CreatedAt
	return nil
}

func (s *Store) GetOcpiSession(_ context.Context, id string) (*store.OcpiSessionRecord, error) {
	s.Lock()
	defer s.Unlock()
	if rec := s.ocpiSessions[canonicalUUID(id)]; rec != nil {
		return copyOcpiSessionRecord(rec), nil
	}
	return nil, nil
}

func (s *Store) LookupOcpiSessionByTransaction(_ context.Context, stationKey, transactionId string) (*store.OcpiSessionRecord, error) {
	s.Lock()
	defer s.Unlock()
	for _, rec := range s.ocpiSessions {
		if rec.StationKey == stationKey && rec.TransactionId == transactionId {
			return copyOcpiSessionRecord(rec), nil
		}
	}
	return nil, nil
}

// ocpiObjectMatches says whether a session or CDR with these fields is in the filter.
func ocpiObjectMatches(f store.OcpiObjectFilter, partyRef, connectionId, countryCode, partyId string, lastUpdated time.Time) bool {
	if partyRef != f.PartyRef ||
		(f.ConnectionId != nil && connectionId != canonicalUUID(*f.ConnectionId)) ||
		(f.UpdatedFrom != nil && lastUpdated.Before(*f.UpdatedFrom)) ||
		(f.UpdatedTo != nil && !lastUpdated.Before(*f.UpdatedTo)) {
		return false
	}
	return ocpiEmspMatches(f.EmspParties, countryCode, partyId)
}

func ocpiEmspMatches(emsp []store.OcpiPartyCode, countryCode, partyId string) bool {
	return len(emsp) == 0 || slices.Contains(emsp, store.OcpiPartyCode{CountryCode: countryCode, PartyId: partyId})
}

// ocpiPage orders the matches by (last updated, id) and gives the page and the total.
func ocpiPage[T any](matches []T, key func(T) (time.Time, string), offset, limit int) ([]T, int64) {
	slices.SortFunc(matches, func(a, b T) int {
		ta, ia := key(a)
		tb, ib := key(b)
		return cmp.Or(ta.Compare(tb), cmp.Compare(ia, ib))
	})
	total := int64(len(matches))
	page := matches[min(max(offset, 0), len(matches)):]
	if limit > 0 {
		page = page[:min(len(page), limit)]
	}
	return page, total
}

func (s *Store) ListOcpiSessions(_ context.Context, f store.OcpiObjectFilter, offset, limit int) ([]*store.OcpiSessionRecord, int64, error) {
	s.Lock()
	defer s.Unlock()
	matches := []*store.OcpiSessionRecord{}
	for _, rec := range s.ocpiSessions {
		if ocpiObjectMatches(f, rec.PartyRef, rec.ConnectionId, rec.EmspCountryCode, rec.EmspPartyId, rec.LastUpdated) {
			matches = append(matches, copyOcpiSessionRecord(rec))
		}
	}
	page, total := ocpiPage(matches, func(r *store.OcpiSessionRecord) (time.Time, string) { return r.LastUpdated, r.Id }, offset, limit)
	return page, total, nil
}

func (s *Store) MarkOcpiSessionPushed(_ context.Context, id string, at time.Time) error {
	s.Lock()
	defer s.Unlock()
	rec := s.ocpiSessions[canonicalUUID(id)]
	if rec == nil {
		return fmt.Errorf("mark ocpi session %s pushed: %w", id, store.ErrNotFound)
	}
	rec.LastPushedAt = ocpiTimeOrNil(&at)
	return nil
}

// ----- CDRs -----

func copyOcpiCdrRecord(c *store.OcpiCdrRecord) *store.OcpiCdrRecord {
	v := *c
	v.SessionId = copyOrNil(c.SessionId)
	v.Data = slices.Clone(c.Data)
	v.DeliveredAt = copyOrNil(c.DeliveredAt)
	v.PeerLocationUrl = copyOrNil(c.PeerLocationUrl)
	return &v
}

func (s *Store) CreateOcpiCdr(_ context.Context, c *store.OcpiCdrRecord) error {
	if err := store.CheckOcpiCdrRecord(c); err != nil {
		return err
	}
	stored := copyOcpiCdrRecord(c)
	stored.OrgId = canonicalUUID(c.OrgId)
	stored.ConnectionId = canonicalUUID(c.ConnectionId)
	stored.SessionId = canonicalUUIDOrNil(c.SessionId)
	stored.LastUpdated = ocpiTime(c.LastUpdated)
	stored.DeliveredAt = ocpiTimeOrNil(c.DeliveredAt)
	stored.CreatedAt = ocpiTime(time.Now())

	s.Lock()
	defer s.Unlock()
	if s.ocpiCdrs[c.Id] != nil {
		return nil
	}
	if !s.ocpiConnectionOfOrgLocked(stored.ConnectionId, stored.OrgId) || !s.ocpiPartyOfOrgLocked(c.PartyRef, stored.OrgId) ||
		(stored.SessionId != nil && (s.ocpiSessions[*stored.SessionId] == nil || s.ocpiSessions[*stored.SessionId].OrgId != stored.OrgId)) {
		return fmt.Errorf("create ocpi cdr %s: connection, party or session: %w", c.Id, store.ErrNotFound)
	}
	s.ocpiCdrs[c.Id] = stored
	return nil
}

func (s *Store) GetOcpiCdr(_ context.Context, id string) (*store.OcpiCdrRecord, error) {
	s.Lock()
	defer s.Unlock()
	if c := s.ocpiCdrs[id]; c != nil {
		return copyOcpiCdrRecord(c), nil
	}
	return nil, nil
}

func ocpiCdrKey(c *store.OcpiCdrRecord) (time.Time, string) { return c.LastUpdated, c.Id }

func (s *Store) ListOcpiCdrs(_ context.Context, f store.OcpiObjectFilter, offset, limit int) ([]*store.OcpiCdrRecord, int64, error) {
	s.Lock()
	defer s.Unlock()
	matches := []*store.OcpiCdrRecord{}
	for _, c := range s.ocpiCdrs {
		if ocpiObjectMatches(f, c.PartyRef, c.ConnectionId, c.EmspCountryCode, c.EmspPartyId, c.LastUpdated) {
			matches = append(matches, copyOcpiCdrRecord(c))
		}
	}
	page, total := ocpiPage(matches, ocpiCdrKey, offset, limit)
	return page, total, nil
}

func (s *Store) ListUndeliveredOcpiCdrs(_ context.Context, partyRef string, emsp []store.OcpiPartyCode, limit int) ([]*store.OcpiCdrRecord, error) {
	s.Lock()
	defer s.Unlock()
	matches := []*store.OcpiCdrRecord{}
	for _, c := range s.ocpiCdrs {
		if c.PartyRef == partyRef && c.DeliveredAt == nil && ocpiEmspMatches(emsp, c.EmspCountryCode, c.EmspPartyId) {
			matches = append(matches, copyOcpiCdrRecord(c))
		}
	}
	page, _ := ocpiPage(matches, ocpiCdrKey, 0, limit)
	return page, nil
}

func (s *Store) MarkOcpiCdrDelivered(_ context.Context, id, connectionId string, at time.Time, peerLocationUrl *string) error {
	conn := canonicalUUID(connectionId)
	s.Lock()
	defer s.Unlock()
	c := s.ocpiCdrs[id]
	if c == nil {
		return fmt.Errorf("mark ocpi cdr %s delivered: %w", id, store.ErrNotFound)
	}
	if !s.ocpiConnectionOfOrgLocked(conn, c.OrgId) {
		return fmt.Errorf("mark ocpi cdr %s delivered: connection %s: %w", id, connectionId, store.ErrNotFound)
	}
	c.DeliveredAt = ocpiTimeOrNil(&at)
	c.ConnectionId = conn
	c.PeerLocationUrl = copyOrNil(peerLocationUrl)
	return nil
}
