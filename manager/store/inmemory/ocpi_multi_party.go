// SPDX-License-Identifier: Apache-2.0

package inmemory

import (
	"bytes"
	"cmp"
	"context"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/google/uuid"

	"github.com/thoughtworks/maeve-csms/manager/store"
)

type ocpiModuleSyncKey struct {
	module    string
	direction store.OcpiSyncDirection
}

type ocpiHubPartyKey struct {
	countryCode, partyId, role string
}

// ocpiTime is a time as PostgreSQL stores it: in microseconds.
func ocpiTime(t time.Time) time.Time {
	return t.UTC().Truncate(time.Microsecond)
}

func ocpiTimeOrNil(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	v := ocpiTime(*t)
	return &v
}

// canonicalConnectionId is the lowercase text of a connection id, or "" when it is not a UUID.
func canonicalConnectionId(id string) string {
	parsed, err := uuid.Parse(id)
	if err != nil {
		return ""
	}
	return parsed.String()
}

// ----- Parties -----

func copyOcpiBusinessDetails(d store.OcpiBusinessDetails) store.OcpiBusinessDetails {
	d.Website = copyOrNil(d.Website)
	d.LogoUrl = copyOrNil(d.LogoUrl)
	return d
}

func copyOcpiTenantParty(p *store.OcpiTenantParty) *store.OcpiTenantParty {
	c := *p
	c.BusinessDetails = copyOcpiBusinessDetails(p.BusinessDetails)
	return &c
}

func (s *Store) SyncOcpiTenantParties(_ context.Context, orgId string, parties []*store.OcpiTenantParty) error {
	org, err := canonicalOrgId(orgId)
	if err != nil {
		return fmt.Errorf("sync ocpi parties: %w", err)
	}
	for _, p := range parties {
		if err := store.CheckOcpiTenantParty(p); err != nil {
			return fmt.Errorf("sync ocpi parties of %s: %w", orgId, err)
		}
		if p.OrgId != "" {
			if other, err := canonicalOrgId(p.OrgId); err != nil || other != org {
				return fmt.Errorf("sync ocpi parties of %s: the party %s names the org %s", orgId, p.Id, p.OrgId)
			}
		}
	}

	s.Lock()
	defer s.Unlock()
	now := ocpiTime(s.clock.Now())
	// written to a copy party by party, as PostgreSQL writes the rows, and kept only when
	// every party could be written
	parties2 := maps.Clone(s.ocpiParties)
	listed := make(map[string]bool, len(parties))
	for _, p := range parties {
		listed[p.Id] = true
	}
	// first, so that a listed party can take the code of a party that is not listed any more
	for id, p := range parties2 {
		if p.OrgId == org && !listed[id] && p.Status != store.OcpiTenantPartyStatusRetired {
			retired := copyOcpiTenantParty(p)
			retired.Status = store.OcpiTenantPartyStatusRetired
			retired.UpdatedAt = now
			parties2[id] = retired
		}
	}
	for _, p := range parties {
		old := parties2[p.Id]
		for id, other := range parties2 {
			sameCode := other.CountryCode == p.CountryCode && other.PartyId == p.PartyId
			// a code stays with the org that has or had it; within the org, one party that
			// is not retired has it
			if sameCode && (other.OrgId != org || (id != p.Id &&
				other.Status != store.OcpiTenantPartyStatusRetired && p.Status != store.OcpiTenantPartyStatusRetired)) {
				return fmt.Errorf("sync ocpi parties of %s: %w", orgId, &store.OcpiPartyCodeTakenError{PartyId: p.Id, Code: p.Code()})
			}
		}
		if old != nil && old.OrgId != org {
			return fmt.Errorf("sync ocpi parties of %s: the party %s is a party of another org: %w", orgId, p.Id, store.ErrAlreadyExists)
		}
		stored := copyOcpiTenantParty(p)
		stored.OrgId = org
		stored.CreatedAt, stored.UpdatedAt = now, now
		if old != nil {
			stored.CreatedAt = old.CreatedAt
		}
		parties2[p.Id] = stored
	}
	s.ocpiParties = parties2
	return nil
}

// LockOcpiTenantParty does nothing: the transactions of this store lock nothing.
func (s *Store) LockOcpiTenantParty(context.Context, string) error { return nil }

func (s *Store) GetOcpiTenantParty(_ context.Context, id string) (*store.OcpiTenantParty, error) {
	s.Lock()
	defer s.Unlock()
	if p := s.ocpiParties[id]; p != nil {
		return copyOcpiTenantParty(p), nil
	}
	return nil, nil
}

func (s *Store) LookupOcpiTenantParty(_ context.Context, orgId, countryCode, partyId string) (*store.OcpiTenantParty, error) {
	org, err := canonicalOrgId(orgId)
	if err != nil {
		return nil, nil
	}
	s.Lock()
	defer s.Unlock()
	// the order of PostgreSQL: not retired first, then the one changed last, then by id
	var found *store.OcpiTenantParty
	for _, p := range s.ocpiParties {
		if p.OrgId != org || p.CountryCode != countryCode || p.PartyId != partyId {
			continue
		}
		if found == nil || cmp.Or(
			cmp.Compare(retiredRank(p), retiredRank(found)),
			found.UpdatedAt.Compare(p.UpdatedAt),
			cmp.Compare(p.Id, found.Id)) < 0 {
			found = p
		}
	}
	if found == nil {
		return nil, nil
	}
	return copyOcpiTenantParty(found), nil
}

// retiredRank orders the parties that are not retired before the retired ones.
func retiredRank(p *store.OcpiTenantParty) int {
	if p.Status == store.OcpiTenantPartyStatusRetired {
		return 1
	}
	return 0
}

func (s *Store) ListOcpiTenantParties(_ context.Context, orgId string) ([]*store.OcpiTenantParty, error) {
	org, err := canonicalOrgId(orgId)
	if err != nil {
		return nil, fmt.Errorf("list ocpi parties: %w", err)
	}
	s.Lock()
	defer s.Unlock()
	out := []*store.OcpiTenantParty{}
	for _, p := range s.ocpiParties {
		if p.OrgId == org {
			out = append(out, copyOcpiTenantParty(p))
		}
	}
	slices.SortFunc(out, func(a, b *store.OcpiTenantParty) int {
		return cmp.Or(cmp.Compare(a.CountryCode, b.CountryCode), cmp.Compare(a.PartyId, b.PartyId), cmp.Compare(a.Id, b.Id))
	})
	return out, nil
}

// ocpiPartyOfOrgLocked says whether the party is a party of the org, as the foreign keys
// of the connections and the location index ask.
func (s *Store) ocpiPartyOfOrgLocked(partyRef, org string) bool {
	p := s.ocpiParties[partyRef]
	return p != nil && p.OrgId == org
}

// ----- Connections -----

func copyOcpiConnection(conn *store.OcpiConnection) *store.OcpiConnection {
	c := *conn
	c.PeerRoles = make([]store.OcpiPeerRole, len(conn.PeerRoles))
	for i, role := range conn.PeerRoles {
		if role.BusinessDetails != nil {
			details := copyOcpiBusinessDetails(*role.BusinessDetails)
			role.BusinessDetails = &details
		}
		c.PeerRoles[i] = role
	}
	c.PeerEndpoints = append([]store.OcpiPeerEndpoint{}, conn.PeerEndpoints...)
	c.InboundTokenHash, c.PreviousInboundTokenHash = nil, nil
	if len(conn.InboundTokenHash) > 0 {
		c.InboundTokenHash = bytes.Clone(conn.InboundTokenHash)
	}
	if len(conn.PreviousInboundTokenHash) > 0 {
		c.PreviousInboundTokenHash = bytes.Clone(conn.PreviousInboundTokenHash)
	}
	if conn.OutboundToken != nil {
		c.OutboundToken = &store.SealedSecret{KeyId: conn.OutboundToken.KeyId, Ciphertext: bytes.Clone(conn.OutboundToken.Ciphertext)}
	}
	c.DisabledModules = append([]string{}, conn.DisabledModules...)
	c.LastError = copyOrNil(conn.LastError)
	c.RegisteredAt = ocpiTimeOrNil(conn.RegisteredAt)
	return &c
}

// ocpiInboundTokenTakenLocked says whether another connection than conn has one of its
// hashes as its current or previous hash.
func (s *Store) ocpiInboundTokenTakenLocked(conn *store.OcpiConnection, id string) bool {
	for _, hash := range [][]byte{conn.InboundTokenHash, conn.PreviousInboundTokenHash} {
		if len(hash) == 0 {
			continue
		}
		for otherId, other := range s.ocpiConnections {
			if otherId != id && (bytes.Equal(other.InboundTokenHash, hash) || bytes.Equal(other.PreviousInboundTokenHash, hash)) {
				return true
			}
		}
	}
	return false
}

func (s *Store) CreateOcpiConnection(ctx context.Context, conn *store.OcpiConnection, events ...*store.OutboxEvent) error {
	if err := store.CheckOcpiConnection(conn); err != nil {
		return err
	}
	stored := copyOcpiConnection(conn)
	stored.Id = canonicalConnectionId(conn.Id)
	stored.OrgId, _ = canonicalOrgId(conn.OrgId)

	s.Lock()
	defer s.Unlock()
	if !s.ocpiPartyOfOrgLocked(stored.PartyRef, stored.OrgId) {
		return fmt.Errorf("create ocpi connection %s: party %s of org %s: %w", conn.Id, conn.PartyRef, conn.OrgId, store.ErrNotFound)
	}
	if s.ocpiConnections[stored.Id] != nil {
		return fmt.Errorf("create ocpi connection %s: %w", conn.Id, store.ErrAlreadyExists)
	}
	if s.ocpiInboundTokenTakenLocked(stored, stored.Id) {
		return fmt.Errorf("create ocpi connection %s: the inbound token is taken: %w", conn.Id, store.ErrAlreadyExists)
	}
	now := s.clock.Now()
	stored.CreatedAt = ocpiTime(cmp.Or(conn.CreatedAt, now))
	stored.UpdatedAt = ocpiTime(cmp.Or(conn.UpdatedAt, now))
	s.ocpiConnections[stored.Id] = stored
	s.appendOutboxEventsLocked(ctx, events...)
	conn.CreatedAt, conn.UpdatedAt = stored.CreatedAt, stored.UpdatedAt
	return nil
}

func (s *Store) GetOcpiConnection(_ context.Context, id string) (*store.OcpiConnection, error) {
	s.Lock()
	defer s.Unlock()
	if conn := s.ocpiConnections[canonicalConnectionId(id)]; conn != nil {
		return copyOcpiConnection(conn), nil
	}
	return nil, nil
}

func (s *Store) LookupOcpiConnectionByInboundToken(_ context.Context, tokenHash []byte) (*store.OcpiConnection, error) {
	if len(tokenHash) == 0 {
		return nil, nil
	}
	s.Lock()
	defer s.Unlock()
	for _, conn := range s.ocpiConnections {
		if bytes.Equal(conn.InboundTokenHash, tokenHash) || bytes.Equal(conn.PreviousInboundTokenHash, tokenHash) {
			return copyOcpiConnection(conn), nil
		}
	}
	return nil, nil
}

func sortOcpiConnections(conns []*store.OcpiConnection) {
	slices.SortFunc(conns, func(a, b *store.OcpiConnection) int {
		return cmp.Or(a.CreatedAt.Compare(b.CreatedAt), cmp.Compare(a.Id, b.Id))
	})
}

func (s *Store) ListOcpiConnections(_ context.Context, filter store.OcpiConnectionFilter) ([]*store.OcpiConnection, error) {
	org, err := canonicalOrgId(filter.OrgId)
	if err != nil {
		return nil, fmt.Errorf("list ocpi connections: %w", err)
	}
	s.Lock()
	defer s.Unlock()
	out := []*store.OcpiConnection{}
	for _, conn := range s.ocpiConnections {
		if conn.OrgId != org ||
			(filter.PartyRef != nil && conn.PartyRef != *filter.PartyRef) ||
			(len(filter.Statuses) > 0 && !slices.Contains(filter.Statuses, conn.Status)) {
			continue
		}
		out = append(out, copyOcpiConnection(conn))
	}
	sortOcpiConnections(out)
	return out, nil
}

func (s *Store) UpdateOcpiConnection(ctx context.Context, conn *store.OcpiConnection, events ...*store.OutboxEvent) error {
	if err := store.CheckOcpiConnection(conn); err != nil {
		return err
	}
	id := canonicalConnectionId(conn.Id)

	s.Lock()
	defer s.Unlock()
	old := s.ocpiConnections[id]
	if old == nil {
		return fmt.Errorf("update ocpi connection %s: %w", conn.Id, store.ErrNotFound)
	}
	if !old.UpdatedAt.Equal(conn.UpdatedAt) {
		return fmt.Errorf("update ocpi connection %s: %w", conn.Id, store.ErrOcpiConnectionConflict)
	}
	stored := copyOcpiConnection(conn)
	if s.ocpiInboundTokenTakenLocked(stored, id) {
		return fmt.Errorf("update ocpi connection %s: the inbound token is taken: %w", conn.Id, store.ErrAlreadyExists)
	}
	stored.Id, stored.OrgId, stored.PartyRef, stored.CreatedAt = old.Id, old.OrgId, old.PartyRef, old.CreatedAt
	// always later than the value it replaces, as in PostgreSQL
	stored.UpdatedAt = ocpiTime(s.clock.Now())
	if next := old.UpdatedAt.Add(time.Microsecond); stored.UpdatedAt.Before(next) {
		stored.UpdatedAt = next
	}
	s.ocpiConnections[id] = stored
	s.appendOutboxEventsLocked(ctx, events...)
	conn.UpdatedAt = stored.UpdatedAt
	return nil
}

func (s *Store) FindOcpiConnectionsForPeerParty(_ context.Context, partyRef, countryCode, partyId string) ([]*store.OcpiConnection, error) {
	s.Lock()
	defer s.Unlock()
	var direct, hubs []*store.OcpiConnection
	for id, conn := range s.ocpiConnections {
		if conn.PartyRef != partyRef || conn.Status == store.OcpiConnectionStatusClosed || conn.Status == store.OcpiConnectionStatusFailed {
			continue
		}
		if slices.ContainsFunc(conn.PeerRoles, func(r store.OcpiPeerRole) bool {
			return r.CountryCode == countryCode && r.PartyId == partyId
		}) {
			direct = append(direct, copyOcpiConnection(conn))
			continue
		}
		if conn.Kind != store.OcpiConnectionKindHub {
			continue
		}
		for key := range s.ocpiHubParties[id] {
			if key.countryCode == countryCode && key.partyId == partyId {
				hubs = append(hubs, copyOcpiConnection(conn))
				break
			}
		}
	}
	sortOcpiConnections(direct)
	sortOcpiConnections(hubs)
	return append(append([]*store.OcpiConnection{}, direct...), hubs...), nil
}

// ----- Module syncs and hub parties -----

func copyOcpiModuleSync(m *store.OcpiModuleSync) *store.OcpiModuleSync {
	c := *m
	c.LastSuccessAt = copyOrNil(m.LastSuccessAt)
	c.LastFailureAt = copyOrNil(m.LastFailureAt)
	c.LastError = copyOrNil(m.LastError)
	return &c
}

func (s *Store) RecordOcpiModuleSync(_ context.Context, connectionId, module string, direction store.OcpiSyncDirection, at time.Time, syncErr *string) (*store.OcpiModuleSync, error) {
	if err := store.CheckOcpiModuleSync(module, direction); err != nil {
		return nil, err
	}
	id := canonicalConnectionId(connectionId)
	s.Lock()
	defer s.Unlock()
	if s.ocpiConnections[id] == nil {
		return nil, fmt.Errorf("record ocpi module sync: connection %s: %w", connectionId, store.ErrNotFound)
	}
	key := ocpiModuleSyncKey{module: module, direction: direction}
	syncs := s.ocpiModuleSyncs[id]
	if syncs == nil {
		syncs = make(map[ocpiModuleSyncKey]*store.OcpiModuleSync)
		s.ocpiModuleSyncs[id] = syncs
	}
	stored := syncs[key]
	if stored == nil {
		stored = &store.OcpiModuleSync{ConnectionId: id, Module: module, Direction: direction}
	} else {
		stored = copyOcpiModuleSync(stored)
	}
	at = ocpiTime(at)
	if syncErr == nil {
		stored.LastSuccessAt = &at
		stored.ConsecutiveFailures = 0
	} else {
		stored.LastFailureAt = &at
		stored.LastError = copyOrNil(syncErr)
		stored.ConsecutiveFailures++
	}
	syncs[key] = stored
	return copyOcpiModuleSync(stored), nil
}

func (s *Store) ListOcpiModuleSyncs(_ context.Context, connectionId string) ([]*store.OcpiModuleSync, error) {
	s.Lock()
	defer s.Unlock()
	out := []*store.OcpiModuleSync{}
	for _, m := range s.ocpiModuleSyncs[canonicalConnectionId(connectionId)] {
		out = append(out, copyOcpiModuleSync(m))
	}
	slices.SortFunc(out, func(a, b *store.OcpiModuleSync) int {
		return cmp.Or(cmp.Compare(a.Module, b.Module), cmp.Compare(a.Direction, b.Direction))
	})
	return out, nil
}

func (s *Store) SetOcpiHubParty(_ context.Context, party *store.OcpiHubParty) (bool, error) {
	if err := store.CheckOcpiHubParty(party); err != nil {
		return false, err
	}
	id := canonicalConnectionId(party.ConnectionId)
	s.Lock()
	defer s.Unlock()
	if s.ocpiConnections[id] == nil {
		return false, fmt.Errorf("set ocpi hub party: connection %s: %w", party.ConnectionId, store.ErrNotFound)
	}
	hub := s.ocpiHubParties[id]
	if hub == nil {
		hub = make(map[ocpiHubPartyKey]*store.OcpiHubParty)
		s.ocpiHubParties[id] = hub
	}
	stored := *party
	stored.ConnectionId = id
	stored.LastUpdated = ocpiTime(party.LastUpdated)
	key := ocpiHubPartyKey{countryCode: party.CountryCode, partyId: party.PartyId, role: party.Role}
	if old := hub[key]; old != nil && old.LastUpdated.After(stored.LastUpdated) {
		return false, nil
	}
	hub[key] = &stored
	return true, nil
}

func (s *Store) GetOcpiHubParty(_ context.Context, connectionId, countryCode, partyId, role string) (*store.OcpiHubParty, error) {
	s.Lock()
	defer s.Unlock()
	var found *store.OcpiHubParty
	for key, p := range s.ocpiHubParties[canonicalConnectionId(connectionId)] {
		if key.countryCode != countryCode || key.partyId != partyId || (role != "" && key.role != role) {
			continue
		}
		if found == nil || p.Role == "EMSP" || (found.Role != "EMSP" && p.Role < found.Role) {
			found = p
		}
	}
	if found == nil {
		return nil, nil
	}
	return copyOf(found), nil
}

func (s *Store) ListOcpiHubParties(_ context.Context, connectionId string, offset, limit int) ([]*store.OcpiHubParty, int64, error) {
	s.Lock()
	defer s.Unlock()
	out := []*store.OcpiHubParty{}
	for _, p := range s.ocpiHubParties[canonicalConnectionId(connectionId)] {
		out = append(out, copyOf(p))
	}
	slices.SortFunc(out, func(a, b *store.OcpiHubParty) int {
		return cmp.Or(cmp.Compare(a.CountryCode, b.CountryCode), cmp.Compare(a.PartyId, b.PartyId), cmp.Compare(a.Role, b.Role))
	})
	page := out[min(max(offset, 0), len(out)):]
	if limit > 0 {
		page = page[:min(len(page), limit)]
	}
	return page, int64(len(out)), nil
}

func (s *Store) LookupOcpiHubSender(_ context.Context, connectionId, countryCode, partyId string) (store.OcpiHubSender, error) {
	s.Lock()
	defer s.Unlock()
	hub := s.ocpiHubParties[canonicalConnectionId(connectionId)]
	if len(hub) == 0 {
		return store.OcpiHubSenderNoList, nil
	}
	sender := store.OcpiHubSenderUnknown
	for key, p := range hub {
		if key.countryCode != countryCode || key.partyId != partyId {
			continue
		}
		if p.Status != "SUSPENDED" {
			return store.OcpiHubSenderListed, nil
		}
		sender = store.OcpiHubSenderSuspended
	}
	return sender, nil
}

// ----- Push queue -----

func copyOcpiPushItem(item *store.OcpiPushItem) *store.OcpiPushItem {
	c := *item
	c.Payload = bytes.Clone(item.Payload)
	c.ToCountryCode = copyOrNil(item.ToCountryCode)
	c.ToPartyId = copyOrNil(item.ToPartyId)
	c.ClaimedUntil = copyOrNil(item.ClaimedUntil)
	c.LastError = copyOrNil(item.LastError)
	return &c
}

func sameOcpiPushKey(a, b *store.OcpiPushItem) bool {
	return a.ConnectionId == b.ConnectionId && a.Module == b.Module && a.ObjectKey == b.ObjectKey
}

// pendingOcpiPushLocked returns the pending item with the key of item other than item itself, or nil.
func (s *Store) pendingOcpiPushLocked(item *store.OcpiPushItem) *store.OcpiPushItem {
	for _, other := range s.ocpiPushes {
		if other.Id != item.Id && other.Status == store.OcpiPushPending && sameOcpiPushKey(other, item) {
			return other
		}
	}
	return nil
}

func (s *Store) EnqueueOcpiPush(_ context.Context, item *store.OcpiPushItem) error {
	if err := store.CheckOcpiPushItem(item); err != nil {
		return err
	}
	id := canonicalConnectionId(item.ConnectionId)
	s.Lock()
	defer s.Unlock()
	if s.ocpiConnections[id] == nil {
		return fmt.Errorf("enqueue ocpi push: connection %s: %w", item.ConnectionId, store.ErrNotFound)
	}
	now := ocpiTime(s.clock.Now())
	next := ocpiTime(cmp.Or(item.NextAttemptAt, now))
	createdAt := now
	if next.After(now) {
		createdAt = next
	}
	key := &store.OcpiPushItem{ConnectionId: id, Module: item.Module, ObjectKey: item.ObjectKey}
	if pending := s.pendingOcpiPushLocked(key); pending != nil {
		merged := copyOcpiPushItem(pending)
		if store.OcpiPushRank(item.Operation) >= store.OcpiPushRank(pending.Operation) {
			merged.Operation, merged.Payload = item.Operation, bytes.Clone(item.Payload)
		}
		if item.ToCountryCode != nil {
			merged.ToCountryCode = copyOrNil(item.ToCountryCode)
		}
		if item.ToPartyId != nil {
			merged.ToPartyId = copyOrNil(item.ToPartyId)
		}
		if pending.Attempts == 0 && next.Before(pending.NextAttemptAt) {
			merged.NextAttemptAt = next
		}
		if createdAt.Before(pending.CreatedAt) {
			merged.CreatedAt = createdAt
		}
		merged.UpdatedAt = now
		s.ocpiPushes[merged.Id] = merged
		return nil
	}
	s.ocpiPushSeq++
	s.ocpiPushes[s.ocpiPushSeq] = &store.OcpiPushItem{
		Id: s.ocpiPushSeq, ConnectionId: id, Module: item.Module, ObjectKey: item.ObjectKey, Operation: item.Operation,
		Payload: bytes.Clone(item.Payload), ToCountryCode: copyOrNil(item.ToCountryCode), ToPartyId: copyOrNil(item.ToPartyId),
		Status: store.OcpiPushPending, NextAttemptAt: next, CreatedAt: createdAt, UpdatedAt: now,
	}
	return nil
}

func (s *Store) ClaimOcpiPushes(_ context.Context, now time.Time, lease time.Duration, limit, maxPerConnection int, modules ...string) ([]*store.OcpiPushItem, error) {
	if limit < 1 || lease <= 0 {
		return nil, fmt.Errorf("claim ocpi pushes: the limit (%d) and the lease (%s) must be positive", limit, lease)
	}
	now = ocpiTime(now)
	s.Lock()
	defer s.Unlock()
	// the items that are due are chosen from the queue as it is before any is claimed,
	// as in the statement of PostgreSQL
	leased := func(item *store.OcpiPushItem) bool {
		return item.Status == store.OcpiPushInFlight && item.ClaimedUntil != nil && !item.ClaimedUntil.Before(now)
	}
	var due []*store.OcpiPushItem
	for _, item := range s.ocpiPushes {
		expired := item.Status == store.OcpiPushInFlight && item.ClaimedUntil != nil && item.ClaimedUntil.Before(now)
		if (item.Status != store.OcpiPushPending || item.NextAttemptAt.After(now)) && !expired {
			continue
		}
		if len(modules) > 0 && !slices.Contains(modules, item.Module) {
			continue
		}
		keyLeased := false
		for _, other := range s.ocpiPushes {
			keyLeased = keyLeased || (other.Id != item.Id && sameOcpiPushKey(other, item) && leased(other))
		}
		if !keyLeased {
			due = append(due, item)
		}
	}
	slices.SortFunc(due, func(a, b *store.OcpiPushItem) int {
		return cmp.Or(a.NextAttemptAt.Compare(b.NextAttemptAt), cmp.Compare(a.Id, b.Id))
	})
	if maxPerConnection > 0 {
		inFlight := map[string]int{}
		for _, item := range s.ocpiPushes {
			if leased(item) {
				inFlight[item.ConnectionId]++
			}
		}
		due = slices.DeleteFunc(due, func(item *store.OcpiPushItem) bool {
			inFlight[item.ConnectionId]++
			return inFlight[item.ConnectionId] > maxPerConnection
		})
	}
	due = due[:min(len(due), limit)]
	claimedUntil := ocpiTime(now.Add(lease))
	updatedAt := ocpiTime(s.clock.Now())
	out := make([]*store.OcpiPushItem, len(due))
	for i, item := range due {
		claimed := copyOcpiPushItem(item)
		claimed.Status = store.OcpiPushInFlight
		claimed.ClaimedUntil = &claimedUntil
		claimed.UpdatedAt = updatedAt
		s.ocpiPushes[claimed.Id] = claimed
		out[i] = copyOcpiPushItem(claimed)
	}
	return out, nil
}

func (s *Store) CompleteOcpiPush(_ context.Context, id int64) error {
	s.Lock()
	defer s.Unlock()
	if s.ocpiPushes[id] == nil {
		return fmt.Errorf("complete ocpi push %d: %w", id, store.ErrNotFound)
	}
	delete(s.ocpiPushes, id)
	return nil
}

func (s *Store) RetryOcpiPush(_ context.Context, id int64, operation store.OcpiPushOperation, nextAttemptAt time.Time, errMsg string) error {
	if err := store.CheckOcpiPushOperation(operation); err != nil {
		return err
	}
	s.Lock()
	defer s.Unlock()
	retried := s.ocpiPushes[id]
	if retried == nil {
		return fmt.Errorf("retry ocpi push %d: %w", id, store.ErrNotFound)
	}
	now := ocpiTime(s.clock.Now())
	if pending := s.pendingOcpiPushLocked(retried); pending != nil {
		merged := copyOcpiPushItem(pending)
		// the pending item is the newer one: it wins on equal precedence
		if store.OcpiPushRank(operation) > store.OcpiPushRank(pending.Operation) {
			merged.Operation, merged.Payload = operation, bytes.Clone(retried.Payload)
		}
		if pending.ToCountryCode == nil {
			merged.ToCountryCode, merged.ToPartyId = copyOrNil(retried.ToCountryCode), copyOrNil(retried.ToPartyId)
		}
		merged.Attempts = retried.Attempts + 1
		merged.NextAttemptAt = ocpiTime(nextAttemptAt)
		merged.LastError = &errMsg
		if retried.CreatedAt.Before(merged.CreatedAt) {
			merged.CreatedAt = retried.CreatedAt
		}
		merged.UpdatedAt = now
		s.ocpiPushes[merged.Id] = merged
		delete(s.ocpiPushes, id)
		return nil
	}
	updated := copyOcpiPushItem(retried)
	updated.Status = store.OcpiPushPending
	updated.Attempts++
	updated.Operation = operation
	updated.NextAttemptAt = ocpiTime(nextAttemptAt)
	updated.LastError = &errMsg
	updated.ClaimedUntil = nil
	updated.UpdatedAt = now
	s.ocpiPushes[id] = updated
	return nil
}

func (s *Store) FailOcpiPush(_ context.Context, id int64, errMsg string) error {
	s.Lock()
	defer s.Unlock()
	item := s.ocpiPushes[id]
	if item == nil {
		return fmt.Errorf("fail ocpi push %d: %w", id, store.ErrNotFound)
	}
	failed := copyOcpiPushItem(item)
	failed.Status = store.OcpiPushFailed
	failed.Attempts++
	failed.LastError = &errMsg
	failed.ClaimedUntil = nil
	failed.UpdatedAt = ocpiTime(s.clock.Now())
	s.ocpiPushes[id] = failed
	return nil
}

func (s *Store) ListOcpiPushes(_ context.Context, connectionId string, status store.OcpiPushStatus, limit int) ([]*store.OcpiPushItem, error) {
	id := canonicalConnectionId(connectionId)
	s.Lock()
	defer s.Unlock()
	out := []*store.OcpiPushItem{}
	for _, item := range s.ocpiPushes {
		if item.ConnectionId == id && (status == "" || item.Status == status) {
			out = append(out, copyOcpiPushItem(item))
		}
	}
	slices.SortFunc(out, func(a, b *store.OcpiPushItem) int { return cmp.Compare(a.Id, b.Id) })
	if limit > 0 {
		out = out[:min(len(out), limit)]
	}
	return out, nil
}

// changeOcpiPushesLocked calls change with each item of the connection in one of the
// statuses and of one of the modules (all when empty), and returns how many there were.
func (s *Store) changeOcpiPushesLocked(connectionId string, modules []string, statuses []store.OcpiPushStatus, change func(*store.OcpiPushItem)) int64 {
	id := canonicalConnectionId(connectionId)
	var n int64
	for _, item := range s.ocpiPushes {
		if item.ConnectionId == id && slices.Contains(statuses, item.Status) && (len(modules) == 0 || slices.Contains(modules, item.Module)) {
			change(item)
			n++
		}
	}
	return n
}

func (s *Store) DeleteOcpiPushes(_ context.Context, connectionId string, modules []string) (int64, error) {
	s.Lock()
	defer s.Unlock()
	return s.changeOcpiPushesLocked(connectionId, modules, []store.OcpiPushStatus{store.OcpiPushPending, store.OcpiPushInFlight},
		func(item *store.OcpiPushItem) { delete(s.ocpiPushes, item.Id) }), nil
}

func (s *Store) FailOcpiPushes(_ context.Context, connectionId string, modules []string, errMsg string) (int64, error) {
	s.Lock()
	defer s.Unlock()
	now := ocpiTime(s.clock.Now())
	return s.changeOcpiPushesLocked(connectionId, modules, []store.OcpiPushStatus{store.OcpiPushPending},
		func(item *store.OcpiPushItem) {
			failed := copyOcpiPushItem(item)
			failed.Status = store.OcpiPushFailed
			failed.LastError = &errMsg
			failed.ClaimedUntil = nil
			failed.UpdatedAt = now
			s.ocpiPushes[item.Id] = failed
		}), nil
}

func (s *Store) CountDueOcpiPushes(_ context.Context, now time.Time) (int64, error) {
	s.Lock()
	defer s.Unlock()
	var n int64
	for _, item := range s.ocpiPushes {
		if item.Status == store.OcpiPushPending && !item.NextAttemptAt.After(now) {
			n++
		}
	}
	return n, nil
}

func (s *Store) PurgeFailedOcpiPushes(_ context.Context, olderThan time.Time) (int64, error) {
	s.Lock()
	defer s.Unlock()
	var n int64
	for id, item := range s.ocpiPushes {
		if item.Status == store.OcpiPushFailed && item.UpdatedAt.Before(olderThan) {
			delete(s.ocpiPushes, id)
			n++
		}
	}
	return n, nil
}

// ----- Location index -----

func (s *Store) TouchOcpiLocation(_ context.Context, entry *store.OcpiLocationIndexEntry) error {
	if err := store.CheckOcpiLocationIndexEntry(entry); err != nil {
		return err
	}
	org, _ := canonicalOrgId(entry.OrgId)
	s.Lock()
	defer s.Unlock()
	if !s.ocpiPartyOfOrgLocked(entry.PartyRef, org) {
		return fmt.Errorf("touch ocpi location %s: party %s of org %s: %w", entry.LocationId, entry.PartyRef, entry.OrgId, store.ErrNotFound)
	}
	stored := &store.OcpiLocationIndexEntry{
		LocationId: entry.LocationId, OrgId: org, PartyRef: entry.PartyRef, Publish: entry.Publish,
		LastUpdated: ocpiTime(entry.LastUpdated),
	}
	if old := s.ocpiLocationIndex[entry.LocationId]; old != nil && old.LastUpdated.After(stored.LastUpdated) {
		stored.LastUpdated = old.LastUpdated
	}
	s.ocpiLocationIndex[entry.LocationId] = stored
	return nil
}

func (s *Store) GetOcpiLocationIndex(_ context.Context, locationId string) (*store.OcpiLocationIndexEntry, error) {
	s.Lock()
	defer s.Unlock()
	if e := s.ocpiLocationIndex[locationId]; e != nil {
		return copyOf(e), nil
	}
	return nil, nil
}

func (s *Store) ListOcpiLocationIndex(_ context.Context, filter store.OcpiLocationIndexFilter, offset, limit int) ([]*store.OcpiLocationIndexEntry, int64, error) {
	s.Lock()
	defer s.Unlock()
	matches := []*store.OcpiLocationIndexEntry{}
	for _, e := range s.ocpiLocationIndex {
		if e.PartyRef != filter.PartyRef || (!filter.IncludeUnpublished && !e.Publish) ||
			(filter.UpdatedFrom != nil && e.LastUpdated.Before(*filter.UpdatedFrom)) ||
			(filter.UpdatedTo != nil && !e.LastUpdated.Before(*filter.UpdatedTo)) {
			continue
		}
		matches = append(matches, copyOf(e))
	}
	slices.SortFunc(matches, func(a, b *store.OcpiLocationIndexEntry) int {
		return cmp.Or(a.LastUpdated.Compare(b.LastUpdated), cmp.Compare(a.LocationId, b.LocationId))
	})
	total := int64(len(matches))
	page := matches[min(max(offset, 0), len(matches)):]
	if limit > 0 {
		page = page[:min(len(page), limit)]
	}
	return page, total, nil
}
