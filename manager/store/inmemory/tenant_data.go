// SPDX-License-Identifier: Apache-2.0

package inmemory

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sync/atomic"
	"time"

	"github.com/google/uuid"

	"github.com/thoughtworks/maeve-csms/manager/store"
)

// The jobs on the data of the tenants keep the rules of the PostgreSQL table: an org has
// one queued or running job of a kind at most, a job is claimed by one runner, and a
// runner whose job was claimed again writes nothing. The lock of the store makes each of
// those changes one step, as the statements of PostgreSQL are.

func copyTenantDataJob(job *store.TenantDataJob) *store.TenantDataJob {
	c := *job
	c.Params = slices.Clone(job.Params)
	c.FileId = copyOrNil(job.FileId)
	c.ObjectKey = copyOrNil(job.ObjectKey)
	c.Sha256 = copyOrNil(job.Sha256)
	c.SizeBytes = copyOrNil(job.SizeBytes)
	c.Counts = maps.Clone(job.Counts)
	if c.Counts == nil {
		c.Counts = map[string]int64{}
	}
	c.Error = copyOrNil(job.Error)
	c.StartedAt = copyOrNil(job.StartedAt)
	c.HeartbeatAt = copyOrNil(job.HeartbeatAt)
	c.CompletedAt = copyOrNil(job.CompletedAt)
	return &c
}

// tenantDataJobKey returns the canonical text of the id of a job, or "" for what is not
// an id.
func tenantDataJobKey(id string) string {
	parsed, err := uuid.Parse(id)
	if err != nil {
		return ""
	}
	return parsed.String()
}

func compareTenantDataJobsOldestFirst(a, b *store.TenantDataJob) int {
	return cmp.Or(a.CreatedAt.Compare(b.CreatedAt), cmp.Compare(a.Id, b.Id))
}

func (s *Store) CreateTenantDataJob(_ context.Context, job *store.TenantDataJob) (*store.TenantDataJob, bool, error) {
	if err := store.CheckTenantDataJob(job); err != nil {
		return nil, false, err
	}
	orgId, err := canonicalOrgId(job.OrgId)
	if err != nil {
		return nil, false, fmt.Errorf("create tenant data job: %w", err)
	}
	stored := copyTenantDataJob(job)
	stored.OrgId = orgId
	stored.Status = store.TenantDataJobQueued
	stored.FileId, stored.ObjectKey, stored.Sha256, stored.SizeBytes, stored.Error = nil, nil, nil, nil, nil
	stored.Counts = map[string]int64{}
	stored.Attempts = 0
	stored.StartedAt, stored.HeartbeatAt, stored.CompletedAt = nil, nil, nil
	if len(stored.Params) == 0 {
		stored.Params = json.RawMessage(`{}`)
	} else if stored.Params, err = compactDocument(stored.Params); err != nil {
		return nil, false, fmt.Errorf("create tenant data job: %w", err)
	}
	if stored.Id == "" {
		id, err := uuid.NewV7()
		if err != nil {
			return nil, false, fmt.Errorf("create tenant data job: %w", err)
		}
		stored.Id = id.String()
	} else {
		stored.Id = tenantDataJobKey(stored.Id)
	}

	s.Lock()
	defer s.Unlock()
	for _, existing := range s.tenantDataJobs {
		if existing.OrgId == orgId && existing.Kind == stored.Kind && existing.Status.Active() {
			return copyTenantDataJob(existing), false, nil
		}
	}
	if _, taken := s.tenantDataJobs[stored.Id]; taken {
		return nil, false, fmt.Errorf("tenant data job %s: %w", stored.Id, store.ErrAlreadyExists)
	}
	if stored.CreatedAt.IsZero() {
		stored.CreatedAt = s.clock.Now()
	}
	stored.CreatedAt = store.TenantDataTimestamp(stored.CreatedAt)
	s.tenantDataJobs[stored.Id] = stored
	return copyTenantDataJob(stored), true, nil
}

func (s *Store) GetTenantDataJob(_ context.Context, orgId, jobId string) (*store.TenantDataJob, error) {
	org, err := canonicalOrgId(orgId)
	s.Lock()
	defer s.Unlock()
	job := s.tenantDataJobs[tenantDataJobKey(jobId)]
	if err != nil || job == nil || job.OrgId != org {
		return nil, fmt.Errorf("tenant data job %s: %w", jobId, store.ErrNotFound)
	}
	return copyTenantDataJob(job), nil
}

func (s *Store) LatestTenantDataJob(_ context.Context, orgId string, kind store.TenantDataJobKind, status *store.TenantDataJobStatus) (*store.TenantDataJob, error) {
	org, err := canonicalOrgId(orgId)
	if err != nil {
		return nil, fmt.Errorf("latest %s job of org %s: %w", kind, orgId, store.ErrNotFound)
	}
	s.Lock()
	defer s.Unlock()
	var latest *store.TenantDataJob
	for _, job := range s.tenantDataJobs {
		if job.OrgId != org || job.Kind != kind || (status != nil && job.Status != *status) {
			continue
		}
		if latest == nil || compareTenantDataJobsOldestFirst(job, latest) > 0 {
			latest = job
		}
	}
	if latest == nil {
		return nil, fmt.Errorf("latest %s job of org %s: %w", kind, orgId, store.ErrNotFound)
	}
	return copyTenantDataJob(latest), nil
}

// staleTenantDataJob reports whether a job is running without a runner: its heartbeat is
// older than staleBefore.
func staleTenantDataJob(job *store.TenantDataJob, staleBefore time.Time) bool {
	return job.Status == store.TenantDataJobRunning && job.HeartbeatAt != nil && job.HeartbeatAt.Before(staleBefore)
}

func (s *Store) ClaimTenantDataJob(_ context.Context, kinds []store.TenantDataJobKind, now time.Time, staleAfter time.Duration, maxAttempts int) (*store.TenantDataJob, error) {
	now = store.TenantDataTimestamp(now)
	staleBefore := now.Add(-staleAfter)

	s.Lock()
	defer s.Unlock()
	var next *store.TenantDataJob
	for _, job := range s.tenantDataJobs {
		if !slices.Contains(kinds, job.Kind) {
			continue
		}
		claimable := job.Status == store.TenantDataJobQueued || (staleTenantDataJob(job, staleBefore) && job.Attempts < maxAttempts)
		if claimable && (next == nil || compareTenantDataJobsOldestFirst(job, next) < 0) {
			next = job
		}
	}
	if next == nil {
		return nil, fmt.Errorf("claim tenant data job: %w", store.ErrNotFound)
	}
	next.Status = store.TenantDataJobRunning
	if next.StartedAt == nil {
		next.StartedAt = &now
	}
	heartbeat := now
	next.HeartbeatAt = &heartbeat
	next.Attempts++
	return copyTenantDataJob(next), nil
}

// runningTenantDataJob returns the job when it is running in the attempt. The caller
// holds the lock.
func (s *Store) runningTenantDataJob(jobId string, attempt int) (*store.TenantDataJob, error) {
	job := s.tenantDataJobs[tenantDataJobKey(jobId)]
	if job == nil {
		return nil, fmt.Errorf("tenant data job %s: %w", jobId, store.ErrNotFound)
	}
	if job.Status != store.TenantDataJobRunning || job.Attempts != attempt {
		return nil, fmt.Errorf("tenant data job %s: %w: it is not running in this attempt", jobId, store.ErrInvalidState)
	}
	return job, nil
}

func (s *Store) HeartbeatTenantDataJob(_ context.Context, jobId string, attempt int, now time.Time) error {
	s.Lock()
	defer s.Unlock()
	job, err := s.runningTenantDataJob(jobId, attempt)
	if err != nil {
		return err
	}
	heartbeat := store.TenantDataTimestamp(now)
	job.HeartbeatAt = &heartbeat
	return nil
}

func (s *Store) FinishTenantDataJob(_ context.Context, job *store.TenantDataJob) error {
	if err := store.CheckTenantDataJobResult(job); err != nil {
		return err
	}
	s.Lock()
	defer s.Unlock()
	stored, err := s.runningTenantDataJob(job.Id, job.Attempts)
	if err != nil {
		return err
	}
	stored.Status = job.Status
	stored.FileId = copyOrNil(job.FileId)
	if stored.FileId != nil {
		*stored.FileId = tenantDataJobKey(*stored.FileId)
	}
	stored.ObjectKey = copyOrNil(job.ObjectKey)
	stored.Sha256 = copyOrNil(job.Sha256)
	stored.SizeBytes = copyOrNil(job.SizeBytes)
	stored.Counts = maps.Clone(job.Counts)
	if stored.Counts == nil {
		stored.Counts = map[string]int64{}
	}
	stored.Error = copyOrNil(job.Error)
	completed := store.TenantDataTimestamp(*job.CompletedAt)
	stored.CompletedAt = &completed
	return nil
}

func (s *Store) FailStaleTenantDataJobs(_ context.Context, kinds []store.TenantDataJobKind, now time.Time, staleAfter time.Duration, maxAttempts int, reason string) ([]*store.TenantDataJob, error) {
	if reason == "" {
		return nil, errors.New("fail stale tenant data jobs: no reason")
	}
	now = store.TenantDataTimestamp(now)
	staleBefore := now.Add(-staleAfter)

	s.Lock()
	defer s.Unlock()
	var failed []*store.TenantDataJob
	for _, job := range s.tenantDataJobs {
		if !slices.Contains(kinds, job.Kind) || !staleTenantDataJob(job, staleBefore) || job.Attempts < maxAttempts {
			continue
		}
		job.Status = store.TenantDataJobFailed
		why := reason
		job.Error = &why
		completed := now
		job.CompletedAt = &completed
		failed = append(failed, copyTenantDataJob(job))
	}
	slices.SortFunc(failed, compareTenantDataJobsOldestFirst)
	return failed, nil
}

// tenantDataRow is one row of a dataset by the names of its columns. A column that the
// row does not set is exported as null: this store does not keep everything that the
// tables of PostgreSQL have.
type tenantDataRow map[string]any

// tenantDataOrg tells the rows of one org from the others.
type tenantDataOrg struct {
	s   *Store
	org string // canonical
}

// is reports whether orgId is the org.
func (o tenantDataOrg) is(orgId string) bool {
	id, err := canonicalOrgId(orgId)
	return err == nil && id == o.org
}

// station reports whether the charge station is in the org now.
func (o tenantDataOrg) station(chargeStationId string) bool {
	return o.is(o.s.orgIdForStation(chargeStationId))
}

// rawDocument returns text as JSON when it is JSON, and as a JSON string otherwise.
func rawDocument(text *string) any {
	if text == nil {
		return nil
	}
	if json.Valid([]byte(*text)) {
		return json.RawMessage(*text)
	}
	return *text
}

// The rows of the tables that the legal archive reads too: one place says what this store
// keeps of them.

func tariffVersionTenantDataRow(v *store.TariffVersion) tenantDataRow {
	return tenantDataRow{"tariff_id": v.TariffId, "version": v.Version, "currency": v.Currency, "type": v.Type,
		"tariff_alt_text": v.AltText, "tariff_alt_url": v.AltUrl, "start_date_time": v.StartDateTime,
		"end_date_time": v.EndDateTime, "elements": v.Elements, "energy_mix": v.EnergyMix,
		"idle_detection": v.IdleDetection, "created_at": v.CreatedAt, "created_by": v.CreatedBy}
}

func transactionTenantDataRow(t *store.Transaction) tenantDataRow {
	return tenantDataRow{"id": t.TransactionId, "charge_station_id": t.ChargeStationId, "org_id": t.OrgId,
		"token_uid": t.IdToken, "token_type": t.TokenType, "id_token_group": t.IdTokenGroup,
		"token_group_id": t.TokenGroupId, "meter_start": t.MeterStartWh, "meter_stop": t.MeterStopWh,
		"start_timestamp": t.StartedAt, "stop_timestamp": t.StoppedAt, "stopped_reason": t.StopReason,
		"updated_seq_no": t.UpdatedSeqNoCount, "offline": t.Offline, "last_cost": t.LastCost, "evse_id": t.EvseId,
		"connector_id": t.ConnectorId, "energy_wh": t.EnergyWh, "reservation_id": t.ReservationId,
		"tariff_id": t.TariffId, "tariff_version": t.TariffVersion, "tariff_source": t.TariffSource,
		"no_cdr": t.NoCdr, "remote_start_id": t.RemoteStartId, "charging_state": t.ChargingState,
		"last_seq_no": t.LastSeqNo}
}

func cdrTenantDataRow(c *store.Cdr) tenantDataRow {
	return tenantDataRow{"id": c.Id, "org_id": c.OrgId, "party_ref": c.PartyRef, "country_code": c.CountryCode,
		"party_id": c.PartyId, "ocpi_id": c.OcpiId, "station_key": c.StationKey, "transaction_id": c.TransactionId,
		"revision": c.Revision, "financial_type": c.FinancialType, "credit_reference_id": c.CreditReferenceId,
		"start_date_time": c.StartDateTime, "end_date_time": c.EndDateTime, "auth_method": c.AuthMethod,
		"authorization_reference": c.AuthorizationReference, "token": c.Token, "token_uid": c.Token.Uid,
		"contract_id": c.Token.ContractId, "emsp_country_code": c.Token.CountryCode,
		"emsp_party_id": c.Token.PartyId, "location": c.Location, "location_id": c.LocationId,
		"evse_uid": c.EvseUid, "connector_uid": c.ConnectorUid, "meter_id": c.MeterId,
		"meter_start_wh": c.MeterStartWh, "meter_stop_wh": c.MeterStopWh, "currency": c.Currency,
		"tariff_id": c.TariffId, "tariff_version": c.TariffVersion, "tariff_source": c.TariffSource,
		"tariff": c.Tariff, "charging_periods": c.ChargingPeriods, "price_breakdown": c.PriceBreakdown,
		"rating_input": c.RatingInput, "total_energy_wh": c.TotalEnergyWh, "total_time_s": c.TotalTimeS,
		"total_charging_s": c.TotalChargingS, "total_parking_s": c.TotalParkingS, "unpriced": c.Unpriced,
		"remark": c.Remark, "correction": c.Correction, "created_at": c.CreatedAt}
}

// tenantDataBuilders collect the rows of each dataset of one org. The caller holds the
// lock. A dataset of store.TenantDatasets that has no builder here is an error of the
// export, and a test says so.
var tenantDataBuilders = map[store.TenantDataset]func(o tenantDataOrg, add func(tenantDataRow)){
	"tenant": func(o tenantDataOrg, add func(tenantDataRow)) {
		for _, t := range o.s.tenants {
			if o.is(t.OrgId) {
				add(tenantDataRow{"org_id": t.OrgId, "parent_id": t.ParentId, "path": t.Path, "slug": t.Slug, "org_key": t.OrgKey,
					"parties": t.Parties, "entitlements_version": t.EntitlementsVersion, "entitlements": t.Entitlements,
					"config_version": t.ConfigVersion, "config": t.Config, "status": t.Status, "created_at": t.CreatedAt,
					"updated_at": t.UpdatedAt})
			}
		}
	},
	"tenant_hostnames": func(o tenantDataOrg, add func(tenantDataRow)) {
		for _, t := range o.s.tenants {
			if o.is(t.OrgId) {
				for _, hostname := range t.Hostnames {
					add(tenantDataRow{"hostname": hostname, "org_id": t.OrgId})
				}
			}
		}
	},
	"locations": func(o tenantDataOrg, add func(tenantDataRow)) {
		for _, l := range o.s.assetLocations {
			if o.is(l.OrgId) {
				add(tenantDataRow{"id": l.Id, "org_id": l.OrgId, "party_ref": l.PartyRef, "ocpi_id": l.OcpiId, "name": l.Name,
					"address": l.Address, "city": l.City, "postal_code": l.PostalCode, "state": l.State, "country": l.Country,
					"latitude": l.Latitude, "longitude": l.Longitude, "time_zone": l.TimeZone, "parking_type": l.ParkingType,
					"publish": l.Publish, "opening_times": l.OpeningTimes, "facilities": l.Facilities,
					"charging_when_closed": l.ChargingWhenClosed, "external_refs": l.ExternalRefs,
					"default_tariff_ref": l.DefaultTariffRef, "version": l.Version, "created_at": l.CreatedAt,
					"updated_at": l.UpdatedAt, "deleted_at": l.DeletedAt})
			}
		}
	},
	"evses": func(o tenantDataOrg, add func(tenantDataRow)) {
		for _, e := range o.s.assetEvses {
			if o.is(e.OrgId) {
				add(tenantDataRow{"id": e.Id, "org_id": e.OrgId, "location_id": e.LocationId, "station_key": e.StationKey,
					"ocpp_evse_id": e.OcppEvseId, "evse_id": e.EvseId, "physical_reference": e.PhysicalReference,
					"status": e.Status, "version": e.Version, "created_at": e.CreatedAt, "updated_at": e.UpdatedAt,
					"deleted_at": e.DeletedAt})
			}
		}
	},
	"connectors": func(o tenantDataOrg, add func(tenantDataRow)) {
		for _, c := range o.s.assetConnectors {
			if o.is(c.OrgId) {
				add(tenantDataRow{"id": c.Id, "org_id": c.OrgId, "evse_uid": c.EvseUid, "ocpp_connector_id": c.OcppConnectorId,
					"ocpi_id": c.OcpiId, "standard": c.Standard, "format": c.Format, "power_type": c.PowerType,
					"max_voltage": c.MaxVoltage, "max_amperage": c.MaxAmperage, "max_electric_power": c.MaxElectricPower,
					"tariff_ref": c.TariffRef, "adhoc_tariff_ref": c.AdhocTariffRef, "version": c.Version,
					"created_at": c.CreatedAt, "updated_at": c.UpdatedAt})
			}
		}
	},
	// the hashes of the passwords of a charge station are never put into a row
	"stations": func(o tenantDataOrg, add func(tenantDataRow)) {
		for id, auth := range o.s.chargeStationAuth {
			if !o.station(id) {
				continue
			}
			row := tenantDataRow{"charge_station_id": id, "org_id": o.s.orgIdForStation(id),
				"security_profile": auth.SecurityProfile, "invalid_username_allowed": auth.InvalidUsernameAllowed,
				"ocpp16_security_extension": auth.Ocpp16SecurityExtension}
			if cs := o.s.chargeStations[id]; cs != nil {
				row["location_id"] = cs.LocationId
				row["display_name"] = cs.DisplayName
				row["max_capacity_kw"] = cs.MaxCapacityKw
				row["allow_any_token"] = cs.AllowAnyToken
				row["state"] = cs.State
				row["state_changed_at"] = cs.StateChangedAt
				row["state_reason"] = cs.StateReason
				row["onboarding"] = cs.Onboarding
				row["shared_credentials"] = cs.SharedCredentials
				row["created_at"] = cs.CreatedAt
				row["updated_at"] = cs.UpdatedAt
			}
			add(row)
		}
	},
	"station_settings": func(o tenantDataOrg, add func(tenantDataRow)) {
		for id, settings := range o.s.chargeStationSettings {
			if o.station(id) {
				add(tenantDataRow{"charge_station_id": id, "settings": settings.Settings})
			}
		}
	},
	"station_runtime": func(o tenantDataOrg, add func(tenantDataRow)) {
		for id, r := range o.s.chargeStationRuntimeDetails {
			if o.station(id) {
				add(tenantDataRow{"charge_station_id": id, "ocpp_version": r.OcppVersion, "vendor": r.Vendor, "model": r.Model,
					"serial_number": r.SerialNumber, "firmware_version": r.FirmwareVersion, "iccid": r.Iccid, "imsi": r.Imsi,
					"meter_serial_number": r.MeterSerialNumber, "meter_type": r.MeterType, "last_boot_at": r.LastBootAt})
			}
		}
	},
	"station_status": func(o tenantDataOrg, add func(tenantDataRow)) {
		for id, st := range o.s.chargeStationStatuses {
			if o.station(id) {
				add(tenantDataRow{"charge_station_id": id, "connected": st.Connected, "last_heartbeat": st.LastHeartbeat,
					"firmware_version": st.FirmwareVersion, "model": st.Model, "vendor": st.Vendor,
					"serial_number": st.SerialNumber, "last_connected_at": st.LastConnectedAt,
					"last_disconnected_at": st.LastDisconnectedAt, "last_seen_at": st.LastSeenAt,
					"connection_id": st.ConnectionId, "updated_at": st.UpdatedAt})
			}
		}
	},
	"connector_status": func(o tenantDataOrg, add func(tenantDataRow)) {
		for id, connectors := range o.s.connectorStatuses {
			if !o.station(id) {
				continue
			}
			for _, c := range connectors {
				add(tenantDataRow{"charge_station_id": id, "evse_id": c.EvseId, "connector_id": c.ConnectorId, "status": c.Status,
					"error_code": c.ErrorCode, "info": c.Info, "timestamp": c.Timestamp, "vendor_error_code": c.VendorErrorCode,
					"vendor_id": c.VendorId, "current_transaction_id": c.CurrentTransactionId, "updated_at": c.UpdatedAt})
			}
		}
	},
	"station_events": func(o tenantDataOrg, add func(tenantDataRow)) {
		for _, id := range slices.Sorted(maps.Keys(o.s.chargeStationEvents)) {
			for _, e := range o.s.chargeStationEvents[id] {
				if o.is(e.OrgId) {
					add(tenantDataRow{"id": e.Id, "org_id": e.OrgId, "charge_station_id": id, "timestamp": e.Timestamp,
						"event_type": e.EventType, "category": e.Category, "tech_code": e.TechCode, "tech_info": e.TechInfo,
						"event_data": e.EventData, "component_id": e.ComponentId, "variable_id": e.VariableId,
						"cleared": e.Cleared, "event_id": e.EventId, "trigger": e.Trigger,
						"notification_type": e.NotificationType, "actual_value": e.ActualValue, "severity": e.Severity,
						"evse_id": e.EvseId, "connector_id": e.ConnectorId, "transaction_id": e.TransactionId,
						"variable_monitoring_id": e.VariableMonitoringId, "created_at": e.CreatedAt})
				}
			}
		}
	},
	"device_reports": func(o tenantDataOrg, add func(tenantDataRow)) {
		for id, reports := range o.s.deviceReports {
			if !o.station(id) {
				continue
			}
			for _, r := range reports {
				add(tenantDataRow{"id": r.Id, "charge_station_id": id, "request_id": r.RequestId, "generated_at": r.GeneratedAt,
					"report_type": r.ReportType, "report_data": rawDocument(r.ReportData), "created_at": r.CreatedAt})
			}
		}
	},
	"variable_monitoring": func(o tenantDataOrg, add func(tenantDataRow)) {
		for _, id := range slices.Sorted(maps.Keys(o.s.variableMonitoring)) {
			monitors := o.s.variableMonitoring[id]
			for _, key := range slices.Sorted(maps.Keys(monitors)) {
				m := monitors[key]
				if o.is(m.OrgId) {
					add(tenantDataRow{"id": m.Id, "org_id": m.OrgId, "charge_station_id": id, "monitor_id": m.MonitorId,
						"component_name": m.ComponentName, "component_instance": m.ComponentInstance, "evse_id": m.EvseId,
						"connector_id": m.ConnectorId, "variable_name": m.VariableName,
						"variable_instance": m.VariableInstance, "monitor_type": m.MonitorType, "value": m.Value,
						"severity": m.Severity, "transaction": m.Transaction, "status": m.Status, "source": m.Source,
						"command_id": m.CommandId, "created_at": m.CreatedAt, "updated_at": m.UpdatedAt})
				}
			}
		}
	},
	"token_groups": func(o tenantDataOrg, add func(tenantDataRow)) {
		for _, g := range o.s.tokenGroups {
			if o.is(g.OrgId) {
				add(tenantDataRow{"id": g.Id, "org_id": g.OrgId, "name": g.Name, "prefix_match": g.PrefixMatch,
					"override_tariff_ref": g.OverrideTariffRef, "version": g.Version, "created_at": g.CreatedAt,
					"updated_at": g.UpdatedAt})
			}
		}
	},
	"tokens": func(o tenantDataOrg, add func(tenantDataRow)) {
		for _, entry := range o.s.tokens {
			if t := entry.token; o.is(t.OrgId) {
				// #nosec G115 -- the number of a token of a test store
				add(tenantDataRow{"id": int64(entry.seq), "org_id": t.OrgId, "country_code": t.CountryCode, "party_id": t.PartyId,
					"type": t.Type, "uid": t.Uid, "contract_id": t.ContractId, "visual_number": t.VisualNumber,
					"issuer": t.Issuer, "group_id": t.GroupId, "token_group_id": t.TokenGroupId, "valid": t.Valid,
					"language_code": t.LanguageCode, "cache_mode": t.CacheMode, "last_updated": t.LastUpdated,
					"expires_at": t.ExpiresAt})
			}
		}
	},
	"tariffs": func(o tenantDataOrg, add func(tenantDataRow)) {
		for _, t := range o.s.tariffs {
			if o.is(t.OrgId) {
				add(tenantDataRow{"id": t.Id, "org_id": t.OrgId, "party_ref": t.PartyRef, "ocpi_id": t.OcpiId, "name": t.Name,
					"current_version": t.CurrentVersion, "deleted_at": t.DeletedAt, "created_at": t.CreatedAt,
					"updated_at": t.UpdatedAt})
			}
		}
	},
	"tariff_versions": func(o tenantDataOrg, add func(tenantDataRow)) {
		for key, versions := range o.s.tariffVersions {
			if t := o.s.tariffs[key]; t == nil || !o.is(t.OrgId) {
				continue
			}
			for _, v := range versions {
				add(tariffVersionTenantDataRow(v))
			}
		}
	},
	// a transaction belongs to the org that it was made for, wherever its station is now
	"transactions": func(o tenantDataOrg, add func(tenantDataRow)) {
		for _, t := range o.s.transactions {
			if o.is(t.OrgId) {
				add(transactionTenantDataRow(t))
			}
		}
	},
	"transaction_meter_values": func(o tenantDataOrg, add func(tenantDataRow)) {
		transactions := make([]*store.Transaction, 0, len(o.s.transactions))
		for _, t := range o.s.transactions {
			if o.is(t.OrgId) {
				transactions = append(transactions, t)
			}
		}
		slices.SortFunc(transactions, func(a, b *store.Transaction) int {
			return cmp.Or(cmp.Compare(a.ChargeStationId, b.ChargeStationId), cmp.Compare(a.TransactionId, b.TransactionId))
		})
		id := 0
		for _, t := range transactions {
			for _, mv := range t.MeterValues {
				id++
				add(tenantDataRow{"id": id, "charge_station_id": t.ChargeStationId, "transaction_id": t.TransactionId,
					"timestamp": mv.Timestamp, "sampled_values": mv.SampledValues})
			}
		}
	},
	"meter_values": func(o tenantDataOrg, add func(tenantDataRow)) {
		keys := slices.Collect(maps.Keys(o.s.meterValues))
		slices.SortFunc(keys, func(a, b meterValueKey) int {
			return cmp.Or(cmp.Compare(a.chargeStationId, b.chargeStationId), cmp.Compare(a.evseId, b.evseId))
		})
		id := 0
		for _, key := range keys {
			for _, mv := range o.s.meterValues[key] {
				if !o.is(mv.orgId) {
					continue
				}
				id++
				add(tenantDataRow{"id": id, "org_id": mv.orgId, "charge_station_id": mv.ChargeStationId, "evse_id": mv.EvseId,
					"transaction_id": mv.TransactionId, "timestamp": mv.MeterValue.Timestamp,
					"sampled_values": mv.MeterValue.SampledValues})
			}
		}
	},
	"cdrs": func(o tenantDataOrg, add func(tenantDataRow)) {
		for _, c := range o.s.cdrs {
			if o.is(c.OrgId) {
				add(cdrTenantDataRow(c))
			}
		}
	},
	"reservations": func(o tenantDataOrg, add func(tenantDataRow)) {
		for _, r := range o.s.reservations {
			if o.is(r.OrgId) {
				add(tenantDataRow{"reservation_id": r.ReservationId, "charge_station_id": r.ChargeStationId, "org_id": r.OrgId,
					"connector_id": r.ConnectorId, "id_tag": r.IdTag, "parent_id_tag": r.ParentIdTag,
					"expiry_date": r.ExpiryDate, "status": r.Status, "created_at": r.CreatedAt})
			}
		}
	},
	"charging_profiles": func(o tenantDataOrg, add func(tenantDataRow)) {
		for _, p := range o.s.chargingProfiles {
			if o.is(p.OrgId) {
				add(tenantDataRow{"id": p.ChargingProfileId, "org_id": p.OrgId, "charge_station_id": p.ChargeStationId,
					"connector_id": p.ConnectorId, "charging_profile_id": p.ChargingProfileId,
					"transaction_id": p.TransactionId, "ocpp201_transaction_id": p.Ocpp201TransactionId, "stack_level": p.StackLevel,
					"charging_profile_purpose": p.ChargingProfilePurpose, "charging_profile_kind": p.ChargingProfileKind,
					"recurrency_kind": p.RecurrencyKind, "valid_from": p.ValidFrom, "valid_to": p.ValidTo})
			}
		}
	},
	"local_auth_list": func(o tenantDataOrg, add func(tenantDataRow)) {
		for id, entries := range o.s.localAuthListEntries {
			if !o.station(id) {
				continue
			}
			for _, e := range entries {
				row := tenantDataRow{"charge_station_id": id, "id_tag": e.IdTag}
				if e.IdTagInfo != nil {
					row["status"] = e.IdTagInfo.Status
					row["expiry_date"] = e.IdTagInfo.ExpiryDate
					row["parent_id_tag"] = e.IdTagInfo.ParentIdTag
				}
				add(row)
			}
		}
	},
	"local_auth_list_versions": func(o tenantDataOrg, add func(tenantDataRow)) {
		for id, version := range o.s.localAuthListVersions {
			if o.station(id) {
				add(tenantDataRow{"charge_station_id": id, "version": version})
			}
		}
	},
	"display_messages": func(o tenantDataOrg, add func(tenantDataRow)) {
		for _, id := range slices.Sorted(maps.Keys(o.s.displayMessages)) {
			messages := o.s.displayMessages[id]
			for _, key := range slices.Sorted(maps.Keys(messages)) {
				m := messages[key]
				if !o.is(m.OrgId) {
					continue
				}
				add(tenantDataRow{"org_id": m.OrgId, "charge_station_id": id, "message_id": m.Id, "priority": m.Priority,
					"state": m.State, "start_date_time": m.StartDateTime, "end_date_time": m.EndDateTime,
					"transaction_id": m.TransactionId, "content": m.Message.Content, "language": m.Message.Language,
					"format": m.Message.Format, "display": m.Display, "sync_status": m.SyncStatus, "sync_error": m.SyncError,
					"command_id": m.CommandId, "source": m.Source, "missing_on_station": m.MissingOnStation,
					"reported_request_id": m.ReportedRequestId, "created_at": m.CreatedAt, "updated_at": m.UpdatedAt})
			}
		}
	},
	"session_rules": func(o tenantDataOrg, add func(tenantDataRow)) {
		for _, r := range o.s.sessionRules {
			if o.is(r.OrgId) {
				add(tenantDataRow{"id": r.Id, "org_id": r.OrgId, "scope": r.Scope, "scope_ref": r.ScopeRef, "kind": r.Kind,
					"name": r.Name, "params": r.Params, "enabled": r.Enabled, "version": r.Version, "created_at": r.CreatedAt,
					"updated_at": r.UpdatedAt})
			}
		}
	},
	// the dedupe key of an event is never put into a row
	"session_rule_events": func(o tenantDataOrg, add func(tenantDataRow)) {
		for _, e := range o.s.sessionRuleEvents {
			if o.is(e.OrgId) {
				add(tenantDataRow{"id": e.Id, "org_id": e.OrgId, "rule_id": e.RuleId, "kind": e.Kind, "stage": e.Stage,
					"dry_run": e.DryRun, "station_key": e.StationKey, "connector_id": e.ConnectorId,
					"transaction_id": e.TransactionId, "token_uid": e.TokenUid, "details": e.Details,
					"command_id": e.CommandId, "created_at": e.CreatedAt})
			}
		}
	},
	"commands": func(o tenantDataOrg, add func(tenantDataRow)) {
		for _, c := range o.s.commands {
			if o.is(c.OrgId) {
				add(tenantDataRow{"id": c.Id, "org_id": c.OrgId, "station_key": c.StationKey, "ocpp_version": c.OcppVersion,
					"action": c.Action, "payload": c.Payload, "status": c.Status, "result": c.Result,
					"error_code": c.ErrorCode, "error_description": c.ErrorDescription, "progress": c.Progress,
					"progress_at": c.ProgressAt, "actor": c.Actor, "created_at": c.CreatedAt, "sent_at": c.SentAt,
					"completed_at": c.CompletedAt, "expires_at": c.ExpiresAt, "redact_paths": c.RedactPaths,
					"request_id": c.RequestId})
			}
		}
	},
	"status_history": func(o tenantDataOrg, add func(tenantDataRow)) {
		for _, entries := range o.s.statusHistory {
			for _, e := range entries {
				if o.is(e.OrgId) {
					add(tenantDataRow{"id": e.Id, "org_id": e.OrgId, "station_key": e.StationKey, "evse_id": e.EvseId,
						"connector_id": e.ConnectorId, "kind": e.Kind, "status": e.Status, "error_code": e.ErrorCode,
						"info": e.Info, "vendor_id": e.VendorId, "vendor_error_code": e.VendorErrorCode,
						"station_timestamp": e.StationTimestamp, "effective_at": e.EffectiveAt, "recorded_at": e.RecordedAt})
				}
			}
		}
	},
	"presence": func(o tenantDataOrg, add func(tenantDataRow)) {
		for _, p := range o.s.connectorPresence {
			if o.is(p.OrgId) {
				add(tenantDataRow{"org_id": p.OrgId, "station_key": p.StationKey, "evse_id": p.EvseId,
					"connector_id": p.ConnectorId, "subject_key": p.SubjectKey, "day": p.Day.Format(time.DateOnly),
					"first_seen": p.FirstSeen, "last_seen": p.LastSeen})
			}
		}
	},
	"device_model_variables": func(o tenantDataOrg, add func(tenantDataRow)) {
		// in the order of their keys: two exports of the same rows are the same
		for _, station := range slices.Sorted(maps.Keys(o.s.deviceModel)) {
			variables := o.s.deviceModel[station]
			for _, key := range slices.Sorted(maps.Keys(variables)) {
				v := variables[key]
				if o.is(v.OrgId) {
					add(tenantDataRow{"org_id": v.OrgId, "station_key": v.StationKey, "component_name": v.ComponentName,
						"component_instance": v.ComponentInstance, "evse_id": v.EvseId, "connector_id": v.ConnectorId,
						"variable_name": v.VariableName, "variable_instance": v.VariableInstance, "attribute_type": v.AttributeType,
						"value": v.Value, "mutability": v.Mutability, "persistent": v.Persistent, "constant": v.Constant,
						"data_type": v.DataType, "unit": v.Unit, "min_limit": v.MinLimit, "max_limit": v.MaxLimit,
						"values_list": v.ValuesList, "supports_monitoring": v.SupportsMonitoring, "source": v.Source,
						"report_request_id": v.ReportRequestId, "value_status": v.ValueStatus, "updated_at": v.UpdatedAt})
				}
			}
		}
	},
	"device_model_report_requests": func(o tenantDataOrg, add func(tenantDataRow)) {
		for _, requests := range o.s.deviceModelRequests {
			for _, r := range requests {
				if o.is(r.OrgId) {
					add(tenantDataRow{"org_id": r.OrgId, "station_key": r.StationKey, "request_id": r.RequestId,
						"kind": r.Kind, "report_base": r.ReportBase, "status": r.Status, "command_id": r.CommandId,
						"requested_at": r.RequestedAt, "generated_at": r.GeneratedAt, "last_seq_no": r.LastSeqNo,
						"frames": r.Frames, "completed_at": r.CompletedAt})
				}
			}
		}
	},
	// the reference to the private key of a CA is never put into a row
	"trust_anchors": func(o tenantDataOrg, add func(tenantDataRow)) {
		for _, a := range o.s.trustAnchors {
			if o.is(a.OrgId) {
				add(tenantDataRow{"id": a.Id, "org_id": a.OrgId, "kind": a.Kind, "label": a.Label,
					"certificate_pem": a.CertificatePem, "fingerprint_sha256": a.FingerprintSHA256, "subject": a.Subject,
					"not_before": a.NotBefore, "not_after": a.NotAfter, "issuing_ca_id": a.IssuingCAId,
					"chain_pem": a.ChainPem, "generation": a.Generation, "signing": a.Signing, "revoked_at": a.RevokedAt,
					"revocation_reason": a.RevocationReason, "created_at": a.CreatedAt})
			}
		}
	},
	"station_certificates": func(o tenantDataOrg, add func(tenantDataRow)) {
		for _, c := range o.s.issuedCertificates {
			if o.is(c.OrgId) {
				add(tenantDataRow{"org_id": c.OrgId, "serial_number": c.SerialNumber,
					"issuer_fingerprint_sha256": c.IssuerFingerprintSHA256, "station_key": c.StationKey,
					"fingerprint_sha256": c.FingerprintSHA256, "not_before": c.NotBefore, "not_after": c.NotAfter,
					"revoked_at": c.RevokedAt, "revocation_reason": c.RevocationReason, "revoked_by": c.RevokedBy,
					"created_at": c.CreatedAt})
			}
		}
	},
	// what is known about a file, never where its content is
	"files": func(o tenantDataOrg, add func(tenantDataRow)) {
		for _, f := range o.s.files {
			if o.is(f.OrgId) {
				add(tenantDataRow{"id": f.Id, "org_id": f.OrgId, "kind": f.Kind, "status": f.Status, "file_name": f.FileName,
					"content_type": f.ContentType, "size_bytes": f.SizeBytes, "sha256": f.Sha256, "metadata": f.Metadata,
					"station_key": f.StationKey, "command_id": f.CommandId, "upload_protocol": f.UploadProtocol,
					"created_by": f.CreatedBy, "created_at": f.CreatedAt, "uploaded_at": f.UploadedAt,
					"expires_at": f.ExpiresAt, "deleted_at": f.DeletedAt})
			}
		}
	},
	"ocpi_tenant_parties": func(o tenantDataOrg, add func(tenantDataRow)) {
		for _, p := range o.s.ocpiParties {
			if o.is(p.OrgId) {
				add(tenantDataRow{"id": p.Id, "org_id": p.OrgId, "role": "CPO", "country_code": p.CountryCode,
					"party_id": p.PartyId, "internal": p.Internal, "name": p.BusinessDetails.Name,
					"website": p.BusinessDetails.Website, "logo_url": p.BusinessDetails.LogoUrl, "status": p.Status,
					"created_at": p.CreatedAt, "updated_at": p.UpdatedAt})
			}
		}
	},
	// the tokens of a connection are never put into a row
	"ocpi_connections": func(o tenantDataOrg, add func(tenantDataRow)) {
		for _, c := range o.s.ocpiConnections {
			if o.is(c.OrgId) {
				add(tenantDataRow{"id": c.Id, "org_id": c.OrgId, "party_ref": c.PartyRef, "name": c.Name, "kind": c.Kind,
					"purpose": c.Purpose, "status": c.Status, "initiated_by": c.InitiatedBy, "version": c.Version,
					"peer_versions_url": c.PeerVersionsUrl, "peer_version_url": c.PeerVersionUrl, "peer_roles": c.PeerRoles,
					"peer_endpoints": c.PeerEndpoints, "disabled_modules": c.DisabledModules, "last_error": c.LastError,
					"registered_at": c.RegisteredAt, "created_at": c.CreatedAt, "updated_at": c.UpdatedAt})
			}
		}
	},
	"ocpi_authorizations": func(o tenantDataOrg, add func(tenantDataRow)) {
		for _, a := range o.s.ocpiAuthorizations {
			if o.is(a.OrgId) {
				add(tenantDataRow{"id": a.Id, "org_id": a.OrgId, "party_ref": a.PartyRef, "connection_id": a.ConnectionId,
					"auth_method": a.AuthMethod, "authorization_reference": a.AuthorizationReference,
					"token": json.RawMessage(a.Token), "token_uid": a.TokenUid, "emsp_country_code": a.EmspCountryCode,
					"emsp_party_id": a.EmspPartyId, "station_key": a.StationKey, "location_id": a.LocationId,
					"evse_uid": a.EvseUid, "connector_id": a.ConnectorId, "expires_at": a.ExpiresAt,
					"consumed_by_session": a.ConsumedBySession, "created_at": a.CreatedAt})
			}
		}
	},
	"ocpi_tokens": func(o tenantDataOrg, add func(tenantDataRow)) {
		for _, t := range o.s.ocpiTokens {
			if o.is(t.OrgId) {
				add(tenantDataRow{"org_id": t.OrgId, "party_ref": t.PartyRef, "connection_id": t.ConnectionId,
					"country_code": t.CountryCode, "party_id": t.PartyId, "uid": t.Uid, "type": t.Type,
					"contract_id": t.ContractId, "visual_number": t.VisualNumber, "issuer": t.Issuer, "group_id": t.GroupId,
					"valid": t.Valid, "whitelist": t.Whitelist, "language": t.Language,
					"default_profile_type": t.DefaultProfileType, "energy_contract": json.RawMessage(t.EnergyContract),
					"last_updated": t.LastUpdated, "created_at": t.CreatedAt, "updated_at": t.UpdatedAt})
			}
		}
	},
	"ocpi_commands": func(o tenantDataOrg, add func(tenantDataRow)) {
		for _, c := range o.s.ocpiCommands {
			if o.is(c.OrgId) {
				add(tenantDataRow{"id": c.Id, "org_id": c.OrgId, "party_ref": c.PartyRef, "connection_id": c.ConnectionId,
					"emsp_country_code": c.EmspCountryCode, "emsp_party_id": c.EmspPartyId, "command": c.Command,
					"station_key": c.StationKey, "ocpp_reservation_id": c.OcppReservationId, "deadline_at": c.DeadlineAt,
					"result": c.Result, "result_message": c.ResultMessage, "delivered_at": c.DeliveredAt,
					"created_at": c.CreatedAt, "updated_at": c.UpdatedAt})
			}
		}
	},
	"ocpi_reservations": func(o tenantDataOrg, add func(tenantDataRow)) {
		for _, r := range o.s.ocpiReservations {
			if o.is(r.OrgId) {
				add(tenantDataRow{"ocpp_reservation_id": r.OcppReservationId, "org_id": r.OrgId, "party_ref": r.PartyRef,
					"connection_id": r.ConnectionId, "emsp_country_code": r.EmspCountryCode, "emsp_party_id": r.EmspPartyId,
					"reservation_id": r.ReservationId, "station_key": r.StationKey, "evse_uid": r.EvseUid,
					"expiry_date": r.ExpiryDate, "created_at": r.CreatedAt, "updated_at": r.UpdatedAt})
			}
		}
	},
	"ocpi_sessions": func(o tenantDataOrg, add func(tenantDataRow)) {
		for _, r := range o.s.ocpiSessions {
			if o.is(r.OrgId) {
				add(tenantDataRow{"id": r.Id, "org_id": r.OrgId, "party_ref": r.PartyRef, "connection_id": r.ConnectionId,
					"emsp_country_code": r.EmspCountryCode, "emsp_party_id": r.EmspPartyId, "station_key": r.StationKey,
					"transaction_id": r.TransactionId, "authorization_id": r.AuthorizationId, "status": r.Status,
					"data": json.RawMessage(r.Data), "last_updated": r.LastUpdated, "last_pushed_at": r.LastPushedAt,
					"created_at": r.CreatedAt})
			}
		}
	},
	"ocpi_cdrs": func(o tenantDataOrg, add func(tenantDataRow)) {
		for _, c := range o.s.ocpiCdrs {
			if o.is(c.OrgId) {
				add(tenantDataRow{"id": c.Id, "org_id": c.OrgId, "party_ref": c.PartyRef, "connection_id": c.ConnectionId,
					"emsp_country_code": c.EmspCountryCode, "emsp_party_id": c.EmspPartyId, "session_id": c.SessionId,
					"credit": c.Credit, "data": json.RawMessage(c.Data), "last_updated": c.LastUpdated,
					"delivered_at": c.DeliveredAt, "peer_location_url": c.PeerLocationUrl, "created_at": c.CreatedAt})
			}
		}
	},
	"ocpi_locations": func(o tenantDataOrg, add func(tenantDataRow)) {
		for _, l := range o.s.locations {
			if o.is(l.OrgId) {
				add(tenantDataRow{"id": l.Id, "org_id": l.OrgId, "location_data": l})
			}
		}
	},
	// the credentials tokens of OCPI are never put into a row
	"ocpi_parties": func(o tenantDataOrg, add func(tenantDataRow)) {
		parties := make([]*store.OcpiParty, 0, len(o.s.partyDetails))
		for _, p := range o.s.partyDetails {
			if o.is(p.OrgId) {
				parties = append(parties, p)
			}
		}
		slices.SortFunc(parties, func(a, b *store.OcpiParty) int {
			return cmp.Or(cmp.Compare(a.Role, b.Role), cmp.Compare(a.CountryCode, b.CountryCode), cmp.Compare(a.PartyId, b.PartyId))
		})
		for i, p := range parties {
			add(tenantDataRow{"id": i + 1, "org_id": p.OrgId, "role": p.Role, "country_code": p.CountryCode,
				"party_id": p.PartyId, "url": p.Url})
		}
	},
	"ocpi_registrations": func(o tenantDataOrg, add func(tenantDataRow)) {
		for _, r := range o.s.registrations {
			if o.is(r.OrgId) {
				add(tenantDataRow{"org_id": r.OrgId, "status": r.Status})
			}
		}
	},
}

// compareTenantDataValues orders two values of a column: numbers by their value, times by
// their instant, everything else by its text.
func compareTenantDataValues(a, b any) int {
	switch x := a.(type) {
	case int:
		if y, ok := b.(int); ok {
			return cmp.Compare(x, y)
		}
	case int64:
		if y, ok := b.(int64); ok {
			return cmp.Compare(x, y)
		}
	case time.Time:
		if y, ok := b.(time.Time); ok {
			return x.Compare(y)
		}
	}
	return cmp.Compare(fmt.Sprint(a), fmt.Sprint(b))
}

// ExportTenantDataset gives the rows of the dataset that this store keeps for the org, in
// the order of the dataset, with the columns that it keeps; the others are null.
func (s *Store) ExportTenantDataset(ctx context.Context, orgId string, dataset store.TenantDataset, emit func(row json.RawMessage) error) (int64, error) {
	spec, found := store.FindTenantDataset(dataset)
	if !found {
		return 0, fmt.Errorf("unknown tenant dataset %q", dataset)
	}
	if emit == nil {
		return 0, fmt.Errorf("export dataset %s: nothing takes the rows", dataset)
	}
	if err := ctx.Err(); err != nil {
		return 0, fmt.Errorf("export dataset %s: %w", dataset, err)
	}
	build := tenantDataBuilders[dataset]
	if build == nil {
		return 0, fmt.Errorf("export dataset %s: the in-memory store has no rows for it", dataset)
	}
	org, err := canonicalOrgId(orgId)
	if err != nil {
		return 0, fmt.Errorf("export dataset %s: %w", dataset, err)
	}

	// the rows are encoded while the lock is held, so that they hold nothing of the store
	// when they are handed on, and handed on without it
	var encoded []json.RawMessage
	err = func() error {
		s.Lock()
		defer s.Unlock()
		var rows []tenantDataRow
		build(tenantDataOrg{s: s, org: org}, func(row tenantDataRow) { rows = append(rows, row) })
		encoded, err = encodeTenantDataRows(spec, rows)
		return err
	}()
	if err != nil {
		return 0, err
	}

	var count int64
	for _, row := range encoded {
		if err := ctx.Err(); err != nil {
			return count, fmt.Errorf("export dataset %s: %w", dataset, err)
		}
		if err := emit(row); err != nil {
			return count, err
		}
		count++
	}
	return count, nil
}

// encodeTenantDataRows orders the rows as the dataset says and encodes each with the
// columns of the dataset.
func encodeTenantDataRows(spec *store.TenantDatasetSpec, rows []tenantDataRow) ([]json.RawMessage, error) {
	slices.SortStableFunc(rows, func(a, b tenantDataRow) int {
		for _, name := range spec.OrderBy {
			if c := compareTenantDataValues(a[name], b[name]); c != 0 {
				return c
			}
		}
		return 0
	})
	encoded := make([]json.RawMessage, 0, len(rows))
	for _, row := range rows {
		values := make(map[string]json.RawMessage, len(row))
		for name, value := range row {
			raw, err := json.Marshal(value)
			if err != nil {
				return nil, fmt.Errorf("export dataset %s: the column %s: %w", spec.Name, name, err)
			}
			values[name] = raw
		}
		line, err := spec.EncodeRow(values)
		if err != nil {
			return nil, err
		}
		encoded = append(encoded, line)
	}
	return encoded, nil
}

// tenantArchiveRows collects the rows of the sets of the legal archive of one org. The
// caller holds the lock.
func tenantArchiveRows(o tenantDataOrg) map[store.TenantArchiveSet][]tenantDataRow {
	rows := map[store.TenantArchiveSet][]tenantDataRow{}
	// what the CDRs of the org name
	transactions := map[string]bool{}
	type tariffVersion struct {
		tariff  string
		version int
	}
	versions := map[tariffVersion]bool{}
	for _, c := range o.s.cdrs {
		if !o.is(c.OrgId) {
			continue
		}
		rows[store.TenantArchiveCdrs] = append(rows[store.TenantArchiveCdrs], cdrTenantDataRow(c))
		transactions[cdrTransactionKey(c.StationKey, c.TransactionId)] = true
		if c.TariffId != nil && c.TariffVersion != nil {
			versions[tariffVersion{tariff: stationOrgId(*c.TariffId), version: *c.TariffVersion}] = true
		}
	}
	for _, t := range o.s.transactions {
		// a transaction that was made before its charge station had an org has no org,
		// and its CDR the org of the charge station
		ofNoOrg := t.OrgId == "" || stationOrgId(t.OrgId) == store.LegacyOrgId
		if transactions[cdrTransactionKey(t.ChargeStationId, t.TransactionId)] && (o.is(t.OrgId) || ofNoOrg) {
			rows[store.TenantArchiveSessions] = append(rows[store.TenantArchiveSessions], transactionTenantDataRow(t))
		}
	}
	for key, stored := range o.s.tariffVersions {
		if t := o.s.tariffs[key]; t == nil || !o.is(t.OrgId) {
			continue
		}
		for _, v := range stored {
			if versions[tariffVersion{tariff: stationOrgId(v.TariffId), version: v.Version}] {
				rows[store.TenantArchiveTariffVersions] = append(rows[store.TenantArchiveTariffVersions], tariffVersionTenantDataRow(v))
			}
		}
	}
	return rows
}

// tenantArchiveSnapshot is what the sets of the legal archive of one org held at one
// moment, encoded: it holds nothing of the store.
type tenantArchiveSnapshot struct {
	sets map[store.TenantArchiveSet][]json.RawMessage
	// closed is set when the read that the snapshot was made for returned
	closed atomic.Bool
}

func (a *tenantArchiveSnapshot) ReadSet(ctx context.Context, set store.TenantArchiveSet, emit func(row json.RawMessage) error) (int64, error) {
	if _, found := store.FindTenantArchiveSet(set); !found {
		return 0, fmt.Errorf("unknown set of the legal archive %q", set)
	}
	if emit == nil {
		return 0, fmt.Errorf("archive set %s: nothing takes the rows", set)
	}
	if a.closed.Load() {
		return 0, fmt.Errorf("archive set %s: the snapshot is closed", set)
	}
	var count int64
	for _, row := range a.sets[set] {
		if err := ctx.Err(); err != nil {
			return count, fmt.Errorf("archive set %s: %w", set, err)
		}
		if err := emit(row); err != nil {
			return count, err
		}
		count++
	}
	return count, nil
}

// ReadTenantArchive collects and encodes all sets while the lock is held, once: that is
// the snapshot. The rows have the columns that this store keeps; the others are null.
func (s *Store) ReadTenantArchive(ctx context.Context, orgId string, read func(snapshot store.TenantArchiveSnapshot) error) error {
	if read == nil {
		return fmt.Errorf("read tenant archive: nothing reads the snapshot")
	}
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("read tenant archive: %w", err)
	}
	org, err := canonicalOrgId(orgId)
	if err != nil {
		return fmt.Errorf("read tenant archive: %w", err)
	}
	if err := store.CheckTenantArchiveSets(store.TenantArchiveSets, store.TenantDatasets); err != nil {
		return err
	}

	snapshot := &tenantArchiveSnapshot{sets: map[store.TenantArchiveSet][]json.RawMessage{}}
	err = func() error {
		s.Lock()
		defer s.Unlock()
		rows := tenantArchiveRows(tenantDataOrg{s: s, org: org})
		for i := range store.TenantArchiveSets {
			set := &store.TenantArchiveSets[i]
			spec, err := set.Rows()
			if err != nil {
				return err
			}
			// only the columns of the set: a row has nothing that the set does not name
			kept := make([]tenantDataRow, 0, len(rows[set.Name]))
			for _, row := range rows[set.Name] {
				narrow := make(tenantDataRow, len(spec.Columns))
				for _, c := range spec.Columns {
					if value, found := row[c.Name]; found {
						narrow[c.Name] = value
					}
				}
				kept = append(kept, narrow)
			}
			encoded, err := encodeTenantDataRows(spec, kept)
			if err != nil {
				return err
			}
			snapshot.sets[set.Name] = encoded
		}
		return nil
	}()
	if err != nil {
		return err
	}
	defer snapshot.closed.Store(true)
	return read(snapshot)
}
