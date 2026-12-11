// SPDX-License-Identifier: Apache-2.0

package ocpp16

import (
	"context"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"log/slog"

	"github.com/thoughtworks/maeve-csms/manager/ocpp"
	"github.com/thoughtworks/maeve-csms/manager/ocpp/ocpp16"
	"github.com/thoughtworks/maeve-csms/manager/services"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/tenancy"
	"github.com/thoughtworks/maeve-csms/manager/transport"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

// signCertificateActor is recorded as the actor of the CertificateSigned commands that
// answer the SignCertificate calls of the charge stations.
const signCertificateActor = "system:sign-certificate"

// CommandEnqueuer queues a command for a charge station (*commands.Service).
type CommandEnqueuer interface {
	Enqueue(ctx context.Context, cmd *store.Command) (*store.Command, error)
}

// SignCertificateHandler answers the SignCertificate call of the OCPP 1.6 security
// extension, with which a charge station asks for its client certificate: the request
// is signed by the certificate provider of the manager, for the charge station of the
// connection and no other, and the certificate chain goes back to the charge station
// in a CertificateSigned command once the response to the call is sent.
//
// It never looks at the state of the tenant: a charge station of a suspended tenant gets
// its certificate, so that it keeps charging.
type SignCertificateHandler struct {
	// Provider signs the request; without one every request is rejected.
	Provider services.ChargeStationCertificateProvider
	// Commands queues the CertificateSigned command.
	Commands CommandEnqueuer
	// Stations records that the charge station speaks the security extension.
	Stations store.ChargeStationAuthStore
	// OrgResolver gives the org of the charge station, which owns the command.
	OrgResolver tenancy.StationOrgResolver
}

// signCertificateResult is the response to a SignCertificate call together with the
// certificate chain that was signed for it. The chain is for AfterResponse and is no
// part of the response: it is not exported, so it is never serialised.
type signCertificateResult struct {
	ocpp16.SignCertificateResponseJson
	chain string
}

// HandleCall signs the certificate signing request of the charge station. The charge
// station is the one of the connection (chargeStationId): the request names none, and
// the provider decides whether the request is one for that charge station. Anything
// that keeps the certificate from being signed answers Rejected.
func (h SignCertificateHandler) HandleCall(ctx context.Context, chargeStationId string, request ocpp.Request) (ocpp.Response, error) {
	span := trace.SpanFromContext(ctx)
	req := request.(*ocpp16.SignCertificateJson)

	// the call itself shows that the charge station speaks the security extension. It is
	// answered natively whatever is recorded, also when the API said that the charge
	// station does not support the extension: that record is not changed.
	markSecurityExtension(ctx, h.Stations, chargeStationId)

	rejected := &ocpp16.SignCertificateResponseJson{Status: ocpp16.GenericStatusEnumTypeRejected}
	if h.Provider == nil {
		slog.Warn("failed to sign certificate: no charge station certificate provider", "charge_station_id", chargeStationId)
		span.SetAttributes(attribute.String("request.status", string(rejected.Status)))
		return rejected, nil
	}

	chain, err := h.Provider.ProvideCertificate(ctx, services.CertificateTypeCSO, req.Csr, chargeStationId)
	if err != nil {
		// one line per refused request: a charge station that sends bad requests again
		// and again must not flood the log with errors
		slog.Warn("failed to sign certificate", "charge_station_id", chargeStationId, "err", err)
		span.RecordError(err)
		span.SetAttributes(attribute.String("request.status", string(rejected.Status)))
		return rejected, nil
	}
	if chain == "" {
		slog.Warn("failed to sign certificate: the provider returned no certificate", "charge_station_id", chargeStationId)
		span.SetAttributes(attribute.String("request.status", string(rejected.Status)))
		return rejected, nil
	}

	span.SetAttributes(attribute.String("request.status", string(ocpp16.GenericStatusEnumTypeAccepted)))
	return &signCertificateResult{
		SignCertificateResponseJson: ocpp16.SignCertificateResponseJson{Status: ocpp16.GenericStatusEnumTypeAccepted},
		chain:                       chain,
	}, nil
}

// AfterResponse queues the CertificateSigned command with the certificate chain that
// HandleCall signed, once the response to the SignCertificate call is sent: the charge
// station expects the response first. The command is sent at once when the charge
// station has no other command waiting for an answer, on the connection of the response
// and after it.
//
// When the command cannot be queued (a chain that is longer than OCPP 1.6 allows, a
// store that fails) the certificate is not delivered: the charge station asks again
// when it has waited long enough (its CertSigningWaitMinimum and CertSigningRepeatTimes
// configuration keys).
func (h SignCertificateHandler) AfterResponse(ctx context.Context, chargeStationId string, _ ocpp.Request, response ocpp.Response) {
	result, ok := response.(*signCertificateResult)
	if !ok || result.chain == "" {
		return
	}
	serial := leafSerialNumber(result.chain)
	span := trace.SpanFromContext(ctx)
	span.SetAttributes(attribute.String("sign_cert.serial_number", serial))

	fail := func(doing string, err error) {
		slog.Error("signed certificate not delivered: "+doing,
			"charge_station_id", chargeStationId, "serial_number", serial, "err", err)
		span.RecordError(err)
	}

	if h.Commands == nil || h.OrgResolver == nil {
		slog.Error("signed certificate not delivered: no command queue",
			"charge_station_id", chargeStationId, "serial_number", serial)
		return
	}
	orgId, err := h.OrgResolver.OrgIdForStation(ctx, chargeStationId)
	if err != nil {
		fail("looking up the org of the charge station", err)
		return
	}
	payload, err := json.Marshal(&ocpp16.CertificateSignedJson{CertificateChain: result.chain})
	if err != nil {
		fail("building the CertificateSigned request", err)
		return
	}
	actor := signCertificateActor
	cmd, err := h.Commands.Enqueue(ctx, &store.Command{
		OrgId:       orgId,
		StationKey:  chargeStationId,
		OcppVersion: string(transport.OcppVersion16),
		Action:      "CertificateSigned",
		Payload:     payload,
		Actor:       &actor,
	})
	if err != nil {
		fail("queueing the CertificateSigned command", err)
		return
	}
	slog.Info("signed certificate queued for the charge station",
		"charge_station_id", chargeStationId, "serial_number", serial, "command_id", cmd.Id)
}

// leafSerialNumber returns the serial number of the first certificate of a PEM chain, in
// lowercase hex as the register of the issued certificates has it, or "unknown" when the
// chain does not start with a certificate. It is what the log says of a chain: the chain
// itself is never logged.
func leafSerialNumber(pemChain string) string {
	block, _ := pem.Decode([]byte(pemChain))
	if block == nil || block.Type != "CERTIFICATE" {
		return "unknown"
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil || cert.SerialNumber == nil {
		return "unknown"
	}
	return cert.SerialNumber.Text(16)
}
