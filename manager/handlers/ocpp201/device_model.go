// SPDX-License-Identifier: Apache-2.0

package ocpp201

import (
	"context"
	"errors"
	"time"

	"github.com/thoughtworks/maeve-csms/manager/devicemodel"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/tenancy"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
	"golang.org/x/exp/slog"
	"k8s.io/utils/clock"
)

// errNoStationOrg says that the org of a charge station is not known, so its device model
// cannot be stored.
var errNoStationOrg = errors.New("the org of the charge station is not known")

// deviceModelOrg returns the org of the charge station, which its rows of the device model
// are stored for.
func deviceModelOrg(ctx context.Context, orgs tenancy.StationOrgResolver, stationKey string) (string, error) {
	if orgs == nil {
		return "", errNoStationOrg
	}
	return orgs.OrgIdForStation(ctx, stationKey)
}

// deviceModelFailed logs and traces a failure to store the device model of a charge
// station. It returns the error, unless the store keeps no device model (Firestore): what
// the charge station said is then only traced, and the station is answered as usual.
func deviceModelFailed(ctx context.Context, stationKey, doing string, err error) error {
	if errors.Is(err, store.ErrNotImplemented) {
		trace.SpanFromContext(ctx).AddEvent("the device model is not stored: the store keeps none")
		return nil
	}
	trace.SpanFromContext(ctx).RecordError(err)
	slog.Error(doing, "chargeStationId", stationKey, "err", err)
	return err
}

// upsertDeviceModel stores the rows of the device model of the charge station in its org.
func upsertDeviceModel(ctx context.Context, st store.DeviceModelStore, orgs tenancy.StationOrgResolver, stationKey string,
	rows []*store.DeviceModelVariable) error {
	if len(rows) == 0 {
		return nil
	}
	orgId, err := deviceModelOrg(ctx, orgs, stationKey)
	if err != nil {
		return deviceModelFailed(ctx, stationKey, "finding the org of a device model", err)
	}
	if err := st.UpsertDeviceModelVariables(ctx, orgId, stationKey, rows); err != nil {
		return deviceModelFailed(ctx, stationKey, "storing the device model", err)
	}
	return nil
}

// reportAnswered records the answer of the charge station to its GetBaseReport or
// GetReport on the report request (devicemodel.Answered).
func reportAnswered(ctx context.Context, st store.DeviceModelStore, orgs tenancy.StationOrgResolver, clk clock.PassiveClock,
	stationKey string, requestId int, kind string, reportBase *string, status string) error {
	if st == nil {
		return nil
	}
	now := clk.Now()
	orgId, err := deviceModelOrg(ctx, orgs, stationKey)
	if err != nil {
		return deviceModelFailed(ctx, stationKey, "finding the org of a report request", err)
	}
	req, err := devicemodel.LoadReportRequest(ctx, st, orgId, stationKey, requestId, kind, now)
	if err != nil {
		return deviceModelFailed(ctx, stationKey, "reading a report request", err)
	}
	if req.ReportBase == nil {
		req.ReportBase = reportBase
	}
	devicemodel.Answered(req, status, now)
	if err := st.PutDeviceModelReportRequest(ctx, req); err != nil {
		return deviceModelFailed(ctx, stationKey, "storing the answer to a report request", err)
	}
	trace.SpanFromContext(ctx).SetAttributes(attribute.String("report_request.status", req.Status))
	return nil
}

// reportedDeviceModel reports whether the manager has a row of the device model of the
// station that is not only the result of a SetVariables: one that a report or a
// GetVariables gave.
func reportedDeviceModel(ctx context.Context, st store.DeviceModelStore, stationKey string) (bool, error) {
	const page = 100
	for offset := 0; ; offset += page {
		rows, total, err := st.ListDeviceModelVariables(ctx, stationKey, store.DeviceModelFilter{Limit: page, Offset: offset})
		if err != nil {
			return false, err
		}
		for _, row := range rows {
			if row.Source != store.DeviceModelSourceSet {
				return true, nil
			}
		}
		if len(rows) == 0 || offset+len(rows) >= total {
			return false, nil
		}
	}
}

// BaseReports asks a charge station that booted for a FullInventory report of its device
// model, through the command queue, when the manager has none of it yet.
type BaseReports struct {
	Store    store.DeviceModelStore
	Commands CommandEnqueuer
	Orgs     tenancy.StationOrgResolver
	Clock    clock.PassiveClock
}

const (
	// baseReportActor is the actor of the automatic GetBaseReport commands.
	baseReportActor = "svc:device-model"
	// baseReportOpenFor is how long a report request that is still open stops a new
	// automatic one: a charge station that never answers is asked again at a boot after
	// that.
	baseReportOpenFor = time.Hour
)

// RequestIfMissing queues a GetBaseReport FullInventory for the charge station when the
// manager has no row of its device model that the station reported (rows that only
// SetVariables results wrote, such as the password that an approval sends, do not count)
// and no report request of it that is still open and was made in the last
// baseReportOpenFor. Nothing that goes wrong reaches the caller: it is logged.
func (b *BaseReports) RequestIfMissing(ctx context.Context, stationKey string) {
	log := slog.With("chargeStationId", stationKey)
	defer func() {
		if r := recover(); r != nil {
			log.Error("asking a booted charge station for its base report panicked", "panic", r)
		}
	}()
	known, err := reportedDeviceModel(ctx, b.Store, stationKey)
	if errors.Is(err, store.ErrNotImplemented) {
		return
	}
	if err != nil {
		log.Warn("reading the device model of a booted charge station, no base report is asked for", "err", err)
		return
	}
	if known {
		return
	}
	now := b.Clock.Now()
	open, err := b.Store.FindOpenDeviceModelReportRequest(ctx, stationKey, now.Add(-baseReportOpenFor))
	if err != nil {
		log.Warn("reading the report requests of a booted charge station, no base report is asked for", "err", err)
		return
	}
	if open != nil {
		return
	}
	orgId, err := deviceModelOrg(ctx, b.Orgs, stationKey)
	if err != nil {
		log.Warn("finding the org of a booted charge station, no base report is asked for", "err", err)
		return
	}
	actor := baseReportActor
	cmd, err := devicemodel.RequestReport(ctx, b.Store, b.Commands.Enqueue, &store.Command{
		OrgId: orgId, StationKey: stationKey, Action: devicemodel.GetBaseReport,
		Payload: []byte(`{"reportBase":"` + store.DeviceModelFullInventory + `"}`), Actor: &actor,
	}, now)
	if err != nil {
		log.Warn("asking a booted charge station for its base report", "err", err)
		return
	}
	log.Info("asked a booted charge station for its base report", "commandId", cmd.Id)
}
