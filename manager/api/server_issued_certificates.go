// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"unicode/utf8"

	"github.com/go-chi/render"
	"golang.org/x/exp/slog"

	"github.com/thoughtworks/maeve-csms/manager/events"
	"github.com/thoughtworks/maeve-csms/manager/store"
)

// errorAlreadyRevoked starts the error of the answer to the revocation of a certificate
// that is revoked already.
const errorAlreadyRevoked = "already_revoked"

// errIssuedCertificatesNotAvailable answers an operation on the issued certificates of a
// manager whose storage engine does not keep them.
var errIssuedCertificatesNotAvailable = &ErrResponse{
	HTTPStatusCode: http.StatusNotImplemented,
	StatusText:     http.StatusText(http.StatusNotImplemented),
	ErrorText:      "the storage engine of the manager does not keep issued certificates",
}

// renderIssuedCertificateError answers an operation on the issued certificates that
// failed with err.
func renderIssuedCertificateError(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, store.ErrNotImplemented):
		_ = render.Render(w, r, errIssuedCertificatesNotAvailable)
	case errors.Is(err, store.ErrInvalidCursor):
		_ = render.Render(w, r, ErrInvalidRequest(errors.New("cursor is not the nextCursor of a page")))
	default:
		renderAssetError(w, r, "issued certificate", err)
	}
}

// apiIssuedCertificate is the certificate as the API shows it, with the id of its charge
// station without the org key.
func (s *Server) apiIssuedCertificate(cert *store.IssuedCertificate) IssuedCertificate {
	out := IssuedCertificate{
		SerialNumber:            cert.SerialNumber,
		ChargeStationId:         s.chargeStationId(cert.StationKey),
		IssuerFingerprintSha256: cert.IssuerFingerprintSHA256,
		FingerprintSha256:       cert.FingerprintSHA256,
		NotBefore:               cert.NotBefore,
		NotAfter:                cert.NotAfter,
		CreatedAt:               cert.CreatedAt,
		RevokedAt:               cert.RevokedAt,
		RevokedBy:               cert.RevokedBy,
	}
	if cert.RevocationReason != nil {
		reason := RevocationReason(*cert.RevocationReason)
		out.RevocationReason = &reason
	}
	return out
}

// ListIssuedCertificates answers a page of the certificates that the platform issued to
// the charge station, the newest first.
func (s *Server) ListIssuedCertificates(w http.ResponseWriter, r *http.Request, csId string, params ListIssuedCertificatesParams) {
	orgId, ok := s.stationOrg(w, r, csId)
	if !ok {
		return
	}
	limit, ok := pageLimit(w, r, params.Limit)
	if !ok {
		return
	}
	page := store.PageRequest{Limit: limit}
	if params.Cursor != nil {
		page.Cursor = *params.Cursor
	}

	certs, next, err := s.store.ListIssuedCertificates(r.Context(), orgId, csId, page)
	if err != nil {
		renderIssuedCertificateError(w, r, fmt.Errorf("list the issued certificates of charge station %s: %w", csId, err))
		return
	}

	out := IssuedCertificatePage{Items: make([]IssuedCertificate, len(certs))}
	for i, cert := range certs {
		out.Items[i] = s.apiIssuedCertificate(cert)
	}
	if next != "" {
		out.NextCursor = &next
	}
	render.JSON(w, r, out)
}

// RevokeIssuedCertificate revokes a certificate that the platform issued to the charge
// station: the gateway refuses it from then on, once it has read the trust of the org
// again. A connection that is open is not closed.
func (s *Server) RevokeIssuedCertificate(w http.ResponseWriter, r *http.Request, csId string, serialNumber string) {
	orgId, ok := s.stationOrg(w, r, csId)
	if !ok {
		return
	}
	in := new(IssuedCertificateRevocation)
	if !decodeBody(w, r, in) {
		return
	}
	switch in.Reason {
	case RevocationReasonKeyCompromise, RevocationReasonCessationOfOperation, RevocationReasonSuperseded, RevocationReasonUnspecified:
	default:
		// the validation of the request refuses it first; this is for a server without it
		_ = render.Render(w, r, ErrInvalidRequest(fmt.Errorf("reason %q is not a reason of a revocation", in.Reason)))
		return
	}
	// the register keeps a serial number without leading zeros
	serialNumber = strings.TrimLeft(serialNumber, "0")
	if serialNumber == "" {
		_ = render.Render(w, r, ErrNotFound)
		return
	}
	revokedBy := revocationActor(r)

	var revoked *store.IssuedCertificate
	err := s.store.RunInTx(r.Context(), func(ctx context.Context) error {
		cert, err := s.store.GetIssuedCertificate(ctx, orgId, serialNumber)
		if err != nil {
			return fmt.Errorf("get issued certificate %s of org %s: %w", serialNumber, orgId, err)
		}
		// a certificate of another charge station is not there for this one
		if cert == nil || cert.StationKey != csId {
			return answerWith(ErrNotFound)
		}
		alreadyRevoked := answerWith(ErrConflict(errorAlreadyRevoked + ": the certificate is revoked already"))
		if cert.RevokedAt != nil {
			return alreadyRevoked
		}

		at := store.TrustTimestamp(s.clock.Now())
		// the event first: it rolls back with the revocation in every storage engine
		err = s.events.Emit(ctx, events.Event{
			Type:         events.TypePkiCertificateRevoked,
			OrgId:        cert.OrgId,
			ResourceType: events.ResourceStationCertificate,
			ResourceId:   cert.SerialNumber,
			Data: events.PkiCertificateRevokedData{
				OrgId:                   cert.OrgId,
				StationKey:              cert.StationKey,
				StationId:               s.chargeStationId(cert.StationKey),
				SerialNumber:            cert.SerialNumber,
				IssuerFingerprintSHA256: cert.IssuerFingerprintSHA256,
				FingerprintSHA256:       cert.FingerprintSHA256,
				NotBefore:               cert.NotBefore.UTC(),
				NotAfter:                cert.NotAfter.UTC(),
				Reason:                  string(in.Reason),
				RevokedAt:               at.UTC(),
				RevokedBy:               revokedBy,
			},
		})
		if err != nil {
			return fmt.Errorf("emit the revocation of certificate %s of org %s: %w", serialNumber, orgId, err)
		}
		changed, err := s.store.RevokeIssuedCertificate(ctx, orgId, serialNumber, string(in.Reason), revokedBy, at)
		if err != nil {
			return fmt.Errorf("revoke issued certificate %s of org %s: %w", serialNumber, orgId, err)
		}
		if !changed {
			// revoked by another request in the meantime
			return alreadyRevoked
		}
		revoked, err = s.store.GetIssuedCertificate(ctx, orgId, serialNumber)
		if err != nil {
			return fmt.Errorf("get issued certificate %s of org %s: %w", serialNumber, orgId, err)
		}
		if revoked == nil {
			return fmt.Errorf("issued certificate %s of org %s is gone after its revocation", serialNumber, orgId)
		}
		return nil
	})
	if err != nil {
		renderIssuedCertificateError(w, r, err)
		return
	}

	slog.Info("station certificate revoked", "orgId", orgId, "chargeStationId", csId, "serialNumber", serialNumber,
		"reason", string(in.Reason), "actor", revokedBy)
	render.JSON(w, r, s.apiIssuedCertificate(revoked))
}

// revocationActor names the caller of a request that revokes a certificate, as
// commandActor names who creates a command, cut to what the register keeps; "" without
// a caller.
func revocationActor(r *http.Request) string {
	actor := trustAnchorActor(r)
	if utf8.RuneCountInString(actor) <= store.MaxRevocationReasonLength {
		return actor
	}
	return string([]rune(actor)[:store.MaxRevocationReasonLength])
}
