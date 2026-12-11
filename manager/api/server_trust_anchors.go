// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"github.com/go-chi/render"
	openapi_types "github.com/oapi-codegen/runtime/types"
	"golang.org/x/exp/slog"

	"github.com/thoughtworks/maeve-csms/manager/assets"
	"github.com/thoughtworks/maeve-csms/manager/pki"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/tenancy"
)

// maxUploadedTrustAnchors is the most trust anchors that an org can have uploaded. The
// gateway is given every trust anchor of an org in one answer, with its certificate, each
// time that it reads the trust of the org: the limit keeps that answer small. The
// platform intermediates of an org do not count.
const maxUploadedTrustAnchors = 32

// errorLimitReached starts the error of the answer to an upload that would give an org
// more trust anchors than maxUploadedTrustAnchors.
const errorLimitReached = "limit_reached"

// trustAnchorCertificateField is the field of an upload that holds the certificate.
const trustAnchorCertificateField = "certificatePem"

// errTrustAnchorsNotAvailable answers a trust anchor operation of a manager whose storage
// engine does not keep trust anchors.
var errTrustAnchorsNotAvailable = &ErrResponse{
	HTTPStatusCode: http.StatusNotImplemented,
	StatusText:     http.StatusText(http.StatusNotImplemented),
	ErrorText:      "the storage engine of the manager does not keep trust anchors",
}

// renderTrustAnchorError answers a trust anchor operation that failed with err. What the
// trust store refuses a field with (*store.TrustError) is answered like the fields of
// any other request that break a rule (422): its reason never repeats the text of a
// certificate.
func renderTrustAnchorError(w http.ResponseWriter, r *http.Request, err error) {
	var refused *store.TrustError
	switch {
	case errors.Is(err, store.ErrNotImplemented):
		_ = render.Render(w, r, errTrustAnchorsNotAvailable)
	case errors.As(err, &refused):
		_ = render.Render(w, r, newValidationFailed(assets.ValidationErrors{{Field: refused.Field, Reason: refused.Reason}}))
	default:
		renderAssetError(w, r, "trust anchor", err)
	}
}

// trustAnchorActor names the caller of a request in the log line of a change of the trust
// anchors of an org, as commandActor names who creates a command; "" without a caller.
func trustAnchorActor(r *http.Request) string {
	if p, ok := tenancy.FromContext(r.Context()); ok {
		if actor := commandActor(p); actor != nil {
			return *actor
		}
	}
	return ""
}

// apiTrustAnchor is the trust anchor as the API shows it: without its certificate and,
// for a platform intermediate, without the reference of its key, its issuing CA and its
// chain.
func apiTrustAnchor(anchor *store.TrustAnchor) TrustAnchor {
	out := TrustAnchor{
		Id:                anchor.Id,
		OrgId:             anchor.OrgId,
		Kind:              TrustAnchorKind(anchor.Kind),
		Label:             anchor.Label,
		FingerprintSha256: anchor.FingerprintSHA256,
		Subject:           anchor.Subject,
		NotBefore:         anchor.NotBefore,
		NotAfter:          anchor.NotAfter,
		Signing:           anchor.Signing,
		RevokedAt:         anchor.RevokedAt,
		CreatedAt:         anchor.CreatedAt,
	}
	if anchor.Kind == store.TrustAnchorPlatformIntermediate {
		generation := anchor.Generation
		out.Generation = &generation
	}
	return out
}

// uploadedTrustAnchor returns the record of the certificate that an org uploads as a
// trust anchor, or the field that breaks a rule (*store.TrustError): the text must be one
// certificate of a CA that may sign certificates, its validity must not have ended, and
// it must not be part of the CA hierarchy of the platform itself (pki.OfPlatformCA).
//
// A certificate whose validity has not started yet is taken: an org uploads the
// certificate of a new CA before it uses the CA.
func (s *Server) uploadedTrustAnchor(ctx context.Context, orgId string, in *TrustAnchorUpload) (*store.TrustAnchor, error) {
	var label string
	if in.Label != nil {
		label = *in.Label
	}
	// without an id: the store gives the trust anchor one
	anchor, err := pki.NewUploadedTrustAnchor("", orgId, label, in.CertificatePem)
	if err != nil {
		return nil, err
	}
	if pki.ExpiredAt(anchor, s.clock.Now()) {
		return nil, &store.TrustError{Field: trustAnchorCertificateField, Reason: "is a certificate whose validity has ended"}
	}

	cert, err := pki.ParseCertificatePEM(anchor.CertificatePem)
	if err != nil {
		return nil, fmt.Errorf("read the certificate of the upload again: %w", err)
	}
	issuingCAs, err := s.store.ListPlatformIssuingCAs(ctx)
	if err != nil {
		return nil, fmt.Errorf("list the platform issuing CAs: %w", err)
	}
	ofPlatform, err := pki.OfPlatformCA(cert, issuingCAs)
	if err != nil {
		return nil, fmt.Errorf("compare the upload with the platform issuing CAs: %w", err)
	}
	if ofPlatform {
		return nil, &store.TrustError{Field: trustAnchorCertificateField, Reason: "is a certificate of the CA of the platform itself: an org uploads the certificate of a CA of its own"}
	}
	return anchor, nil
}

// addUploadedTrustAnchor stores the trust anchor that an org uploads, unless the org has
// the certificate as a trust anchor already or has as many uploaded trust anchors as it
// may have (both 409, as the error). The uploads of an org run one at a time, on every
// instance of the manager, so that the limit holds for uploads that come together.
func (s *Server) addUploadedTrustAnchor(ctx context.Context, anchor *store.TrustAnchor) error {
	alreadyExists := answerWith(ErrConflict(errorAlreadyExists + ": the org has this certificate as a trust anchor already"))

	return s.store.WithTenantCALock(ctx, anchor.OrgId, func(ctx context.Context) error {
		anchors, err := s.store.ListTrustAnchors(ctx, anchor.OrgId)
		if err != nil {
			return fmt.Errorf("list the trust anchors of org %s: %w", anchor.OrgId, err)
		}
		uploaded := 0
		for _, other := range anchors {
			if other.FingerprintSHA256 == anchor.FingerprintSHA256 {
				return alreadyExists
			}
			if other.Kind == store.TrustAnchorUploaded {
				uploaded++
			}
		}
		if uploaded >= maxUploadedTrustAnchors {
			return answerWith(ErrConflict(fmt.Sprintf("%s: an org has at most %d uploaded trust anchors", errorLimitReached, maxUploadedTrustAnchors)))
		}

		if err := s.store.AddTrustAnchor(ctx, anchor); err != nil {
			if errors.Is(err, store.ErrAlreadyExists) {
				return alreadyExists
			}
			return fmt.Errorf("add a trust anchor of org %s: %w", anchor.OrgId, err)
		}
		return nil
	})
}

// ListTrustAnchors answers the trust anchors of the requested org, or of the org of the
// caller.
func (s *Server) ListTrustAnchors(w http.ResponseWriter, r *http.Request, params ListTrustAnchorsParams) {
	// reading does not depend on the status of the tenant
	orgId, ok := s.scopedOrg(w, r, params.OrgId)
	if !ok {
		return
	}

	anchors, err := s.store.ListTrustAnchors(r.Context(), orgId)
	if err != nil {
		renderTrustAnchorError(w, r, fmt.Errorf("list the trust anchors of org %s: %w", orgId, err))
		return
	}

	list := TrustAnchorList{Items: make([]TrustAnchor, len(anchors))}
	for i, anchor := range anchors {
		list.Items[i] = apiTrustAnchor(anchor)
	}
	render.JSON(w, r, list)
}

// UploadTrustAnchor adds the certificate of a CA as a trust anchor of the requested org,
// or of the org of the caller. The status of the tenant is not looked at: the trust
// anchors decide whether its charge stations can connect, and a suspension never stops
// charging.
func (s *Server) UploadTrustAnchor(w http.ResponseWriter, r *http.Request) {
	in := new(TrustAnchorUpload)
	if !decodeBody(w, r, in) {
		return
	}
	orgId, ok := s.scopedOrg(w, r, in.OrgId)
	if !ok {
		return
	}

	anchor, err := s.uploadedTrustAnchor(r.Context(), orgId, in)
	if err == nil {
		err = s.addUploadedTrustAnchor(r.Context(), anchor)
	}
	if err != nil {
		renderTrustAnchorError(w, r, err)
		return
	}

	slog.Info("trust anchor uploaded", "orgId", orgId, "anchorId", anchor.Id, "fingerprintSha256", anchor.FingerprintSHA256, "actor", trustAnchorActor(r))
	render.Status(r, http.StatusCreated)
	render.JSON(w, r, apiTrustAnchor(anchor))
}

// DeleteTrustAnchor deletes a trust anchor that the requested org, or the org of the
// caller, uploaded. The status of the tenant is not looked at, as for the upload.
func (s *Server) DeleteTrustAnchor(w http.ResponseWriter, r *http.Request, anchorId openapi_types.UUID, params DeleteTrustAnchorParams) {
	orgId, ok := s.scopedOrg(w, r, params.OrgId)
	if !ok {
		return
	}

	err := s.store.DeleteTrustAnchor(r.Context(), orgId, anchorId.String())
	switch {
	case errors.Is(err, store.ErrInvalidState):
		// revoked instead, so that its generation is not used again and the certificates
		// that it issued keep their issuer
		err = answerWith(ErrConflict(errorInvalidState + ": a platform intermediate cannot be deleted"))
	case err != nil:
		err = fmt.Errorf("delete trust anchor %s of org %s: %w", anchorId, orgId, err)
	}
	if err != nil {
		renderTrustAnchorError(w, r, err)
		return
	}

	slog.Info("trust anchor deleted", "orgId", orgId, "anchorId", anchorId.String(), "actor", trustAnchorActor(r))
	w.WriteHeader(http.StatusNoContent)
}
