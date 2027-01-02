// SPDX-License-Identifier: Apache-2.0

package api_test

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
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/thoughtworks/maeve-csms/manager/api"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/tenancy"
)

// rootPem returns a certificate in PEM.
func rootPem(t *testing.T) string {
	t.Helper()
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: generateCertificate(t).Raw}))
}

// longRootPem returns a certificate whose PEM is longer than an OCPP 1.6 InstallCertificate
// message may carry (5500 characters).
func longRootPem(t *testing.T) string {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	template := &x509.Certificate{
		SerialNumber:          big.NewInt(42),
		Subject:               pkix.Name{CommonName: "A root with many names"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		BasicConstraintsValid: true,
	}
	for i := range 200 {
		template.DNSNames = append(template.DNSNames, fmt.Sprintf("a-rather-long-host-name-%03d.example.com", i))
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	require.NoError(t, err)
	encoded := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
	require.Greater(t, len(encoded), 5500)
	return encoded
}

// installCertificate is one certificate of a request to install certificates.
type installCertificate struct {
	Type        string `json:"type"`
	Certificate string `json:"certificate"`
	Status      string `json:"status,omitempty"`
}

// installCertificates asks the API to install the certificates on the charge station; the
// answer is checked against the specification.
func (f *commandsFixture) installCertificates(t *testing.T, p *tenancy.Principal, station string, certs ...installCertificate) *httptest.ResponseRecorder {
	t.Helper()
	body, err := json.Marshal(map[string]any{"certificates": certs})
	require.NoError(t, err)
	req := as(p, http.MethodPost, "/cs/"+station+"/certificates", string(body))
	rr := inSpec(t, f.router, req)
	answerInSpec(t, req, rr)
	return rr
}

// speaksSecurityExtension records what is known of the security extension of the charge
// station.
func (f *commandsFixture) speaksSecurityExtension(t *testing.T, station string, supported *bool) {
	t.Helper()
	require.NoError(t, f.engine.SetOcpp16SecurityExtension(context.Background(), station, supported))
}

// toInstall returns the certificates that are kept with the charge station for the
// certificate sync, by type.
func (f *commandsFixture) toInstall(t *testing.T, station string) map[store.CertificateType]*store.ChargeStationInstallCertificate {
	t.Helper()
	certs, err := f.engine.LookupChargeStationInstallCertificates(context.Background(), station)
	require.NoError(t, err)
	kept := map[store.CertificateType]*store.ChargeStationInstallCertificate{}
	if certs == nil {
		return kept
	}
	for _, cert := range certs.Certificates {
		kept[cert.CertificateType] = cert
	}
	return kept
}

func decodeInstallCommands(t *testing.T, rr *httptest.ResponseRecorder) []api.Command {
	t.Helper()
	var got api.InstallCertificateCommands
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &got), rr.Body.String())
	return got.Commands
}

func installPayload(t *testing.T, certificateType, certificate string) string {
	t.Helper()
	payload, err := json.Marshal(map[string]string{"certificateType": certificateType, "certificate": certificate})
	require.NoError(t, err)
	return string(payload)
}

func TestInstallCertificatesOnAStationWithTheSecurityExtension(t *testing.T) {
	ctx := context.Background()
	yes := true
	f := newWrappersFixture(t)
	f.speaksSecurityExtension(t, stationOfA, &yes)
	csms, v2g := rootPem(t), rootPem(t)

	rr := f.installCertificates(t, commandCaller(), stationOfA,
		installCertificate{Type: "CSMS", Certificate: csms},
		installCertificate{Type: "V2G", Certificate: v2g})

	require.Equal(t, http.StatusAccepted, rr.Code, rr.Body.String())
	got := decodeInstallCommands(t, rr)
	require.Len(t, got, 1, "the root certificate of the central system is a command")
	assert.Equal(t, "InstallCertificate", got[0].Action)
	assert.Equal(t, "CP001", got[0].ChargeStationId)
	assert.JSONEq(t, installPayload(t, "CentralSystemRootCertificate", csms), string(got[0].Payload))
	assert.Equal(t, api.CommandStatus(store.CommandStatusSent), got[0].Status)

	// it is the command of the caller, in the org of the charge station
	require.Equal(t, 1, f.storedCommands(t))
	cmd := f.stored(t, got[0].Id.String())
	assert.Equal(t, orgA, cmd.OrgId)
	assert.Equal(t, stationOfA, cmd.StationKey)
	require.NotNil(t, cmd.Actor)
	assert.Equal(t, "user:test", *cmd.Actor)
	require.NotNil(t, cmd.Jti)
	assert.Equal(t, "jti-a", *cmd.Jti)

	// and it went to the charge station as an InstallCertificate call
	calls := f.sentCalls()
	require.Len(t, calls, 1)
	assert.Equal(t, "InstallCertificate", calls[0].Action)
	assert.Equal(t, cmd.Id, calls[0].MessageId)
	assert.JSONEq(t, installPayload(t, "CentralSystemRootCertificate", csms), string(calls[0].RequestPayload))

	// the V2G certificate is kept for the certificate sync, the root certificate is not
	kept := f.toInstall(t, stationOfA)
	require.Len(t, kept, 1)
	require.Contains(t, kept, store.CertificateTypeV2G)
	assert.Equal(t, v2g, kept[store.CertificateTypeV2G].CertificateData)
	assert.Equal(t, store.CertificateInstallationPending, kept[store.CertificateTypeV2G].CertificateInstallationStatus)

	// the answer of the charge station is the result of the command
	f.router16().Handle(ctx, stationOfA, answer(cmd, `{"status":"Accepted"}`))
	assert.Equal(t, store.CommandStatusAccepted, f.stored(t, cmd.Id).Status)
}

func TestInstallCertificatesQueuesOneCommandForEachRootCertificate(t *testing.T) {
	yes := true
	f := newWrappersFixture(t)
	f.speaksSecurityExtension(t, stationOfA, &yes)
	manufacturer, csms := rootPem(t), rootPem(t)

	rr := f.installCertificates(t, commandCaller(), stationOfA,
		installCertificate{Type: "MF", Certificate: manufacturer},
		installCertificate{Type: "CSMS", Certificate: csms, Status: "Rejected"})

	require.Equal(t, http.StatusAccepted, rr.Code, rr.Body.String())
	assert.Empty(t, rr.Header().Get("Location"), "more than one command")
	got := decodeInstallCommands(t, rr)
	require.Len(t, got, 2)
	// in the order of the request
	assert.JSONEq(t, installPayload(t, "ManufacturerRootCertificate", manufacturer), string(got[0].Payload))
	assert.JSONEq(t, installPayload(t, "CentralSystemRootCertificate", csms), string(got[1].Payload))
	// a charge station answers one command at a time
	assert.Equal(t, api.CommandStatus(store.CommandStatusSent), got[0].Status)
	assert.Equal(t, api.CommandStatus(store.CommandStatusQueued), got[1].Status)
	assert.Len(t, f.sentCalls(), 1)
	assert.Empty(t, f.toInstall(t, stationOfA))
}

// An OCPP 2.0.1 charge station that booted gets each of its root certificates in an
// InstallCertificate command. One that it refuses is the result of its command and is not
// kept for the certificate sync, which would send it again outside the queue.
func TestInstallCertificatesOnAnOcpp201ChargeStation(t *testing.T) {
	ctx := context.Background()
	f := newWrappersFixture(t)
	csms, mf, mo, v2g, installed := rootPem(t), rootPem(t), rootPem(t), rootPem(t), rootPem(t)

	rr := f.installCertificates(t, withPerms(commandCaller(), tenancy.PermStationWrite), stationOfA201,
		installCertificate{Type: "CSMS", Certificate: csms},
		installCertificate{Type: "MF", Certificate: mf},
		installCertificate{Type: "MO", Certificate: mo, Status: "Rejected"},
		installCertificate{Type: "V2G", Certificate: v2g},
		installCertificate{Type: "V2G", Certificate: installed, Status: "Accepted"})

	require.Equal(t, http.StatusAccepted, rr.Code, rr.Body.String())
	got := decodeInstallCommands(t, rr)
	require.Len(t, got, 4)
	for i, want := range []string{
		installPayload(t, "CSMSRootCertificate", csms),
		installPayload(t, "ManufacturerRootCertificate", mf),
		installPayload(t, "MORootCertificate", mo),
		installPayload(t, "V2GRootCertificate", v2g),
	} {
		assert.Equal(t, "InstallCertificate", got[i].Action)
		assert.JSONEq(t, want, string(got[i].Payload))
		assert.Equal(t, "ocpp2.0.1", f.stored(t, got[i].Id.String()).OcppVersion)
	}
	kept := f.toInstall(t, stationOfA201)
	require.Len(t, kept, 1, "only the installed one is kept")
	assert.Equal(t, installed, kept[store.CertificateTypeV2G].CertificateData)

	cmd := f.stored(t, got[0].Id.String())
	f.router201().Handle(ctx, stationOfA201, answer(cmd, `{"status":"Rejected"}`))
	assert.Equal(t, store.CommandStatusRejected, f.stored(t, cmd.Id).Status)
	assert.Len(t, f.toInstall(t, stationOfA201), 1, "the refused certificate is not kept for the sync")
}

// An OCPP 2.0.1 charge station that booted is asked for its certificates, for one type or
// for every type, and to delete one, through the queue.
func TestInstalledAndDeletedCertificatesOfAnOcpp201ChargeStation(t *testing.T) {
	ctx := context.Background()
	f := newWrappersFixture(t)
	for query, payload := range map[string]string{
		"?certificateType=V2GCertificateChain": `{"certificateType":["V2GCertificateChain"]}`,
		"":                                     `{}`,
	} {
		rr := f.call(withPerms(commandCaller(), tenancy.PermStationRead), http.MethodGet, "/cs/"+stationOfA201+"/certificates"+query, "")
		require.Equal(t, http.StatusAccepted, rr.Code, rr.Body.String())
		cmd := f.stored(t, *operationResponse(t, rr).OperationId)
		assert.Equal(t, "GetInstalledCertificateIds", cmd.Action)
		assert.Equal(t, "ocpp2.0.1", cmd.OcppVersion)
		assert.JSONEq(t, payload, string(cmd.Payload), query)
		f.router201().Handle(ctx, stationOfA201, answer(cmd, `{"status":"NotFound"}`))
		assert.Equal(t, store.CommandStatusRejected, f.stored(t, cmd.Id).Status)
	}
	query, err := f.engine.LookupChargeStationCertificateQuery(ctx, stationOfA201)
	require.NoError(t, err)
	assert.Nil(t, query, "no certificate query in the store")

	body := `{"certificateHashData":{"hashAlgorithm":"SHA256","issuerNameHash":"aa","issuerKeyHash":"bb","serialNumber":"01"}}`
	rr := f.call(withPerms(commandCaller(), tenancy.PermStationWrite), http.MethodDelete, "/cs/"+stationOfA201+"/certificate", body)
	require.Equal(t, http.StatusAccepted, rr.Code, rr.Body.String())
	cmd := f.stored(t, *operationResponse(t, rr).OperationId)
	assert.Equal(t, "DeleteCertificate", cmd.Action)
	assert.Equal(t, "ocpp2.0.1", cmd.OcppVersion)
	assert.JSONEq(t, body, string(cmd.Payload))
	deletion, err := f.engine.LookupChargeStationCertificateDeletion(ctx, stationOfA201)
	require.NoError(t, err)
	assert.Nil(t, deletion, "no certificate deletion in the store")

	f.router201().Handle(ctx, stationOfA201, answer(cmd, `{"status":"NotFound"}`))
	assert.Equal(t, store.CommandStatusRejected, f.stored(t, cmd.Id).Status)
}

// Without the security extension, and for everything that it has no message for, the
// certificates are kept for the certificate sync as before.
func TestInstallCertificatesKeepsTheCertificatesForTheSync(t *testing.T) {
	yes, no := true, false
	tests := map[string]struct {
		station   string
		supported *bool
		certs     []installCertificate
	}{
		"nothing known of the security extension": {
			station: stationOfA,
			certs:   []installCertificate{{Type: "CSMS"}, {Type: "V2G"}},
		},
		"the security extension is switched off": {
			station: stationOfA, supported: &no,
			certs: []installCertificate{{Type: "CSMS"}, {Type: "MF"}},
		},
		"certificates that the security extension does not install": {
			station: stationOfA, supported: &yes,
			certs: []installCertificate{{Type: "V2G"}, {Type: "MO"}},
		},
		"a root certificate that is installed already": {
			station: stationOfA, supported: &yes,
			certs: []installCertificate{{Type: "CSMS", Status: "Accepted"}},
		},
		"a root certificate of an OCPP 2.0.1 charge station that is installed already": {
			station: stationOfA201,
			certs:   []installCertificate{{Type: "MO", Status: "Accepted"}},
		},
		"a charge station that never booted": {
			station: stationOfAWithoutBoot, supported: &yes,
			certs: []installCertificate{{Type: "CSMS"}},
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			f := newWrappersFixture(t)
			f.speaksSecurityExtension(t, tc.station, tc.supported)
			for i := range tc.certs {
				tc.certs[i].Certificate = rootPem(t)
			}

			rr := f.installCertificates(t, commandCaller(), tc.station, tc.certs...)

			require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
			assert.Empty(t, rr.Body.String())
			assert.Zero(t, f.storedCommands(t))
			assert.Empty(t, f.sentCalls())
			kept := f.toInstall(t, tc.station)
			require.Len(t, kept, len(tc.certs))
			for _, cert := range tc.certs {
				require.Contains(t, kept, store.CertificateType(cert.Type))
				assert.Equal(t, cert.Certificate, kept[store.CertificateType(cert.Type)].CertificateData)
				want := store.CertificateInstallationPending
				if cert.Status != "" {
					want = store.CertificateInstallationStatus(cert.Status)
				}
				assert.Equal(t, want, kept[store.CertificateType(cert.Type)].CertificateInstallationStatus)
			}
		})
	}
}

// A manager without a command queue (the Firestore engine) keeps every certificate for
// the certificate sync, whatever is recorded of the charge station.
func TestInstallCertificatesWithoutACommandQueue(t *testing.T) {
	m := newMultiTenant(t)
	ctx := context.Background()
	yes := true
	require.NoError(t, m.engine.SetChargeStationRuntimeDetails(ctx, stationOfA, &store.ChargeStationRuntimeDetails{OcppVersion: "1.6"}))
	require.NoError(t, m.engine.SetOcpp16SecurityExtension(ctx, stationOfA, &yes))
	r := m.router(t)
	body, err := json.Marshal(map[string]any{"certificates": []installCertificate{{Type: "CSMS", Certificate: rootPem(t)}}})
	require.NoError(t, err)

	req := as(callerOfA(), http.MethodPost, "/cs/"+stationOfA+"/certificates", string(body))
	rr := inSpec(t, r, req)

	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	answerInSpec(t, req, rr)
	certs, err := m.engine.LookupChargeStationInstallCertificates(ctx, stationOfA)
	require.NoError(t, err)
	require.NotNil(t, certs)
	require.Len(t, certs.Certificates, 1)
	assert.Equal(t, store.CertificateTypeCSMS, certs.Certificates[0].CertificateType)
}

// Nothing is kept and nothing is queued when one certificate of the request cannot be
// used.
func TestInstallCertificatesChecksEveryCertificateFirst(t *testing.T) {
	yes := true
	tests := map[string]struct {
		bad   installCertificate
		error string
	}{
		"a certificate that is no PEM certificate": {
			bad:   installCertificate{Type: "CSMS", Certificate: "-----BEGIN PUBLIC KEY-----\nAAAA\n-----END PUBLIC KEY-----\n"},
			error: "invalid certificate",
		},
		"a root certificate that is too long for an InstallCertificate message": {
			bad:   installCertificate{Type: "MF", Certificate: longRootPem(t)},
			error: "invalid_payload: certificate 3",
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			f := newWrappersFixture(t)
			f.speaksSecurityExtension(t, stationOfA, &yes)

			rr := f.installCertificates(t, commandCaller(), stationOfA,
				installCertificate{Type: "CSMS", Certificate: rootPem(t)},
				installCertificate{Type: "V2G", Certificate: rootPem(t)},
				tc.bad)

			require.Equal(t, http.StatusBadRequest, rr.Code, rr.Body.String())
			assert.Contains(t, rr.Body.String(), tc.error)
			assert.Zero(t, f.storedCommands(t))
			assert.Empty(t, f.sentCalls())
			assert.Empty(t, f.toInstall(t, stationOfA))
		})
	}

	t.Run("a long certificate is kept for a charge station without the security extension", func(t *testing.T) {
		f := newWrappersFixture(t)

		rr := f.installCertificates(t, commandCaller(), stationOfA, installCertificate{Type: "MF", Certificate: longRootPem(t)})

		require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
		assert.Len(t, f.toInstall(t, stationOfA), 1)
	})
}

func TestInstallCertificatesNeedsThePermissionToWriteStations(t *testing.T) {
	yes := true
	f := newWrappersFixture(t)
	f.speaksSecurityExtension(t, stationOfA, &yes)
	root := installCertificate{Type: "CSMS", Certificate: rootPem(t)}

	t.Run("the permission of the commands is not enough", func(t *testing.T) {
		p := &tenancy.Principal{Subject: "user:test", OrgId: orgA, OrgScope: tenancy.OrgScopeSelf, Perms: []string{tenancy.PermConnectorCommand}}
		rr := f.installCertificates(t, p, stationOfA, root)
		require.Equal(t, http.StatusForbidden, rr.Code, rr.Body.String())
		assert.Contains(t, rr.Body.String(), "missing permission "+tenancy.PermStationWrite)
	})

	t.Run("the charge station of another tenant is not found", func(t *testing.T) {
		rr := f.installCertificates(t, callerOfB(), stationOfA, root)
		require.Equal(t, http.StatusNotFound, rr.Code, rr.Body.String())
	})

	assert.Zero(t, f.storedCommands(t))
	assert.Empty(t, f.toInstall(t, stationOfA))

	t.Run("it is the only permission that is needed", func(t *testing.T) {
		p := &tenancy.Principal{Subject: "user:test", OrgId: orgA, OrgScope: tenancy.OrgScopeSelf, Perms: []string{tenancy.PermStationWrite}}
		rr := f.installCertificates(t, p, stationOfA, root)
		require.Equal(t, http.StatusAccepted, rr.Code, rr.Body.String())
		assert.Equal(t, 1, f.storedCommands(t))
	})
}

// certificateOf asks for a certificate as the caller and returns the code of the answer.
func certificateOf(t *testing.T, r http.Handler, p *tenancy.Principal, method, hash string) int {
	t.Helper()
	return serve(r, as(p, method, "/certificate/"+hash, "")).Code
}

func uploadCertificate(t *testing.T, r http.Handler, p *tenancy.Principal, orgId, pemCert string) *httptest.ResponseRecorder {
	t.Helper()
	body := map[string]string{"certificate": pemCert}
	if orgId != "" {
		body["orgId"] = orgId
	}
	return inSpec(t, r, as(p, http.MethodPost, "/certificate", jsonBody(t, body)))
}

// An org neither reads nor deletes the certificate of another one, and the answers are
// those for a certificate that does not exist. The gateway keeps finding it.
func TestCertificatesBelongToAnOrg(t *testing.T) {
	ctx := context.Background()
	m := newMultiTenant(t)
	r := m.router(t)
	cert := generateCertificate(t)
	pemCert := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Raw}))
	hash := getCertificateHash(cert)

	require.Equal(t, http.StatusCreated, uploadCertificate(t, r, callerOfA(), "", pemCert).Code)

	assert.Equal(t, http.StatusNotFound, certificateOf(t, r, callerOfB(), http.MethodGet, hash))
	assert.Equal(t, http.StatusNoContent, certificateOf(t, r, callerOfB(), http.MethodDelete, hash))
	assert.Equal(t, http.StatusOK, certificateOf(t, r, callerOfA(), http.MethodGet, hash))

	// not when B has the same certificate either
	require.Equal(t, http.StatusCreated, uploadCertificate(t, r, callerOfB(), "", pemCert).Code)
	assert.Equal(t, http.StatusNoContent, certificateOf(t, r, callerOfB(), http.MethodDelete, hash))
	assert.Equal(t, http.StatusNotFound, certificateOf(t, r, callerOfB(), http.MethodGet, hash))
	assert.Equal(t, http.StatusOK, certificateOf(t, r, callerOfA(), http.MethodGet, hash))
	got, err := m.engine.LookupCertificate(ctx, hash)
	require.NoError(t, err)
	assert.Equal(t, pemCert, got)

	assert.Equal(t, http.StatusNoContent, certificateOf(t, r, callerOfA(), http.MethodDelete, hash))
	got, err = m.engine.LookupCertificate(ctx, hash)
	require.NoError(t, err)
	assert.Empty(t, got)
}

func TestUploadWithoutACertificate(t *testing.T) {
	r := newMultiTenant(t).router(t)

	assert.Equal(t, http.StatusBadRequest, uploadCertificate(t, r, callerOfA(), "", "not a certificate").Code)
}

func TestUploadCertificateForAnotherOrg(t *testing.T) {
	m := newMultiTenant(t)
	r := m.router(t)
	cert := generateCertificate(t)
	pemCert := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Raw}))
	hash := getCertificateHash(cert)
	partner := callerOf(orgPartner, tenancy.OrgScopeSubtree)

	assert.Equal(t, http.StatusNotFound, uploadCertificate(t, r, callerOfB(), orgA, pemCert).Code, "an org outside the scope")
	assert.Equal(t, http.StatusBadRequest, uploadCertificate(t, r, partner, "", pemCert).Code, "a caller whose own org is no tenant names the org")
	require.Equal(t, http.StatusCreated, uploadCertificate(t, r, partner, orgA, pemCert).Code)

	assert.Equal(t, http.StatusOK, certificateOf(t, r, callerOfA(), http.MethodGet, hash))
	assert.Equal(t, http.StatusNotFound, certificateOf(t, r, callerOfB(), http.MethodGet, hash))
	assert.Equal(t, http.StatusNoContent, certificateOf(t, r, partner, http.MethodDelete, hash))
	assert.Equal(t, http.StatusNotFound, certificateOf(t, r, callerOfA(), http.MethodGet, hash))
}

// The certificates from before they had an org are out of reach of the tenants; the
// default org has them.
func TestCertificatesWithoutAnOrg(t *testing.T) {
	m := newMultiTenant(t)
	r := m.router(t)
	cert := generateCertificate(t)
	pemCert := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Raw}))
	hash := getCertificateHash(cert)
	require.NoError(t, m.engine.SetCertificate(context.Background(), store.LegacyOrgId, pemCert))

	assert.Equal(t, http.StatusNoContent, certificateOf(t, r, callerOfA(), http.MethodDelete, hash))
	defaultCaller := callerOf(testOrgId, tenancy.OrgScopeSelf)
	assert.Equal(t, http.StatusOK, certificateOf(t, r, defaultCaller, http.MethodGet, hash))
	assert.Equal(t, http.StatusNoContent, certificateOf(t, r, defaultCaller, http.MethodDelete, hash))
	assert.Equal(t, http.StatusNotFound, certificateOf(t, r, defaultCaller, http.MethodGet, hash))
}
