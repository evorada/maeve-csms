// SPDX-License-Identifier: Apache-2.0

package registry_test

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/thoughtworks/maeve-csms/gateway/registry"
)

const trustOrgId = "0193b2c4-0000-7000-8000-000000000001"

// generateCA returns a self-signed CA certificate.
func generateCA(t *testing.T, commonName string) *x509.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	serialNumber, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 120))
	require.NoError(t, err)
	template := &x509.Certificate{
		SerialNumber:          serialNumber,
		Subject:               pkix.Name{CommonName: commonName},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	require.NoError(t, err)
	cert, err := x509.ParseCertificate(der)
	require.NoError(t, err)
	return cert
}

func pemOf(cert *x509.Certificate) string {
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Raw}))
}

// trustAnswer is the answer of the manager to a trust lookup.
type trustAnswer struct {
	OrgId   string          `json:"orgId"`
	Anchors []trustAnchor   `json:"anchors"`
	Revoked []revokedAnswer `json:"revoked"`
}

type trustAnchor struct {
	Id                string `json:"id"`
	Kind              string `json:"kind"`
	FingerprintSHA256 string `json:"fingerprintSha256"`
	Pem               string `json:"pem"`
}

type revokedAnswer struct {
	SerialNumber            string `json:"serialNumber"`
	IssuerFingerprintSHA256 string `json:"issuerFingerprintSha256"`
}

func (a trustAnswer) json(t *testing.T) string {
	t.Helper()
	body, err := json.Marshal(a)
	require.NoError(t, err)
	return string(body)
}

func poolOf(certs ...*x509.Certificate) *x509.CertPool {
	pool := x509.NewCertPool()
	for _, cert := range certs {
		pool.AddCert(cert)
	}
	return pool
}

func TestLookupTrust(t *testing.T) {
	platform, uploaded := generateCA(t, "Tenant CA"), generateCA(t, "Uploaded CA")
	stub := newManagerStub(t, http.StatusOK, trustAnswer{
		OrgId: trustOrgId,
		Anchors: []trustAnchor{
			{Id: "anchor-1", Kind: "platform_intermediate", FingerprintSHA256: registry.CertificateFingerprint(platform), Pem: pemOf(platform)},
			{Id: "anchor-2", Kind: "uploaded", FingerprintSHA256: registry.CertificateFingerprint(uploaded), Pem: pemOf(uploaded)},
		},
		Revoked: []revokedAnswer{
			{SerialNumber: "1f", IssuerFingerprintSHA256: registry.CertificateFingerprint(platform)},
			{SerialNumber: "a1b2c3d4e5f", IssuerFingerprintSHA256: registry.CertificateFingerprint(uploaded)},
		},
	}.json(t))
	reg := registry.RemoteRegistry{ManagerApiAddr: stub.URL}

	trust, err := reg.LookupTrust(context.Background(), trustOrgId)
	require.NoError(t, err)
	require.NotNil(t, trust)

	path, query, _ := stub.lastRequest()
	assert.Equal(t, "/_internal/v1/tenants/"+trustOrgId+"/trust", path)
	assert.Empty(t, query)

	assert.Equal(t, trustOrgId, trust.OrgId())
	assert.True(t, trust.HasAnchors())
	assert.True(t, poolOf(platform, uploaded).Equal(trust.Roots()))
	assert.True(t, trust.IsRevoked(registry.CertificateFingerprint(platform), "1f"))
	assert.True(t, trust.IsRevoked(registry.CertificateFingerprint(uploaded), "a1b2c3d4e5f"))
	assert.False(t, trust.IsRevoked(registry.CertificateFingerprint(uploaded), "1f"))
}

func TestLookupTrustOfAnOrgWithoutAnchors(t *testing.T) {
	for name, body := range map[string]string{
		"empty lists":               `{"orgId":"` + trustOrgId + `","anchors":[],"revoked":[]}`,
		"no lists":                  `{"orgId":"` + trustOrgId + `"}`,
		"null lists":                `{"orgId":"` + trustOrgId + `","anchors":null,"revoked":null}`,
		"the org in upper case":     `{"orgId":"` + strings.ToUpper(trustOrgId) + `","anchors":[],"revoked":[]}`,
		"fields that are not known": `{"orgId":"` + trustOrgId + `","anchors":[],"revoked":[],"tenantStatus":"suspended","more":1}`,
	} {
		t.Run(name, func(t *testing.T) {
			stub := newManagerStub(t, http.StatusOK, body)
			reg := registry.RemoteRegistry{ManagerApiAddr: stub.URL}

			trust, err := reg.LookupTrust(context.Background(), trustOrgId)
			require.NoError(t, err)
			require.NotNil(t, trust, "the manager keeps trust per org: this org has none")
			assert.False(t, trust.HasAnchors())
			assert.True(t, x509.NewCertPool().Equal(trust.Roots()))
		})
	}
}

// A manager that keeps no trust per org answers every lookup with "no trust": nil.
func TestLookupTrustOfAManagerWithoutTrustPerOrg(t *testing.T) {
	for name, response := range map[string]struct {
		status int
		body   string
	}{
		"the storage engine keeps no trust anchors": {http.StatusNotImplemented, `{"status":"Not Implemented","error":"no_trust_store"}`},
		"not implemented without a reason":          {http.StatusNotImplemented, ""},
		"a manager from before the lookup":          {http.StatusNotFound, "404 page not found\n"},
	} {
		t.Run(name, func(t *testing.T) {
			stub := newManagerStub(t, response.status, response.body)
			reg := registry.RemoteRegistry{ManagerApiAddr: stub.URL}

			trust, err := reg.LookupTrust(context.Background(), trustOrgId)
			assert.NoError(t, err)
			assert.Nil(t, trust)
		})
	}
}

// A charge station of a manager that names no org has no trust to look up.
func TestLookupTrustWithoutAnOrg(t *testing.T) {
	stub := newManagerStub(t, http.StatusInternalServerError, "")
	reg := registry.RemoteRegistry{ManagerApiAddr: stub.URL}

	trust, err := reg.LookupTrust(context.Background(), "")
	assert.NoError(t, err)
	assert.Nil(t, trust)

	path, _, _ := stub.lastRequest()
	assert.Empty(t, path, "the manager is not asked")
}

func TestLookupTrustEscapesTheOrgId(t *testing.T) {
	const orgId = "../station-auth?host=a/b#c"
	stub := newManagerStub(t, http.StatusOK, `{"orgId":"`+orgId+`","anchors":[],"revoked":[]}`)
	reg := registry.RemoteRegistry{ManagerApiAddr: stub.URL}

	_, err := reg.LookupTrust(context.Background(), orgId)
	require.NoError(t, err)

	path, query, requestURI := stub.lastRequest()
	assert.Equal(t, "/_internal/v1/tenants/"+orgId+"/trust", path)
	assert.Empty(t, query)
	assert.Equal(t, "/_internal/v1/tenants/..%2Fstation-auth%3Fhost=a%2Fb%23c/trust", requestURI)
}

// Without an answer that it can read the gateway does not know the trust of the org: an
// error, never a trust without anchors or without revoked certificates.
func TestLookupTrustFailsWhenTheTrustIsNotKnown(t *testing.T) {
	ca := generateCA(t, "CA")
	valid := trustAnswer{OrgId: trustOrgId, Anchors: []trustAnchor{{Id: "anchor-1", Pem: pemOf(ca)}}}.json(t)

	for name, response := range map[string]struct {
		status int
		body   string
		want   string
	}{
		"internal server error":          {http.StatusInternalServerError, `{"status":"Internal Server Error"}`, "http status 500"},
		"service unavailable":            {http.StatusServiceUnavailable, "", "http status 503"},
		"bad request":                    {http.StatusBadRequest, `{"status":"Bad Request","error":"orgId: must be a UUID"}`, "orgId: must be a UUID"},
		"forbidden":                      {http.StatusForbidden, "", "http status 403"},
		"a success that is not expected": {http.StatusAccepted, valid, "http status 202"},
		"no content":                     {http.StatusNoContent, "", "http status 204"},
		"not JSON":                       {http.StatusOK, "<html>hello</html>", "unmarshaling"},
		"an empty answer":                {http.StatusOK, "", "unmarshaling"},
		"half an answer":                 {http.StatusOK, valid[:len(valid)/2], "unmarshaling"},
		"a list instead of an object":    {http.StatusOK, "[]", "unmarshaling"},
		"anchors that are not a list":    {http.StatusOK, `{"orgId":"` + trustOrgId + `","anchors":"none"}`, "unmarshaling"},
		"the trust of another org":       {http.StatusOK, strings.Replace(valid, trustOrgId, "0193b2c4-0000-7000-8000-000000000002", 1), "the answer is for the org"},
		"an answer without an org":       {http.StatusOK, `{"anchors":[],"revoked":[]}`, "the answer is for the org"},
		"an answer with an empty org":    {http.StatusOK, `{"orgId":"","anchors":[],"revoked":[]}`, "the answer is for the org"},
		"an answer with a longer org id": {http.StatusOK, `{"orgId":"` + trustOrgId + `0","anchors":[],"revoked":[]}`, "the answer is for the org"},
		"the answer of a null":           {http.StatusOK, "null", "the answer is for the org"},
	} {
		t.Run(name, func(t *testing.T) {
			stub := newManagerStub(t, response.status, response.body)
			reg := registry.RemoteRegistry{ManagerApiAddr: stub.URL}

			trust, err := reg.LookupTrust(context.Background(), trustOrgId)
			require.Error(t, err)
			assert.Contains(t, err.Error(), response.want)
			assert.Nil(t, trust)
		})
	}

	t.Run("the manager is not reached", func(t *testing.T) {
		stub := newManagerStub(t, http.StatusOK, valid)
		addr := stub.URL
		stub.Close()

		trust, err := registry.RemoteRegistry{ManagerApiAddr: addr}.LookupTrust(context.Background(), trustOrgId)
		assert.Error(t, err)
		assert.Nil(t, trust)
	})
	t.Run("the context is done", func(t *testing.T) {
		stub := newManagerStub(t, http.StatusOK, valid)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		trust, err := registry.RemoteRegistry{ManagerApiAddr: stub.URL}.LookupTrust(ctx, trustOrgId)
		assert.Error(t, err)
		assert.Nil(t, trust)
	})
}

// One anchor that cannot be used does not take the others away, and never makes the org
// an org without anchors.
func TestLookupTrustLeavesOutAnAnchorThatCannotBeUsed(t *testing.T) {
	first, second := generateCA(t, "First CA"), generateCA(t, "Second CA")
	// a certificate that is not a CA: the chain verification would let it sign
	// certificates of charge stations all the same
	notACA := generateCertificate(t)
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	keyDER, err := x509.MarshalECPrivateKey(key)
	require.NoError(t, err)

	unusable := []trustAnchor{
		{Id: "not-pem", Pem: "hello"},
		{Id: "empty", Pem: ""},
		{Id: "no-pem"},
		{Id: "not-a-certificate", Pem: string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: []byte("hello")}))},
		{Id: "half-a-certificate", Pem: string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: first.Raw[:len(first.Raw)/2]}))},
		{Id: "a-key", Pem: string(pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}))},
		{Id: "another-block-type", Pem: string(pem.EncodeToMemory(&pem.Block{Type: "TRUSTED CERTIFICATE", Bytes: first.Raw}))},
		{Id: "two-certificates", Pem: pemOf(first) + pemOf(second)},
		{Id: "text-after-the-certificate", Pem: pemOf(first) + "and more"},
		{Id: "not-a-ca", Pem: pemOf(notACA)},
	}

	t.Run("next to anchors that can be used", func(t *testing.T) {
		anchors := append([]trustAnchor{{Id: "first", Pem: pemOf(first)}}, unusable...)
		anchors = append(anchors, trustAnchor{Id: "second", Pem: pemOf(second) + "\n\n"})
		stub := newManagerStub(t, http.StatusOK, trustAnswer{
			OrgId:   trustOrgId,
			Anchors: anchors,
			Revoked: []revokedAnswer{{SerialNumber: "1f", IssuerFingerprintSHA256: registry.CertificateFingerprint(first)}},
		}.json(t))

		trust, err := registry.RemoteRegistry{ManagerApiAddr: stub.URL}.LookupTrust(context.Background(), trustOrgId)
		require.NoError(t, err)
		require.NotNil(t, trust)
		assert.True(t, trust.HasAnchors())
		assert.True(t, poolOf(first, second).Equal(trust.Roots()))
		assert.True(t, trust.IsRevoked(registry.CertificateFingerprint(first), "1f"))
	})

	t.Run("alone", func(t *testing.T) {
		stub := newManagerStub(t, http.StatusOK, trustAnswer{OrgId: trustOrgId, Anchors: unusable}.json(t))

		trust, err := registry.RemoteRegistry{ManagerApiAddr: stub.URL}.LookupTrust(context.Background(), trustOrgId)
		require.NoError(t, err)
		require.NotNil(t, trust)
		// the org has anchors, so nothing else takes their place, and it trusts nothing
		assert.True(t, trust.HasAnchors())
		assert.True(t, x509.NewCertPool().Equal(trust.Roots()))
	})
}

// The answer of a trust lookup has no pages, and is longer than the other answers of
// the manager: it is read up to its own limit.
func TestLookupTrustReadsALongAnswer(t *testing.T) {
	ca := generateCA(t, "CA")
	fingerprint := registry.CertificateFingerprint(ca)
	answer := trustAnswer{OrgId: trustOrgId, Anchors: []trustAnchor{{Id: "anchor-1", Pem: pemOf(ca)}}}
	const revoked = 30000
	for i := 1; i <= revoked; i++ {
		answer.Revoked = append(answer.Revoked, revokedAnswer{SerialNumber: fmt.Sprintf("%x", i), IssuerFingerprintSHA256: fingerprint})
	}
	body := answer.json(t)
	require.Greater(t, len(body), 2<<20, "longer than the limit of the other answers")
	stub := newManagerStub(t, http.StatusOK, body)

	trust, err := registry.RemoteRegistry{ManagerApiAddr: stub.URL}.LookupTrust(context.Background(), trustOrgId)
	require.NoError(t, err)
	require.NotNil(t, trust)
	assert.True(t, trust.IsRevoked(fingerprint, "1"))
	assert.True(t, trust.IsRevoked(fingerprint, fmt.Sprintf("%x", revoked)), "the last revoked certificate is read")
	assert.False(t, trust.IsRevoked(fingerprint, fmt.Sprintf("%x", revoked+1)))
}

// An answer that is longer than the limit is an error: a part of the revoked
// certificates is never taken for all of them.
func TestLookupTrustRefusesAnAnswerThatIsTooLong(t *testing.T) {
	const limit = 32 << 20
	ca := generateCA(t, "CA")
	start := `{"orgId":"` + trustOrgId + `","anchors":[{"id":"anchor-1","pem":` + mustJSON(t, pemOf(ca)) + `}],"revoked":[]`
	end := `}`

	serve := func(t *testing.T, length int) (*httptest.Server, *atomic.Int64) {
		t.Helper()
		var written atomic.Int64
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			// valid JSON of the length: the padding is white space before the end
			padding := length - len(start) - len(end)
			chunk := []byte(strings.Repeat(" ", 1<<20))
			n, _ := w.Write([]byte(start))
			written.Add(int64(n))
			for padding > 0 {
				part := chunk
				if padding < len(part) {
					part = part[:padding]
				}
				n, err := w.Write(part)
				written.Add(int64(n))
				if err != nil {
					return
				}
				padding -= n
			}
			n, _ = w.Write([]byte(end))
			written.Add(int64(n))
		}))
		t.Cleanup(srv.Close)
		return srv, &written
	}

	t.Run("as long as the limit", func(t *testing.T) {
		srv, written := serve(t, limit)
		trust, err := registry.RemoteRegistry{ManagerApiAddr: srv.URL}.LookupTrust(context.Background(), trustOrgId)
		require.NoError(t, err)
		require.NotNil(t, trust)
		assert.True(t, trust.HasAnchors())
		assert.Equal(t, int64(limit), written.Load())
	})
	t.Run("one byte longer", func(t *testing.T) {
		srv, _ := serve(t, limit+1)
		trust, err := registry.RemoteRegistry{ManagerApiAddr: srv.URL}.LookupTrust(context.Background(), trustOrgId)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "longer than 33554432 bytes")
		assert.Nil(t, trust)
	})
}

func mustJSON(t *testing.T, value any) string {
	t.Helper()
	encoded, err := json.Marshal(value)
	require.NoError(t, err)
	return string(encoded)
}

// The gateway does not look at the status of a tenant: the charge station of a suspended
// tenant is answered, and so admitted, exactly like the one of an active tenant.
func TestLookupChargeStationOfASuspendedTenant(t *testing.T) {
	const active = `{"orgId":"0193b2c4-0000-7000-8000-000000000001","orgKey":"aaaa","stationKey":"aaaa.cs001",` +
		`"tenantStatus":"active","securityProfile":2,"invalidUsernameAllowed":false,"acceptedCertOrgNames":["Charge Co"]}`
	lookup := func(body string) *registry.ChargeStation {
		stub := newManagerStub(t, http.StatusOK, body)
		cs, err := registry.RemoteRegistry{ManagerApiAddr: stub.URL}.LookupChargeStation(context.Background(), "a.example", "cs001")
		require.NoError(t, err)
		require.NotNil(t, cs)
		return cs
	}

	want := lookup(active)
	assert.Equal(t, registry.TLSWithClientSideCertificates, want.SecurityProfile)
	for _, status := range []string{"suspended", "cancelled", "past_due", ""} {
		assert.Equal(t, want, lookup(strings.Replace(active, `"active"`, `"`+status+`"`, 1)), status)
	}
}
