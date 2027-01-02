// SPDX-License-Identifier: Apache-2.0

package ocpp201

import (
	"bytes"
	"context"
	"crypto"
	_ "crypto/sha256" // the hash algorithms of CertificateHashDataType
	_ "crypto/sha512"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/asn1"
	"encoding/hex"
	"encoding/pem"
	"fmt"
	"math/big"
	"strings"

	"github.com/thoughtworks/maeve-csms/manager/ocpp"
	types "github.com/thoughtworks/maeve-csms/manager/ocpp/ocpp201"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
	"golang.org/x/exp/slog"
)

// DeleteCertificateResultHandler removes a certificate that the charge station deleted
// from the install-certificates record of the station, so that the certificate sync does
// not send it again. The client certificates of the org (store.CertificateStore) are not
// touched: they are not what the station has installed.
type DeleteCertificateResultHandler struct {
	Store store.ChargeStationInstallCertificatesStore
}

func (h DeleteCertificateResultHandler) HandleCallResult(ctx context.Context, chargeStationId string, request ocpp.Request, response ocpp.Response, state any) error {
	req := request.(*types.DeleteCertificateRequestJson)
	resp := response.(*types.DeleteCertificateResponseJson)

	span := trace.SpanFromContext(ctx)
	certificateHash := getCertificateHashDataKey(req.CertificateHashData)

	span.SetAttributes(
		attribute.String("delete_certificate.serial_number", req.CertificateHashData.SerialNumber),
		attribute.String("delete_certificate.status", string(resp.Status)),
		attribute.String("delete_certificate.certificate_hash", certificateHash))

	if resp.Status != types.DeleteCertificateStatusEnumTypeAccepted {
		return nil
	}

	if h.Store == nil {
		slog.Warn("certificate store is nil, skipping certificate deletion", "charge_station_id", chargeStationId, "certificate_hash", certificateHash)
		return nil
	}

	held, err := h.Store.LookupChargeStationInstallCertificates(store.WithPrimaryReads(ctx), chargeStationId)
	if err != nil {
		return fmt.Errorf("lookup the certificates of the charge station: %w", err)
	}
	if held == nil {
		return nil
	}
	for _, certificate := range held.Certificates {
		if !hasHashData(certificate, req.CertificateHashData) {
			continue
		}
		if err := h.Store.DeleteChargeStationInstallCertificate(ctx, chargeStationId, certificate.CertificateId); err != nil {
			return fmt.Errorf("delete certificate %s from store: %w", certificateHash, err)
		}
	}

	return nil
}

func getCertificateHashDataKey(hashData types.CertificateHashDataType) string {
	return fmt.Sprintf("%s:%s:%s:%s", hashData.HashAlgorithm, hashData.IssuerNameHash, hashData.IssuerKeyHash, hashData.SerialNumber)
}

// hasHashData reports whether the hash data of OCPP names the certificate: the serial
// number, the hash of the issuer name and the hash of the issuer key, all in hex.
func hasHashData(certificate *store.ChargeStationInstallCertificate, hashData types.CertificateHashDataType) bool {
	serial, ok := new(big.Int).SetString(hashData.SerialNumber, 16)
	if !ok {
		return false
	}
	if certificate.CertificateData == "" {
		// shortcut: GetInstalledCertificateIds keeps the serial number only, so two CAs
		// with one serial number are not told apart; store the hash data when that matters
		id, ok := new(big.Int).SetString(certificate.CertificateId, 16)
		return ok && id.Cmp(serial) == 0
	}

	block, rest := pem.Decode([]byte(certificate.CertificateData))
	if block == nil {
		return false
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil || cert.SerialNumber.Cmp(serial) != 0 {
		return false
	}
	var algorithm crypto.Hash
	switch hashData.HashAlgorithm {
	case types.HashAlgorithmEnumTypeSHA256:
		algorithm = crypto.SHA256
	case types.HashAlgorithmEnumTypeSHA384:
		algorithm = crypto.SHA384
	case types.HashAlgorithmEnumTypeSHA512:
		algorithm = crypto.SHA512
	default:
		return false
	}
	if !strings.EqualFold(hexHash(algorithm, cert.RawIssuer), hashData.IssuerNameHash) {
		return false
	}

	// the key of the issuer is known for a root certificate and for a chain only
	issuer := cert
	if next, _ := pem.Decode(rest); next != nil {
		if issuer, err = x509.ParseCertificate(next.Bytes); err != nil {
			return false
		}
	}
	if !bytes.Equal(issuer.RawSubject, cert.RawIssuer) {
		return true
	}
	var publicKey struct {
		Algorithm pkix.AlgorithmIdentifier
		PublicKey asn1.BitString
	}
	if _, err := asn1.Unmarshal(issuer.RawSubjectPublicKeyInfo, &publicKey); err != nil {
		return false
	}
	return strings.EqualFold(hexHash(algorithm, publicKey.PublicKey.RightAlign()), hashData.IssuerKeyHash)
}

func hexHash(algorithm crypto.Hash, data []byte) string {
	hash := algorithm.New()
	hash.Write(data)
	return hex.EncodeToString(hash.Sum(nil))
}
