// SPDX-License-Identifier: Apache-2.0

package server_test

import (
	"context"
	"crypto/x509"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/thoughtworks/maeve-csms/manager/controlplane"
	"github.com/thoughtworks/maeve-csms/manager/pki"
	"github.com/thoughtworks/maeve-csms/manager/pki/pkitest"
	"github.com/thoughtworks/maeve-csms/manager/server"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/store/inmemory"
	"github.com/thoughtworks/maeve-csms/manager/tenancy"
	"k8s.io/utils/clock"
)

// A tenant gets its CA as soon as it needs one: when the platform sends a config that
// registers its charge stations with certificates by default, and when one of its charge
// stations is registered with the certificate security profile. The two requests are
// answered before the CA exists.
func TestATenantGetsItsCAWhenItNeedsOne(t *testing.T) {
	ctx, stop := context.WithCancel(context.Background())
	engine := inmemory.NewStore(clock.RealClock{})
	require.NoError(t, engine.PutTenant(ctx, &store.Tenant{OrgId: orgB, Path: store.OrgPathLabel(orgB), Slug: "tenant-bbbb", OrgKey: "bbbb"}))

	// the station PKI of the platform: a root, and an issuing CA whose key the manager has
	keys := &pki.FileKeyManager{Dir: t.TempDir()}
	keyRef, err := keys.CreateSigningKey(ctx, "station-issuing-g1")
	require.NoError(t, err)
	signer, err := keys.Signer(ctx, keyRef)
	require.NoError(t, err)
	now := time.Now()
	root := pkitest.NewRoot(t, "Station Root", pkitest.Validity(now.AddDate(-1, 0, 0), now.AddDate(20, 0, 0)))
	issuing := root.NewCAFor(t, "Station Issuing CA G1", signer.Public(), pkitest.Validity(now.AddDate(0, -1, 0), now.AddDate(10, 0, 0)),
		pkitest.Template(func(template *x509.Certificate) { template.MaxPathLen = 1 }))
	issuingCA := &store.PlatformIssuingCA{CertificatePem: issuing.Pem, RootCertificatePem: root.Pem, KeyRef: keyRef}
	require.NoError(t, engine.AddPlatformIssuingCA(ctx, issuingCA))
	require.NoError(t, engine.SetActivePlatformIssuingCA(ctx, issuingCA.Id))

	resolver := &tenancy.Resolver{Mode: tenancy.ModeMulti, Tenants: engine, Stations: engine, DefaultOrgId: store.LegacyOrgId}
	domainEvents := eventsOf(engine, resolver)
	tenantCAs := pki.NewAutoProvisioner(&pki.TenantCAProvisioner{
		Trust: engine, Tenants: engine, Keys: keys, Tx: engine, Events: domainEvents, Clock: clock.RealClock{},
		Config: pki.CAConfig{TenantKeyPrefix: "station-tenant-", IntermediateValidity: 43800 * time.Hour, RotateBefore: 4380 * time.Hour},
	})
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		tenantCAs.Run(ctx)
	}()
	t.Cleanup(func() {
		stop()
		<-stopped
	})

	platform, verifier := newPlatformVerifier(t)
	internal := server.NewInternalHandler(server.InternalDeps{
		Resolver: resolver, Engine: engine, Verifier: verifier, Scoper: scoperOf(resolver), Events: domainEvents, TenantCAs: tenantCAs,
	})
	apiHandler := server.NewApiHandler(server.ApiDeps{
		Engine: engine, Verifier: verifier, Scoper: scoperOf(resolver), Events: domainEvents, TenantCAs: tenantCAs,
	})

	signingCA := func(orgId string) *store.TrustAnchor {
		t.Helper()
		var anchor *store.TrustAnchor
		require.Eventually(t, func() bool {
			var err error
			anchor, err = engine.GetSigningIntermediate(ctx, orgId)
			return err == nil && anchor != nil
		}, 10*time.Second, 5*time.Millisecond, "the org has no CA")
		return anchor
	}
	noCA := func(orgId string) {
		t.Helper()
		anchor, err := engine.GetSigningIntermediate(ctx, orgId)
		require.NoError(t, err)
		require.Nil(t, anchor)
	}
	do := func(handler http.Handler, method, target, token, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, target, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+token)
		rr := httptest.NewRecorder()
		handler.ServeHTTP(rr, req)
		return rr
	}

	t.Run("the platform sends a config that asks for certificates", func(t *testing.T) {
		provisioner := serviceToken(platform, "svc:provisioner", tenancy.PermTenantManage)
		put := func(config string) {
			t.Helper()
			rr := do(internal, http.MethodPut, controlplane.BasePath+"/tenants/"+orgA, provisioner,
				`{"path":"`+store.OrgPathLabel(orgA)+`","slug":"tenant-aaaa","org_key":"aaaa","hostnames":["a.example.com"],"config":`+config+`}`)
			require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
		}

		put(`{"version":1,"default_security_profile":"SP2"}`)
		noCA(orgA)

		put(`{"version":2,"default_security_profile":"SP3"}`)
		anchor := signingCA(orgA)
		assert.Equal(t, store.TrustAnchorPlatformIntermediate, anchor.Kind)
		assert.Equal(t, "G1", anchor.Label)
		assert.Equal(t, 1, anchor.Generation)
		assert.True(t, anchor.Signing)

		// asked again, the tenant keeps the CA that it has
		put(`{"version":3,"default_security_profile":"SP3"}`)
		rr := do(internal, http.MethodPost, controlplane.BasePath+"/tenants/"+orgA+":suspend", provisioner, "")
		require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
		put(`{"version":4,"default_security_profile":"SP3"}`)
		assert.Never(t, func() bool {
			again, err := engine.GetSigningIntermediate(ctx, orgA)
			return err != nil || again == nil || again.Id != anchor.Id
		}, 100*time.Millisecond, 10*time.Millisecond)
	})

	t.Run("a charge station is registered with the certificate security profile", func(t *testing.T) {
		claims := platform.Claims(time.Now())
		claims["org"] = orgB
		claims["org_scope"] = "self"
		claims["perms"] = tenancy.ManifestPermissions
		operator := platform.Sign(claims)

		rr := do(apiHandler, http.MethodPost, "/api/v0/cs/bbbb.CP100", operator, `{"securityProfile":1,"base64SHA256Password":"DEADBEEF"}`)
		require.Equal(t, http.StatusCreated, rr.Code, rr.Body.String())
		noCA(orgB)

		rr = do(apiHandler, http.MethodPost, "/api/v0/cs/bbbb.CP200", operator, `{"securityProfile":2}`)
		require.Equal(t, http.StatusCreated, rr.Code, rr.Body.String())
		anchor := signingCA(orgB)
		assert.Equal(t, orgB, anchor.OrgId)
		assert.Equal(t, "G1", anchor.Label)
	})
}
