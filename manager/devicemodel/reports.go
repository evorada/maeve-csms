// SPDX-License-Identifier: Apache-2.0

package devicemodel

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/thoughtworks/maeve-csms/manager/commands"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"golang.org/x/exp/slog"
)

// The actions that ask a charge station for a report of its device model.
const (
	GetBaseReport = "GetBaseReport"
	GetReport     = "GetReport"
)

// Enqueue queues a command, as commands.Service.Enqueue does.
type Enqueue func(ctx context.Context, cmd *store.Command) (*store.Command, error)

// RequestReport asks the charge station of cmd for a report (cmd.Action GetBaseReport or
// GetReport, cmd.Payload its request): it gives the command its id and its requestId when
// they are missing, stores the report request as Requested, then queues the command. The
// request is stored first because the charge station may answer while the command is
// still being queued. When the command cannot be queued the request is stored as
// Rejected, so that it is not taken for one that is still open, and the error of the
// queue is returned.
func RequestReport(ctx context.Context, st store.DeviceModelStore, enqueue Enqueue, cmd *store.Command, now time.Time) (*store.Command, error) {
	var kind string
	switch cmd.Action {
	case GetBaseReport:
		kind = store.DeviceModelReportBase
	case GetReport:
		kind = store.DeviceModelReportCustom
	default:
		return nil, fmt.Errorf("%s asks for no report", cmd.Action)
	}
	var payload map[string]any
	if err := json.Unmarshal(cmd.Payload, &payload); err != nil || payload == nil {
		return nil, fmt.Errorf("%w: the payload of %s is not a JSON object", commands.ErrInvalidPayload, cmd.Action)
	}
	requestId, ok := payload["requestId"].(float64)
	if !ok || requestId == 0 {
		requestId = float64(commands.RandomRequestId())
		payload["requestId"] = int(requestId)
	}
	rewritten, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("giving %s its requestId: %w", cmd.Action, err)
	}
	c := *cmd
	c.Payload = rewritten
	if c.Id == "" {
		c.Id = uuid.Must(uuid.NewV7()).String()
	}
	req := &store.DeviceModelReportRequest{
		OrgId: c.OrgId, StationKey: c.StationKey, RequestId: int(requestId), Kind: kind,
		Status: store.DeviceModelReportRequested, CommandId: &c.Id, RequestedAt: now,
	}
	if base, ok := payload["reportBase"].(string); ok {
		req.ReportBase = &base
	}
	if err := st.PutDeviceModelReportRequest(ctx, req); err != nil {
		return nil, fmt.Errorf("storing the report request %d of %s: %w", req.RequestId, c.StationKey, err)
	}

	queued, err := enqueue(ctx, &c)
	if err != nil {
		req.Status, req.CompletedAt = store.DeviceModelReportRejected, &now
		if putErr := st.PutDeviceModelReportRequest(context.WithoutCancel(ctx), req); putErr != nil {
			slog.Error("closing a report request whose command was not queued", "stationKey", c.StationKey,
				"requestId", req.RequestId, "err", putErr)
		}
		return nil, err
	}
	return queued, nil
}

// reportProgress orders the statuses of a report request: a status is never replaced by
// one that comes before it.
func reportProgress(status string) int {
	switch status {
	case store.DeviceModelReportRequested:
		return 0
	case store.DeviceModelReportAccepted:
		return 1
	case store.DeviceModelReportReceiving:
		return 2
	default:
		return 3
	}
}

// LoadReportRequest returns the report request of the charge station with the request id,
// or a new one (not stored) for the org when the store has none: the charge station sent a
// report that it was not asked for, or the manager did not record the request.
func LoadReportRequest(ctx context.Context, st store.DeviceModelStore, orgId, stationKey string, requestId int, kind string,
	now time.Time) (*store.DeviceModelReportRequest, error) {
	req, err := st.GetDeviceModelReportRequest(ctx, stationKey, requestId)
	if errors.Is(err, store.ErrNotFound) {
		return &store.DeviceModelReportRequest{
			OrgId: orgId, StationKey: stationKey, RequestId: requestId, Kind: kind,
			Status: store.DeviceModelReportRequested, RequestedAt: now,
		}, nil
	}
	return req, err
}

// Answered sets the status of the report request to the answer of the charge station to
// its GetBaseReport or GetReport, unless the request is further already (the parts of the
// report came first). An answer other than Accepted ends the request.
func Answered(req *store.DeviceModelReportRequest, status string, now time.Time) {
	if reportProgress(status) <= reportProgress(req.Status) {
		return
	}
	req.Status = status
	if !store.DeviceModelReportOpen(status) {
		req.CompletedAt = &now
	}
}
