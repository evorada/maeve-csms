// SPDX-License-Identifier: Apache-2.0

package api

import (
	"errors"
	"fmt"
	"net/http"

	handlers "github.com/thoughtworks/maeve-csms/manager/handlers/ocpp201"

	"github.com/go-chi/render"
	"github.com/thoughtworks/maeve-csms/manager/ocpp/ocpp16"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/tenancy"
	"github.com/thoughtworks/maeve-csms/manager/transport"
)

// GetInstalledCertificates asks the charge station which certificates it has installed.
// For an OCPP 1.6 charge station it queues a GetInstalledCertificateIds command for a
// type of certificate that OCPP 1.6 knows (see ocpp16CertificateUse) and answers its id
// as the operation id; the certificates are the result of the command. The caller needs
// the permission of the operation, as for other charge stations, which get a
// certificate query in the store and the charge station id as the operation id.
func (s *Server) GetInstalledCertificates(w http.ResponseWriter, r *http.Request, csId string, params GetInstalledCertificatesParams) {
	queue, ok := s.useQueue(w, r, csId)
	if !ok {
		return
	}
	if queue {
		certificateUse, err := ocpp16CertificateUse(params.CertificateType)
		if err != nil {
			_ = render.Render(w, r, ErrInvalidRequest(err))
			return
		}
		cmd := s.enqueueWithPermission(w, r, csId, tenancy.PermStationRead, "GetInstalledCertificateIds",
			&ocpp16.GetInstalledCertificateIdsJson{CertificateType: certificateUse})
		if cmd != nil {
			renderQueuedOperation(w, r, cmd)
		}
		return
	}

	var certType *string
	if params.CertificateType != nil {
		ct := string(*params.CertificateType)
		certType = &ct
	}

	err := s.store.SetChargeStationCertificateQuery(r.Context(), csId, &store.ChargeStationCertificateQuery{
		ChargeStationId: csId,
		CertificateType: certType,
		QueryStatus:     store.CertificateQueryStatusPending,
		SendAfter:       s.clock.Now(),
	})
	if err != nil {
		_ = render.Render(w, r, ErrInternalError(err))
		return
	}

	status := OperationResponseStatusPending
	resp := &OperationResponse{
		OperationId: &csId,
		Status:      &status,
	}
	w.WriteHeader(http.StatusAccepted)
	_ = render.Render(w, r, resp)
}

// ocpp16CertificateUse is the OCPP 1.6 name of a type of certificate that the API
// names. OCPP 1.6 knows only the root certificates of the central system and of the
// manufacturer: the other types, and no type at all, cannot be asked for.
func ocpp16CertificateUse(certificateType *GetInstalledCertificatesParamsCertificateType) (ocpp16.CertificateUseEnumType, error) {
	if certificateType == nil {
		return "", errors.New("certificateType is required: listing every type is not supported for OCPP 1.6 stations")
	}
	switch *certificateType {
	case CSMSRootCertificate:
		return ocpp16.CertificateUseEnumTypeCentralSystemRootCertificate, nil
	case ManufacturerRootCertificate:
		return ocpp16.CertificateUseEnumTypeManufacturerRootCertificate, nil
	default:
		return "", fmt.Errorf("certificateType %s is not supported for OCPP 1.6 stations", *certificateType)
	}
}

// InstallChargeStationCertificates keeps the certificates with the charge station, where
// the certificate sync finds what is not yet installed and sends it: to an OCPP 1.6
// charge station in Plug & Charge DataTransfer messages.
//
// An OCPP 1.6 charge station that speaks the security extension (see
// nativeCertificateMessages) gets its root certificates of the central system and of the
// manufacturer in InstallCertificate messages instead: one command for each, on behalf of
// the caller with the permission of the operation, and the answer is the commands (202).
// Such a certificate is not kept with the charge station, or the sync would send it
// again in a DataTransfer message. Only what the sync would send is queued: a
// certificate that the caller gives as installed (Accepted) is kept as before, and so is
// every certificate of another type. Every certificate is checked before anything is
// kept or queued.
func (s *Server) InstallChargeStationCertificates(w http.ResponseWriter, r *http.Request, csId string) {
	req := new(ChargeStationInstallCertificates)
	if err := render.Bind(r, req); err != nil {
		_ = render.Render(w, r, ErrInvalidRequest(err))
		return
	}

	native, ok := s.nativeCertificateMessages(w, r, csId)
	if !ok {
		return
	}

	var certs []*store.ChargeStationInstallCertificate
	var installs []*ocpp16.InstallCertificateJson
	for i, cert := range req.Certificates {
		certId, err := handlers.GetCertificateId(cert.Certificate)
		if err != nil {
			_ = render.Render(w, r, ErrInvalidRequest(fmt.Errorf("invalid certificate: %w", err)))
			return
		}

		status := store.CertificateInstallationPending
		if cert.Status != nil {
			status = store.CertificateInstallationStatus(*cert.Status)
		}

		if native && status != store.CertificateInstallationAccepted {
			if certificateUse, ok := ocpp16RootCertificateUse(cert.Type); ok {
				install := &ocpp16.InstallCertificateJson{CertificateType: certificateUse, Certificate: cert.Certificate}
				if err := s.checkCommandPayload(transport.OcppVersion16, "InstallCertificate", install); err != nil {
					renderEnqueueError(w, r, fmt.Errorf("certificate %d: %w", i+1, err))
					return
				}
				installs = append(installs, install)
				continue
			}
		}

		certs = append(certs, &store.ChargeStationInstallCertificate{
			CertificateType:               store.CertificateType(cert.Type),
			CertificateId:                 certId,
			CertificateData:               cert.Certificate,
			CertificateInstallationStatus: status,
		})
	}

	if len(certs) > 0 || len(installs) == 0 {
		err := s.store.UpdateChargeStationInstallCertificates(r.Context(), csId, &store.ChargeStationInstallCertificates{
			ChargeStationId: csId,
			Certificates:    certs,
		})
		if err != nil {
			_ = render.Render(w, r, ErrInternalError(err))
			return
		}
	}
	if len(installs) == 0 {
		return
	}

	resp := InstallCertificateCommands{Commands: make([]Command, 0, len(installs))}
	for _, install := range installs {
		cmd := s.enqueueWithPermission(w, r, csId, tenancy.PermStationWrite, "InstallCertificate", install)
		if cmd == nil {
			return
		}
		queued, err := s.apiCommand(r.Context(), cmd)
		if err != nil {
			renderCommandStoreError(w, r, "answering with a command", err)
			return
		}
		resp.Commands = append(resp.Commands, queued)
	}

	render.Status(r, http.StatusAccepted)
	render.JSON(w, r, resp)
}

// ocpp16RootCertificateUse is the OCPP 1.6 name of a type of certificate that an
// InstallCertificate message of the security extension installs: the root certificates of
// the central system and of the manufacturer. OCPP 1.6 installs no other type with it.
func ocpp16RootCertificateUse(certificateType ChargeStationInstallCertificatesCertificatesType) (ocpp16.CertificateUseEnumType, bool) {
	switch certificateType {
	case CSMS:
		return ocpp16.CertificateUseEnumTypeCentralSystemRootCertificate, true
	case MF:
		return ocpp16.CertificateUseEnumTypeManufacturerRootCertificate, true
	default:
		return "", false
	}
}

// DeleteChargeStationCertificate asks the charge station to delete a certificate. For an
// OCPP 1.6 charge station it queues a DeleteCertificate command and answers its id as
// the operation id; the outcome is the result of the command. The caller needs the
// permission of the operation, as for other charge stations, which get a certificate
// deletion in the store and the charge station id as the operation id.
func (s *Server) DeleteChargeStationCertificate(w http.ResponseWriter, r *http.Request, csId string) {
	req := new(CertificateHashDataRequest)
	if err := render.Bind(r, req); err != nil {
		_ = render.Render(w, r, ErrInvalidRequest(err))
		return
	}

	queue, ok := s.useQueue(w, r, csId)
	if !ok {
		return
	}
	if queue {
		cmd := s.enqueueWithPermission(w, r, csId, tenancy.PermStationWrite, "DeleteCertificate", &ocpp16.DeleteCertificateJson{
			CertificateHashData: ocpp16.CertificateHashDataType{
				HashAlgorithm:  ocpp16.HashAlgorithmEnumType(req.CertificateHashData.HashAlgorithm),
				IssuerNameHash: req.CertificateHashData.IssuerNameHash,
				IssuerKeyHash:  req.CertificateHashData.IssuerKeyHash,
				SerialNumber:   req.CertificateHashData.SerialNumber,
			},
		})
		if cmd != nil {
			renderQueuedOperation(w, r, cmd)
		}
		return
	}

	err := s.store.SetChargeStationCertificateDeletion(r.Context(), csId, &store.ChargeStationCertificateDeletion{
		ChargeStationId: csId,
		HashAlgorithm:   string(req.CertificateHashData.HashAlgorithm),
		IssuerNameHash:  req.CertificateHashData.IssuerNameHash,
		IssuerKeyHash:   req.CertificateHashData.IssuerKeyHash,
		SerialNumber:    req.CertificateHashData.SerialNumber,
		DeletionStatus:  store.CertificateDeletionStatusPending,
		SendAfter:       s.clock.Now(),
	})
	if err != nil {
		_ = render.Render(w, r, ErrInternalError(err))
		return
	}

	status := OperationResponseStatusPending
	resp := &OperationResponse{
		OperationId: &csId,
		Status:      &status,
	}
	w.WriteHeader(http.StatusAccepted)
	_ = render.Render(w, r, resp)
}

func (s *Server) UploadCertificate(w http.ResponseWriter, r *http.Request) {
	req := new(Certificate)
	if err := render.Bind(r, req); err != nil {
		_ = render.Render(w, r, ErrInvalidRequest(err))
		return
	}

	err := s.store.SetCertificate(r.Context(), req.Certificate)
	if err != nil {
		_ = render.Render(w, r, ErrInternalError(err))
		return
	}

	w.WriteHeader(http.StatusCreated)
}

func (s *Server) DeleteCertificate(w http.ResponseWriter, r *http.Request, certificateHash string) {
	err := s.store.DeleteCertificate(r.Context(), certificateHash)
	if err != nil {
		_ = render.Render(w, r, ErrInternalError(err))
		return
	}

	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) LookupCertificate(w http.ResponseWriter, r *http.Request, certificateHash string) {
	cert, err := s.store.LookupCertificate(r.Context(), certificateHash)
	if err != nil {
		_ = render.Render(w, r, ErrInternalError(err))
		return
	}
	if cert == "" {
		_ = render.Render(w, r, ErrNotFound)
		return
	}

	resp := &Certificate{
		Certificate: cert,
	}
	_ = render.Render(w, r, resp)
}

// Render implementations

func (c ChargeStationInstallCertificates) Bind(r *http.Request) error {
	return nil
}

// Render implementations

func (c CertificateHashDataRequest) Bind(_ *http.Request) error {
	return nil
}

// Render implementations

func (t Certificate) Bind(r *http.Request) error {
	return nil
}

func (t Certificate) Render(w http.ResponseWriter, r *http.Request) error {
	return nil
}

// Render implementations

func (o OperationResponse) Render(_ http.ResponseWriter, _ *http.Request) error {
	return nil
}
