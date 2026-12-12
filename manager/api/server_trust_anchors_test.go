// SPDX-License-Identifier: Apache-2.0

package api_test

import (
	"context"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thoughtworks/maeve-csms/manager/api"
	"github.com/thoughtworks/maeve-csms/manager/events"
	"github.com/thoughtworks/maeve-csms/manager/pki/pkitest"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/store/inmemory"
	"github.com/thoughtworks/maeve-csms/manager/tenancy"
)

const (
	// unknownAnchorId is a UUID that no trust anchor of the tests has.
	unknownAnchorId = "0193b2c9-ffff-7000-8000-000000000000"
	// maxUploadedTrustAnchors is the most trust anchors that an org can have uploaded.
	maxUploadedTrustAnchors = 32

	noTrustStoreBody    = `{"status":"Not Implemented","error":"the storage engine of the manager does not keep trust anchors"}`
	anchorExistsBody    = `{"status":"Conflict","error":"already_exists: the org has this certificate as a trust anchor already"}`
	anchorLimitBody     = `{"status":"Conflict","error":"limit_reached: an org has at most 32 uploaded trust anchors"}`
	intermediateDelBody = `{"status":"Conflict","error":"invalid_state: a platform intermediate cannot be deleted"}`
)

// validAt is the validity of a certificate of these tests: around the time of the clock
// of the manager of the test, which is not the time of the machine.
func validAt(now time.Time) pkitest.Option {
	return pkitest.Validity(now.Add(-time.Hour), now.AddDate(1, 0, 0))
}

// siteCA returns the certificate of a CA of an org, as the org uploads it.
func (m *multiTenant) siteCA(t *testing.T, commonName string, opts ...pkitest.Option) *pkitest.Certificate {
	t.Helper()
	return pkitest.NewRoot(t, commonName, append([]pkitest.Option{validAt(m.clock.Now())}, opts...)...)
}

// uploadBody is the body of an upload; a label and an org that are "" are left out.
func uploadBody(t *testing.T, pemData, label, orgId string) string {
	t.Helper()
	body := map[string]any{"certificatePem": pemData}
	if label != "" {
		body["label"] = label
	}
	if orgId != "" {
		body["orgId"] = orgId
	}
	return jsonBody(t, body)
}

func uploadAnchor(t *testing.T, r http.Handler, caller *tenancy.Principal, cert *pkitest.Certificate, label string) api.TrustAnchor {
	t.Helper()
	rr := inSpec(t, r, as(caller, http.MethodPost, "/trust-anchors", uploadBody(t, cert.Pem, label, "")))
	require.Equal(t, http.StatusCreated, rr.Code, rr.Body.String())
	return decode[api.TrustAnchor](t, rr)
}

func listAnchors(t *testing.T, r http.Handler, caller *tenancy.Principal, query string) []api.TrustAnchor {
	t.Helper()
	rr := inSpec(t, r, as(caller, http.MethodGet, "/trust-anchors"+query, ""))
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	return decode[api.TrustAnchorList](t, rr).Items
}

func anchorIds(anchors []api.TrustAnchor) []string {
	ids := make([]string, len(anchors))
	for i, anchor := range anchors {
		ids[i] = anchor.Id
	}
	return ids
}

func (m *multiTenant) storedAnchors(t *testing.T, orgId string) []*store.TrustAnchor {
	t.Helper()
	anchors, err := m.engine.ListTrustAnchors(context.Background(), orgId)
	require.NoError(t, err)
	return anchors
}

// fingerprintOf is the fingerprint of a certificate, worked out apart from the manager.
func fingerprintOf(cert *x509.Certificate) string {
	sum := sha256.Sum256(cert.Raw)
	return hex.EncodeToString(sum[:])
}

// platformCA is the CA hierarchy of the platform of a test: the root and the issuing CA
// below it, which signs the intermediates of the tenants.
type platformCA struct {
	engine  *inmemory.Store
	now     time.Time
	root    *pkitest.Certificate
	issuing *pkitest.Certificate
	ca      *store.PlatformIssuingCA
}

func (m *multiTenant) platformCA(t *testing.T) *platformCA {
	t.Helper()
	now := m.clock.Now()
	root := pkitest.NewRoot(t, "Station Root", validAt(now))
	issuing := root.NewCA(t, "Station Issuing CA", validAt(now))
	ca := &store.PlatformIssuingCA{
		CertificatePem:     issuing.Pem,
		RootCertificatePem: root.Pem,
		KeyRef:             "vault-transit://transit/station-issuing-g1?version=1",
	}
	require.NoError(t, m.engine.AddPlatformIssuingCA(context.Background(), ca))
	return &platformCA{engine: m.engine, now: now, root: root, issuing: issuing, ca: ca}
}

// intermediate stores the intermediate of a generation of an org.
func (p *platformCA) intermediate(t *testing.T, orgId string, generation int) (*pkitest.Certificate, *store.TrustAnchor) {
	t.Helper()
	cert := p.issuing.NewCA(t, "Tenant CA", validAt(p.now))
	keyRef := fmt.Sprintf("vault-transit://transit/tenant-%s-g%d?version=1", orgId, generation)
	anchor := &store.TrustAnchor{
		OrgId:          orgId,
		Kind:           store.TrustAnchorPlatformIntermediate,
		Label:          fmt.Sprintf("Generation %d", generation),
		CertificatePem: cert.Pem,
		KeyRef:         &keyRef,
		IssuingCAId:    &p.ca.Id,
		ChainPem:       p.issuing.Pem,
		Generation:     generation,
	}
	require.NoError(t, p.engine.AddTrustAnchor(context.Background(), anchor))
	return cert, anchor
}

// assertNoCertificate checks that an answer has nothing of a certificate or of the key
// of a platform intermediate in it.
func assertNoCertificate(t *testing.T, body string, certs ...*pkitest.Certificate) {
	t.Helper()
	assert.NotContains(t, body, "BEGIN")
	assert.NotContains(t, body, "keyRef")
	assert.NotContains(t, body, "vault-transit")
	assert.NotContains(t, body, "issuingCaId")
	assert.NotContains(t, body, "chainPem")
	for _, cert := range certs {
		// the start of the certificate in the encoding of its PEM text
		assert.NotContains(t, body, base64.StdEncoding.EncodeToString(cert.Cert.Raw[:30]))
	}
}

// An uploaded trust anchor through its life: it is uploaded, listed and deleted.
func TestTrustAnchorLifecycle(t *testing.T) {
	m := newMultiTenant(t)
	r := m.router(t)
	callerOfA := callerOf(orgA, tenancy.OrgScopeSelf)
	ca := m.siteCA(t, "Site CA")
	now := m.clock.Now().UTC().Format(time.RFC3339)

	assert.JSONEq(t, `{"items":[]}`, inSpec(t, r, as(callerOfA, http.MethodGet, "/trust-anchors", "")).Body.String())

	// tools write text before the certificate
	rr := inSpec(t, r, as(callerOfA, http.MethodPost, "/trust-anchors", uploadBody(t, "subject=CN=Site CA\n"+ca.Pem+"\n", "Site CA 2026", "")))
	require.Equal(t, http.StatusCreated, rr.Code, rr.Body.String())
	created := decode[api.TrustAnchor](t, rr)
	assert.JSONEq(t, `{
		"id": "`+created.Id+`",
		"orgId": "`+orgA+`",
		"kind": "uploaded",
		"label": "Site CA 2026",
		"fingerprintSha256": "`+fingerprintOf(ca.Cert)+`",
		"subject": "`+ca.Cert.Subject.String()+`",
		"notBefore": "`+ca.Cert.NotBefore.UTC().Format(time.RFC3339)+`",
		"notAfter": "`+ca.Cert.NotAfter.UTC().Format(time.RFC3339)+`",
		"signing": false,
		"createdAt": "`+now+`"
	}`, rr.Body.String())
	assertNoCertificate(t, rr.Body.String(), ca)
	assert.Len(t, created.Id, 36)
	assert.Regexp(t, `^[0-9a-f]{64}$`, created.FingerprintSha256)

	t.Run("it is stored as an uploaded anchor, with the certificate alone", func(t *testing.T) {
		stored := m.storedAnchors(t, orgA)
		require.Len(t, stored, 1)
		assert.Equal(t, created.Id, stored[0].Id)
		assert.Equal(t, store.TrustAnchorUploaded, stored[0].Kind)
		assert.Equal(t, ca.Pem, stored[0].CertificatePem)
		assert.Nil(t, stored[0].KeyRef)
	})

	t.Run("list", func(t *testing.T) {
		rr := inSpec(t, r, as(callerOfA, http.MethodGet, "/trust-anchors", ""))
		require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
		assert.Equal(t, []api.TrustAnchor{created}, decode[api.TrustAnchorList](t, rr).Items)
		assert.NotContains(t, rr.Body.String(), "nextCursor", "the list is complete")
		assertNoCertificate(t, rr.Body.String(), ca)
		// with the org named, in any case
		assert.Equal(t, []api.TrustAnchor{created}, listAnchors(t, r, callerOfA, "?orgId="+strings.ToUpper(orgA)))
	})

	t.Run("a second one without a label comes after it", func(t *testing.T) {
		second := uploadAnchor(t, r, callerOfA, m.siteCA(t, "Depot CA"), "")
		assert.Empty(t, second.Label)
		assert.Equal(t, []string{created.Id, second.Id}, anchorIds(listAnchors(t, r, callerOfA, "")))

		rr := inSpec(t, r, as(callerOfA, http.MethodDelete, "/trust-anchors/"+second.Id, ""))
		require.Equal(t, http.StatusNoContent, rr.Code, rr.Body.String())
	})

	t.Run("delete", func(t *testing.T) {
		rr := inSpec(t, r, as(callerOfA, http.MethodDelete, "/trust-anchors/"+strings.ToUpper(created.Id), ""))
		require.Equal(t, http.StatusNoContent, rr.Code, rr.Body.String())
		assert.Empty(t, rr.Body.String())
		assert.Empty(t, listAnchors(t, r, callerOfA, ""))
		assert.Empty(t, m.storedAnchors(t, orgA))

		rr = inSpec(t, r, as(callerOfA, http.MethodDelete, "/trust-anchors/"+created.Id, ""))
		require.Equal(t, http.StatusNotFound, rr.Code, rr.Body.String())
		assert.JSONEq(t, notFoundBody, rr.Body.String())
	})

	t.Run("it can be uploaded again", func(t *testing.T) {
		again := uploadAnchor(t, r, callerOfA, ca, "Site CA 2026")
		assert.NotEqual(t, created.Id, again.Id)
		assert.Equal(t, created.FingerprintSha256, again.FingerprintSha256)
	})
}

// What is no certificate of a CA of the org that is valid is refused with the field.
func TestTrustAnchorUploadIsChecked(t *testing.T) {
	m := newMultiTenant(t)
	r := m.router(t)
	callerOfA := callerOf(orgA, tenancy.OrgScopeSelf)
	now := m.clock.Now()
	ca := m.siteCA(t, "Site CA")
	leaf := ca.NewLeaf(t, "CP001", validAt(now))
	platform := m.platformCA(t)
	ownIntermediate, _ := platform.intermediate(t, orgA, 1)
	otherIntermediate, _ := platform.intermediate(t, orgB, 1)
	const key = "-----BEGIN EC PRIVATE KEY-----\nMHcCAQEEIBcN\n-----END EC PRIVATE KEY-----\n"

	const (
		noCertificate = "holds no PEM certificate"
		notACA        = "is not the certificate of a CA"
		ofPlatform    = "is a certificate of the CA of the platform itself: an org uploads the certificate of a CA of its own"
	)
	for name, tc := range map[string]struct {
		pem    string
		reason string
	}{
		"text that is no certificate":         {"not a certificate", noCertificate},
		"white space":                         {" \n", noCertificate},
		"a certificate cut short":             {ca.Pem[:len(ca.Pem)/2], noCertificate},
		"a key":                               {key, "holds a PEM block that is no certificate"},
		"a key after the certificate":         {ca.Pem + key, "holds a PEM block that is no certificate"},
		"two certificates":                    {ca.Pem + m.siteCA(t, "Depot CA").Pem, "holds 2 certificates instead of one"},
		"text after the certificate":          {ca.Pem + "trailing", "holds something that is no PEM certificate after its certificates"},
		"the certificate of a charge station": {leaf.Pem, notACA},
		"a certificate without basic constraints": {m.siteCA(t, "No CA", pkitest.Template(func(c *x509.Certificate) {
			c.IsCA, c.BasicConstraintsValid = false, false
		})).Pem, notACA},
		"a CA that may not sign certificates": {m.siteCA(t, "CRL only", pkitest.Template(func(c *x509.Certificate) {
			c.KeyUsage = x509.KeyUsageCRLSign
		})).Pem, "is the certificate of a CA whose key usage does not allow signing certificates"},
		"a certificate that expired a second ago": {m.siteCA(t, "Old CA", pkitest.Validity(now.AddDate(-2, 0, 0), now.Add(-time.Second))).Pem,
			"is a certificate whose validity has ended"},
		"the root of the platform":                 {platform.root.Pem, ofPlatform},
		"the issuing CA of the platform":           {platform.issuing.Pem, ofPlatform},
		"the platform intermediate of the org":     {ownIntermediate.Pem, ofPlatform},
		"the platform intermediate of another org": {otherIntermediate.Pem, ofPlatform},
	} {
		t.Run(name, func(t *testing.T) {
			req := as(callerOfA, http.MethodPost, "/trust-anchors", uploadBody(t, tc.pem, "Site CA", ""))
			require.NoError(t, specProblem(t, req), "the specification cannot say this")
			rr := serve(r, req)
			require.Equal(t, http.StatusUnprocessableEntity, rr.Code, rr.Body.String())
			assert.JSONEq(t, jsonBody(t, map[string]any{
				"status": "invalid",
				"errors": []map[string]string{{"field": "certificatePem", "reason": tc.reason}},
			}), rr.Body.String())
			// what was sent is not sent back
			assertNoCertificate(t, rr.Body.String(), ca, leaf, platform.root, platform.issuing, ownIntermediate)
		})
	}

	t.Run("a label that is no text", func(t *testing.T) {
		fields := refusedFields(t, r, as(callerOfA, http.MethodPost, "/trust-anchors", `{"label":"Site\u0000CA","certificatePem":`+jsonBody(t, ca.Pem)+`}`))
		assert.Equal(t, map[string]string{"label": "must be text"}, fields)
	})

	t.Run("nothing was stored", func(t *testing.T) {
		assert.Len(t, m.storedAnchors(t, orgA), 1, "the platform intermediate of the org alone")
		assert.Len(t, m.storedAnchors(t, orgB), 1)
	})

	t.Run("a certificate that expires this second is taken", func(t *testing.T) {
		lastSecond := m.siteCA(t, "Last second CA", pkitest.Validity(now.AddDate(-2, 0, 0), now))
		uploadAnchor(t, r, callerOfA, lastSecond, "")
	})

	t.Run("a certificate whose validity has not started is taken", func(t *testing.T) {
		next := m.siteCA(t, "Next CA", pkitest.Validity(now.AddDate(0, 1, 0), now.AddDate(5, 0, 0)))
		created := uploadAnchor(t, r, callerOfA, next, "From next month")
		assert.True(t, created.NotBefore.After(now))
	})

	t.Run("a CA below the CA of the org is taken", func(t *testing.T) {
		uploadAnchor(t, r, callerOfA, ca.NewCA(t, "Site Sub CA", validAt(now)), "")
	})
}

// A request that breaks the specification of the upload is refused before the operation.
func TestTrustAnchorRequestsOutsideTheSpecification(t *testing.T) {
	m := newMultiTenant(t)
	r := m.router(t)
	callerOfA := callerOf(orgA, tenancy.OrgScopeSelf)
	ca := m.siteCA(t, "Site CA")
	pemJSON := jsonBody(t, ca.Pem)

	for name, req := range map[string]*http.Request{
		"no certificate":                as(callerOfA, http.MethodPost, "/trust-anchors", `{"label":"Site CA"}`),
		"an empty certificate":          as(callerOfA, http.MethodPost, "/trust-anchors", `{"certificatePem":""}`),
		"a certificate that is no text": as(callerOfA, http.MethodPost, "/trust-anchors", `{"certificatePem":["`+"x"+`"]}`),
		"a certificate that is too long": as(callerOfA, http.MethodPost, "/trust-anchors",
			uploadBody(t, ca.Pem+strings.Repeat("\n", 16385-len(ca.Pem)), "", "")),
		"a label that is too long":   as(callerOfA, http.MethodPost, "/trust-anchors", uploadBody(t, ca.Pem, strings.Repeat("x", 129), "")),
		"a body that is no document": as(callerOfA, http.MethodPost, "/trust-anchors", `[`+pemJSON+`]`),
		"a body that is no JSON":     as(callerOfA, http.MethodPost, "/trust-anchors", ca.Pem),
	} {
		t.Run(name, func(t *testing.T) {
			require.Error(t, specProblem(t, req), "the specification must refuse this")
			rr := serve(r, req)
			require.Equal(t, http.StatusBadRequest, rr.Code, rr.Body.String())
			assertNoCertificate(t, rr.Body.String(), ca)
		})
	}

	// an id that is no UUID is refused where the request is read
	for name, req := range map[string]*http.Request{
		"upload: an org that is no UUID": as(callerOfA, http.MethodPost, "/trust-anchors", `{"orgId":"tenant-a","certificatePem":`+pemJSON+`}`),
		"list: an org that is no UUID":   as(callerOfA, http.MethodGet, "/trust-anchors?orgId=tenant-a", ""),
		"delete: an id that is no UUID":  as(callerOfA, http.MethodDelete, "/trust-anchors/1", ""),
		"delete: an org that is no UUID": as(callerOfA, http.MethodDelete, "/trust-anchors/"+unknownAnchorId+"?orgId=tenant-a", ""),
	} {
		t.Run(name, func(t *testing.T) {
			rr := serve(r, req)
			require.Equal(t, http.StatusBadRequest, rr.Code, rr.Body.String())
			assertNoCertificate(t, rr.Body.String(), ca)
		})
	}
	assert.Empty(t, m.storedAnchors(t, orgA))

	// the longest label and the longest text that the specification takes
	created := uploadAnchor(t, r, callerOfA, ca, strings.Repeat("x", 128))
	assert.Len(t, created.Label, 128)
	padded := m.siteCA(t, "Padded CA")
	rr := inSpec(t, r, as(callerOfA, http.MethodPost, "/trust-anchors", uploadBody(t, padded.Pem+strings.Repeat("\n", 16384-len(padded.Pem)), "", "")))
	require.Equal(t, http.StatusCreated, rr.Code, rr.Body.String())
}

func TestTrustAnchorIsUploadedOnceForAnOrg(t *testing.T) {
	m := newMultiTenant(t)
	r := m.router(t)
	callerOfA := callerOf(orgA, tenancy.OrgScopeSelf)
	ca := m.siteCA(t, "Site CA")
	first := uploadAnchor(t, r, callerOfA, ca, "Site CA")

	for name, body := range map[string]string{
		"the same text":                    uploadBody(t, ca.Pem, "Site CA", ""),
		"with another label":               uploadBody(t, ca.Pem, "Again", ""),
		"with text around the certificate": uploadBody(t, "the CA of the site\n"+ca.Pem+"\n\n", "", ""),
	} {
		rr := inSpec(t, r, as(callerOfA, http.MethodPost, "/trust-anchors", body))
		require.Equal(t, http.StatusConflict, rr.Code, "%s: %s", name, rr.Body.String())
		assert.JSONEq(t, anchorExistsBody, rr.Body.String(), name)
	}
	assert.Equal(t, []string{first.Id}, anchorIds(listAnchors(t, r, callerOfA, "")))

	// the same CA can be the trust anchor of another org
	other := uploadAnchor(t, r, callerOf(orgB, tenancy.OrgScopeSelf), ca, "Shared site CA")
	assert.NotEqual(t, first.Id, other.Id)
	assert.Equal(t, orgB, other.OrgId)
	assert.Equal(t, first.FingerprintSha256, other.FingerprintSha256)
}

func TestTrustAnchorUploadsOfAnOrgAreLimited(t *testing.T) {
	m := newMultiTenant(t)
	r := m.router(t)
	callerOfA := callerOf(orgA, tenancy.OrgScopeSelf)
	callerOfB := callerOf(orgB, tenancy.OrgScopeSelf)
	// the platform intermediates of the org do not count
	platform := m.platformCA(t)
	platform.intermediate(t, orgA, 1)
	platform.intermediate(t, orgA, 2)

	var last api.TrustAnchor
	for i := range maxUploadedTrustAnchors {
		last = uploadAnchor(t, r, callerOfA, m.siteCA(t, fmt.Sprintf("Site CA %d", i)), "")
	}
	require.Len(t, m.storedAnchors(t, orgA), maxUploadedTrustAnchors+2)

	oneMore := m.siteCA(t, "One more CA")
	rr := inSpec(t, r, as(callerOfA, http.MethodPost, "/trust-anchors", uploadBody(t, oneMore.Pem, "", "")))
	require.Equal(t, http.StatusConflict, rr.Code, rr.Body.String())
	assert.JSONEq(t, anchorLimitBody, rr.Body.String())
	assert.Len(t, m.storedAnchors(t, orgA), maxUploadedTrustAnchors+2)

	t.Run("a certificate that the org has is said to exist", func(t *testing.T) {
		stored := m.storedAnchors(t, orgA)
		rr := inSpec(t, r, as(callerOfA, http.MethodPost, "/trust-anchors", uploadBody(t, stored[len(stored)-1].CertificatePem, "", "")))
		require.Equal(t, http.StatusConflict, rr.Code, rr.Body.String())
		assert.JSONEq(t, anchorExistsBody, rr.Body.String())
	})

	t.Run("another org is not limited by it", func(t *testing.T) {
		uploadAnchor(t, r, callerOfB, oneMore, "")
	})

	t.Run("after one is deleted there is room for one", func(t *testing.T) {
		rr := inSpec(t, r, as(callerOfA, http.MethodDelete, "/trust-anchors/"+last.Id, ""))
		require.Equal(t, http.StatusNoContent, rr.Code, rr.Body.String())
		uploadAnchor(t, r, callerOfA, oneMore, "")

		rr = inSpec(t, r, as(callerOfA, http.MethodPost, "/trust-anchors", uploadBody(t, m.siteCA(t, "Yet another CA").Pem, "", "")))
		require.Equal(t, http.StatusConflict, rr.Code, rr.Body.String())
		assert.JSONEq(t, anchorLimitBody, rr.Body.String())
	})
}

// Uploads that come together do not get an org past the limit.
func TestTrustAnchorLimitHoldsForUploadsAtTheSameTime(t *testing.T) {
	m := newMultiTenant(t)
	r := m.router(t)
	callerOfA := callerOf(orgA, tenancy.OrgScopeSelf)
	const uploads = maxUploadedTrustAnchors + 8

	bodies := make([]string, uploads)
	for i := range bodies {
		bodies[i] = uploadBody(t, m.siteCA(t, fmt.Sprintf("Site CA %d", i)).Pem, "", "")
	}
	codes := make([]int, uploads)
	var wg sync.WaitGroup
	for i := range bodies {
		wg.Add(1)
		go func() {
			defer wg.Done()
			codes[i] = serve(r, as(callerOfA, http.MethodPost, "/trust-anchors", bodies[i])).Code
		}()
	}
	wg.Wait()

	counts := map[int]int{}
	for _, code := range codes {
		counts[code]++
	}
	assert.Equal(t, map[int]int{http.StatusCreated: maxUploadedTrustAnchors, http.StatusConflict: uploads - maxUploadedTrustAnchors}, counts)
	assert.Len(t, m.storedAnchors(t, orgA), maxUploadedTrustAnchors)
}

// The same certificate uploaded twice at the same time is stored once.
func TestTrustAnchorIsUploadedOnceAtTheSameTime(t *testing.T) {
	m := newMultiTenant(t)
	r := m.router(t)
	callerOfA := callerOf(orgA, tenancy.OrgScopeSelf)
	body := uploadBody(t, m.siteCA(t, "Site CA").Pem, "", "")

	const uploads = 8
	codes := make([]int, uploads)
	var wg sync.WaitGroup
	for i := range codes {
		wg.Add(1)
		go func() {
			defer wg.Done()
			codes[i] = serve(r, as(callerOfA, http.MethodPost, "/trust-anchors", body)).Code
		}()
	}
	wg.Wait()

	counts := map[int]int{}
	for _, code := range codes {
		counts[code]++
	}
	assert.Equal(t, map[int]int{http.StatusCreated: 1, http.StatusConflict: uploads - 1}, counts)
	assert.Len(t, m.storedAnchors(t, orgA), 1)
}

// The list has the platform intermediates of the org too, without what is kept of their
// keys, and says which anchors are not trusted any more.
func TestTrustAnchorListHasThePlatformIntermediates(t *testing.T) {
	ctx := context.Background()
	m := newMultiTenant(t)
	r := m.router(t)
	callerOfA := callerOf(orgA, tenancy.OrgScopeSelf)
	now := m.clock.Now()
	platform := m.platformCA(t)

	firstCert, first := platform.intermediate(t, orgA, 1)
	m.clock.SetTime(now.Add(time.Minute))
	secondCert, second := platform.intermediate(t, orgA, 2)
	require.NoError(t, m.engine.SetSigningIntermediate(ctx, orgA, second.Id))
	revokedAt := now.Add(90 * time.Second)
	revoked, err := m.engine.RevokeTrustAnchor(ctx, orgA, first.Id, "superseded", revokedAt)
	require.NoError(t, err)
	require.True(t, revoked)
	m.clock.SetTime(now.Add(2 * time.Minute))
	ca := m.siteCA(t, "Site CA")
	uploaded := uploadAnchor(t, r, callerOfA, ca, "Site CA")
	platform.intermediate(t, orgB, 1)

	rr := inSpec(t, r, as(callerOfA, http.MethodGet, "/trust-anchors", ""))
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	assertNoCertificate(t, rr.Body.String(), firstCert, secondCert, ca, platform.issuing, platform.root)
	items := decode[api.TrustAnchorList](t, rr).Items
	require.Len(t, items, 3, "the anchors of the org, in the order in which they were added")

	assert.Equal(t, api.TrustAnchor{
		Id:                first.Id,
		OrgId:             orgA,
		Kind:              api.TrustAnchorKindPlatformIntermediate,
		Label:             "Generation 1",
		FingerprintSha256: fingerprintOf(firstCert.Cert),
		Subject:           firstCert.Cert.Subject.String(),
		NotBefore:         firstCert.Cert.NotBefore.UTC(),
		NotAfter:          firstCert.Cert.NotAfter.UTC(),
		Signing:           false,
		Generation:        ptr(1),
		RevokedAt:         ptr(revokedAt.UTC()),
		CreatedAt:         now.UTC(),
	}, items[0])
	assert.Equal(t, api.TrustAnchor{
		Id:                second.Id,
		OrgId:             orgA,
		Kind:              api.TrustAnchorKindPlatformIntermediate,
		Label:             "Generation 2",
		FingerprintSha256: fingerprintOf(secondCert.Cert),
		Subject:           secondCert.Cert.Subject.String(),
		NotBefore:         secondCert.Cert.NotBefore.UTC(),
		NotAfter:          secondCert.Cert.NotAfter.UTC(),
		Signing:           true,
		Generation:        ptr(2),
		CreatedAt:         now.Add(time.Minute).UTC(),
	}, items[1])
	assert.Equal(t, uploaded, items[2])
	assert.Nil(t, items[2].Generation)
	assert.Nil(t, items[2].RevokedAt)

	t.Run("an anchor that expired stays in the list", func(t *testing.T) {
		m.clock.SetTime(now.AddDate(2, 0, 0))
		assert.Equal(t, []string{first.Id, second.Id, uploaded.Id}, anchorIds(listAnchors(t, r, callerOfA, "")))
	})
}

func TestTrustAnchorDelete(t *testing.T) {
	m := newMultiTenant(t)
	r := m.router(t)
	callerOfA := callerOf(orgA, tenancy.OrgScopeSelf)
	platform := m.platformCA(t)
	_, intermediate := platform.intermediate(t, orgA, 1)
	uploaded := uploadAnchor(t, r, callerOfA, m.siteCA(t, "Site CA"), "")

	t.Run("a platform intermediate is not deleted", func(t *testing.T) {
		rr := inSpec(t, r, as(callerOfA, http.MethodDelete, "/trust-anchors/"+intermediate.Id, ""))
		require.Equal(t, http.StatusConflict, rr.Code, rr.Body.String())
		assert.JSONEq(t, intermediateDelBody, rr.Body.String())
		assert.Equal(t, []string{intermediate.Id, uploaded.Id}, anchorIds(listAnchors(t, r, callerOfA, "")))
	})

	t.Run("an anchor that the org does not have", func(t *testing.T) {
		rr := inSpec(t, r, as(callerOfA, http.MethodDelete, "/trust-anchors/"+unknownAnchorId, ""))
		require.Equal(t, http.StatusNotFound, rr.Code, rr.Body.String())
		assert.JSONEq(t, notFoundBody, rr.Body.String())
	})

	t.Run("an uploaded anchor", func(t *testing.T) {
		rr := inSpec(t, r, as(callerOfA, http.MethodDelete, "/trust-anchors/"+uploaded.Id+"?orgId="+orgA, ""))
		require.Equal(t, http.StatusNoContent, rr.Code, rr.Body.String())
		assert.Equal(t, []string{intermediate.Id}, anchorIds(listAnchors(t, r, callerOfA, "")))
	})
}

// The trust anchors of an org are those of the org: a caller that may not reach the org
// is answered as if there were none, and never writes there.
func TestTrustAnchorsAreScopedToTheOrg(t *testing.T) {
	m := newMultiTenant(t)
	r := m.router(t)
	callerOfA := callerOf(orgA, tenancy.OrgScopeSelf)
	callerOfB := callerOf(orgB, tenancy.OrgScopeSelf)
	partner := callerOf(orgPartner, tenancy.OrgScopeSubtree)
	ofA := uploadAnchor(t, r, callerOfA, m.siteCA(t, "Site CA of A"), "")
	ofB := uploadAnchor(t, r, callerOfB, m.siteCA(t, "Site CA of B"), "")
	another := m.siteCA(t, "Another CA")

	assert.Equal(t, []string{ofA.Id}, anchorIds(listAnchors(t, r, callerOfA, "")))
	assert.Equal(t, []string{ofB.Id}, anchorIds(listAnchors(t, r, callerOfB, "")))

	for name, caller := range map[string]*tenancy.Principal{
		"another tenant":                  callerOfB,
		"a tenant that is on its own":     callerOf(orgC, tenancy.OrgScopeSubtree),
		"the partner with the scope self": callerOf(orgPartner, tenancy.OrgScopeSelf),
	} {
		t.Run(name+" does not reach the anchors of A", func(t *testing.T) {
			for what, req := range map[string]*http.Request{
				"list":                     as(caller, http.MethodGet, "/trust-anchors?orgId="+orgA, ""),
				"upload":                   as(caller, http.MethodPost, "/trust-anchors", uploadBody(t, another.Pem, "", orgA)),
				"delete":                   as(caller, http.MethodDelete, "/trust-anchors/"+ofA.Id+"?orgId="+orgA, ""),
				"delete an unknown anchor": as(caller, http.MethodDelete, "/trust-anchors/"+unknownAnchorId+"?orgId="+orgA, ""),
			} {
				rr := inSpec(t, r, req)
				require.Equal(t, http.StatusNotFound, rr.Code, "%s: %s", what, rr.Body.String())
				assert.JSONEq(t, notFoundBody, rr.Body.String(), what)
			}
		})
	}

	t.Run("the id of an anchor of A is no anchor of B", func(t *testing.T) {
		rr := inSpec(t, r, as(callerOfB, http.MethodDelete, "/trust-anchors/"+ofA.Id, ""))
		require.Equal(t, http.StatusNotFound, rr.Code, rr.Body.String())
		assert.JSONEq(t, notFoundBody, rr.Body.String())
		rr = inSpec(t, r, as(callerOfB, http.MethodDelete, "/trust-anchors/"+ofA.Id+"?orgId="+orgB, ""))
		require.Equal(t, http.StatusNotFound, rr.Code, rr.Body.String())
	})

	t.Run("nothing of A changed", func(t *testing.T) {
		assert.Equal(t, []string{ofA.Id}, anchorIds(listAnchors(t, r, callerOfA, "")))
	})

	t.Run("the partner above reaches the tenants below it, by their org", func(t *testing.T) {
		assert.Equal(t, []string{ofA.Id}, anchorIds(listAnchors(t, r, partner, "?orgId="+orgA)))
		assert.Equal(t, []string{ofB.Id}, anchorIds(listAnchors(t, r, partner, "?orgId="+orgB)))

		rr := inSpec(t, r, as(partner, http.MethodPost, "/trust-anchors", uploadBody(t, another.Pem, "By the partner", orgA)))
		require.Equal(t, http.StatusCreated, rr.Code, rr.Body.String())
		created := decode[api.TrustAnchor](t, rr)
		assert.Equal(t, orgA, created.OrgId)
		assert.Equal(t, []string{ofA.Id, created.Id}, anchorIds(listAnchors(t, r, callerOfA, "")))
		assert.Equal(t, []string{ofB.Id}, anchorIds(listAnchors(t, r, callerOfB, "")))

		// in the org that is named only
		rr = inSpec(t, r, as(partner, http.MethodDelete, "/trust-anchors/"+created.Id+"?orgId="+orgB, ""))
		require.Equal(t, http.StatusNotFound, rr.Code, rr.Body.String())
		rr = inSpec(t, r, as(partner, http.MethodDelete, "/trust-anchors/"+created.Id+"?orgId="+orgA, ""))
		require.Equal(t, http.StatusNoContent, rr.Code, rr.Body.String())

		// a tenant that is not below the partner
		rr = inSpec(t, r, as(partner, http.MethodGet, "/trust-anchors?orgId="+orgC, ""))
		require.Equal(t, http.StatusNotFound, rr.Code, rr.Body.String())
	})

	t.Run("the partner, which is no tenant, has to name an org", func(t *testing.T) {
		for what, req := range map[string]*http.Request{
			"list":   as(partner, http.MethodGet, "/trust-anchors", ""),
			"upload": as(partner, http.MethodPost, "/trust-anchors", uploadBody(t, another.Pem, "", "")),
			"delete": as(partner, http.MethodDelete, "/trust-anchors/"+ofA.Id, ""),
		} {
			rr := inSpec(t, r, req)
			require.Equal(t, http.StatusBadRequest, rr.Code, "%s: %s", what, rr.Body.String())
		}
		assert.Equal(t, []string{ofA.Id}, anchorIds(listAnchors(t, r, callerOfA, "")))
	})
}

func TestTrustAnchorPermissions(t *testing.T) {
	m := newMultiTenant(t)
	r := m.router(t)
	ca := m.siteCA(t, "Site CA")
	existing := uploadAnchor(t, r, callerOf(orgA, tenancy.OrgScopeSelf), m.siteCA(t, "Depot CA"), "")
	with := func(perms ...string) *tenancy.Principal {
		p := callerOf(orgA, tenancy.OrgScopeSelf)
		p.Perms = perms
		return p
	}
	var allButPki []string
	for _, perm := range tenancy.AllPermissions {
		if perm != tenancy.PermPkiManage {
			allButPki = append(allButPki, perm)
		}
	}

	t.Run("without cpms.pki.manage nothing is uploaded or deleted", func(t *testing.T) {
		for what, req := range map[string]*http.Request{
			"upload": as(with(allButPki...), http.MethodPost, "/trust-anchors", uploadBody(t, ca.Pem, "", "")),
			"delete": as(with(allButPki...), http.MethodDelete, "/trust-anchors/"+existing.Id, ""),
		} {
			rr := inSpec(t, r, req)
			require.Equal(t, http.StatusForbidden, rr.Code, "%s: %s", what, rr.Body.String())
			assert.JSONEq(t, `{"status":"Forbidden","error":"missing permission cpms.pki.manage"}`, rr.Body.String(), what)
		}
		assert.Equal(t, []string{existing.Id}, anchorIds(listAnchors(t, r, with(allButPki...), "")))
	})

	t.Run("reading needs cpms.station.read only", func(t *testing.T) {
		assert.Equal(t, []string{existing.Id}, anchorIds(listAnchors(t, r, with(tenancy.PermStationRead), "")))

		rr := inSpec(t, r, as(with(tenancy.PermPkiManage), http.MethodGet, "/trust-anchors", ""))
		require.Equal(t, http.StatusForbidden, rr.Code, rr.Body.String())
		assert.JSONEq(t, `{"status":"Forbidden","error":"missing permission cpms.station.read"}`, rr.Body.String())
	})

	t.Run("cpms.pki.manage alone uploads and deletes", func(t *testing.T) {
		created := uploadAnchor(t, r, with(tenancy.PermPkiManage), ca, "")
		rr := inSpec(t, r, as(with(tenancy.PermPkiManage), http.MethodDelete, "/trust-anchors/"+created.Id, ""))
		require.Equal(t, http.StatusNoContent, rr.Code, rr.Body.String())
	})

	t.Run("without a caller", func(t *testing.T) {
		for what, req := range map[string]*http.Request{
			"list":   as(nil, http.MethodGet, "/trust-anchors", ""),
			"upload": as(nil, http.MethodPost, "/trust-anchors", uploadBody(t, ca.Pem, "", "")),
			"delete": as(nil, http.MethodDelete, "/trust-anchors/"+existing.Id, ""),
		} {
			rr := inSpec(t, r, req)
			require.Equal(t, http.StatusUnauthorized, rr.Code, "%s: %s", what, rr.Body.String())
		}
	})
}

// A suspended tenant keeps managing its trust anchors: they decide whether its charge
// stations can connect, and a suspension never stops charging. It must be able to
// upload the next CA certificate before one expires and to delete one that is
// compromised. The answers are those of an active tenant.
func TestTrustAnchorsOfASuspendedTenant(t *testing.T) {
	m := newMultiTenant(t)
	r := m.router(t)
	callerOfA := callerOf(orgA, tenancy.OrgScopeSelf)
	callerOfB := callerOf(orgB, tenancy.OrgScopeSelf)
	partner := callerOf(orgPartner, tenancy.OrgScopeSubtree)
	existing := uploadAnchor(t, r, callerOfA, m.siteCA(t, "Site CA"), "")

	for _, status := range []store.TenantStatus{store.TenantStatusSuspended, store.TenantStatusCancelled} {
		t.Run(string(status), func(t *testing.T) {
			m.setTenantStatus(t, orgA, status)
			t.Cleanup(func() { m.setTenantStatus(t, orgA, store.TenantStatusActive) })

			// it uploads a CA certificate, and so does its partner for it
			own := uploadAnchor(t, r, callerOfA, m.siteCA(t, "Depot CA "+string(status)), "")
			rr := inSpec(t, r, as(partner, http.MethodPost, "/trust-anchors", uploadBody(t, m.siteCA(t, "Yard CA "+string(status)).Pem, "", orgA)))
			require.Equal(t, http.StatusCreated, rr.Code, rr.Body.String())
			byPartner := decode[api.TrustAnchor](t, rr)
			assert.ElementsMatch(t, []api.TrustAnchor{existing, own, byPartner}, listAnchors(t, r, callerOfA, ""))

			// what is refused is refused for what it is, never for the status
			rr = inSpec(t, r, as(callerOfA, http.MethodPost, "/trust-anchors", uploadBody(t, "not a certificate", "", "")))
			require.Equal(t, http.StatusUnprocessableEntity, rr.Code, rr.Body.String())
			assert.NotContains(t, rr.Body.String(), "tenant_suspended")
			rr = inSpec(t, r, as(callerOfA, http.MethodDelete, "/trust-anchors/"+unknownAnchorId, ""))
			require.Equal(t, http.StatusNotFound, rr.Code, rr.Body.String())

			// it deletes one, and so does its partner for it
			rr = inSpec(t, r, as(callerOfA, http.MethodDelete, "/trust-anchors/"+own.Id, ""))
			require.Equal(t, http.StatusNoContent, rr.Code, rr.Body.String())
			rr = inSpec(t, r, as(partner, http.MethodDelete, "/trust-anchors/"+byPartner.Id+"?orgId="+orgA, ""))
			require.Equal(t, http.StatusNoContent, rr.Code, rr.Body.String())
			assert.Equal(t, []api.TrustAnchor{existing}, listAnchors(t, r, callerOfA, ""))
			assert.Equal(t, []api.TrustAnchor{existing}, listAnchors(t, r, partner, "?orgId="+orgA))

			// a caller that may not reach the tenant is answered like for a tenant that
			// does not exist, as before
			rr = inSpec(t, r, as(callerOfB, http.MethodPost, "/trust-anchors", uploadBody(t, m.siteCA(t, "Other CA "+string(status)).Pem, "", orgA)))
			require.Equal(t, http.StatusNotFound, rr.Code, rr.Body.String())
			rr = inSpec(t, r, as(callerOfB, http.MethodDelete, "/trust-anchors/"+existing.Id+"?orgId="+orgA, ""))
			require.Equal(t, http.StatusNotFound, rr.Code, rr.Body.String())
			assert.Equal(t, []api.TrustAnchor{existing}, listAnchors(t, r, callerOfA, ""))
		})
	}
}

// noTrustStore is a store that keeps no station PKI, like the Firestore engine.
type noTrustStore struct {
	store.Engine
}

func (noTrustStore) ListPlatformIssuingCAs(context.Context) ([]*store.PlatformIssuingCA, error) {
	return nil, store.ErrNotImplemented
}

func (noTrustStore) AddTrustAnchor(context.Context, *store.TrustAnchor) error {
	return store.ErrNotImplemented
}

func (noTrustStore) ListTrustAnchors(context.Context, string) ([]*store.TrustAnchor, error) {
	return nil, store.ErrNotImplemented
}

func (noTrustStore) DeleteTrustAnchor(context.Context, string, string) error {
	return store.ErrNotImplemented
}

func (noTrustStore) WithTenantCALock(context.Context, string, func(context.Context) error) error {
	return store.ErrNotImplemented
}

// A manager whose storage engine keeps no trust anchors says so.
func TestTrustAnchorsWithoutATrustStore(t *testing.T) {
	m := newMultiTenant(t)
	domainEvents := &events.OutboxEmitter{Store: m.engine, Orgs: m.scoper.Resolver, Clock: m.clock, Product: events.Product}
	srv, err := api.NewServer(noTrustStore{m.engine}, m.clock, nil, domainEvents, api.WithScoper(m.scoper))
	require.NoError(t, err)
	r := routerOf(t, srv, m.scoper, func(r *http.Request) *tenancy.Principal {
		p, _ := tenancy.FromContext(r.Context())
		return p
	})
	callerOfA := callerOf(orgA, tenancy.OrgScopeSelf)

	for what, req := range map[string]*http.Request{
		"list":   as(callerOfA, http.MethodGet, "/trust-anchors", ""),
		"upload": as(callerOfA, http.MethodPost, "/trust-anchors", uploadBody(t, m.siteCA(t, "Site CA").Pem, "", "")),
		"delete": as(callerOfA, http.MethodDelete, "/trust-anchors/"+unknownAnchorId, ""),
	} {
		rr := inSpec(t, r, req)
		require.Equal(t, http.StatusNotImplemented, rr.Code, "%s: %s", what, rr.Body.String())
		assert.JSONEq(t, noTrustStoreBody, rr.Body.String(), what)
	}

	// what is refused for its fields is refused before the store is asked
	rr := inSpec(t, r, as(callerOfA, http.MethodPost, "/trust-anchors", uploadBody(t, "not a certificate", "", "")))
	require.Equal(t, http.StatusUnprocessableEntity, rr.Code, rr.Body.String())
}

// failingTrustStore is a store whose station PKI fails with an error that repeats what
// it was given.
type failingTrustStore struct {
	store.Engine
}

func (failingTrustStore) ListPlatformIssuingCAs(context.Context) ([]*store.PlatformIssuingCA, error) {
	return nil, nil
}

func (failingTrustStore) ListTrustAnchors(context.Context, string) ([]*store.TrustAnchor, error) {
	return nil, errors.New("connection to db.internal:5432 lost")
}

func (failingTrustStore) DeleteTrustAnchor(context.Context, string, string) error {
	return errors.New("connection to db.internal:5432 lost")
}

// A failure of the store is answered without its details.
func TestTrustAnchorsFailWithoutDetails(t *testing.T) {
	m := newMultiTenant(t)
	domainEvents := &events.OutboxEmitter{Store: m.engine, Orgs: m.scoper.Resolver, Clock: m.clock, Product: events.Product}
	srv, err := api.NewServer(failingTrustStore{m.engine}, m.clock, nil, domainEvents, api.WithScoper(m.scoper))
	require.NoError(t, err)
	r := routerOf(t, srv, m.scoper, func(r *http.Request) *tenancy.Principal {
		p, _ := tenancy.FromContext(r.Context())
		return p
	})
	callerOfA := callerOf(orgA, tenancy.OrgScopeSelf)
	ca := m.siteCA(t, "Site CA")

	for what, req := range map[string]*http.Request{
		"list":   as(callerOfA, http.MethodGet, "/trust-anchors", ""),
		"upload": as(callerOfA, http.MethodPost, "/trust-anchors", uploadBody(t, ca.Pem, "", "")),
		"delete": as(callerOfA, http.MethodDelete, "/trust-anchors/"+unknownAnchorId, ""),
	} {
		rr := inSpec(t, r, req)
		require.Equal(t, http.StatusInternalServerError, rr.Code, "%s: %s", what, rr.Body.String())
		assert.NotContains(t, rr.Body.String(), "db.internal", what)
		assertNoCertificate(t, rr.Body.String(), ca)
	}
}

// In single mode the trust anchors are those of the default org.
func TestTrustAnchorsInSingleMode(t *testing.T) {
	server, r, engine, c := setupServer(t)
	defer server.Close()
	ca := pkitest.NewRoot(t, "Site CA", validAt(c.Now()))

	rr := inSpec(t, r, as(nil, http.MethodPost, "/trust-anchors", uploadBody(t, ca.Pem, "Site CA", "")))
	require.Equal(t, http.StatusCreated, rr.Code, rr.Body.String())
	created := decode[api.TrustAnchor](t, rr)
	assert.Equal(t, testOrgId, created.OrgId)

	stored, err := engine.ListTrustAnchors(context.Background(), testOrgId)
	require.NoError(t, err)
	require.Len(t, stored, 1)
	assert.Equal(t, []api.TrustAnchor{created}, listAnchors(t, r, nil, ""))
	assert.Equal(t, []api.TrustAnchor{created}, listAnchors(t, r, nil, "?orgId="+testOrgId))

	// another org is not one of this manager
	rr = inSpec(t, r, as(nil, http.MethodGet, "/trust-anchors?orgId="+orgA, ""))
	require.Equal(t, http.StatusNotFound, rr.Code, rr.Body.String())

	rr = inSpec(t, r, as(nil, http.MethodDelete, "/trust-anchors/"+created.Id, ""))
	require.Equal(t, http.StatusNoContent, rr.Code, rr.Body.String())
	assert.Empty(t, listAnchors(t, r, nil, ""))
}
