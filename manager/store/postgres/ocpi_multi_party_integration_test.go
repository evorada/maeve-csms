// SPDX-License-Identifier: Apache-2.0

//go:build integration

package postgres_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/golang-migrate/migrate/v4"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/store/postgres"
	"github.com/thoughtworks/maeve-csms/manager/store/storetest"
)

func TestOcpiMultiPartyStore(t *testing.T) {
	storetest.TestOcpiMultiPartyStore(t, emptyTestStore)
}

func TestOcpiTokenStore(t *testing.T) {
	storetest.TestOcpiTokenStore(t, emptyTestStore)
}

func TestOcpiCommandStore(t *testing.T) {
	storetest.TestOcpiCommandStore(t, emptyTestStore)
}

func TestOcpiSessionStore(t *testing.T) {
	storetest.TestOcpiSessionStore(t, emptyTestStore)
}

// Two workers that claim from the push queue at the same time never get the same item:
// the claim skips the rows that the other one has locked.
func TestOcpiPushClaimsOfConcurrentWorkersAreDisjoint(t *testing.T) {
	ctx := context.Background()
	s := emptyTestStore(t)
	require.NoError(t, s.SyncOcpiTenantParties(ctx, testOrgA, []*store.OcpiTenantParty{{
		Id: "party-a", CountryCode: "GB", PartyId: "AAA", BusinessDetails: store.OcpiBusinessDetails{Name: "A"},
		Status: store.OcpiTenantPartyStatusActive,
	}}))
	conn := &store.OcpiConnection{Id: "0193b2c4-0000-7000-8000-00000000c001", OrgId: testOrgA, PartyRef: "party-a",
		Name: "peer", Kind: store.OcpiConnectionKindDirect, Purpose: store.OcpiConnectionPurposeRoaming,
		Status: store.OcpiConnectionStatusConnected, InitiatedBy: store.OcpiConnectionInitiatorUs}
	require.NoError(t, s.CreateOcpiConnection(ctx, conn))
	due := time.Now().Add(-time.Minute)
	const items = 100
	for i := range items {
		require.NoError(t, s.EnqueueOcpiPush(ctx, &store.OcpiPushItem{ConnectionId: conn.Id, Module: "locations",
			ObjectKey: fmt.Sprintf("LOC%03d", i), Operation: store.OcpiPushPut, NextAttemptAt: due}))
	}

	start := make(chan struct{})
	claimed := make([][]int64, 2)
	errs := make([]error, 2)
	var wg sync.WaitGroup
	for w := range claimed {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			for {
				batch, err := s.ClaimOcpiPushes(ctx, time.Now(), time.Hour, 3, 0)
				if err != nil {
					errs[w] = err
					return
				}
				if len(batch) == 0 {
					return
				}
				for _, item := range batch {
					claimed[w] = append(claimed[w], item.Id)
				}
			}
		}()
	}
	close(start)
	wg.Wait()
	require.NoError(t, errs[0])
	require.NoError(t, errs[1])

	seen := map[int64]int{}
	for w := range claimed {
		for _, id := range claimed[w] {
			seen[id]++
		}
	}
	assert.Len(t, seen, items)
	for id, n := range seen {
		assert.Equal(t, 1, n, "item %d was claimed by both workers", id)
	}
	t.Logf("the workers claimed %d and %d items", len(claimed[0]), len(claimed[1]))
}

// A party may send through its hub right after the hub sent it, also when the read replica
// is behind. Here the replica is a database that has the tables and no rows.
func TestTheSendersThroughAHubAreReadFromThePrimary(t *testing.T) {
	ctx := context.Background()
	emptyTestStore(t)
	replicaConnString, _ := migrationTestDatabase(t, "maeve_ocpi_replica")
	migrateUp(t, replicaConnString)
	s, err := postgres.NewStore(ctx, connString, replicaConnString)
	require.NoError(t, err)
	defer s.Close()
	require.NoError(t, s.SyncOcpiTenantParties(ctx, testOrgA, []*store.OcpiTenantParty{{
		Id: "party-a", CountryCode: "GB", PartyId: "AAA", BusinessDetails: store.OcpiBusinessDetails{Name: "A"},
		Status: store.OcpiTenantPartyStatusActive,
	}}))
	conn := &store.OcpiConnection{Id: "0193b2c4-0000-7000-8000-00000000c001", OrgId: testOrgA, PartyRef: "party-a",
		Name: "hub", Kind: store.OcpiConnectionKindHub, Purpose: store.OcpiConnectionPurposeRoaming,
		Status: store.OcpiConnectionStatusConnected, InitiatedBy: store.OcpiConnectionInitiatorUs}
	require.NoError(t, s.CreateOcpiConnection(ctx, conn))
	_, err = s.SetOcpiHubParty(ctx, &store.OcpiHubParty{ConnectionId: conn.Id, CountryCode: "NL", PartyId: "EMS", Role: "EMSP",
		Status: "CONNECTED", LastUpdated: time.Now()})
	require.NoError(t, err)

	sender, err := s.LookupOcpiHubSender(ctx, conn.Id, "NL", "EMS")
	require.NoError(t, err)
	assert.Equal(t, store.OcpiHubSenderListed, sender)
}

// What follows an event or an answer of a station finds the row that it is about, also
// when the read replica is behind. Here the replica has the tables and no rows.
func TestReadsThatFollowAWriteAreOfThePrimary(t *testing.T) {
	ctx := context.Background()
	emptyTestStore(t)
	replicaConnString, _ := migrationTestDatabase(t, "maeve_primary_reads_replica")
	migrateUp(t, replicaConnString)
	s, err := postgres.NewStore(ctx, connString, replicaConnString)
	require.NoError(t, err)
	defer s.Close()
	require.NoError(t, s.SyncOcpiTenantParties(ctx, testOrgA, []*store.OcpiTenantParty{{
		Id: "party-a", CountryCode: "GB", PartyId: "AAA", BusinessDetails: store.OcpiBusinessDetails{Name: "A"},
		Status: store.OcpiTenantPartyStatusActive,
	}}))
	got, err := s.GetOcpiTenantParty(ctx, "party-a")
	require.NoError(t, err)
	assert.Nil(t, got, "a plain read is of the replica")
	got, err = s.GetOcpiTenantParty(store.WithPrimaryReads(ctx), "party-a")
	require.NoError(t, err)
	assert.NotNil(t, got)

	require.NoError(t, s.SetChargeStationAuth(ctx, "cs001", &store.ChargeStationAuth{SecurityProfile: store.TLSWithBasicAuth}))
	require.NoError(t, s.SetDisplayMessage(ctx, &store.DisplayMessage{ChargeStationId: "cs001", Id: 5,
		Priority: store.MessagePriorityNormalCycle, Message: store.MessageContent{Content: "hello", Format: store.MessageFormatASCII}}))
	message, err := s.GetDisplayMessage(ctx, "cs001", 5)
	require.NoError(t, err)
	assert.NotNil(t, message, "the answer of the station to SetDisplayMessage")
}

// Migration 000072 creates the tables of the multi-party OCPI role, whose constraints
// hold even for a writer that does not go through the store; down removes them and the
// rank function, and nothing else.
func TestMigration_CreateOcpiMultiParty(t *testing.T) {
	ctx := context.Background()
	const (
		versionBefore = 71
		versionAfter  = 72
	)
	migrationConnString, pool := migrationTestDatabase(t, "maeve_migration_000072")
	exec := func(sql string, args ...any) error {
		_, err := pool.Exec(ctx, sql, args...)
		return err
	}
	tables := func() []string {
		t.Helper()
		rows, err := pool.Query(ctx, `SELECT tablename FROM pg_tables WHERE schemaname = 'public'
			AND tablename LIKE 'ocpi_%' ORDER BY tablename`)
		require.NoError(t, err)
		defer rows.Close()
		var names []string
		for rows.Next() {
			var name string
			require.NoError(t, rows.Scan(&name))
			names = append(names, name)
		}
		require.NoError(t, rows.Err())
		return names
	}
	legacy := []string{"ocpi_parties", "ocpi_registrations"}

	migrateTo(t, migrationConnString, versionBefore)
	assert.Equal(t, legacy, tables())

	migrateTo(t, migrationConnString, versionAfter)
	assert.Equal(t, []string{"ocpi_connection_modules", "ocpi_connections", "ocpi_hub_parties", "ocpi_location_index",
		"ocpi_parties", "ocpi_push_queue", "ocpi_registrations", "ocpi_tenant_parties"}, tables())

	const orgA, orgB = "0193b2c4-0000-7000-8000-0000000000a1", "0193b2c4-0000-7000-8000-0000000000b2"
	party := `INSERT INTO ocpi_tenant_parties (id, org_id, country_code, party_id, internal, name, status)
		VALUES ($1, $2, $3, $4, $5, 'party', 'active')`
	require.NoError(t, exec(party, "party-a", orgA, "GB", "AAA", false))
	require.NoError(t, exec(party, "party-x", orgA, "XX", "AAA", true))
	assert.Error(t, exec(party, "party-y", orgA, "XX", "YYY", false), "an XX party is internal")
	assert.Error(t, exec(party, "party-g", orgA, "GB", "GGG", true), "only an XX party is internal")
	assert.Error(t, exec(party, "party-l", orgA, "gb", "LLL", false), "codes are upper case")
	assert.Error(t, exec(party, "party-b", orgB, "GB", "AAA", false), "a code is used once")

	connection := `INSERT INTO ocpi_connections (id, org_id, party_ref, name, kind, status, initiated_by, inbound_token_hash)
		VALUES ($1, $2, 'party-a', 'peer', 'direct', 'connected', 'us', $3)`
	require.NoError(t, exec(connection, "0193b2c4-0000-7000-8000-00000000c001", orgA, make([]byte, 32)))
	assert.Error(t, exec(connection, "0193b2c4-0000-7000-8000-00000000c002", orgB, nil), "the party is of another org")
	assert.Error(t, exec(connection, "0193b2c4-0000-7000-8000-00000000c003", orgA, []byte("a token")), "a hash has 32 bytes")
	assert.Error(t, exec(connection, "0193b2c4-0000-7000-8000-00000000c004", orgA, make([]byte, 32)), "a hash is used once")

	queue := `INSERT INTO ocpi_push_queue (connection_id, module, object_key, operation, status)
		VALUES ('0193b2c4-0000-7000-8000-00000000c001', 'locations', 'LOC1', 'PUT', $1)`
	require.NoError(t, exec(queue, "pending"))
	require.NoError(t, exec(queue, "in_flight"))
	assert.Error(t, exec(queue, "pending"), "one pending item per object")
	var rank int
	require.NoError(t, pool.QueryRow(ctx, `SELECT ocpi_push_rank('DELETE') * 1000 + ocpi_push_rank('PUT') * 100
		+ ocpi_push_rank('POST') * 10 + ocpi_push_rank('PATCH')`).Scan(&rank))
	assert.Equal(t, 4321, rank)

	// down: the new tables and the function go, the legacy tables stay
	migrateTo(t, migrationConnString, versionBefore)
	assert.Equal(t, legacy, tables())
	var functions int
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM pg_proc WHERE proname = 'ocpi_push_rank'`).Scan(&functions))
	assert.Equal(t, 0, functions)

	// and up again
	migrateTo(t, migrationConnString, versionAfter)
	assert.Len(t, tables(), 8)
}

// Migration 000073 makes a party code unique among the parties that are not retired, so
// that an org can give the code of a retired party to a new one. Down makes it unique
// among all parties again; it fails, and changes nothing, while two parties share a code.
func TestMigration_OcpiPartyCodeReuse(t *testing.T) {
	ctx := context.Background()
	const (
		versionBefore = 72
		versionAfter  = 73
	)
	migrationConnString, pool := migrationTestDatabase(t, "maeve_migration_000073")
	const orgA = "0193b2c4-0000-7000-8000-0000000000a1"
	insertParty := func(id, status string) error {
		_, err := pool.Exec(ctx, `INSERT INTO ocpi_tenant_parties (id, org_id, country_code, party_id, internal, name, status)
			VALUES ($1, $2, 'GB', 'AAA', false, 'party', $3)`, id, orgA, status)
		return err
	}
	codeConstraints := func() int {
		t.Helper()
		var n int
		require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM pg_constraint
			WHERE conname = 'ocpi_tenant_parties_code_unique' AND contype = 'u'`).Scan(&n))
		return n
	}
	partialIndexes := func() int {
		t.Helper()
		var n int
		require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM pg_indexes
			WHERE indexname = 'ocpi_tenant_parties_code_unique' AND indexdef LIKE '%WHERE%'`).Scan(&n))
		return n
	}

	migrateTo(t, migrationConnString, versionBefore)
	assert.Equal(t, 1, codeConstraints())
	require.NoError(t, insertParty("party-a", "retired"))
	assert.Error(t, insertParty("party-a2", "active"), "before: a retired party holds its code")

	// up: a retired party does not hold its code, one party that is not retired does
	migrateTo(t, migrationConnString, versionAfter)
	assert.Equal(t, 0, codeConstraints())
	assert.Equal(t, 1, partialIndexes())
	require.NoError(t, insertParty("party-a2", "active"))
	assert.Error(t, insertParty("party-a3", "draft"), "one party that is not retired has the code")

	// down while two parties share the code fails and changes nothing
	m, err := migrate.New("file://./migrations", migrationConnString)
	require.NoError(t, err)
	err = m.Migrate(versionBefore)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "more than one party with the same code")
	assert.Equal(t, 0, codeConstraints())
	assert.Equal(t, 1, partialIndexes())

	// once the retired party is removed by hand (and the failed migration is cleared),
	// down restores the constraint over all parties
	_, err = pool.Exec(ctx, `DELETE FROM ocpi_tenant_parties WHERE id = 'party-a'`)
	require.NoError(t, err)
	require.NoError(t, m.Force(versionAfter))
	sourceErr, dbErr := m.Close()
	require.NoError(t, sourceErr)
	require.NoError(t, dbErr)
	migrateTo(t, migrationConnString, versionBefore)
	assert.Equal(t, 1, codeConstraints())
	assert.Equal(t, 0, partialIndexes())
	assert.Error(t, insertParty("party-a4", "retired"), "a retired party holds its code again")

	// and up again with the party in the table
	migrateTo(t, migrationConnString, versionAfter)
	assert.Equal(t, 1, partialIndexes())
}

// Migration 000074 adds the hash of the previous inbound token of a connection, a SHA-256
// that is unique when set; down drops it.
func TestMigration_OcpiPreviousInboundToken(t *testing.T) {
	ctx := context.Background()
	const (
		versionBefore = 73
		versionAfter  = 74
	)
	migrationConnString, pool := migrationTestDatabase(t, "maeve_migration_000074")
	const orgA = "0193b2c4-0000-7000-8000-0000000000a1"
	columns := func() int {
		t.Helper()
		var n int
		require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM information_schema.columns
			WHERE table_name = 'ocpi_connections' AND column_name = 'previous_inbound_token_hash'`).Scan(&n))
		return n
	}
	insertConnection := func(id string, previous []byte) error {
		_, err := pool.Exec(ctx, `INSERT INTO ocpi_connections (id, org_id, party_ref, name, kind, status, initiated_by,
			previous_inbound_token_hash) VALUES ($1, $2, 'party-a', 'peer', 'direct', 'connected', 'us', $3)`, id, orgA, previous)
		return err
	}

	migrateTo(t, migrationConnString, versionBefore)
	_, err := pool.Exec(ctx, `INSERT INTO ocpi_tenant_parties (id, org_id, country_code, party_id, internal, name, status)
		VALUES ('party-a', $1, 'GB', 'AAA', false, 'party', 'active')`, orgA)
	require.NoError(t, err)
	assert.Equal(t, 0, columns())

	migrateTo(t, migrationConnString, versionAfter)
	assert.Equal(t, 1, columns())
	hash := bytes.Repeat([]byte{1}, 32)
	require.NoError(t, insertConnection("0193b2c4-0000-7000-8000-00000000c001", hash))
	require.NoError(t, insertConnection("0193b2c4-0000-7000-8000-00000000c002", nil))
	assert.Error(t, insertConnection("0193b2c4-0000-7000-8000-00000000c003", hash), "unique when set")
	assert.Error(t, insertConnection("0193b2c4-0000-7000-8000-00000000c004", []byte("a token")), "a SHA-256")

	migrateTo(t, migrationConnString, versionBefore)
	assert.Equal(t, 0, columns())
	migrateTo(t, migrationConnString, versionAfter)
	assert.Equal(t, 1, columns())
}

// Whoever is first, a close of a connection and the tokens that arrive on it at the same
// time leave no token on the closed connection, and a change of a token that waits for its
// lock does not end in a deadlock with the close.
func TestNoOcpiTokenIsLeftOnAClosedConnection(t *testing.T) {
	ctx := context.Background()
	s := emptyTestStore(t)
	require.NoError(t, s.SyncOcpiTenantParties(ctx, testOrgA, []*store.OcpiTenantParty{{
		Id: "party-a", CountryCode: "GB", PartyId: "AAA", BusinessDetails: store.OcpiBusinessDetails{Name: "A"},
		Status: store.OcpiTenantPartyStatusActive,
	}}))
	for round := range 5 {
		conn := &store.OcpiConnection{Id: fmt.Sprintf("0193b2c4-0000-7000-8000-00000000c%03d", round), OrgId: testOrgA, PartyRef: "party-a",
			Name: "peer", Kind: store.OcpiConnectionKindDirect, Purpose: store.OcpiConnectionPurposeRoaming,
			Status: store.OcpiConnectionStatusConnected, InitiatedBy: store.OcpiConnectionInitiatorUs}
		require.NoError(t, s.CreateOcpiConnection(ctx, conn))
		token := func(uid string) *store.OcpiToken {
			return &store.OcpiToken{OrgId: testOrgA, PartyRef: "party-a", ConnectionId: conn.Id, CountryCode: "NL", PartyId: "EMS",
				Uid: uid, Type: "RFID", ContractId: "C1", Issuer: "Issuer", Valid: true, Whitelist: "ALWAYS", LastUpdated: time.Now()}
		}
		_, err := s.UpsertOcpiToken(ctx, token("UID-0"))
		require.NoError(t, err)

		var wg sync.WaitGroup
		errs := make(chan error, 200)
		for w := range 4 {
			wg.Go(func() {
				for i := range 20 {
					err := s.RunInTx(ctx, func(ctx context.Context) error {
						if _, err := s.LockOcpiToken(ctx, conn.Id, "party-a", "NL", "EMS", "UID-0", "RFID"); err != nil {
							return err
						}
						uid := "UID-0"
						if w%2 == 0 {
							uid = fmt.Sprintf("UID-%d-%d", w, i)
						}
						_, err := s.UpsertOcpiToken(ctx, token(uid))
						return err
					})
					if err != nil && !errors.Is(err, store.ErrNotFound) {
						errs <- err
					}
				}
			})
		}
		wg.Go(func() {
			time.Sleep(5 * time.Millisecond)
			errs <- s.RunInTx(ctx, func(ctx context.Context) error {
				closed := *conn
				closed.Status = store.OcpiConnectionStatusClosed
				if err := s.UpdateOcpiConnection(ctx, &closed); err != nil {
					return err
				}
				_, err := s.DeleteOcpiTokens(ctx, conn.Id)
				return err
			})
		})
		wg.Wait()
		close(errs)
		for err := range errs {
			require.NoError(t, err)
		}
		_, total, err := s.ListOcpiTokens(ctx, conn.Id, 0, 0)
		require.NoError(t, err)
		assert.Zero(t, total)
	}
}
