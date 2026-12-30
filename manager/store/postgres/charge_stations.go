// SPDX-License-Identifier: Apache-2.0

package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/thoughtworks/maeve-csms/manager/store"
)

// ChargeStationAuthStore implementation

func (s *Store) SetChargeStationAuth(ctx context.Context, csId string, csAuth *store.ChargeStationAuth) error {
	// without an org the query keeps the org of the charge station, or registers a new
	// charge station in the legacy org
	orgId, err := optionalOrgId(csAuth.OrgId)
	if err != nil {
		return fmt.Errorf("failed to set charge station auth: %w", err)
	}

	params := SetChargeStationAuthParams{
		ChargeStationID:        csId,
		SecurityProfile:        int32(csAuth.SecurityProfile),
		Base64Sha256Password:   toNullableText(csAuth.Base64SHA256Password),
		InvalidUsernameAllowed: csAuth.InvalidUsernameAllowed,
		OrgID:                  orgId,

		PendingBase64Sha256Password: toNullableText(csAuth.PendingBase64SHA256Password),
	}

	_, err = s.writeQueries(ctx).SetChargeStationAuth(ctx, params)
	if err != nil {
		return fmt.Errorf("failed to set charge station auth: %w", err)
	}

	return nil
}

func (s *Store) LookupChargeStationAuth(ctx context.Context, csId string) (*store.ChargeStationAuth, error) {
	cs, err := s.readQueries(ctx).GetChargeStationAuth(ctx, csId)
	if err != nil {
		if err == pgx.ErrNoRows {
			return nil, nil
		}
		return nil, fmt.Errorf("failed to lookup charge station auth: %w", err)
	}

	securityProfile, err := securityProfileFromInt32(cs.SecurityProfile)
	if err != nil {
		return nil, fmt.Errorf("invalid security profile: %w", err)
	}

	return &store.ChargeStationAuth{
		SecurityProfile:        securityProfile,
		Base64SHA256Password:   fromNullableText(cs.Base64Sha256Password),
		InvalidUsernameAllowed: cs.InvalidUsernameAllowed,
		OrgId:                  uuidString(cs.OrgID),

		PendingBase64SHA256Password: fromNullableText(cs.PendingBase64Sha256Password),
		Ocpp16SecurityExtension:     boolFromPg(cs.Ocpp16SecurityExtension),
	}, nil
}

// SetOcpp16SecurityExtension records whether the charge station speaks the certificate
// messages of the OCPP 1.6 security extension (nil: not known). A charge station that is
// not registered is store.ErrNotFound: no row is created for it.
func (s *Store) SetOcpp16SecurityExtension(ctx context.Context, csId string, supported *bool) error {
	rows, err := s.writeQueries(ctx).SetOcpp16SecurityExtension(ctx, SetOcpp16SecurityExtensionParams{
		ChargeStationID: csId,
		Supported:       pgBool(supported),
	})
	if err != nil {
		return fmt.Errorf("failed to set the OCPP 1.6 security extension of charge station %s: %w", csId, err)
	}
	if rows == 0 {
		return fmt.Errorf("charge station %s: %w", csId, store.ErrNotFound)
	}
	return nil
}

// ChargeStationSettingsStore implementation

// UpdateChargeStationSettings merges the given settings into the stored ones: keys in
// settings replace the stored keys of the same name and all other stored keys are kept.
// Use DeleteChargeStationSettings to remove all settings of a charge station.
func (s *Store) UpdateChargeStationSettings(ctx context.Context, chargeStationId string, settings *store.ChargeStationSettings) error {
	// The query merges JSON objects with the || operator. A nil map would be marshalled
	// to JSON null and || would then turn the stored object into an array.
	toMerge := settings.Settings
	if toMerge == nil {
		toMerge = map[string]*store.ChargeStationSetting{}
	}

	settingsJSON, err := json.Marshal(toMerge)
	if err != nil {
		return fmt.Errorf("failed to marshal settings: %w", err)
	}

	params := SetChargeStationSettingsParams{
		ChargeStationID: chargeStationId,
		Settings:        settingsJSON,
	}

	_, err = s.writeQueries(ctx).SetChargeStationSettings(ctx, params)
	if err != nil {
		return fmt.Errorf("failed to update charge station settings: %w", err)
	}

	return nil
}

func (s *Store) LookupChargeStationSettings(ctx context.Context, chargeStationId string) (*store.ChargeStationSettings, error) {
	dbSettings, err := s.readQueries(ctx).GetChargeStationSettings(ctx, chargeStationId)
	if err != nil {
		if err == pgx.ErrNoRows {
			return nil, nil
		}
		return nil, fmt.Errorf("failed to lookup charge station settings: %w", err)
	}

	// Unmarshal JSON to settings map
	var settings map[string]*store.ChargeStationSetting
	if err := json.Unmarshal(dbSettings.Settings, &settings); err != nil {
		return nil, fmt.Errorf("failed to unmarshal settings: %w", err)
	}

	return &store.ChargeStationSettings{
		ChargeStationId: chargeStationId,
		Settings:        settings,
	}, nil
}

func (s *Store) ListChargeStationSettings(ctx context.Context, pageSize int, previousChargeStationId string) ([]*store.ChargeStationSettings, error) {
	if previousChargeStationId == "" {
		previousChargeStationId = ""
	}

	pageSizeInt32, err := safeIntToInt32(pageSize)
	if err != nil {
		return nil, fmt.Errorf("invalid page size value: %w", err)
	}

	dbSettingsList, err := s.readQueries(ctx).ListChargeStationSettings(ctx, ListChargeStationSettingsParams{
		ChargeStationID: previousChargeStationId,
		Limit:           pageSizeInt32,
	})
	if err != nil {
		return nil, fmt.Errorf("failed to list charge station settings: %w", err)
	}

	result := make([]*store.ChargeStationSettings, 0, len(dbSettingsList))
	for _, dbSettings := range dbSettingsList {
		var settings map[string]*store.ChargeStationSetting
		if err := json.Unmarshal(dbSettings.Settings, &settings); err != nil {
			return nil, fmt.Errorf("failed to unmarshal settings for %s: %w", dbSettings.ChargeStationID, err)
		}

		result = append(result, &store.ChargeStationSettings{
			ChargeStationId: dbSettings.ChargeStationID,
			Settings:        settings,
		})
	}

	return result, nil
}

func (s *Store) DeleteChargeStationSettings(ctx context.Context, chargeStationId string) error {
	err := s.writeQueries(ctx).DeleteChargeStationSettings(ctx, chargeStationId)
	if err != nil {
		return fmt.Errorf("failed to delete charge station settings: %w", err)
	}
	return nil
}

func (s *Store) DeleteChargeStationSettingKeys(ctx context.Context, chargeStationId string, keys []string) error {
	if len(keys) == 0 {
		return nil
	}
	err := s.writeQueries(ctx).DeleteChargeStationSettingKeys(ctx, DeleteChargeStationSettingKeysParams{
		SettingKeys: keys, ChargeStationID: chargeStationId,
	})
	if err != nil {
		return fmt.Errorf("failed to delete charge station setting keys: %w", err)
	}
	return nil
}

// ChargeStationRuntimeDetailsStore implementation

func (s *Store) SetChargeStationRuntimeDetails(ctx context.Context, chargeStationId string, details *store.ChargeStationRuntimeDetails) error {
	params := SetChargeStationRuntimeParams{
		ChargeStationID:   chargeStationId,
		OcppVersion:       details.OcppVersion,
		Vendor:            toPgText(details.Vendor),
		Model:             toPgText(details.Model),
		SerialNumber:      toPgText(details.SerialNumber),
		FirmwareVersion:   toPgText(details.FirmwareVersion),
		Iccid:             toPgText(details.Iccid),
		Imsi:              toPgText(details.Imsi),
		MeterSerialNumber: toPgText(details.MeterSerialNumber),
		MeterType:         toPgText(details.MeterType),
		LastBootAt:        toNullTimestamptz(details.LastBootAt),
	}

	_, err := s.writeQueries(ctx).SetChargeStationRuntime(ctx, params)
	if err != nil {
		return fmt.Errorf("failed to set charge station runtime details: %w", err)
	}

	return nil
}

func (s *Store) LookupChargeStationRuntimeDetails(ctx context.Context, chargeStationId string) (*store.ChargeStationRuntimeDetails, error) {
	runtime, err := s.readQueries(ctx).GetChargeStationRuntime(ctx, chargeStationId)
	if err != nil {
		if err == pgx.ErrNoRows {
			return nil, nil
		}
		return nil, fmt.Errorf("failed to lookup charge station runtime details: %w", err)
	}

	return &store.ChargeStationRuntimeDetails{
		OcppVersion:       runtime.OcppVersion,
		FirmwareVersion:   fromPgText(runtime.FirmwareVersion),
		Model:             fromPgText(runtime.Model),
		Vendor:            fromPgText(runtime.Vendor),
		SerialNumber:      fromPgText(runtime.SerialNumber),
		Iccid:             fromPgText(runtime.Iccid),
		Imsi:              fromPgText(runtime.Imsi),
		MeterSerialNumber: fromPgText(runtime.MeterSerialNumber),
		MeterType:         fromPgText(runtime.MeterType),
		LastBootAt:        fromNullTimestamptz(runtime.LastBootAt),
	}, nil
}

// ChargeStationInstallCertificatesStore implementation

func (s *Store) UpdateChargeStationInstallCertificates(ctx context.Context, chargeStationId string, certificates *store.ChargeStationInstallCertificates) error {
	// First, delete all existing certificates for this station
	if err := s.writeQueries(ctx).DeleteChargeStationCertificates(ctx, chargeStationId); err != nil {
		return fmt.Errorf("failed to delete existing certificates: %w", err)
	}

	// Then insert all new certificates
	for _, cert := range certificates.Certificates {
		params := AddChargeStationCertificateParams{
			ChargeStationID:               chargeStationId,
			CertificateID:                 cert.CertificateId,
			CertificateType:               string(cert.CertificateType),
			Certificate:                   cert.CertificateData,
			CertificateInstallationStatus: string(cert.CertificateInstallationStatus),
			SendAfter:                     toPgTimestamp(cert.SendAfter),
		}

		_, err := s.writeQueries(ctx).AddChargeStationCertificate(ctx, params)
		if err != nil {
			return fmt.Errorf("failed to add certificate: %w", err)
		}
	}

	return nil
}

func (s *Store) LookupChargeStationInstallCertificates(ctx context.Context, chargeStationId string) (*store.ChargeStationInstallCertificates, error) {
	dbCerts, err := s.readQueries(ctx).GetChargeStationCertificates(ctx, chargeStationId)
	if err != nil {
		if err == pgx.ErrNoRows {
			return nil, nil
		}
		return nil, fmt.Errorf("failed to lookup charge station certificates: %w", err)
	}

	if len(dbCerts) == 0 {
		return nil, nil
	}

	certs := make([]*store.ChargeStationInstallCertificate, 0, len(dbCerts))
	for _, dbCert := range dbCerts {
		certs = append(certs, &store.ChargeStationInstallCertificate{
			CertificateType:               store.CertificateType(dbCert.CertificateType),
			CertificateId:                 dbCert.CertificateID,
			CertificateData:               dbCert.Certificate,
			CertificateInstallationStatus: store.CertificateInstallationStatus(dbCert.CertificateInstallationStatus),
			SendAfter:                     fromPgTimestamp(dbCert.SendAfter),
		})
	}

	return &store.ChargeStationInstallCertificates{
		ChargeStationId: chargeStationId,
		Certificates:    certs,
	}, nil
}

func (s *Store) DeleteChargeStationInstallCertificate(ctx context.Context, chargeStationId, certificateId string) error {
	err := s.writeQueries(ctx).DeleteChargeStationCertificate(ctx, DeleteChargeStationCertificateParams{
		ChargeStationID: chargeStationId,
		CertificateID:   certificateId,
	})
	if err != nil {
		return fmt.Errorf("failed to delete charge station certificate: %w", err)
	}
	return nil
}

func (s *Store) ListChargeStationInstallCertificates(ctx context.Context, pageSize int, previousChargeStationId string) ([]*store.ChargeStationInstallCertificates, error) {
	if previousChargeStationId == "" {
		previousChargeStationId = ""
	}

	pageSizeInt32, err := safeIntToInt32(pageSize)
	if err != nil {
		return nil, fmt.Errorf("invalid page size value: %w", err)
	}

	dbCertsList, err := s.readQueries(ctx).ListChargeStationCertificates(ctx, ListChargeStationCertificatesParams{
		ChargeStationID: previousChargeStationId,
		Limit:           pageSizeInt32,
	})
	if err != nil {
		return nil, fmt.Errorf("failed to list charge station certificates: %w", err)
	}

	// Group certificates by charge station ID
	certsByStation := make(map[string][]*store.ChargeStationInstallCertificate)
	for _, dbCert := range dbCertsList {
		cert := &store.ChargeStationInstallCertificate{
			CertificateType:               store.CertificateType(dbCert.CertificateType),
			CertificateId:                 dbCert.CertificateID,
			CertificateData:               dbCert.Certificate,
			CertificateInstallationStatus: store.CertificateInstallationStatus(dbCert.CertificateInstallationStatus),
			SendAfter:                     fromPgTimestamp(dbCert.SendAfter),
		}
		certsByStation[dbCert.ChargeStationID] = append(certsByStation[dbCert.ChargeStationID], cert)
	}

	result := make([]*store.ChargeStationInstallCertificates, 0, len(certsByStation))
	for csId, certs := range certsByStation {
		result = append(result, &store.ChargeStationInstallCertificates{
			ChargeStationId: csId,
			Certificates:    certs,
		})
	}

	return result, nil
}

// ChargeStationTriggerMessageStore implementation

func (s *Store) SetChargeStationTriggerMessage(ctx context.Context, chargeStationId string, triggerMessage *store.ChargeStationTriggerMessage) error {
	params := SetChargeStationTriggerParams{
		ChargeStationID: chargeStationId,
		MessageType:     string(triggerMessage.TriggerMessage),
		ConnectorID:     toNullInt32(triggerMessage.ConnectorId),
		TriggerStatus:   string(triggerMessage.TriggerStatus),
		SendAfter:       toPgTimestamp(triggerMessage.SendAfter),
	}

	_, err := s.writeQueries(ctx).SetChargeStationTrigger(ctx, params)
	if err != nil {
		return fmt.Errorf("failed to set charge station trigger message: %w", err)
	}

	return nil
}

func (s *Store) DeleteChargeStationTriggerMessage(ctx context.Context, chargeStationId string) error {
	err := s.writeQueries(ctx).DeleteChargeStationTrigger(ctx, chargeStationId)
	if err != nil {
		return fmt.Errorf("failed to delete charge station trigger message: %w", err)
	}
	return nil
}

func (s *Store) LookupChargeStationTriggerMessage(ctx context.Context, chargeStationId string) (*store.ChargeStationTriggerMessage, error) {
	trigger, err := s.readQueries(ctx).GetChargeStationTrigger(ctx, chargeStationId)
	if err != nil {
		if err == pgx.ErrNoRows {
			return nil, nil
		}
		return nil, fmt.Errorf("failed to lookup charge station trigger message: %w", err)
	}

	return &store.ChargeStationTriggerMessage{
		ChargeStationId: chargeStationId,
		TriggerMessage:  store.TriggerMessage(trigger.MessageType),
		ConnectorId:     fromNullInt32(trigger.ConnectorID),
		TriggerStatus:   store.TriggerStatus(trigger.TriggerStatus),
		SendAfter:       fromPgTimestamp(trigger.SendAfter),
	}, nil
}

func (s *Store) ListChargeStationTriggerMessages(ctx context.Context, pageSize int, previousChargeStationId string) ([]*store.ChargeStationTriggerMessage, error) {
	if previousChargeStationId == "" {
		previousChargeStationId = ""
	}

	pageSizeInt32, err := safeIntToInt32(pageSize)
	if err != nil {
		return nil, fmt.Errorf("invalid page size value: %w", err)
	}

	triggers, err := s.readQueries(ctx).ListChargeStationTriggers(ctx, ListChargeStationTriggersParams{
		ChargeStationID: previousChargeStationId,
		Limit:           pageSizeInt32,
	})
	if err != nil {
		return nil, fmt.Errorf("failed to list charge station trigger messages: %w", err)
	}

	result := make([]*store.ChargeStationTriggerMessage, 0, len(triggers))
	for _, trigger := range triggers {
		result = append(result, &store.ChargeStationTriggerMessage{
			ChargeStationId: trigger.ChargeStationID,
			TriggerMessage:  store.TriggerMessage(trigger.MessageType),
			ConnectorId:     fromNullInt32(trigger.ConnectorID),
			TriggerStatus:   store.TriggerStatus(trigger.TriggerStatus),
			SendAfter:       fromPgTimestamp(trigger.SendAfter),
		})
	}

	return result, nil
}

// ChargeStationDataTransferStore implementation

func (s *Store) SetChargeStationDataTransfer(ctx context.Context, chargeStationId string, dataTransfer *store.ChargeStationDataTransfer) error {
	params := SetChargeStationDataTransferParams{
		ChargeStationID: chargeStationId,
		VendorID:        dataTransfer.VendorId,
		MessageID:       toNullableTextPtr(dataTransfer.MessageId),
		Data:            toNullableTextPtr(dataTransfer.Data),
		Status:          string(dataTransfer.Status),
		SendAfter:       toPgTimestamptz(dataTransfer.SendAfter),
	}

	_, err := s.writeQueries(ctx).SetChargeStationDataTransfer(ctx, params)
	if err != nil {
		return fmt.Errorf("failed to set charge station data transfer: %w", err)
	}

	return nil
}

func (s *Store) LookupChargeStationDataTransfer(ctx context.Context, chargeStationId string) (*store.ChargeStationDataTransfer, error) {
	dataTransfer, err := s.readQueries(ctx).GetChargeStationDataTransfer(ctx, chargeStationId)
	if err != nil {
		if err == pgx.ErrNoRows {
			return nil, nil
		}
		return nil, fmt.Errorf("failed to lookup charge station data transfer: %w", err)
	}

	return &store.ChargeStationDataTransfer{
		ChargeStationId: dataTransfer.ChargeStationID,
		VendorId:        dataTransfer.VendorID,
		MessageId:       fromNullableTextPtr(dataTransfer.MessageID),
		Data:            fromNullableTextPtr(dataTransfer.Data),
		Status:          store.DataTransferStatus(dataTransfer.Status),
		ResponseData:    fromNullableTextPtr(dataTransfer.ResponseData),
		SendAfter:       fromPgTimestamptz(dataTransfer.SendAfter),
	}, nil
}

func (s *Store) ListChargeStationDataTransfers(ctx context.Context, pageSize int, previousChargeStationId string) ([]*store.ChargeStationDataTransfer, error) {
	if previousChargeStationId == "" {
		previousChargeStationId = ""
	}

	pageSizeInt32, err := safeIntToInt32(pageSize)
	if err != nil {
		return nil, fmt.Errorf("invalid page size value: %w", err)
	}

	dataTransfers, err := s.readQueries(ctx).ListChargeStationDataTransfers(ctx, ListChargeStationDataTransfersParams{
		ChargeStationID: previousChargeStationId,
		Limit:           pageSizeInt32,
	})
	if err != nil {
		return nil, fmt.Errorf("failed to list charge station data transfers: %w", err)
	}

	result := make([]*store.ChargeStationDataTransfer, 0, len(dataTransfers))
	for _, dt := range dataTransfers {
		result = append(result, &store.ChargeStationDataTransfer{
			ChargeStationId: dt.ChargeStationID,
			VendorId:        dt.VendorID,
			MessageId:       fromNullableTextPtr(dt.MessageID),
			Data:            fromNullableTextPtr(dt.Data),
			Status:          store.DataTransferStatus(dt.Status),
			ResponseData:    fromNullableTextPtr(dt.ResponseData),
			SendAfter:       fromPgTimestamptz(dt.SendAfter),
		})
	}

	return result, nil
}

func (s *Store) DeleteChargeStationDataTransfer(ctx context.Context, chargeStationId string) error {
	err := s.writeQueries(ctx).DeleteChargeStationDataTransfer(ctx, chargeStationId)
	if err != nil {
		return fmt.Errorf("failed to delete charge station data transfer: %w", err)
	}
	return nil
}

// ChargeStationClearCacheStore implementation

func (s *Store) SetChargeStationClearCache(ctx context.Context, chargeStationId string, clearCache *store.ChargeStationClearCache) error {
	params := SetChargeStationClearCacheParams{
		ChargeStationID: chargeStationId,
		Status:          string(clearCache.Status),
		SendAfter:       toPgTimestamptz(clearCache.SendAfter),
	}

	_, err := s.writeQueries(ctx).SetChargeStationClearCache(ctx, params)
	if err != nil {
		return fmt.Errorf("failed to set charge station clear cache: %w", err)
	}

	return nil
}

func (s *Store) LookupChargeStationClearCache(ctx context.Context, chargeStationId string) (*store.ChargeStationClearCache, error) {
	clearCache, err := s.readQueries(ctx).GetChargeStationClearCache(ctx, chargeStationId)
	if err != nil {
		if err == pgx.ErrNoRows {
			return nil, nil
		}
		return nil, fmt.Errorf("failed to lookup charge station clear cache: %w", err)
	}

	return &store.ChargeStationClearCache{
		ChargeStationId: clearCache.ChargeStationID,
		Status:          store.ClearCacheStatus(clearCache.Status),
		SendAfter:       fromPgTimestamptz(clearCache.SendAfter),
	}, nil
}

func (s *Store) ListChargeStationClearCaches(ctx context.Context, pageSize int, previousChargeStationId string) ([]*store.ChargeStationClearCache, error) {
	if previousChargeStationId == "" {
		previousChargeStationId = ""
	}

	pageSizeInt32, err := safeIntToInt32(pageSize)
	if err != nil {
		return nil, fmt.Errorf("invalid page size value: %w", err)
	}

	clearCaches, err := s.readQueries(ctx).ListChargeStationClearCaches(ctx, ListChargeStationClearCachesParams{
		ChargeStationID: previousChargeStationId,
		Limit:           pageSizeInt32,
	})
	if err != nil {
		return nil, fmt.Errorf("failed to list charge station clear caches: %w", err)
	}

	result := make([]*store.ChargeStationClearCache, 0, len(clearCaches))
	for _, cc := range clearCaches {
		result = append(result, &store.ChargeStationClearCache{
			ChargeStationId: cc.ChargeStationID,
			Status:          store.ClearCacheStatus(cc.Status),
			SendAfter:       fromPgTimestamptz(cc.SendAfter),
		})
	}

	return result, nil
}

func (s *Store) DeleteChargeStationClearCache(ctx context.Context, chargeStationId string) error {
	err := s.writeQueries(ctx).DeleteChargeStationClearCache(ctx, chargeStationId)
	if err != nil {
		return fmt.Errorf("failed to delete charge station clear cache: %w", err)
	}
	return nil
}

// ChargeStationChangeAvailabilityStore implementation

func (s *Store) SetChargeStationChangeAvailability(ctx context.Context, chargeStationId string, changeAvailability *store.ChargeStationChangeAvailability) error {
	params := SetChargeStationChangeAvailabilityParams{
		ChargeStationID:  chargeStationId,
		ConnectorID:      toNullableInt32(changeAvailability.ConnectorId),
		EvseID:           toNullableInt32(changeAvailability.EvseId),
		AvailabilityType: string(changeAvailability.Type),
		Status:           string(changeAvailability.Status),
		SendAfter:        toPgTimestamptz(changeAvailability.SendAfter),
	}

	_, err := s.writeQueries(ctx).SetChargeStationChangeAvailability(ctx, params)
	if err != nil {
		return fmt.Errorf("failed to set charge station change availability: %w", err)
	}

	return nil
}

func (s *Store) LookupChargeStationChangeAvailability(ctx context.Context, chargeStationId string) (*store.ChargeStationChangeAvailability, error) {
	changeAvailability, err := s.readQueries(ctx).GetChargeStationChangeAvailability(ctx, chargeStationId)
	if err != nil {
		if err == pgx.ErrNoRows {
			return nil, nil
		}
		return nil, fmt.Errorf("failed to lookup charge station change availability: %w", err)
	}

	return &store.ChargeStationChangeAvailability{
		ChargeStationId: changeAvailability.ChargeStationID,
		ConnectorId:     fromNullableInt32(changeAvailability.ConnectorID),
		EvseId:          fromNullableInt32(changeAvailability.EvseID),
		Type:            store.AvailabilityType(changeAvailability.AvailabilityType),
		Status:          store.AvailabilityStatus(changeAvailability.Status),
		SendAfter:       fromPgTimestamptz(changeAvailability.SendAfter),
	}, nil
}

func (s *Store) ListChargeStationChangeAvailabilities(ctx context.Context, pageSize int, previousChargeStationId string) ([]*store.ChargeStationChangeAvailability, error) {
	if previousChargeStationId == "" {
		previousChargeStationId = ""
	}

	pageSizeInt32, err := safeIntToInt32(pageSize)
	if err != nil {
		return nil, fmt.Errorf("invalid page size value: %w", err)
	}

	changeAvailabilities, err := s.readQueries(ctx).ListChargeStationChangeAvailabilities(ctx, ListChargeStationChangeAvailabilitiesParams{
		ChargeStationID: previousChargeStationId,
		Limit:           pageSizeInt32,
	})
	if err != nil {
		return nil, fmt.Errorf("failed to list charge station change availabilities: %w", err)
	}

	result := make([]*store.ChargeStationChangeAvailability, 0, len(changeAvailabilities))
	for _, ca := range changeAvailabilities {
		result = append(result, &store.ChargeStationChangeAvailability{
			ChargeStationId: ca.ChargeStationID,
			ConnectorId:     fromNullableInt32(ca.ConnectorID),
			EvseId:          fromNullableInt32(ca.EvseID),
			Type:            store.AvailabilityType(ca.AvailabilityType),
			Status:          store.AvailabilityStatus(ca.Status),
			SendAfter:       fromPgTimestamptz(ca.SendAfter),
		})
	}

	return result, nil
}

func (s *Store) DeleteChargeStationChangeAvailability(ctx context.Context, chargeStationId string) error {
	err := s.writeQueries(ctx).DeleteChargeStationChangeAvailability(ctx, chargeStationId)
	if err != nil {
		return fmt.Errorf("failed to delete charge station change availability: %w", err)
	}
	return nil
}

func (s *Store) SetChargeStationCertificateQuery(ctx context.Context, chargeStationId string, query *store.ChargeStationCertificateQuery) error {
	_, err := s.writeQueries(ctx).SetChargeStationCertificateQuery(ctx, SetChargeStationCertificateQueryParams{
		ChargeStationID: chargeStationId,
		CertificateType: textFromString(query.CertificateType),
		QueryStatus:     string(query.QueryStatus),
		SendAfter:       toPgTimestamp(query.SendAfter),
	})
	if err != nil {
		return fmt.Errorf("failed to set certificate query: %w", err)
	}
	return nil
}

func (s *Store) DeleteChargeStationCertificateQuery(ctx context.Context, chargeStationId string) error {
	err := s.writeQueries(ctx).DeleteChargeStationCertificateQuery(ctx, chargeStationId)
	if err != nil {
		return fmt.Errorf("failed to delete certificate query: %w", err)
	}
	return nil
}

func (s *Store) LookupChargeStationCertificateQuery(ctx context.Context, chargeStationId string) (*store.ChargeStationCertificateQuery, error) {
	row, err := s.readQueries(ctx).LookupChargeStationCertificateQuery(ctx, chargeStationId)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil
		}
		return nil, fmt.Errorf("failed to lookup certificate query: %w", err)
	}
	return &store.ChargeStationCertificateQuery{
		ChargeStationId: row.ChargeStationID,
		CertificateType: stringFromText(row.CertificateType),
		QueryStatus:     store.CertificateQueryStatus(row.QueryStatus),
		SendAfter:       fromPgTimestamp(row.SendAfter),
	}, nil
}

func (s *Store) ListChargeStationCertificateQueries(ctx context.Context, pageSize int, previousChargeStationId string) ([]*store.ChargeStationCertificateQuery, error) {
	rows, err := s.readQueries(ctx).ListChargeStationCertificateQueries(ctx, ListChargeStationCertificateQueriesParams{
		ChargeStationID: previousChargeStationId,
		Limit:           int32(pageSize),
	})
	if err != nil {
		return nil, fmt.Errorf("failed to list certificate queries: %w", err)
	}

	var result []*store.ChargeStationCertificateQuery
	for _, row := range rows {
		result = append(result, &store.ChargeStationCertificateQuery{
			ChargeStationId: row.ChargeStationID,
			CertificateType: stringFromText(row.CertificateType),
			QueryStatus:     store.CertificateQueryStatus(row.QueryStatus),
			SendAfter:       fromPgTimestamp(row.SendAfter),
		})
	}
	return result, nil
}

func (s *Store) SetChargeStationCertificateDeletion(ctx context.Context, chargeStationId string, deletion *store.ChargeStationCertificateDeletion) error {
	_, err := s.writeQueries(ctx).SetChargeStationCertificateDeletion(ctx, SetChargeStationCertificateDeletionParams{
		ChargeStationID: chargeStationId,
		HashAlgorithm:   deletion.HashAlgorithm,
		IssuerNameHash:  deletion.IssuerNameHash,
		IssuerKeyHash:   deletion.IssuerKeyHash,
		SerialNumber:    deletion.SerialNumber,
		DeletionStatus:  string(deletion.DeletionStatus),
		SendAfter:       toPgTimestamp(deletion.SendAfter),
	})
	if err != nil {
		return fmt.Errorf("failed to set certificate deletion: %w", err)
	}
	return nil
}

func (s *Store) DeleteChargeStationCertificateDeletion(ctx context.Context, chargeStationId string) error {
	err := s.writeQueries(ctx).DeleteChargeStationCertificateDeletion(ctx, chargeStationId)
	if err != nil {
		return fmt.Errorf("failed to delete certificate deletion: %w", err)
	}
	return nil
}

func (s *Store) LookupChargeStationCertificateDeletion(ctx context.Context, chargeStationId string) (*store.ChargeStationCertificateDeletion, error) {
	row, err := s.readQueries(ctx).LookupChargeStationCertificateDeletion(ctx, chargeStationId)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil
		}
		return nil, fmt.Errorf("failed to lookup certificate deletion: %w", err)
	}
	return &store.ChargeStationCertificateDeletion{
		ChargeStationId: row.ChargeStationID,
		HashAlgorithm:   row.HashAlgorithm,
		IssuerNameHash:  row.IssuerNameHash,
		IssuerKeyHash:   row.IssuerKeyHash,
		SerialNumber:    row.SerialNumber,
		DeletionStatus:  store.CertificateDeletionStatus(row.DeletionStatus),
		SendAfter:       fromPgTimestamp(row.SendAfter),
	}, nil
}

func (s *Store) ListChargeStationCertificateDeletions(ctx context.Context, pageSize int, previousChargeStationId string) ([]*store.ChargeStationCertificateDeletion, error) {
	rows, err := s.readQueries(ctx).ListChargeStationCertificateDeletions(ctx, ListChargeStationCertificateDeletionsParams{
		ChargeStationID: previousChargeStationId,
		Limit:           int32(pageSize),
	})
	if err != nil {
		return nil, fmt.Errorf("failed to list certificate deletions: %w", err)
	}

	var result []*store.ChargeStationCertificateDeletion
	for _, row := range rows {
		result = append(result, &store.ChargeStationCertificateDeletion{
			ChargeStationId: row.ChargeStationID,
			HashAlgorithm:   row.HashAlgorithm,
			IssuerNameHash:  row.IssuerNameHash,
			IssuerKeyHash:   row.IssuerKeyHash,
			SerialNumber:    row.SerialNumber,
			DeletionStatus:  store.CertificateDeletionStatus(row.DeletionStatus),
			SendAfter:       fromPgTimestamp(row.SendAfter),
		})
	}
	return result, nil
}
