// SPDX-License-Identifier: Apache-2.0

package inmemory

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/thoughtworks/maeve-csms/manager/store"
)

// The purge of a tenant keeps the rules of the PostgreSQL store: every delete names the
// org and happens only while the tenant is purging, the tables are those of
// store.TenantPurgeTables, and a row belongs to an org as the export says. The lock of
// the store makes each call one step. What this store keeps under one key (the settings
// of a charge station, the meter values of a transaction) counts as one row.

// stationOwned reports whether the charge station belongs to the org: it is registered
// in the org now, or it is not registered and its key starts with the org key of the
// tenant.
func (o tenantDataOrg) stationOwned(chargeStationId string) bool {
	if auth := o.s.chargeStationAuth[chargeStationId]; auth != nil {
		return o.is(o.s.orgIdForStation(chargeStationId))
	}
	tenant := o.s.tenants[o.org]
	return tenant != nil && strings.HasPrefix(chargeStationId, tenant.OrgKey+".")
}

// transactionOwned reports whether a transaction counts for the org in the checks of a
// purge: it has the org, or it has no org of its own and its charge station belongs to
// the org.
func (o tenantDataOrg) transactionOwned(t *store.Transaction) bool {
	if o.is(t.OrgId) {
		return true
	}
	return (t.OrgId == "" || stationOrgId(t.OrgId) == store.LegacyOrgId) && o.stationOwned(t.ChargeStationId)
}

// purgeEntries deletes at most limit entries of m that own is true for, and returns how
// many it deleted. A limit below zero deletes nothing and only counts them.
func purgeEntries[K comparable, V any](m map[K]V, limit int, own func(key K, value V) bool, deleted func(key K, value V)) int64 {
	var n int64
	for key, value := range m {
		if !own(key, value) {
			continue
		}
		if limit >= 0 {
			if n == int64(limit) {
				break
			}
			delete(m, key)
			if deleted != nil {
				deleted(key, value)
			}
		}
		n++
	}
	return n
}

// purgeNestedEntries is purgeEntries for what is kept in a map of maps (by the key of a
// charge station, then by the key of the row).
func purgeNestedEntries[K, L comparable, V any](m map[K]map[L]V, limit int, own func(value V) bool) int64 {
	var n int64
	for _, inner := range m {
		left := limit
		if limit >= 0 {
			if left = limit - int(n); left == 0 {
				break
			}
		}
		n += purgeEntries(inner, left, func(_ L, value V) bool { return own(value) }, nil)
	}
	return n
}

// purgeStationEntries is purgeEntries for what is kept by the key of a charge station.
func purgeStationEntries[V any](o tenantDataOrg, m map[string]V, limit int) int64 {
	return purgeEntries(m, limit, func(stationKey string, _ V) bool { return o.stationOwned(stationKey) }, nil)
}

// tenantPurgers delete, or with a limit below zero count, the rows of one org in what
// this store keeps of each table of store.TenantPurgeTables. The caller holds the lock.
var tenantPurgers = map[string]func(o tenantDataOrg, limit int) int64{
	"file_credentials": func(o tenantDataOrg, limit int) int64 {
		return purgeEntries(o.s.fileCredentials, limit, func(_ string, c *store.FileCredential) bool { return o.is(c.OrgId) },
			func(_ string, c *store.FileCredential) { delete(o.s.fileCredentialUsernames, c.Username) })
	},
	"files": func(o tenantDataOrg, limit int) int64 {
		return purgeEntries(o.s.files, limit, func(_ string, f *store.FileRecord) bool { return o.is(f.OrgId) },
			func(id string, f *store.FileRecord) {
				delete(o.s.fileObjectKeys, f.ObjectKey)
				// the cascade of file_credentials.file_id: a credential of another org to the
				// file (a firmware that an org below inherits) goes with it
				for key, c := range o.s.fileCredentials {
					if tenantDataJobKey(c.FileId) == id {
						delete(o.s.fileCredentialUsernames, c.Username)
						delete(o.s.fileCredentials, key)
					}
				}
			})
	},
	"ocpi_cdrs": func(o tenantDataOrg, limit int) int64 {
		return purgeEntries(o.s.ocpiCdrs, limit, func(_ string, c *store.OcpiCdrRecord) bool { return o.is(c.OrgId) }, nil)
	},
	"ocpi_sessions": func(o tenantDataOrg, limit int) int64 {
		return purgeEntries(o.s.ocpiSessions, limit, func(_ string, r *store.OcpiSessionRecord) bool { return o.is(r.OrgId) }, nil)
	},
	"ocpi_authorizations": func(o tenantDataOrg, limit int) int64 {
		return purgeEntries(o.s.ocpiAuthorizations, limit, func(_ string, a *store.OcpiAuthorization) bool { return o.is(a.OrgId) }, nil)
	},
	"ocpi_commands": func(o tenantDataOrg, limit int) int64 {
		return purgeEntries(o.s.ocpiCommands, limit, func(_ string, c *store.OcpiCommand) bool { return o.is(c.OrgId) }, nil)
	},
	"ocpi_reservations": func(o tenantDataOrg, limit int) int64 {
		return purgeEntries(o.s.ocpiReservations, limit, func(_ ocpiReservationKey, r *store.OcpiReservation) bool { return o.is(r.OrgId) }, nil)
	},
	"ocpi_tokens": func(o tenantDataOrg, limit int) int64 {
		return purgeEntries(o.s.ocpiTokens, limit, func(_ ocpiTokenKey, t *store.OcpiToken) bool { return o.is(t.OrgId) }, nil)
	},
	"ocpi_location_index": func(o tenantDataOrg, limit int) int64 {
		return purgeEntries(o.s.ocpiLocationIndex, limit, func(_ string, e *store.OcpiLocationIndexEntry) bool { return o.is(e.OrgId) }, nil)
	},
	"ocpi_connections": func(o tenantDataOrg, limit int) int64 {
		return purgeEntries(o.s.ocpiConnections, limit, func(_ string, c *store.OcpiConnection) bool { return o.is(c.OrgId) },
			func(id string, _ *store.OcpiConnection) {
				// the cascades of the tables that refer to the connection
				delete(o.s.ocpiModuleSyncs, id)
				delete(o.s.ocpiHubParties, id)
				for pushId, item := range o.s.ocpiPushes {
					if item.ConnectionId == id {
						delete(o.s.ocpiPushes, pushId)
					}
				}
			})
	},
	"ocpi_tenant_parties": func(o tenantDataOrg, limit int) int64 {
		return purgeEntries(o.s.ocpiParties, limit, func(_ string, p *store.OcpiTenantParty) bool { return o.is(p.OrgId) }, nil)
	},
	"ocpi_registrations": func(o tenantDataOrg, limit int) int64 {
		return purgeEntries(o.s.registrations, limit, func(_ string, r *store.OcpiRegistration) bool { return o.is(r.OrgId) }, nil)
	},
	"ocpi_parties": func(o tenantDataOrg, limit int) int64 {
		return purgeEntries(o.s.partyDetails, limit, func(_ string, p *store.OcpiParty) bool { return o.is(p.OrgId) }, nil)
	},
	"locations": func(o tenantDataOrg, limit int) int64 {
		return purgeEntries(o.s.locations, limit, func(_ string, l *store.Location) bool { return o.is(l.OrgId) }, nil)
	},
	"certificates": func(o tenantDataOrg, limit int) int64 {
		return purgeEntries(o.s.certificates, limit, func(key certificateKey, _ string) bool { return o.is(key.orgId) }, nil)
	},
	"issued_station_certificates": func(o tenantDataOrg, limit int) int64 {
		return purgeEntries(o.s.issuedCertificates, limit, func(_ issuedCertificateKey, c *store.IssuedCertificate) bool { return o.is(c.OrgId) }, nil)
	},
	"tenant_trust_anchors": func(o tenantDataOrg, limit int) int64 {
		return purgeEntries(o.s.trustAnchors, limit, func(_ string, a *store.TrustAnchor) bool { return o.is(a.OrgId) }, nil)
	},
	"device_model_variables": func(o tenantDataOrg, limit int) int64 {
		return purgeNestedEntries(o.s.deviceModel, limit, func(v *store.DeviceModelVariable) bool { return o.is(v.OrgId) })
	},
	"device_model_report_requests": func(o tenantDataOrg, limit int) int64 {
		return purgeNestedEntries(o.s.deviceModelRequests, limit, func(r *store.DeviceModelReportRequest) bool { return o.is(r.OrgId) })
	},
	"connector_presence_days": func(o tenantDataOrg, limit int) int64 {
		return purgeEntries(o.s.connectorPresence, limit, func(_ presenceKey, p *store.ConnectorPresenceDay) bool { return o.is(p.OrgId) }, nil)
	},
	"connector_status_history": func(o tenantDataOrg, limit int) int64 {
		var n int64
		for stationKey, entries := range o.s.statusHistory {
			kept := entries[:0:0]
			for _, e := range entries {
				if o.is(e.OrgId) && (limit < 0 || n < int64(limit)) {
					n++
					if limit >= 0 {
						continue
					}
				}
				kept = append(kept, e)
			}
			if limit < 0 {
				continue
			}
			if len(kept) == 0 {
				delete(o.s.statusHistory, stationKey)
			} else {
				o.s.statusHistory[stationKey] = kept
			}
		}
		return n
	},
	"commands": func(o tenantDataOrg, limit int) int64 {
		return purgeEntries(o.s.commands, limit, func(_ string, c *store.Command) bool { return o.is(c.OrgId) }, nil)
	},
	"session_rule_events": func(o tenantDataOrg, limit int) int64 {
		return purgeEntries(o.s.sessionRuleEvents, limit, func(_ string, e *store.SessionRuleEvent) bool { return o.is(e.OrgId) },
			func(id string, _ *store.SessionRuleEvent) {
				for key, eventId := range o.s.sessionRuleDedupeKeys {
					if eventId == id {
						delete(o.s.sessionRuleDedupeKeys, key)
					}
				}
			})
	},
	"session_rules": func(o tenantDataOrg, limit int) int64 {
		return purgeEntries(o.s.sessionRules, limit, func(_ string, r *store.SessionRule) bool { return o.is(r.OrgId) }, nil)
	},
	"charging_profiles": func(o tenantDataOrg, limit int) int64 {
		return purgeEntries(o.s.chargingProfiles, limit, func(_ chargingProfileKey, p *store.ChargingProfile) bool { return o.is(p.OrgId) }, nil)
	},
	"reservations": func(o tenantDataOrg, limit int) int64 {
		return purgeEntries(o.s.reservations, limit, func(_ int, r *store.Reservation) bool { return o.is(r.OrgId) }, nil)
	},
	"meter_values": func(o tenantDataOrg, limit int) int64 {
		var n int64
		for key, values := range o.s.meterValues {
			kept := values[:0:0]
			for _, mv := range values {
				if o.is(mv.orgId) && (limit < 0 || n < int64(limit)) {
					n++
					if limit >= 0 {
						continue
					}
				}
				kept = append(kept, mv)
			}
			if limit < 0 {
				continue
			}
			if len(kept) == 0 {
				delete(o.s.meterValues, key)
			} else {
				o.s.meterValues[key] = kept
			}
		}
		return n
	},
	// the meter values of a transaction are kept in the transaction
	"transaction_meter_values": func(o tenantDataOrg, limit int) int64 {
		var n int64
		for _, t := range o.s.transactions {
			if !o.is(t.OrgId) || len(t.MeterValues) == 0 {
				continue
			}
			if limit >= 0 {
				if n == int64(limit) {
					break
				}
				t.MeterValues = nil
			}
			n++
		}
		return n
	},
	"transactions": func(o tenantDataOrg, limit int) int64 {
		return purgeEntries(o.s.transactions, limit, func(_ string, t *store.Transaction) bool { return o.is(t.OrgId) }, nil)
	},
	"display_messages": func(o tenantDataOrg, limit int) int64 {
		return purgeNestedEntries(o.s.displayMessages, limit, func(m *store.DisplayMessage) bool { return o.is(m.OrgId) })
	},
	"local_auth_list_versions": func(o tenantDataOrg, limit int) int64 {
		return purgeStationEntries(o, o.s.localAuthListVersions, limit)
	},
	"local_auth_list_entries": func(o tenantDataOrg, limit int) int64 {
		return purgeStationEntries(o, o.s.localAuthListEntries, limit)
	},
	"variable_monitoring": func(o tenantDataOrg, limit int) int64 {
		return purgeNestedEntries(o.s.variableMonitoring, limit, func(m *store.VariableMonitoringConfig) bool { return o.is(m.OrgId) })
	},
	"device_report": func(o tenantDataOrg, limit int) int64 {
		return purgeStationEntries(o, o.s.deviceReports, limit)
	},
	"charge_station_event": func(o tenantDataOrg, limit int) int64 {
		var n int64
		for station, events := range o.s.chargeStationEvents {
			kept := events[:0:0]
			for _, e := range events {
				if o.is(e.OrgId) && (limit < 0 || n < int64(limit)) {
					n++
					if limit >= 0 {
						continue
					}
				}
				kept = append(kept, e)
			}
			o.s.chargeStationEvents[station] = kept
		}
		return n
	},
	"connector_status": func(o tenantDataOrg, limit int) int64 {
		return purgeStationEntries(o, o.s.connectorStatuses, limit)
	},
	"charge_station_status": func(o tenantDataOrg, limit int) int64 {
		return purgeStationEntries(o, o.s.chargeStationStatuses, limit)
	},
	"charge_station_runtime": func(o tenantDataOrg, limit int) int64 {
		return purgeStationEntries(o, o.s.chargeStationRuntimeDetails, limit)
	},
	"charge_station_settings": func(o tenantDataOrg, limit int) int64 {
		return purgeStationEntries(o, o.s.chargeStationSettings, limit)
	},
	"charge_station_certificates": func(o tenantDataOrg, limit int) int64 {
		return purgeStationEntries(o, o.s.chargeStationInstallCertificates, limit)
	},
	"charge_station_triggers": func(o tenantDataOrg, limit int) int64 {
		return purgeStationEntries(o, o.s.chargeStationTriggerMessage, limit)
	},
	"charge_station_data_transfer": func(o tenantDataOrg, limit int) int64 {
		return purgeStationEntries(o, o.s.chargeStationDataTransfer, limit)
	},
	"charge_station_clear_cache": func(o tenantDataOrg, limit int) int64 {
		return purgeStationEntries(o, o.s.chargeStationClearCache, limit)
	},
	"charge_station_change_availability": func(o tenantDataOrg, limit int) int64 {
		return purgeStationEntries(o, o.s.chargeStationChangeAvailability, limit)
	},
	"charge_station_certificate_queries": func(o tenantDataOrg, limit int) int64 {
		return purgeStationEntries(o, o.s.chargeStationCertificateQuery, limit)
	},
	"charge_station_certificate_deletions": func(o tenantDataOrg, limit int) int64 {
		return purgeStationEntries(o, o.s.chargeStationCertificateDeletion, limit)
	},
	"remote_start_transaction_requests": func(o tenantDataOrg, limit int) int64 {
		return purgeStationEntries(o, o.s.remoteStartTransactionRequests, limit)
	},
	"remote_stop_transaction_requests": func(o tenantDataOrg, limit int) int64 {
		return purgeStationEntries(o, o.s.remoteStopTransactionRequests, limit)
	},
	"reset_request": func(o tenantDataOrg, limit int) int64 {
		return purgeStationEntries(o, o.s.resetRequests, limit)
	},
	"unlock_connector_request": func(o tenantDataOrg, limit int) int64 {
		return purgeStationEntries(o, o.s.unlockConnectorRequests, limit)
	},
	"diagnostics_request": func(o tenantDataOrg, limit int) int64 {
		return purgeStationEntries(o, o.s.diagnosticsRequests, limit)
	},
	"diagnostics_status": func(o tenantDataOrg, limit int) int64 {
		return purgeStationEntries(o, o.s.diagnosticsStatus, limit)
	},
	"log_request": func(o tenantDataOrg, limit int) int64 {
		return purgeStationEntries(o, o.s.logRequests, limit)
	},
	"log_status": func(o tenantDataOrg, limit int) int64 {
		return purgeStationEntries(o, o.s.logStatus, limit)
	},
	"firmware_update_request": func(o tenantDataOrg, limit int) int64 {
		return purgeStationEntries(o, o.s.firmwareUpdateRequests, limit)
	},
	"firmware_update_status": func(o tenantDataOrg, limit int) int64 {
		return purgeStationEntries(o, o.s.firmwareUpdateStatus, limit)
	},
	"publish_firmware_status": func(o tenantDataOrg, limit int) int64 {
		return purgeStationEntries(o, o.s.publishFirmwareStatus, limit)
	},
	"asset_connectors": func(o tenantDataOrg, limit int) int64 {
		return purgeEntries(o.s.assetConnectors, limit, func(_ string, c *store.AssetConnector) bool { return o.is(c.OrgId) }, nil)
	},
	// an EVSE that a connector of another org hangs below is left: the connector is not
	// deleted with it
	"asset_evses": func(o tenantDataOrg, limit int) int64 {
		return purgeEntries(o.s.assetEvses, limit, func(id string, e *store.AssetEvse) bool {
			if !o.is(e.OrgId) {
				return false
			}
			if limit < 0 {
				return true
			}
			for _, c := range o.s.assetConnectors {
				if key, _ := assetKey(c.EvseUid); key == id && !o.is(c.OrgId) {
					return false
				}
			}
			return true
		}, nil)
	},
	// the charge stations of the org: their record and what they connect with
	"charge_stations": func(o tenantDataOrg, limit int) int64 {
		return purgeEntries(o.s.chargeStationAuth, limit, func(stationKey string, _ *store.ChargeStationAuth) bool {
			return o.is(o.s.orgIdForStation(stationKey))
		}, func(stationKey string, _ *store.ChargeStationAuth) { delete(o.s.chargeStations, stationKey) })
	},
	// a location that a charge station of another org is at is left: the station does not
	// lose its location
	"asset_locations": func(o tenantDataOrg, limit int) int64 {
		return purgeEntries(o.s.assetLocations, limit, func(id string, l *store.AssetLocation) bool {
			if !o.is(l.OrgId) {
				return false
			}
			if limit < 0 {
				return true
			}
			for stationKey, cs := range o.s.chargeStations {
				if cs.LocationId == nil || o.is(o.s.orgIdForStation(stationKey)) {
					continue
				}
				if key, _ := assetKey(*cs.LocationId); key == id {
					return false
				}
			}
			return true
		}, nil)
	},
	"tokens": func(o tenantDataOrg, limit int) int64 {
		return purgeEntries(o.s.tokens, limit, func(_ string, e *tokenEntry) bool { return o.is(e.token.OrgId) }, nil)
	},
	// a group that a token of another org is in is left: the token does not lose its group
	"token_groups": func(o tenantDataOrg, limit int) int64 {
		return purgeEntries(o.s.tokenGroups, limit, func(id string, g *store.TokenGroup) bool {
			if !o.is(g.OrgId) {
				return false
			}
			if limit < 0 {
				return true
			}
			for _, e := range o.s.tokens {
				if e.token.TokenGroupId == nil || o.is(e.token.OrgId) {
					continue
				}
				if key, _ := assetKey(*e.token.TokenGroupId); key == id {
					return false
				}
			}
			return true
		}, nil)
	},
	"tariff_versions": func(o tenantDataOrg, limit int) int64 {
		return purgeEntries(o.s.tariffVersions, limit, func(id string, _ []*store.TariffVersion) bool {
			t := o.s.tariffs[id]
			return t != nil && o.is(t.OrgId)
		}, nil)
	},
	"tariffs": func(o tenantDataOrg, limit int) int64 {
		return purgeEntries(o.s.tariffs, limit, func(_ string, t *store.Tariff) bool { return o.is(t.OrgId) },
			func(id string, _ *store.Tariff) { delete(o.s.tariffVersions, id) })
	},
	// all entries of the org at once, as the statement of PostgreSQL does
	"ocpp_message_log": func(o tenantDataOrg, limit int) int64 {
		own := func(e *store.MessageLogEntry) bool { return o.is(e.OrgId) }
		if limit < 0 {
			var n int64
			for _, e := range o.s.messageLog.entries {
				if own(e) {
					n++
				}
			}
			return n
		}
		return int64(o.s.messageLog.remove(own))
	},
	// the events that were published; one that waits is published and goes with the
	// retention of the outbox
	"outbox_events": func(o tenantDataOrg, limit int) int64 {
		var n int64
		kept := o.s.outbox[:0:0]
		for _, ev := range o.s.outbox {
			if ev.PublishedAt != nil && o.is(ev.OrgId) && (limit < 0 || n < int64(limit)) {
				n++
				if limit >= 0 {
					continue
				}
			}
			kept = append(kept, ev)
		}
		if limit >= 0 {
			o.s.outbox = kept
		}
		return n
	},
	// the export jobs; the archive jobs and the purge jobs stay
	"tenant_data_jobs": func(o tenantDataOrg, limit int) int64 {
		return purgeEntries(o.s.tenantDataJobs, limit, func(_ string, j *store.TenantDataJob) bool {
			return o.is(j.OrgId) && j.Kind == store.TenantDataJobExport
		}, nil)
	},
}

// purgingOrg returns the org of a tenant that is purging. The caller holds the lock.
func (s *Store) purgingOrg(orgId, what string) (tenantDataOrg, error) {
	org, err := canonicalOrgId(orgId)
	if err != nil {
		return tenantDataOrg{}, fmt.Errorf("%s: %w", what, err)
	}
	tenant := s.tenants[org]
	if tenant == nil {
		return tenantDataOrg{}, fmt.Errorf("%s: tenant %s: %w", what, orgId, store.ErrNotFound)
	}
	if tenant.Status != store.TenantStatusPurging {
		return tenantDataOrg{}, fmt.Errorf("%s: tenant %s is %s: %w", what, orgId, tenant.Status, store.ErrInvalidState)
	}
	return tenantDataOrg{s: s, org: org}, nil
}

func (s *Store) PurgeTenantTable(_ context.Context, orgId, table string, limit int) (int64, error) {
	if err := store.CheckTenantPurgeTables(store.TenantDatasets, store.TenantDataExcludedTables); err != nil {
		return 0, err
	}
	if _, found := store.FindTenantPurgeTable(table); !found {
		return 0, fmt.Errorf("purge table %q: not a table of the purge", table)
	}
	if limit < 1 || limit > store.TenantPurgeBatchSize {
		return 0, fmt.Errorf("purge table %s: a batch has between 1 and %d rows, not %d", table, store.TenantPurgeBatchSize, limit)
	}
	purge := tenantPurgers[table]
	if purge == nil {
		return 0, fmt.Errorf("purge table %s: the in-memory store has no rows for it", table)
	}

	s.Lock()
	defer s.Unlock()
	org, err := s.purgingOrg(orgId, "purge table "+table)
	if err != nil {
		return 0, err
	}
	return purge(org, limit), nil
}

func (s *Store) PurgeTenantDataset(ctx context.Context, orgId string, dataset store.TenantDataset, limit int) (int64, error) {
	spec, found := store.FindTenantDataset(dataset)
	if !found {
		return 0, fmt.Errorf("unknown tenant dataset %q", dataset)
	}
	if _, found := store.FindTenantPurgeTable(spec.Table); !found {
		return 0, fmt.Errorf("purge dataset %s: the table %s is not deleted from in this way", dataset, spec.Table)
	}
	return s.PurgeTenantTable(ctx, orgId, spec.Table, limit)
}

func (s *Store) CountTenantRows(_ context.Context, orgId string) (map[string]int64, error) {
	if err := store.CheckTenantPurgeTables(store.TenantDatasets, store.TenantDataExcludedTables); err != nil {
		return nil, err
	}
	org, err := canonicalOrgId(orgId)
	if err != nil {
		return nil, fmt.Errorf("count the rows of tenant: %w", err)
	}

	s.Lock()
	defer s.Unlock()
	o := tenantDataOrg{s: s, org: org}
	counts := map[string]int64{}
	for _, t := range store.TenantPurgeTables() {
		count := tenantPurgers[t.Table]
		if count == nil {
			return nil, fmt.Errorf("count the rows of tenant %s: the in-memory store has no rows for %s", orgId, t.Table)
		}
		counts[t.Table] = count(o, -1)
	}
	counts["cdrs"] = o.cdrs()
	return counts, nil
}

// cdrs returns how many CDRs the org has.
func (o tenantDataOrg) cdrs() int64 {
	var n int64
	for _, c := range o.s.cdrs {
		if o.is(c.OrgId) {
			n++
		}
	}
	return n
}

// transactionActivity returns the newest time that this store has for a transaction: its
// start and the times of its meter values, which are the times of the charge station. It
// keeps no time of the last change of a transaction. False: it has no time at all.
func (o tenantDataOrg) transactionActivity(t *store.Transaction) (time.Time, bool) {
	var newest time.Time
	found := false
	see := func(at time.Time) {
		if !found || at.After(newest) {
			newest, found = at, true
		}
	}
	if t.StartedAt != nil {
		see(*t.StartedAt)
	}
	timestamp := func(mv store.MeterValue) {
		if at, err := time.Parse(time.RFC3339, mv.Timestamp); err == nil {
			see(at)
		}
	}
	for _, mv := range t.MeterValues {
		timestamp(mv)
	}
	for _, values := range o.s.meterValues {
		for _, mv := range values {
			if mv.ChargeStationId == t.ChargeStationId && mv.TransactionId == t.TransactionId {
				timestamp(mv.MeterValue)
			}
		}
	}
	return newest, found
}

func (s *Store) TenantPurgeChecks(_ context.Context, orgId string, activeSince time.Time) (*store.TenantPurgeChecks, error) {
	org, err := canonicalOrgId(orgId)
	if err != nil {
		return nil, fmt.Errorf("checks of the purge of tenant: %w", err)
	}

	s.Lock()
	defer s.Unlock()
	o := tenantDataOrg{s: s, org: org}
	checks := &store.TenantPurgeChecks{Cdrs: o.cdrs()}

	withCdr := map[string]bool{}
	for _, c := range s.cdrs {
		withCdr[cdrTransactionKey(c.StationKey, c.TransactionId)] = true
	}
	for _, t := range s.transactions {
		if !o.transactionOwned(t) {
			continue
		}
		if t.StoppedAt != nil {
			if !t.NoCdr && !withCdr[cdrTransactionKey(t.ChargeStationId, t.TransactionId)] {
				checks.CdrsPending++
			}
			continue
		}
		// a transaction without any time counts as active: nothing says that it is not
		if at, known := o.transactionActivity(t); !known || at.After(activeSince) {
			checks.SessionsActive++
		}
	}

	for _, f := range s.files {
		if o.is(f.OrgId) && f.Status != store.FileStatusDeleted {
			checks.Files++
		}
	}

	// the rows of other orgs that refer to a row of the org
	sameId := func(a *string, id string) bool {
		if a == nil {
			return false
		}
		key, ok := assetKey(*a)
		return ok && key == id
	}
	ownTariff := func(ref *string) bool {
		if ref == nil {
			return false
		}
		key, _ := assetKey(*ref)
		t := s.tariffs[key]
		return t != nil && o.is(t.OrgId)
	}
	for _, e := range s.assetEvses {
		if o.is(e.OrgId) {
			continue
		}
		locationKey, _ := assetKey(e.LocationId)
		location := s.assetLocations[locationKey]
		if (location != nil && o.is(location.OrgId)) || (s.chargeStationAuth[e.StationKey] != nil && o.is(s.orgIdForStation(e.StationKey))) {
			checks.ForeignReferences++
		}
	}
	for _, c := range s.assetConnectors {
		if o.is(c.OrgId) {
			continue
		}
		evseKey, _ := assetKey(c.EvseUid)
		evse := s.assetEvses[evseKey]
		if (evse != nil && o.is(evse.OrgId)) || ownTariff(c.TariffRef) || ownTariff(c.AdhocTariffRef) {
			checks.ForeignReferences++
		}
	}
	for stationKey, cs := range s.chargeStations {
		if o.is(s.orgIdForStation(stationKey)) || cs.LocationId == nil {
			continue
		}
		for id, l := range s.assetLocations {
			if o.is(l.OrgId) && sameId(cs.LocationId, id) {
				checks.ForeignReferences++
			}
		}
	}
	for _, l := range s.assetLocations {
		if !o.is(l.OrgId) && ownTariff(l.DefaultTariffRef) {
			checks.ForeignReferences++
		}
	}
	for _, g := range s.tokenGroups {
		if !o.is(g.OrgId) && ownTariff(g.OverrideTariffRef) {
			checks.ForeignReferences++
		}
	}
	for _, e := range s.tokens {
		if o.is(e.token.OrgId) || e.token.TokenGroupId == nil {
			continue
		}
		key, _ := assetKey(*e.token.TokenGroupId)
		if g := s.tokenGroups[key]; g != nil && o.is(g.OrgId) {
			checks.ForeignReferences++
		}
	}
	for _, c := range s.cdrs {
		if o.is(c.OrgId) || c.CreditReferenceId == nil {
			continue
		}
		if credited := s.cdrs[*c.CreditReferenceId]; credited != nil && o.is(credited.OrgId) {
			checks.ForeignReferences++
		}
	}
	return checks, nil
}

// tenantPurgeProgress returns what the purge jobs of the org have recorded. The caller
// holds the lock.
func (s *Store) tenantPurgeProgress(org string) (store.TenantPurgeProgress, bool) {
	var latest *store.TenantDataJob
	var recorded store.TenantPurgeProgress
	for _, job := range s.tenantDataJobs {
		if job.OrgId != org || job.Kind != store.TenantDataJobPurge {
			continue
		}
		progress, ok := store.TenantPurgeProgressOf(job)
		if ok && (latest == nil || compareTenantDataJobsOldestFirst(job, latest) > 0) {
			latest, recorded = job, progress
		}
	}
	return recorded, latest != nil
}

func (s *Store) TenantPurgeProgress(_ context.Context, orgId string) (store.TenantPurgeProgress, bool, error) {
	org, err := canonicalOrgId(orgId)
	if err != nil {
		return store.TenantPurgeProgress{}, false, fmt.Errorf("progress of the purge of tenant: %w", err)
	}
	s.Lock()
	defer s.Unlock()
	progress, recorded := s.tenantPurgeProgress(org)
	return progress, recorded, nil
}

func (s *Store) DeleteTenantCdrs(_ context.Context, job *store.TenantDataJob, archiveJobId string, want int64, now time.Time) (int64, error) {
	if job == nil || job.Kind != store.TenantDataJobPurge {
		return 0, fmt.Errorf("delete the CDRs of a tenant: not a purge job: %w", store.ErrInvalidState)
	}
	what := "delete the CDRs of tenant " + job.OrgId
	if want < 0 {
		return 0, fmt.Errorf("%s: a negative number of CDRs", what)
	}
	if tenantDataJobKey(archiveJobId) == "" {
		return 0, fmt.Errorf("%s: archive job %q is not an id", what, archiveJobId)
	}

	s.Lock()
	defer s.Unlock()
	o, err := s.purgingOrg(job.OrgId, what)
	if err != nil {
		return 0, err
	}
	stored := s.tenantDataJobs[tenantDataJobKey(job.Id)]
	if stored == nil {
		return 0, fmt.Errorf("%s: job %s: %w", what, job.Id, store.ErrNotFound)
	}
	if stored.OrgId != o.org || stored.Kind != store.TenantDataJobPurge || stored.Status != store.TenantDataJobRunning || stored.Attempts != job.Attempts {
		return 0, fmt.Errorf("%s: job %s is not a running purge job of the tenant in this attempt: %w", what, job.Id, store.ErrInvalidState)
	}
	if have := o.cdrs(); have != want {
		return 0, fmt.Errorf("%s: it has %d CDRs and its legal archive %d: %w", what, have, want, store.ErrTenantCdrsDiffer)
	}

	named := map[string]bool{}
	for _, c := range s.cdrs {
		if o.is(c.OrgId) {
			named[cdrTransactionKey(c.StationKey, c.TransactionId)] = true
		}
	}
	// the sessions without an org of their own that the CDRs name
	ofNoOrg := func(orgId string) bool { return orgId == "" || stationOrgId(orgId) == store.LegacyOrgId }
	var legacy []string
	for key, t := range s.transactions {
		if ofNoOrg(t.OrgId) && named[cdrTransactionKey(t.ChargeStationId, t.TransactionId)] {
			legacy = append(legacy, key)
		}
	}

	at := store.TenantDataTimestamp(now)
	params, err := store.WithTenantPurgeProgress(stored.Params, store.TenantPurgeProgress{
		CdrsDeleted:    true,
		ArchiveJobId:   tenantDataJobKey(archiveJobId),
		Cdrs:           want,
		LegacySessions: int64(len(legacy)),
		At:             &at,
	})
	if err != nil {
		return 0, fmt.Errorf("%s: %w", what, err)
	}

	// nothing fails from here on: all of it happens, as in the transaction of PostgreSQL
	for id, c := range s.cdrs {
		if o.is(c.OrgId) {
			delete(s.cdrs, id)
		}
	}
	for _, key := range legacy {
		delete(s.transactions, key)
	}
	for key, values := range s.meterValues {
		kept := slices.DeleteFunc(slices.Clone(values), func(mv storedMeterValue) bool {
			return ofNoOrg(mv.orgId) && mv.TransactionId != "" && named[cdrTransactionKey(mv.ChargeStationId, mv.TransactionId)]
		})
		if len(kept) == 0 {
			delete(s.meterValues, key)
		} else {
			s.meterValues[key] = kept
		}
	}
	stored.Params = params
	return want, nil
}
