// SPDX-License-Identifier: Apache-2.0

package ocpp201_test

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"math/big"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/thoughtworks/maeve-csms/manager/handlers/ocpp201"
	types "github.com/thoughtworks/maeve-csms/manager/ocpp/ocpp201"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/store/inmemory"
	"github.com/thoughtworks/maeve-csms/manager/testutil"
	"k8s.io/utils/clock"
)

type failingCertificateStore struct{ *inmemory.Store }

func (failingCertificateStore) DeleteChargeStationInstallCertificate(context.Context, string, string) error {
	return errors.New("delete failed")
}

type testCA struct {
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
	pem  string
}

// newTestCertificate returns a certificate that the issuer signed, a root certificate
// when there is none.
func newTestCertificate(t *testing.T, name string, serial int64, issuer *testCA) *testCA {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	template := &x509.Certificate{
		SerialNumber:          big.NewInt(serial),
		Subject:               pkix.Name{CommonName: name},
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	parent, signer := template, key
	if issuer != nil {
		parent, signer = issuer.cert, issuer.key
	}
	der, err := x509.CreateCertificate(rand.Reader, template, parent, key.Public(), signer)
	require.NoError(t, err)
	cert, err := x509.ParseCertificate(der)
	require.NoError(t, err)
	return &testCA{cert: cert, key: key, pem: string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))}
}

// hashDataOf returns what a charge station names the certificate with.
func hashDataOf(t *testing.T, cert, issuer *testCA) types.CertificateHashDataType {
	t.Helper()
	publicKey, err := issuer.key.PublicKey.ECDH()
	require.NoError(t, err)
	name, key := sha256.Sum256(cert.cert.RawIssuer), sha256.Sum256(publicKey.Bytes())
	return types.CertificateHashDataType{
		HashAlgorithm:  types.HashAlgorithmEnumTypeSHA256,
		IssuerNameHash: hex.EncodeToString(name[:]),
		IssuerKeyHash:  hex.EncodeToString(key[:]),
		SerialNumber:   cert.cert.SerialNumber.Text(16),
	}
}

func TestDeleteCertificateResultHandler(t *testing.T) {
	ctx := context.Background()
	// the roots have one name and one serial number: only their keys differ
	oldRoot := newTestCertificate(t, "root", 0x0a1b, nil)
	newRoot := newTestCertificate(t, "root", 0x0a1b, nil)
	intermediate := newTestCertificate(t, "intermediate", 0x0c, newRoot)
	leaf := newTestCertificate(t, "leaf", 0x0d, intermediate)

	accepted := func(hashData types.CertificateHashDataType) (*types.DeleteCertificateRequestJson, *types.DeleteCertificateResponseJson) {
		return &types.DeleteCertificateRequestJson{CertificateHashData: hashData},
			&types.DeleteCertificateResponseJson{Status: types.DeleteCertificateStatusEnumTypeAccepted}
	}
	// installed returns a store where both charge stations have the certificates
	installed := func(t *testing.T) *inmemory.Store {
		t.Helper()
		engine := inmemory.NewStore(clock.RealClock{})
		for _, csId := range []string{"cs001", "cs002"} {
			require.NoError(t, engine.UpdateChargeStationInstallCertificates(ctx, csId, &store.ChargeStationInstallCertificates{
				Certificates: []*store.ChargeStationInstallCertificate{
					{CertificateId: "old root", CertificateType: store.CertificateTypeCSMS, CertificateData: oldRoot.pem, CertificateInstallationStatus: store.CertificateInstallationRejected},
					{CertificateId: "new root", CertificateType: store.CertificateTypeCSMS, CertificateData: newRoot.pem, CertificateInstallationStatus: store.CertificateInstallationAccepted},
					{CertificateId: "intermediate", CertificateType: store.CertificateTypeV2G, CertificateData: intermediate.pem, CertificateInstallationStatus: store.CertificateInstallationAccepted},
					{CertificateId: "leaf", CertificateType: store.CertificateTypeEVCC, CertificateData: leaf.pem + intermediate.pem, CertificateInstallationStatus: store.CertificateInstallationAccepted},
					{CertificateId: "broken", CertificateType: store.CertificateTypeMO, CertificateData: "none", CertificateInstallationStatus: store.CertificateInstallationAccepted},
					// as GetInstalledCertificateIds stores it: the serial number only
					{CertificateId: "00FF", CertificateType: store.CertificateTypeMF, CertificateInstallationStatus: store.CertificateInstallationAccepted},
				},
			}))
		}
		return engine
	}
	idsOf := func(t *testing.T, engine *inmemory.Store, csId string) []string {
		t.Helper()
		held, err := engine.LookupChargeStationInstallCertificates(ctx, csId)
		require.NoError(t, err)
		var ids []string
		for _, certificate := range held.Certificates {
			ids = append(ids, certificate.CertificateId)
		}
		return ids
	}
	all := []string{"old root", "new root", "intermediate", "leaf", "broken", "00FF"}

	upperCase := hashDataOf(t, oldRoot, oldRoot)
	upperCase.IssuerNameHash = strings.ToUpper(upperCase.IssuerNameHash)
	upperCase.IssuerKeyHash = strings.ToUpper(upperCase.IssuerKeyHash)
	upperCase.SerialNumber = "0A1B"
	otherIssuer := hashDataOf(t, leaf, intermediate)
	otherIssuer.IssuerNameHash = strings.Repeat("0", 64)

	for name, tc := range map[string]struct {
		hashData types.CertificateHashDataType
		want     []string
	}{
		"root":                     {hashDataOf(t, oldRoot, oldRoot), []string{"new root", "intermediate", "leaf", "broken", "00FF"}},
		"root in upper case":       {upperCase, []string{"new root", "intermediate", "leaf", "broken", "00FF"}},
		"certificate alone":        {hashDataOf(t, intermediate, newRoot), []string{"old root", "new root", "leaf", "broken", "00FF"}},
		"leaf of a chain":          {hashDataOf(t, leaf, intermediate), []string{"old root", "new root", "intermediate", "broken", "00FF"}},
		"leaf with another issuer": {otherIssuer, all},
		"serial number only": {types.CertificateHashDataType{HashAlgorithm: types.HashAlgorithmEnumTypeSHA256, IssuerNameHash: "aa", IssuerKeyHash: "bb", SerialNumber: "ff"},
			[]string{"old root", "new root", "intermediate", "leaf", "broken"}},
		"unknown": {types.CertificateHashDataType{HashAlgorithm: types.HashAlgorithmEnumTypeSHA256, IssuerNameHash: "aa", IssuerKeyHash: "bb", SerialNumber: "not hex"}, all},
	} {
		t.Run(name, func(t *testing.T) {
			engine := installed(t)
			handler := ocpp201.DeleteCertificateResultHandler{Store: engine}
			req, resp := accepted(tc.hashData)

			require.NoError(t, handler.HandleCallResult(ctx, "cs001", req, resp, nil))

			assert.Equal(t, tc.want, idsOf(t, engine, "cs001"))
			assert.Equal(t, all, idsOf(t, engine, "cs002"), "another charge station")
		})
	}

	t.Run("not accepted", func(t *testing.T) {
		engine := installed(t)
		handler := ocpp201.DeleteCertificateResultHandler{Store: engine}
		req, resp := accepted(hashDataOf(t, oldRoot, oldRoot))
		resp.Status = types.DeleteCertificateStatusEnumTypeNotFound

		require.NoError(t, handler.HandleCallResult(ctx, "cs001", req, resp, nil))

		assert.Equal(t, all, idsOf(t, engine, "cs001"))
	})

	t.Run("the client certificates of the org stay", func(t *testing.T) {
		engine := installed(t)
		require.NoError(t, engine.SetCertificate(ctx, store.LegacyOrgId, leaf.pem))
		req, resp := accepted(hashDataOf(t, leaf, intermediate))

		require.NoError(t, ocpp201.DeleteCertificateResultHandler{Store: engine}.HandleCallResult(ctx, "cs001", req, resp, nil))

		hash, err := store.CertificateHash(leaf.pem)
		require.NoError(t, err)
		got, err := engine.LookupCertificate(ctx, hash)
		require.NoError(t, err)
		assert.Equal(t, leaf.pem, got)
	})

	t.Run("store error", func(t *testing.T) {
		handler := ocpp201.DeleteCertificateResultHandler{Store: failingCertificateStore{installed(t)}}
		req, resp := accepted(hashDataOf(t, oldRoot, oldRoot))

		require.ErrorContains(t, handler.HandleCallResult(ctx, "cs001", req, resp, nil), "delete failed")
	})

	t.Run("trace", func(t *testing.T) {
		tracer, exporter := testutil.GetTracer()
		req, resp := accepted(types.CertificateHashDataType{HashAlgorithm: types.HashAlgorithmEnumTypeSHA256, IssuerNameHash: "ABCDEF", IssuerKeyHash: "ABC123", SerialNumber: "12345678"})

		func() {
			ctx, span := tracer.Start(ctx, "test")
			defer span.End()
			require.NoError(t, ocpp201.DeleteCertificateResultHandler{Store: installed(t)}.HandleCallResult(ctx, "cs001", req, resp, nil))
		}()

		testutil.AssertSpan(t, &exporter.GetSpans()[0], "test", map[string]any{
			"delete_certificate.serial_number":    "12345678",
			"delete_certificate.status":           "Accepted",
			"delete_certificate.certificate_hash": "SHA256:ABCDEF:ABC123:12345678",
		})
	})
}
