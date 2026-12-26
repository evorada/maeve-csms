// SPDX-License-Identifier: Apache-2.0

package storetest

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thoughtworks/maeve-csms/manager/store"
)

const (
	ocpiOrg      = "0193b2c4-0000-7000-8000-0000000000c1"
	ocpiOtherOrg = "0193b2c4-0000-7000-8000-0000000000c2"
)

// ocpiAt is a time that both stores keep as it is (microseconds).
var ocpiAt = time.Date(2026, 12, 1, 9, 30, 0, 123456000, time.UTC)

func ocpiConnectionId(n int) string {
	return fmt.Sprintf("0193b2c4-0000-7000-8000-00000000c%03d", n)
}

func ocpiParty(id, countryCode, partyId string) *store.OcpiTenantParty {
	return &store.OcpiTenantParty{
		Id: id, CountryCode: countryCode, PartyId: partyId, Internal: countryCode == store.OcpiInternalCountryCode,
		BusinessDetails: store.OcpiBusinessDetails{Name: "Party " + id}, Status: store.OcpiTenantPartyStatusActive,
	}
}

func syncOcpiParties(t *testing.T, s store.Engine, orgId string, parties ...*store.OcpiTenantParty) {
	t.Helper()
	require.NoError(t, s.SyncOcpiTenantParties(context.Background(), orgId, parties))
}

func ocpiPartyLines(parties []*store.OcpiTenantParty) []string {
	lines := make([]string, len(parties))
	for i, p := range parties {
		lines[i] = fmt.Sprintf("%s %s%s %s %s", p.Id, p.CountryCode, p.PartyId, p.Status, p.BusinessDetails.Name)
	}
	return lines
}

func newOcpiConnection(n int, orgId, partyRef string) *store.OcpiConnection {
	return &store.OcpiConnection{
		Id: ocpiConnectionId(n), OrgId: orgId, PartyRef: partyRef, Name: fmt.Sprintf("connection %d", n),
		Kind: store.OcpiConnectionKindDirect, Purpose: store.OcpiConnectionPurposeRoaming,
		Status: store.OcpiConnectionStatusConnected, InitiatedBy: store.OcpiConnectionInitiatorUs, Version: "2.2.1",
		CreatedAt: ocpiAt.Add(time.Duration(n) * time.Second),
	}
}

func createOcpiConnection(t *testing.T, s store.Engine, conn *store.OcpiConnection) *store.OcpiConnection {
	t.Helper()
	require.NoError(t, s.CreateOcpiConnection(context.Background(), conn))
	return conn
}

func ocpiConnectionIds(conns []*store.OcpiConnection) []string {
	ids := make([]string, len(conns))
	for i, c := range conns {
		ids[i] = c.Id
	}
	return ids
}

// ocpiTokenHash is a value of the length of a SHA-256 that the test can tell apart.
func ocpiTokenHash(b byte) []byte {
	return bytes.Repeat([]byte{b}, 32)
}

func setOcpiHubParty(t *testing.T, s store.Engine, party *store.OcpiHubParty) bool {
	t.Helper()
	applied, err := s.SetOcpiHubParty(context.Background(), party)
	require.NoError(t, err)
	return applied
}

// ocpiHubPartyLines names a page of the parties of the hub, which has total of them, as
// "<party> <role> <status>".
func ocpiHubPartyLines(t *testing.T, s store.Engine, connectionId string, offset, limit int, total int64) []string {
	t.Helper()
	parties, n, err := s.ListOcpiHubParties(context.Background(), connectionId, offset, limit)
	require.NoError(t, err)
	assert.Equal(t, total, n)
	lines := []string{}
	for _, p := range parties {
		lines = append(lines, p.CountryCode+p.PartyId+" "+p.Role+" "+p.Status)
	}
	return lines
}

func enqueueOcpiPush(t *testing.T, s store.Engine, item *store.OcpiPushItem) {
	t.Helper()
	require.NoError(t, s.EnqueueOcpiPush(context.Background(), item))
}

func listOcpiPushes(t *testing.T, s store.Engine, connectionId string, status store.OcpiPushStatus) []*store.OcpiPushItem {
	t.Helper()
	items, err := s.ListOcpiPushes(context.Background(), connectionId, status, 0)
	require.NoError(t, err)
	return items
}

// onlyOcpiPush returns the one item of the connection.
func onlyOcpiPush(t *testing.T, s store.Engine, connectionId string) *store.OcpiPushItem {
	t.Helper()
	items := listOcpiPushes(t, s, connectionId, "")
	require.Len(t, items, 1)
	return items[0]
}

func claimOcpiPushes(t *testing.T, s store.Engine, now time.Time, limit int) []*store.OcpiPushItem {
	t.Helper()
	items, err := s.ClaimOcpiPushes(context.Background(), now, time.Minute, limit, 0)
	require.NoError(t, err)
	return items
}

func ocpiPushKeys(items []*store.OcpiPushItem) []string {
	keys := make([]string, len(items))
	for i, item := range items {
		keys[i] = fmt.Sprintf("%s/%s %s %s", item.Module, item.ObjectKey, item.Operation, item.Status)
	}
	return keys
}

func ocpiLocationIds(entries []*store.OcpiLocationIndexEntry) []string {
	ids := make([]string, len(entries))
	for i, e := range entries {
		ids[i] = e.LocationId
	}
	return ids
}

// TestOcpiMultiPartyStore checks the stores of the multi-party OCPI role: the parties of
// the orgs, the connections to the peers with their sync state and hub parties, the push
// queue and the location index.
func TestOcpiMultiPartyStore(t *testing.T, newStore func(t *testing.T) store.Engine) {
	ctx := context.Background()

	// ----- Parties -----

	t.Run("a sync inserts and updates the parties of the org and retires the others", func(t *testing.T) {
		s := newStore(t)
		syncOcpiParties(t, s, ocpiOrg, ocpiParty("party-b", "GB", "BBB"), ocpiParty("party-a", "GB", "AAA"))
		parties, err := s.ListOcpiTenantParties(ctx, ocpiOrg)
		require.NoError(t, err)
		assert.Equal(t, []string{"party-a GBAAA active Party party-a", "party-b GBBBB active Party party-b"}, ocpiPartyLines(parties))
		created := parties[0]
		assert.Equal(t, ocpiOrg, created.OrgId)
		assert.False(t, created.CreatedAt.IsZero())

		renamed := ocpiParty("party-a", "GB", "AAA")
		renamed.BusinessDetails = store.OcpiBusinessDetails{Name: "Renamed", Website: ptr("https://a.example.com"),
			LogoUrl: ptr("https://a.example.com/logo.png")}
		renamed.Status = store.OcpiTenantPartyStatusDraft
		syncOcpiParties(t, s, ocpiOrg, renamed)
		parties, err = s.ListOcpiTenantParties(ctx, ocpiOrg)
		require.NoError(t, err)
		assert.Equal(t, []string{"party-a GBAAA draft Renamed", "party-b GBBBB retired Party party-b"}, ocpiPartyLines(parties))
		assert.Equal(t, renamed.BusinessDetails, parties[0].BusinessDetails)
		assert.Equal(t, created.CreatedAt, parties[0].CreatedAt)
		assert.False(t, parties[0].UpdatedAt.Before(created.UpdatedAt))

		got, err := s.GetOcpiTenantParty(ctx, "party-b")
		require.NoError(t, err)
		require.NotNil(t, got)
		assert.Equal(t, store.OcpiTenantPartyStatusRetired, got.Status)
		got, err = s.GetOcpiTenantParty(ctx, "party-z")
		require.NoError(t, err)
		assert.Nil(t, got)
	})

	t.Run("a code of another party is refused and the sync writes nothing", func(t *testing.T) {
		s := newStore(t)
		syncOcpiParties(t, s, ocpiOrg, ocpiParty("party-a", "GB", "AAA"))

		err := s.SyncOcpiTenantParties(ctx, ocpiOtherOrg, []*store.OcpiTenantParty{ocpiParty("party-c", "GB", "CCC"), ocpiParty("party-d", "GB", "AAA")})
		assert.ErrorIs(t, err, store.ErrOcpiPartyCodeTaken)
		assert.ErrorIs(t, err, store.ErrAlreadyExists)
		parties, err := s.ListOcpiTenantParties(ctx, ocpiOtherOrg)
		require.NoError(t, err)
		assert.Empty(t, parties)

		// a party of the same org with another id, too
		err = s.SyncOcpiTenantParties(ctx, ocpiOrg, []*store.OcpiTenantParty{ocpiParty("party-a", "GB", "AAA"), ocpiParty("party-a2", "GB", "AAA")})
		assert.ErrorIs(t, err, store.ErrOcpiPartyCodeTaken)
		parties, err = s.ListOcpiTenantParties(ctx, ocpiOrg)
		require.NoError(t, err)
		assert.Equal(t, []string{"party-a GBAAA active Party party-a"}, ocpiPartyLines(parties))

		// a draft party is not retired either
		draft := ocpiParty("party-a2", "GB", "AAA")
		draft.Status = store.OcpiTenantPartyStatusDraft
		err = s.SyncOcpiTenantParties(ctx, ocpiOrg, []*store.OcpiTenantParty{ocpiParty("party-a", "GB", "AAA"), draft})
		var taken *store.OcpiPartyCodeTakenError
		require.ErrorAs(t, err, &taken)
		assert.Equal(t, store.OcpiPartyCodeTakenError{PartyId: "party-a2", Code: "GBAAA"}, *taken)
	})

	t.Run("a party of the org may take the code of a retired party of the org", func(t *testing.T) {
		s := newStore(t)
		syncOcpiParties(t, s, ocpiOrg, ocpiParty("party-a", "GB", "AAA"))
		conn := createOcpiConnection(t, s, newOcpiConnection(1, ocpiOrg, "party-a"))

		// the platform deleted the party and made a new one with the same code
		syncOcpiParties(t, s, ocpiOrg, ocpiParty("party-a2", "GB", "AAA"))
		parties, err := s.ListOcpiTenantParties(ctx, ocpiOrg)
		require.NoError(t, err)
		assert.Equal(t, []string{"party-a GBAAA retired Party party-a", "party-a2 GBAAA active Party party-a2"}, ocpiPartyLines(parties))
		got, err := s.LookupOcpiTenantParty(ctx, ocpiOrg, "GB", "AAA")
		require.NoError(t, err)
		require.NotNil(t, got)
		assert.Equal(t, "party-a2", got.Id, "the lookup finds the party that is not retired")
		stored, err := s.GetOcpiConnection(ctx, conn.Id)
		require.NoError(t, err)
		assert.Equal(t, "party-a", stored.PartyRef, "the connection stays with the retired party")

		// the retired party cannot come back while the new one has the code, but it may
		// be listed as retired
		err = s.SyncOcpiTenantParties(ctx, ocpiOrg, []*store.OcpiTenantParty{ocpiParty("party-a2", "GB", "AAA"), ocpiParty("party-a", "GB", "AAA")})
		assert.ErrorIs(t, err, store.ErrOcpiPartyCodeTaken)
		retired := ocpiParty("party-a", "GB", "AAA")
		retired.Status = store.OcpiTenantPartyStatusRetired
		syncOcpiParties(t, s, ocpiOrg, ocpiParty("party-a2", "GB", "AAA"), retired)

		// once every party with the code is retired, the lookup finds the one changed last
		syncOcpiParties(t, s, ocpiOrg)
		got, err = s.LookupOcpiTenantParty(ctx, ocpiOrg, "GB", "AAA")
		require.NoError(t, err)
		require.NotNil(t, got)
		assert.Equal(t, store.OcpiTenantPartyStatusRetired, got.Status)
	})

	t.Run("another org cannot take a code that a party of an org has or had", func(t *testing.T) {
		s := newStore(t)
		syncOcpiParties(t, s, ocpiOrg, ocpiParty("party-a", "GB", "AAA"))
		syncOcpiParties(t, s, ocpiOrg)
		got, err := s.GetOcpiTenantParty(ctx, "party-a")
		require.NoError(t, err)
		require.Equal(t, store.OcpiTenantPartyStatusRetired, got.Status)

		err = s.SyncOcpiTenantParties(ctx, ocpiOtherOrg, []*store.OcpiTenantParty{ocpiParty("party-c", "GB", "AAA")})
		var taken *store.OcpiPartyCodeTakenError
		require.ErrorAs(t, err, &taken)
		assert.Equal(t, store.OcpiPartyCodeTakenError{PartyId: "party-c", Code: "GBAAA"}, *taken)
		parties, err := s.ListOcpiTenantParties(ctx, ocpiOtherOrg)
		require.NoError(t, err)
		assert.Empty(t, parties)

		// not even as a retired party
		retired := ocpiParty("party-c", "GB", "AAA")
		retired.Status = store.OcpiTenantPartyStatusRetired
		assert.ErrorIs(t, s.SyncOcpiTenantParties(ctx, ocpiOtherOrg, []*store.OcpiTenantParty{retired}), store.ErrOcpiPartyCodeTaken)
	})

	t.Run("a code is free for another org once the parties of its org are purged", func(t *testing.T) {
		s := newStore(t)
		require.NoError(t, s.PutTenant(ctx, minimalTenant(ocpiOrg, "ocpi-org", "ocpi1")))
		syncOcpiParties(t, s, ocpiOrg, ocpiParty("party-a", "GB", "AAA"))
		syncOcpiParties(t, s, ocpiOrg)
		beginTestPurge(t, s, ocpiOrg)
		deleted, err := s.PurgeTenantTable(ctx, ocpiOrg, "ocpi_tenant_parties", 100)
		require.NoError(t, err)
		assert.Equal(t, int64(1), deleted)

		syncOcpiParties(t, s, ocpiOtherOrg, ocpiParty("party-c", "GB", "AAA"))
		got, err := s.LookupOcpiTenantParty(ctx, ocpiOtherOrg, "GB", "AAA")
		require.NoError(t, err)
		require.NotNil(t, got)
		assert.Equal(t, "party-c", got.Id)
	})

	t.Run("an id of a party of another org is refused", func(t *testing.T) {
		s := newStore(t)
		syncOcpiParties(t, s, ocpiOrg, ocpiParty("party-a", "GB", "AAA"))
		err := s.SyncOcpiTenantParties(ctx, ocpiOtherOrg, []*store.OcpiTenantParty{ocpiParty("party-a", "GB", "ZZZ")})
		assert.ErrorIs(t, err, store.ErrAlreadyExists)
		assert.NotErrorIs(t, err, store.ErrOcpiPartyCodeTaken)
		got, err := s.GetOcpiTenantParty(ctx, "party-a")
		require.NoError(t, err)
		assert.Equal(t, ocpiOrg, got.OrgId)
		assert.Equal(t, "AAA", got.PartyId)

		named := ocpiParty("party-b", "GB", "BBB")
		named.OrgId = ocpiOtherOrg
		assert.Error(t, s.SyncOcpiTenantParties(ctx, ocpiOrg, []*store.OcpiTenantParty{named}))
	})

	t.Run("a party is internal exactly when its country code is XX", func(t *testing.T) {
		s := newStore(t)
		external := ocpiParty("party-x", "XX", "ABC")
		external.Internal = false
		assert.Error(t, s.SyncOcpiTenantParties(ctx, ocpiOrg, []*store.OcpiTenantParty{external}))
		internal := ocpiParty("party-g", "GB", "ABC")
		internal.Internal = true
		assert.Error(t, s.SyncOcpiTenantParties(ctx, ocpiOrg, []*store.OcpiTenantParty{internal}))
		for _, bad := range []*store.OcpiTenantParty{ocpiParty("party-l", "gb", "ABC"), ocpiParty("party-p", "GB", "AB"), ocpiParty("", "GB", "ABC")} {
			assert.Error(t, s.SyncOcpiTenantParties(ctx, ocpiOrg, []*store.OcpiTenantParty{bad}))
		}

		syncOcpiParties(t, s, ocpiOrg, ocpiParty("party-x", "XX", "ABC"))
		got, err := s.LookupOcpiTenantParty(ctx, ocpiOrg, "XX", "ABC")
		require.NoError(t, err)
		require.NotNil(t, got)
		assert.True(t, got.Internal)
	})

	t.Run("a lookup compares the stored upper case codes within the org", func(t *testing.T) {
		s := newStore(t)
		syncOcpiParties(t, s, ocpiOrg, ocpiParty("party-a", "GB", "AAA"))
		got, err := s.LookupOcpiTenantParty(ctx, ocpiOrg, "GB", "AAA")
		require.NoError(t, err)
		require.NotNil(t, got)
		assert.Equal(t, "party-a", got.Id)
		for _, codes := range [][3]string{{ocpiOrg, "gb", "aaa"}, {ocpiOrg, "GB", "aaa"}, {ocpiOtherOrg, "GB", "AAA"}} {
			got, err := s.LookupOcpiTenantParty(ctx, codes[0], codes[1], codes[2])
			require.NoError(t, err)
			assert.Nil(t, got, codes)
		}
	})

	// ----- Connections -----

	t.Run("a connection is stored as it is given, with its sealed token", func(t *testing.T) {
		s := newStore(t)
		syncOcpiParties(t, s, ocpiOrg, ocpiParty("party-a", "GB", "AAA"))
		registered := ocpiAt.Add(789) // nanoseconds are not kept
		conn := newOcpiConnection(1, ocpiOrg, "party-a")
		conn.PeerVersionsUrl = "https://emsp.example.com/ocpi/versions"
		conn.PeerVersionUrl = "https://emsp.example.com/ocpi/2.2.1"
		conn.PeerRoles = []store.OcpiPeerRole{
			{Role: "EMSP", CountryCode: "NL", PartyId: "EMS",
				BusinessDetails: &store.OcpiBusinessDetails{Name: "Mobility", Website: ptr("https://emsp.example.com")}},
			{Role: "NSP", CountryCode: "NL", PartyId: "NSP"},
		}
		conn.PeerEndpoints = []store.OcpiPeerEndpoint{
			{Identifier: "sessions", Role: "RECEIVER", Url: "https://emsp.example.com/ocpi/2.2.1/sessions"},
			{Identifier: "tokens", Role: "SENDER", Url: "https://emsp.example.com/ocpi/2.2.1/tokens"},
		}
		conn.InboundTokenHash = ocpiTokenHash(1)
		conn.OutboundToken = &store.SealedSecret{KeyId: "key-2026", Ciphertext: []byte{0, 1, 2, 0xfe, 0xff, 0}}
		conn.DisabledModules = []string{"commands", "tariffs"}
		conn.LastError = ptr("the peer answered 503")
		conn.RegisteredAt = &registered
		conn.UpdatedAt = ocpiAt.Add(time.Hour)
		event := testOutboxEvent(ocpiOrg, "ocpi.connection.created", "conn-1")
		require.NoError(t, s.CreateOcpiConnection(ctx, conn, event))
		assert.Equal(t, ocpiAt.Add(time.Second), conn.CreatedAt)
		assert.Equal(t, ocpiAt.Add(time.Hour), conn.UpdatedAt)

		got, err := s.GetOcpiConnection(ctx, conn.Id)
		require.NoError(t, err)
		want := *conn
		wantRegistered := registered.Truncate(time.Microsecond)
		want.RegisteredAt = &wantRegistered
		assert.Equal(t, &want, got)
		assert.Equal(t, []string{event.Id}, outboxIds(relayAll(t, s)))

		got, err = s.LookupOcpiConnectionByInboundToken(ctx, ocpiTokenHash(1))
		require.NoError(t, err)
		require.NotNil(t, got)
		assert.Equal(t, conn.Id, got.Id)
		got, err = s.GetOcpiConnection(ctx, strings.ToUpper(conn.Id))
		require.NoError(t, err)
		require.NotNil(t, got)
		for _, missing := range [][]byte{ocpiTokenHash(2), nil} {
			got, err = s.LookupOcpiConnectionByInboundToken(ctx, missing)
			require.NoError(t, err)
			assert.Nil(t, got)
		}
		for _, missing := range []string{ocpiConnectionId(9), "not-a-uuid"} {
			got, err = s.GetOcpiConnection(ctx, missing)
			require.NoError(t, err)
			assert.Nil(t, got)
		}
	})

	t.Run("a connection without tokens, roles or times", func(t *testing.T) {
		s := newStore(t)
		syncOcpiParties(t, s, ocpiOrg, ocpiParty("party-a", "GB", "AAA"))
		before := time.Now().Add(-time.Minute)
		conn := newOcpiConnection(1, ocpiOrg, "party-a")
		conn.CreatedAt = time.Time{}
		conn.Status = store.OcpiConnectionStatusPending
		createOcpiConnection(t, s, conn)
		assert.True(t, conn.CreatedAt.After(before))
		assert.True(t, conn.UpdatedAt.After(before))

		got, err := s.GetOcpiConnection(ctx, conn.Id)
		require.NoError(t, err)
		assert.Empty(t, got.PeerRoles)
		assert.Empty(t, got.PeerEndpoints)
		assert.Empty(t, got.DisabledModules)
		assert.Nil(t, got.InboundTokenHash)
		assert.Nil(t, got.OutboundToken)
		assert.Nil(t, got.RegisteredAt)
		assert.Nil(t, got.LastError)
		assert.Equal(t, conn.CreatedAt, got.CreatedAt)
	})

	t.Run("a connection belongs to a party of its org", func(t *testing.T) {
		s := newStore(t)
		syncOcpiParties(t, s, ocpiOrg, ocpiParty("party-a", "GB", "AAA"))
		syncOcpiParties(t, s, ocpiOtherOrg, ocpiParty("party-o", "GB", "OOO"))
		for _, conn := range []*store.OcpiConnection{newOcpiConnection(1, ocpiOrg, "party-o"), newOcpiConnection(2, ocpiOrg, "party-z")} {
			assert.ErrorIs(t, s.CreateOcpiConnection(ctx, conn), store.ErrNotFound)
		}
		bad := newOcpiConnection(3, ocpiOrg, "party-a")
		bad.InboundTokenHash = []byte("a token, not its hash")
		assert.Error(t, s.CreateOcpiConnection(ctx, bad))
		bad = newOcpiConnection(4, ocpiOrg, "party-a")
		bad.Kind = "peer"
		assert.Error(t, s.CreateOcpiConnection(ctx, bad))
		conns, err := s.ListOcpiConnections(ctx, store.OcpiConnectionFilter{OrgId: ocpiOrg})
		require.NoError(t, err)
		assert.Empty(t, conns)
	})

	t.Run("the id and the inbound token hash of a connection are its own", func(t *testing.T) {
		s := newStore(t)
		syncOcpiParties(t, s, ocpiOrg, ocpiParty("party-a", "GB", "AAA"))
		first := newOcpiConnection(1, ocpiOrg, "party-a")
		first.InboundTokenHash = ocpiTokenHash(1)
		createOcpiConnection(t, s, first)

		again := newOcpiConnection(1, ocpiOrg, "party-a")
		assert.ErrorIs(t, s.CreateOcpiConnection(ctx, again), store.ErrAlreadyExists)
		second := newOcpiConnection(2, ocpiOrg, "party-a")
		second.InboundTokenHash = ocpiTokenHash(1)
		assert.ErrorIs(t, s.CreateOcpiConnection(ctx, second), store.ErrAlreadyExists)

		second.InboundTokenHash = ocpiTokenHash(2)
		createOcpiConnection(t, s, second)
		second.InboundTokenHash = ocpiTokenHash(1)
		assert.ErrorIs(t, s.UpdateOcpiConnection(ctx, second), store.ErrAlreadyExists)
		got, err := s.LookupOcpiConnectionByInboundToken(ctx, ocpiTokenHash(1))
		require.NoError(t, err)
		assert.Equal(t, first.Id, got.Id)
	})

	t.Run("a connection is found by its current and by its previous inbound token hash", func(t *testing.T) {
		s := newStore(t)
		syncOcpiParties(t, s, ocpiOrg, ocpiParty("party-a", "GB", "AAA"))
		first := newOcpiConnection(1, ocpiOrg, "party-a")
		first.InboundTokenHash = ocpiTokenHash(1)
		createOcpiConnection(t, s, first)
		first.InboundTokenHash, first.PreviousInboundTokenHash = ocpiTokenHash(2), ocpiTokenHash(1)
		require.NoError(t, s.UpdateOcpiConnection(ctx, first))
		got, err := s.GetOcpiConnection(ctx, first.Id)
		require.NoError(t, err)
		assert.Equal(t, ocpiTokenHash(2), got.InboundTokenHash)
		assert.Equal(t, ocpiTokenHash(1), got.PreviousInboundTokenHash)
		for _, hash := range [][]byte{ocpiTokenHash(1), ocpiTokenHash(2)} {
			got, err := s.LookupOcpiConnectionByInboundToken(ctx, hash)
			require.NoError(t, err)
			require.NotNil(t, got)
			assert.Equal(t, first.Id, got.Id)
		}

		// a hash in either column of another connection is taken
		for _, hashes := range [][2][]byte{{ocpiTokenHash(1), nil}, {ocpiTokenHash(2), nil}, {ocpiTokenHash(3), ocpiTokenHash(1)}, {ocpiTokenHash(3), ocpiTokenHash(2)}} {
			second := newOcpiConnection(2, ocpiOrg, "party-a")
			second.InboundTokenHash, second.PreviousInboundTokenHash = hashes[0], hashes[1]
			assert.ErrorIs(t, s.CreateOcpiConnection(ctx, second), store.ErrAlreadyExists)
		}
		second := createOcpiConnection(t, s, newOcpiConnection(2, ocpiOrg, "party-a"))
		second.InboundTokenHash, second.PreviousInboundTokenHash = ocpiTokenHash(3), ocpiTokenHash(1)
		assert.ErrorIs(t, s.UpdateOcpiConnection(ctx, second), store.ErrAlreadyExists)

		// a previous hash needs another current one, and both are SHA-256 values
		for _, hashes := range [][2][]byte{{nil, ocpiTokenHash(4)}, {ocpiTokenHash(4), ocpiTokenHash(4)}, {ocpiTokenHash(4), []byte("a token")}} {
			second.InboundTokenHash, second.PreviousInboundTokenHash = hashes[0], hashes[1]
			assert.Error(t, s.UpdateOcpiConnection(ctx, second))
		}

		// clearing the previous hash ends the old token
		first.PreviousInboundTokenHash = nil
		require.NoError(t, s.UpdateOcpiConnection(ctx, first))
		got, err = s.LookupOcpiConnectionByInboundToken(ctx, ocpiTokenHash(1))
		require.NoError(t, err)
		assert.Nil(t, got)
		got, err = s.GetOcpiConnection(ctx, first.Id)
		require.NoError(t, err)
		assert.Nil(t, got.PreviousInboundTokenHash)
	})

	t.Run("an update with a stale UpdatedAt is refused and writes none of its events", func(t *testing.T) {
		s := newStore(t)
		syncOcpiParties(t, s, ocpiOrg, ocpiParty("party-a", "GB", "AAA"), ocpiParty("party-b", "GB", "BBB"))
		conn := newOcpiConnection(1, ocpiOrg, "party-a")
		conn.InboundTokenHash = ocpiTokenHash(1)
		conn.OutboundToken = &store.SealedSecret{KeyId: "key-1", Ciphertext: []byte("sealed")}
		createOcpiConnection(t, s, conn)
		stale := *conn

		conn.Name = "renamed"
		conn.Status = store.OcpiConnectionStatusSuspended
		conn.InboundTokenHash = nil
		conn.OutboundToken = nil
		conn.PartyRef = "party-b" // not changed by an update
		updated := testOutboxEvent(ocpiOrg, "ocpi.connection.updated", "conn-1")
		require.NoError(t, s.UpdateOcpiConnection(ctx, conn, updated))
		assert.True(t, conn.UpdatedAt.After(stale.UpdatedAt))

		stale.Name = "lost"
		lost := testOutboxEvent(ocpiOrg, "ocpi.connection.updated", "conn-1")
		err := s.UpdateOcpiConnection(ctx, &stale, lost)
		assert.ErrorIs(t, err, store.ErrOcpiConnectionConflict)
		assert.ErrorIs(t, err, store.ErrVersionConflict)
		assert.Equal(t, []string{updated.Id}, outboxIds(relayAll(t, s)))

		got, err := s.GetOcpiConnection(ctx, conn.Id)
		require.NoError(t, err)
		assert.Equal(t, "renamed", got.Name)
		assert.Equal(t, store.OcpiConnectionStatusSuspended, got.Status)
		assert.Equal(t, "party-a", got.PartyRef)
		assert.Nil(t, got.InboundTokenHash)
		assert.Nil(t, got.OutboundToken)
		assert.Equal(t, conn.UpdatedAt, got.UpdatedAt)

		// two updates in a row each get a later UpdatedAt
		require.NoError(t, s.UpdateOcpiConnection(ctx, got))
		assert.True(t, got.UpdatedAt.After(conn.UpdatedAt))

		missing := newOcpiConnection(9, ocpiOrg, "party-a")
		assert.ErrorIs(t, s.UpdateOcpiConnection(ctx, missing), store.ErrNotFound)
	})

	t.Run("the connections are listed by org, party and status in the order of their creation", func(t *testing.T) {
		s := newStore(t)
		syncOcpiParties(t, s, ocpiOrg, ocpiParty("party-a", "GB", "AAA"), ocpiParty("party-b", "GB", "BBB"))
		syncOcpiParties(t, s, ocpiOtherOrg, ocpiParty("party-o", "GB", "OOO"))
		third := newOcpiConnection(3, ocpiOrg, "party-a")
		third.Status = store.OcpiConnectionStatusPending
		second := newOcpiConnection(2, ocpiOrg, "party-b")
		second.Status = store.OcpiConnectionStatusClosed
		for _, conn := range []*store.OcpiConnection{third, newOcpiConnection(1, ocpiOrg, "party-a"), second, newOcpiConnection(4, ocpiOtherOrg, "party-o")} {
			createOcpiConnection(t, s, conn)
		}

		list := func(filter store.OcpiConnectionFilter) []string {
			conns, err := s.ListOcpiConnections(ctx, filter)
			require.NoError(t, err)
			return ocpiConnectionIds(conns)
		}
		assert.Equal(t, []string{ocpiConnectionId(1), ocpiConnectionId(2), ocpiConnectionId(3)}, list(store.OcpiConnectionFilter{OrgId: ocpiOrg}))
		assert.Equal(t, []string{ocpiConnectionId(1), ocpiConnectionId(3)}, list(store.OcpiConnectionFilter{OrgId: ocpiOrg, PartyRef: ptr("party-a")}))
		assert.Equal(t, []string{ocpiConnectionId(2), ocpiConnectionId(3)}, list(store.OcpiConnectionFilter{OrgId: ocpiOrg,
			Statuses: []store.OcpiConnectionStatus{store.OcpiConnectionStatusPending, store.OcpiConnectionStatusClosed}}))
		assert.Equal(t, []string{ocpiConnectionId(4)}, list(store.OcpiConnectionFilter{OrgId: ocpiOtherOrg}))
		assert.Empty(t, list(store.OcpiConnectionFilter{OrgId: ocpiOrg, PartyRef: ptr("party-o")}))
	})

	t.Run("the connections to a peer party: direct ones first, then hubs that list it", func(t *testing.T) {
		s := newStore(t)
		syncOcpiParties(t, s, ocpiOrg, ocpiParty("party-a", "GB", "AAA"), ocpiParty("party-b", "GB", "BBB"))
		peer := []store.OcpiPeerRole{{Role: "EMSP", CountryCode: "NL", PartyId: "EMS"}}
		hub := newOcpiConnection(1, ocpiOrg, "party-a") // created first, listed after the direct ones
		hub.Kind = store.OcpiConnectionKindHub
		hub.PeerRoles = []store.OcpiPeerRole{{Role: "HUB", CountryCode: "DE", PartyId: "HUB"}}
		direct := newOcpiConnection(2, ocpiOrg, "party-a")
		direct.PeerRoles = append([]store.OcpiPeerRole{{Role: "NSP", CountryCode: "NL", PartyId: "NSP"}}, peer...)
		hubAndRole := newOcpiConnection(3, ocpiOrg, "party-a") // a hub that has the role comes once, as a direct one
		hubAndRole.Kind = store.OcpiConnectionKindHub
		hubAndRole.PeerRoles = peer
		closed := newOcpiConnection(4, ocpiOrg, "party-a")
		closed.Status, closed.PeerRoles = store.OcpiConnectionStatusClosed, peer
		failed := newOcpiConnection(5, ocpiOrg, "party-a")
		failed.Status, failed.PeerRoles = store.OcpiConnectionStatusFailed, peer
		otherParty := newOcpiConnection(6, ocpiOrg, "party-b")
		otherParty.PeerRoles = peer
		directNotHub := newOcpiConnection(7, ocpiOrg, "party-a") // lists the party as a hub would, but is no hub
		for _, conn := range []*store.OcpiConnection{hub, direct, hubAndRole, closed, failed, otherParty, directNotHub} {
			createOcpiConnection(t, s, conn)
		}
		for _, id := range []string{hub.Id, hubAndRole.Id, directNotHub.Id} {
			require.True(t, setOcpiHubParty(t, s, &store.OcpiHubParty{ConnectionId: id, CountryCode: "NL", PartyId: "EMS",
				Role: "EMSP", Status: "CONNECTED", LastUpdated: ocpiAt}))
		}

		found, err := s.FindOcpiConnectionsForPeerParty(ctx, "party-a", "NL", "EMS")
		require.NoError(t, err)
		assert.Equal(t, []string{direct.Id, hubAndRole.Id, hub.Id}, ocpiConnectionIds(found))
		found, err = s.FindOcpiConnectionsForPeerParty(ctx, "party-a", "nl", "ems")
		require.NoError(t, err)
		assert.Empty(t, found)
		found, err = s.FindOcpiConnectionsForPeerParty(ctx, "party-b", "NL", "EMS")
		require.NoError(t, err)
		assert.Equal(t, []string{otherParty.Id}, ocpiConnectionIds(found))
	})

	// ----- Module syncs and hub parties -----

	t.Run("a module sync counts the failures since the last success", func(t *testing.T) {
		s := newStore(t)
		syncOcpiParties(t, s, ocpiOrg, ocpiParty("party-a", "GB", "AAA"))
		conn := createOcpiConnection(t, s, newOcpiConnection(1, ocpiOrg, "party-a"))
		record := func(module string, direction store.OcpiSyncDirection, at time.Time, syncErr *string) *store.OcpiModuleSync {
			m, err := s.RecordOcpiModuleSync(ctx, conn.Id, module, direction, at, syncErr)
			require.NoError(t, err)
			return m
		}

		m := record("locations", store.OcpiSyncPush, ocpiAt, nil)
		assert.Equal(t, &store.OcpiModuleSync{ConnectionId: conn.Id, Module: "locations", Direction: store.OcpiSyncPush,
			LastSuccessAt: &ocpiAt}, m)
		record("locations", store.OcpiSyncPush, ocpiAt.Add(time.Minute), ptr("timeout"))
		m = record("locations", store.OcpiSyncPush, ocpiAt.Add(2*time.Minute), ptr("503"))
		assert.Equal(t, 2, m.ConsecutiveFailures)
		assert.Equal(t, ocpiAt, *m.LastSuccessAt)
		assert.Equal(t, ocpiAt.Add(2*time.Minute), *m.LastFailureAt)
		assert.Equal(t, "503", *m.LastError)
		m = record("locations", store.OcpiSyncPush, ocpiAt.Add(3*time.Minute), nil)
		assert.Equal(t, 0, m.ConsecutiveFailures)
		assert.Equal(t, ocpiAt.Add(3*time.Minute), *m.LastSuccessAt)
		record("cdrs", store.OcpiSyncPull, ocpiAt, ptr("refused"))
		record("cdrs", store.OcpiSyncPush, ocpiAt, nil)

		syncs, err := s.ListOcpiModuleSyncs(ctx, conn.Id)
		require.NoError(t, err)
		var lines []string
		for _, m := range syncs {
			lines = append(lines, fmt.Sprintf("%s/%s %d", m.Module, m.Direction, m.ConsecutiveFailures))
		}
		assert.Equal(t, []string{"cdrs/pull 1", "cdrs/push 0", "locations/push 0"}, lines)

		_, err = s.RecordOcpiModuleSync(ctx, ocpiConnectionId(9), "cdrs", store.OcpiSyncPush, ocpiAt, nil)
		assert.ErrorIs(t, err, store.ErrNotFound)
		_, err = s.RecordOcpiModuleSync(ctx, conn.Id, "cdrs", "sideways", ocpiAt, nil)
		assert.Error(t, err)
	})

	t.Run("the parties of a hub are stored by their key", func(t *testing.T) {
		s := newStore(t)
		syncOcpiParties(t, s, ocpiOrg, ocpiParty("party-a", "GB", "AAA"))
		conn := newOcpiConnection(1, ocpiOrg, "party-a")
		conn.Kind = store.OcpiConnectionKindHub
		createOcpiConnection(t, s, conn)
		set := func(countryCode, partyId, role, status string, at time.Time) {
			require.True(t, setOcpiHubParty(t, s, &store.OcpiHubParty{ConnectionId: conn.Id, CountryCode: countryCode,
				PartyId: partyId, Role: role, Status: status, LastUpdated: at}))
		}
		set("NL", "EMS", "EMSP", "CONNECTED", ocpiAt)
		set("NL", "EMS", "EMSP", "OFFLINE", ocpiAt.Add(time.Minute))
		set("NL", "EMS", "CPO", "PLANNED", ocpiAt)
		set("DE", "ABC", "EMSP", "CONNECTED", ocpiAt)

		got, err := s.GetOcpiHubParty(ctx, conn.Id, "NL", "EMS", "EMSP")
		require.NoError(t, err)
		assert.Equal(t, &store.OcpiHubParty{ConnectionId: conn.Id, CountryCode: "NL", PartyId: "EMS", Role: "EMSP",
			Status: "OFFLINE", LastUpdated: ocpiAt.Add(time.Minute)}, got)
		got, err = s.GetOcpiHubParty(ctx, conn.Id, "NL", "EMS", "NSP")
		require.NoError(t, err)
		assert.Nil(t, got)

		assert.Equal(t, []string{"DEABC EMSP CONNECTED", "NLEMS CPO PLANNED", "NLEMS EMSP OFFLINE"}, ocpiHubPartyLines(t, s, conn.Id, 0, 0, 3))
		assert.Equal(t, []string{"NLEMS CPO PLANNED"}, ocpiHubPartyLines(t, s, conn.Id, 1, 1, 3))
		assert.Equal(t, []string{}, ocpiHubPartyLines(t, s, conn.Id, 3, 1, 3))
		assert.Equal(t, []string{}, ocpiHubPartyLines(t, s, ocpiConnectionId(9), 0, 0, 0))

		// without a role: EMSP, else the first one
		set("NL", "CPX", "OTHER", "CONNECTED", ocpiAt)
		set("NL", "CPX", "CPO", "CONNECTED", ocpiAt)
		for partyId, role := range map[string]string{"EMS": "EMSP", "CPX": "CPO"} {
			got, err = s.GetOcpiHubParty(ctx, conn.Id, "NL", partyId, "")
			require.NoError(t, err)
			require.NotNil(t, got)
			assert.Equal(t, role, got.Role)
		}

		_, err = s.SetOcpiHubParty(ctx, &store.OcpiHubParty{ConnectionId: ocpiConnectionId(9), CountryCode: "NL",
			PartyId: "EMS", Role: "EMSP", Status: "CONNECTED", LastUpdated: ocpiAt})
		assert.ErrorIs(t, err, store.ErrNotFound)
		for _, change := range []func(p *store.OcpiHubParty){
			func(p *store.OcpiHubParty) { p.Status = "connected" },
			func(p *store.OcpiHubParty) { p.PartyId = "ems" },
			func(p *store.OcpiHubParty) { p.CountryCode = "N\x00" },
			func(p *store.OcpiHubParty) { p.LastUpdated = time.Time{} },
		} {
			party := &store.OcpiHubParty{ConnectionId: conn.Id, CountryCode: "NL", PartyId: "EMS", Role: "EMSP", Status: "CONNECTED", LastUpdated: ocpiAt}
			change(party)
			_, err = s.SetOcpiHubParty(ctx, party)
			assert.Error(t, err)
		}
	})

	t.Run("an older update of a party of a hub changes nothing, one of the same time does", func(t *testing.T) {
		s := newStore(t)
		syncOcpiParties(t, s, ocpiOrg, ocpiParty("party-a", "GB", "AAA"))
		conn := createOcpiConnection(t, s, newOcpiConnection(1, ocpiOrg, "party-a"))
		set := func(status string, at time.Time) bool {
			return setOcpiHubParty(t, s, &store.OcpiHubParty{ConnectionId: conn.Id, CountryCode: "NL", PartyId: "EMS", Role: "EMSP",
				Status: status, LastUpdated: at})
		}
		require.True(t, set("CONNECTED", ocpiAt))
		assert.False(t, set("OFFLINE", ocpiAt.Add(-time.Microsecond)))
		assert.Equal(t, []string{"NLEMS EMSP CONNECTED"}, ocpiHubPartyLines(t, s, conn.Id, 0, 0, 1))
		assert.True(t, set("OFFLINE", ocpiAt))
		assert.Equal(t, []string{"NLEMS EMSP OFFLINE"}, ocpiHubPartyLines(t, s, conn.Id, 0, 0, 1))

		// a push and a pull at the same time: whatever comes first, the newest stays
		var wg sync.WaitGroup
		for i := range 20 {
			status := "PLANNED"
			if i == 13 {
				status = "SUSPENDED"
			}
			wg.Go(func() {
				at := ocpiAt.Add(time.Duration(i) * time.Second)
				if i == 13 {
					at = ocpiAt.Add(time.Hour)
				}
				_, err := s.SetOcpiHubParty(ctx, &store.OcpiHubParty{ConnectionId: conn.Id, CountryCode: "NL", PartyId: "EMS", Role: "EMSP",
					Status: status, LastUpdated: at})
				assert.NoError(t, err)
			})
		}
		wg.Wait()
		assert.Equal(t, []string{"NLEMS EMSP SUSPENDED"}, ocpiHubPartyLines(t, s, conn.Id, 0, 0, 1))
	})

	t.Run("what the list of a hub says of a sender", func(t *testing.T) {
		s := newStore(t)
		syncOcpiParties(t, s, ocpiOrg, ocpiParty("party-a", "GB", "AAA"))
		conn := createOcpiConnection(t, s, newOcpiConnection(1, ocpiOrg, "party-a"))
		other := createOcpiConnection(t, s, newOcpiConnection(2, ocpiOrg, "party-a"))
		sender := func(connectionId, partyId string) store.OcpiHubSender {
			t.Helper()
			// in a transaction it sees what the transaction wrote
			var in store.OcpiHubSender
			require.NoError(t, s.RunInTx(ctx, func(ctx context.Context) (err error) {
				in, err = s.LookupOcpiHubSender(ctx, connectionId, "NL", partyId)
				return err
			}))
			got, err := s.LookupOcpiHubSender(ctx, connectionId, "NL", partyId)
			require.NoError(t, err)
			assert.Equal(t, got, in)
			return got
		}
		assert.Equal(t, store.OcpiHubSenderNoList, sender(conn.Id, "CON"))
		for _, p := range []struct{ partyId, role, status string }{
			{"CON", "EMSP", "CONNECTED"}, {"PLA", "EMSP", "PLANNED"}, {"OFF", "EMSP", "OFFLINE"}, {"NSP", "NSP", "CONNECTED"},
			{"SUS", "EMSP", "SUSPENDED"}, {"TWO", "EMSP", "SUSPENDED"}, {"TWO", "CPO", "CONNECTED"},
		} {
			setOcpiHubParty(t, s, &store.OcpiHubParty{ConnectionId: conn.Id, CountryCode: "NL", PartyId: p.partyId, Role: p.role, Status: p.status, LastUpdated: ocpiAt})
		}
		for partyId, want := range map[string]store.OcpiHubSender{
			"CON": store.OcpiHubSenderListed, "PLA": store.OcpiHubSenderListed, "OFF": store.OcpiHubSenderListed, "NSP": store.OcpiHubSenderListed,
			"TWO": store.OcpiHubSenderListed, "SUS": store.OcpiHubSenderSuspended, "ABC": store.OcpiHubSenderUnknown,
		} {
			assert.Equal(t, want, sender(conn.Id, partyId), partyId)
		}
		assert.Equal(t, store.OcpiHubSenderNoList, sender(other.Id, "CON"), "the list of another hub")
		assert.Equal(t, store.OcpiHubSenderNoList, sender(ocpiConnectionId(9), "CON"))
		assert.Equal(t, store.OcpiHubSenderNoList, sender("no id", "CON"))
	})

	// ----- Push queue -----

	newQueue := func(t *testing.T) (store.Engine, string) {
		s := newStore(t)
		syncOcpiParties(t, s, ocpiOrg, ocpiParty("party-a", "GB", "AAA"))
		return s, createOcpiConnection(t, s, newOcpiConnection(1, ocpiOrg, "party-a")).Id
	}
	push := func(connectionId, objectKey string, op store.OcpiPushOperation, payload string, next time.Time) *store.OcpiPushItem {
		item := &store.OcpiPushItem{ConnectionId: connectionId, Module: "locations", ObjectKey: objectKey, Operation: op,
			NextAttemptAt: next}
		if payload != "" {
			item.Payload = json.RawMessage(payload)
		}
		return item
	}

	t.Run("a push merges into the pending item of its object by the precedence of the operations", func(t *testing.T) {
		s, conn := newQueue(t)
		enqueueOcpiPush(t, s, push(conn, "LOC1", store.OcpiPushPatch, `{"a":1}`, ocpiAt))
		enqueueOcpiPush(t, s, push(conn, "LOC1", store.OcpiPushPatch, `{"a":2}`, ocpiAt))
		item := onlyOcpiPush(t, s, conn)
		assert.Equal(t, store.OcpiPushPatch, item.Operation)
		assert.JSONEq(t, `{"a":2}`, string(item.Payload))
		assert.Equal(t, store.OcpiPushPending, item.Status)
		assert.Equal(t, 0, item.Attempts)
		first := item.Id

		enqueueOcpiPush(t, s, push(conn, "LOC1", store.OcpiPushPut, `{"put":1}`, ocpiAt))
		item = onlyOcpiPush(t, s, conn)
		assert.Equal(t, store.OcpiPushPut, item.Operation)
		assert.JSONEq(t, `{"put":1}`, string(item.Payload))

		toPeer := push(conn, "LOC1", store.OcpiPushPatch, `{"b":1}`, ocpiAt)
		toPeer.ToCountryCode, toPeer.ToPartyId = ptr("NL"), ptr("EMS")
		enqueueOcpiPush(t, s, toPeer)
		item = onlyOcpiPush(t, s, conn)
		assert.Equal(t, store.OcpiPushPut, item.Operation)
		assert.JSONEq(t, `{"put":1}`, string(item.Payload))
		assert.Equal(t, "NL", *item.ToCountryCode)

		enqueueOcpiPush(t, s, push(conn, "LOC1", store.OcpiPushDelete, "", ocpiAt))
		item = onlyOcpiPush(t, s, conn)
		assert.Equal(t, store.OcpiPushDelete, item.Operation)
		assert.Nil(t, item.Payload)
		assert.Equal(t, "EMS", *item.ToPartyId, "kept when the new push names no peer")
		assert.Equal(t, first, item.Id)

		enqueueOcpiPush(t, s, push(conn, "LOC2", store.OcpiPushPut, "", ocpiAt))
		assert.Equal(t, []string{"locations/LOC1 DELETE pending", "locations/LOC2 PUT pending"}, ocpiPushKeys(listOcpiPushes(t, s, conn, "")))

		assert.ErrorIs(t, s.EnqueueOcpiPush(ctx, push(ocpiConnectionId(9), "LOC1", store.OcpiPushPut, "", ocpiAt)), store.ErrNotFound)
		assert.Error(t, s.EnqueueOcpiPush(ctx, push(conn, "LOC1", "GET", "", ocpiAt)))
		assert.Error(t, s.EnqueueOcpiPush(ctx, push(conn, "LOC1", store.OcpiPushPut, "{not json", ocpiAt)))
	})

	t.Run("a push moves the next attempt earlier only before the first attempt", func(t *testing.T) {
		s, conn := newQueue(t)
		enqueueOcpiPush(t, s, push(conn, "LOC1", store.OcpiPushPatch, "", ocpiAt.Add(10*time.Minute)))
		enqueueOcpiPush(t, s, push(conn, "LOC1", store.OcpiPushPatch, "", ocpiAt.Add(5*time.Minute)))
		enqueueOcpiPush(t, s, push(conn, "LOC1", store.OcpiPushPatch, "", ocpiAt.Add(20*time.Minute)))
		item := onlyOcpiPush(t, s, conn)
		assert.Equal(t, ocpiAt.Add(5*time.Minute), item.NextAttemptAt)

		require.Len(t, claimOcpiPushes(t, s, ocpiAt.Add(6*time.Minute), 10), 1)
		require.NoError(t, s.RetryOcpiPush(ctx, item.Id, store.OcpiPushPatch, ocpiAt.Add(30*time.Minute), "503"))
		enqueueOcpiPush(t, s, push(conn, "LOC1", store.OcpiPushPatch, "", ocpiAt.Add(time.Minute)))
		item = onlyOcpiPush(t, s, conn)
		assert.Equal(t, 1, item.Attempts)
		assert.Equal(t, ocpiAt.Add(30*time.Minute), item.NextAttemptAt)

		before := time.Now().Add(-time.Minute)
		enqueueOcpiPush(t, s, push(conn, "LOC2", store.OcpiPushPut, "", time.Time{}))
		items := listOcpiPushes(t, s, conn, "")
		require.Len(t, items, 2)
		assert.True(t, items[1].NextAttemptAt.After(before), "a zero next attempt is now")
	})

	t.Run("the age of a push that is enqueued for later counts from when it is due", func(t *testing.T) {
		s, conn := newQueue(t)
		due := time.Now().UTC().Add(48 * time.Hour).Truncate(time.Second)
		enqueueOcpiPush(t, s, push(conn, "LOC1", store.OcpiPushPut, "", due))
		assert.Equal(t, due, onlyOcpiPush(t, s, conn).CreatedAt)

		enqueueOcpiPush(t, s, push(conn, "LOC1", store.OcpiPushPut, "", time.Time{}))
		item := onlyOcpiPush(t, s, conn)
		assert.True(t, item.CreatedAt.Before(due.Add(-24*time.Hour)), "a push that is due now counts from now")

		enqueueOcpiPush(t, s, push(conn, "LOC1", store.OcpiPushPut, "", due))
		assert.Equal(t, item.CreatedAt, onlyOcpiPush(t, s, conn).CreatedAt, "a later push does not make it younger")
	})

	t.Run("a claim takes the due items in order and leases them", func(t *testing.T) {
		s, conn := newQueue(t)
		enqueueOcpiPush(t, s, push(conn, "LOC1", store.OcpiPushPut, "", ocpiAt.Add(2*time.Minute)))
		enqueueOcpiPush(t, s, push(conn, "LOC2", store.OcpiPushPut, "", ocpiAt.Add(time.Minute)))
		enqueueOcpiPush(t, s, push(conn, "LOC3", store.OcpiPushPut, "", ocpiAt.Add(10*time.Minute)))
		enqueueOcpiPush(t, s, push(conn, "LOC4", store.OcpiPushPut, "", ocpiAt.Add(3*time.Minute)))

		now := ocpiAt.Add(5 * time.Minute)
		claimed := claimOcpiPushes(t, s, now, 2)
		assert.Equal(t, []string{"locations/LOC2 PUT in_flight", "locations/LOC1 PUT in_flight"}, ocpiPushKeys(claimed))
		for _, item := range claimed {
			require.NotNil(t, item.ClaimedUntil)
			assert.Equal(t, now.Add(time.Minute), *item.ClaimedUntil)
		}
		assert.Equal(t, []string{"locations/LOC4 PUT in_flight"}, ocpiPushKeys(claimOcpiPushes(t, s, now, 10)))
		assert.Empty(t, claimOcpiPushes(t, s, now, 10))
		assert.Equal(t, []string{"locations/LOC3 PUT pending"}, ocpiPushKeys(listOcpiPushes(t, s, conn, store.OcpiPushPending)))
		assert.Len(t, listOcpiPushes(t, s, conn, store.OcpiPushInFlight), 3)
		limited, err := s.ListOcpiPushes(ctx, conn, "", 2)
		require.NoError(t, err)
		assert.Len(t, limited, 2)

		_, err = s.ClaimOcpiPushes(ctx, now, time.Minute, 0, 0)
		assert.Error(t, err)
		_, err = s.ClaimOcpiPushes(ctx, now, 0, 10, 0)
		assert.Error(t, err)
	})

	t.Run("only the pushes of a module are claimed when it is named", func(t *testing.T) {
		s, conn := newQueue(t)
		enqueueOcpiPush(t, s, push(conn, "LOC1", store.OcpiPushPut, "", ocpiAt.Add(-time.Hour)))
		result := push(conn, "command-1", store.OcpiPushPost, "", ocpiAt)
		result.Module = "commands"
		enqueueOcpiPush(t, s, result)

		claimed, err := s.ClaimOcpiPushes(ctx, ocpiAt, time.Minute, 1, 0, "commands", "tokens")
		require.NoError(t, err)
		assert.Equal(t, []string{"commands/command-1 POST in_flight"}, ocpiPushKeys(claimed))
		claimed, err = s.ClaimOcpiPushes(ctx, ocpiAt, time.Minute, 10, 0, "commands", "tokens")
		require.NoError(t, err)
		assert.Empty(t, claimed)
		assert.Equal(t, []string{"locations/LOC1 PUT in_flight"}, ocpiPushKeys(claimOcpiPushes(t, s, ocpiAt, 10)))
	})

	t.Run("a connection has so many pushes in flight at most", func(t *testing.T) {
		s, conn := newQueue(t)
		for i, key := range []string{"LOC1", "LOC2", "LOC3", "LOC4", "LOC5"} {
			enqueueOcpiPush(t, s, push(conn, key, store.OcpiPushPut, "", ocpiAt.Add(time.Duration(i-10)*time.Second)))
		}
		claim := func(now time.Time, limit int) []string {
			claimed, err := s.ClaimOcpiPushes(ctx, now, time.Minute, limit, 3)
			require.NoError(t, err)
			return ocpiPushKeys(claimed)
		}
		assert.Equal(t, []string{"locations/LOC1 PUT in_flight"}, claim(ocpiAt, 1))
		assert.Equal(t, []string{"locations/LOC2 PUT in_flight", "locations/LOC3 PUT in_flight"}, claim(ocpiAt, 10))
		assert.Empty(t, claim(ocpiAt, 10))
		assert.Len(t, claim(ocpiAt.Add(2*time.Minute), 10), 3, "expired leases do not count")
	})

	t.Run("a push of an object in flight waits for it, and an expired lease is claimed again", func(t *testing.T) {
		s, conn := newQueue(t)
		enqueueOcpiPush(t, s, push(conn, "LOC1", store.OcpiPushPut, `{"v":1}`, ocpiAt))
		first := claimOcpiPushes(t, s, ocpiAt, 10)
		require.Len(t, first, 1)

		enqueueOcpiPush(t, s, push(conn, "LOC1", store.OcpiPushPatch, `{"v":2}`, ocpiAt))
		assert.Equal(t, []string{"locations/LOC1 PUT in_flight", "locations/LOC1 PATCH pending"}, ocpiPushKeys(listOcpiPushes(t, s, conn, "")))
		assert.Empty(t, claimOcpiPushes(t, s, ocpiAt.Add(30*time.Second), 10))

		// the worker of the first item is gone: its lease runs out
		again := claimOcpiPushes(t, s, ocpiAt.Add(2*time.Minute), 1)
		require.Len(t, again, 1)
		assert.Equal(t, first[0].Id, again[0].Id)
		assert.Equal(t, ocpiAt.Add(3*time.Minute), *again[0].ClaimedUntil)
		assert.Empty(t, claimOcpiPushes(t, s, ocpiAt.Add(2*time.Minute), 10))

		require.NoError(t, s.CompleteOcpiPush(ctx, first[0].Id))
		second := claimOcpiPushes(t, s, ocpiAt.Add(2*time.Minute), 10)
		assert.Equal(t, []string{"locations/LOC1 PATCH in_flight"}, ocpiPushKeys(second))
		require.NoError(t, s.CompleteOcpiPush(ctx, second[0].Id))
		assert.Empty(t, listOcpiPushes(t, s, conn, ""))
		assert.ErrorIs(t, s.CompleteOcpiPush(ctx, second[0].Id), store.ErrNotFound)
	})

	t.Run("a retry puts the item back in the queue", func(t *testing.T) {
		s, conn := newQueue(t)
		enqueueOcpiPush(t, s, push(conn, "LOC1", store.OcpiPushPatch, `{"v":1}`, ocpiAt))
		claimed := claimOcpiPushes(t, s, ocpiAt, 10)
		require.Len(t, claimed, 1)
		require.NoError(t, s.RetryOcpiPush(ctx, claimed[0].Id, store.OcpiPushPut, ocpiAt.Add(time.Hour), "timeout"))
		item := onlyOcpiPush(t, s, conn)
		assert.Equal(t, claimed[0].Id, item.Id)
		assert.Equal(t, store.OcpiPushPending, item.Status)
		assert.Equal(t, store.OcpiPushPut, item.Operation)
		assert.Equal(t, 1, item.Attempts)
		assert.Equal(t, ocpiAt.Add(time.Hour), item.NextAttemptAt)
		assert.Nil(t, item.ClaimedUntil)
		assert.Equal(t, "timeout", *item.LastError)
		assert.JSONEq(t, `{"v":1}`, string(item.Payload))

		assert.ErrorIs(t, s.RetryOcpiPush(ctx, item.Id+1000, store.OcpiPushPut, ocpiAt, "x"), store.ErrNotFound)
		assert.Error(t, s.RetryOcpiPush(ctx, item.Id, "GET", ocpiAt, "x"))
	})

	t.Run("a retry merges into a pending item of its object that was pushed meanwhile", func(t *testing.T) {
		s, conn := newQueue(t)
		retried := push(conn, "LOC1", store.OcpiPushPut, `{"v":1}`, ocpiAt)
		retried.ToCountryCode, retried.ToPartyId = ptr("NL"), ptr("EMS")
		enqueueOcpiPush(t, s, retried)
		claimed := claimOcpiPushes(t, s, ocpiAt, 10)
		require.Len(t, claimed, 1)
		enqueueOcpiPush(t, s, push(conn, "LOC1", store.OcpiPushPatch, `{"v":2}`, ocpiAt.Add(time.Minute)))
		enqueueOcpiPush(t, s, push(conn, "LOC2", store.OcpiPushPut, `{"w":1}`, ocpiAt))
		claimedLoc2 := claimOcpiPushes(t, s, ocpiAt.Add(time.Minute), 1)
		require.Len(t, claimedLoc2, 1)
		enqueueOcpiPush(t, s, push(conn, "LOC2", store.OcpiPushPut, `{"w":2}`, ocpiAt.Add(time.Minute)))

		require.NoError(t, s.RetryOcpiPush(ctx, claimed[0].Id, store.OcpiPushPut, ocpiAt.Add(time.Hour), "503"))
		items := listOcpiPushes(t, s, conn, "")
		require.Len(t, items, 3)
		merged := items[0]
		assert.NotEqual(t, claimed[0].Id, merged.Id, "the retried row is gone")
		assert.Equal(t, "LOC1", merged.ObjectKey)
		assert.Equal(t, store.OcpiPushPut, merged.Operation, "PUT is kept over PATCH")
		assert.JSONEq(t, `{"v":1}`, string(merged.Payload))
		assert.Equal(t, 1, merged.Attempts)
		assert.Equal(t, ocpiAt.Add(time.Hour), merged.NextAttemptAt)
		assert.Equal(t, "NL", *merged.ToCountryCode)
		assert.Equal(t, claimed[0].CreatedAt, merged.CreatedAt, "the earlier creation is kept")

		// on equal precedence the pending item, the newer one, wins
		require.NoError(t, s.RetryOcpiPush(ctx, claimedLoc2[0].Id, store.OcpiPushPut, ocpiAt.Add(time.Hour), "503"))
		items = listOcpiPushes(t, s, conn, "")
		assert.Equal(t, []string{"locations/LOC1 PUT pending", "locations/LOC2 PUT pending"}, ocpiPushKeys(items))
		assert.JSONEq(t, `{"w":2}`, string(items[1].Payload))
	})

	t.Run("a failed item is kept, and a retry queues it again", func(t *testing.T) {
		s, conn := newQueue(t)
		enqueueOcpiPush(t, s, push(conn, "LOC1", store.OcpiPushPut, "", ocpiAt))
		claimed := claimOcpiPushes(t, s, ocpiAt, 10)
		require.Len(t, claimed, 1)
		require.NoError(t, s.FailOcpiPush(ctx, claimed[0].Id, "the peer refused the object"))
		item := onlyOcpiPush(t, s, conn)
		assert.Equal(t, store.OcpiPushFailed, item.Status)
		assert.Equal(t, 1, item.Attempts)
		assert.Nil(t, item.ClaimedUntil)
		assert.Equal(t, "the peer refused the object", *item.LastError)
		assert.Empty(t, claimOcpiPushes(t, s, ocpiAt.Add(time.Hour), 10))

		require.NoError(t, s.RetryOcpiPush(ctx, item.Id, store.OcpiPushPut, ocpiAt, "queued again by the operator"))
		item = onlyOcpiPush(t, s, conn)
		assert.Equal(t, store.OcpiPushPending, item.Status)
		assert.Equal(t, 2, item.Attempts)
		assert.Len(t, claimOcpiPushes(t, s, ocpiAt, 10), 1)

		assert.ErrorIs(t, s.FailOcpiPush(ctx, item.Id+1000, "x"), store.ErrNotFound)
	})

	t.Run("the pushes of a connection are failed, deleted and purged", func(t *testing.T) {
		s, conn := newQueue(t)
		other := createOcpiConnection(t, s, newOcpiConnection(2, ocpiOrg, "party-a")).Id
		later := ocpiAt.Add(time.Hour)
		tariff := push(conn, "TARIFF1", store.OcpiPushPut, "", ocpiAt)
		tariff.Module = "tariffs"
		enqueueOcpiPush(t, s, tariff)
		require.Len(t, claimOcpiPushes(t, s, ocpiAt, 10), 1)
		enqueueOcpiPush(t, s, push(conn, "LOC1", store.OcpiPushPut, "", later))
		session := push(conn, "SESSION1", store.OcpiPushPut, "", later)
		session.Module = "sessions"
		enqueueOcpiPush(t, s, session)
		enqueueOcpiPush(t, s, push(other, "LOC1", store.OcpiPushPut, "", later))
		due, err := s.CountDueOcpiPushes(ctx, later.Add(-time.Second))
		require.NoError(t, err)
		assert.Equal(t, int64(0), due, "the item in flight and those of later are not due")
		due, err = s.CountDueOcpiPushes(ctx, later)
		require.NoError(t, err)
		assert.Equal(t, int64(3), due)

		n, err := s.FailOcpiPushes(ctx, conn, []string{"locations"}, "the connection is suspended")
		require.NoError(t, err)
		assert.Equal(t, int64(1), n)
		n, err = s.FailOcpiPushes(ctx, conn, nil, "the connection is suspended")
		require.NoError(t, err)
		assert.Equal(t, int64(1), n, "the item in flight is not failed")
		failed := listOcpiPushes(t, s, conn, store.OcpiPushFailed)
		assert.Equal(t, []string{"locations/LOC1 PUT failed", "sessions/SESSION1 PUT failed"}, ocpiPushKeys(failed))
		assert.Equal(t, 0, failed[0].Attempts)
		assert.Equal(t, "the connection is suspended", *failed[0].LastError)

		n, err = s.DeleteOcpiPushes(ctx, conn, []string{"sessions", "tariffs"})
		require.NoError(t, err)
		assert.Equal(t, int64(1), n, "the failed items are kept")
		assert.Equal(t, []string{"locations/LOC1 PUT failed", "sessions/SESSION1 PUT failed"}, ocpiPushKeys(listOcpiPushes(t, s, conn, "")))

		n, err = s.PurgeFailedOcpiPushes(ctx, time.Now().Add(-time.Hour))
		require.NoError(t, err)
		assert.Equal(t, int64(0), n)
		n, err = s.PurgeFailedOcpiPushes(ctx, time.Now().Add(time.Hour))
		require.NoError(t, err)
		assert.Equal(t, int64(2), n)
		assert.Empty(t, listOcpiPushes(t, s, conn, ""))
		assert.Equal(t, []string{"locations/LOC1 PUT pending"}, ocpiPushKeys(listOcpiPushes(t, s, other, "")))

		n, err = s.DeleteOcpiPushes(ctx, other, nil)
		require.NoError(t, err)
		assert.Equal(t, int64(1), n)
	})

	// ----- Location index -----

	t.Run("the location index keeps the latest change and lists by party", func(t *testing.T) {
		s := newStore(t)
		syncOcpiParties(t, s, ocpiOrg, ocpiParty("party-a", "GB", "AAA"), ocpiParty("party-b", "GB", "BBB"))
		syncOcpiParties(t, s, ocpiOtherOrg, ocpiParty("party-o", "GB", "OOO"))
		at := func(minutes int) time.Time { return ocpiAt.Add(time.Duration(minutes) * time.Minute) }
		touch := func(locationId, partyRef string, publish bool, lastUpdated time.Time) {
			require.NoError(t, s.TouchOcpiLocation(ctx, &store.OcpiLocationIndexEntry{LocationId: locationId, OrgId: ocpiOrg,
				PartyRef: partyRef, Publish: publish, LastUpdated: lastUpdated}))
		}
		touch("L1", "party-a", true, at(3))
		touch("L1", "party-a", false, at(1))
		got, err := s.GetOcpiLocationIndex(ctx, "L1")
		require.NoError(t, err)
		assert.Equal(t, &store.OcpiLocationIndexEntry{LocationId: "L1", OrgId: ocpiOrg, PartyRef: "party-a", Publish: false,
			LastUpdated: at(3)}, got)
		touch("L1", "party-a", true, at(1))
		touch("L2", "party-a", true, at(1))
		touch("L3", "party-a", true, at(2))
		touch("L4", "party-a", false, at(2))
		touch("L5", "party-b", true, at(1))

		list := func(filter store.OcpiLocationIndexFilter, offset, limit int) ([]string, int64) {
			entries, total, err := s.ListOcpiLocationIndex(ctx, filter, offset, limit)
			require.NoError(t, err)
			return ocpiLocationIds(entries), total
		}
		ids, total := list(store.OcpiLocationIndexFilter{PartyRef: "party-a"}, 0, 0)
		assert.Equal(t, []string{"L2", "L3", "L1"}, ids)
		assert.Equal(t, int64(3), total)
		ids, total = list(store.OcpiLocationIndexFilter{PartyRef: "party-a", IncludeUnpublished: true}, 0, 0)
		assert.Equal(t, []string{"L2", "L3", "L4", "L1"}, ids)
		assert.Equal(t, int64(4), total)
		from, to := at(2), at(3)
		ids, total = list(store.OcpiLocationIndexFilter{PartyRef: "party-a", UpdatedFrom: &from}, 0, 0)
		assert.Equal(t, []string{"L3", "L1"}, ids, "from is inclusive")
		assert.Equal(t, int64(2), total)
		ids, _ = list(store.OcpiLocationIndexFilter{PartyRef: "party-a", UpdatedTo: &to}, 0, 0)
		assert.Equal(t, []string{"L2", "L3"}, ids, "to is exclusive")
		ids, total = list(store.OcpiLocationIndexFilter{PartyRef: "party-a"}, 1, 1)
		assert.Equal(t, []string{"L3"}, ids)
		assert.Equal(t, int64(3), total)
		ids, total = list(store.OcpiLocationIndexFilter{PartyRef: "party-a"}, 5, 10)
		assert.Empty(t, ids)
		assert.Equal(t, int64(3), total)
		ids, _ = list(store.OcpiLocationIndexFilter{PartyRef: "party-b"}, 0, 0)
		assert.Equal(t, []string{"L5"}, ids)

		// an entry moves with its location to another party of the org
		touch("L5", "party-a", true, at(0))
		ids, _ = list(store.OcpiLocationIndexFilter{PartyRef: "party-b"}, 0, 0)
		assert.Empty(t, ids)

		assert.ErrorIs(t, s.TouchOcpiLocation(ctx, &store.OcpiLocationIndexEntry{LocationId: "L9", OrgId: ocpiOrg,
			PartyRef: "party-o", Publish: true, LastUpdated: at(0)}), store.ErrNotFound)
		assert.Error(t, s.TouchOcpiLocation(ctx, &store.OcpiLocationIndexEntry{LocationId: strings.Repeat("L", 37), OrgId: ocpiOrg,
			PartyRef: "party-a", Publish: true, LastUpdated: at(0)}))
		got, err = s.GetOcpiLocationIndex(ctx, "L9")
		require.NoError(t, err)
		assert.Nil(t, got)
	})

	t.Run("the queue and the sync state of a connection belong to it alone", func(t *testing.T) {
		s, conn := newQueue(t)
		other := createOcpiConnection(t, s, newOcpiConnection(2, ocpiOrg, "party-a")).Id
		enqueueOcpiPush(t, s, push(conn, "LOC1", store.OcpiPushPut, "", ocpiAt))
		enqueueOcpiPush(t, s, push(other, "LOC1", store.OcpiPushPut, "", ocpiAt))
		claimed := claimOcpiPushes(t, s, ocpiAt, 10)
		assert.Len(t, claimed, 2, "the same object of two connections is pushed to both at once")
		ids := []string{claimed[0].ConnectionId, claimed[1].ConnectionId}
		slices.Sort(ids)
		assert.Equal(t, []string{conn, other}, ids)
		syncs, err := s.ListOcpiModuleSyncs(ctx, other)
		require.NoError(t, err)
		assert.Empty(t, syncs)
	})
}
