// SPDX-License-Identifier: Apache-2.0

package store

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"time"
)

// DeviceModelAttributeType is the type of an attribute of a variable of the device model of
// an OCPP 2.0.1 charge station.
type DeviceModelAttributeType string

const (
	DeviceModelAttributeActual DeviceModelAttributeType = "Actual"
	DeviceModelAttributeTarget DeviceModelAttributeType = "Target"
	DeviceModelAttributeMinSet DeviceModelAttributeType = "MinSet"
	DeviceModelAttributeMaxSet DeviceModelAttributeType = "MaxSet"
)

// Where the value of a variable of the device model last came from.
const (
	DeviceModelSourceReport = "report" // NotifyReport
	DeviceModelSourceGet    = "get"    // GetVariables result
	DeviceModelSourceSet    = "set"    // SetVariables result
)

// The mutability of a variable that a charge station never tells the value of: a variable
// with it is stored without a value.
const DeviceModelWriteOnly = "WriteOnly"

// The kinds of a report request: a GetBaseReport or a GetReport.
const (
	DeviceModelReportBase   = "base"
	DeviceModelReportCustom = "custom"
)

// The statuses of a report request: Requested until the charge station answers, then the
// status of its answer (GetBaseReport, GetReport), Receiving while the parts of the report
// arrive and Complete after the last part.
const (
	DeviceModelReportRequested      = "Requested"
	DeviceModelReportAccepted       = "Accepted"
	DeviceModelReportRejected       = "Rejected"
	DeviceModelReportNotSupported   = "NotSupported"
	DeviceModelReportEmptyResultSet = "EmptyResultSet"
	DeviceModelReportReceiving      = "Receiving"
	DeviceModelReportComplete       = "Complete"
)

// The report base of a GetBaseReport that reports every component, variable and attribute
// of the charge station.
const DeviceModelFullInventory = "FullInventory"

// DeviceModelReportOpen reports whether a report request with the status still waits for
// the charge station: its answer or the parts of its report.
func DeviceModelReportOpen(status string) bool {
	return status == DeviceModelReportRequested || status == DeviceModelReportAccepted || status == DeviceModelReportReceiving
}

// DeviceModelKey names an attribute of a variable of a component of a charge station.
type DeviceModelKey struct {
	ComponentName     string
	ComponentInstance *string
	EvseId            *int
	ConnectorId       *int
	VariableName      string
	VariableInstance  *string
	// AttributeType is DeviceModelAttributeActual when empty.
	AttributeType DeviceModelAttributeType
}

// Normalized returns the key with its attribute type set.
func (k DeviceModelKey) Normalized() DeviceModelKey {
	if k.AttributeType == "" {
		k.AttributeType = DeviceModelAttributeActual
	}
	return k
}

// String is the key as one text: equal keys, and only those, have equal texts.
func (k DeviceModelKey) String() string {
	k = k.Normalized()
	optional := func(s *string) string {
		if s == nil {
			return "-"
		}
		return fmt.Sprintf("%q", *s)
	}
	number := func(i *int) string {
		if i == nil {
			return "-"
		}
		return fmt.Sprint(*i)
	}
	return fmt.Sprintf("%q|%s|%s|%s|%q|%s|%s", k.ComponentName, optional(k.ComponentInstance), number(k.EvseId),
		number(k.ConnectorId), k.VariableName, optional(k.VariableInstance), k.AttributeType)
}

// CompareDeviceModelKeys orders keys byte by byte by component name, component instance,
// EVSE, connector, variable name, variable instance and attribute type; what is missing
// comes first. It is the order of ListDeviceModelVariables.
func CompareDeviceModelKeys(a, b DeviceModelKey) int {
	a, b = a.Normalized(), b.Normalized()
	return cmp.Or(
		cmp.Compare(a.ComponentName, b.ComponentName),
		compareOptional(a.ComponentInstance, b.ComponentInstance),
		compareOptional(a.EvseId, b.EvseId),
		compareOptional(a.ConnectorId, b.ConnectorId),
		cmp.Compare(a.VariableName, b.VariableName),
		compareOptional(a.VariableInstance, b.VariableInstance),
		cmp.Compare(a.AttributeType, b.AttributeType),
	)
}

func compareOptional[T cmp.Ordered](a, b *T) int {
	switch {
	case a == nil && b == nil:
		return 0
	case a == nil:
		return -1
	case b == nil:
		return 1
	}
	return cmp.Compare(*a, *b)
}

// DeviceModelVariable is an attribute of a variable of the device model of a charge
// station, with the characteristics of the variable repeated on each attribute.
type DeviceModelVariable struct {
	DeviceModelKey
	// OrgId is the org of the charge station when the row was last written.
	OrgId      string
	StationKey string
	// Value is never stored for a WriteOnly attribute.
	Value              *string
	Mutability         *string // ReadOnly | WriteOnly | ReadWrite
	Persistent         *bool
	Constant           *bool
	DataType           *string
	Unit               *string
	MinLimit           *float64
	MaxLimit           *float64
	ValuesList         *string
	SupportsMonitoring *bool
	// Source is DeviceModelSourceReport, DeviceModelSourceGet or DeviceModelSourceSet.
	Source string
	// ReportRequestId is the report that last reported the attribute.
	ReportRequestId *int
	// ValueStatus is the last GetVariableStatus or SetVariableStatus of the attribute.
	ValueStatus *string
	UpdatedAt   time.Time
}

// DeviceModelFilter selects the variables of a charge station. A Limit of 0 or less
// returns every variable from Offset on.
type DeviceModelFilter struct {
	ComponentName *string
	VariableName  *string
	EvseId        *int
	Limit, Offset int
}

// Matches reports whether the variable is one that the filter selects.
func (f DeviceModelFilter) Matches(v *DeviceModelVariable) bool {
	return (f.ComponentName == nil || *f.ComponentName == v.ComponentName) &&
		(f.VariableName == nil || *f.VariableName == v.VariableName) &&
		(f.EvseId == nil || (v.EvseId != nil && *f.EvseId == *v.EvseId))
}

// DeviceModelReportRequest is a report of its device model that a charge station was asked
// for (GetBaseReport, GetReport), or that it sent without being asked.
type DeviceModelReportRequest struct {
	OrgId      string
	StationKey string
	RequestId  int
	// Kind is DeviceModelReportBase or DeviceModelReportCustom.
	Kind string
	// ReportBase is the base of a GetBaseReport: FullInventory, ConfigurationInventory or
	// SummaryInventory.
	ReportBase  *string
	Status      string
	CommandId   *string
	RequestedAt time.Time
	// GeneratedAt is when the charge station made the last part of the report.
	GeneratedAt *time.Time
	LastSeqNo   *int
	// Frames is how many parts of the report were stored.
	Frames      int
	CompletedAt *time.Time
}

// CheckDeviceModelVariable says what is wrong with a variable that is to be stored, or
// nil.
func CheckDeviceModelVariable(v *DeviceModelVariable) error {
	switch {
	case v == nil:
		return errors.New("no device model variable")
	case v.ComponentName == "" || v.VariableName == "":
		return errors.New("a device model variable needs the name of its component and its own")
	}
	switch v.Normalized().AttributeType {
	case DeviceModelAttributeActual, DeviceModelAttributeTarget, DeviceModelAttributeMinSet, DeviceModelAttributeMaxSet:
	default:
		return fmt.Errorf("unknown attribute type %q of %s.%s", v.AttributeType, v.ComponentName, v.VariableName)
	}
	switch v.Source {
	case DeviceModelSourceReport, DeviceModelSourceGet, DeviceModelSourceSet:
	default:
		return fmt.Errorf("unknown source %q of %s.%s", v.Source, v.ComponentName, v.VariableName)
	}
	return nil
}

// StorableDeviceModelVariables checks the variables of an upsert and returns them as they
// are stored: each key once (the last one counts), with its attribute type set and
// without the value of a WriteOnly attribute. The variables are not changed.
func StorableDeviceModelVariables(vars []*DeviceModelVariable) ([]*DeviceModelVariable, error) {
	index := make(map[string]int, len(vars))
	out := make([]*DeviceModelVariable, 0, len(vars))
	for _, v := range vars {
		if err := CheckDeviceModelVariable(v); err != nil {
			return nil, err
		}
		c := *v
		c.DeviceModelKey = v.Normalized()
		if c.Mutability != nil && *c.Mutability == DeviceModelWriteOnly {
			c.Value = nil
		}
		key := c.DeviceModelKey.String()
		if i, seen := index[key]; seen {
			out[i] = &c
			continue
		}
		index[key] = len(out)
		out = append(out, &c)
	}
	return out, nil
}

// CheckDeviceModelReportRequest says what is wrong with a report request that is to be
// stored, or nil.
func CheckDeviceModelReportRequest(r *DeviceModelReportRequest) error {
	switch {
	case r == nil:
		return errors.New("no report request")
	case r.StationKey == "":
		return errors.New("a report request needs its charge station")
	case r.Kind != DeviceModelReportBase && r.Kind != DeviceModelReportCustom:
		return fmt.Errorf("unknown kind %q of report request %d", r.Kind, r.RequestId)
	case r.Status == "":
		return fmt.Errorf("report request %d has no status", r.RequestId)
	case r.RequestedAt.IsZero():
		return fmt.Errorf("report request %d has no time", r.RequestId)
	}
	return nil
}

// DeviceModelStore keeps the device model of the OCPP 2.0.1 charge stations: the
// attributes of their variables and the reports that they were asked for. Firestore
// returns ErrNotImplemented.
type DeviceModelStore interface {
	// UpsertDeviceModelVariables stores the variables of the charge station for the org,
	// in one step. A variable that is stored already is updated: a field that is nil does
	// not replace what is stored (a GetVariables result keeps the characteristics of a
	// report), ReportRequestId is only replaced by a variable of a report, and the org is
	// the one given. A WriteOnly attribute never keeps a value. When the same key comes
	// twice the last one counts.
	UpsertDeviceModelVariables(ctx context.Context, orgId, stationKey string, vars []*DeviceModelVariable) error
	// ListDeviceModelVariables returns a page of the variables of the charge station
	// that the filter selects, in the order of CompareDeviceModelKeys, and how many it
	// selects in all.
	ListDeviceModelVariables(ctx context.Context, stationKey string, f DeviceModelFilter) ([]*DeviceModelVariable, int, error)
	// GetDeviceModelVariable returns the attribute with the key, or ErrNotFound.
	GetDeviceModelVariable(ctx context.Context, stationKey string, key DeviceModelKey) (*DeviceModelVariable, error)
	// DeleteDeviceModelVariablesNotInReport removes the variables of the charge station
	// that the report requestId did not report (after a complete FullInventory), and
	// returns how many it removed.
	DeleteDeviceModelVariablesNotInReport(ctx context.Context, stationKey string, requestId int) (int64, error)
	// PutDeviceModelReportRequest stores the report request, replacing the one of the
	// charge station with its request id.
	PutDeviceModelReportRequest(ctx context.Context, req *DeviceModelReportRequest) error
	// GetDeviceModelReportRequest returns the report request, or ErrNotFound.
	GetDeviceModelReportRequest(ctx context.Context, stationKey string, requestId int) (*DeviceModelReportRequest, error)
	// FindOpenDeviceModelReportRequest returns the newest report request of the charge
	// station that was requested at since or later and still waits for the charge station
	// (DeviceModelReportOpen), or nil, nil.
	FindOpenDeviceModelReportRequest(ctx context.Context, stationKey string, since time.Time) (*DeviceModelReportRequest, error)
	// FindCompleteFullInventoryReportRequest returns the report request of the charge
	// station for a FullInventory GetBaseReport that completed last (Complete), or nil,
	// nil.
	FindCompleteFullInventoryReportRequest(ctx context.Context, stationKey string) (*DeviceModelReportRequest, error)
	// DeleteDeviceModelForOrg removes the variables and the report requests of the org,
	// and returns how many rows it removed.
	DeleteDeviceModelForOrg(ctx context.Context, orgId string) (int64, error)
}
