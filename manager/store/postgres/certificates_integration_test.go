// SPDX-License-Identifier: Apache-2.0

//go:build integration

package postgres_test

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/pem"
	"math/big"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// testCertificate returns a certificate as PEM and the hash that the API and the gateway
// ask for it with: the base64url encoded SHA-256 hash of its DER bytes.
func testCertificate(t *testing.T) (pemCertificate, hash string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	template := &x509.Certificate{SerialNumber: big.NewInt(1)}
	der, err := x509.CreateCertificate(rand.Reader, template, template, key.Public(), key)
	require.NoError(t, err)
	sum := sha256.Sum256(der)
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})), base64.RawURLEncoding.EncodeToString(sum[:])
}

func TestCertificate_SetLookupAndDeleteForOrgs(t *testing.T) {
	defer truncateAll(t)
	ctx := context.Background()

	pem, hash := testCertificate(t)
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

func TestCertificate_SetWithoutACertificate(t *testing.T) {
	defer truncateAll(t)

	require.Error(t, testStore.SetCertificate(context.Background(), testOrgA, "not a certificate"))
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

// Migration 000081 keys the certificates by the hash that they are looked up with. What is
// not a certificate keeps its hash, and of two rows of an org with one certificate one stays.
func TestMigration_CertificateHashOfDER(t *testing.T) {
	ctx := context.Background()
	migrationConnString, pool := migrationTestDatabase(t, "maeve_migration_000081")
	hashes := func() map[string]string {
		t.Helper()
		rows, err := pool.Query(ctx, `SELECT org_id::text || ' ' || certificate_hash, certificate_data FROM certificates`)
		require.NoError(t, err)
		defer rows.Close()
		result := map[string]string{}
		for rows.Next() {
			var key, data string
			require.NoError(t, rows.Scan(&key, &data))
			result[key] = data
		}
		require.NoError(t, rows.Err())
		return result
	}
	textHash := func(s string) string {
		sum := sha256.Sum256([]byte(s))
		return hex.EncodeToString(sum[:])
	}
	one, oneHash := testCertificate(t)
	two, twoHash := testCertificate(t)
	twoCRLF := strings.ReplaceAll(two, "\n", "\r\n")
	twoWithChain := two + one
	broken := "-----BEGIN CERTIFICATE-----\n!!\n-----END CERTIFICATE-----"

	migrateTo(t, migrationConnString, 80)
	for _, c := range []struct{ orgId, data string }{
		{testOrgA, one}, {testOrgB, one}, {testOrgA, twoCRLF}, {testOrgA, two}, {testOrgB, twoWithChain},
		{testOrgA, broken}, {testOrgA, "none"},
	} {
		_, err := pool.Exec(ctx, `INSERT INTO certificates (certificate_hash, certificate_type, certificate_data, org_id) VALUES ($1, 'PEM', $2, $3)`,
			textHash(c.data), c.data, c.orgId)
		require.NoError(t, err)
	}

	migrateTo(t, migrationConnString, 81)
	got := hashes()
	assert.Len(t, got, 6)
	assert.Equal(t, one, got[testOrgA+" "+oneHash])
	assert.Equal(t, one, got[testOrgB+" "+oneHash])
	assert.Contains(t, []string{two, twoCRLF}, got[testOrgA+" "+twoHash])
	assert.Equal(t, twoWithChain, got[testOrgB+" "+twoHash])
	assert.Equal(t, broken, got[testOrgA+" "+textHash(broken)])
	assert.Equal(t, "none", got[testOrgA+" "+textHash("none")])

	migrateTo(t, migrationConnString, 80)
	down := hashes()
	assert.Len(t, down, 6)
	for key, data := range down {
		assert.True(t, strings.HasSuffix(key, " "+textHash(data)), key)
	}
	migrateTo(t, migrationConnString, 81)
	assert.Equal(t, got, hashes())
}

// Migration 000082 leaves the newest of the rows of a charge station with one certificate.
func TestMigration_StationCertificateUnique(t *testing.T) {
	ctx := context.Background()
	migrationConnString, pool := migrationTestDatabase(t, "maeve_migration_000082")

	migrateTo(t, migrationConnString, 81)
	_, err := pool.Exec(ctx, `INSERT INTO charge_stations (charge_station_id, security_profile, base64_sha256_password, invalid_username_allowed, org_id)
		VALUES ('cs1', 0, '', false, $1), ('cs2', 0, '', false, $1)`, testOrgA)
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `INSERT INTO charge_station_certificates (charge_station_id, certificate_id, certificate_type, certificate, certificate_installation_status, send_after)
		VALUES ('cs1', 'a', 'V2G', 'old', 'Pending', NOW()), ('cs1', 'a', 'V2G', 'new', 'Pending', NOW()),
		       ('cs1', 'b', 'V2G', 'b', 'Pending', NOW()), ('cs2', 'a', 'V2G', 'other', 'Pending', NOW())`)
	require.NoError(t, err)

	migrateTo(t, migrationConnString, 82)
	var got string
	require.NoError(t, pool.QueryRow(ctx, `SELECT string_agg(certificate, ' ' ORDER BY id) FROM charge_station_certificates`).Scan(&got))
	assert.Equal(t, "new b other", got)

	migrateTo(t, migrationConnString, 81)
	migrateTo(t, migrationConnString, 82)
}
