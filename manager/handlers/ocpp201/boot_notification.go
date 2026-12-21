// SPDX-License-Identifier: Apache-2.0

package ocpp201

import (
	"context"
	"log/slog"
	"time"

	"github.com/thoughtworks/maeve-csms/manager/events"
	"github.com/thoughtworks/maeve-csms/manager/stations"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/tenancy"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	"github.com/thoughtworks/maeve-csms/manager/ocpp"
	types "github.com/thoughtworks/maeve-csms/manager/ocpp/ocpp201"
	"k8s.io/utils/clock"
)

// BootNotificationHandler records what a charge station reports when it boots and
// answers it by the state of the station in the registry, as the OCPP 1.6 handler does:
// an active station (and a station without a record) is Accepted, a pending station
// Pending with the reason PendingApproval (it may not charge until it is approved, and
// boots again after the boot interval of its tenant), a decommissioned station Rejected.
// What the station reports is recorded whatever the answer. Onboarding covers the stations
// that connect with a password (security profiles 1 and 2); the onboarding of stations
// that connect with a client certificate (security profile 3) comes with Module 9.
type BootNotificationHandler struct {
	Clock               clock.PassiveClock
	RuntimeDetailsStore store.ChargeStationRuntimeDetailsStore
	// StatusStore records that the station is connected, with its identity; nil records
	// nothing there.
	StatusStore store.StatusStore
	// RegistryStore holds the state of the charge station. When it is nil every station
	// is Accepted.
	RegistryStore store.ChargeStationRegistryStore
	// Tx records the boot of a pending station and its station.pending event together;
	// nil records them without a transaction.
	Tx store.Transactor
	// Events receives the station.pending event of a pending station; nil emits none.
	Events events.Emitter
	// HeartbeatInterval is the interval in seconds of a charge station whose tenant has
	// not set one.
	HeartbeatInterval int
	// TenantConfig gives the heartbeat interval of the tenant of a charge station, and the
	// boot interval of a pending one. It may be nil.
	TenantConfig *tenancy.ConfigProvider
	// BaseReports, when set, asks the accepted station for the report of its device
	// model when the manager has none (configuration [ocpp201] auto_base_report).
	BaseReports *BaseReports
	// TariffSync, when set, configures the TariffCostCtrlr of the accepted station.
	TariffSync TariffSync
	// CommandKicker, when set, is asked to send the queued commands of a station that
	// booted and was not rejected. It runs in the background: the response to the station
	// never waits for it.
	CommandKicker CommandKicker
}

// CommandKicker sends the next queued command of a charge station, if it has one and
// none is waiting for its answer (*commands.Dispatcher).
type CommandKicker interface {
	Kick(ctx context.Context, stationKey string) error
}

// reasonPendingApproval is the reasonCode of the statusInfo of the answer to a pending
// station.
const reasonPendingApproval = "PendingApproval"

// TariffSync configures the TariffCostCtrlr of a charge station with its tariffs, in the
// background (*tariffdisplay.Service).
type TariffSync interface {
	SyncStationInBackground(ctx context.Context, stationKey string)
}

func (b BootNotificationHandler) HandleCall(ctx context.Context, chargeStationId string, request ocpp.Request) (ocpp.Response, error) {
	span := trace.SpanFromContext(ctx)

	req := request.(*types.BootNotificationRequestJson)

	span.SetAttributes(
		attribute.String("boot.reason", string(req.Reason)),
		attribute.String("boot.vendor", req.ChargingStation.VendorName),
		attribute.String("boot.model", req.ChargingStation.Model))

	if req.ChargingStation.SerialNumber != nil {
		span.SetAttributes(attribute.String("boot.serial", *req.ChargingStation.SerialNumber))
	}
	if req.ChargingStation.FirmwareVersion != nil {
		span.SetAttributes(attribute.String("boot.firmware", *req.ChargingStation.FirmwareVersion))
	}

	// The identity that the station reports is recorded for the registry, and with the
	// status of the station. The station is answered the same when they cannot be
	// recorded: a failure is only logged.
	now := b.Clock.Now()
	details := &store.ChargeStationRuntimeDetails{
		OcppVersion:     "2.0.1",
		FirmwareVersion: req.ChargingStation.FirmwareVersion,
		Model:           &req.ChargingStation.Model,
		Vendor:          &req.ChargingStation.VendorName,
		SerialNumber:    req.ChargingStation.SerialNumber,
		LastBootAt:      &now,
	}
	if modem := req.ChargingStation.Modem; modem != nil {
		details.Iccid = modem.Iccid
		details.Imsi = modem.Imsi
	}
	err := b.RuntimeDetailsStore.SetChargeStationRuntimeDetails(ctx, chargeStationId, details)
	if err != nil {
		span.RecordError(err)
		slog.Error("recording the boot identity of a charge station", "chargeStationId", chargeStationId, "err", err)
	}

	if b.StatusStore != nil {
		err = b.StatusStore.SetChargeStationStatus(ctx, chargeStationId, &store.ChargeStationStatus{
			ChargeStationId: chargeStationId,
			Connected:       true,
			LastHeartbeat:   &now,
			FirmwareVersion: req.ChargingStation.FirmwareVersion,
			Model:           &req.ChargingStation.Model,
			Vendor:          &req.ChargingStation.VendorName,
			SerialNumber:    req.ChargingStation.SerialNumber,
			UpdatedAt:       now,
		})
		if err != nil {
			span.RecordError(err)
			slog.Error("recording the status of a booted charge station", "chargeStationId", chargeStationId, "err", err)
		}
	}

	state := store.StationStateActive
	var orgId string
	if b.RegistryStore != nil {
		record, err := stations.Lookup(ctx, b.RegistryStore, chargeStationId)
		if err != nil {
			return nil, err
		}
		state, orgId = record.State, record.OrgId
	}

	response := &types.BootNotificationResponseJson{
		CurrentTime: b.Clock.Now().Format(time.RFC3339),
		Status:      types.RegistrationStatusEnumTypeAccepted,
	}
	switch state {
	case store.StationStatePending:
		response.Status = types.RegistrationStatusEnumTypePending
		response.Interval = int(stations.PendingBootInterval(ctx, b.TenantConfig, chargeStationId, orgId).Seconds())
		response.StatusInfo = &types.StatusInfoType{ReasonCode: reasonPendingApproval}
		reported := events.StationPendingData{
			Vendor:          req.ChargingStation.VendorName,
			Model:           req.ChargingStation.Model,
			SerialNumber:    req.ChargingStation.SerialNumber,
			FirmwareVersion: req.ChargingStation.FirmwareVersion,
		}
		if modem := req.ChargingStation.Modem; modem != nil {
			reported.Iccid, reported.Imsi = modem.Iccid, modem.Imsi
		}
		stations.RecordPendingBoot(ctx, b.RegistryStore, b.Tx, b.Events, chargeStationId, reported, now)
	case store.StationStateDecommissioned:
		response.Status = types.RegistrationStatusEnumTypeRejected
	}
	if response.Status != types.RegistrationStatusEnumTypePending {
		response.Interval = int(b.TenantConfig.HeartbeatIntervalForStation(ctx, chargeStationId, time.Duration(b.HeartbeatInterval)*time.Second).Seconds())
	}
	span.SetAttributes(
		attribute.String("request.status", string(response.Status)),
		attribute.String("station.state", string(state)))

	// the answer does not wait for the report request, and nothing of it changes the answer
	if b.BaseReports != nil && response.Status == types.RegistrationStatusEnumTypeAccepted {
		reportCtx := context.WithoutCancel(ctx)
		go b.BaseReports.RequestIfMissing(reportCtx, chargeStationId)
	}
	if b.TariffSync != nil && response.Status == types.RegistrationStatusEnumTypeAccepted {
		b.TariffSync.SyncStationInBackground(ctx, chargeStationId)
	}
	// a pending station may be sent commands too (its new password, a change of its
	// configuration): only a rejected one is not
	if b.CommandKicker != nil && response.Status != types.RegistrationStatusEnumTypeRejected {
		kickCtx := context.WithoutCancel(ctx)
		go func() {
			if err := b.CommandKicker.Kick(kickCtx, chargeStationId); err != nil {
				slog.Warn("sending the queued commands of a booted station", "chargeStationId", chargeStationId, "err", err)
			}
		}()
	}

	return response, nil
}
