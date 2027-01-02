// SPDX-License-Identifier: Apache-2.0

//go:build integration

package postgres_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCertificate_SetLookupAndDeleteForOrgs(t *testing.T) {
	defer truncateAll(t)
	ctx := context.Background()

	pem := "-----BEGIN CERTIFICATE-----\nTESTDATA\n-----END CERTIFICATE-----"
	sum := sha256.Sum256([]byte(pem))
	hash := hex.EncodeToString(sum[:])
	lookup := func(orgIds ...string) string {
		t.Helper()
		got, err := testStore.LookupCertificateForOrgs(ctx, orgIds, hash)
		require.NoError(t, err)
		return got
	}

	require.NoError(t, testStore.SetCertificate(ctx, testOrgA, pem))
	require.NoError(t, testStore.SetCertificate(ctx, testOrgA, pem), "again")
	assert.Equal(t, pem, lookup(testOrgA))
	assert.Equal(t, pem, lookup(testOrgB, testOrgA))
	assert.Empty(t, lookup(testOrgB))
	assert.Empty(t, lookup())

	// an org deletes its own only, also of a certificate that both have
	require.NoError(t, testStore.DeleteCertificate(ctx, []string{testOrgB}, hash))
	assert.Equal(t, pem, lookup(testOrgA))
	require.NoError(t, testStore.SetCertificate(ctx, testOrgB, pem))
	require.NoError(t, testStore.DeleteCertificate(ctx, []string{testOrgB}, hash))
	assert.Empty(t, lookup(testOrgB))
	assert.Equal(t, pem, lookup(testOrgA))
	require.NoError(t, testStore.DeleteCertificate(ctx, nil, hash))

	got, err := testStore.LookupCertificate(ctx, hash)
	require.NoError(t, err)
	assert.Equal(t, pem, got, "whatever org has it")

	require.NoError(t, testStore.DeleteCertificate(ctx, []string{testOrgA}, hash))
	got, err = testStore.LookupCertificate(ctx, hash)
	require.NoError(t, err)
	assert.Empty(t, got)
}

func TestCertificate_LookupNotFound(t *testing.T) {
	defer truncateAll(t)
	ctx := context.Background()

	got, err := testStore.LookupCertificate(ctx, "nonexistent-hash")
	require.NoError(t, err)
	assert.Empty(t, got)
}

// Migration 000080 gives the certificates an org. Those from before belong to the legacy
// org, and going down leaves one row of a certificate that several orgs have.
func TestMigration_CertificatesPerOrg(t *testing.T) {
	ctx := context.Background()
	migrationConnString, pool := migrationTestDatabase(t, "maeve_migration_000080")
	exec := func(sql string, args ...any) {
		t.Helper()
		_, err := pool.Exec(ctx, sql, args...)
		require.NoError(t, err)
	}

	migrateTo(t, migrationConnString, 79)
	exec(`INSERT INTO certificates (certificate_hash, certificate_type, certificate_data) VALUES ('h1', 'PEM', 'one')`)

	migrateTo(t, migrationConnString, 80)
	var orgId string
	require.NoError(t, pool.QueryRow(ctx, `SELECT org_id::text FROM certificates WHERE certificate_hash = 'h1'`).Scan(&orgId))
	assert.Equal(t, "00000000-0000-0000-0000-000000000000", orgId)
	exec(`INSERT INTO certificates (certificate_hash, certificate_type, certificate_data, org_id) VALUES ('h1', 'PEM', 'one', $1)`, testOrgA)

	migrateTo(t, migrationConnString, 79)
	var count int
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM certificates WHERE certificate_hash = 'h1'`).Scan(&count))
	assert.Equal(t, 1, count)
	migrateTo(t, migrationConnString, 80)
}
