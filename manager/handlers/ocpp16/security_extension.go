// SPDX-License-Identifier: Apache-2.0

package ocpp16

import (
	"context"
	"errors"
	"log/slog"

	"github.com/thoughtworks/maeve-csms/manager/store"
)

// The configuration keys that only a charge station with the certificate management of
// the OCPP 1.6 security extension reports.
const (
	configurationKeyCertificateStoreMaxLength     = "CertificateStoreMaxLength"
	configurationKeyCertificateSignedMaxChainSize = "CertificateSignedMaxChainSize"
)

// markSecurityExtension records that a charge station speaks the messages of the OCPP 1.6
// security extension, because it has just sent one of them or reported one of its
// configuration keys. It only writes when nothing is recorded yet: what the API said
// about the charge station, also that it does not support the extension, is never
// overwritten. It never fails the handling of the message: a storage engine that does
// not keep the record (store.ErrNotImplemented) and any other error is logged and
// ignored, and the charge station then keeps the Plug & Charge DataTransfer messages.
func markSecurityExtension(ctx context.Context, stations store.ChargeStationAuthStore, chargeStationId string) {
	if stations == nil {
		return
	}
	auth, err := stations.LookupChargeStationAuth(ctx, chargeStationId)
	if err != nil {
		slog.Warn("reading what is known of the OCPP 1.6 security extension of a charge station",
			"chargeStationId", chargeStationId, "err", err)
		return
	}
	if auth == nil || auth.Ocpp16SecurityExtension != nil {
		// not registered: there is nothing to record it on; or recorded already, by an
		// earlier message or by the API
		return
	}

	supported := true
	err = stations.SetOcpp16SecurityExtension(ctx, chargeStationId, &supported)
	switch {
	case err == nil:
		slog.Info("charge station speaks the OCPP 1.6 security extension", "chargeStationId", chargeStationId)
	case errors.Is(err, store.ErrNotImplemented):
		// every message of such a charge station ends here: not worth a line each
		slog.Debug("the storage engine does not record the OCPP 1.6 security extension of a charge station",
			"chargeStationId", chargeStationId)
	default:
		slog.Warn("recording the OCPP 1.6 security extension of a charge station",
			"chargeStationId", chargeStationId, "err", err)
	}
}
