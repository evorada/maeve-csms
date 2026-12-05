// SPDX-License-Identifier: Apache-2.0

//go:build integration

package postgres_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thoughtworks/maeve-csms/manager/pki/pkitest"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/store/postgres"
	"github.com/thoughtworks/maeve-csms/manager/store/storetest"
)

func TestTrustStore(t *testing.T) {
	storetest.TestTrustStore(t, emptyTestStore)
}

var trustTestDay = time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)

// trustTestTimeout is how long a test waits for what must happen.
const trustTestTimeout = 60 * time.Second

// trustTestPKI is the upper part of a station PKI of a test: the root and an issuing CA
// that a store holds.
type trustTestPKI struct {
	root    *pkitest.Certificate
	issuing *pkitest.Certificate
	ca      *store.PlatformIssuingCA
}

// newTrustTestIssuingCA returns the record of a new issuing CA below the root, which is
// not stored yet.
func newTrustTestIssuingCA(t *testing.T, root *pkitest.Certificate, name string) (*pkitest.Certificate, *store.PlatformIssuingCA) {
	t.Helper()
	cert := root.NewCA(t, name)
	return cert, &store.PlatformIssuingCA{
		CertificatePem:     cert.Pem,
		RootCertificatePem: root.Pem,
		KeyRef:             "vault-transit://transit/station-issuing-" + name + "?version=1",
	}
}

func newTrustTestPKI(t *testing.T, s store.Engine) *trustTestPKI {
	t.Helper()
	root := pkitest.NewRoot(t, "Station Root")
	issuing, ca := newTrustTestIssuingCA(t, root, "g1")
	require.NoError(t, s.AddPlatformIssuingCA(context.Background(), ca))
	return &trustTestPKI{root: root, issuing: issuing, ca: ca}
}

// newIntermediate returns the record of a new intermediate of a generation of an org,
// which is not stored yet. The name makes the reference of its key.
func (p *trustTestPKI) newIntermediate(t *testing.T, orgId string, generation int, name string) *store.TrustAnchor {
	t.Helper()
	cert := p.issuing.NewCA(t, "Tenant CA "+name)
	keyRef := "vault-transit://transit/tenant-" + name + "?version=1"
	issuingCAId := p.ca.Id
	return &store.TrustAnchor{
		OrgId:          orgId,
		Kind:           store.TrustAnchorPlatformIntermediate,
		CertificatePem: cert.Pem,
		KeyRef:         &keyRef,
		IssuingCAId:    &issuingCAId,
		Generation:     generation,
	}
}

func (p *trustTestPKI) addIntermediate(t *testing.T, s store.Engine, orgId string, generation int, name string) *store.TrustAnchor {
	t.Helper()
	anchor := p.newIntermediate(t, orgId, generation, name)
	require.NoError(t, s.AddTrustAnchor(context.Background(), anchor))
	return anchor
}

func trustTestUploadedAnchor(t *testing.T, orgId, name string) *store.TrustAnchor {
	t.Helper()
	return &store.TrustAnchor{OrgId: orgId, Kind: store.TrustAnchorUploaded, Label: name, CertificatePem: pkitest.NewRoot(t, name).Pem}
}

func trustTestCertificate(issuer *store.TrustAnchor, serialNumber string) *store.IssuedCertificate {
	return &store.IssuedCertificate{
		OrgId:                   issuer.OrgId,
		SerialNumber:            serialNumber,
		IssuerFingerprintSHA256: issuer.FingerprintSHA256,
		StationKey:              "k7f2.CS001",
		FingerprintSHA256:       strings.Repeat("ab", 32),
		NotBefore:               trustTestDay,
		NotAfter:                trustTestDay.AddDate(1, 0, 0),
	}
}

// trustRowCounts returns how many issuing CAs, trust anchors and issued certificates the
// tables of a database hold.
func trustRowCounts(t *testing.T, pool *pgxpool.Pool) [3]int {
	t.Helper()
	var counts [3]int
	require.NoError(t, pool.QueryRow(context.Background(), `SELECT
		(SELECT count(*) FROM platform_issuing_cas),
		(SELECT count(*) FROM tenant_trust_anchors),
		(SELECT count(*) FROM issued_station_certificates)`).Scan(&counts[0], &counts[1], &counts[2]))
	return counts
}

// advisoryLocks returns how many advisory locks the sessions of the database of the tests
// hold, and how many they wait for; ok is false when the question failed.
func advisoryLocks() (held, waiting int, ok bool) {
	err := testPool.QueryRow(context.Background(), `SELECT
			count(*) FILTER (WHERE granted), count(*) FILTER (WHERE NOT granted)
		FROM pg_locks
		WHERE locktype = 'advisory' AND database = (SELECT oid FROM pg_database WHERE datname = current_database())`).
		Scan(&held, &waiting)
	return held, waiting, err == nil
}

// requireAdvisoryLocks fails the test unless, within a moment, the sessions of the
// database hold and wait for that many advisory locks.
func requireAdvisoryLocks(t *testing.T, wantHeld, wantWaiting int) {
	t.Helper()
	held, waiting := -1, -1
	assert.Eventually(t, func() bool {
		var ok bool
		held, waiting, ok = advisoryLocks()
		return ok && held == wantHeld && waiting == wantWaiting
	}, 10*time.Second, 20*time.Millisecond)
	require.Equal(t, [2]int{wantHeld, wantWaiting}, [2]int{held, waiting}, "advisory locks held and waited for")
}

// requireNoAdvisoryLock fails the test when a session still holds or waits for an
// advisory lock a moment after the work that took it ended.
func requireNoAdvisoryLock(t *testing.T) {
	t.Helper()
	requireAdvisoryLocks(t, 0, 0)
}

// requireConstraint requires that err is the error of PostgreSQL for a row that breaks the
// constraint.
func requireConstraint(t *testing.T, err error, constraint, what string) {
	t.Helper()
	var pgErr *pgconn.PgError
	require.ErrorAs(t, err, &pgErr, what)
	assert.Equal(t, constraint, pgErr.ConstraintName, what)
}

// The CHECKs, the unique indexes and the foreign keys of the tables refuse what the store
// never writes, whoever writes it.
func TestTrustTablesRefuseWhatTheStoreNeverWrites(t *testing.T) {
	ctx := context.Background()
	s := emptyTestStore(t)
	p := newTrustTestPKI(t, s)
	intermediate := p.addIntermediate(t, s, testOrgA, 1, "a-g1")
	require.NoError(t, s.SetSigningIntermediate(ctx, testOrgA, intermediate.Id))
	require.NoError(t, s.SetActivePlatformIssuingCA(ctx, p.ca.Id))
	require.NoError(t, s.RecordIssuedCertificate(ctx, trustTestCertificate(intermediate, "1a")))
	before := trustRowCounts(t, testPool)

	fingerprint := func(digit string) string { return strings.Repeat(digit, 64) }
	caId := "'" + p.ca.Id + "'"

	anchors := `INSERT INTO tenant_trust_anchors
		(id, org_id, kind, certificate_pem, fingerprint_sha256, subject, not_before, not_after,
		 key_ref, issuing_ca_id, chain_pem, generation, signing, revoked_at, revocation_reason)
		VALUES (gen_random_uuid(), '` + testOrgA + `', `
	for name, tc := range map[string]struct{ values, constraint string }{
		"an uploaded anchor with a key reference": {
			`'uploaded', 'pem', '` + fingerprint("1") + `', 'CN=x', '2026-01-01', '2027-01-01', 'vault-transit://transit/x', NULL, '', 0, false, NULL, NULL`,
			"tenant_trust_anchors_intermediate_check"},
		"an uploaded anchor with an issuing CA": {
			`'uploaded', 'pem', '` + fingerprint("1") + `', 'CN=x', '2026-01-01', '2027-01-01', NULL, ` + caId + `, '', 0, false, NULL, NULL`,
			"tenant_trust_anchors_intermediate_check"},
		"an uploaded anchor with a generation": {
			`'uploaded', 'pem', '` + fingerprint("1") + `', 'CN=x', '2026-01-01', '2027-01-01', NULL, NULL, '', 1, false, NULL, NULL`,
			"tenant_trust_anchors_intermediate_check"},
		"an uploaded anchor with a chain": {
			`'uploaded', 'pem', '` + fingerprint("1") + `', 'CN=x', '2026-01-01', '2027-01-01', NULL, NULL, 'pem', 0, false, NULL, NULL`,
			"tenant_trust_anchors_intermediate_check"},
		"an intermediate without an issuing CA": {
			`'platform_intermediate', 'pem', '` + fingerprint("1") + `', 'CN=x', '2026-01-01', '2027-01-01', 'vault-transit://transit/x', NULL, '', 2, false, NULL, NULL`,
			"tenant_trust_anchors_intermediate_check"},
		"an intermediate without a key reference": {
			`'platform_intermediate', 'pem', '` + fingerprint("1") + `', 'CN=x', '2026-01-01', '2027-01-01', NULL, ` + caId + `, '', 2, false, NULL, NULL`,
			"tenant_trust_anchors_intermediate_check"},
		"an intermediate with an empty key reference": {
			`'platform_intermediate', 'pem', '` + fingerprint("1") + `', 'CN=x', '2026-01-01', '2027-01-01', '', ` + caId + `, '', 2, false, NULL, NULL`,
			"tenant_trust_anchors_intermediate_check"},
		"an intermediate without a generation": {
			`'platform_intermediate', 'pem', '` + fingerprint("1") + `', 'CN=x', '2026-01-01', '2027-01-01', 'vault-transit://transit/x', ` + caId + `, '', 0, false, NULL, NULL`,
			"tenant_trust_anchors_intermediate_check"},
		"an intermediate of an issuing CA that is none": {
			`'platform_intermediate', 'pem', '` + fingerprint("1") + `', 'CN=x', '2026-01-01', '2027-01-01', 'vault-transit://transit/x', gen_random_uuid(), '', 2, false, NULL, NULL`,
			"tenant_trust_anchors_issuing_ca_fkey"},
		"a revoked anchor that signs": {
			`'platform_intermediate', 'pem', '` + fingerprint("1") + `', 'CN=x', '2026-01-01', '2027-01-01', 'vault-transit://transit/x', ` + caId + `, '', 2, true, '2026-06-01', NULL`,
			"tenant_trust_anchors_signing_check"},
		"an uploaded anchor that signs": {
			`'uploaded', 'pem', '` + fingerprint("1") + `', 'CN=x', '2026-01-01', '2027-01-01', NULL, NULL, '', 0, true, NULL, NULL`,
			"tenant_trust_anchors_signing_check"},
		"a second intermediate of the org that signs": {
			`'platform_intermediate', 'pem', '` + fingerprint("1") + `', 'CN=x', '2026-01-01', '2027-01-01', 'vault-transit://transit/x', ` + caId + `, '', 2, true, NULL, NULL`,
			"idx_tenant_trust_anchors_signing"},
		"a second intermediate of a generation": {
			`'platform_intermediate', 'pem', '` + fingerprint("1") + `', 'CN=x', '2026-01-01', '2027-01-01', 'vault-transit://transit/x', ` + caId + `, '', 1, false, NULL, NULL`,
			"idx_tenant_trust_anchors_generation"},
		// refused by the kind check too; PostgreSQL names the first check that fails, in
		// the order of their names
		"a kind that is none": {
			`'root', 'pem', '` + fingerprint("1") + `', 'CN=x', '2026-01-01', '2027-01-01', NULL, NULL, '', 0, false, NULL, NULL`,
			"tenant_trust_anchors_intermediate_check"},
		"a fingerprint in capitals": {
			`'uploaded', 'pem', '` + fingerprint("A") + `', 'CN=x', '2026-01-01', '2027-01-01', NULL, NULL, '', 0, false, NULL, NULL`,
			"tenant_trust_anchors_fingerprint_check"},
		"a fingerprint that is too short": {
			`'uploaded', 'pem', 'abc', 'CN=x', '2026-01-01', '2027-01-01', NULL, NULL, '', 0, false, NULL, NULL`,
			"tenant_trust_anchors_fingerprint_check"},
		"a validity that ends before it starts": {
			`'uploaded', 'pem', '` + fingerprint("1") + `', 'CN=x', '2027-01-01', '2026-01-01', NULL, NULL, '', 0, false, NULL, NULL`,
			"tenant_trust_anchors_validity_check"},
		"a reason of a revocation without a revocation": {
			`'uploaded', 'pem', '` + fingerprint("1") + `', 'CN=x', '2026-01-01', '2027-01-01', NULL, NULL, '', 0, false, NULL, 'compromised'`,
			"tenant_trust_anchors_revocation_check"},
		"a certificate that the org has": {
			`'uploaded', 'pem', '` + intermediate.FingerprintSHA256 + `', 'CN=x', '2026-01-01', '2027-01-01', NULL, NULL, '', 0, false, NULL, NULL`,
			"tenant_trust_anchors_org_fingerprint_unique"},
	} {
		_, err := testPool.Exec(ctx, anchors+tc.values+`)`)
		requireConstraint(t, err, tc.constraint, name)
	}
	// the certificate and the key of an intermediate are of one org
	otherOrgAnchors := strings.Replace(anchors, testOrgA, testOrgB, 1)
	_, err := testPool.Exec(ctx, otherOrgAnchors+`'platform_intermediate', 'pem', '`+intermediate.FingerprintSHA256+`', 'CN=x', '2026-01-01', '2027-01-01', 'vault-transit://transit/x', `+caId+`, '', 1, false, NULL, NULL)`)
	requireConstraint(t, err, "idx_tenant_trust_anchors_intermediate_fingerprint", "the certificate of an intermediate of another org")
	_, err = testPool.Exec(ctx, otherOrgAnchors+`'platform_intermediate', 'pem', '`+fingerprint("1")+`', 'CN=x', '2026-01-01', '2027-01-01', '`+*intermediate.KeyRef+`', `+caId+`, '', 1, false, NULL, NULL)`)
	requireConstraint(t, err, "idx_tenant_trust_anchors_intermediate_key_ref", "the key of an intermediate of another org")

	cas := `INSERT INTO platform_issuing_cas
		(id, certificate_pem, root_certificate_pem, fingerprint_sha256, subject, not_before, not_after, key_ref, active, revoked_at)
		VALUES (gen_random_uuid(), 'pem', 'pem', `
	for name, tc := range map[string]struct{ values, constraint string }{
		"a revoked issuing CA that is active": {
			`'` + fingerprint("2") + `', 'CN=x', '2026-01-01', '2027-01-01', 'vault-transit://transit/y', true, '2026-06-01'`,
			"platform_issuing_cas_active_check"},
		"a second active issuing CA": {
			`'` + fingerprint("2") + `', 'CN=x', '2026-01-01', '2027-01-01', 'vault-transit://transit/y', true, NULL`,
			"idx_platform_issuing_cas_active"},
		"an issuing CA without a key reference": {
			`'` + fingerprint("2") + `', 'CN=x', '2026-01-01', '2027-01-01', '', false, NULL`,
			"platform_issuing_cas_key_ref_check"},
		"a fingerprint that is none": {
			`'` + fingerprint("g") + `', 'CN=x', '2026-01-01', '2027-01-01', 'vault-transit://transit/y', false, NULL`,
			"platform_issuing_cas_fingerprint_check"},
		"a validity that ends before it starts": {
			`'` + fingerprint("2") + `', 'CN=x', '2027-01-01', '2026-01-01', 'vault-transit://transit/y', false, NULL`,
			"platform_issuing_cas_validity_check"},
		"a certificate that is an issuing CA": {
			`'` + p.ca.FingerprintSHA256 + `', 'CN=x', '2026-01-01', '2027-01-01', 'vault-transit://transit/y', false, NULL`,
			"platform_issuing_cas_fingerprint_unique"},
	} {
		_, err := testPool.Exec(ctx, cas+tc.values+`)`)
		requireConstraint(t, err, tc.constraint, name)
	}

	certificates := `INSERT INTO issued_station_certificates
		(org_id, serial_number, issuer_fingerprint_sha256, station_key, fingerprint_sha256, not_before, not_after, revoked_at, revocation_reason, revoked_by)
		VALUES ('` + testOrgA + `', `
	issuer := "'" + intermediate.FingerprintSHA256 + "'"
	for name, tc := range map[string]struct{ values, constraint string }{
		"a serial number in capitals": {
			`'2B', ` + issuer + `, 'cs001', '` + fingerprint("3") + `', '2026-01-01', '2027-01-01', NULL, NULL, NULL`,
			"issued_station_certificates_serial_check"},
		"a serial number with a leading zero": {
			`'02b', ` + issuer + `, 'cs001', '` + fingerprint("3") + `', '2026-01-01', '2027-01-01', NULL, NULL, NULL`,
			"issued_station_certificates_serial_check"},
		"no serial number": {
			`'', ` + issuer + `, 'cs001', '` + fingerprint("3") + `', '2026-01-01', '2027-01-01', NULL, NULL, NULL`,
			"issued_station_certificates_serial_check"},
		"a serial number of 21 octets": {
			`'` + strings.Repeat("f", 41) + `', ` + issuer + `, 'cs001', '` + fingerprint("3") + `', '2026-01-01', '2027-01-01', NULL, NULL, NULL`,
			"issued_station_certificates_serial_check"},
		"a serial number that the org has": {
			`'1a', ` + issuer + `, 'cs002', '` + fingerprint("3") + `', '2026-01-01', '2027-01-01', NULL, NULL, NULL`,
			"issued_station_certificates_pkey"},
		"an issuer that is no anchor of the org": {
			`'2b', '` + fingerprint("4") + `', 'cs001', '` + fingerprint("3") + `', '2026-01-01', '2027-01-01', NULL, NULL, NULL`,
			"issued_station_certificates_issuer_fkey"},
		"a fingerprint in capitals": {
			`'2b', ` + issuer + `, 'cs001', '` + fingerprint("B") + `', '2026-01-01', '2027-01-01', NULL, NULL, NULL`,
			"issued_station_certificates_fingerprint_check"},
		"no station": {
			`'2b', ` + issuer + `, '', '` + fingerprint("3") + `', '2026-01-01', '2027-01-01', NULL, NULL, NULL`,
			"issued_station_certificates_station_check"},
		"a validity that ends before it starts": {
			`'2b', ` + issuer + `, 'cs001', '` + fingerprint("3") + `', '2027-01-01', '2026-01-01', NULL, NULL, NULL`,
			"issued_station_certificates_validity_check"},
		"a reason of a revocation without a revocation": {
			`'2b', ` + issuer + `, 'cs001', '` + fingerprint("3") + `', '2026-01-01', '2027-01-01', NULL, 'stolen', NULL`,
			"issued_station_certificates_revocation_check"},
		"someone who revoked without a revocation": {
			`'2b', ` + issuer + `, 'cs001', '` + fingerprint("3") + `', '2026-01-01', '2027-01-01', NULL, NULL, 'user:42'`,
			"issued_station_certificates_revocation_check"},
	} {
		_, err := testPool.Exec(ctx, certificates+tc.values+`)`)
		requireConstraint(t, err, tc.constraint, name)
	}
	// the issuer of a certificate of another org is no issuer of this one
	_, err = testPool.Exec(ctx, strings.Replace(certificates, testOrgA, testOrgB, 1)+
		`'2b', `+issuer+`, 'cs001', '`+fingerprint("3")+`', '2026-01-01', '2027-01-01', NULL, NULL, NULL)`)
	requireConstraint(t, err, "issued_station_certificates_issuer_fkey", "the intermediate of another org as the issuer")

	// what other rows name stays
	_, err = testPool.Exec(ctx, `DELETE FROM tenant_trust_anchors WHERE id = $1`, intermediate.Id)
	requireConstraint(t, err, "issued_station_certificates_issuer_fkey", "an intermediate that issued certificates")
	_, err = testPool.Exec(ctx, `DELETE FROM platform_issuing_cas WHERE id = $1`, p.ca.Id)
	requireConstraint(t, err, "tenant_trust_anchors_issuing_ca_fkey", "an issuing CA with intermediates")
	_, err = testPool.Exec(ctx, `UPDATE tenant_trust_anchors SET revoked_at = NOW() WHERE id = $1`, intermediate.Id)
	requireConstraint(t, err, "tenant_trust_anchors_signing_check", "a revocation that leaves the anchor signing")
	_, err = testPool.Exec(ctx, `UPDATE platform_issuing_cas SET revoked_at = NOW() WHERE id = $1`, p.ca.Id)
	requireConstraint(t, err, "platform_issuing_cas_active_check", "a revocation that leaves the issuing CA active")

	assert.Equal(t, before, trustRowCounts(t, testPool))
}

// The key reference is the only thing of a key that the tables hold, and no column holds
// more than the store was given as a reference.
func TestTrustTablesHoldKeyReferencesOnly(t *testing.T) {
	ctx := context.Background()
	s := emptyTestStore(t)
	p := newTrustTestPKI(t, s)
	p.addIntermediate(t, s, testOrgA, 1, "a-g1")

	for _, table := range []string{"platform_issuing_cas", "tenant_trust_anchors", "issued_station_certificates"} {
		rows, err := testPool.Query(ctx, `SELECT column_name::text FROM information_schema.columns WHERE table_schema = 'public' AND table_name = $1::text`, table)
		require.NoError(t, err)
		columns, err := pgx.CollectRows(rows, pgx.RowTo[string])
		require.NoError(t, err)
		require.NotEmpty(t, columns, table)
		for _, column := range columns {
			assert.NotContains(t, column, "private", "%s.%s", table, column)
			assert.NotContains(t, column, "secret", "%s.%s", table, column)
		}
	}

	var held int
	require.NoError(t, testPool.QueryRow(ctx, `SELECT
		(SELECT count(*) FROM platform_issuing_cas WHERE certificate_pem LIKE '%PRIVATE KEY%' OR root_certificate_pem LIKE '%PRIVATE KEY%' OR key_ref LIKE '%PRIVATE KEY%')
		+ (SELECT count(*) FROM tenant_trust_anchors WHERE certificate_pem LIKE '%PRIVATE KEY%' OR chain_pem LIKE '%PRIVATE KEY%' OR key_ref LIKE '%PRIVATE KEY%')`).Scan(&held))
	assert.Zero(t, held)
	rows, err := testPool.Query(ctx, `SELECT key_ref FROM platform_issuing_cas UNION ALL SELECT key_ref FROM tenant_trust_anchors`)
	require.NoError(t, err)
	refs, err := pgx.CollectRows(rows, pgx.RowTo[string])
	require.NoError(t, err)
	assert.ElementsMatch(t, []string{
		"vault-transit://transit/station-issuing-g1?version=1",
		"vault-transit://transit/tenant-a-g1?version=1",
	}, refs)
}

// What the trust store writes joins the transaction that its context carries: it is read
// in it, and committed or rolled back with it.
func TestTrustStoreJoinsTheTransaction(t *testing.T) {
	ctx := context.Background()
	s := emptyTestStore(t)
	root := pkitest.NewRoot(t, "Station Root")
	issuing, ca := newTrustTestIssuingCA(t, root, "g1")
	p := &trustTestPKI{root: root, issuing: issuing, ca: ca}

	write := func(ctx context.Context) error {
		if err := s.AddPlatformIssuingCA(ctx, ca); err != nil {
			return err
		}
		if err := s.SetActivePlatformIssuingCA(ctx, ca.Id); err != nil {
			return err
		}
		intermediate := p.newIntermediate(t, testOrgA, 1, "a-g1")
		if err := s.AddTrustAnchor(ctx, intermediate); err != nil {
			return err
		}
		if err := s.SetSigningIntermediate(ctx, testOrgA, intermediate.Id); err != nil {
			return err
		}
		if err := s.AddTrustAnchor(ctx, trustTestUploadedAnchor(t, testOrgA, "Site CA")); err != nil {
			return err
		}
		if err := s.RecordIssuedCertificate(ctx, trustTestCertificate(intermediate, "1a")); err != nil {
			return err
		}
		if _, err := s.RevokeIssuedCertificate(ctx, testOrgA, "1a", "stolen", "user:42", trustTestDay); err != nil {
			return err
		}

		// the transaction reads what it wrote
		signing, err := s.GetSigningIntermediate(ctx, testOrgA)
		require.NoError(t, err)
		require.NotNil(t, signing)
		assert.Equal(t, intermediate.Id, signing.Id)
		revoked, err := s.ListRevokedCertificates(ctx, testOrgA, trustTestDay)
		require.NoError(t, err)
		assert.Len(t, revoked, 1)
		// outside of it nothing is there yet
		assert.Equal(t, [3]int{0, 0, 0}, trustRowCounts(t, testPool))
		return nil
	}

	err := testStore.RunInTx(ctx, func(ctx context.Context) error {
		if err := write(ctx); err != nil {
			return err
		}
		return errStopTx
	})
	require.ErrorIs(t, err, errStopTx)
	assert.Equal(t, [3]int{0, 0, 0}, trustRowCounts(t, testPool))
	requireNoOpenTransaction(t)

	// again, with an id of its own
	ca.Id = ""
	require.NoError(t, testStore.RunInTx(ctx, write))
	assert.Equal(t, [3]int{1, 2, 1}, trustRowCounts(t, testPool))
	requireNoOpenTransaction(t)
}

// A call that the trust store refuses leaves the transaction of the caller usable: what
// came before it and what comes after it is committed.
func TestTrustStoreRefusalsLeaveTheTransactionUsable(t *testing.T) {
	ctx := context.Background()
	s := emptyTestStore(t)
	p := newTrustTestPKI(t, s)
	intermediate := p.addIntermediate(t, s, testOrgA, 1, "a-g1")
	uploaded := trustTestUploadedAnchor(t, testOrgA, "Site CA")
	require.NoError(t, s.AddTrustAnchor(ctx, uploaded))
	require.NoError(t, s.RecordIssuedCertificate(ctx, trustTestCertificate(intermediate, "1a")))

	require.NoError(t, testStore.RunInTx(ctx, func(ctx context.Context) error {
		require.NoError(t, s.AddTrustAnchor(ctx, trustTestUploadedAnchor(t, testOrgA, "Before")))

		// a certificate, a generation, a key and an issuing CA that exist
		again := &store.TrustAnchor{OrgId: testOrgA, Kind: store.TrustAnchorUploaded, CertificatePem: uploaded.CertificatePem}
		require.ErrorIs(t, s.AddTrustAnchor(ctx, again), store.ErrAlreadyExists)
		require.ErrorIs(t, s.AddTrustAnchor(ctx, p.newIntermediate(t, testOrgA, 1, "a-g1-again")), store.ErrAlreadyExists)
		require.ErrorIs(t, s.AddTrustAnchor(ctx, p.newIntermediate(t, testOrgB, 1, "a-g1")), store.ErrAlreadyExists)
		_, sameCA := newTrustTestIssuingCA(t, p.root, "again")
		sameCA.CertificatePem = p.ca.CertificatePem
		require.ErrorIs(t, s.AddPlatformIssuingCA(ctx, sameCA), store.ErrAlreadyExists)
		// an issuing CA that is none, an anchor that cannot sign, one that is not deleted
		unknown := p.newIntermediate(t, testOrgA, 2, "a-g2")
		unknownCA := uuid.NewString()
		unknown.IssuingCAId = &unknownCA
		require.ErrorIs(t, s.AddTrustAnchor(ctx, unknown), store.ErrNotFound)
		require.ErrorIs(t, s.SetSigningIntermediate(ctx, testOrgA, uploaded.Id), store.ErrInvalidState)
		require.ErrorIs(t, s.SetSigningIntermediate(ctx, testOrgA, uuid.NewString()), store.ErrNotFound)
		require.ErrorIs(t, s.SetActivePlatformIssuingCA(ctx, uuid.NewString()), store.ErrNotFound)
		require.ErrorIs(t, s.DeleteTrustAnchor(ctx, testOrgA, intermediate.Id), store.ErrInvalidState)
		// a serial number that exists, an issuer that is none
		require.ErrorIs(t, s.RecordIssuedCertificate(ctx, trustTestCertificate(intermediate, "1a")), store.ErrAlreadyExists)
		require.ErrorIs(t, s.RecordIssuedCertificate(ctx, trustTestCertificate(uploaded, "2b")), store.ErrInvalidState)
		_, err := s.RevokeIssuedCertificate(ctx, testOrgA, "3c", "stolen", "user:42", trustTestDay)
		require.ErrorIs(t, err, store.ErrNotFound)

		require.NoError(t, s.AddTrustAnchor(ctx, trustTestUploadedAnchor(t, testOrgA, "After")))
		return nil
	}))

	anchors, err := s.ListTrustAnchors(ctx, testOrgA)
	require.NoError(t, err)
	labels := make([]string, len(anchors))
	for i, anchor := range anchors {
		labels[i] = anchor.Label
	}
	assert.ElementsMatch(t, []string{"", "Site CA", "Before", "After"}, labels)
	assert.Equal(t, [3]int{1, 4, 1}, trustRowCounts(t, testPool))
	requireNoOpenTransaction(t)
}

// The trust store reads from the primary also when a read replica is configured: here the
// replica is a database that has the tables and no rows, so a read that went to it would
// find nothing.
func TestTrustStoreReadsFromThePrimary(t *testing.T) {
	ctx := context.Background()
	emptyTestStore(t)
	replicaConnString, replicaPool := migrationTestDatabase(t, "maeve_trust_replica")
	migrateUp(t, replicaConnString)
	s, err := postgres.NewStore(ctx, connString, replicaConnString)
	require.NoError(t, err)
	defer s.Close()

	p := newTrustTestPKI(t, s)
	require.NoError(t, s.SetActivePlatformIssuingCA(ctx, p.ca.Id))
	intermediate := p.addIntermediate(t, s, testOrgA, 1, "a-g1")
	require.NoError(t, s.SetSigningIntermediate(ctx, testOrgA, intermediate.Id))
	require.NoError(t, s.RecordIssuedCertificate(ctx, trustTestCertificate(intermediate, "1a")))
	done, err := s.RevokeIssuedCertificate(ctx, testOrgA, "1a", "stolen", "user:42", trustTestDay)
	require.NoError(t, err)
	require.True(t, done)
	assert.Equal(t, [3]int{0, 0, 0}, trustRowCounts(t, replicaPool))

	ca, err := s.GetPlatformIssuingCA(ctx, p.ca.Id)
	require.NoError(t, err)
	assert.NotNil(t, ca)
	ca, err = s.GetActivePlatformIssuingCA(ctx)
	require.NoError(t, err)
	assert.NotNil(t, ca)
	cas, err := s.ListPlatformIssuingCAs(ctx)
	require.NoError(t, err)
	assert.Len(t, cas, 1)

	anchor, err := s.GetTrustAnchor(ctx, testOrgA, intermediate.Id)
	require.NoError(t, err)
	assert.NotNil(t, anchor)
	anchor, err = s.GetSigningIntermediate(ctx, testOrgA)
	require.NoError(t, err)
	assert.NotNil(t, anchor)
	anchors, err := s.ListTrustAnchors(ctx, testOrgA)
	require.NoError(t, err)
	assert.Len(t, anchors, 1)
	anchors, _, err = s.ListTrustAnchorsByIssuingCA(ctx, p.ca.Id, store.PageRequest{})
	require.NoError(t, err)
	assert.Len(t, anchors, 1)
	anchors, _, err = s.ListSigningIntermediatesExpiringBefore(ctx, intermediate.NotAfter.Add(time.Second), store.PageRequest{})
	require.NoError(t, err)
	assert.Len(t, anchors, 1)

	cert, err := s.GetIssuedCertificate(ctx, testOrgA, "1a")
	require.NoError(t, err)
	assert.NotNil(t, cert)
	certs, _, err := s.ListIssuedCertificates(ctx, testOrgA, "", store.PageRequest{})
	require.NoError(t, err)
	assert.Len(t, certs, 1)
	certs, err = s.ListRevokedCertificates(ctx, testOrgA, trustTestDay)
	require.NoError(t, err)
	assert.Len(t, certs, 1)
}

// The lock of the CA of an org is one lock for every instance of the manager: a caller of
// another instance waits for it.
func TestTenantCALockAcrossInstances(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), trustTestTimeout)
	defer cancel()
	emptyTestStore(t)
	other, err := postgres.NewStore(ctx, connString)
	require.NoError(t, err)
	defer other.Close()

	var mu sync.Mutex
	var events []string
	record := func(event string) {
		mu.Lock()
		defer mu.Unlock()
		events = append(events, event)
	}

	held := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	letGo := func() { releaseOnce.Do(func() { close(release) }) }
	defer letGo()
	first := make(chan error, 1)
	go func() {
		first <- testStore.WithTenantCALock(ctx, testOrgA, func(context.Context) error {
			record("first in")
			close(held)
			<-release
			record("first out")
			return nil
		})
	}()
	select {
	case <-held:
	case err := <-first:
		require.Failf(t, "the first instance did not get the lock", "it returned %v", err)
	}

	// the other instance does not get the lock of the org while it is held
	waitCtx, stopWaiting := context.WithTimeout(ctx, 300*time.Millisecond)
	defer stopWaiting()
	err = other.WithTenantCALock(waitCtx, testOrgA, func(context.Context) error {
		record("second in too early")
		return nil
	})
	require.ErrorIs(t, err, context.DeadlineExceeded)
	// and gets the lock of another org at once
	require.NoError(t, other.WithTenantCALock(ctx, testOrgB, func(context.Context) error {
		record("second in for another org")
		return nil
	}))

	second := make(chan error, 1)
	go func() {
		second <- other.WithTenantCALock(ctx, strings.ToUpper(testOrgA), func(context.Context) error {
			record("second in")
			return nil
		})
	}()
	// it waits: one session holds the lock and one waits for it
	requireAdvisoryLocks(t, 1, 1)
	select {
	case err := <-second:
		require.Failf(t, "the second instance did not wait", "it returned %v", err)
	case <-time.After(200 * time.Millisecond):
	}

	letGo()
	require.NoError(t, <-first)
	require.NoError(t, <-second)
	assert.Equal(t, []string{"first in", "second in for another org", "first out", "second in"}, events)
	requireNoAdvisoryLock(t)
}

// The lock is given back on every path, and a connection that could still hold it does
// not go back to the pool: afterwards no session of the database holds or waits for an
// advisory lock, and the next caller gets the lock.
func TestTenantCALockLeavesNoLockBehind(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), trustTestTimeout)
	defer cancel()
	s := emptyTestStore(t)
	free := func(t *testing.T) {
		t.Helper()
		requireNoAdvisoryLock(t)
		// the lock is free, and the pool works
		require.NoError(t, s.WithTenantCALock(ctx, testOrgA, func(ctx context.Context) error {
			_, err := s.ListTrustAnchors(ctx, testOrgA)
			return err
		}))
		requireNoAdvisoryLock(t)
		requireNoOpenTransaction(t)
	}

	t.Run("the lock is held by one session while the function runs", func(t *testing.T) {
		require.NoError(t, s.WithTenantCALock(ctx, testOrgA, func(context.Context) error {
			requireAdvisoryLocks(t, 1, 0)
			return nil
		}))
		free(t)
	})

	t.Run("after an error", func(t *testing.T) {
		require.Error(t, s.WithTenantCALock(ctx, testOrgA, func(context.Context) error { return errors.New("failed") }))
		free(t)
	})

	t.Run("after a panic", func(t *testing.T) {
		require.Panics(t, func() {
			_ = s.WithTenantCALock(ctx, testOrgA, func(context.Context) error { panic("the function panics") })
		})
		free(t)
	})

	t.Run("after the context ended while the function ran", func(t *testing.T) {
		runCtx, stop := context.WithCancel(ctx)
		defer stop()
		err := s.WithTenantCALock(runCtx, testOrgA, func(ctx context.Context) error {
			stop()
			// a store call with the context that ended fails
			_, err := s.ListTrustAnchors(ctx, testOrgA)
			return err
		})
		require.ErrorIs(t, err, context.Canceled)
		free(t)
	})

	t.Run("after a transaction of the function failed", func(t *testing.T) {
		err := s.WithTenantCALock(ctx, testOrgA, func(ctx context.Context) error {
			return s.RunInTx(ctx, func(ctx context.Context) error {
				require.NoError(t, s.AddTrustAnchor(ctx, trustTestUploadedAnchor(t, testOrgA, "Rolled back")))
				return errStopTx
			})
		})
		require.ErrorIs(t, err, errStopTx)
		assert.Equal(t, [3]int{0, 0, 0}, trustRowCounts(t, testPool))
		free(t)
	})

	t.Run("after callers that waited gave up", func(t *testing.T) {
		held := make(chan struct{})
		release := make(chan struct{})
		var releaseOnce sync.Once
		letGo := func() { releaseOnce.Do(func() { close(release) }) }
		defer letGo()
		holder := make(chan error, 1)
		go func() {
			holder <- s.WithTenantCALock(ctx, testOrgA, func(context.Context) error {
				close(held)
				<-release
				return nil
			})
		}()
		select {
		case <-held:
		case err := <-holder:
			require.Failf(t, "the first caller did not get the lock", "it returned %v", err)
		}

		// more callers than a pool has connections give up, one after the other and
		// several at a time
		ran := false
		for range 30 {
			waitCtx, stopWaiting := context.WithTimeout(ctx, 30*time.Millisecond)
			err := s.WithTenantCALock(waitCtx, testOrgA, func(context.Context) error { ran = true; return nil })
			stopWaiting()
			require.ErrorIs(t, err, context.DeadlineExceeded)
		}
		var wg sync.WaitGroup
		errs := make([]error, 12)
		for i := range errs {
			wg.Add(1)
			go func() {
				defer wg.Done()
				waitCtx, stopWaiting := context.WithTimeout(ctx, 100*time.Millisecond)
				defer stopWaiting()
				errs[i] = s.WithTenantCALock(waitCtx, testOrgA, func(context.Context) error { return errors.New("it ran") })
			}()
		}
		wg.Wait()
		for i, err := range errs {
			assert.ErrorIs(t, err, context.DeadlineExceeded, "caller %d", i)
		}
		assert.False(t, ran)

		// the sessions that waited are gone, the one that holds the lock is not
		requireAdvisoryLocks(t, 1, 0)
		letGo()
		require.NoError(t, <-holder)
		free(t)
	})
}

// However many callers ask for tenant CA locks at the same time, the work under the locks
// finds connections in the pool: a caller keeps one connection for its lock, and the pool
// has fewer connections than there are callers here.
func TestTenantCALockLeavesConnectionsForTheWork(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), trustTestTimeout)
	defer cancel()
	s := emptyTestStore(t)

	const callers = 60
	errs := make([]error, callers)
	var wg sync.WaitGroup
	for i := range callers {
		// half of them for orgs of their own, half of them for one org
		orgId := testOrgA
		if i%2 == 0 {
			orgId = uuid.NewString()
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs[i] = s.WithTenantCALock(ctx, orgId, func(ctx context.Context) error {
				// the work reads, and writes in a transaction
				if _, err := s.GetSigningIntermediate(ctx, orgId); err != nil {
					return err
				}
				return s.RunInTx(ctx, func(ctx context.Context) error {
					_, err := s.ListTrustAnchors(ctx, orgId)
					time.Sleep(5 * time.Millisecond)
					return err
				})
			})
		}()
	}
	wg.Wait()
	for i, err := range errs {
		assert.NoError(t, err, "caller %d", i)
	}
	requireNoAdvisoryLock(t)
	requireNoOpenTransaction(t)
}

// Two changes of the signing intermediate of an org at the same time happen one after the
// other: none of them fails, and one intermediate signs in the end.
func TestSetSigningIntermediateConcurrently(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), trustTestTimeout)
	defer cancel()
	s := emptyTestStore(t)
	p := newTrustTestPKI(t, s)
	var ids []string
	for generation := 1; generation <= 4; generation++ {
		ids = append(ids, p.addIntermediate(t, s, testOrgA, generation, fmt.Sprintf("a-g%d", generation)).Id)
	}
	other := p.addIntermediate(t, s, testOrgB, 1, "b-g1")
	require.NoError(t, s.SetSigningIntermediate(ctx, testOrgB, other.Id))

	const callers = 16
	errs := make([]error, callers)
	var wg sync.WaitGroup
	for i := range callers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for round := range 5 {
				if err := s.SetSigningIntermediate(ctx, testOrgA, ids[(i+round)%len(ids)]); err != nil {
					errs[i] = err
					return
				}
			}
		}()
	}
	wg.Wait()
	for i, err := range errs {
		assert.NoError(t, err, "caller %d", i)
	}

	var signing int
	require.NoError(t, testPool.QueryRow(ctx, `SELECT count(*) FROM tenant_trust_anchors WHERE org_id = $1 AND signing`, testOrgA).Scan(&signing))
	assert.Equal(t, 1, signing)
	got, err := s.GetSigningIntermediate(ctx, testOrgA)
	require.NoError(t, err)
	require.NotNil(t, got)
	assert.Contains(t, ids, got.Id)
	// the other org's is as it was
	got, err = s.GetSigningIntermediate(ctx, testOrgB)
	require.NoError(t, err)
	require.NotNil(t, got)
	assert.Equal(t, other.Id, got.Id)
	requireNoOpenTransaction(t)
}

// The same for the active issuing CA.
func TestSetActivePlatformIssuingCAConcurrently(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), trustTestTimeout)
	defer cancel()
	s := emptyTestStore(t)
	root := pkitest.NewRoot(t, "Station Root")
	var ids []string
	for _, name := range []string{"g1", "g2", "g3"} {
		_, ca := newTrustTestIssuingCA(t, root, name)
		require.NoError(t, s.AddPlatformIssuingCA(ctx, ca))
		ids = append(ids, ca.Id)
	}

	const callers = 12
	errs := make([]error, callers)
	var wg sync.WaitGroup
	for i := range callers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for round := range 5 {
				if err := s.SetActivePlatformIssuingCA(ctx, ids[(i+round)%len(ids)]); err != nil {
					errs[i] = err
					return
				}
			}
		}()
	}
	wg.Wait()
	for i, err := range errs {
		assert.NoError(t, err, "caller %d", i)
	}

	var active int
	require.NoError(t, testPool.QueryRow(ctx, `SELECT count(*) FROM platform_issuing_cas WHERE active`).Scan(&active))
	assert.Equal(t, 1, active)
	requireNoOpenTransaction(t)
}

// Of the callers that add an intermediate of one generation of an org at the same time,
// one adds it; the others are told that it exists.
func TestAddIntermediateOfOneGenerationConcurrently(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), trustTestTimeout)
	defer cancel()
	s := emptyTestStore(t)
	p := newTrustTestPKI(t, s)

	const callers = 8
	candidates := make([]*store.TrustAnchor, callers)
	for i := range candidates {
		candidates[i] = p.newIntermediate(t, testOrgA, 1, fmt.Sprintf("a-g1-%d", i))
	}
	errs := make([]error, callers)
	var wg sync.WaitGroup
	for i := range callers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs[i] = s.AddTrustAnchor(ctx, candidates[i])
		}()
	}
	wg.Wait()

	added := 0
	for i, err := range errs {
		if err == nil {
			added++
			continue
		}
		assert.ErrorIs(t, err, store.ErrAlreadyExists, "caller %d", i)
	}
	assert.Equal(t, 1, added)
	assert.Equal(t, [3]int{1, 1, 0}, trustRowCounts(t, testPool))
	requireNoOpenTransaction(t)
}

// Once the revocation of an intermediate is stored, no certificate is recorded under it:
// a certificate that is recorded while the revocation is not committed yet waits for it.
func TestRecordIssuedCertificateWaitsForTheRevocationOfItsIssuer(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), trustTestTimeout)
	defer cancel()
	s := emptyTestStore(t)
	p := newTrustTestPKI(t, s)
	issuer := p.addIntermediate(t, s, testOrgA, 1, "a-g1")

	recorded := make(chan error, 1)
	require.NoError(t, testStore.RunInTx(ctx, func(txCtx context.Context) error {
		done, err := s.RevokeTrustAnchor(txCtx, testOrgA, issuer.Id, "compromised", trustTestDay)
		require.NoError(t, err)
		require.True(t, done)

		go func() { recorded <- s.RecordIssuedCertificate(ctx, trustTestCertificate(issuer, "1a")) }()
		select {
		case err := <-recorded:
			require.Failf(t, "the certificate did not wait for the revocation", "it returned %v", err)
		case <-time.After(300 * time.Millisecond):
		}
		return nil
	}))
	require.ErrorIs(t, <-recorded, store.ErrInvalidState)
	assert.Equal(t, [3]int{1, 1, 0}, trustRowCounts(t, testPool))

	// and a revocation waits for the certificate that is being recorded
	next := p.addIntermediate(t, s, testOrgA, 2, "a-g2")
	revoked := make(chan error, 1)
	require.NoError(t, testStore.RunInTx(ctx, func(txCtx context.Context) error {
		require.NoError(t, s.RecordIssuedCertificate(txCtx, trustTestCertificate(next, "2b")))

		go func() {
			_, err := s.RevokeTrustAnchor(ctx, testOrgA, next.Id, "compromised", trustTestDay)
			revoked <- err
		}()
		select {
		case err := <-revoked:
			require.Failf(t, "the revocation did not wait for the certificate", "it returned %v", err)
		case <-time.After(300 * time.Millisecond):
		}
		return nil
	}))
	require.NoError(t, <-revoked)
	assert.Equal(t, [3]int{1, 2, 1}, trustRowCounts(t, testPool))
	requireNoOpenTransaction(t)
}

// Once the revocation of an issuing CA is stored, it gets no new intermediate: an
// intermediate that is added while the revocation is not committed yet waits for it.
func TestAddIntermediateWaitsForTheRevocationOfItsIssuingCA(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), trustTestTimeout)
	defer cancel()
	s := emptyTestStore(t)
	p := newTrustTestPKI(t, s)
	intermediate := p.newIntermediate(t, testOrgA, 1, "a-g1")

	added := make(chan error, 1)
	require.NoError(t, testStore.RunInTx(ctx, func(txCtx context.Context) error {
		done, err := s.RevokePlatformIssuingCA(txCtx, p.ca.Id, trustTestDay)
		require.NoError(t, err)
		require.True(t, done)

		go func() { added <- s.AddTrustAnchor(ctx, intermediate) }()
		select {
		case err := <-added:
			require.Failf(t, "the intermediate did not wait for the revocation", "it returned %v", err)
		case <-time.After(300 * time.Millisecond):
		}
		return nil
	}))
	require.ErrorIs(t, <-added, store.ErrInvalidState)
	assert.Equal(t, [3]int{1, 0, 0}, trustRowCounts(t, testPool))
	requireNoOpenTransaction(t)
}

// Migration 000058 creates the tables of the station PKI. Nothing is moved into them, and
// the down migration drops them with their rows and nothing else.
func TestMigration_CreateStationPki(t *testing.T) {
	ctx := context.Background()

	const (
		versionBefore = 57
		versionAfter  = 58
	)

	migrationConnString, pool := migrationTestDatabase(t, "maeve_migration_000058")

	tables := []string{"platform_issuing_cas", "tenant_trust_anchors", "issued_station_certificates"}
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
		"idx_issued_station_certificates_issuer",
		"idx_issued_station_certificates_org_created",
		"idx_issued_station_certificates_revoked",
		"idx_issued_station_certificates_station",
		"idx_platform_issuing_cas_active",
		"idx_tenant_trust_anchors_generation",
		"idx_tenant_trust_anchors_intermediate_fingerprint",
		"idx_tenant_trust_anchors_intermediate_key_ref",
		"idx_tenant_trust_anchors_issuing_ca",
		"idx_tenant_trust_anchors_org",
		"idx_tenant_trust_anchors_signing",
		"idx_tenant_trust_anchors_signing_expiry",
		"issued_station_certificates_pkey",
		"platform_issuing_cas_fingerprint_unique",
		"platform_issuing_cas_pkey",
		"tenant_trust_anchors_org_fingerprint_unique",
		"tenant_trust_anchors_pkey",
	}
	slices.Sort(wantIndexes)
	stationKept := func() int {
		var stations int
		require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM charge_stations WHERE charge_station_id = 'cs-kept'`).Scan(&stations))
		return stations
	}
	// fill writes an issuing CA, two anchors of an org (its intermediate, which signs,
	// and an uploaded CA) and a certificate, which it revokes, and reads them
	fill := func() {
		migratedStore, err := postgres.NewStore(ctx, migrationConnString)
		require.NoError(t, err)
		defer migratedStore.Close()
		p := newTrustTestPKI(t, migratedStore)
		require.NoError(t, migratedStore.SetActivePlatformIssuingCA(ctx, p.ca.Id))
		intermediate := p.addIntermediate(t, migratedStore, testOrgA, 1, "a-g1")
		require.NoError(t, migratedStore.SetSigningIntermediate(ctx, testOrgA, intermediate.Id))
		require.NoError(t, migratedStore.AddTrustAnchor(ctx, trustTestUploadedAnchor(t, testOrgA, "Site CA")))
		require.NoError(t, migratedStore.RecordIssuedCertificate(ctx, trustTestCertificate(intermediate, "1a")))
		done, err := migratedStore.RevokeIssuedCertificate(ctx, testOrgA, "1a", "stolen", "user:42", trustTestDay)
		require.NoError(t, err)
		require.True(t, done)

		signing, err := migratedStore.GetSigningIntermediate(ctx, testOrgA)
		require.NoError(t, err)
		require.NotNil(t, signing)
		assert.Equal(t, intermediate.Id, signing.Id)
		revoked, err := migratedStore.ListRevokedCertificates(ctx, testOrgA, trustTestDay)
		require.NoError(t, err)
		assert.Len(t, revoked, 1)
		require.NoError(t, migratedStore.WithTenantCALock(ctx, testOrgA, func(context.Context) error { return nil }))
	}

	// 1. before: no PKI tables; a station is registered
	migrateTo(t, migrationConnString, versionBefore)
	assert.Equal(t, 0, tablesExist())
	_, err := pool.Exec(ctx, `INSERT INTO charge_stations (charge_station_id, security_profile, org_id) VALUES ('cs-kept', 0, $1)`, testOrgA)
	require.NoError(t, err)

	// 2. up: the tables with their indexes, and empty
	migrateTo(t, migrationConnString, versionAfter)
	assert.Equal(t, 3, tablesExist())
	assert.Equal(t, wantIndexes, indexes())
	assert.Equal(t, [3]int{0, 0, 0}, trustRowCounts(t, pool))
	// the store writes to them and reads them
	fill()
	assert.Equal(t, [3]int{1, 2, 1}, trustRowCounts(t, pool))

	// 3. down with rows: the tables go, the station stays
	migrateTo(t, migrationConnString, versionBefore)
	assert.Equal(t, 0, tablesExist())
	assert.Equal(t, 1, stationKept())

	// 4. up again: empty, and the store works with them
	migrateUp(t, migrationConnString)
	assert.Equal(t, 3, tablesExist())
	assert.Equal(t, wantIndexes, indexes())
	assert.Equal(t, [3]int{0, 0, 0}, trustRowCounts(t, pool))
	fill()
	assert.Equal(t, [3]int{1, 2, 1}, trustRowCounts(t, pool))
	assert.Equal(t, 1, stationKept())

	// the up script run again keeps the tables and their rows
	up, err := os.ReadFile("migrations/000058_create_station_pki.up.sql")
	require.NoError(t, err)
	_, err = pool.Exec(ctx, string(up))
	require.NoError(t, err)
	assert.Equal(t, [3]int{1, 2, 1}, trustRowCounts(t, pool))
	assert.Equal(t, wantIndexes, indexes())
}
