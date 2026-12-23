// SPDX-License-Identifier: Apache-2.0

// Package render renders the native asset model as OCPI 2.2.1 objects for a connection.
package render

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"k8s.io/utils/clock"

	"github.com/thoughtworks/maeve-csms/manager/ocpi/v221"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/tariffs"
)

// evseCapabilities are what every EVSE can do through the commands module.
var evseCapabilities = []v221.Capability{v221.CapabilityRemoteStartStopCapable, v221.CapabilityUnlockCapable}

// LocationRenderer renders locations, EVSEs and connectors with their live status.
type LocationRenderer struct {
	Assets   store.AssetStore
	Index    store.OcpiLocationIndexStore
	Status   store.StatusStore
	Stations store.ChargeStationRegistryStore // the state of a station: pending, active, decommissioned
	// Tariffs selects the tariff of a connector (tariff_ids) at the time of Clock; nil
	// renders none.
	Tariffs *tariffs.Selector
	Clock   clock.PassiveClock
}

// Visible reports whether a connection may see a location: a published one, or any for an
// internal connection (row 12-4).
func Visible(conn *store.OcpiConnection, loc *store.AssetLocation) bool {
	return loc.Publish || conn.Kind == store.OcpiConnectionKindInternal
}

// stationInfo is what the status of an EVSE depends on besides the EVSE.
type stationInfo struct {
	state     store.StationState
	connected bool
	changedAt time.Time // the last change of the connectivity of the station
	statuses  []*store.ConnectorStatus
}

// stations reads the info of a station once per rendering.
type stations struct {
	r    *LocationRenderer
	byId map[string]*stationInfo
}

func (s *stations) get(ctx context.Context, stationKey string) (*stationInfo, error) {
	if info, ok := s.byId[stationKey]; ok {
		return info, nil
	}
	info := &stationInfo{}
	cs, err := s.r.Stations.LookupChargeStation(ctx, stationKey)
	if err != nil {
		return nil, fmt.Errorf("charge station %s: %w", stationKey, err)
	}
	if cs != nil {
		info.state = cs.State
	}
	status, err := s.r.Status.GetChargeStationStatus(ctx, stationKey)
	switch {
	case errors.Is(err, store.ErrNotFound):
	case err != nil:
		return nil, fmt.Errorf("status of charge station %s: %w", stationKey, err)
	case status != nil:
		info.connected = status.Connected
		for _, at := range []*time.Time{status.LastConnectedAt, status.LastDisconnectedAt} {
			if at != nil {
				info.changedAt = latest(info.changedAt, *at)
			}
		}
	}
	if info.statuses, err = s.r.Status.ListConnectorStatuses(ctx, stationKey); err != nil {
		return nil, fmt.Errorf("connector statuses of %s: %w", stationKey, err)
	}
	if s.byId == nil {
		s.byId = map[string]*stationInfo{}
	}
	s.byId[stationKey] = info
	return info, nil
}

// Location renders a location of the party, deleted or not, with all its EVSEs: those that
// are deleted (or of a deleted location) are REMOVED. An EVSE without a connector is left
// out (OCPI needs one). last_updated is the latest of the index entry, the location and
// its EVSEs.
func (r *LocationRenderer) Location(ctx context.Context, p *store.OcpiTenantParty, conn *store.OcpiConnection, loc *store.AssetLocation) (*v221.Location, error) {
	out := &v221.Location{
		CountryCode:        p.CountryCode,
		PartyId:            p.PartyId,
		Id:                 loc.OcpiId,
		Publish:            loc.Publish,
		Name:               loc.Name,
		Address:            loc.Address,
		City:               loc.City,
		PostalCode:         loc.PostalCode,
		State:              loc.State,
		Country:            strings.ToUpper(loc.Country),
		Coordinates:        v221.GeoLocation{Latitude: coordinate(loc.Latitude), Longitude: coordinate(loc.Longitude)},
		TimeZone:           loc.TimeZone,
		OpeningTimes:       hours(loc.OpeningTimes),
		ChargingWhenClosed: loc.ChargingWhenClosed,
		Evses:              []v221.EVSE{},
	}
	if loc.ParkingType != nil {
		parkingType := v221.ParkingType(*loc.ParkingType)
		out.ParkingType = &parkingType
	}
	for _, facility := range loc.Facilities {
		out.Facilities = append(out.Facilities, v221.Facility(facility))
	}
	if p.BusinessDetails.Name != "" {
		out.Operator = &v221.BusinessDetails{Name: p.BusinessDetails.Name}
		if p.BusinessDetails.Website != nil {
			out.Operator.Website = *p.BusinessDetails.Website
		}
	}
	if out.TimeZone == "" {
		// the asset API requires a time zone, so this is a location from elsewhere
		slog.Warn("ocpi: a location has no time zone; it is sent as UTC", "location_id", loc.Id)
		out.TimeZone = "UTC"
	}

	lastUpdated := loc.UpdatedAt
	if entry, err := r.Index.GetOcpiLocationIndex(ctx, loc.Id); err != nil {
		return nil, fmt.Errorf("index entry of location %s: %w", loc.Id, err)
	} else if entry != nil {
		lastUpdated = latest(lastUpdated, entry.LastUpdated)
	}
	evses, err := r.Assets.ListAssetEvsesIncludingDeleted(ctx, loc.Id)
	if err != nil {
		return nil, fmt.Errorf("EVSEs of location %s: %w", loc.Id, err)
	}
	cache := &stations{r: r}
	for _, e := range evses {
		if len(e.Connectors) == 0 {
			continue
		}
		evse, err := r.evse(ctx, cache, conn, loc, e)
		if err != nil {
			return nil, err
		}
		out.Evses = append(out.Evses, *evse)
		lastUpdated = latest(lastUpdated, evse.LastUpdated.Time)
	}
	out.LastUpdated = v221.DateTime{Time: lastUpdated.UTC().Truncate(time.Second)}
	return out, nil
}

// Evse renders an EVSE of the location (either may be deleted).
func (r *LocationRenderer) Evse(ctx context.Context, conn *store.OcpiConnection, loc *store.AssetLocation, e *store.AssetEvse) (*v221.EVSE, error) {
	return r.evse(ctx, &stations{r: r}, conn, loc, e)
}

func (r *LocationRenderer) evse(ctx context.Context, cache *stations, conn *store.OcpiConnection, loc *store.AssetLocation, e *store.AssetEvse) (*v221.EVSE, error) {
	info, err := cache.get(ctx, e.StationKey)
	if err != nil {
		return nil, fmt.Errorf("EVSE %s: %w", e.Id, err)
	}
	var statuses []*store.ConnectorStatus
	lastUpdated := latest(e.UpdatedAt, info.changedAt)
	for _, status := range info.statuses {
		if status.OcppEvseId() == e.OcppEvseId {
			statuses = append(statuses, status)
			lastUpdated = latest(lastUpdated, status.UpdatedAt)
		}
	}
	deleted := e.DeletedAt != nil || loc.DeletedAt != nil || e.Status == store.AssetEvseStatusRemoved
	status := EvseStatus(statuses, info.connected, info.state, deleted)
	if status != v221.StatusRemoved && e.Status == store.AssetEvseStatusPlanned {
		status = v221.StatusPlanned
	}
	out := &v221.EVSE{
		Uid:               e.Id,
		EvseId:            e.EvseId,
		Status:            status,
		Capabilities:      evseCapabilities,
		Connectors:        []v221.Connector{},
		PhysicalReference: e.PhysicalReference,
	}
	for _, c := range e.Connectors {
		connector, err := r.Connector(ctx, conn, loc, c)
		if err != nil {
			return nil, err
		}
		out.Connectors = append(out.Connectors, *connector)
		lastUpdated = latest(lastUpdated, connector.LastUpdated.Time)
	}
	out.LastUpdated = v221.DateTime{Time: lastUpdated.UTC().Truncate(time.Second)}
	return out, nil
}

// Connector renders a connector of the location. Its tariff_ids is the tariff that a
// session of the peer starts with now; there is none when the connection does not see
// that tariff, because another one would be a wrong price.
func (r *LocationRenderer) Connector(ctx context.Context, conn *store.OcpiConnection, loc *store.AssetLocation, c *store.AssetConnector) (*v221.Connector, error) {
	out := &v221.Connector{
		Id:          c.OcpiId,
		Standard:    v221.ConnectorType(c.Standard),
		Format:      v221.ConnectorFormat(c.Format),
		PowerType:   v221.PowerType(c.PowerType),
		MaxVoltage:  int(c.MaxVoltage),
		MaxAmperage: int(c.MaxAmperage),
		LastUpdated: v221.DateTime{Time: c.UpdatedAt.UTC().Truncate(time.Second)},
	}
	if out.Id == "" {
		out.Id = strconv.Itoa(c.OcppConnectorId)
	}
	if c.MaxElectricPower != nil {
		power := int(*c.MaxElectricPower)
		out.MaxElectricPower = &power
	}
	if r.Tariffs != nil {
		chosen, err := r.connectorTariff(ctx, conn, loc, c)
		if err != nil {
			return nil, err
		}
		if chosen.Tariff != nil && VisibleTariff(conn, chosen.Tariff) {
			out.TariffIds = []string{chosen.Tariff.OcpiId}
		}
		// a tariff that started or ended changed the connector then
		out.LastUpdated.Time = latest(out.LastUpdated.Time, chosen.Since.UTC().Truncate(time.Second))
	}
	return out, nil
}

// EvseStatus is the OCPI status of an EVSE from the OCPP statuses of its connectors:
// REMOVED when it is deleted or its station is decommissioned, PLANNED while its station
// waits for its approval, UNKNOWN while the station is not connected or has sent no
// status; else CHARGING when a connector is in use, RESERVED when one is reserved,
// AVAILABLE when one is available, OUTOFORDER when all are faulted, INOPERATIVE otherwise.
func EvseStatus(statuses []*store.ConnectorStatus, connected bool, stationState store.StationState, deleted bool) v221.Status {
	switch {
	case deleted || stationState == store.StationStateDecommissioned:
		return v221.StatusRemoved
	case stationState == store.StationStatePending:
		return v221.StatusPlanned
	case !connected || len(statuses) == 0:
		return v221.StatusUnknown
	}
	has := func(types ...store.ConnectorStatusType) bool {
		for _, s := range statuses {
			for _, t := range types {
				if s.Status == t {
					return true
				}
			}
		}
		return false
	}
	switch {
	case has(store.ConnectorStatusPreparing, store.ConnectorStatusCharging, store.ConnectorStatusSuspendedEV,
		store.ConnectorStatusSuspendedEVSE, store.ConnectorStatusFinishing, store.ConnectorStatusOccupied):
		return v221.StatusCharging
	case has(store.ConnectorStatusReserved):
		return v221.StatusReserved
	case has(store.ConnectorStatusAvailable):
		return v221.StatusAvailable
	}
	for _, s := range statuses {
		if s.Status != store.ConnectorStatusFaulted {
			return v221.StatusInoperative
		}
	}
	return v221.StatusOutOfOrder
}

// coordinate writes a decimal degree with 6 decimals, as OCPI asks; a value that is not a
// number is sent as stored.
func coordinate(value string) string {
	f, err := strconv.ParseFloat(value, 64)
	if err != nil {
		return value
	}
	return strconv.FormatFloat(f, 'f', 6, 64)
}

// hours are the opening times; none is open all the time.
func hours(openingTimes *store.OpeningTimes) *v221.Hours {
	if openingTimes == nil {
		return &v221.Hours{TwentyFourSeven: true}
	}
	out := &v221.Hours{TwentyFourSeven: openingTimes.TwentyFourSeven}
	for _, regular := range openingTimes.RegularHours {
		out.RegularHours = append(out.RegularHours, v221.RegularHours(regular))
	}
	out.ExceptionalOpenings = periods(openingTimes.ExceptionalOpenings)
	out.ExceptionalClosings = periods(openingTimes.ExceptionalClosings)
	return out
}

func periods(in []store.ExceptionalPeriod) []v221.ExceptionalPeriod {
	var out []v221.ExceptionalPeriod
	for _, p := range in {
		out = append(out, v221.ExceptionalPeriod{PeriodBegin: v221.DateTime{Time: p.PeriodBegin}, PeriodEnd: v221.DateTime{Time: p.PeriodEnd}})
	}
	return out
}

func latest(a, b time.Time) time.Time {
	if b.After(a) {
		return b
	}
	return a
}
