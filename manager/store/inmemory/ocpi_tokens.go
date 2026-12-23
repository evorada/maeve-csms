// SPDX-License-Identifier: Apache-2.0

package inmemory

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/thoughtworks/maeve-csms/manager/store"
)

// ocpiTokenKey names a token of a party; uid is in capital letters, as OCPI ids are
// case-insensitive.
type ocpiTokenKey struct {
	partyRef, countryCode, partyId, uid, tokenType string
}

func copyOcpiToken(t *store.OcpiToken) *store.OcpiToken {
	c := *t
	c.VisualNumber = copyOrNil(t.VisualNumber)
	c.GroupId = copyOrNil(t.GroupId)
	c.Language = copyOrNil(t.Language)
	c.DefaultProfileType = copyOrNil(t.DefaultProfileType)
	c.EnergyContract = slices.Clone(t.EnergyContract)
	return &c
}

func (s *Store) UpsertOcpiToken(_ context.Context, t *store.OcpiToken) (bool, error) {
	if err := store.CheckOcpiToken(t); err != nil {
		return false, err
	}
	stored := copyOcpiToken(t)
	stored.OrgId = canonicalUUID(t.OrgId)
	stored.ConnectionId = canonicalUUID(t.ConnectionId)
	stored.LastUpdated = ocpiTime(t.LastUpdated)
	stored.CreatedAt = ocpiTime(time.Now())
	stored.UpdatedAt = stored.CreatedAt

	s.Lock()
	defer s.Unlock()
	if !s.ocpiConnectionOfOrgLocked(stored.ConnectionId, stored.OrgId) || !s.ocpiPartyOfOrgLocked(t.PartyRef, stored.OrgId) ||
		s.ocpiConnections[stored.ConnectionId].Status == store.OcpiConnectionStatusClosed {
		return false, fmt.Errorf("upsert ocpi token of connection %s: the party or the connection does not exist, or the connection is closed: %w",
			t.ConnectionId, store.ErrNotFound)
	}
	key := ocpiTokenKey{t.PartyRef, t.CountryCode, t.PartyId, strings.ToUpper(t.Uid), t.Type}
	if old := s.ocpiTokens[key]; old != nil {
		if old.LastUpdated.After(stored.LastUpdated) {
			return false, nil
		}
		stored.CreatedAt = old.CreatedAt
	}
	s.ocpiTokens[key] = stored
	return true, nil
}

func (s *Store) GetOcpiToken(_ context.Context, partyRef, countryCode, partyId, uid, tokenType string) (*store.OcpiToken, error) {
	s.Lock()
	defer s.Unlock()
	if t := s.ocpiTokens[ocpiTokenKey{partyRef, countryCode, partyId, strings.ToUpper(uid), tokenType}]; t != nil {
		return copyOcpiToken(t), nil
	}
	return nil, nil
}

func (s *Store) LockOcpiToken(ctx context.Context, _, partyRef, countryCode, partyId, uid, tokenType string) (*store.OcpiToken, error) {
	return s.GetOcpiToken(ctx, partyRef, countryCode, partyId, uid, tokenType)
}

func compareOcpiTokens(a, b *store.OcpiToken) int {
	return cmp.Or(cmp.Compare(a.CountryCode, b.CountryCode), cmp.Compare(a.PartyId, b.PartyId),
		cmp.Compare(strings.ToUpper(a.Uid), strings.ToUpper(b.Uid)), cmp.Compare(a.Type, b.Type))
}

func (s *Store) FindOcpiTokensByUid(_ context.Context, partyRef, uid string) ([]*store.OcpiToken, error) {
	s.Lock()
	defer s.Unlock()
	found := []*store.OcpiToken{}
	for key, t := range s.ocpiTokens {
		if key.partyRef == partyRef && key.uid == strings.ToUpper(uid) {
			found = append(found, copyOcpiToken(t))
		}
	}
	slices.SortFunc(found, func(a, b *store.OcpiToken) int {
		return cmp.Or(b.LastUpdated.Compare(a.LastUpdated), compareOcpiTokens(a, b))
	})
	return found, nil
}

func (s *Store) ListOcpiTokens(_ context.Context, connectionId string, offset, limit int) ([]*store.OcpiToken, int64, error) {
	conn := canonicalUUID(connectionId)
	s.Lock()
	defer s.Unlock()
	found := []*store.OcpiToken{}
	for _, t := range s.ocpiTokens {
		if t.ConnectionId == conn {
			found = append(found, copyOcpiToken(t))
		}
	}
	slices.SortFunc(found, compareOcpiTokens)
	page := found[min(max(offset, 0), len(found)):]
	if limit > 0 {
		page = page[:min(len(page), limit)]
	}
	return page, int64(len(found)), nil
}

func (s *Store) DeleteOcpiTokens(_ context.Context, connectionId string) (int64, error) {
	conn := canonicalUUID(connectionId)
	s.Lock()
	defer s.Unlock()
	before := len(s.ocpiTokens)
	for key, t := range s.ocpiTokens {
		if t.ConnectionId == conn {
			delete(s.ocpiTokens, key)
		}
	}
	return int64(before - len(s.ocpiTokens)), nil
}
