// SPDX-License-Identifier: Apache-2.0

package internalapi_test

import (
	"context"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/thoughtworks/maeve-csms/manager/internalapi"
	"github.com/thoughtworks/maeve-csms/manager/pki"
	"github.com/thoughtworks/maeve-csms/manager/pki/pkitest"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/store/inmemory"
	"github.com/thoughtworks/maeve-csms/manager/tenancy"
	"k8s.io/utils/clock"
)

func trustUrl(orgId string) string {
	return "/tenants/" + orgId + "/trust"
}

// stationPKI is the upper part of the station PKI of a test: the offline root and the
// issuing CA below it, which signs the intermediates of every tenant.
type stationPKI struct {
	engine  *inmemory.Store
	root    *pkitest.Certificate
	issuing *pkitest.Certificate
	ca      *store.PlatformIssuingCA
	// added counts the anchors of the test: each is created a second after the one before
	added int
}

func newStationPKI(t *testing.T, engine *inmemory.Store) *stationPKI {
	t.Helper()
	root := pkitest.NewRoot(t, "Station Root")
	issuing := root.NewCA(t, "Station Issuing CA")
	ca := &store.PlatformIssuingCA{
		CertificatePem:     issuing.Pem,
		RootCertificatePem: root.Pem,
		KeyRef:             "vault-transit://transit/station-issuing-g1?version=1",
	}
	require.NoError(t, engine.AddPlatformIssuingCA(context.Background(), ca))
	return &stationPKI{engine: engine, root: root, issuing: issuing, ca: ca}
}

// createdAt gives the anchors of a test the order in which the test adds them.
func (p *stationPKI) createdAt() time.Time {
	p.added++
	return time.Date(2026, 1, 1, 0, 0, p.added, 0, time.UTC)
}

// intermediate stores the intermediate of a generation of an org and returns its
// certificate with the record.
func (p *stationPKI) intermediate(t *testing.T, orgId string, generation int, opts ...pkitest.Option) (*pkitest.Certificate, *store.TrustAnchor) {
	t.Helper()
	cert := p.issuing.NewCA(t, "Tenant CA", opts...)
	keyRef := "vault-transit://transit/tenant-" + orgId + "-g" + string(rune('0'+generation)) + "?version=1"
	anchor := &store.TrustAnchor{
		OrgId:          orgId,
		Kind:           store.TrustAnchorPlatformIntermediate,
		Label:          "Generation",
		CertificatePem: cert.Pem,
		KeyRef:         &keyRef,
		IssuingCAId:    &p.ca.Id,
		ChainPem:       p.issuing.Pem,
		Generation:     generation,
		CreatedAt:      p.createdAt(),
	}
	require.NoError(t, p.engine.AddTrustAnchor(context.Background(), anchor))
	return cert, anchor
}

// uploaded stores a CA certificate that an org uploaded and returns the record.
func (p *stationPKI) uploaded(t *testing.T, orgId string, cert *pkitest.Certificate) *store.TrustAnchor {
	t.Helper()
	anchor := &store.TrustAnchor{OrgId: orgId, Kind: store.TrustAnchorUploaded, Label: "Own CA", CertificatePem: cert.Pem, CreatedAt: p.createdAt()}
	require.NoError(t, p.engine.AddTrustAnchor(context.Background(), anchor))
	return anchor
}

// issue records a certificate that the intermediate issued to a station of its org.
func (p *stationPKI) issue(t *testing.T, issuer *store.TrustAnchor, leaf *pkitest.Certificate) string {
	t.Helper()
	serial := pki.SerialHex(leaf.Cert)
	require.NoError(t, p.engine.RecordIssuedCertificate(context.Background(), &store.IssuedCertificate{
		OrgId:                   issuer.OrgId,
		SerialNumber:            serial,
		IssuerFingerprintSHA256: issuer.FingerprintSHA256,
		StationKey:              leaf.Cert.Subject.CommonName,
		FingerprintSHA256:       pki.FingerprintSHA256(leaf.Cert),
		NotBefore:               leaf.Cert.NotBefore,
		NotAfter:                leaf.Cert.NotAfter,
	}))
	return serial
}

func (p *stationPKI) revoke(t *testing.T, orgId, serial string) {
	t.Helper()
	revoked, err := p.engine.RevokeIssuedCertificate(context.Background(), orgId, serial, "key compromise", "user:alice", time.Now())
	require.NoError(t, err)
	require.True(t, revoked)
}

func anchorJSON(anchor *store.TrustAnchor) string {
	body, _ := json.Marshal(map[string]string{
		"id":                anchor.Id,
		"kind":              string(anchor.Kind),
		"fingerprintSha256": anchor.FingerprintSHA256,
		"pem":               anchor.CertificatePem,
	})
	return string(body)
}

func trustOf(t *testing.T, handler http.Handler, orgId string) internalapi.TenantTrustResponse {
	t.Helper()
	status, body := get(t, handler, trustUrl(orgId))
	require.Equal(t, http.StatusOK, status, body)
	var resp internalapi.TenantTrustResponse
	require.NoError(t, json.Unmarshal([]byte(body), &resp))
	return resp
}

// pool is what a gateway makes of the anchors of an answer: every anchor is a root.
func pool(t *testing.T, resp internalapi.TenantTrustResponse) *x509.CertPool {
	t.Helper()
	roots := x509.NewCertPool()
	for _, anchor := range resp.Anchors {
		block, rest := pem.Decode([]byte(anchor.Pem))
		require.NotNil(t, block, "the anchor is one PEM block")
		require.Equal(t, "CERTIFICATE", block.Type)
		require.Empty(t, strings.TrimSpace(string(rest)))
		cert, err := x509.ParseCertificate(block.Bytes)
		require.NoError(t, err)
		roots.AddCert(cert)
	}
	return roots
}

// verify checks the certificate of a station as a gateway does: against the anchors of
// the org, with the certificates that the station presents besides its own.
func verify(roots *x509.CertPool, leaf *pkitest.Certificate, presented ...*pkitest.Certificate) error {
	intermediates := x509.NewCertPool()
	for _, cert := range presented {
		intermediates.AddCert(cert.Cert)
	}
	_, err := leaf.Cert.Verify(x509.VerifyOptions{
		Roots:         roots,
		Intermediates: intermediates,
		KeyUsages:     []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	})
	return err
}

func TestTenantTrust(t *testing.T) {
	handler, engine := multiTenantHandler(t)
	p := newStationPKI(t, engine)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)

	// tenant A: an intermediate that a newer one replaced, the one that signs, a revoked
	// one, and of its own CAs one in use, an expired one, a revoked one and one that is
	// not valid yet
	g1Cert, g1 := p.intermediate(t, orgA, 1)
	g2Cert, g2 := p.intermediate(t, orgA, 2)
	require.NoError(t, engine.SetSigningIntermediate(ctx, orgA, g2.Id))
	g3Cert, g3 := p.intermediate(t, orgA, 3)
	ownCA := pkitest.NewRoot(t, "Depot CA")
	own := p.uploaded(t, orgA, ownCA)
	expired := p.uploaded(t, orgA, pkitest.NewRoot(t, "Old Depot CA", pkitest.Validity(now.AddDate(-2, 0, 0), now.Add(-time.Hour))))
	revokedCA := p.uploaded(t, orgA, pkitest.NewRoot(t, "Lost Depot CA"))
	notYet := p.uploaded(t, orgA, pkitest.NewRoot(t, "Next Depot CA", pkitest.Validity(now.AddDate(0, 1, 0), now.AddDate(2, 0, 0))))
	// tenant B: an intermediate and a CA of its own
	bCert, b := p.intermediate(t, orgB, 1)
	bOwn := p.uploaded(t, orgB, pkitest.NewRoot(t, "Site CA"))

	// certificates of the stations: of A a revoked one, one that is in use, one that was
	// revoked and has expired, and one of the intermediate that is revoked afterwards
	revokedLeaf := g1Cert.NewLeaf(t, "CP001", pkitest.Serial(new(big.Int).SetBytes([]byte{0x00, 0x00, 0x1A, 0x2B})))
	revokedSerial := p.issue(t, g1, revokedLeaf)
	require.Equal(t, "1a2b", revokedSerial, "lowercase hex without leading zeros")
	p.revoke(t, orgA, revokedSerial)
	goodLeaf := g2Cert.NewLeaf(t, "CP002")
	p.issue(t, g2, goodLeaf)
	expiredLeaf := g1Cert.NewLeaf(t, "CP003", pkitest.Validity(now.AddDate(-1, 0, 0), now.Add(-time.Hour)))
	p.revoke(t, orgA, p.issue(t, g1, expiredLeaf))
	g3Leaf := g3Cert.NewLeaf(t, "CP004", pkitest.Serial(big.NewInt(0xABCDEF)))
	p.revoke(t, orgA, p.issue(t, g3, g3Leaf))
	// of B: the same serial number as the revoked one of A, not revoked, and a revoked one
	bLeaf := bCert.NewLeaf(t, "CP001", pkitest.Serial(big.NewInt(0x1A2B)))
	p.issue(t, b, bLeaf)
	bRevokedLeaf := bCert.NewLeaf(t, "CP009", pkitest.Serial(big.NewInt(0xB0B)))
	p.revoke(t, orgB, p.issue(t, b, bRevokedLeaf))

	for _, revoke := range []*store.TrustAnchor{g3, revokedCA} {
		done, err := engine.RevokeTrustAnchor(ctx, orgA, revoke.Id, "compromised", time.Now())
		require.NoError(t, err)
		require.True(t, done)
	}

	t.Run("the anchors and the revoked certificates of the org", func(t *testing.T) {
		rr := httptest.NewRecorder()
		handler.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, trustUrl(orgA), nil))
		require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
		assert.Equal(t, "application/json", rr.Header().Get("Content-Type"))
		assert.Equal(t, "no-store", rr.Header().Get("Cache-Control"))
		// in the order in which the anchors were added; the revoked certificates by
		// serial number
		assert.JSONEq(t, `{
			"orgId": "`+orgA+`",
			"anchors": [`+anchorJSON(g1)+`, `+anchorJSON(g2)+`, `+anchorJSON(own)+`, `+anchorJSON(notYet)+`],
			"revoked": [
				{"serialNumber": "1a2b", "issuerFingerprintSha256": "`+g1.FingerprintSHA256+`"},
				{"serialNumber": "abcdef", "issuerFingerprintSha256": "`+g3.FingerprintSHA256+`"}
			]
		}`, rr.Body.String())

		body := rr.Body.String()
		for name, secret := range map[string]string{
			"a key reference":                   "vault-transit",
			"the word":                          "keyRef",
			"the issuing CA":                    jsonText(t, p.issuing.Pem),
			"the root":                          jsonText(t, p.root.Pem),
			"the revoked intermediate":          jsonText(t, g3.CertificatePem),
			"the expired CA":                    expired.FingerprintSHA256,
			"the revoked CA":                    revokedCA.FingerprintSHA256,
			"the intermediate of the other org": b.FingerprintSHA256,
			"the CA of the other org":           bOwn.FingerprintSHA256,
		} {
			assert.NotContains(t, body, secret, name)
		}
		var resp internalapi.TenantTrustResponse
		require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &resp))
		// the revoked intermediate is no anchor; it is still named as the issuer of the
		// certificate that was revoked before it
		for _, anchor := range resp.Anchors {
			assert.NotEqual(t, g3.FingerprintSHA256, anchor.FingerprintSHA256)
		}
		// not the revoked certificate of the other org, nor the expired one
		for _, revoked := range resp.Revoked {
			assert.NotEqual(t, pki.SerialHex(bRevokedLeaf.Cert), revoked.SerialNumber)
			assert.NotEqual(t, pki.SerialHex(expiredLeaf.Cert), revoked.SerialNumber)
		}
	})

	t.Run("the other org has its own", func(t *testing.T) {
		status, body := get(t, handler, trustUrl(orgB))
		require.Equal(t, http.StatusOK, status, body)
		assert.JSONEq(t, `{
			"orgId": "`+orgB+`",
			"anchors": [`+anchorJSON(b)+`, `+anchorJSON(bOwn)+`],
			"revoked": [{"serialNumber": "b0b", "issuerFingerprintSha256": "`+b.FingerprintSHA256+`"}]
		}`, body)
	})

	t.Run("the forms that the gateway computes for itself", func(t *testing.T) {
		resp := trustOf(t, handler, orgA)
		require.Len(t, resp.Anchors, 4)
		for _, anchor := range resp.Anchors {
			block, _ := pem.Decode([]byte(anchor.Pem))
			require.NotNil(t, block)
			// the SHA-256 of the DER bytes in lowercase hex
			sum := sha256.Sum256(block.Bytes)
			assert.Equal(t, hex.EncodeToString(sum[:]), anchor.FingerprintSHA256)
			assert.Regexp(t, `^[0-9a-f]{64}$`, anchor.FingerprintSHA256)
			assert.True(t, strings.HasPrefix(anchor.Pem, "-----BEGIN CERTIFICATE-----\n"))
			assert.True(t, strings.HasSuffix(anchor.Pem, "-----END CERTIFICATE-----\n"))
		}
		require.Len(t, resp.Revoked, 2)
		// the serial number in lowercase hex without leading zeros, and the fingerprint of
		// the certificate that signed the revoked one
		assert.Equal(t, revokedLeaf.Cert.SerialNumber.Text(16), resp.Revoked[0].SerialNumber)
		issuer := sha256.Sum256(g1Cert.Cert.Raw)
		assert.Equal(t, hex.EncodeToString(issuer[:]), resp.Revoked[0].IssuerFingerprintSHA256)
		for _, revoked := range resp.Revoked {
			assert.Regexp(t, `^[1-9a-f][0-9a-f]{0,39}$`, revoked.SerialNumber)
			assert.Regexp(t, `^[0-9a-f]{64}$`, revoked.IssuerFingerprintSHA256)
		}
	})

	t.Run("a chain is trusted only by the org of its anchor", func(t *testing.T) {
		rootsOfA := pool(t, trustOf(t, handler, orgA))
		rootsOfB := pool(t, trustOf(t, handler, orgB))
		// a station presents its certificate, its intermediate and the issuing CA

		// the intermediate that signs, and the one before it
		assert.NoError(t, verify(rootsOfA, goodLeaf, g2Cert, p.issuing))
		assert.NoError(t, verify(rootsOfA, revokedLeaf, g1Cert, p.issuing), "the chain holds: the serial number says that it is revoked")
		// the own CA of the org
		assert.NoError(t, verify(rootsOfA, ownCA.NewLeaf(t, "CP005")))
		// a revoked intermediate, although the issuing CA and the root are those of every org
		assert.Error(t, verify(rootsOfA, g3Leaf, g3Cert, p.issuing, p.root))
		// the certificate of a station of the other org, and the other way round
		assert.Error(t, verify(rootsOfA, bLeaf, bCert, p.issuing, p.root))
		assert.Error(t, verify(rootsOfB, goodLeaf, g2Cert, p.issuing, p.root))
		assert.NoError(t, verify(rootsOfB, bLeaf, bCert, p.issuing))
	})

	t.Run("the org id in upper case", func(t *testing.T) {
		resp := trustOf(t, handler, strings.ToUpper(orgA))
		assert.Equal(t, orgA, resp.OrgId)
		assert.Len(t, resp.Anchors, 4)
	})
}

// jsonText returns a text as it stands in a JSON document, without the quotes.
func jsonText(t *testing.T, text string) string {
	t.Helper()
	encoded, err := json.Marshal(text)
	require.NoError(t, err)
	return strings.Trim(string(encoded), `"`)
}

func TestTenantTrustOfAnOrgWithoutAnchorsHasEmptyLists(t *testing.T) {
	handler, engine := multiTenantHandler(t)
	p := newStationPKI(t, engine)
	// another org has anchors and a revoked certificate
	cert, anchor := p.intermediate(t, orgB, 1)
	p.revoke(t, orgB, p.issue(t, anchor, cert.NewLeaf(t, "CP001")))

	for name, orgId := range map[string]string{
		"a tenant without anchors":    orgA,
		"an org that is not a tenant": orgC,
		"the nil UUID":                "00000000-0000-0000-0000-000000000000",
	} {
		t.Run(name, func(t *testing.T) {
			status, body := get(t, handler, trustUrl(orgId))
			require.Equal(t, http.StatusOK, status, body)
			// arrays, never null: the gateway reads two lists
			assert.Equal(t, `{"orgId":"`+orgId+`","anchors":[],"revoked":[]}`, strings.TrimSpace(body))
		})
	}

	t.Run("an org with expired and revoked anchors only", func(t *testing.T) {
		now := time.Now()
		p.uploaded(t, orgA, pkitest.NewRoot(t, "Old CA", pkitest.Validity(now.AddDate(-2, 0, 0), now.Add(-time.Minute))))
		_, revoked := p.intermediate(t, orgA, 1)
		done, err := engine.RevokeTrustAnchor(context.Background(), orgA, revoked.Id, "", now)
		require.NoError(t, err)
		require.True(t, done)

		status, body := get(t, handler, trustUrl(orgA))
		require.Equal(t, http.StatusOK, status, body)
		assert.Equal(t, `{"orgId":"`+orgA+`","anchors":[],"revoked":[]}`, strings.TrimSpace(body))
	})
}

// The charge stations of a suspended or cancelled tenant keep connecting and charging:
// what their certificates are checked against does not depend on the status of the
// tenant.
func TestTenantTrustOfASuspendedTenantIsTheSame(t *testing.T) {
	ctx := context.Background()
	_, engine := multiTenantHandler(t)
	p := newStationPKI(t, engine)
	cert, anchor := p.intermediate(t, orgB, 1)
	p.uploaded(t, orgB, pkitest.NewRoot(t, "Site CA"))
	p.revoke(t, orgB, p.issue(t, anchor, cert.NewLeaf(t, "CP001")))
	leaf := cert.NewLeaf(t, "CP002")

	newHandler := func() http.Handler {
		// a new handler: the resolver keeps a tenant for a while
		resolver := &tenancy.Resolver{Mode: tenancy.ModeMulti, Tenants: engine, Stations: engine}
		return internalapi.NewHandler(resolver, engine)
	}
	status, active := get(t, newHandler(), trustUrl(orgB))
	require.Equal(t, http.StatusOK, status, active)
	var resp internalapi.TenantTrustResponse
	require.NoError(t, json.Unmarshal([]byte(active), &resp))
	require.Len(t, resp.Anchors, 2)
	require.Len(t, resp.Revoked, 1)

	for _, tenantStatus := range []store.TenantStatus{store.TenantStatusSuspended, store.TenantStatusCancelled} {
		found, err := engine.SetTenantStatus(ctx, orgB, tenantStatus)
		require.NoError(t, err)
		require.True(t, found)
		handler := newHandler()

		status, body := get(t, handler, trustUrl(orgB))
		require.Equal(t, http.StatusOK, status, "%s: %s", tenantStatus, body)
		assert.JSONEq(t, active, body, tenantStatus)
		// and a station of the tenant is still let in
		assert.NoError(t, verify(pool(t, trustOf(t, handler, orgB)), leaf, cert, p.issuing), tenantStatus)
	}
}

func TestTenantTrustInSingleMode(t *testing.T) {
	engine := inmemory.NewStore(clock.RealClock{})
	p := newStationPKI(t, engine)
	own := p.uploaded(t, defaultOrg, pkitest.NewRoot(t, "Site CA"))
	resolver := &tenancy.Resolver{Mode: tenancy.ModeSingle, Stations: engine, DefaultOrgId: defaultOrg}
	handler := internalapi.NewHandler(resolver, engine)

	// the org of the lookup is the org that the station-auth lookup answered
	status, body := get(t, handler, trustUrl(defaultOrg))
	require.Equal(t, http.StatusOK, status, body)
	assert.JSONEq(t, `{"orgId": "`+defaultOrg+`", "anchors": [`+anchorJSON(own)+`], "revoked": []}`, body)

	// without anchors the gateway falls back to its own trusted certificates
	status, body = get(t, handler, trustUrl(orgA))
	require.Equal(t, http.StatusOK, status, body)
	assert.Equal(t, `{"orgId":"`+orgA+`","anchors":[],"revoked":[]}`, strings.TrimSpace(body))
}

func TestTenantTrustBadRequest(t *testing.T) {
	handler, _ := multiTenantHandler(t)

	for name, orgId := range map[string]string{
		"not a UUID":             "tenant-a",
		"an org key":             "aaaa",
		"a UUID without hyphens": strings.ReplaceAll(orgA, "-", ""),
		"a UUID as a URN":        "urn:uuid:" + orgA,
		"a UUID in braces":       "%7B" + orgA + "%7D",
		"a UUID with a space":    orgA + "%20",
		"a UUID cut short":       orgA[:35],
		"nothing":                "",
	} {
		t.Run(name, func(t *testing.T) {
			status, body := get(t, handler, trustUrl(orgId))
			assert.Equal(t, http.StatusBadRequest, status)
			assert.JSONEq(t, `{"status":"Bad Request","error":"orgId: a UUID is required"}`, body)
		})
	}
}

// withoutTrustStore is an engine whose storage keeps no station PKI.
type withoutTrustStore struct {
	store.Engine
	// revokedOnly leaves the anchors to the engine
	revokedOnly bool
}

func (e withoutTrustStore) ListTrustAnchors(ctx context.Context, orgId string) ([]*store.TrustAnchor, error) {
	if e.revokedOnly {
		return e.Engine.ListTrustAnchors(ctx, orgId)
	}
	return nil, store.ErrNotImplemented
}

func (withoutTrustStore) ListRevokedCertificates(context.Context, string, time.Time) ([]*store.IssuedCertificate, error) {
	return nil, store.ErrNotImplemented
}

func TestTenantTrustWithoutATrustStoreIsNotImplemented(t *testing.T) {
	_, engine := multiTenantHandler(t)

	for name, without := range map[string]store.Engine{
		"no trust store":                  withoutTrustStore{Engine: engine},
		"no register of the certificates": withoutTrustStore{Engine: engine, revokedOnly: true},
	} {
		t.Run(name, func(t *testing.T) {
			resolver := &tenancy.Resolver{Mode: tenancy.ModeMulti, Tenants: engine, Stations: engine}
			handler := internalapi.NewHandler(resolver, without)

			status, body := get(t, handler, trustUrl(orgA))
			assert.Equal(t, http.StatusNotImplemented, status)
			assert.JSONEq(t, `{"status":"Not Implemented","error":"no_trust_store"}`, body)
			// the other lookups are not affected
			status, _ = get(t, handler, stationAuthUrl("a.example", "CP001"))
			assert.Equal(t, http.StatusOK, status)
		})
	}
}

// failingTrustStore fails the reads of the trust lookup.
type failingTrustStore struct {
	store.Engine
	anchorsErr error
	revokedErr error
}

func (e failingTrustStore) ListTrustAnchors(ctx context.Context, orgId string) ([]*store.TrustAnchor, error) {
	if e.anchorsErr != nil {
		return nil, e.anchorsErr
	}
	return e.Engine.ListTrustAnchors(ctx, orgId)
}

func (e failingTrustStore) ListRevokedCertificates(ctx context.Context, orgId string, now time.Time) ([]*store.IssuedCertificate, error) {
	if e.revokedErr != nil {
		return nil, e.revokedErr
	}
	return e.Engine.ListRevokedCertificates(ctx, orgId, now)
}

func TestTenantTrustFailsWithoutDetails(t *testing.T) {
	_, engine := multiTenantHandler(t)
	p := newStationPKI(t, engine)
	p.intermediate(t, orgA, 1)
	down := errors.New("pq: password authentication failed for user maeve")

	// not an answer with the anchors only: without the revoked certificates the gateway
	// would let a revoked certificate in
	for name, failing := range map[string]store.Engine{
		"the anchors cannot be read":              failingTrustStore{Engine: engine, anchorsErr: down},
		"the revoked certificates cannot be read": failingTrustStore{Engine: engine, revokedErr: down},
	} {
		t.Run(name, func(t *testing.T) {
			resolver := &tenancy.Resolver{Mode: tenancy.ModeMulti, Tenants: engine, Stations: engine}
			status, body := get(t, internalapi.NewHandler(resolver, failing), trustUrl(orgA))
			assert.Equal(t, http.StatusInternalServerError, status)
			assert.JSONEq(t, `{"status":"Internal Server Error"}`, body)
		})
	}
}

func TestTenantTrustIsOnlyRead(t *testing.T) {
	handler, _ := multiTenantHandler(t)

	for _, method := range []string{http.MethodPost, http.MethodPut, http.MethodDelete, http.MethodPatch} {
		rr := httptest.NewRecorder()
		handler.ServeHTTP(rr, httptest.NewRequest(method, trustUrl(orgA), nil))
		assert.Equal(t, http.StatusMethodNotAllowed, rr.Code, method)
	}
	for _, target := range []string{"/tenants/" + orgA, "/tenants/" + orgA + "/", trustUrl(orgA) + "/anchors", "/tenants/trust", "/trust"} {
		rr := httptest.NewRecorder()
		handler.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, target, nil))
		assert.Equal(t, http.StatusNotFound, rr.Code, target)
	}
}
