// SPDX-License-Identifier: Apache-2.0

package storetest

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thoughtworks/maeve-csms/manager/store"
)

func newOcpiToken(connectionId, partyRef, emspPartyId, uid string, lastUpdated time.Time) *store.OcpiToken {
	visualNumber, group, language, profile := "NL-"+emspPartyId+"-1", "GROUP-1", "nl", "GREEN"
	return &store.OcpiToken{
		OrgId: ocpiOrg, PartyRef: partyRef, ConnectionId: connectionId, CountryCode: "NL", PartyId: emspPartyId,
		Uid: uid, Type: "RFID", ContractId: "NL-" + emspPartyId + "-C1", VisualNumber: &visualNumber, Issuer: "Issuer",
		GroupId: &group, Valid: true, Whitelist: "ALLOWED", Language: &language, DefaultProfileType: &profile,
		EnergyContract: []byte(`{"supplier_name":"Supplier"}`), LastUpdated: lastUpdated,
	}
}

func upsertOcpiToken(t *testing.T, s store.Engine, token *store.OcpiToken) bool {
	t.Helper()
	applied, err := s.UpsertOcpiToken(context.Background(), token)
	require.NoError(t, err)
	return applied
}

// ocpiTokenLines names tokens as "<party ref> <eMSP> <uid> <type>".
func ocpiTokenLines(tokens []*store.OcpiToken) []string {
	lines := make([]string, len(tokens))
	for i, t := range tokens {
		lines[i] = strings.Join([]string{t.PartyRef, t.CountryCode + t.PartyId, t.Uid, t.Type}, " ")
	}
	return lines
}

// TestOcpiTokenStore checks the store of the tokens of the eMSPs.
func TestOcpiTokenStore(t *testing.T, newStore func(t *testing.T) store.Engine) {
	ctx := context.Background()
	conn1, conn2, connB := ocpiConnectionId(1), ocpiConnectionId(2), ocpiConnectionId(3)
	newFixture := func(t *testing.T) store.Engine {
		s := newStore(t)
		syncOcpiParties(t, s, ocpiOrg, ocpiParty("party-a", "ES", "AAA"), ocpiParty("party-b", "ES", "BBB"))
		createOcpiConnection(t, s, newOcpiConnection(1, ocpiOrg, "party-a"))
		createOcpiConnection(t, s, newOcpiConnection(2, ocpiOrg, "party-a"))
		createOcpiConnection(t, s, newOcpiConnection(3, ocpiOrg, "party-b"))
		return s
	}

	t.Run("a token is stored with every field", func(t *testing.T) {
		s := newFixture(t)
		token := newOcpiToken(conn1, "party-a", "EMS", "04a1b2c3", ocpiAt)
		require.True(t, upsertOcpiToken(t, s, token))

		got, err := s.GetOcpiToken(ctx, "party-a", "NL", "EMS", "04a1b2c3", "RFID")
		require.NoError(t, err)
		require.NotNil(t, got)
		assert.False(t, got.CreatedAt.IsZero())
		assert.False(t, got.UpdatedAt.IsZero())
		assert.JSONEq(t, string(token.EnergyContract), string(got.EnergyContract))
		want := *token
		want.CreatedAt, want.UpdatedAt, want.EnergyContract = got.CreatedAt, got.UpdatedAt, got.EnergyContract
		assert.Equal(t, &want, got)

		minimal := newOcpiToken(conn1, "party-a", "EMS", "MINIMAL", ocpiAt)
		minimal.VisualNumber, minimal.GroupId, minimal.Language, minimal.DefaultProfileType, minimal.EnergyContract = nil, nil, nil, nil, nil
		require.True(t, upsertOcpiToken(t, s, minimal))
		got, err = s.GetOcpiToken(ctx, "party-a", "NL", "EMS", "MINIMAL", "RFID")
		require.NoError(t, err)
		want = *minimal
		want.CreatedAt, want.UpdatedAt = got.CreatedAt, got.UpdatedAt
		assert.Equal(t, &want, got)

		for _, key := range [][5]string{{"party-b", "NL", "EMS", "04a1b2c3", "RFID"}, {"party-a", "DE", "EMS", "04a1b2c3", "RFID"},
			{"party-a", "NL", "EM2", "04a1b2c3", "RFID"}, {"party-a", "NL", "EMS", "OTHER", "RFID"}, {"party-a", "NL", "EMS", "04a1b2c3", "APP_USER"}} {
			got, err := s.GetOcpiToken(ctx, key[0], key[1], key[2], key[3], key[4])
			require.NoError(t, err)
			assert.Nil(t, got, "%v", key)
		}
	})

	t.Run("an older token never replaces a newer one, and one of the same time does", func(t *testing.T) {
		s := newFixture(t)
		require.True(t, upsertOcpiToken(t, s, newOcpiToken(conn1, "party-a", "EMS", "UID-1", ocpiAt)))
		older := newOcpiToken(conn2, "party-a", "EMS", "UID-1", ocpiAt.Add(-time.Second))
		older.Valid = false
		assert.False(t, upsertOcpiToken(t, s, older))
		got, err := s.GetOcpiToken(ctx, "party-a", "NL", "EMS", "UID-1", "RFID")
		require.NoError(t, err)
		assert.True(t, got.Valid)
		assert.Equal(t, conn1, got.ConnectionId)
		created := got.CreatedAt

		same := newOcpiToken(conn2, "party-a", "EMS", "UID-1", ocpiAt)
		same.Valid = false
		assert.True(t, upsertOcpiToken(t, s, same))
		got, err = s.GetOcpiToken(ctx, "party-a", "NL", "EMS", "UID-1", "RFID")
		require.NoError(t, err)
		assert.False(t, got.Valid)
		assert.Equal(t, conn2, got.ConnectionId, "the token belongs to the connection that it came on last")
		assert.Equal(t, created, got.CreatedAt)
	})

	t.Run("the uid in another case is the same token", func(t *testing.T) {
		s := newFixture(t)
		require.True(t, upsertOcpiToken(t, s, newOcpiToken(conn1, "party-a", "EMS", "04a1B2", ocpiAt)))
		require.True(t, upsertOcpiToken(t, s, newOcpiToken(conn1, "party-a", "EMS", "04A1b2", ocpiAt.Add(time.Second))))

		for _, uid := range []string{"04a1b2", "04A1B2"} {
			found, err := s.FindOcpiTokensByUid(ctx, "party-a", uid)
			require.NoError(t, err)
			assert.Equal(t, []string{"party-a NLEMS 04A1b2 RFID"}, ocpiTokenLines(found), "kept as it came last")
			got, err := s.GetOcpiToken(ctx, "party-a", "NL", "EMS", uid, "RFID")
			require.NoError(t, err)
			require.NotNil(t, got)
			locked, err := s.LockOcpiToken(ctx, conn1, "party-a", "NL", "EMS", uid, "RFID")
			require.NoError(t, err)
			assert.Equal(t, got, locked)
		}
	})

	t.Run("tokens with the same uid stay apart by party, eMSP and type", func(t *testing.T) {
		s := newFixture(t)
		require.True(t, upsertOcpiToken(t, s, newOcpiToken(conn1, "party-a", "EM1", "UID-1", ocpiAt)))
		require.True(t, upsertOcpiToken(t, s, newOcpiToken(conn2, "party-a", "EM2", "UID-1", ocpiAt.Add(time.Minute))))
		app := newOcpiToken(conn1, "party-a", "EM1", "UID-1", ocpiAt.Add(-time.Minute))
		app.Type = "APP_USER"
		require.True(t, upsertOcpiToken(t, s, app))
		require.True(t, upsertOcpiToken(t, s, newOcpiToken(connB, "party-b", "EM1", "UID-1", ocpiAt)))

		found, err := s.FindOcpiTokensByUid(ctx, "party-a", "UID-1")
		require.NoError(t, err)
		assert.Equal(t, []string{"party-a NLEM2 UID-1 RFID", "party-a NLEM1 UID-1 RFID", "party-a NLEM1 UID-1 APP_USER"}, ocpiTokenLines(found),
			"the one that was updated last comes first")
		found, err = s.FindOcpiTokensByUid(ctx, "party-b", "UID-1")
		require.NoError(t, err)
		assert.Equal(t, []string{"party-b NLEM1 UID-1 RFID"}, ocpiTokenLines(found))
		found, err = s.FindOcpiTokensByUid(ctx, "party-a", "UID")
		require.NoError(t, err)
		assert.Empty(t, found)
	})

	t.Run("the tokens of a connection are listed in pages and deleted", func(t *testing.T) {
		s := newFixture(t)
		for _, uid := range []string{"C", "a", "B"} {
			require.True(t, upsertOcpiToken(t, s, newOcpiToken(conn1, "party-a", "EMS", uid, ocpiAt)))
		}
		require.True(t, upsertOcpiToken(t, s, newOcpiToken(conn2, "party-a", "EM2", "D", ocpiAt)))

		page, total, err := s.ListOcpiTokens(ctx, conn1, 1, 1)
		require.NoError(t, err)
		assert.Equal(t, int64(3), total)
		assert.Equal(t, []string{"party-a NLEMS B RFID"}, ocpiTokenLines(page))
		page, _, err = s.ListOcpiTokens(ctx, conn1, 0, 0)
		require.NoError(t, err)
		assert.Equal(t, []string{"party-a NLEMS a RFID", "party-a NLEMS B RFID", "party-a NLEMS C RFID"}, ocpiTokenLines(page))
		page, total, err = s.ListOcpiTokens(ctx, "no-uuid", 0, 10)
		require.NoError(t, err)
		assert.Empty(t, page)
		assert.Zero(t, total)

		n, err := s.DeleteOcpiTokens(ctx, conn1)
		require.NoError(t, err)
		assert.Equal(t, int64(3), n)
		_, total, err = s.ListOcpiTokens(ctx, conn1, 0, 10)
		require.NoError(t, err)
		assert.Zero(t, total)
		_, total, err = s.ListOcpiTokens(ctx, conn2, 0, 10)
		require.NoError(t, err)
		assert.Equal(t, int64(1), total, "the tokens of the other connection stay")
	})

	t.Run("a closed connection and the connection or party of another org take no token", func(t *testing.T) {
		s := newFixture(t)
		syncOcpiParties(t, s, ocpiOtherOrg, ocpiParty("party-c", "ES", "CCC"))
		closed := newOcpiConnection(4, ocpiOrg, "party-a")
		closed.Status = store.OcpiConnectionStatusClosed
		createOcpiConnection(t, s, closed)

		foreign := newOcpiToken(conn1, "party-c", "EMS", "UID-1", ocpiAt)
		foreign.OrgId = ocpiOtherOrg
		for name, token := range map[string]*store.OcpiToken{
			"closed":                      newOcpiToken(closed.Id, "party-a", "EMS", "UID-1", ocpiAt),
			"no connection":               newOcpiToken(ocpiConnectionId(9), "party-a", "EMS", "UID-1", ocpiAt),
			"no party":                    newOcpiToken(conn1, "party-x", "EMS", "UID-1", ocpiAt),
			"a party of another org":      newOcpiToken(conn1, "party-c", "EMS", "UID-1", ocpiAt),
			"a connection of another org": foreign,
		} {
			_, err := s.UpsertOcpiToken(ctx, token)
			assert.ErrorIs(t, err, store.ErrNotFound, name)
		}
	})

	t.Run("a token that is not valid is refused without its uid in the error", func(t *testing.T) {
		s := newFixture(t)
		long := func(n int) string { return strings.Repeat("x", n) }
		ptr := func(v string) *string { return &v }
		for name, change := range map[string]func(*store.OcpiToken){
			"country code": func(v *store.OcpiToken) { v.CountryCode = "nl" }, "party id": func(v *store.OcpiToken) { v.PartyId = "EMSP" },
			"no uid": func(v *store.OcpiToken) { v.Uid = "" }, "long uid": func(v *store.OcpiToken) { v.Uid = "SECRET" + long(31) },
			"uid with a zero byte": func(v *store.OcpiToken) { v.Uid = "SECRET\x00" }, "type": func(v *store.OcpiToken) { v.Type = "CARD" },
			"contract": func(v *store.OcpiToken) { v.ContractId = long(37) }, "visual number": func(v *store.OcpiToken) { v.VisualNumber = ptr(long(65)) },
			"issuer": func(v *store.OcpiToken) { v.Issuer = "" }, "group": func(v *store.OcpiToken) { v.GroupId = ptr(long(37)) },
			"whitelist": func(v *store.OcpiToken) { v.Whitelist = "SOMETIMES" }, "language": func(v *store.OcpiToken) { v.Language = ptr("dutch") },
			"profile": func(v *store.OcpiToken) { v.DefaultProfileType = ptr("SLOW") }, "energy contract": func(v *store.OcpiToken) { v.EnergyContract = []byte("{") },
			"last updated": func(v *store.OcpiToken) { v.LastUpdated = time.Time{} }, "org": func(v *store.OcpiToken) { v.OrgId = "org" },
			"connection": func(v *store.OcpiToken) { v.ConnectionId = "c" }, "party ref": func(v *store.OcpiToken) { v.PartyRef = "" },
		} {
			token := newOcpiToken(conn1, "party-a", "EMS", "SECRET", ocpiAt)
			change(token)
			_, err := s.UpsertOcpiToken(ctx, token)
			if assert.Error(t, err, name) {
				assert.NotContains(t, err.Error(), "SECRET", name)
			}
		}
	})
}
