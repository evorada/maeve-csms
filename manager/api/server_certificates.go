// SPDX-License-Identifier: Apache-2.0

package api

import (
	"fmt"
	"net/http"

	handlers "github.com/thoughtworks/maeve-csms/manager/handlers/ocpp201"

	"github.com/go-chi/render"
	"github.com/thoughtworks/maeve-csms/manager/ocpp/ocpp16"
	"github.com/thoughtworks/maeve-csms/manager/ocpp/ocpp201"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/tenancy"
	"github.com/thoughtworks/maeve-csms/manager/transport"
)

// GetInstalledCertificates asks the charge station which certificates it has installed.
// For an OCPP 1.6 or 2.0.1 charge station that booted it queues a
// GetInstalledCertificateIds command and answers its id as the operation id; the
// certificates are the result of the command. OCPP 1.6 is asked for a type of
// certificate that it knows (see ocpp16CertificateUse); OCPP 2.0.1 for the type of the
// request, or for every type when the request names none. The caller needs the
// permission of the operation, as for other charge stations, which get a certificate
// query in the store and the charge station id as the operation id.
func (s *Server) GetInstalledCertificates(w http.ResponseWriter, r *http.Request, csId string, params GetInstalledCertificatesParams) {
	cmd, answered := s.enqueueForVersion(w, r, csId, tenancy.PermStationRead, func(version transport.OcppVersion) (string, any, error) {
		if version == transport.OcppVersion201 {
			payload := &ocpp201.GetInstalledCertificateIdsRequestJson{}
			if params.CertificateType != nil {
				payload.CertificateType = []ocpp201.GetCertificateIdUseEnumType{ocpp201.GetCertificateIdUseEnumType(*params.CertificateType)}
			}
			return "GetInstalledCertificateIds", payload, nil
		}
		certificateUse, err := ocpp16CertificateUse(params.CertificateType)
		if err != nil {
			return "", nil, err
		}
		return "GetInstalledCertificateIds", &ocpp16.GetInstalledCertificateIdsJson{CertificateType: certificateUse}, nil
	})
	if cmd != nil {
		renderQueuedOperation(w, r, cmd)
	}
	if answered {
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
		return "", invalidRequest("certificateType is required: listing every type is not supported for OCPP 1.6 stations")
	}
	switch *certificateType {
	case CSMSRootCertificate:
		return ocpp16.CertificateUseEnumTypeCentralSystemRootCertificate, nil
	case ManufacturerRootCertificate:
		return ocpp16.CertificateUseEnumTypeManufacturerRootCertificate, nil
	default:
		return "", invalidRequest("certificateType %s is not supported for OCPP 1.6 stations", *certificateType)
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
// So does an OCPP 2.0.1 charge station that booted, for its root certificates of every
// type. Such a certificate is not kept with the charge station, or the sync would send
// it again outside the queue. Only what the sync would send is queued: a certificate that
// the caller gives as installed (Accepted) is kept as before, and so is every certificate
// of another type. Every certificate is checked before anything is kept or queued.
func (s *Server) InstallChargeStationCertificates(w http.ResponseWriter, r *http.Request, csId string) {
	req := new(ChargeStationInstallCertificates)
	if err := render.Bind(r, req); err != nil {
		_ = render.Render(w, r, ErrInvalidRequest(err))
		return
	}

	version, ok := s.certificateInstallVersion(w, r, csId)
	if !ok {
		return
	}

	var certs []*store.ChargeStationInstallCertificate
	var installs []any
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

		if version != "" && status != store.CertificateInstallationAccepted {
			if install, ok := installCertificateOf(version, cert.Type, cert.Certificate); ok {
				if err := s.checkCommandPayload(version, "InstallCertificate", install); err != nil {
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

// certificateInstallVersion returns the OCPP version of the charge station when its root
// certificates go in InstallCertificate commands through the queue: an OCPP 1.6 charge
// station that speaks the security extension (nativeCertificateMessages) or an OCPP
// 2.0.1 charge station that booted. It returns "" when the certificates are kept for the
// certificate sync. When it cannot be found out the request is answered (500) and ok is
// false.
func (s *Server) certificateInstallVersion(w http.ResponseWriter, r *http.Request, csId string) (transport.OcppVersion, bool) {
	version, err := s.queueVersion(r.Context(), csId)
	if err != nil {
		renderInternalError(w, r, "finding out how to send a command", err)
		return "", false
	}
	if version != transport.OcppVersion16 {
		return version, true
	}
	native, ok := s.nativeCertificateMessages(w, r, csId)
	if !native {
		return "", ok
	}
	return version, true
}

// installCertificateOf returns the payload of the InstallCertificate command of the OCPP
// version that installs a certificate of the type, and whether the version installs the
// type with it: OCPP 1.6 the root certificates of the central system and of the
// manufacturer, OCPP 2.0.1 every root certificate.
func installCertificateOf(version transport.OcppVersion, certificateType ChargeStationInstallCertificatesCertificatesType, certificate string) (any, bool) {
	if version == transport.OcppVersion201 {
		use, ok := map[ChargeStationInstallCertificatesCertificatesType]ocpp201.InstallCertificateUseEnumType{
			CSMS: ocpp201.InstallCertificateUseEnumTypeCSMSRootCertificate,
			MF:   ocpp201.InstallCertificateUseEnumTypeManufacturerRootCertificate,
			MO:   ocpp201.InstallCertificateUseEnumTypeMORootCertificate,
			V2G:  ocpp201.InstallCertificateUseEnumTypeV2GRootCertificate,
		}[certificateType]
		return &ocpp201.InstallCertificateRequestJson{CertificateType: use, Certificate: certificate}, ok
	}
	switch certificateType {
	case CSMS:
		return &ocpp16.InstallCertificateJson{CertificateType: ocpp16.CertificateUseEnumTypeCentralSystemRootCertificate, Certificate: certificate}, true
	case MF:
		return &ocpp16.InstallCertificateJson{CertificateType: ocpp16.CertificateUseEnumTypeManufacturerRootCertificate, Certificate: certificate}, true
	default:
		return nil, false
	}
}

// DeleteChargeStationCertificate asks the charge station to delete a certificate. For an
// OCPP 1.6 or 2.0.1 charge station that booted it queues a DeleteCertificate command and
// answers its id as the operation id; the outcome is the result of the command. The
// caller needs the permission of the operation, as for other charge stations, which get
// a certificate deletion in the store and the charge station id as the operation id.
func (s *Server) DeleteChargeStationCertificate(w http.ResponseWriter, r *http.Request, csId string) {
	req := new(CertificateHashDataRequest)
	if err := render.Bind(r, req); err != nil {
		_ = render.Render(w, r, ErrInvalidRequest(err))
		return
	}

	hash := req.CertificateHashData
	cmd, answered := s.enqueueForVersion(w, r, csId, tenancy.PermStationWrite, func(version transport.OcppVersion) (string, any, error) {
		if version == transport.OcppVersion201 {
			return "DeleteCertificate", &ocpp201.DeleteCertificateRequestJson{
				CertificateHashData: ocpp201.CertificateHashDataType{
					HashAlgorithm:  ocpp201.HashAlgorithmEnumType(hash.HashAlgorithm),
					IssuerNameHash: hash.IssuerNameHash,
					IssuerKeyHash:  hash.IssuerKeyHash,
					SerialNumber:   hash.SerialNumber,
				},
			}, nil
		}
		return "DeleteCertificate", &ocpp16.DeleteCertificateJson{
			CertificateHashData: ocpp16.CertificateHashDataType{
				HashAlgorithm:  ocpp16.HashAlgorithmEnumType(hash.HashAlgorithm),
				IssuerNameHash: hash.IssuerNameHash,
				IssuerKeyHash:  hash.IssuerKeyHash,
				SerialNumber:   hash.SerialNumber,
			},
		}, nil
	})
	if cmd != nil {
		renderQueuedOperation(w, r, cmd)
	}
	if answered {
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

// certificateOrgIds returns the orgs whose client certificates the caller may reach: as
// for the charge stations, those of no org belong to the default org. When the scope
// cannot be read the request is answered and false is reported.
func (s *Server) certificateOrgIds(w http.ResponseWriter, r *http.Request) ([]string, bool) {
	p, ok := s.caller(w, r)
	if !ok {
		return nil, false
	}
	orgIds, err := s.stationOrgIds(r.Context(), p)
	if err != nil {
		renderScopeError(w, r, err)
		return nil, false
	}
	return orgIds, true
}

func (s *Server) UploadCertificate(w http.ResponseWriter, r *http.Request) {
	req := new(Certificate)
	if err := render.Bind(r, req); err != nil {
		_ = render.Render(w, r, ErrInvalidRequest(err))
		return
	}

	// the status of the tenant is not looked at, as for the trust anchors
	orgId, ok := s.scopedOrg(w, r, req.OrgId)
	if !ok {
		return
	}

	err := s.store.SetCertificate(r.Context(), orgId, req.Certificate)
	if err != nil {
		_ = render.Render(w, r, ErrInternalError(err))
		return
	}

	w.WriteHeader(http.StatusCreated)
}

// DeleteCertificate deletes the certificate of the orgs in the scope of the caller. The
// certificate of another org is answered like one that does not exist, and stays.
func (s *Server) DeleteCertificate(w http.ResponseWriter, r *http.Request, certificateHash string) {
	orgIds, ok := s.certificateOrgIds(w, r)
	if !ok {
		return
	}
	err := s.store.DeleteCertificate(r.Context(), orgIds, certificateHash)
	if err != nil {
		_ = render.Render(w, r, ErrInternalError(err))
		return
	}

	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) LookupCertificate(w http.ResponseWriter, r *http.Request, certificateHash string) {
	orgIds, ok := s.certificateOrgIds(w, r)
	if !ok {
		return
	}
	cert, err := s.store.LookupCertificateForOrgs(r.Context(), orgIds, certificateHash)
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
	_, err := store.CertificateHash(t.Certificate)
	return err
}

func (t Certificate) Render(w http.ResponseWriter, r *http.Request) error {
	return nil
}

// Render implementations

func (o OperationResponse) Render(_ http.ResponseWriter, _ *http.Request) error {
	return nil
}
