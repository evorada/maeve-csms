// SPDX-License-Identifier: Apache-2.0

package ocpp201_test

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	handlers201 "github.com/thoughtworks/maeve-csms/manager/handlers/ocpp201"
	"github.com/thoughtworks/maeve-csms/manager/ocpp/ocpp201"
	"github.com/thoughtworks/maeve-csms/manager/pki"
	"github.com/thoughtworks/maeve-csms/manager/pki/pkitest"
	"github.com/thoughtworks/maeve-csms/manager/services"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/store/inmemory"
	"github.com/thoughtworks/maeve-csms/manager/tenancy"
	"github.com/thoughtworks/maeve-csms/manager/testutil"
	"k8s.io/utils/clock"
)

type mockCertificateProvider struct{}

func (m mockCertificateProvider) ProvideCertificate(context.Context, services.CertificateType, string, string) (pemEncodedCertificateChain string, err error) {
	block := pem.Block{
		Type:  "CERTIFICATE",
		Bytes: []byte("test"),
	}
	return string(pem.EncodeToMemory(&block)), nil
}

func TestSignCertificateHandler(t *testing.T) {
	engine := inmemory.NewStore(clock.RealClock{})

	typ := ocpp201.CertificateSigningUseEnumTypeV2GCertificate
	req := &ocpp201.SignCertificateRequestJson{
		CertificateType: &typ,
		Csr:             "test",
	}

	handler := handlers201.SignCertificateHandler{
		ChargeStationCertificateProvider: mockCertificateProvider{},
		Store:                            engine,
	}

	tracer, exporter := testutil.GetTracer()

	func() {
		ctx, span := tracer.Start(context.Background(), t.Name())
		defer span.End()

		response, err := handler.HandleCall(ctx, "test", req)
		require.NoError(t, err)

		resp, ok := response.(*ocpp201.SignCertificateResponseJson)
		require.True(t, ok)
		require.Equal(t, ocpp201.GenericStatusEnumTypeAccepted, resp.Status)
	}()

	testutil.AssertSpan(t, &exporter.GetSpans()[0], t.Name(), map[string]any{
		"sign_cert.cert_type": "V2GCertificate",
		"request.status":      "Accepted",
	})

	certs, err := engine.LookupChargeStationInstallCertificates(context.Background(), "test")
	require.NoError(t, err)
	require.Len(t, certs.Certificates, 1)
	require.Equal(t, store.CertificateTypeEVCC, certs.Certificates[0].CertificateType)
	require.Equal(t, store.CertificateInstallationPending, certs.Certificates[0].CertificateInstallationStatus)
}

// tenantLocalProvider returns the tenant_local provider of a manager in single-tenant mode
// whose org signs with a CA under an issuing CA of the station PKI; without an issuing CA
// when withIssuingCA is false.
func tenantLocalProvider(t *testing.T, engine *inmemory.Store, withIssuingCA bool) *services.TenantLocalChargeStationCertificateProvider {
	t.Helper()
	ctx := context.Background()
	keys := &pki.FileKeyManager{Dir: t.TempDir()}
	if withIssuingCA {
		root := pkitest.NewRoot(t, "Station Root")
		keyRef, err := keys.CreateSigningKey(ctx, "station-issuing-g1")
		require.NoError(t, err)
		signer, err := keys.Signer(ctx, keyRef)
		require.NoError(t, err)
		issuing := root.NewCAFor(t, "Station Issuing CA G1", signer.Public(),
			pkitest.Validity(time.Now().Add(-time.Hour), time.Now().AddDate(10, 0, 0)))
		ca := &store.PlatformIssuingCA{CertificatePem: issuing.Pem, RootCertificatePem: root.Pem, KeyRef: keyRef}
		require.NoError(t, engine.AddPlatformIssuingCA(ctx, ca))
		require.NoError(t, engine.SetActivePlatformIssuingCA(ctx, ca.Id))
	}
	resolver := &tenancy.Resolver{Tenants: engine, Stations: engine, DefaultOrgId: store.LegacyOrgId}
	return &services.TenantLocalChargeStationCertificateProvider{
		Trust:    engine,
		Certs:    engine,
		Tx:       engine,
		Stations: resolver,
		OrgNames: &tenancy.ConfigProvider{Resolver: resolver},
		// the organization of the certificates of a manager in single-tenant mode
		FallbackOrgNames: []string{"Charge Co"},
		CAs: &pki.TenantCAProvisioner{
			Trust: engine, Tenants: engine, Keys: keys, Tx: engine,
			Config: pki.CAConfig{TenantKeyPrefix: "station-tenant-", IntermediateValidity: 5 * 365 * 24 * time.Hour,
				RotateBefore: 180 * 24 * time.Hour, DefaultOrgId: store.LegacyOrgId},
		},
		Keys: keys,
	}
}

// stationCSR returns a certificate request of a new P-256 key for the common name.
func stationCSR(t *testing.T, commonName string) string {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	der, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{
		Subject: pkix.Name{CommonName: commonName, Organization: []string{"Charge Co"}},
	}, key)
	require.NoError(t, err)
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE REQUEST", Bytes: der}))
}

func TestSignCertificateHandlerWithTenantLocal(t *testing.T) {
	typ := ocpp201.CertificateSigningUseEnumTypeChargingStationCertificate

	tests := map[string]struct {
		commonName    string
		withIssuingCA bool
		status        ocpp201.GenericStatusEnumType
		// err is the error that is recorded on the span when the request is refused
		err error
	}{
		"a valid request":       {commonName: "cs001", withIssuingCA: true, status: ocpp201.GenericStatusEnumTypeAccepted},
		"another common name":   {commonName: "cs002", withIssuingCA: true, status: ocpp201.GenericStatusEnumTypeRejected, err: services.ErrCommonNameMismatch},
		"no issuing CA to sign": {commonName: "cs001", status: ocpp201.GenericStatusEnumTypeRejected, err: pki.ErrNoIssuingCA},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			engine := inmemory.NewStore(clock.RealClock{})
			handler := handlers201.SignCertificateHandler{
				ChargeStationCertificateProvider: tenantLocalProvider(t, engine, tc.withIssuingCA),
				Store:                            engine,
			}
			tracer, exporter := testutil.GetTracer()

			func() {
				ctx, span := tracer.Start(context.Background(), t.Name())
				defer span.End()

				response, err := handler.HandleCall(ctx, "cs001", &ocpp201.SignCertificateRequestJson{
					CertificateType: &typ,
					Csr:             stationCSR(t, tc.commonName),
				})
				require.NoError(t, err)
				require.Equal(t, tc.status, response.(*ocpp201.SignCertificateResponseJson).Status)
			}()

			spans := exporter.GetSpans()
			testutil.AssertSpan(t, &spans[0], t.Name(), map[string]any{
				"sign_cert.cert_type": "ChargingStationCertificate",
				"request.status":      string(tc.status),
			})

			certs, err := engine.LookupChargeStationInstallCertificates(context.Background(), "cs001")
			require.NoError(t, err)
			if tc.err == nil {
				require.NotNil(t, certs)
				require.Len(t, certs.Certificates, 1)
				assert.Equal(t, store.CertificateTypeChargeStation, certs.Certificates[0].CertificateType)
				assert.Equal(t, store.CertificateInstallationPending, certs.Certificates[0].CertificateInstallationStatus)
				chain, err := pki.ParseCertificateChainPEM(certs.Certificates[0].CertificateData)
				require.NoError(t, err)
				require.Len(t, chain, 3)
				assert.Equal(t, "cs001", chain[0].Subject.CommonName)
				assert.Empty(t, spans[0].Events)
				return
			}

			if certs != nil {
				assert.Empty(t, certs.Certificates)
			}
			require.Len(t, spans[0].Events, 1, "the error is recorded on the span")
			assert.Equal(t, "exception", spans[0].Events[0].Name)
			var message string
			for _, attr := range spans[0].Events[0].Attributes {
				if attr.Key == "exception.message" {
					message = attr.Value.AsString()
				}
			}
			assert.Contains(t, message, tc.err.Error())
		})
	}
}
