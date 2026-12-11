// SPDX-License-Identifier: Apache-2.0

package cmd

import (
	"bytes"
	"context"
	"crypto"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/thoughtworks/maeve-csms/manager/events"
	"github.com/thoughtworks/maeve-csms/manager/pki"
	"github.com/thoughtworks/maeve-csms/manager/pki/pkitest"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/store/inmemory"
	clocktest "k8s.io/utils/clock/testing"
)

const (
	pkiOrgA = "0193b2c4-0000-7000-8000-0000000000a1"
	pkiOrgB = "0193b2c4-0000-7000-8000-0000000000b2"
	pkiOrgC = "0193b2c4-0000-7000-8000-0000000000c3"
)

// pkiNow is the time of the tests of the pki commands.
var pkiNow = time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)

// pkiTrust is the trust store of a test, which can be made to fail.
type pkiTrust struct {
	store.TrustStore
	// failAddIssuingCA is the error of AddPlatformIssuingCA when it is not nil.
	failAddIssuingCA error
}

func (p *pkiTrust) AddPlatformIssuingCA(ctx context.Context, ca *store.PlatformIssuingCA) error {
	if p.failAddIssuingCA != nil {
		return p.failAddIssuingCA
	}
	return p.TrustStore.AddPlatformIssuingCA(ctx, ca)
}

// pkiFixture is what the pki commands of a test work with: an empty station PKI in the
// in-memory store, keys in files, a root that signs what the tests ask it to, and the
// tenants A ("acme") and B ("bolt").
type pkiFixture struct {
	clock  *clocktest.FakePassiveClock
	store  *inmemory.Store
	trust  *pkiTrust
	keys   *pki.FileKeyManager
	keyDir string
	root   *pkitest.Certificate
	// what the commands are given: the key manager, [pki] key_backend and ENVIRONMENT=dev
	keyManager pki.KeyManager
	keyBackend string
	dev        bool
}

func newPKIFixture(t *testing.T) *pkiFixture {
	t.Helper()
	clock := clocktest.NewFakePassiveClock(pkiNow)
	s := inmemory.NewStore(clock)
	keyDir := t.TempDir()
	keys := &pki.FileKeyManager{Dir: keyDir}
	f := &pkiFixture{
		clock:      clock,
		store:      s,
		trust:      &pkiTrust{TrustStore: s},
		keys:       keys,
		keyDir:     keyDir,
		root:       pkitest.NewRoot(t, "Station Root", pkitest.Validity(pkiNow.AddDate(-1, 0, 0), pkiNow.AddDate(20, 0, 0))),
		keyManager: keys,
		keyBackend: keyBackendFile,
		dev:        true,
	}
	for orgId, slug := range map[string]string{pkiOrgA: "acme", pkiOrgB: "bolt"} {
		require.NoError(t, s.PutTenant(context.Background(), &store.Tenant{OrgId: orgId, Path: store.OrgPathLabel(orgId), Slug: slug, OrgKey: slug}))
	}
	return f
}

// env returns what a command works with, writing to out.
func (f *pkiFixture) env(out io.Writer) *pkiEnv {
	return &pkiEnv{
		Trust: f.trust,
		Keys:  f.keyManager,
		Provisioner: &pki.TenantCAProvisioner{
			Trust:   f.trust,
			Tenants: f.store,
			Keys:    f.keyManager,
			Tx:      f.store,
			Events:  &events.OutboxEmitter{Store: f.store, Clock: f.clock, Product: events.Product},
			Clock:   f.clock,
			Config: pki.CAConfig{
				TenantKeyPrefix:      "station-tenant-",
				IntermediateValidity: 43800 * time.Hour,
				RotateBefore:         4380 * time.Hour,
			},
		},
		Clock:      f.clock,
		Out:        out,
		KeyBackend: f.keyBackend,
		Dev:        f.dev,
	}
}

// run runs "manager pki" with the arguments and returns what it printed. No command
// ever prints a key.
func (f *pkiFixture) run(t *testing.T, args ...string) (string, error) {
	t.Helper()
	var out bytes.Buffer
	cmd := newPKICmd(func(_ context.Context, w io.Writer) (*pkiEnv, func(), error) {
		return f.env(w), func() {}, nil
	})
	cmd.SetArgs(args)
	cmd.SetOut(&out)
	cmd.SetErr(io.Discard)
	err := cmd.Execute()
	assert.NotContains(t, out.String(), "PRIVATE KEY")
	return out.String(), err
}

// mustRun is run for a command that must work.
func (f *pkiFixture) mustRun(t *testing.T, args ...string) string {
	t.Helper()
	out, err := f.run(t, args...)
	require.NoError(t, err, out)
	return out
}

// newKey creates a key of the name in the key manager.
func (f *pkiFixture) newKey(t *testing.T, name string) (keyRef string, public crypto.PublicKey) {
	t.Helper()
	keyRef, err := f.keys.CreateSigningKey(context.Background(), name)
	require.NoError(t, err)
	signer, err := f.keys.Signer(context.Background(), keyRef)
	require.NoError(t, err)
	return keyRef, signer.Public()
}

// pkiValid is the validity of a certificate that is valid at the time of the tests.
func pkiValid() pkitest.Option {
	return pkitest.Validity(pkiNow.AddDate(0, -1, 0), pkiNow.AddDate(10, 0, 0))
}

// pkiPathLength sets the path length of a CA certificate.
func pkiPathLength(length int) pkitest.Option {
	return pkitest.Template(func(template *x509.Certificate) {
		template.MaxPathLen, template.MaxPathLenZero = length, length == 0
	})
}

// addIssuingCA makes a key of the name and an issuing CA with it, which the root signed,
// and stores the CA. It is not active.
func (f *pkiFixture) addIssuingCA(t *testing.T, name string) *store.PlatformIssuingCA {
	t.Helper()
	keyRef, public := f.newKey(t, name)
	cert := f.root.NewCAFor(t, "Station Issuing CA "+name, public, pkiValid(), pkiPathLength(1))
	ca := &store.PlatformIssuingCA{CertificatePem: cert.Pem, RootCertificatePem: f.root.Pem, KeyRef: keyRef}
	require.NoError(t, f.store.AddPlatformIssuingCA(context.Background(), ca))
	return ca
}

func (f *pkiFixture) issuingCAs(t *testing.T) []*store.PlatformIssuingCA {
	t.Helper()
	cas, err := f.store.ListPlatformIssuingCAs(context.Background())
	require.NoError(t, err)
	return cas
}

func (f *pkiFixture) activeIssuingCA(t *testing.T) *store.PlatformIssuingCA {
	t.Helper()
	ca, err := f.store.GetActivePlatformIssuingCA(context.Background())
	require.NoError(t, err)
	return ca
}

func (f *pkiFixture) signingCA(t *testing.T, orgId string) *store.TrustAnchor {
	t.Helper()
	anchor, err := f.store.GetSigningIntermediate(context.Background(), orgId)
	require.NoError(t, err)
	return anchor
}

func (f *pkiFixture) anchors(t *testing.T, orgId string) []*store.TrustAnchor {
	t.Helper()
	anchors, err := f.store.ListTrustAnchors(context.Background(), orgId)
	require.NoError(t, err)
	return anchors
}

// writeFile writes a file of a test and returns its name.
func writeFile(t *testing.T, name, content string) string {
	t.Helper()
	file := filepath.Join(t.TempDir(), name)
	require.NoError(t, os.WriteFile(file, []byte(content), 0o600))
	return file
}

func readCertificate(t *testing.T, file string) *x509.Certificate {
	t.Helper()
	data, err := os.ReadFile(file)
	require.NoError(t, err)
	cert, err := store.ParseCertificatePEM(string(data))
	require.NoError(t, err)
	return cert
}

func files(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	names := []string{}
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	return names
}

func TestPKIDevBootstrap(t *testing.T) {
	f := newPKIFixture(t)
	dir := filepath.Join(t.TempDir(), "pki")

	out := f.mustRun(t, "dev-bootstrap", "--dir", dir)

	// one issuing CA, which is active and whose key is a file of the key manager
	cas := f.issuingCAs(t)
	require.Len(t, cas, 1)
	ca := cas[0]
	assert.True(t, ca.Active)
	assert.Equal(t, "file://"+filepath.Join(f.keyDir, "station-issuing-dev.pem"), ca.KeyRef)
	assert.Contains(t, out, "issuing CA "+ca.Id+" is active")
	assert.Contains(t, out, ca.FingerprintSHA256)
	assert.Contains(t, out, filepath.Join(dir, "root.pem"))

	// the files: the root, its key and the issuing CA
	assert.ElementsMatch(t, []string{"root.pem", "root-key.pem", "issuing-ca.pem"}, files(t, dir))
	root := readCertificate(t, filepath.Join(dir, "root.pem"))
	issuing := readCertificate(t, filepath.Join(dir, "issuing-ca.pem"))
	assert.Equal(t, "Station Root CA (development)", root.Subject.CommonName)
	assert.True(t, root.IsCA)
	assert.Equal(t, -1, root.MaxPathLen, "the root sets no path length")
	assert.Equal(t, pkiNow.AddDate(20, 0, 0), root.NotAfter)
	assert.Equal(t, "Station Issuing CA (development)", issuing.Subject.CommonName)
	assert.True(t, issuing.IsCA)
	assert.Equal(t, 1, issuing.MaxPathLen)
	assert.Equal(t, pkiNow.AddDate(10, 0, 0), issuing.NotAfter)
	require.NoError(t, issuing.CheckSignatureFrom(root))
	assert.Equal(t, store.EncodeCertificatePEM(issuing), ca.CertificatePem)
	assert.Equal(t, store.EncodeCertificatePEM(root), ca.RootCertificatePem)
	info, err := os.Stat(filepath.Join(dir, "root-key.pem"))
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())
	keyPem, err := os.ReadFile(filepath.Join(dir, "root-key.pem"))
	require.NoError(t, err)
	rootKey, err := pki.ParsePrivateKeyPEM(string(keyPem))
	require.NoError(t, err)
	assert.True(t, root.PublicKey.(interface{ Equal(crypto.PublicKey) bool }).Equal(rootKey.(crypto.Signer).Public()))

	// a tenant gets its CA under it, and a certificate of one of its charge stations
	// chains to the root
	f.mustRun(t, "tenant-ca", "ensure", "--org-id", pkiOrgA)
	anchor := f.signingCA(t, pkiOrgA)
	require.NotNil(t, anchor)
	tenantCA, err := store.ParseCertificatePEM(anchor.CertificatePem)
	require.NoError(t, err)
	roots, intermediates := x509.NewCertPool(), x509.NewCertPool()
	roots.AddCert(root)
	intermediates.AddCert(issuing)
	_, err = tenantCA.Verify(x509.VerifyOptions{Roots: roots, Intermediates: intermediates, CurrentTime: pkiNow,
		KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}})
	require.NoError(t, err)

	t.Run("a station PKI that has an issuing CA is left alone", func(t *testing.T) {
		other := filepath.Join(t.TempDir(), "pki")
		out, err := f.run(t, "dev-bootstrap", "--dir", other)
		require.ErrorContains(t, err, "the station PKI has 1 issuing CA already")
		assert.Empty(t, out)
		assert.Len(t, f.issuingCAs(t), 1)
		assert.NoDirExists(t, other)
	})
}

func TestPKIDevBootstrapRefuses(t *testing.T) {
	t.Run("outside development", func(t *testing.T) {
		f := newPKIFixture(t)
		f.dev = false
		dir := filepath.Join(t.TempDir(), "pki")
		_, err := f.run(t, "dev-bootstrap", "--dir", dir)
		require.ErrorContains(t, err, "only runs for development (ENVIRONMENT=dev)")
		assert.Empty(t, f.issuingCAs(t))
		assert.Empty(t, files(t, f.keyDir))
		assert.NoDirExists(t, dir)
	})

	t.Run("without keys in files", func(t *testing.T) {
		for _, backend := range []string{"", "vault-transit"} {
			f := newPKIFixture(t)
			f.keyBackend = backend
			_, err := f.run(t, "dev-bootstrap", "--dir", filepath.Join(t.TempDir(), "pki"))
			require.ErrorContains(t, err, `needs [pki] key_backend = "file"`, backend)
			assert.Empty(t, f.issuingCAs(t))
			assert.Empty(t, files(t, f.keyDir))
		}
	})

	t.Run("a file that exists is not overwritten", func(t *testing.T) {
		for _, name := range []string{"root.pem", "root-key.pem", "issuing-ca.pem"} {
			f := newPKIFixture(t)
			dir := t.TempDir()
			require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte("mine"), 0o600))
			_, err := f.run(t, "dev-bootstrap", "--dir", dir)
			require.ErrorContains(t, err, name+" exists already: it is not overwritten")
			assert.Empty(t, f.issuingCAs(t))
			// before a key is created
			assert.Empty(t, files(t, f.keyDir))
			assert.Equal(t, []string{name}, files(t, dir))
		}
	})

	t.Run("without a directory", func(t *testing.T) {
		f := newPKIFixture(t)
		_, err := f.run(t, "dev-bootstrap")
		require.ErrorContains(t, err, `required flag(s) "dir" not set`)
	})

	// the files of a run that stored nothing are taken away: the next run starts again
	t.Run("a store that fails", func(t *testing.T) {
		f := newPKIFixture(t)
		dir := t.TempDir()
		f.trust.failAddIssuingCA = errors.New("the database is away")
		_, err := f.run(t, "dev-bootstrap", "--dir", dir)
		require.ErrorContains(t, err, "store the issuing CA: the database is away")
		assert.Empty(t, files(t, dir))
		assert.Empty(t, f.issuingCAs(t))

		f.trust.failAddIssuingCA = nil
		f.mustRun(t, "dev-bootstrap", "--dir", dir)
		require.Len(t, f.issuingCAs(t), 1)
		assert.True(t, f.issuingCAs(t)[0].Active)
		assert.Len(t, files(t, dir), 3)
	})
}

// The ceremony: the manager makes the key and the request, the root signs it elsewhere,
// and the manager checks and stores what comes back.
func TestPKIIssuingCACeremony(t *testing.T) {
	f := newPKIFixture(t)
	dir := t.TempDir()
	csrFile := filepath.Join(dir, "issuing-g2.csr")

	out := f.mustRun(t, "issuing-ca", "create-csr", "--name", "station-issuing-g2",
		"--subject", "CN=Station Issuing CA G2,O=Example", "--out", csrFile)

	keyRef := "file://" + filepath.Join(f.keyDir, "station-issuing-g2.pem")
	assert.Contains(t, out, "certificate request written to "+csrFile)
	assert.Contains(t, out, "key reference:  "+keyRef)
	assert.Contains(t, out, "subject:        CN=Station Issuing CA G2,O=Example")
	assert.Equal(t, []string{"station-issuing-g2.pem"}, files(t, f.keyDir))

	data, err := os.ReadFile(csrFile)
	require.NoError(t, err)
	block, rest := pem.Decode(data)
	require.NotNil(t, block)
	assert.Empty(t, rest)
	assert.Equal(t, "CERTIFICATE REQUEST", block.Type)
	request, err := x509.ParseCertificateRequest(block.Bytes)
	require.NoError(t, err)
	require.NoError(t, request.CheckSignature())
	assert.Equal(t, pkix.Name{CommonName: "Station Issuing CA G2", Organization: []string{"Example"}}.String(), request.Subject.String())
	signer, err := f.keys.Signer(context.Background(), keyRef)
	require.NoError(t, err)
	assert.True(t, signer.Public().(interface{ Equal(crypto.PublicKey) bool }).Equal(request.PublicKey))
	assert.Contains(t, out, "public key:     sha256 "+publicKeyFingerprint(request.RawSubjectPublicKeyInfo))

	t.Run("the name of a key that exists gives a request for that key", func(t *testing.T) {
		again := filepath.Join(dir, "again.csr")
		f.mustRun(t, "issuing-ca", "create-csr", "--name", "station-issuing-g2", "--subject", "CN=Station Issuing CA G2", "--out", again)
		data, err := os.ReadFile(again)
		require.NoError(t, err)
		block, _ := pem.Decode(data)
		require.NotNil(t, block)
		second, err := x509.ParseCertificateRequest(block.Bytes)
		require.NoError(t, err)
		assert.Equal(t, request.RawSubjectPublicKeyInfo, second.RawSubjectPublicKeyInfo)
		assert.Equal(t, []string{"station-issuing-g2.pem"}, files(t, f.keyDir))
	})

	// the root signs the request, away from the manager
	cert := f.root.NewCAFor(t, "Station Issuing CA G2", request.PublicKey, pkiValid(), pkiPathLength(1))
	certFile, rootFile := writeFile(t, "issuing-g2.pem", cert.Pem), writeFile(t, "root.pem", f.root.Pem)

	out = f.mustRun(t, "issuing-ca", "import", "--cert", certFile, "--root", rootFile, "--key-ref", keyRef)

	cas := f.issuingCAs(t)
	require.Len(t, cas, 1)
	ca := cas[0]
	assert.False(t, ca.Active)
	assert.Equal(t, keyRef, ca.KeyRef)
	assert.Equal(t, cert.Pem, ca.CertificatePem)
	assert.Equal(t, f.root.Pem, ca.RootCertificatePem)
	assert.Contains(t, out, "issuing CA stored")
	assert.Contains(t, out, "state:          not active")
	assert.Contains(t, out, "manager pki issuing-ca activate --id "+ca.Id)

	// it signs nothing before it is active
	_, err = f.run(t, "tenant-ca", "ensure", "--org-id", pkiOrgA)
	require.ErrorIs(t, err, pki.ErrNoIssuingCA)

	out = f.mustRun(t, "issuing-ca", "list")
	assert.Contains(t, out, "ID")
	assert.Contains(t, out, ca.Id+"  not active  2036-12-01 10:00 UTC  "+ca.FingerprintSHA256)
	assert.Contains(t, out, keyRef)

	t.Run("importing it again finds it", func(t *testing.T) {
		out := f.mustRun(t, "issuing-ca", "import", "--cert", certFile, "--root", rootFile, "--key-ref", keyRef)
		assert.Contains(t, out, "the issuing CA is stored already")
		assert.Contains(t, out, ca.Id)
		assert.Len(t, f.issuingCAs(t), 1)
		assert.Nil(t, f.activeIssuingCA(t))

		otherRef, _ := f.newKey(t, "station-issuing-other")
		_, err := f.run(t, "issuing-ca", "import", "--cert", certFile, "--root", rootFile, "--key-ref", otherRef)
		require.ErrorContains(t, err, "names another key than the one of the certificate")
	})

	t.Run("and activates it when asked", func(t *testing.T) {
		out := f.mustRun(t, "issuing-ca", "import", "--cert", certFile, "--root", rootFile, "--key-ref", keyRef, "--activate")
		assert.Contains(t, out, "the issuing CA is stored already")
		assert.Contains(t, out, "issuing CA "+ca.Id+" is active: it signs the CAs of the tenants from now on")
		require.NotNil(t, f.activeIssuingCA(t))
		assert.Equal(t, ca.Id, f.activeIssuingCA(t).Id)

		out = f.mustRun(t, "issuing-ca", "import", "--cert", certFile, "--root", rootFile, "--key-ref", keyRef, "--activate")
		assert.Contains(t, out, "issuing CA "+ca.Id+" is the active one already")
		out = f.mustRun(t, "issuing-ca", "activate", "--id", ca.Id)
		assert.Contains(t, out, "issuing CA "+ca.Id+" is the active one already")

		out = f.mustRun(t, "issuing-ca", "list")
		assert.Contains(t, out, ca.Id+"  active")
	})

	t.Run("the tenants get their CAs under it", func(t *testing.T) {
		out := f.mustRun(t, "tenant-ca", "ensure", "--org-id", pkiOrgA)
		anchor := f.signingCA(t, pkiOrgA)
		require.NotNil(t, anchor)
		require.NotNil(t, anchor.IssuingCAId)
		assert.Equal(t, ca.Id, *anchor.IssuingCAId)
		assert.Contains(t, out, "org "+pkiOrgA+" has a new CA")
		assert.Contains(t, out, "subject:        CN=Station CA acme G1,OU="+pkiOrgA)
	})
}

func TestPKIIssuingCACreateCSRRefuses(t *testing.T) {
	f := newPKIFixture(t)
	dir := t.TempDir()
	existing := writeFile(t, "there.csr", "mine")

	cases := []struct {
		name    string
		key     string
		subject string
		out     string
		want    string
	}{
		{"a name that is a path", "../station-issuing", "CN=Station Issuing CA", "a.csr", "--name: invalid key name"},
		{"an empty name", "", "CN=Station Issuing CA", "a.csr", "--name: invalid key name"},
		{"the name of the key of a tenant CA", "station-tenant-0193b2c400007000800000000000a1-g1", "CN=Station Issuing CA", "a.csr",
			`a name that starts with "station-tenant-" is the name of the key of a tenant CA`},
		{"no subject", "station-issuing-g2", " ", "a.csr", "--subject: is empty"},
		{"a subject without a common name", "station-issuing-g2", "O=Example", "a.csr", "--subject: has no CN"},
		{"a subject that is no list of attributes", "station-issuing-g2", "Station Issuing CA", "a.csr", `--subject: "Station Issuing CA" is no attribute`},
		{"a file that exists", "station-issuing-g2", "CN=Station Issuing CA", existing, "--out: the file " + existing + " exists already: it is not overwritten"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out := tc.out
			if !filepath.IsAbs(out) {
				out = filepath.Join(dir, out)
			}
			_, err := f.run(t, "issuing-ca", "create-csr", "--name", tc.key, "--subject", tc.subject, "--out", out)
			require.ErrorContains(t, err, tc.want)
			// nothing was created: no key and no file
			assert.Empty(t, files(t, f.keyDir))
			assert.Empty(t, files(t, dir))
		})
	}
	data, err := os.ReadFile(existing)
	require.NoError(t, err)
	assert.Equal(t, "mine", string(data))

	t.Run("a flag that is missing", func(t *testing.T) {
		_, err := f.run(t, "issuing-ca", "create-csr", "--name", "station-issuing-g2")
		require.ErrorContains(t, err, `required flag(s) "out", "subject" not set`)
	})

	t.Run("a manager without a key backend", func(t *testing.T) {
		f.keyManager = &pki.MultiKeyManager{}
		_, err := f.run(t, "issuing-ca", "create-csr", "--name", "station-issuing-g2", "--subject", "CN=Station Issuing CA", "--out", filepath.Join(dir, "a.csr"))
		require.ErrorIs(t, err, pki.ErrKeyBackendUnavailable)
		assert.Empty(t, files(t, dir))
	})
}

func TestPKIIssuingCAImportRefuses(t *testing.T) {
	f := newPKIFixture(t)
	keyRef, public := f.newKey(t, "station-issuing-g2")
	otherRef, _ := f.newKey(t, "station-issuing-other")
	change := func(change func(template *x509.Certificate)) pkitest.Option { return pkitest.Template(change) }

	good := f.root.NewCAFor(t, "Station Issuing CA G2", public, pkiValid(), pkiPathLength(1))
	otherRoot := pkitest.NewRoot(t, "Another Root", pkiValid())
	shortRoot := pkitest.NewRoot(t, "Short Root", pkiValid(), pkiPathLength(1))
	endedRoot := pkitest.NewRoot(t, "Old Root", pkitest.Validity(pkiNow.AddDate(-20, 0, 0), pkiNow.AddDate(0, 0, -1)))
	policyCA := f.root.NewCA(t, "Policy CA", pkiValid(), pkiPathLength(2))
	serverOnlyRoot := pkitest.NewRoot(t, "Server Root", pkiValid(), change(func(template *x509.Certificate) {
		template.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}
	}))

	cases := []struct {
		name   string
		cert   string
		root   string
		keyRef string
		want   string
	}{
		{name: "a certificate that another root signed",
			cert: otherRoot.NewCAFor(t, "Station Issuing CA G2", public, pkiValid(), pkiPathLength(1)).Pem,
			want: "--cert: the certificate was not signed by the root of --root"},
		{name: "a certificate that is not the one of a CA",
			cert: f.root.NewCAFor(t, "cs001", public, pkiValid(), change(func(template *x509.Certificate) {
				template.IsCA, template.KeyUsage = false, x509.KeyUsageDigitalSignature
			})).Pem,
			want: "--cert: the certificate is not the certificate of a CA"},
		{name: "a CA that may not sign certificates",
			cert: f.root.NewCAFor(t, "Station Issuing CA G2", public, pkiValid(), change(func(template *x509.Certificate) {
				template.KeyUsage = x509.KeyUsageCRLSign
			})).Pem,
			want: "--cert: the certificate is the certificate of a CA whose key usage does not allow signing certificates"},
		{name: "a CA that allows no CA below it",
			cert: f.root.NewCAFor(t, "Station Issuing CA G2", public, pkiValid(), pkiPathLength(0)).Pem,
			want: "--cert: the certificate allows no CA below it (path length 0)"},
		{name: "a root that allows one CA below it",
			cert: shortRoot.NewCAFor(t, "Station Issuing CA G2", public, pkiValid(), pkiPathLength(0)).Pem, root: shortRoot.Pem,
			want: "--cert: the certificate allows no CA below it (path length 0)"},
		{name: "a root that allows no CA below the issuing CA",
			cert: shortRoot.NewCAFor(t, "Station Issuing CA G2", public, pkiValid()).Pem, root: shortRoot.Pem,
			want: "--root: the certificate has a path length of 1"},
		{name: "a root that is none",
			cert: policyCA.NewCAFor(t, "Station Issuing CA G2", public, pkiValid(), pkiPathLength(1)).Pem, root: policyCA.Pem,
			want: "--root: the certificate is not self-signed"},
		{name: "a root that is no CA",
			cert: good.Pem, root: f.root.NewLeaf(t, "cs001", pkiValid()).Pem,
			want: "--root: the certificate is not the certificate of a CA"},
		{name: "a root that ended",
			cert: endedRoot.NewCAFor(t, "Station Issuing CA G2", public, pkiValid(), pkiPathLength(1)).Pem, root: endedRoot.Pem,
			want: "--root: the certificate is not valid now: it is valid from 2006-12-01"},
		{name: "the certificate of the root",
			cert: f.root.Pem,
			want: "--cert: the certificate is the one of the root"},
		{name: "a certificate that ended",
			cert: f.root.NewCAFor(t, "Station Issuing CA G2", public, pkitest.Validity(pkiNow.AddDate(-2, 0, 0), pkiNow.Add(-time.Second)), pkiPathLength(1)).Pem,
			want: "--cert: the certificate is not valid now: it is valid from 2024-12-01 10:00 UTC to 2026-12-01 09:59 UTC"},
		{name: "a certificate that is not valid yet",
			cert: f.root.NewCAFor(t, "Station Issuing CA G2", public, pkitest.Validity(pkiNow.Add(time.Hour), pkiNow.AddDate(10, 0, 0)), pkiPathLength(1)).Pem,
			want: "--cert: the certificate is not valid now"},
		{name: "a CA whose certificates are not for client authentication",
			cert: f.root.NewCAFor(t, "Station Issuing CA G2", public, pkiValid(), pkiPathLength(1), change(func(template *x509.Certificate) {
				template.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}
			})).Pem,
			want: "leaves out client authentication"},
		{name: "a root whose certificates are not for client authentication",
			cert: serverOnlyRoot.NewCAFor(t, "Station Issuing CA G2", public, pkiValid(), pkiPathLength(1)).Pem, root: serverOnlyRoot.Pem,
			want: "leaves out client authentication"},
		{name: "the reference to another key",
			cert: good.Pem, keyRef: otherRef,
			want: "--key-ref: the key reference names another key than the one of the certificate"},
		{name: "a reference to a key that is not there",
			cert: good.Pem, keyRef: "file://" + filepath.Join(f.keyDir, "none.pem"),
			want: "--key-ref: the key reference gives no key"},
		{name: "a reference of a backend that the manager has not",
			cert: good.Pem, keyRef: "vault-transit://transit/station-issuing-g2?version=1",
			want: "--key-ref: the key reference gives no key"},
		{name: "something that is no key reference",
			cert: good.Pem, keyRef: "station-issuing-g2",
			want: "--key-ref: keyRef"},
		{name: "a file without a certificate",
			cert: "not a certificate",
			want: "--cert: the file"},
		{name: "a file with two certificates",
			cert: good.Pem + f.root.Pem,
			want: "holds 2 certificates instead of one"},
		{name: "a root file with a key",
			cert: good.Pem, root: "-----BEGIN PRIVATE KEY-----\nAAAA\n-----END PRIVATE KEY-----\n",
			want: "--root: the file"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root, ref := tc.root, tc.keyRef
			if root == "" {
				root = f.root.Pem
			}
			if ref == "" {
				ref = keyRef
			}
			out, err := f.run(t, "issuing-ca", "import", "--cert", writeFile(t, "issuing.pem", tc.cert), "--root", writeFile(t, "root.pem", root),
				"--key-ref", ref, "--activate")
			require.ErrorContains(t, err, tc.want)
			assert.Empty(t, out)
			assert.Empty(t, f.issuingCAs(t))
		})
	}

	t.Run("a file that is not there", func(t *testing.T) {
		rootFile := writeFile(t, "root.pem", f.root.Pem)
		_, err := f.run(t, "issuing-ca", "import", "--cert", filepath.Join(t.TempDir(), "none.pem"), "--root", rootFile, "--key-ref", keyRef)
		require.ErrorContains(t, err, "--cert: open")
		require.ErrorIs(t, err, os.ErrNotExist)
		_, err = f.run(t, "issuing-ca", "import", "--cert", rootFile, "--root", filepath.Join(t.TempDir(), "none.pem"), "--key-ref", keyRef)
		require.ErrorContains(t, err, "--root: open")
	})

	t.Run("a flag that is missing", func(t *testing.T) {
		_, err := f.run(t, "issuing-ca", "import", "--cert", "issuing.pem", "--root", "root.pem")
		require.ErrorContains(t, err, `required flag(s) "key-ref" not set`)
	})

	// what is accepted: a path length of 1, more, or none
	for name, option := range map[string]pkitest.Option{
		"a path length of 1": pkiPathLength(1),
		"a path length of 3": pkiPathLength(3),
		"no path length":     change(func(*x509.Certificate) {}),
	} {
		t.Run(name, func(t *testing.T) {
			g := newPKIFixture(t)
			ref, public := g.newKey(t, "station-issuing-g2")
			cert := g.root.NewCAFor(t, "Station Issuing CA G2", public, pkiValid(), option)
			g.mustRun(t, "issuing-ca", "import", "--cert", writeFile(t, "issuing.pem", cert.Pem), "--root", writeFile(t, "root.pem", g.root.Pem),
				"--key-ref", ref, "--activate")
			require.NotNil(t, g.activeIssuingCA(t))
		})
	}
}

func TestPKIIssuingCAActivate(t *testing.T) {
	f := newPKIFixture(t)
	first, second := f.addIssuingCA(t, "station-issuing-g1"), f.addIssuingCA(t, "station-issuing-g2")

	out := f.mustRun(t, "issuing-ca", "activate", "--id", first.Id)
	assert.Contains(t, out, "issuing CA "+first.Id+" is active")
	assert.NotContains(t, out, "The manager renews")
	assert.Equal(t, first.Id, f.activeIssuingCA(t).Id)

	t.Run("an id that is none", func(t *testing.T) {
		for _, id := range []string{"0193b2c4-0000-7000-8000-00000000ffff", "none"} {
			_, err := f.run(t, "issuing-ca", "activate", "--id", id)
			require.ErrorContains(t, err, "there is no issuing CA "+id)
		}
		_, err := f.run(t, "issuing-ca", "activate")
		require.ErrorContains(t, err, `required flag(s) "id" not set`)
		assert.Equal(t, first.Id, f.activeIssuingCA(t).Id)
	})

	t.Run("an issuing CA whose key cannot be used", func(t *testing.T) {
		keyFile := filepath.Join(f.keyDir, "station-issuing-g2.pem")
		moved := keyFile + ".away"
		require.NoError(t, os.Rename(keyFile, moved))
		_, err := f.run(t, "issuing-ca", "activate", "--id", second.Id)
		require.ErrorContains(t, err, "issuing CA "+second.Id+": the key reference gives no key")
		assert.Equal(t, first.Id, f.activeIssuingCA(t).Id)
		require.NoError(t, os.Rename(moved, keyFile))
	})

	t.Run("the next one", func(t *testing.T) {
		out := f.mustRun(t, "issuing-ca", "activate", "--id", second.Id)
		assert.Contains(t, out, "issuing CA "+second.Id+" is active")
		assert.Contains(t, out, "The manager renews the CAs that issuing CA "+first.Id+" signed under it (job pki-rotate, every 1h0m0s)")
		assert.Equal(t, second.Id, f.activeIssuingCA(t).Id)

		out = f.mustRun(t, "issuing-ca", "list")
		assert.Contains(t, out, first.Id+"  not active")
		assert.Contains(t, out, second.Id+"  active")
	})

	t.Run("an issuing CA that ended", func(t *testing.T) {
		f.clock.SetTime(pkiNow.AddDate(10, 0, 1))
		defer f.clock.SetTime(pkiNow)
		_, err := f.run(t, "issuing-ca", "activate", "--id", first.Id)
		require.ErrorContains(t, err, "issuing CA "+first.Id+" ended at 2036-12-01 10:00 UTC")
		assert.Equal(t, second.Id, f.activeIssuingCA(t).Id)
		out := f.mustRun(t, "issuing-ca", "list")
		assert.Contains(t, out, first.Id+"  ended")
	})

	t.Run("a revoked issuing CA", func(t *testing.T) {
		f.mustRun(t, "issuing-ca", "revoke", "--id", first.Id, "--yes")
		_, err := f.run(t, "issuing-ca", "activate", "--id", first.Id)
		require.ErrorContains(t, err, "issuing CA "+first.Id+" is revoked")
		assert.Equal(t, second.Id, f.activeIssuingCA(t).Id)
		out := f.mustRun(t, "issuing-ca", "list")
		assert.Contains(t, out, first.Id+"  revoked")
	})
}

func TestPKIIssuingCAList(t *testing.T) {
	f := newPKIFixture(t)
	assert.Equal(t, "there is no issuing CA\n", f.mustRun(t, "issuing-ca", "list"))
}

func TestPKIIssuingCARevoke(t *testing.T) {
	f := newPKIFixture(t)
	first := f.addIssuingCA(t, "station-issuing-g1")
	f.mustRun(t, "issuing-ca", "activate", "--id", first.Id)
	f.mustRun(t, "tenant-ca", "ensure", "--org-id", pkiOrgA)
	f.mustRun(t, "tenant-ca", "ensure", "--org-id", pkiOrgB)
	f.mustRun(t, "tenant-ca", "rotate", "--org-id", pkiOrgA)
	caOfA, caOfB := f.signingCA(t, pkiOrgA), f.signingCA(t, pkiOrgB)

	t.Run("an id that is none", func(t *testing.T) {
		_, err := f.run(t, "issuing-ca", "revoke", "--id", "0193b2c4-0000-7000-8000-00000000ffff", "--yes")
		require.ErrorContains(t, err, "there is no issuing CA 0193b2c4-0000-7000-8000-00000000ffff")
		_, err = f.run(t, "issuing-ca", "revoke", "--yes")
		require.ErrorContains(t, err, `required flag(s) "id" not set`)
	})

	t.Run("without the confirmation it only says what it would do", func(t *testing.T) {
		out := f.mustRun(t, "issuing-ca", "revoke", "--id", first.Id)
		assert.Contains(t, out, "id:             "+first.Id)
		assert.Contains(t, out, "fingerprint:    sha256 "+first.FingerprintSHA256)
		assert.Contains(t, out, "Revoking it revokes 3 tenant CAs that it signed, of 2 orgs")
		assert.Contains(t, out, "2 orgs sign with one of them. No other issuing CA is active")
		assert.Contains(t, out, "Nothing was revoked. Run the command again with --yes to revoke.")

		assert.Equal(t, first.Id, f.activeIssuingCA(t).Id)
		assert.Equal(t, caOfA.Id, f.signingCA(t, pkiOrgA).Id)
		assert.Equal(t, caOfB.Id, f.signingCA(t, pkiOrgB).Id)
		for _, anchor := range append(f.anchors(t, pkiOrgA), f.anchors(t, pkiOrgB)...) {
			assert.Nil(t, anchor.RevokedAt)
		}
	})

	second := f.addIssuingCA(t, "station-issuing-g2")

	// the only active issuing CA: the revocations are recorded, and the command fails
	// because the orgs are left without a CA
	t.Run("the active issuing CA", func(t *testing.T) {
		out, err := f.run(t, "issuing-ca", "revoke", "--id", first.Id, "--yes")
		require.ErrorIs(t, err, pki.ErrNoIssuingCA)
		assert.Contains(t, out, "issuing CA "+first.Id+" is revoked")
		assert.Contains(t, out, "tenant CAs revoked now:    3")
		assert.Contains(t, out, "orgs with a new CA:        0")
		assert.Contains(t, out, "orgs without a CA so far:  2")
		assert.NotContains(t, out, "Nothing was revoked")

		assert.Nil(t, f.activeIssuingCA(t))
		assert.Nil(t, f.signingCA(t, pkiOrgA))
		assert.Nil(t, f.signingCA(t, pkiOrgB))
		for _, anchor := range append(f.anchors(t, pkiOrgA), f.anchors(t, pkiOrgB)...) {
			require.NotNil(t, anchor.RevokedAt)
			assert.Equal(t, pkiNow, *anchor.RevokedAt)
		}
	})

	// with another issuing CA active, revoking again finishes the work
	t.Run("again, when another issuing CA is active", func(t *testing.T) {
		f.mustRun(t, "issuing-ca", "activate", "--id", second.Id)

		out := f.mustRun(t, "issuing-ca", "revoke", "--id", first.Id)
		assert.Contains(t, out, "Revoking it revokes 0 tenant CAs that it signed, of 0 orgs")
		assert.Contains(t, out, "It was revoked at 2026-12-01 10:00 UTC")
		assert.Nil(t, f.signingCA(t, pkiOrgA))

		out = f.mustRun(t, "issuing-ca", "revoke", "--id", first.Id, "--yes")
		assert.Contains(t, out, "issuing CA "+first.Id+" was revoked before")
		assert.Contains(t, out, "tenant CAs revoked now:    0")
		assert.Contains(t, out, "orgs with a new CA:        2")
		assert.Contains(t, out, "orgs without a CA so far:  0")

		newOfA, newOfB := f.signingCA(t, pkiOrgA), f.signingCA(t, pkiOrgB)
		require.NotNil(t, newOfA)
		require.NotNil(t, newOfB)
		assert.Equal(t, 3, newOfA.Generation, "a generation is never used again")
		assert.Equal(t, 2, newOfB.Generation)
		assert.Equal(t, second.Id, *newOfA.IssuingCAId)
		assert.Equal(t, second.Id, *newOfB.IssuingCAId)
	})

	t.Run("an issuing CA that is not the active one", func(t *testing.T) {
		g := newPKIFixture(t)
		first, second := g.addIssuingCA(t, "station-issuing-g1"), g.addIssuingCA(t, "station-issuing-g2")
		g.mustRun(t, "issuing-ca", "activate", "--id", first.Id)
		g.mustRun(t, "tenant-ca", "ensure", "--org-id", pkiOrgA)
		g.mustRun(t, "issuing-ca", "activate", "--id", second.Id)
		g.mustRun(t, "tenant-ca", "ensure", "--org-id", pkiOrgB)

		out := g.mustRun(t, "issuing-ca", "revoke", "--id", first.Id)
		assert.Contains(t, out, "Revoking it revokes 1 tenant CA that it signed, of 1 org")
		assert.Contains(t, out, "1 org signs with one of them and gets a new CA under the active issuing CA "+second.Id)

		out = g.mustRun(t, "issuing-ca", "revoke", "--id", first.Id, "--yes")
		assert.Contains(t, out, "issuing CA "+first.Id+" is revoked")
		assert.Contains(t, out, "tenant CAs revoked now:    1")
		assert.Contains(t, out, "orgs with a new CA:        1")
		assert.Contains(t, out, "orgs without a CA so far:  0")
		assert.Equal(t, second.Id, g.activeIssuingCA(t).Id)
		assert.Equal(t, 2, g.signingCA(t, pkiOrgA).Generation)
		// the org of the other issuing CA is not touched
		assert.Equal(t, 1, g.signingCA(t, pkiOrgB).Generation)
	})
}

func TestPKITenantCA(t *testing.T) {
	f := newPKIFixture(t)
	issuing := f.addIssuingCA(t, "station-issuing-g1")
	f.mustRun(t, "issuing-ca", "activate", "--id", issuing.Id)

	assert.Equal(t, "org "+pkiOrgA+" has no CA\n", f.mustRun(t, "tenant-ca", "list", "--org-id", pkiOrgA))

	out := f.mustRun(t, "tenant-ca", "ensure", "--org-id", strings.ToUpper(pkiOrgA))
	first := f.signingCA(t, pkiOrgA)
	require.NotNil(t, first)
	assert.Contains(t, out, "org "+pkiOrgA+" has a new CA")
	assert.Contains(t, out, "id:             "+first.Id)
	assert.Contains(t, out, "generation:     1")
	assert.Contains(t, out, "state:          signing")
	assert.Contains(t, out, "subject:        CN=Station CA acme G1,OU="+pkiOrgA)
	assert.Contains(t, out, "fingerprint:    sha256 "+first.FingerprintSHA256)
	assert.Contains(t, out, "valid until:    2031-11-30 10:00 UTC")
	assert.Contains(t, out, "key reference:  file://"+filepath.Join(f.keyDir, "station-tenant-"+store.OrgPathLabel(pkiOrgA)+"-g1.pem"))

	out = f.mustRun(t, "tenant-ca", "ensure", "--org-id", pkiOrgA)
	assert.Contains(t, out, "org "+pkiOrgA+" has its CA already")
	assert.Contains(t, out, "id:             "+first.Id)
	assert.Len(t, f.anchors(t, pkiOrgA), 1)

	out = f.mustRun(t, "tenant-ca", "rotate", "--org-id", pkiOrgA)
	second := f.signingCA(t, pkiOrgA)
	assert.Equal(t, 2, second.Generation)
	assert.Contains(t, out, "org "+pkiOrgA+" has a new CA")
	assert.Contains(t, out, "id:             "+second.Id)
	assert.Contains(t, out, "The CA that signed before (generation 1, id "+first.Id+") stays trusted until it ends.")

	// a CA that the org uploaded is listed, and is not the platform's to revoke
	uploaded := &store.TrustAnchor{OrgId: pkiOrgA, Kind: store.TrustAnchorUploaded, Label: "own CA",
		CertificatePem: pkitest.NewRoot(t, "Own CA", pkiValid()).Pem}
	require.NoError(t, f.store.AddTrustAnchor(context.Background(), uploaded))

	out = f.mustRun(t, "tenant-ca", "list", "--org-id", pkiOrgA)
	assert.Contains(t, out, "GENERATION")
	assert.Contains(t, out, first.Id+"  platform_intermediate  1           trusted")
	assert.Contains(t, out, second.Id+"  platform_intermediate  2           signing")
	assert.Contains(t, out, uploaded.Id+"  uploaded               -           trusted")

	t.Run("revoke without the confirmation only says what it would do", func(t *testing.T) {
		out := f.mustRun(t, "tenant-ca", "revoke", "--org-id", pkiOrgA, "--anchor-id", second.Id, "--reason", "key lost")
		assert.Contains(t, out, "CA of org "+pkiOrgA)
		assert.Contains(t, out, "id:             "+second.Id)
		assert.Contains(t, out, "Revoking it touches 1 org")
		assert.Contains(t, out, "It is the CA that signs for the org: the org gets the next generation at once.")
		assert.Contains(t, out, "Nothing was revoked. Run the command again with --yes to revoke.")
		assert.Equal(t, second.Id, f.signingCA(t, pkiOrgA).Id)
		assert.Len(t, f.anchors(t, pkiOrgA), 3)
	})

	t.Run("revoke a CA that does not sign any more", func(t *testing.T) {
		out := f.mustRun(t, "tenant-ca", "revoke", "--org-id", pkiOrgA, "--anchor-id", first.Id, "--reason", "key lost", "--yes")
		assert.Contains(t, out, "CA "+first.Id+" of org "+pkiOrgA+" is revoked")
		assert.NotContains(t, out, "has a new CA")
		assert.Equal(t, second.Id, f.signingCA(t, pkiOrgA).Id)
		anchor, err := f.store.GetTrustAnchor(context.Background(), pkiOrgA, first.Id)
		require.NoError(t, err)
		require.NotNil(t, anchor.RevokedAt)
		require.NotNil(t, anchor.RevocationReason)
		assert.Equal(t, "key lost", *anchor.RevocationReason)

		out = f.mustRun(t, "tenant-ca", "revoke", "--org-id", pkiOrgA, "--anchor-id", first.Id, "--reason", "again")
		assert.Contains(t, out, "It was revoked at 2026-12-01 10:00 UTC.")
		out = f.mustRun(t, "tenant-ca", "revoke", "--org-id", pkiOrgA, "--anchor-id", first.Id, "--reason", "again", "--yes")
		assert.Contains(t, out, "CA "+first.Id+" of org "+pkiOrgA+" was revoked before")
		anchor, err = f.store.GetTrustAnchor(context.Background(), pkiOrgA, first.Id)
		require.NoError(t, err)
		assert.Equal(t, "key lost", *anchor.RevocationReason)

		out = f.mustRun(t, "tenant-ca", "list", "--org-id", pkiOrgA)
		assert.Contains(t, out, first.Id+"  platform_intermediate  1           revoked")
	})

	t.Run("revoke the CA that signs", func(t *testing.T) {
		out := f.mustRun(t, "tenant-ca", "revoke", "--org-id", pkiOrgA, "--anchor-id", second.Id, "--reason", "key lost", "--yes")
		third := f.signingCA(t, pkiOrgA)
		require.NotNil(t, third)
		assert.Equal(t, 3, third.Generation)
		assert.Contains(t, out, "CA "+second.Id+" of org "+pkiOrgA+" is revoked")
		assert.Contains(t, out, "org "+pkiOrgA+" has a new CA")
		assert.Contains(t, out, "id:             "+third.Id)
		assert.Contains(t, out, "generation:     3")
	})

	t.Run("revoke refuses", func(t *testing.T) {
		signing := f.signingCA(t, pkiOrgA)
		cases := []struct {
			name string
			args []string
			want string
		}{
			{"a CA that the org uploaded", []string{"--org-id", pkiOrgA, "--anchor-id", uploaded.Id, "--reason", "r", "--yes"},
				"CA " + uploaded.Id + " was uploaded by org " + pkiOrgA},
			{"a CA of another org", []string{"--org-id", pkiOrgB, "--anchor-id", signing.Id, "--reason", "r", "--yes"},
				"org " + pkiOrgB + " has no CA " + signing.Id},
			{"an id that is none", []string{"--org-id", pkiOrgA, "--anchor-id", "none", "--reason", "r", "--yes"},
				"org " + pkiOrgA + " has no CA none"},
			{"an org id that is none", []string{"--org-id", "acme", "--anchor-id", signing.Id, "--reason", "r", "--yes"},
				"CA " + signing.Id + " of org acme"},
			{"no reason", []string{"--org-id", pkiOrgA, "--anchor-id", signing.Id, "--yes"},
				`required flag(s) "reason" not set`},
			{"an empty reason", []string{"--org-id", pkiOrgA, "--anchor-id", signing.Id, "--reason", " ", "--yes"},
				"--reason: say why the CA is revoked"},
			{"no CA", []string{"--org-id", pkiOrgA, "--reason", "r", "--yes"},
				`required flag(s) "anchor-id" not set`},
		}
		for _, tc := range cases {
			out, err := f.run(t, append([]string{"tenant-ca", "revoke"}, tc.args...)...)
			require.ErrorContains(t, err, tc.want, tc.name)
			assert.NotContains(t, out, " is revoked\n", tc.name)
		}
		assert.Equal(t, signing.Id, f.signingCA(t, pkiOrgA).Id)
		anchor, err := f.store.GetTrustAnchor(context.Background(), pkiOrgA, uploaded.Id)
		require.NoError(t, err)
		assert.Nil(t, anchor.RevokedAt)
	})

	t.Run("an org that is no tenant", func(t *testing.T) {
		for _, command := range []string{"ensure", "rotate"} {
			out, err := f.run(t, "tenant-ca", command, "--org-id", pkiOrgC)
			require.ErrorIs(t, err, store.ErrNotFound, command)
			require.ErrorContains(t, err, "is not a tenant", command)
			assert.Empty(t, out)

			_, err = f.run(t, "tenant-ca", command, "--org-id", "acme")
			require.Error(t, err, command)
			_, err = f.run(t, "tenant-ca", command)
			require.ErrorContains(t, err, `required flag(s) "org-id" not set`, command)
		}
		assert.Empty(t, f.anchors(t, pkiOrgC))
	})

	// the last signing CA of an org is revoked while no issuing CA is active: the
	// revocation is recorded and the command says that the org has no CA
	t.Run("revoke without an issuing CA", func(t *testing.T) {
		f.mustRun(t, "tenant-ca", "ensure", "--org-id", pkiOrgB)
		caOfB := f.signingCA(t, pkiOrgB)
		_, err := f.store.RevokePlatformIssuingCA(context.Background(), issuing.Id, pkiNow)
		require.NoError(t, err)

		out, err := f.run(t, "tenant-ca", "revoke", "--org-id", pkiOrgB, "--anchor-id", caOfB.Id, "--reason", "key lost", "--yes")
		require.ErrorIs(t, err, pki.ErrNoIssuingCA)
		require.ErrorContains(t, err, "the intermediate is revoked, the next generation is not created yet")
		assert.Contains(t, out, "CA "+caOfB.Id+" of org "+pkiOrgB+" is revoked")
		assert.NotContains(t, out, "has a new CA")
		assert.Nil(t, f.signingCA(t, pkiOrgB))

		_, err = f.run(t, "tenant-ca", "ensure", "--org-id", pkiOrgB)
		require.ErrorIs(t, err, pki.ErrNoIssuingCA)
		_, err = f.run(t, "tenant-ca", "rotate", "--org-id", pkiOrgB)
		require.ErrorIs(t, err, pki.ErrNoIssuingCA)
	})
}

func TestPKIParseSubject(t *testing.T) {
	accepted := map[string]pkix.Name{
		"CN=Station Issuing CA G2":            {CommonName: "Station Issuing CA G2"},
		"CN=Station Issuing CA G2,O=Example":  {CommonName: "Station Issuing CA G2", Organization: []string{"Example"}},
		" cn = Station Issuing CA , o = Ex ":  {CommonName: "Station Issuing CA", Organization: []string{"Ex"}},
		`O=Example\, Inc.,CN=Issuing`:         {CommonName: "Issuing", Organization: []string{"Example, Inc."}},
		`CN=A\+B\=C\\D`:                       {CommonName: `A+B=C\D`},
		"CN=a=b":                              {CommonName: "a=b"},
		"CN=Issuing,OU=PKI,OU=Stations,C=DE":  {CommonName: "Issuing", OrganizationalUnit: []string{"PKI", "Stations"}, Country: []string{"DE"}},
		"CN=Issuing,L=Berlin,ST=Berlin,O=Örg": {CommonName: "Issuing", Locality: []string{"Berlin"}, Province: []string{"Berlin"}, Organization: []string{"Örg"}},
	}
	for subject, want := range accepted {
		got, err := parseSubject(subject)
		require.NoError(t, err, subject)
		assert.Equal(t, want, got, subject)
	}

	refused := map[string]string{
		"":                                     "is empty",
		"  ":                                   "is empty",
		"Station Issuing CA":                   `"Station Issuing CA" is no attribute`,
		"O=Example":                            "has no CN",
		"CN=":                                  "the attribute CN has no value",
		"CN=a,":                                `"" is no attribute`,
		"CN=a,,O=b":                            `"" is no attribute`,
		"=a":                                   "an attribute has no type",
		"CN=a,CN=b":                            "has more than one CN",
		"CN=a,C=DE,C=NL":                       "has more than one C",
		"CN=a,C=Germany":                       "the country (C) is a code of two capital letters",
		"CN=a,C=de":                            "the country (C) is a code of two capital letters",
		"CN=a,DC=example":                      "the attribute type DC is not known",
		"CN=a+O=b":                             "a plus sign joins two attributes",
		"C+N=a":                                "a plus sign is not allowed in the type of an attribute",
		`C\N=a`:                                "a backslash is only allowed in the value of an attribute",
		`CN=a\`:                                "ends with a backslash",
		"CN=a\nb":                              "holds a control character",
		"CN=" + strings.Repeat("x", 65):        "the value of the attribute CN has more than 64 characters",
		"CN=a,O=" + string([]byte{0xff, 0xfe}): "is no text",
	}
	for subject, want := range refused {
		_, err := parseSubject(subject)
		require.ErrorContains(t, err, want, subject)
	}
}

// A command with a typing mistake in it did not do what was asked: it fails.
func TestPKICommandLine(t *testing.T) {
	f := newPKIFixture(t)

	for _, args := range [][]string{
		{"issuing-ca", "revok", "--id", "x"},
		{"issuing-ca", "revok"},
		{"tenant-ca", "ensur"},
		{"bootstrap"},
		{"issuing-ca", "list", "more"},
		{"tenant-ca", "ensure", "--org", pkiOrgA},
		{"dev-bootstrap", "--dir", t.TempDir(), "more"},
	} {
		_, err := f.run(t, args...)
		require.Error(t, err, args)
	}
	assert.Empty(t, f.issuingCAs(t))

	// the groups say what they have
	for _, args := range [][]string{{}, {"issuing-ca"}, {"tenant-ca"}} {
		out := f.mustRun(t, args...)
		assert.Contains(t, out, "Available Commands:", args)
	}
	out := f.mustRun(t, "issuing-ca", "--help")
	assert.Contains(t, out, "create-csr")
	assert.Contains(t, out, "station-issuing-g2")

	// the command is one of the manager
	found, _, err := rootCmd.Find([]string{"pki", "tenant-ca", "revoke"})
	require.NoError(t, err)
	assert.Equal(t, "manager pki tenant-ca revoke", found.CommandPath())
}

// A write that fails is the error of a command that did its work.
func TestPKICommandsReportAnOutputThatFails(t *testing.T) {
	f := newPKIFixture(t)
	env := f.env(failingWriter{})
	require.NoError(t, env.listIssuingCAs(context.Background()))
	require.ErrorContains(t, env.outErr, "the terminal is gone")

	cmd := newPKICmd(func(_ context.Context, _ io.Writer) (*pkiEnv, func(), error) {
		return f.env(failingWriter{}), func() {}, nil
	})
	cmd.SetArgs([]string{"issuing-ca", "list"})
	cmd.SetOut(io.Discard)
	cmd.SetErr(io.Discard)
	require.ErrorContains(t, cmd.Execute(), "the terminal is gone")
}

type failingWriter struct{}

func (failingWriter) Write([]byte) (int, error) {
	return 0, errors.New("the terminal is gone")
}

// The commands work on the PostgreSQL storage of the manager, and on nothing else.
func TestPKICommandsNeedTheConfigOfTheManager(t *testing.T) {
	previous := pkiConfigFile
	t.Cleanup(func() { pkiConfigFile = previous })

	t.Run("a config file that is not there", func(t *testing.T) {
		pkiConfigFile = filepath.Join(t.TempDir(), "none.toml")
		env, closeEnv, err := openPKIEnv(context.Background(), io.Discard)
		require.Error(t, err)
		assert.Nil(t, env)
		assert.Nil(t, closeEnv)
	})

	t.Run("a config that the manager does not start with", func(t *testing.T) {
		pkiConfigFile = writeFile(t, "config.toml", "[api.auth]\nmode = \"jwt\"\n")
		env, closeEnv, err := openPKIEnv(context.Background(), io.Discard)
		require.ErrorContains(t, err, "JWKSURL")
		assert.Nil(t, env)
		assert.Nil(t, closeEnv)
	})

	t.Run("a storage that is not PostgreSQL", func(t *testing.T) {
		t.Setenv("ENVIRONMENT", "dev")
		pkiConfigFile = writeFile(t, "config.toml", "[api.auth]\nmode = \"dev\"\n\n[storage]\ntype = \"in_memory\"\n")
		env, closeEnv, err := openPKIEnv(context.Background(), io.Discard)
		require.ErrorContains(t, err, "the pki commands need the postgres storage")
		assert.Nil(t, env)
		assert.Nil(t, closeEnv)

		// and so says the command of the manager
		rootCmd.SetArgs([]string{"pki", "issuing-ca", "list", "--config-file", pkiConfigFile})
		rootCmd.SetOut(io.Discard)
		rootCmd.SetErr(io.Discard)
		t.Cleanup(func() {
			rootCmd.SetArgs(nil)
			rootCmd.SetOut(nil)
			rootCmd.SetErr(nil)
		})
		require.ErrorContains(t, rootCmd.Execute(), "the pki commands need the postgres storage")
	})
}
