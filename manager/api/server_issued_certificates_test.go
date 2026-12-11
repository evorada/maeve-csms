// SPDX-License-Identifier: Apache-2.0

package api_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	clockTest "k8s.io/utils/clock/testing"

	"github.com/thoughtworks/maeve-csms/manager/api"
	"github.com/thoughtworks/maeve-csms/manager/events"
	"github.com/thoughtworks/maeve-csms/manager/events/eventstest"
	"github.com/thoughtworks/maeve-csms/manager/pki/pkitest"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/store/inmemory"
	"github.com/thoughtworks/maeve-csms/manager/tenancy"
)

const (
	alreadyRevokedBody     = `{"status":"Conflict","error":"already_revoked: the certificate is revoked already"}`
	noIssuedRegisterBody   = `{"status":"Not Implemented","error":"the storage engine of the manager does not keep issued certificates"}`
	otherStationOfA        = "aaaa.CP002"
	issuedCertificatesPath = "/cs/%s/issued-certificates"
	revokePath             = "/cs/%s/issued-certificates/%s/revoke"
)

// issuedFixture is the register of the issued certificates of a test, with an intermediate
// of each org that signed them.
type issuedFixture struct {
	engine  *inmemory.Store
	clock   *clockTest.FakePassiveClock
	issuers map[string]*store.TrustAnchor
	serial  int
}

func newIssuedFixture(t *testing.T, engine *inmemory.Store, clock *clockTest.FakePassiveClock, orgIds ...string) *issuedFixture {
	t.Helper()
	now := clock.Now()
	root := pkitest.NewRoot(t, "Station Root", validAt(now))
	issuing := root.NewCA(t, "Station Issuing CA", validAt(now))
	ca := &store.PlatformIssuingCA{CertificatePem: issuing.Pem, RootCertificatePem: root.Pem, KeyRef: "file:///keys/station-issuing-g1.pem"}
	require.NoError(t, engine.AddPlatformIssuingCA(context.Background(), ca))

	f := &issuedFixture{engine: engine, clock: clock, issuers: map[string]*store.TrustAnchor{}}
	for _, orgId := range orgIds {
		keyRef := "file:///keys/station-tenant-" + orgId + "-g1.pem"
		anchor := &store.TrustAnchor{
			OrgId:          orgId,
			Kind:           store.TrustAnchorPlatformIntermediate,
			Label:          "G1",
			CertificatePem: issuing.NewCA(t, "Station CA "+orgId, validAt(now)).Pem,
			KeyRef:         &keyRef,
			IssuingCAId:    &ca.Id,
			ChainPem:       issuing.Pem,
			Generation:     1,
		}
		require.NoError(t, engine.AddSigningIntermediate(context.Background(), anchor))
		f.issuers[orgId] = anchor
	}
	return f
}

// issue records a certificate of the charge station of the org, a minute after the one
// before, and returns it.
func (f *issuedFixture) issue(t *testing.T, orgId, stationKey string) *store.IssuedCertificate {
	t.Helper()
	f.serial++
	f.clock.SetTime(f.clock.Now().Add(time.Minute))
	now := f.clock.Now()
	serial := fmt.Sprintf("%x", 0x1000+f.serial)
	sum := sha256.Sum256([]byte(orgId + serial))
	cert := &store.IssuedCertificate{
		OrgId:                   orgId,
		SerialNumber:            serial,
		IssuerFingerprintSHA256: f.issuers[orgId].FingerprintSHA256,
		StationKey:              stationKey,
		FingerprintSHA256:       hex.EncodeToString(sum[:]),
		NotBefore:               now.Add(-5 * time.Minute),
		NotAfter:                now.AddDate(1, 0, 0),
	}
	require.NoError(t, f.engine.RecordIssuedCertificate(context.Background(), cert))
	return cert
}

func (f *issuedFixture) stored(t *testing.T, orgId, serial string) *store.IssuedCertificate {
	t.Helper()
	cert, err := f.engine.GetIssuedCertificate(context.Background(), orgId, serial)
	require.NoError(t, err)
	require.NotNil(t, cert)
	return cert
}

// issuedJSON is the certificate as the API shows it while it is not revoked.
func issuedJSON(cert *store.IssuedCertificate, chargeStationId string) string {
	return `{
		"serialNumber": "` + cert.SerialNumber + `",
		"chargeStationId": "` + chargeStationId + `",
		"issuerFingerprintSha256": "` + cert.IssuerFingerprintSHA256 + `",
		"fingerprintSha256": "` + cert.FingerprintSHA256 + `",
		"notBefore": "` + jsonTime(cert.NotBefore) + `",
		"notAfter": "` + jsonTime(cert.NotAfter) + `",
		"createdAt": "` + jsonTime(cert.CreatedAt) + `"
	}`
}

// jsonTime is the time as the API shows it.
func jsonTime(at time.Time) string {
	return at.UTC().Format(time.RFC3339)
}

func revokeBody(reason string) string {
	return `{"reason":"` + reason + `"}`
}

func TestListIssuedCertificates(t *testing.T) {
	m := newMultiTenant(t)
	f := newIssuedFixture(t, m.engine, m.clock, orgA, orgB)
	first := f.issue(t, orgA, stationOfA)
	f.issue(t, orgA, otherStationOfA)
	second := f.issue(t, orgA, stationOfA)
	third := f.issue(t, orgA, stationOfA)
	f.issue(t, orgB, stationOfB)
	r := m.router(t)
	callerOfA := callerOf(orgA, tenancy.OrgScopeSelf)

	t.Run("the certificates of the charge station, the newest first", func(t *testing.T) {
		rr := inSpec(t, r, as(callerOfA, http.MethodGet, fmt.Sprintf(issuedCertificatesPath, stationOfA), ""))
		require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
		assert.JSONEq(t, `{"items":[`+issuedJSON(third, "CP001")+`,`+issuedJSON(second, "CP001")+`,`+issuedJSON(first, "CP001")+`],"nextCursor":null}`, rr.Body.String())
	})

	t.Run("one page at a time", func(t *testing.T) {
		rr := inSpec(t, r, as(callerOfA, http.MethodGet, fmt.Sprintf(issuedCertificatesPath, stationOfA)+"?limit=2", ""))
		require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
		page := decode[api.IssuedCertificatePage](t, rr)
		require.Len(t, page.Items, 2)
		assert.Equal(t, []string{third.SerialNumber, second.SerialNumber}, []string{page.Items[0].SerialNumber, page.Items[1].SerialNumber})
		require.NotNil(t, page.NextCursor)

		rr = inSpec(t, r, as(callerOfA, http.MethodGet, fmt.Sprintf(issuedCertificatesPath, stationOfA)+"?limit=2&cursor="+*page.NextCursor, ""))
		require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
		assert.JSONEq(t, `{"items":[`+issuedJSON(first, "CP001")+`],"nextCursor":null}`, rr.Body.String())
	})

	t.Run("a charge station without certificates", func(t *testing.T) {
		require.NoError(t, m.engine.SetChargeStationAuth(context.Background(), "aaaa.CP003",
			&store.ChargeStationAuth{SecurityProfile: store.TLSWithClientSideCertificates, OrgId: orgA}))
		rr := inSpec(t, r, as(callerOfA, http.MethodGet, fmt.Sprintf(issuedCertificatesPath, "aaaa.CP003"), ""))
		require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
		assert.JSONEq(t, `{"items":[],"nextCursor":null}`, rr.Body.String())
	})

	t.Run("a cursor that is not one of a page", func(t *testing.T) {
		rr := inSpec(t, r, as(callerOfA, http.MethodGet, fmt.Sprintf(issuedCertificatesPath, stationOfA)+"?cursor=nonsense", ""))
		require.Equal(t, http.StatusBadRequest, rr.Code, rr.Body.String())
		assert.JSONEq(t, `{"status":"Bad Request","error":"cursor is not the nextCursor of a page"}`, rr.Body.String())
	})

	t.Run("a limit out of range", func(t *testing.T) {
		for _, limit := range []string{"0", "201"} {
			rr := serve(r, as(callerOfA, http.MethodGet, fmt.Sprintf(issuedCertificatesPath, stationOfA)+"?limit="+limit, ""))
			assert.Equal(t, http.StatusBadRequest, rr.Code, limit)
		}
	})

	t.Run("a charge station of another tenant", func(t *testing.T) {
		rr := inSpec(t, r, as(callerOfA, http.MethodGet, fmt.Sprintf(issuedCertificatesPath, stationOfB), ""))
		require.Equal(t, http.StatusNotFound, rr.Code, rr.Body.String())
		assert.JSONEq(t, notFoundBody, rr.Body.String())
	})

	t.Run("a partner sees the certificates of its tenants", func(t *testing.T) {
		partner := callerOf(orgPartner, tenancy.OrgScopeSubtree)
		rr := inSpec(t, r, as(partner, http.MethodGet, fmt.Sprintf(issuedCertificatesPath, stationOfB), ""))
		require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
		assert.Len(t, decode[api.IssuedCertificatePage](t, rr).Items, 1)
	})

	t.Run("a suspended tenant still reads them", func(t *testing.T) {
		m.setTenantStatus(t, orgA, store.TenantStatusSuspended)
		t.Cleanup(func() { m.setTenantStatus(t, orgA, store.TenantStatusActive) })
		rr := inSpec(t, r, as(callerOfA, http.MethodGet, fmt.Sprintf(issuedCertificatesPath, stationOfA), ""))
		require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	})

	t.Run("without the permission to read charge stations", func(t *testing.T) {
		caller := callerOf(orgA, tenancy.OrgScopeSelf)
		caller.Perms = slices.DeleteFunc(slices.Clone(tenancy.AllPermissions), func(p string) bool { return p == tenancy.PermStationRead })
		rr := inSpec(t, r, as(caller, http.MethodGet, fmt.Sprintf(issuedCertificatesPath, stationOfA), ""))
		require.Equal(t, http.StatusForbidden, rr.Code, rr.Body.String())
	})
}

func TestRevokeIssuedCertificate(t *testing.T) {
	m := newMultiTenant(t)
	f := newIssuedFixture(t, m.engine, m.clock, orgA, orgB)
	cert := f.issue(t, orgA, stationOfA)
	ofOtherStation := f.issue(t, orgA, otherStationOfA)
	ofB := f.issue(t, orgB, stationOfB)
	m.clock.SetTime(m.clock.Now().Add(time.Hour))
	r, fixture := m.withEvents(t)
	callerOfA := callerOf(orgA, tenancy.OrgScopeSelf)
	revoke := func(caller *tenancy.Principal, stationKey, serial, reason string) *http.Request {
		return as(caller, http.MethodPost, fmt.Sprintf(revokePath, stationKey, serial), revokeBody(reason))
	}

	rr := inSpec(t, r, revoke(callerOfA, stationOfA, cert.SerialNumber, "keyCompromise"))
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	now := m.clock.Now()
	assert.JSONEq(t, `{
		"serialNumber": "`+cert.SerialNumber+`",
		"chargeStationId": "CP001",
		"issuerFingerprintSha256": "`+cert.IssuerFingerprintSHA256+`",
		"fingerprintSha256": "`+cert.FingerprintSHA256+`",
		"notBefore": "`+jsonTime(cert.NotBefore)+`",
		"notAfter": "`+jsonTime(cert.NotAfter)+`",
		"createdAt": "`+jsonTime(cert.CreatedAt)+`",
		"revokedAt": "`+jsonTime(now)+`",
		"revocationReason": "keyCompromise",
		"revokedBy": "user:test"
	}`, rr.Body.String())

	t.Run("the gateway is told: it is in the revoked certificates of the org", func(t *testing.T) {
		revoked, err := m.engine.ListRevokedCertificates(context.Background(), orgA, now)
		require.NoError(t, err)
		require.Len(t, revoked, 1)
		assert.Equal(t, cert.SerialNumber, revoked[0].SerialNumber)
		assert.Equal(t, cert.IssuerFingerprintSHA256, revoked[0].IssuerFingerprintSHA256)
	})

	t.Run("the event", func(t *testing.T) {
		evs := fixture.Take(t)
		require.Len(t, evs, 1)
		ev := evs[0]
		assert.Equal(t, events.TypePkiCertificateRevoked, ev.Type)
		assert.Equal(t, orgA, ev.OrgId)
		assert.Equal(t, "urn:cpms:"+orgA+":station_certificate/"+cert.SerialNumber, ev.Subject)
		assert.Equal(t, "user:test", ev.Actor)
		assert.Equal(t, now, ev.Time)
		assert.JSONEq(t, `{
			"org_id": "`+orgA+`",
			"station_key": "aaaa.CP001",
			"station_id": "CP001",
			"serial_number": "`+cert.SerialNumber+`",
			"issuer_fingerprint_sha256": "`+cert.IssuerFingerprintSHA256+`",
			"fingerprint_sha256": "`+cert.FingerprintSHA256+`",
			"not_before": "`+cert.NotBefore.UTC().Format(time.RFC3339Nano)+`",
			"not_after": "`+cert.NotAfter.UTC().Format(time.RFC3339Nano)+`",
			"reason": "keyCompromise",
			"revoked_at": "`+now.UTC().Format(time.RFC3339Nano)+`",
			"revoked_by": "user:test"
		}`, string(ev.Data))
	})

	t.Run("a second time", func(t *testing.T) {
		rr := inSpec(t, r, revoke(callerOfA, stationOfA, cert.SerialNumber, "superseded"))
		require.Equal(t, http.StatusConflict, rr.Code, rr.Body.String())
		assert.JSONEq(t, alreadyRevokedBody, rr.Body.String())
		assert.Equal(t, "keyCompromise", *f.stored(t, orgA, cert.SerialNumber).RevocationReason, "the first revocation stays")
		assert.Empty(t, fixture.Take(t))
	})

	t.Run("a certificate of another charge station of the org", func(t *testing.T) {
		rr := inSpec(t, r, revoke(callerOfA, stationOfA, ofOtherStation.SerialNumber, "keyCompromise"))
		require.Equal(t, http.StatusNotFound, rr.Code, rr.Body.String())
		assert.JSONEq(t, notFoundBody, rr.Body.String())
		assert.Nil(t, f.stored(t, orgA, ofOtherStation.SerialNumber).RevokedAt)
		assert.Empty(t, fixture.Take(t))
	})

	t.Run("a certificate of a charge station of another tenant", func(t *testing.T) {
		for _, stationKey := range []string{stationOfB, stationOfA} {
			rr := inSpec(t, r, revoke(callerOfA, stationKey, ofB.SerialNumber, "keyCompromise"))
			require.Equal(t, http.StatusNotFound, rr.Code, rr.Body.String())
			assert.JSONEq(t, notFoundBody, rr.Body.String())
		}
		assert.Nil(t, f.stored(t, orgB, ofB.SerialNumber).RevokedAt)
		assert.Empty(t, fixture.Take(t))
	})

	t.Run("a serial number that the org did not issue", func(t *testing.T) {
		for _, serial := range []string{"abcdef", "0", "000"} {
			rr := inSpec(t, r, revoke(callerOfA, stationOfA, serial, "keyCompromise"))
			require.Equal(t, http.StatusNotFound, rr.Code, "%s: %s", serial, rr.Body.String())
		}
	})

	t.Run("a serial number with leading zeros", func(t *testing.T) {
		other := f.issue(t, orgA, stationOfA)
		rr := inSpec(t, r, revoke(callerOfA, stationOfA, "000"+other.SerialNumber, "superseded"))
		require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
		assert.Equal(t, other.SerialNumber, decode[api.IssuedCertificate](t, rr).SerialNumber)
		assert.Len(t, fixture.Take(t), 1)
	})

	t.Run("who acts for the caller", func(t *testing.T) {
		other := f.issue(t, orgA, stationOfA)
		caller := callerOf(orgA, tenancy.OrgScopeSelf)
		caller.Actor = "user:support"
		rr := inSpec(t, r, revoke(caller, stationOfA, other.SerialNumber, "cessationOfOperation"))
		require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
		assert.Equal(t, "user:test;act=user:support", *decode[api.IssuedCertificate](t, rr).RevokedBy)
		evs := fixture.Take(t)
		require.Len(t, evs, 1)
		assert.Equal(t, "user:test;act=user:support", eventstest.Data[events.PkiCertificateRevokedData](t, evs[0]).RevokedBy)
	})

	t.Run("requests that the specification refuses", func(t *testing.T) {
		other := f.issue(t, orgA, stationOfA)
		for name, req := range map[string]*http.Request{
			"an upper case serial number":    revoke(callerOfA, stationOfA, "ABCDEF", "keyCompromise"),
			"a serial number of 41 digits":   revoke(callerOfA, stationOfA, "1234567890123456789012345678901234567890a", "keyCompromise"),
			"a reason that is not one":       revoke(callerOfA, stationOfA, other.SerialNumber, "lost"),
			"no reason":                      as(callerOfA, http.MethodPost, fmt.Sprintf(revokePath, stationOfA, other.SerialNumber), `{}`),
			"no body":                        as(callerOfA, http.MethodPost, fmt.Sprintf(revokePath, stationOfA, other.SerialNumber), ""),
			"a serial number that is no hex": revoke(callerOfA, stationOfA, "xyz", "keyCompromise"),
		} {
			require.Error(t, specProblem(t, req), name)
			rr := serve(r, req)
			assert.Equal(t, http.StatusBadRequest, rr.Code, "%s: %s", name, rr.Body.String())
		}
		assert.Nil(t, f.stored(t, orgA, other.SerialNumber).RevokedAt)
		assert.Empty(t, fixture.Take(t))
	})

	t.Run("without the permission to manage the station PKI", func(t *testing.T) {
		other := f.issue(t, orgA, stationOfA)
		caller := callerOf(orgA, tenancy.OrgScopeSelf)
		caller.Perms = slices.DeleteFunc(slices.Clone(tenancy.AllPermissions), func(p string) bool { return p == tenancy.PermPkiManage })
		rr := inSpec(t, r, revoke(caller, stationOfA, other.SerialNumber, "keyCompromise"))
		require.Equal(t, http.StatusForbidden, rr.Code, rr.Body.String())
		assert.Nil(t, f.stored(t, orgA, other.SerialNumber).RevokedAt)
	})

	// a suspension never keeps a tenant from taking trust away from a certificate
	for _, status := range []store.TenantStatus{store.TenantStatusSuspended, store.TenantStatusCancelled} {
		t.Run("a "+string(status)+" tenant still revokes", func(t *testing.T) {
			other := f.issue(t, orgA, stationOfA)
			m.setTenantStatus(t, orgA, status)
			t.Cleanup(func() { m.setTenantStatus(t, orgA, store.TenantStatusActive) })
			rr := inSpec(t, r, revoke(callerOfA, stationOfA, other.SerialNumber, "keyCompromise"))
			require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
			assert.NotNil(t, f.stored(t, orgA, other.SerialNumber).RevokedAt)
			evs := fixture.Take(t)
			require.Len(t, evs, 1)
			assert.Equal(t, events.TypePkiCertificateRevoked, evs[0].Type)
		})
	}

	t.Run("a partner revokes for its tenant", func(t *testing.T) {
		partner := callerOf(orgPartner, tenancy.OrgScopeSubtree)
		rr := inSpec(t, r, revoke(partner, stationOfB, ofB.SerialNumber, "unspecified"))
		require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
		evs := fixture.Take(t)
		require.Len(t, evs, 1)
		assert.Equal(t, orgB, evs[0].OrgId, "the event is the one of the org of the certificate")
	})
}

// withEngine returns the router of an API server of m on the engine, whose domain events
// the returned fixture records.
func (m *multiTenant) withEngine(t *testing.T, engine store.Engine) (*chi.Mux, *eventstest.Fixture) {
	t.Helper()
	fixture := eventstest.New(m.engine, "", m.clock)
	srv, err := api.NewServer(fixture.Engine(engine), m.clock, nil, fixture.Events, api.WithScoper(m.scoper))
	require.NoError(t, err)
	return routerOf(t, srv, m.scoper, func(r *http.Request) *tenancy.Principal {
		p, _ := tenancy.FromContext(r.Context())
		return p
	}), fixture
}

// A revocation that cannot be stored changes nothing: no event without the revocation.
func TestRevokeIssuedCertificateThatCannotBeStored(t *testing.T) {
	m := newMultiTenant(t)
	f := newIssuedFixture(t, m.engine, m.clock, orgA)
	cert := f.issue(t, orgA, stationOfA)
	failure := errors.New("the database is gone")
	r, fixture := m.withEngine(t, failingRevocation{Store: m.engine, err: failure})

	rr := inSpec(t, r, as(callerOf(orgA, tenancy.OrgScopeSelf), http.MethodPost, fmt.Sprintf(revokePath, stationOfA, cert.SerialNumber), revokeBody("keyCompromise")))
	require.Equal(t, http.StatusInternalServerError, rr.Code, rr.Body.String())
	assert.Nil(t, f.stored(t, orgA, cert.SerialNumber).RevokedAt)
	assert.Empty(t, fixture.Take(t), "the event rolls back with the revocation")
}

// failingRevocation is a store whose revocations fail.
type failingRevocation struct {
	*inmemory.Store
	err error
}

func (s failingRevocation) RevokeIssuedCertificate(context.Context, string, string, string, string, time.Time) (bool, error) {
	return false, s.err
}

// noIssuedRegister is a store that keeps no register of issued certificates, like the
// Firestore engine.
type noIssuedRegister struct {
	*inmemory.Store
}

func (noIssuedRegister) GetIssuedCertificate(context.Context, string, string) (*store.IssuedCertificate, error) {
	return nil, store.ErrNotImplemented
}

func (noIssuedRegister) ListIssuedCertificates(context.Context, string, string, store.PageRequest) ([]*store.IssuedCertificate, string, error) {
	return nil, "", store.ErrNotImplemented
}

func (noIssuedRegister) RevokeIssuedCertificate(context.Context, string, string, string, string, time.Time) (bool, error) {
	return false, store.ErrNotImplemented
}

// A manager whose storage engine keeps no issued certificates says so.
func TestIssuedCertificatesWithoutARegister(t *testing.T) {
	m := newMultiTenant(t)
	r, _ := m.withEngine(t, noIssuedRegister{m.engine})
	callerOfA := callerOf(orgA, tenancy.OrgScopeSelf)

	for what, req := range map[string]*http.Request{
		"list":   as(callerOfA, http.MethodGet, fmt.Sprintf(issuedCertificatesPath, stationOfA), ""),
		"revoke": as(callerOfA, http.MethodPost, fmt.Sprintf(revokePath, stationOfA, "abc"), revokeBody("keyCompromise")),
	} {
		rr := inSpec(t, r, req)
		require.Equal(t, http.StatusNotImplemented, rr.Code, "%s: %s", what, rr.Body.String())
		assert.JSONEq(t, noIssuedRegisterBody, rr.Body.String(), what)
	}
}

// In single-tenant mode the key of a charge station is its id, also with a ".".
func TestIssuedCertificatesInSingleTenantMode(t *testing.T) {
	c := clockTest.NewFakePassiveClock(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC))
	engine := inmemory.NewStore(c)
	f := newIssuedFixture(t, engine, c, testOrgId)
	require.NoError(t, engine.SetChargeStationAuth(context.Background(), "site.CP001",
		&store.ChargeStationAuth{SecurityProfile: store.TLSWithClientSideCertificates, OrgId: testOrgId}))
	cert := f.issue(t, testOrgId, "site.CP001")
	r := newSingleTenantRouter(t, engine, c, nil)

	rr := inSpec(t, r, as(nil, http.MethodGet, fmt.Sprintf(issuedCertificatesPath, "site.CP001"), ""))
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	assert.JSONEq(t, `{"items":[`+issuedJSON(cert, "site.CP001")+`],"nextCursor":null}`, rr.Body.String())

	rr = inSpec(t, r, as(nil, http.MethodPost, fmt.Sprintf(revokePath, "site.CP001", cert.SerialNumber), revokeBody("superseded")))
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	assert.Equal(t, "site.CP001", decode[api.IssuedCertificate](t, rr).ChargeStationId)
}
