// SPDX-License-Identifier: Apache-2.0

package storetest

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thoughtworks/maeve-csms/manager/store"
)

func ocpiSessionId(n int) string {
	return fmt.Sprintf("0193b2c4-0000-7000-8000-00000000d%03d", n)
}

func ocpiAuthorizationId(n int) string {
	return fmt.Sprintf("0193b2c4-0000-7000-8000-00000000e%03d", n)
}

func newOcpiAuthorization(n int, connectionId, tokenUid string, expiresAt time.Time) *store.OcpiAuthorization {
	evse := "EVSE-1"
	return &store.OcpiAuthorization{
		Id: ocpiAuthorizationId(n), OrgId: ocpiOrg, PartyRef: "party-a", ConnectionId: connectionId,
		AuthMethod: store.OcpiAuthMethodAuthRequest, Token: []byte(`{"uid":"` + tokenUid + `"}`), TokenUid: tokenUid,
		EmspCountryCode: "NL", EmspPartyId: "EMS", StationKey: "cs-1", LocationId: "LOC-1", EvseUid: &evse,
		ExpiresAt: expiresAt,
	}
}

func newOcpiSessionRecord(n int, connectionId, countryCode, partyId string, lastUpdated time.Time) *store.OcpiSessionRecord {
	return &store.OcpiSessionRecord{
		Id: ocpiSessionId(n), OrgId: ocpiOrg, PartyRef: "party-a", ConnectionId: connectionId,
		EmspCountryCode: countryCode, EmspPartyId: partyId, StationKey: "cs-1", TransactionId: fmt.Sprintf("tx-%d", n),
		Status: store.OcpiSessionStatusActive, Data: []byte(`{"id":"` + ocpiSessionId(n) + `"}`), LastUpdated: lastUpdated,
	}
}

func newOcpiCdrRecord(id, connectionId string, sessionId *string, lastUpdated time.Time) *store.OcpiCdrRecord {
	return &store.OcpiCdrRecord{
		Id: id, OrgId: ocpiOrg, PartyRef: "party-a", ConnectionId: connectionId, EmspCountryCode: "NL", EmspPartyId: "EMS",
		SessionId: sessionId, Data: []byte(`{"id":"` + id + `"}`), LastUpdated: lastUpdated,
	}
}

func ocpiSessionIds(recs []*store.OcpiSessionRecord) []string {
	ids := make([]string, len(recs))
	for i, r := range recs {
		ids[i] = r.Id
	}
	return ids
}

func ocpiCdrIds(recs []*store.OcpiCdrRecord) []string {
	ids := make([]string, len(recs))
	for i, r := range recs {
		ids[i] = r.Id
	}
	return ids
}

// newOcpiSessionStoreFixture gives a store with the party party-a of ocpiOrg and two
// connections of it.
func newOcpiSessionStoreFixture(t *testing.T, newStore func(t *testing.T) store.Engine) store.Engine {
	s := newStore(t)
	syncOcpiParties(t, s, ocpiOrg, ocpiParty("party-a", "ES", "AAA"))
	createOcpiConnection(t, s, newOcpiConnection(1, ocpiOrg, "party-a"))
	createOcpiConnection(t, s, newOcpiConnection(2, ocpiOrg, "party-a"))
	return s
}

// TestOcpiSessionStore checks the store of the OCPI authorizations, sessions and CDRs.
func TestOcpiSessionStore(t *testing.T, newStore func(t *testing.T) store.Engine) {
	ctx := context.Background()
	conn1, conn2 := ocpiConnectionId(1), ocpiConnectionId(2)

	t.Run("an authorization is found for its org, station and token until it expires or is consumed", func(t *testing.T) {
		s := newOcpiSessionStoreFixture(t, newStore)
		older := newOcpiAuthorization(1, conn1, "TOKEN-1", ocpiAt.Add(time.Hour))
		require.NoError(t, s.CreateOcpiAuthorization(ctx, older))
		assert.False(t, older.CreatedAt.IsZero())
		time.Sleep(2 * time.Millisecond)
		newer := newOcpiAuthorization(2, conn1, "TOKEN-1", ocpiAt.Add(time.Hour))
		require.NoError(t, s.CreateOcpiAuthorization(ctx, newer))
		require.NoError(t, s.CreateOcpiAuthorization(ctx, newOcpiAuthorization(3, conn1, "TOKEN-2", ocpiAt.Add(time.Hour))))

		found, err := s.FindOcpiAuthorization(ctx, ocpiOrg, "cs-1", "TOKEN-1", ocpiAt)
		require.NoError(t, err)
		require.NotNil(t, found)
		assert.Equal(t, newer.Id, found.Id)
		assert.Equal(t, "EVSE-1", *found.EvseUid)
		assert.JSONEq(t, `{"uid":"TOKEN-1"}`, string(found.Token))
		inAnotherCase, err := s.FindOcpiAuthorization(ctx, ocpiOrg, "cs-1", "token-1", ocpiAt)
		require.NoError(t, err)
		assert.Equal(t, found, inAnotherCase)
		assert.Equal(t, store.OcpiAuthMethodAuthRequest, found.AuthMethod)

		for name, find := range map[string][4]any{
			"expired":       {ocpiOrg, "cs-1", "TOKEN-1", ocpiAt.Add(time.Hour)},
			"other org":     {ocpiOtherOrg, "cs-1", "TOKEN-1", ocpiAt},
			"other station": {ocpiOrg, "cs-2", "TOKEN-1", ocpiAt},
			"other token":   {ocpiOrg, "cs-1", "TOKEN-3", ocpiAt},
		} {
			got, err := s.FindOcpiAuthorization(ctx, find[0].(string), find[1].(string), find[2].(string), find[3].(time.Time))
			require.NoError(t, err, name)
			assert.Nil(t, got, name)
		}

		rec := newOcpiSessionRecord(1, conn1, "NL", "EMS", ocpiAt)
		rec.AuthorizationId = &newer.Id
		require.NoError(t, s.UpsertOcpiSession(ctx, rec))
		consumed, err := s.GetOcpiAuthorization(ctx, newer.Id)
		require.NoError(t, err)
		require.NotNil(t, consumed.ConsumedBySession)
		assert.Equal(t, rec.Id, *consumed.ConsumedBySession)
		found, err = s.FindOcpiAuthorization(ctx, ocpiOrg, "cs-1", "TOKEN-1", ocpiAt)
		require.NoError(t, err)
		require.NotNil(t, found)
		assert.Equal(t, older.Id, found.Id, "the consumed one is not found again")
	})

	t.Run("an authorization of a connection or party that does not exist is not stored", func(t *testing.T) {
		s := newOcpiSessionStoreFixture(t, newStore)
		a := newOcpiAuthorization(1, ocpiConnectionId(9), "TOKEN-1", ocpiAt)
		assert.ErrorIs(t, s.CreateOcpiAuthorization(ctx, a), store.ErrNotFound)
		a = newOcpiAuthorization(1, conn1, "TOKEN-1", ocpiAt)
		a.PartyRef = "party-x"
		assert.ErrorIs(t, s.CreateOcpiAuthorization(ctx, a), store.ErrNotFound)
		a = newOcpiAuthorization(1, conn1, "TOKEN-1", ocpiAt)
		a.EmspPartyId = "e1"
		assert.Error(t, s.CreateOcpiAuthorization(ctx, a))
		got, err := s.GetOcpiAuthorization(ctx, ocpiAuthorizationId(1))
		require.NoError(t, err)
		assert.Nil(t, got)
	})

	t.Run("the purge deletes old authorizations and keeps the sessions that refer to them", func(t *testing.T) {
		s := newOcpiSessionStoreFixture(t, newStore)
		a := newOcpiAuthorization(1, conn1, "TOKEN-1", ocpiAt.Add(time.Hour))
		require.NoError(t, s.CreateOcpiAuthorization(ctx, a))
		rec := newOcpiSessionRecord(1, conn1, "NL", "EMS", ocpiAt)
		rec.AuthorizationId = &a.Id
		require.NoError(t, s.UpsertOcpiSession(ctx, rec))

		n, err := s.PurgeOcpiAuthorizations(ctx, a.CreatedAt.Add(-time.Second))
		require.NoError(t, err)
		assert.Zero(t, n)
		n, err = s.PurgeOcpiAuthorizations(ctx, time.Now().Add(time.Minute))
		require.NoError(t, err)
		assert.Equal(t, int64(1), n)
		got, err := s.GetOcpiAuthorization(ctx, a.Id)
		require.NoError(t, err)
		assert.Nil(t, got)
		kept, err := s.GetOcpiSession(ctx, rec.Id)
		require.NoError(t, err)
		require.NotNil(t, kept)
		assert.Nil(t, kept.AuthorizationId)
		assert.JSONEq(t, string(rec.Data), string(kept.Data))
	})

	t.Run("an upsert inserts the session and replaces it, and it is found by its transaction", func(t *testing.T) {
		s := newOcpiSessionStoreFixture(t, newStore)
		rec := newOcpiSessionRecord(1, conn1, "NL", "EMS", ocpiAt)
		require.NoError(t, s.UpsertOcpiSession(ctx, rec))
		created := rec.CreatedAt
		assert.False(t, created.IsZero())

		rec.Status = store.OcpiSessionStatusCompleted
		rec.Data = []byte(`{"status":"COMPLETED"}`)
		rec.LastUpdated = ocpiAt.Add(time.Minute)
		require.NoError(t, s.UpsertOcpiSession(ctx, rec))
		assert.Equal(t, created, rec.CreatedAt)

		got, err := s.LookupOcpiSessionByTransaction(ctx, "cs-1", "tx-1")
		require.NoError(t, err)
		require.NotNil(t, got)
		assert.Equal(t, rec.Id, got.Id)
		assert.Equal(t, ocpiOrg, got.OrgId)
		assert.Equal(t, conn1, got.ConnectionId)
		assert.Equal(t, store.OcpiSessionStatusCompleted, got.Status)
		assert.JSONEq(t, `{"status":"COMPLETED"}`, string(got.Data))
		assert.Equal(t, ocpiAt.Add(time.Minute), got.LastUpdated)
		assert.Nil(t, got.LastPushedAt)

		none, err := s.LookupOcpiSessionByTransaction(ctx, "cs-1", "tx-2")
		require.NoError(t, err)
		assert.Nil(t, none)
		none, err = s.GetOcpiSession(ctx, "not-a-uuid")
		require.NoError(t, err)
		assert.Nil(t, none)

		require.NoError(t, s.MarkOcpiSessionPushed(ctx, rec.Id, ocpiAt.Add(2*time.Minute)))
		got, err = s.GetOcpiSession(ctx, rec.Id)
		require.NoError(t, err)
		require.NotNil(t, got.LastPushedAt)
		assert.Equal(t, ocpiAt.Add(2*time.Minute), *got.LastPushedAt)
		assert.ErrorIs(t, s.MarkOcpiSessionPushed(ctx, ocpiSessionId(9), ocpiAt), store.ErrNotFound)
	})

	t.Run("a late write does not reopen a session that ended or forget its last push", func(t *testing.T) {
		s := newOcpiSessionStoreFixture(t, newStore)
		late := newOcpiSessionRecord(1, conn1, "NL", "EMS", ocpiAt)
		require.NoError(t, s.UpsertOcpiSession(ctx, late))
		require.NoError(t, s.MarkOcpiSessionPushed(ctx, late.Id, ocpiAt.Add(time.Minute)))

		ended := newOcpiSessionRecord(1, conn1, "NL", "EMS", ocpiAt.Add(2*time.Minute))
		ended.Status = store.OcpiSessionStatusCompleted
		require.NoError(t, s.UpsertOcpiSession(ctx, ended))
		assert.ErrorIs(t, s.UpsertOcpiSession(ctx, late), store.ErrInvalidState)
		require.NoError(t, s.UpsertOcpiSession(ctx, ended), "an ended session may be written again")

		got, err := s.GetOcpiSession(ctx, late.Id)
		require.NoError(t, err)
		require.NotNil(t, got)
		assert.Equal(t, store.OcpiSessionStatusCompleted, got.Status)
		assert.Equal(t, ocpiAt.Add(2*time.Minute), got.LastUpdated)
		require.NotNil(t, got.LastPushedAt)
		assert.Equal(t, ocpiAt.Add(time.Minute), *got.LastPushedAt)
	})

	t.Run("a reference to a connection, an authorization or a session of another org is refused", func(t *testing.T) {
		s := newOcpiSessionStoreFixture(t, newStore)
		syncOcpiParties(t, s, ocpiOtherOrg, ocpiParty("party-b", "FR", "BBB"))
		createOcpiConnection(t, s, newOcpiConnection(3, ocpiOtherOrg, "party-b"))
		other := ocpiConnectionId(3)
		assert.ErrorIs(t, s.CreateOcpiAuthorization(ctx, newOcpiAuthorization(1, other, "TOKEN-1", ocpiAt)), store.ErrNotFound)
		assert.ErrorIs(t, s.UpsertOcpiSession(ctx, newOcpiSessionRecord(1, other, "NL", "EMS", ocpiAt)), store.ErrNotFound)

		theirs := newOcpiAuthorization(2, other, "TOKEN-1", ocpiAt.Add(time.Hour))
		theirs.OrgId, theirs.PartyRef = ocpiOtherOrg, "party-b"
		require.NoError(t, s.CreateOcpiAuthorization(ctx, theirs))
		rec := newOcpiSessionRecord(1, conn1, "NL", "EMS", ocpiAt)
		rec.AuthorizationId = &theirs.Id
		assert.ErrorIs(t, s.UpsertOcpiSession(ctx, rec), store.ErrNotFound)
		got, err := s.GetOcpiAuthorization(ctx, theirs.Id)
		require.NoError(t, err)
		assert.Nil(t, got.ConsumedBySession)

		theirSession := newOcpiSessionRecord(2, other, "NL", "EMS", ocpiAt)
		theirSession.OrgId, theirSession.PartyRef = ocpiOtherOrg, "party-b"
		require.NoError(t, s.UpsertOcpiSession(ctx, theirSession))
		assert.ErrorIs(t, s.CreateOcpiCdr(ctx, newOcpiCdrRecord("cdr-x", conn1, &theirSession.Id, ocpiAt)), store.ErrNotFound)
		require.NoError(t, s.CreateOcpiCdr(ctx, newOcpiCdrRecord("cdr-y", conn1, nil, ocpiAt)))
		assert.ErrorIs(t, s.MarkOcpiCdrDelivered(ctx, "cdr-y", other, ocpiAt, nil), store.ErrNotFound)
	})

	t.Run("a session never takes an authorization or a transaction that another session has", func(t *testing.T) {
		s := newOcpiSessionStoreFixture(t, newStore)
		a := newOcpiAuthorization(1, conn1, "TOKEN-1", ocpiAt.Add(time.Hour))
		require.NoError(t, s.CreateOcpiAuthorization(ctx, a))
		first := newOcpiSessionRecord(1, conn1, "NL", "EMS", ocpiAt)
		first.AuthorizationId = &a.Id
		require.NoError(t, s.UpsertOcpiSession(ctx, first))
		require.NoError(t, s.UpsertOcpiSession(ctx, first), "the session that consumed it may write it again")

		second := newOcpiSessionRecord(2, conn1, "NL", "EMS", ocpiAt)
		second.AuthorizationId = &a.Id
		assert.ErrorIs(t, s.UpsertOcpiSession(ctx, second), store.ErrAlreadyExists)
		got, err := s.GetOcpiSession(ctx, second.Id)
		require.NoError(t, err)
		assert.Nil(t, got, "nothing is written")

		sameTx := newOcpiSessionRecord(3, conn1, "NL", "EMS", ocpiAt)
		sameTx.TransactionId = first.TransactionId
		assert.ErrorIs(t, s.UpsertOcpiSession(ctx, sameTx), store.ErrAlreadyExists)

		missing := newOcpiSessionRecord(4, conn1, "NL", "EMS", ocpiAt)
		unknown := ocpiAuthorizationId(9)
		missing.AuthorizationId = &unknown
		assert.ErrorIs(t, s.UpsertOcpiSession(ctx, missing), store.ErrNotFound)
		missing = newOcpiSessionRecord(4, ocpiConnectionId(9), "NL", "EMS", ocpiAt)
		assert.ErrorIs(t, s.UpsertOcpiSession(ctx, missing), store.ErrNotFound)
		missing = newOcpiSessionRecord(4, conn1, "NL", "EMS", ocpiAt)
		missing.PartyRef = "party-x"
		assert.ErrorIs(t, s.UpsertOcpiSession(ctx, missing), store.ErrNotFound)
		missing = newOcpiSessionRecord(4, conn1, "NL", "EMS", ocpiAt)
		missing.Status = "PENDING"
		assert.Error(t, s.UpsertOcpiSession(ctx, missing))
		got, err = s.GetOcpiSession(ctx, missing.Id)
		require.NoError(t, err)
		assert.Nil(t, got)
	})

	t.Run("the sessions are listed by eMSP, connection and time, in pages", func(t *testing.T) {
		s := newOcpiSessionStoreFixture(t, newStore)
		syncOcpiParties(t, s, ocpiOtherOrg, ocpiParty("party-o", "ES", "OOO"))
		for i, emsp := range [][2]string{{"NL", "EMS"}, {"DE", "EMS"}, {"NL", "EMS"}, {"NL", "OTH"}} {
			conn := conn1
			if i == 2 {
				conn = conn2
			}
			require.NoError(t, s.UpsertOcpiSession(ctx, newOcpiSessionRecord(i+1, conn, emsp[0], emsp[1], ocpiAt.Add(time.Duration(4-i)*time.Minute))))
		}

		list := func(f store.OcpiObjectFilter, offset, limit int) ([]string, int64) {
			t.Helper()
			recs, total, err := s.ListOcpiSessions(ctx, f, offset, limit)
			require.NoError(t, err)
			return ocpiSessionIds(recs), total
		}
		ids, total := list(store.OcpiObjectFilter{PartyRef: "party-a"}, 0, 0)
		assert.Equal(t, []string{ocpiSessionId(4), ocpiSessionId(3), ocpiSessionId(2), ocpiSessionId(1)}, ids)
		assert.Equal(t, int64(4), total)

		ids, total = list(store.OcpiObjectFilter{PartyRef: "party-a"}, 1, 2)
		assert.Equal(t, []string{ocpiSessionId(3), ocpiSessionId(2)}, ids)
		assert.Equal(t, int64(4), total)

		nl := []store.OcpiPartyCode{{CountryCode: "NL", PartyId: "EMS"}}
		ids, total = list(store.OcpiObjectFilter{PartyRef: "party-a", EmspParties: nl}, 0, 0)
		assert.Equal(t, []string{ocpiSessionId(3), ocpiSessionId(1)}, ids)
		assert.Equal(t, int64(2), total)

		two := []store.OcpiPartyCode{nl[0], {CountryCode: "DE", PartyId: "EMS"}}
		ids, _ = list(store.OcpiObjectFilter{PartyRef: "party-a", EmspParties: two, ConnectionId: &conn1}, 0, 0)
		assert.Equal(t, []string{ocpiSessionId(2), ocpiSessionId(1)}, ids)

		from, to := ocpiAt.Add(2*time.Minute), ocpiAt.Add(4*time.Minute)
		ids, total = list(store.OcpiObjectFilter{PartyRef: "party-a", UpdatedFrom: &from, UpdatedTo: &to}, 0, 0)
		assert.Equal(t, []string{ocpiSessionId(3), ocpiSessionId(2)}, ids)
		assert.Equal(t, int64(2), total)

		ids, total = list(store.OcpiObjectFilter{PartyRef: "party-o"}, 0, 0)
		assert.Empty(t, ids)
		assert.Zero(t, total)
		notUUID := "not-a-uuid"
		ids, _ = list(store.OcpiObjectFilter{PartyRef: "party-a", ConnectionId: &notUUID}, 0, 0)
		assert.Empty(t, ids)
	})

	t.Run("a CDR is stored once, listed until delivered and keeps who took it", func(t *testing.T) {
		s := newOcpiSessionStoreFixture(t, newStore)
		rec := newOcpiSessionRecord(1, conn1, "NL", "EMS", ocpiAt)
		require.NoError(t, s.UpsertOcpiSession(ctx, rec))
		const cdrA, cdrB = "0193b2c4-0000-7000-8000-00000000f001", "0193b2c4-0000-7000-8000-00000000f002"
		first := newOcpiCdrRecord(cdrA, conn1, &rec.Id, ocpiAt.Add(time.Minute))
		require.NoError(t, s.CreateOcpiCdr(ctx, first))
		again := newOcpiCdrRecord(cdrA, conn1, &rec.Id, ocpiAt.Add(time.Hour))
		again.Data = []byte(`{"changed":true}`)
		require.NoError(t, s.CreateOcpiCdr(ctx, again), "a second create is no error")
		credit := newOcpiCdrRecord(cdrB, conn1, &rec.Id, ocpiAt)
		credit.Credit = true
		require.NoError(t, s.CreateOcpiCdr(ctx, credit))

		got, err := s.GetOcpiCdr(ctx, cdrA)
		require.NoError(t, err)
		require.NotNil(t, got)
		assert.JSONEq(t, string(first.Data), string(got.Data), "the first one stays")
		assert.Equal(t, ocpiAt.Add(time.Minute), got.LastUpdated)
		assert.Equal(t, rec.Id, *got.SessionId)
		assert.False(t, got.CreatedAt.IsZero())

		nl := []store.OcpiPartyCode{{CountryCode: "NL", PartyId: "EMS"}}
		undelivered, err := s.ListUndeliveredOcpiCdrs(ctx, "party-a", nl, 0)
		require.NoError(t, err)
		assert.Equal(t, []string{cdrB, cdrA}, ocpiCdrIds(undelivered))
		assert.True(t, undelivered[0].Credit)
		undelivered, err = s.ListUndeliveredOcpiCdrs(ctx, "party-a", []store.OcpiPartyCode{{CountryCode: "DE", PartyId: "EMS"}}, 0)
		require.NoError(t, err)
		assert.Empty(t, undelivered)

		location := "https://emsp.example.com/ocpi/2.2.1/cdrs/123"
		require.NoError(t, s.MarkOcpiCdrDelivered(ctx, cdrA, conn2, ocpiAt.Add(time.Hour), &location))
		got, err = s.GetOcpiCdr(ctx, cdrA)
		require.NoError(t, err)
		require.NotNil(t, got.DeliveredAt)
		assert.Equal(t, ocpiAt.Add(time.Hour), *got.DeliveredAt)
		assert.Equal(t, conn2, got.ConnectionId)
		assert.Equal(t, location, *got.PeerLocationUrl)
		undelivered, err = s.ListUndeliveredOcpiCdrs(ctx, "party-a", nil, 1)
		require.NoError(t, err)
		assert.Equal(t, []string{cdrB}, ocpiCdrIds(undelivered))

		assert.ErrorIs(t, s.MarkOcpiCdrDelivered(ctx, "missing", conn1, ocpiAt, nil), store.ErrNotFound)
		assert.ErrorIs(t, s.MarkOcpiCdrDelivered(ctx, cdrB, ocpiConnectionId(9), ocpiAt, nil), store.ErrNotFound)

		cdrs, total, err := s.ListOcpiCdrs(ctx, store.OcpiObjectFilter{PartyRef: "party-a", ConnectionId: &conn2}, 0, 0)
		require.NoError(t, err)
		assert.Equal(t, []string{cdrA}, ocpiCdrIds(cdrs))
		assert.Equal(t, int64(1), total)
		cdrs, total, err = s.ListOcpiCdrs(ctx, store.OcpiObjectFilter{PartyRef: "party-a", EmspParties: nl}, 0, 1)
		require.NoError(t, err)
		assert.Equal(t, []string{cdrB}, ocpiCdrIds(cdrs))
		assert.Equal(t, int64(2), total)

		unknownSession := ocpiSessionId(9)
		assert.ErrorIs(t, s.CreateOcpiCdr(ctx, newOcpiCdrRecord("cdr-x", conn1, &unknownSession, ocpiAt)), store.ErrNotFound)
		assert.ErrorIs(t, s.CreateOcpiCdr(ctx, newOcpiCdrRecord("cdr-x", ocpiConnectionId(9), nil, ocpiAt)), store.ErrNotFound)
		missing, err := s.GetOcpiCdr(ctx, "cdr-x")
		require.NoError(t, err)
		assert.Nil(t, missing)
	})
}
