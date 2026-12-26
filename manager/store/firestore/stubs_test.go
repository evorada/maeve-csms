// SPDX-License-Identifier: Apache-2.0

package firestore

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/thoughtworks/maeve-csms/manager/store"
)

// The Firestore backend does not implement every store method. The methods that it does
// not implement return an error that wraps store.ErrNotImplemented, so that callers can
// detect it with errors.Is. The stubs never touch the Firestore client, so a zero Store
// is enough to call them.
func TestStubsReturnErrNotImplemented(t *testing.T) {
	ctx := context.Background()
	s := &Store{}

	stubs := map[string]func() error{
		"SetChargeStationDataTransfer": func() error {
			return s.SetChargeStationDataTransfer(ctx, "cs001", &store.ChargeStationDataTransfer{})
		},
		"LookupChargeStationDataTransfer": func() error {
			_, err := s.LookupChargeStationDataTransfer(ctx, "cs001")
			return err
		},
		"ListChargeStationDataTransfers": func() error {
			_, err := s.ListChargeStationDataTransfers(ctx, 10, "")
			return err
		},
		"DeleteChargeStationDataTransfer": func() error {
			return s.DeleteChargeStationDataTransfer(ctx, "cs001")
		},
		"SetChargeStationClearCache": func() error {
			return s.SetChargeStationClearCache(ctx, "cs001", &store.ChargeStationClearCache{})
		},
		"LookupChargeStationClearCache": func() error {
			_, err := s.LookupChargeStationClearCache(ctx, "cs001")
			return err
		},
		"ListChargeStationClearCaches": func() error {
			_, err := s.ListChargeStationClearCaches(ctx, 10, "")
			return err
		},
		"DeleteChargeStationClearCache": func() error {
			return s.DeleteChargeStationClearCache(ctx, "cs001")
		},
		"SetChargeStationChangeAvailability": func() error {
			return s.SetChargeStationChangeAvailability(ctx, "cs001", &store.ChargeStationChangeAvailability{})
		},
		"LookupChargeStationChangeAvailability": func() error {
			_, err := s.LookupChargeStationChangeAvailability(ctx, "cs001")
			return err
		},
		"ListChargeStationChangeAvailabilities": func() error {
			_, err := s.ListChargeStationChangeAvailabilities(ctx, 10, "")
			return err
		},
		"DeleteChargeStationChangeAvailability": func() error {
			return s.DeleteChargeStationChangeAvailability(ctx, "cs001")
		},
		"QueryMeterValues": func() error {
			_, err := s.QueryMeterValues(ctx, store.MeterValuesFilter{})
			return err
		},
		"UpdateTransactionDetails": func() error {
			return s.UpdateTransactionDetails(ctx, "cs001", "tx001", &store.TransactionDetails{})
		},
		"FindActiveTransactionForEvse": func() error {
			_, err := s.FindActiveTransactionForEvse(ctx, "cs001", 1)
			return err
		},
		"NextOcpp16TransactionId": func() error {
			_, err := s.NextOcpp16TransactionId(ctx)
			return err
		},
		"PutTenant": func() error {
			return s.PutTenant(ctx, &store.Tenant{})
		},
		"GetTenant": func() error {
			_, err := s.GetTenant(ctx, store.LegacyOrgId)
			return err
		},
		"GetTenantByHost": func() error {
			_, err := s.GetTenantByHost(ctx, "chargeco.ocpp.example.com")
			return err
		},
		"GetTenantByOrgKey": func() error {
			_, err := s.GetTenantByOrgKey(ctx, "chrg01")
			return err
		},
		"ListTenants": func() error {
			_, err := s.ListTenants(ctx, "", 10)
			return err
		},
		"ListSubtreeOrgIds": func() error {
			_, err := s.ListSubtreeOrgIds(ctx, store.LegacyOrgId)
			return err
		},
		"SetTenantStatus": func() error {
			_, err := s.SetTenantStatus(ctx, store.LegacyOrgId, store.TenantStatusSuspended)
			return err
		},
		"CountConnectorsForOrgs": func() error {
			_, err := s.CountConnectorsForOrgs(ctx, []string{store.LegacyOrgId})
			return err
		},
		"AppendOutboxEvents": func() error {
			return s.AppendOutboxEvents(ctx, &store.OutboxEvent{})
		},
		"RelayOutboxEvents": func() error {
			_, err := s.RelayOutboxEvents(ctx, 10, func(context.Context, []*store.OutboxEvent) (int, error) {
				panic("publish must not be called")
			})
			return err
		},
		"ListOutboxEvents": func() error {
			_, err := s.ListOutboxEvents(ctx, store.OutboxEventFilter{})
			return err
		},
		"PurgePublishedOutboxEvents": func() error {
			_, err := s.PurgePublishedOutboxEvents(ctx, time.Now())
			return err
		},
		"RecordStationConnected": func() error {
			_, err := s.RecordStationConnected(ctx, "cs001", "conn-a", time.Now())
			return err
		},
		"RecordStationDisconnected": func() error {
			_, err := s.RecordStationDisconnected(ctx, "cs001", "conn-a", time.Now())
			return err
		},
		"TouchStationLastSeen": func() error {
			return s.TouchStationLastSeen(ctx, "cs001", time.Now())
		},
		"DisconnectStaleStations": func() error {
			_, err := s.DisconnectStaleStations(ctx, time.Now(), time.Now())
			return err
		},
		"CreateCommand": func() error {
			return s.CreateCommand(ctx, &store.Command{})
		},
		"GetCommand": func() error {
			_, err := s.GetCommand(ctx, "01936b2e-0000-7000-8000-000000000001")
			return err
		},
		"ListCommands": func() error {
			_, _, err := s.ListCommands(ctx, store.CommandFilter{})
			return err
		},
		"ClaimNextCommand": func() error {
			_, err := s.ClaimNextCommand(ctx, "cs001", time.Now())
			return err
		},
		"TransitionCommand": func() error {
			_, err := s.TransitionCommand(ctx, "01936b2e-0000-7000-8000-000000000001",
				[]store.CommandStatus{store.CommandStatusSent}, store.CommandUpdate{Status: store.CommandStatusAccepted})
			return err
		},
		"SetCommandProgress": func() error {
			_, err := s.SetCommandProgress(ctx, "01936b2e-0000-7000-8000-000000000001", []byte(`{}`), time.Now(), nil)
			return err
		},
		"RedactCommandPayload": func() error {
			return s.RedactCommandPayload(ctx, "01936b2e-0000-7000-8000-000000000001", []byte(`{}`))
		},
		"ListQueuedStationKeys": func() error {
			_, err := s.ListQueuedStationKeys(ctx, time.Now(), "", 10)
			return err
		},
		"ListExpiredQueuedCommands": func() error {
			_, err := s.ListExpiredQueuedCommands(ctx, time.Now(), 10)
			return err
		},
		"ListOverdueSentCommands": func() error {
			_, err := s.ListOverdueSentCommands(ctx, time.Now(), 10)
			return err
		},
		"DeleteCompletedCommandsBefore": func() error {
			_, err := s.DeleteCompletedCommandsBefore(ctx, time.Now(), 10)
			return err
		},
		"CreateAssetLocation": func() error {
			return s.CreateAssetLocation(ctx, &store.AssetLocation{})
		},
		"UpdateAssetLocation": func() error {
			return s.UpdateAssetLocation(ctx, &store.AssetLocation{})
		},
		"LookupAssetLocation": func() error {
			_, err := s.LookupAssetLocation(ctx, "loc001")
			return err
		},
		"LookupAssetLocationByOcpiId": func() error {
			_, err := s.LookupAssetLocationByOcpiId(ctx, "party001", "loc001")
			return err
		},
		"ListAssetLocations": func() error {
			_, _, err := s.ListAssetLocations(ctx, store.AssetLocationFilter{})
			return err
		},
		"DeleteAssetLocation": func() error {
			return s.DeleteAssetLocation(ctx, "loc001")
		},
		"CreateAssetEvse": func() error {
			return s.CreateAssetEvse(ctx, &store.AssetEvse{})
		},
		"UpdateAssetEvse": func() error {
			return s.UpdateAssetEvse(ctx, &store.AssetEvse{})
		},
		"LookupAssetEvse": func() error {
			_, err := s.LookupAssetEvse(ctx, "evse001")
			return err
		},
		"LookupAssetEvseByOcpp": func() error {
			_, err := s.LookupAssetEvseByOcpp(ctx, "cs001", 1)
			return err
		},
		"ListAssetEvsesForLocation": func() error {
			_, err := s.ListAssetEvsesForLocation(ctx, "loc001")
			return err
		},
		"ListAssetEvsesForStation": func() error {
			_, err := s.ListAssetEvsesForStation(ctx, "cs001")
			return err
		},
		"DeleteAssetEvse": func() error {
			return s.DeleteAssetEvse(ctx, "evse001")
		},
		"CreateAssetConnector": func() error {
			return s.CreateAssetConnector(ctx, &store.AssetConnector{})
		},
		"UpdateAssetConnector": func() error {
			return s.UpdateAssetConnector(ctx, &store.AssetConnector{})
		},
		"LookupAssetConnector": func() error {
			_, err := s.LookupAssetConnector(ctx, "connector001")
			return err
		},
		"LookupAssetConnectorByOcpp": func() error {
			_, err := s.LookupAssetConnectorByOcpp(ctx, "cs001", 1, 1)
			return err
		},
		"DeleteAssetConnector": func() error {
			return s.DeleteAssetConnector(ctx, "connector001")
		},
		"MoveChargeStationToLocation": func() error {
			return s.MoveChargeStationToLocation(ctx, "cs001", "location001")
		},
		"DecommissionChargeStation": func() error {
			return s.DecommissionChargeStation(ctx, "cs001", nil)
		},
		"TransferChargeStation": func() error {
			_, err := s.TransferChargeStation(ctx, store.TransferParams{StationKey: "cs001"})
			return err
		},
		"DeleteToken": func() error {
			return s.DeleteToken(ctx, "org001", "token001")
		},
		"LookupChargeStation": func() error {
			_, err := s.LookupChargeStation(ctx, "cs001")
			return err
		},
		"UpdateChargeStation": func() error {
			return s.UpdateChargeStation(ctx, &store.ChargeStation{StationKey: "cs001"})
		},
		"SetChargeStationState": func() error {
			return s.SetChargeStationState(ctx, "cs001", store.StationStateDecommissioned, nil)
		},
		"ListChargeStations": func() error {
			_, _, err := s.ListChargeStations(ctx, store.ChargeStationFilter{})
			return err
		},
		"CountChargeStations": func() error {
			_, err := s.CountChargeStations(ctx, "org001")
			return err
		},
		"RecordOnboardingConnection": func() error {
			_, err := s.RecordOnboardingConnection(ctx, "cs001", "org001", "ws", "open", 50, time.Now())
			return err
		},
		"RecordOnboardingBoot": func() error {
			_, _, err := s.RecordOnboardingBoot(ctx, "cs001", time.Now())
			return err
		},
		"SetOnboarding": func() error {
			return s.SetOnboarding(ctx, "cs001", &store.StationOnboarding{}, nil)
		},
		"CompleteApproval": func() error {
			return s.CompleteApproval(ctx, "cs001", &store.PendingApproval{}, &store.ChargeStationAuth{}, false)
		},
		"RejectChargeStation": func() error {
			return s.RejectChargeStation(ctx, "cs001", "")
		},
		"ListInventory": func() error {
			_, _, err := s.ListInventory(ctx, "org001", store.InventoryStation, false, store.PageRequest{})
			return err
		},
		"CountInventory": func() error {
			_, err := s.CountInventory(ctx, "org001", store.InventoryStation, false)
			return err
		},
		"CreateTariff": func() error {
			return s.CreateTariff(ctx, &store.Tariff{}, &store.TariffVersion{})
		},
		"AddTariffVersion": func() error {
			return s.AddTariffVersion(ctx, "tariff001", 1, &store.TariffVersion{})
		},
		"RenameTariff": func() error {
			return s.RenameTariff(ctx, "tariff001", "name")
		},
		"LookupTariff": func() error {
			_, err := s.LookupTariff(ctx, "tariff001")
			return err
		},
		"LookupTariffByOcpiId": func() error {
			_, err := s.LookupTariffByOcpiId(ctx, "party001", "tariff001")
			return err
		},
		"LookupTariffVersion": func() error {
			_, err := s.LookupTariffVersion(ctx, "tariff001", 1)
			return err
		},
		"ListTariffs": func() error {
			_, _, err := s.ListTariffs(ctx, store.TariffFilter{})
			return err
		},
		"ListTariffVersions": func() error {
			_, err := s.ListTariffVersions(ctx, "tariff001")
			return err
		},
		"DeleteTariff": func() error {
			return s.DeleteTariff(ctx, "tariff001")
		},
		"CreateTokenGroup": func() error {
			return s.CreateTokenGroup(ctx, &store.TokenGroup{})
		},
		"UpdateTokenGroup": func() error {
			return s.UpdateTokenGroup(ctx, &store.TokenGroup{})
		},
		"LookupTokenGroup": func() error {
			_, err := s.LookupTokenGroup(ctx, "group001")
			return err
		},
		"ListTokenGroups": func() error {
			_, _, err := s.ListTokenGroups(ctx, []string{"org001"}, store.PageRequest{})
			return err
		},
		"DeleteTokenGroup": func() error {
			return s.DeleteTokenGroup(ctx, "group001")
		},
		"SetTokenGroup": func() error {
			return s.SetTokenGroup(ctx, "org001", "token001", nil)
		},
		"ListTokenGroupMembers": func() error {
			_, _, err := s.ListTokenGroupMembers(ctx, "group001", store.PageRequest{})
			return err
		},
		"FindTokenGroupForUid": func() error {
			_, err := s.FindTokenGroupForUid(ctx, "org001", "token001")
			return err
		},
		"SetTransactionTariff": func() error {
			return s.SetTransactionTariff(ctx, "cs001", "tx001", nil, nil, "none")
		},
		"SetTransactionAnalysis": func() error {
			return s.SetTransactionAnalysis(ctx, "cs001", "tx001", store.TransactionAnalysis{AnalysedAt: time.Now()})
		},
		"SetTransactionCost": func() error {
			return s.SetTransactionCost(ctx, "cs001", "tx001", store.TransactionCost{Currency: "EUR", RatedAt: time.Now()})
		},
		"CreateCdr": func() error {
			return s.CreateCdr(ctx, &store.Cdr{})
		},
		"LookupCdr": func() error {
			_, err := s.LookupCdr(ctx, "cdr001")
			return err
		},
		"LookupCdrByOcpiId": func() error {
			_, err := s.LookupCdrByOcpiId(ctx, "cdr001")
			return err
		},
		"ListCdrs": func() error {
			_, _, err := s.ListCdrs(ctx, store.CdrFilter{OrgIds: []string{"org001"}})
			return err
		},
		"ListCdrsForTransaction": func() error {
			_, err := s.ListCdrsForTransaction(ctx, "cs001", "tx001")
			return err
		},
		"CreateCdrCorrection": func() error {
			return s.CreateCdrCorrection(ctx, &store.Cdr{}, nil)
		},
		"ListEndedTransactionsWithoutCdr": func() error {
			_, err := s.ListEndedTransactionsWithoutCdr(ctx, time.Now(), 0, 10)
			return err
		},
		"SummarizeCdrs": func() error {
			_, err := s.SummarizeCdrs(ctx, store.CdrFilter{OrgIds: []string{"org001"}})
			return err
		},
		"QueryTransactions": func() error {
			_, _, err := s.QueryTransactions(ctx, store.TransactionQuery{OrgIds: []string{"org001"}})
			return err
		},
		"ListOpenTransactions": func() error {
			_, err := s.ListOpenTransactions(ctx, "", "", 10)
			return err
		},
		"AdvanceTransactionSeqNo": func() error {
			_, err := s.AdvanceTransactionSeqNo(ctx, "cs001", "tx001", 1)
			return err
		},
		"CreateSessionRule": func() error {
			return s.CreateSessionRule(ctx, &store.SessionRule{})
		},
		"UpdateSessionRule": func() error {
			return s.UpdateSessionRule(ctx, &store.SessionRule{})
		},
		"LookupSessionRule": func() error {
			_, err := s.LookupSessionRule(ctx, "rule001")
			return err
		},
		"ListSessionRules": func() error {
			_, _, err := s.ListSessionRules(ctx, []string{"org001"}, store.SessionRuleFilter{})
			return err
		},
		"DeleteSessionRule": func() error {
			return s.DeleteSessionRule(ctx, "rule001")
		},
		"ApplicableSessionRules": func() error {
			_, err := s.ApplicableSessionRules(ctx, "org001", store.SessionRuleKindEnergyLimit, store.SessionRuleRefs{TokenUid: "token001"})
			return err
		},
		"TokenEnergyUsage": func() error {
			_, err := s.TokenEnergyUsage(ctx, "org001", "token001", time.Now().Add(-time.Hour), time.Now())
			return err
		},
		"TokenGroupEnergyUsage": func() error {
			_, err := s.TokenGroupEnergyUsage(ctx, "org001", "group001", time.Now().Add(-time.Hour), time.Now())
			return err
		},
		"RecordSessionRuleEvent": func() error {
			_, err := s.RecordSessionRuleEvent(ctx, &store.SessionRuleEvent{}, nil)
			return err
		},
		"SetSessionRuleEventCommand": func() error {
			return s.SetSessionRuleEventCommand(ctx, "0193b2c4-0000-7000-8000-000000000001", "0193b2c4-0000-7000-8000-000000000002")
		},
		"ListSessionRuleEvents": func() error {
			_, _, err := s.ListSessionRuleEvents(ctx, []string{"org001"}, store.SessionRuleEventFilter{})
			return err
		},
		"CreateFile": func() error {
			return s.CreateFile(ctx, &store.FileRecord{})
		},
		"GetFile": func() error {
			_, err := s.GetFile(ctx, "0193b2c4-0000-7000-8000-000000000001")
			return err
		},
		"UpdateFile": func() error {
			return s.UpdateFile(ctx, &store.FileRecord{})
		},
		"ListFiles": func() error {
			_, _, err := s.ListFiles(ctx, store.FileFilter{OrgIds: []string{"org001"}})
			return err
		},
		"ListExpiredFiles": func() error {
			_, err := s.ListExpiredFiles(ctx, time.Now(), 10)
			return err
		},
		"CreateFileCredential": func() error {
			return s.CreateFileCredential(ctx, &store.FileCredential{})
		},
		"GetFileCredentialByUsername": func() error {
			_, err := s.GetFileCredentialByUsername(ctx, "u00000000001")
			return err
		},
		"MarkFileCredentialUsed": func() error {
			return s.MarkFileCredentialUsed(ctx, "0193b2c4-0000-7000-8000-000000000001", time.Now())
		},
		"RevokeFileCredentials": func() error {
			_, err := s.RevokeFileCredentials(ctx, "0193b2c4-0000-7000-8000-000000000001", store.FileCredentialUpload, nil)
			return err
		},
		"DeleteExpiredFileCredentials": func() error {
			_, err := s.DeleteExpiredFileCredentials(ctx, time.Now(), 10)
			return err
		},
		"CreateTenantDataJob": func() error {
			_, _, err := s.CreateTenantDataJob(ctx, &store.TenantDataJob{})
			return err
		},
		"GetTenantDataJob": func() error {
			_, err := s.GetTenantDataJob(ctx, "0193b2c4-0000-7000-8000-000000000001", "0193b2c4-0000-7000-8000-000000000002")
			return err
		},
		"LatestTenantDataJob": func() error {
			_, err := s.LatestTenantDataJob(ctx, "0193b2c4-0000-7000-8000-000000000001", store.TenantDataJobExport, nil)
			return err
		},
		"ClaimTenantDataJob": func() error {
			_, err := s.ClaimTenantDataJob(ctx, store.TenantDataJobKinds(), time.Now(), time.Minute, 3)
			return err
		},
		"HeartbeatTenantDataJob": func() error {
			return s.HeartbeatTenantDataJob(ctx, "0193b2c4-0000-7000-8000-000000000002", 1, time.Now())
		},
		"FinishTenantDataJob": func() error {
			return s.FinishTenantDataJob(ctx, &store.TenantDataJob{})
		},
		"FailStaleTenantDataJobs": func() error {
			_, err := s.FailStaleTenantDataJobs(ctx, store.TenantDataJobKinds(), time.Now(), time.Minute, 3, "gone")
			return err
		},
		"ExportTenantDataset": func() error {
			_, err := s.ExportTenantDataset(ctx, "0193b2c4-0000-7000-8000-000000000001", "tenant", func(json.RawMessage) error { return nil })
			return err
		},
		"ReadTenantArchive": func() error {
			return s.ReadTenantArchive(ctx, "0193b2c4-0000-7000-8000-000000000001", func(store.TenantArchiveSnapshot) error { return nil })
		},
		"DeleteSessionRuleEventsBefore": func() error {
			_, err := s.DeleteSessionRuleEventsBefore(ctx, time.Now(), 10)
			return err
		},
		"AppendMessageLog": func() error {
			return s.AppendMessageLog(ctx, []*store.MessageLogEntry{{}})
		},
		"QueryMessageLog": func() error {
			_, err := s.QueryMessageLog(ctx, store.MessageLogQuery{OrgId: "org001", StationKey: "cs001", Limit: 10})
			return err
		},
		"GetMessageExchange": func() error {
			_, err := s.GetMessageExchange(ctx, "org001", "cs001", "msg001", time.Now(), time.Minute)
			return err
		},
		"EnsureMessageLogPartitions": func() error {
			return s.EnsureMessageLogPartitions(ctx, time.Now(), 3)
		},
		"PruneMessageLog": func() error {
			_, err := s.PruneMessageLog(ctx, time.Now())
			return err
		},
		"DeleteMessageLogForOrg": func() error {
			_, err := s.DeleteMessageLogForOrg(ctx, "org001")
			return err
		},
		"AppendStatusHistory": func() error {
			return s.AppendStatusHistory(ctx, &store.StatusHistoryEntry{})
		},
		"ListStatusHistory": func() error {
			_, err := s.ListStatusHistory(ctx, store.StatusHistoryQuery{OrgId: "org001", StationKey: "cs001", Limit: 10})
			return err
		},
		"LastStatusBefore": func() error {
			_, err := s.LastStatusBefore(ctx, "org001", "cs001", store.StatusHistoryKindConnector, 0, 1, time.Now())
			return err
		},
		"ListStatusHistoryRange": func() error {
			_, err := s.ListStatusHistoryRange(ctx, "org001", "cs001", store.StatusHistoryKindConnector, 0, 1, time.Now().Add(-time.Hour), time.Now())
			return err
		},
		"PruneStatusHistory": func() error {
			_, err := s.PruneStatusHistory(ctx, time.Now())
			return err
		},
		"DeleteStatusHistoryForOrg": func() error {
			_, err := s.DeleteStatusHistoryForOrg(ctx, "org001")
			return err
		},
		"TouchConnectorPresence": func() error {
			return s.TouchConnectorPresence(ctx, "org001", "cs001", []store.ConnectorRef{{EvseId: 1, ConnectorId: 1, SubjectKey: "cs001#1"}}, time.Now())
		},
		"ListConnectorPresence": func() error {
			_, err := s.ListConnectorPresence(ctx, "org001", time.Now())
			return err
		},
		"PruneConnectorPresence": func() error {
			_, err := s.PruneConnectorPresence(ctx, time.Now())
			return err
		},
		"DeleteConnectorPresenceForOrg": func() error {
			_, err := s.DeleteConnectorPresenceForOrg(ctx, "org001")
			return err
		},
		"UpsertDeviceModelVariables": func() error {
			return s.UpsertDeviceModelVariables(ctx, "org001", "cs001", nil)
		},
		"ListDeviceModelVariables": func() error {
			_, _, err := s.ListDeviceModelVariables(ctx, "cs001", store.DeviceModelFilter{})
			return err
		},
		"GetDeviceModelVariable": func() error {
			_, err := s.GetDeviceModelVariable(ctx, "cs001", store.DeviceModelKey{})
			return err
		},
		"DeleteDeviceModelVariablesNotInReport": func() error {
			_, err := s.DeleteDeviceModelVariablesNotInReport(ctx, "cs001", 1)
			return err
		},
		"PutDeviceModelReportRequest": func() error {
			return s.PutDeviceModelReportRequest(ctx, &store.DeviceModelReportRequest{})
		},
		"GetDeviceModelReportRequest": func() error {
			_, err := s.GetDeviceModelReportRequest(ctx, "cs001", 1)
			return err
		},
		"FindOpenDeviceModelReportRequest": func() error {
			_, err := s.FindOpenDeviceModelReportRequest(ctx, "cs001", time.Now())
			return err
		},
		"FindCompleteFullInventoryReportRequest": func() error {
			_, err := s.FindCompleteFullInventoryReportRequest(ctx, "cs001")
			return err
		},
		"DeleteDeviceModelForOrg": func() error {
			_, err := s.DeleteDeviceModelForOrg(ctx, "org001")
			return err
		},
		"ListConnectedStationKeys": func() error {
			_, err := s.ListConnectedStationKeys(ctx)
			return err
		},
		"AddPlatformIssuingCA": func() error {
			return s.AddPlatformIssuingCA(ctx, &store.PlatformIssuingCA{})
		},
		"ListPlatformIssuingCAs": func() error {
			_, err := s.ListPlatformIssuingCAs(ctx)
			return err
		},
		"GetPlatformIssuingCA": func() error {
			_, err := s.GetPlatformIssuingCA(ctx, "ca001")
			return err
		},
		"GetActivePlatformIssuingCA": func() error {
			_, err := s.GetActivePlatformIssuingCA(ctx)
			return err
		},
		"SetActivePlatformIssuingCA": func() error {
			return s.SetActivePlatformIssuingCA(ctx, "ca001")
		},
		"RevokePlatformIssuingCA": func() error {
			_, err := s.RevokePlatformIssuingCA(ctx, "ca001", time.Now())
			return err
		},
		"AddTrustAnchor": func() error {
			return s.AddTrustAnchor(ctx, &store.TrustAnchor{})
		},
		"AddSigningIntermediate": func() error {
			return s.AddSigningIntermediate(ctx, &store.TrustAnchor{})
		},
		"GetTrustAnchor": func() error {
			_, err := s.GetTrustAnchor(ctx, "org001", "anchor001")
			return err
		},
		"ListTrustAnchors": func() error {
			_, err := s.ListTrustAnchors(ctx, "org001")
			return err
		},
		"DeleteTrustAnchor": func() error {
			return s.DeleteTrustAnchor(ctx, "org001", "anchor001")
		},
		"SetSigningIntermediate": func() error {
			return s.SetSigningIntermediate(ctx, "org001", "anchor001")
		},
		"GetSigningIntermediate": func() error {
			_, err := s.GetSigningIntermediate(ctx, "org001")
			return err
		},
		"RevokeTrustAnchor": func() error {
			_, err := s.RevokeTrustAnchor(ctx, "org001", "anchor001", "compromised", time.Now())
			return err
		},
		"ListTrustAnchorsByIssuingCA": func() error {
			_, _, err := s.ListTrustAnchorsByIssuingCA(ctx, "ca001", store.PageRequest{})
			return err
		},
		"ListSigningIntermediatesExpiringBefore": func() error {
			_, _, err := s.ListSigningIntermediatesExpiringBefore(ctx, time.Now(), store.PageRequest{})
			return err
		},
		"ListOrgsWithoutSigningIntermediate": func() error {
			_, _, err := s.ListOrgsWithoutSigningIntermediate(ctx, store.PageRequest{})
			return err
		},
		"WithTenantCALock": func() error {
			return s.WithTenantCALock(ctx, "org001", func(context.Context) error { return nil })
		},
		"RecordIssuedCertificate": func() error {
			return s.RecordIssuedCertificate(ctx, &store.IssuedCertificate{})
		},
		"GetIssuedCertificate": func() error {
			_, err := s.GetIssuedCertificate(ctx, "org001", "1a")
			return err
		},
		"ListIssuedCertificates": func() error {
			_, _, err := s.ListIssuedCertificates(ctx, "org001", "cs001", store.PageRequest{})
			return err
		},
		"RevokeIssuedCertificate": func() error {
			_, err := s.RevokeIssuedCertificate(ctx, "org001", "1a", "compromised", "system:test", time.Now())
			return err
		},
		"ListRevokedCertificates": func() error {
			_, err := s.ListRevokedCertificates(ctx, "org001", time.Now())
			return err
		},
		"SyncOcpiTenantParties": func() error {
			return s.SyncOcpiTenantParties(ctx, "org001", nil)
		},
		"CreateOcpiConnection": func() error {
			return s.CreateOcpiConnection(ctx, &store.OcpiConnection{})
		},
		"EnqueueOcpiPush": func() error {
			return s.EnqueueOcpiPush(ctx, &store.OcpiPushItem{})
		},
		"ListOcpiLocationIndex": func() error {
			_, _, err := s.ListOcpiLocationIndex(ctx, store.OcpiLocationIndexFilter{PartyRef: "party-a"}, 0, 10)
			return err
		},
	}

	for name, stub := range stubs {
		t.Run(name, func(t *testing.T) {
			err := stub()
			assert.ErrorIs(t, err, store.ErrNotImplemented)
			assert.ErrorContains(t, err, name)
		})
	}
}

// The Firestore backend has no transaction that spans store calls: RunInTx only calls
// fn, with the context it was given, and returns what fn returns.
func TestRunInTxCallsFn(t *testing.T) {
	type ctxKey struct{}
	ctx := context.WithValue(context.Background(), ctxKey{}, "caller")
	s := &Store{}

	var transactor store.Transactor = s

	calls := 0
	err := transactor.RunInTx(ctx, func(fnCtx context.Context) error {
		calls++
		assert.Equal(t, "caller", fnCtx.Value(ctxKey{}))
		return nil
	})
	assert.NoError(t, err)
	assert.Equal(t, 1, calls)

	errFn := errors.New("fn failed")
	err = transactor.RunInTx(ctx, func(context.Context) error {
		return errFn
	})
	assert.ErrorIs(t, err, errFn)
}
