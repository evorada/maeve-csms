// SPDX-License-Identifier: Apache-2.0

//go:build integration

package postgres_test

import (
	"context"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/store/postgres"
	"github.com/thoughtworks/maeve-csms/manager/store/storetest"
)

func TestFileStore(t *testing.T) {
	storetest.TestFileStore(t, emptyTestStore)
}

var fileTestDay = time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)

const fileTestHash = "5e884898da28047151d0e56f8dc6292773603d0d6aabbdd62a11ef721d1542d8"

// fileTestRecord returns a pending file of the org, with the name as the last part of its
// object key, that is not stored yet.
func fileTestRecord(orgId string, kind store.FileKind, name string) *store.FileRecord {
	return &store.FileRecord{
		OrgId:     orgId,
		Kind:      kind,
		Status:    store.FileStatusPending,
		ObjectKey: orgId + "/" + string(kind) + "/2026/12/" + name,
		FileName:  name,
	}
}

func fileTestCredential(f *store.FileRecord, username string) *store.FileCredential {
	hash := fileTestHash
	return &store.FileCredential{
		FileId:     f.Id,
		OrgId:      f.OrgId,
		Purpose:    store.FileCredentialDownload,
		Protocol:   store.TransferProtocolFTPS,
		Username:   username,
		SecretHash: &hash,
		ExpiresAt:  fileTestDay.Add(time.Hour),
	}
}

// fileRowCounts returns the number of the files and of the file credentials.
func fileRowCounts(t *testing.T, pool *pgxpool.Pool) [2]int {
	t.Helper()
	var counts [2]int
	for i, table := range []string{"files", "file_credentials"} {
		require.NoError(t, pool.QueryRow(context.Background(), `SELECT count(*) FROM `+table).Scan(&counts[i]))
	}
	return counts
}

// The credentials of a file go with its record: nothing is left that names a file that
// does not exist. The store itself never deletes a record.
func TestFileCredentialsAreDeletedWithTheirFile(t *testing.T) {
	ctx := context.Background()
	s := emptyTestStore(t)
	f := fileTestRecord(testOrgA, store.FileKindFirmware, "a.bin")
	kept := fileTestRecord(testOrgA, store.FileKindFirmware, "kept.bin")
	require.NoError(t, s.CreateFile(ctx, f))
	require.NoError(t, s.CreateFile(ctx, kept))
	require.NoError(t, s.CreateFileCredential(ctx, fileTestCredential(f, "d0000000001a")))
	require.NoError(t, s.CreateFileCredential(ctx, fileTestCredential(f, "d0000000002a")))
	require.NoError(t, s.CreateFileCredential(ctx, fileTestCredential(kept, "d0000000003a")))
	require.Equal(t, [2]int{2, 3}, fileRowCounts(t, testPool))

	_, err := testPool.Exec(ctx, `DELETE FROM files WHERE id = $1`, f.Id)
	require.NoError(t, err)

	assert.Equal(t, [2]int{1, 1}, fileRowCounts(t, testPool))
	_, err = s.GetFileCredentialByUsername(ctx, "d0000000001a")
	assert.ErrorIs(t, err, store.ErrNotFound)
	c, err := s.GetFileCredentialByUsername(ctx, "d0000000003a")
	require.NoError(t, err)
	assert.Equal(t, kept.Id, c.FileId)
}

// The CHECKs, the unique keys and the foreign key of the tables refuse what the store
// never writes, whoever writes it.
func TestFileTablesRefuseWhatTheStoreNeverWrites(t *testing.T) {
	ctx := context.Background()
	s := emptyTestStore(t)
	f := fileTestRecord(testOrgA, store.FileKindFirmware, "a.bin")
	require.NoError(t, s.CreateFile(ctx, f))
	require.NoError(t, s.CreateFileCredential(ctx, fileTestCredential(f, "d0000000001a")))
	before := fileRowCounts(t, testPool)

	files := `INSERT INTO files (id, org_id, kind, status, object_key, file_name, size_bytes, sha256, metadata, upload_protocol)
		VALUES (gen_random_uuid(), '` + testOrgA + `', `
	for name, tc := range map[string]struct{ values, constraint string }{
		"a kind that is none":         {`'export', 'pending', 'k1', 'n', NULL, NULL, '{}', NULL`, "files_kind_check"},
		"a status that is none":       {`'firmware', 'uploading', 'k1', 'n', NULL, NULL, '{}', NULL`, "files_status_check"},
		"a protocol that is none":     {`'firmware', 'pending', 'k1', 'n', NULL, NULL, '{}', 'sftp'`, "files_upload_protocol_check"},
		"no object key":               {`'firmware', 'pending', '', 'n', NULL, NULL, '{}', NULL`, "files_object_key_check"},
		"an object key that is taken": {`'firmware', 'pending', '` + f.ObjectKey + `', 'n', NULL, NULL, '{}', NULL`, "files_object_key_unique"},
		"no file name":                {`'firmware', 'pending', 'k1', '', NULL, NULL, '{}', NULL`, "files_file_name_check"},
		"a negative size":             {`'firmware', 'pending', 'k1', 'n', -1, NULL, '{}', NULL`, "files_size_check"},
		"a hash in capitals":          {`'firmware', 'pending', 'k1', 'n', NULL, '` + strings.ToUpper(fileTestHash) + `', '{}', NULL`, "files_sha256_check"},
		"a hash that is too short":    {`'firmware', 'pending', 'k1', 'n', NULL, 'abcd', '{}', NULL`, "files_sha256_check"},
		"metadata that is an array":   {`'firmware', 'pending', 'k1', 'n', NULL, NULL, '[]', NULL`, "files_metadata_check"},
		"metadata that is null":       {`'firmware', 'pending', 'k1', 'n', NULL, NULL, 'null', NULL`, "files_metadata_check"},
	} {
		_, err := testPool.Exec(ctx, files+tc.values+`)`)
		requireConstraint(t, err, tc.constraint, name)
	}

	credentials := `INSERT INTO file_credentials (id, file_id, org_id, purpose, protocol, username, secret_hash, expires_at, used_at)
		VALUES (gen_random_uuid(), `
	fileId := `'` + f.Id + `', '` + testOrgA + `', `
	for name, tc := range map[string]struct{ values, constraint string }{
		"a file that does not exist":  {`gen_random_uuid(), '` + testOrgA + `', 'upload', 'ftp', 'u1', '` + fileTestHash + `', NOW(), NULL`, "file_credentials_file_fkey"},
		"a purpose that is none":      {fileId + `'delete', 'ftp', 'u1', '` + fileTestHash + `', NOW(), NULL`, "file_credentials_purpose_check"},
		"a protocol that is not FTP":  {fileId + `'upload', 'https', 'u1', '` + fileTestHash + `', NOW(), NULL`, "file_credentials_protocol_check"},
		"no user name":                {fileId + `'upload', 'ftp', '', '` + fileTestHash + `', NOW(), NULL`, "file_credentials_username_check"},
		"a user name that is taken":   {fileId + `'upload', 'ftp', 'd0000000001a', '` + fileTestHash + `', NOW(), NULL`, "file_credentials_username_unique"},
		"a password instead of hash":  {fileId + `'upload', 'ftp', 'u1', 'hunter2', NOW(), NULL`, "file_credentials_secret_hash_check"},
		"a used credential with hash": {fileId + `'upload', 'ftp', 'u1', '` + fileTestHash + `', NOW(), NOW()`, "file_credentials_used_check"},
	} {
		_, err := testPool.Exec(ctx, credentials+tc.values+`)`)
		requireConstraint(t, err, tc.constraint, name)
	}
	_, err := testPool.Exec(ctx, `UPDATE file_credentials SET used_at = NOW() WHERE username = 'd0000000001a'`)
	requireConstraint(t, err, "file_credentials_used_check", "a use that leaves the hash")

	assert.Equal(t, before, fileRowCounts(t, testPool))
}

// A call that the file store refuses leaves the transaction of the caller usable: what
// came before it and what comes after it is committed.
func TestFileStoreRefusalsLeaveTheTransactionUsable(t *testing.T) {
	ctx := context.Background()
	s := emptyTestStore(t)
	existing := fileTestRecord(testOrgA, store.FileKindFirmware, "existing.bin")
	require.NoError(t, s.CreateFile(ctx, existing))
	require.NoError(t, s.CreateFileCredential(ctx, fileTestCredential(existing, "d0000000001a")))
	deleted := fileTestRecord(testOrgA, store.FileKindLog, "deleted.log")
	deleted.Status = store.FileStatusDeleted
	require.NoError(t, s.CreateFile(ctx, deleted))

	require.NoError(t, testStore.RunInTx(ctx, func(ctx context.Context) error {
		require.NoError(t, s.CreateFile(ctx, fileTestRecord(testOrgA, store.FileKindLog, "before.log")))

		// an object key, an id and a user name that exist
		sameKey := fileTestRecord(testOrgB, store.FileKindFirmware, "other.bin")
		sameKey.ObjectKey = existing.ObjectKey
		require.ErrorIs(t, s.CreateFile(ctx, sameKey), store.ErrAlreadyExists)
		sameId := fileTestRecord(testOrgB, store.FileKindFirmware, "other.bin")
		sameId.Id = existing.Id
		require.ErrorIs(t, s.CreateFile(ctx, sameId), store.ErrAlreadyExists)
		require.ErrorIs(t, s.CreateFileCredential(ctx, fileTestCredential(existing, "d0000000001a")), store.ErrAlreadyExists)
		// a file that does not exist
		noFile := fileTestCredential(existing, "d0000000002a")
		noFile.FileId = "0193b2c7-0000-7000-8000-0000000000ff"
		require.ErrorIs(t, s.CreateFileCredential(ctx, noFile), store.ErrNotFound)
		_, err := s.GetFile(ctx, noFile.FileId)
		require.ErrorIs(t, err, store.ErrNotFound)
		_, err = s.GetFileCredentialByUsername(ctx, "nobody")
		require.ErrorIs(t, err, store.ErrNotFound)
		missing := fileTestRecord(testOrgA, store.FileKindLog, "missing.log")
		missing.Id = noFile.FileId
		require.ErrorIs(t, s.UpdateFile(ctx, missing), store.ErrNotFound)
		require.ErrorIs(t, s.MarkFileCredentialUsed(ctx, noFile.FileId, fileTestDay), store.ErrNotFound)
		// a status and a credential that do not allow the change
		back := *deleted
		back.Status = store.FileStatusAvailable
		require.ErrorIs(t, s.UpdateFile(ctx, &back), store.ErrInvalidState)
		c, err := s.GetFileCredentialByUsername(ctx, "d0000000001a")
		require.NoError(t, err)
		require.NoError(t, s.MarkFileCredentialUsed(ctx, c.Id, fileTestDay))
		require.ErrorIs(t, s.MarkFileCredentialUsed(ctx, c.Id, fileTestDay), store.ErrInvalidState)
		// a record that cannot be kept
		invalid := fileTestRecord(testOrgA, store.FileKindLog, "invalid.log")
		invalid.Kind = "export"
		require.Error(t, s.CreateFile(ctx, invalid))

		require.NoError(t, s.CreateFile(ctx, fileTestRecord(testOrgA, store.FileKindLog, "after.log")))
		return nil
	}))

	files, _, err := s.ListFiles(ctx, store.FileFilter{OrgIds: []string{testOrgA, testOrgB}})
	require.NoError(t, err)
	names := make([]string, len(files))
	for i, f := range files {
		names[i] = f.FileName
	}
	assert.ElementsMatch(t, []string{"existing.bin", "deleted.log", "before.log", "after.log"}, names)
	assert.Equal(t, [2]int{4, 1}, fileRowCounts(t, testPool))
	requireNoOpenTransaction(t)
}

// What is done with a file depends on its status, and a login on its credential: both are
// read from the primary also when a read replica is configured. Here the replica is a
// database that has the tables and no rows, so a read that went to it would find nothing.
// The list of an operator may come from the replica.
func TestFileStoreReadsFromThePrimary(t *testing.T) {
	ctx := context.Background()
	emptyTestStore(t)
	replicaConnString, replicaPool := migrationTestDatabase(t, "maeve_files_replica")
	migrateUp(t, replicaConnString)
	s, err := postgres.NewStore(ctx, connString, replicaConnString)
	require.NoError(t, err)
	defer s.Close()

	f := fileTestRecord(testOrgA, store.FileKindDiagnostics, "a.tar.gz")
	expiresAt := fileTestDay.Add(-time.Hour)
	f.ExpiresAt = &expiresAt
	require.NoError(t, s.CreateFile(ctx, f))
	require.NoError(t, s.CreateFileCredential(ctx, fileTestCredential(f, "d0000000001a")))
	assert.Equal(t, [2]int{0, 0}, fileRowCounts(t, replicaPool))

	got, err := s.GetFile(ctx, f.Id)
	require.NoError(t, err)
	assert.Equal(t, f.Id, got.Id)
	expired, err := s.ListExpiredFiles(ctx, fileTestDay, 10)
	require.NoError(t, err)
	assert.Len(t, expired, 1)
	c, err := s.GetFileCredentialByUsername(ctx, "d0000000001a")
	require.NoError(t, err)
	assert.Equal(t, f.Id, c.FileId)

	got.Status = store.FileStatusAvailable
	require.NoError(t, s.UpdateFile(ctx, got))
	require.NoError(t, s.MarkFileCredentialUsed(ctx, c.Id, fileTestDay))
	n, err := s.RevokeFileCredentials(ctx, f.Id, store.FileCredentialDownload, nil)
	require.NoError(t, err)
	assert.Equal(t, 0, n, "the only credential was used")
	assert.Equal(t, [2]int{0, 0}, fileRowCounts(t, replicaPool))
}

// Migration 000060 creates the tables of the file store. Nothing is moved into them, and
// the down migration drops them with their rows and nothing else.
func TestMigration_CreateFiles(t *testing.T) {
	ctx := context.Background()

	const (
		versionBefore = 59
		versionAfter  = 60
	)

	migrationConnString, pool := migrationTestDatabase(t, "maeve_migration_000060")

	tables := []string{"files", "file_credentials"}
	tablesExist := func() int {
		existing := 0
		for _, table := range tables {
			var exists bool
			require.NoError(t, pool.QueryRow(ctx, `SELECT to_regclass($1::text) IS NOT NULL`, table).Scan(&exists))
			if exists {
				existing++
			}
		}
		return existing
	}
	indexes := func() []string {
		rows, err := pool.Query(ctx, `SELECT indexname::text FROM pg_indexes WHERE schemaname = 'public' AND tablename = ANY($1::text[])`, tables)
		require.NoError(t, err)
		names, err := pgx.CollectRows(rows, pgx.RowTo[string])
		require.NoError(t, err)
		slices.Sort(names)
		return names
	}
	wantIndexes := []string{
		"file_credentials_pkey",
		"file_credentials_username_unique",
		"files_object_key_unique",
		"files_pkey",
		"idx_file_credentials_expiry",
		"idx_file_credentials_file",
		"idx_files_command",
		"idx_files_expiry",
		"idx_files_org_kind_created",
		"idx_files_station_created",
	}
	stationKept := func() int {
		var stations int
		require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM charge_stations WHERE charge_station_id = 'cs-kept'`).Scan(&stations))
		return stations
	}
	// fill writes a file with a credential, moves the file and uses the credential, and
	// reads them
	fill := func() {
		migratedStore, err := postgres.NewStore(ctx, migrationConnString)
		require.NoError(t, err)
		defer migratedStore.Close()
		f := fileTestRecord(testOrgA, store.FileKindFirmware, "a.bin")
		f.Metadata = []byte(`{"version":"1.4.2"}`)
		require.NoError(t, migratedStore.CreateFile(ctx, f))
		c := fileTestCredential(f, "d0000000001a")
		require.NoError(t, migratedStore.CreateFileCredential(ctx, c))
		f.Status = store.FileStatusAvailable
		require.NoError(t, migratedStore.UpdateFile(ctx, f))
		require.NoError(t, migratedStore.MarkFileCredentialUsed(ctx, c.Id, fileTestDay))

		files, next, err := migratedStore.ListFiles(ctx, store.FileFilter{OrgIds: []string{testOrgA}})
		require.NoError(t, err)
		assert.Empty(t, next)
		require.Len(t, files, 1)
		assert.Equal(t, store.FileStatusAvailable, files[0].Status)
		got, err := migratedStore.GetFileCredentialByUsername(ctx, "d0000000001a")
		require.NoError(t, err)
		assert.Nil(t, got.SecretHash)
	}

	// 1. before: no file tables; a station is registered
	migrateTo(t, migrationConnString, versionBefore)
	assert.Equal(t, 0, tablesExist())
	_, err := pool.Exec(ctx, `INSERT INTO charge_stations (charge_station_id, security_profile, org_id) VALUES ('cs-kept', 0, $1)`, testOrgA)
	require.NoError(t, err)

	// 2. up: the tables with their indexes, and empty
	migrateTo(t, migrationConnString, versionAfter)
	assert.Equal(t, 2, tablesExist())
	assert.Equal(t, wantIndexes, indexes())
	assert.Equal(t, [2]int{0, 0}, fileRowCounts(t, pool))
	fill()
	assert.Equal(t, [2]int{1, 1}, fileRowCounts(t, pool))

	// 3. down: the tables are gone with their rows; nothing else is touched
	migrateTo(t, migrationConnString, versionBefore)
	assert.Equal(t, 0, tablesExist())
	assert.Empty(t, indexes())
	assert.Equal(t, 1, stationKept())

	// 4. up again: the tables are back, empty, and work
	migrateTo(t, migrationConnString, versionAfter)
	assert.Equal(t, 2, tablesExist())
	assert.Equal(t, wantIndexes, indexes())
	assert.Equal(t, [2]int{0, 0}, fileRowCounts(t, pool))
	fill()
	assert.Equal(t, 1, stationKept())

	// the migration can run on a database that has the tables already (IF NOT EXISTS),
	// and the down migration on one that has them no more
	up, err := os.ReadFile("migrations/000060_create_files.up.sql")
	require.NoError(t, err)
	_, err = pool.Exec(ctx, string(up))
	require.NoError(t, err)
	assert.Equal(t, [2]int{1, 1}, fileRowCounts(t, pool))
	down, err := os.ReadFile("migrations/000060_create_files.down.sql")
	require.NoError(t, err)
	for range 2 {
		_, err = pool.Exec(ctx, string(down))
		require.NoError(t, err)
	}
	assert.Equal(t, 0, tablesExist())
}
