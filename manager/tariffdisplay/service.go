// SPDX-License-Identifier: Apache-2.0

package tariffdisplay

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/thoughtworks/maeve-csms/manager/commands"
	"github.com/thoughtworks/maeve-csms/manager/devicemodel"
	"github.com/thoughtworks/maeve-csms/manager/displaymessages"
	"github.com/thoughtworks/maeve-csms/manager/ocpp/ocpp201"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/tariffs"
	"github.com/thoughtworks/maeve-csms/manager/tenancy"
	"github.com/thoughtworks/maeve-csms/manager/transport"
	"go.opentelemetry.io/otel/trace"
	"golang.org/x/exp/slog"
	"k8s.io/utils/clock"
)

// The defaults of the configuration [ocpp201].
const (
	DefaultTotalCostFallbackMessage = "Final cost will be shown in your receipt."
	DefaultIdleDisplayMessageId     = 9001
)

// Actor is the actor of the commands that configure the TariffCostCtrlr of a station and
// of its idle tariff display message.
const Actor = "svc:tariff-display"

// Service gives the OCPP 2.0.1 charge stations the texts of their tariffs and costs, and
// configures their TariffCostCtrlr. What a station gets never depends on the state of its
// tenant: a station of a suspended tenant gets the same as any other.
type Service struct {
	// Store has the device models, the tariffs, the tokens, the assets and the stations.
	Store store.Engine
	// Selector selects the tariff of a station; it is required.
	Selector *tariffs.Selector
	// Orgs gives the org of a station.
	Orgs tenancy.StationOrgResolver
	// Commands queues the SetVariables and the display messages; nil (no command queue)
	// configures no station.
	Commands displaymessages.Queue
	Clock    clock.PassiveClock
	// TotalCostFallbackMessage is set as TariffCostCtrlr.TotalCostFallbackMessage; ""
	// leaves the text of the station.
	TotalCostFallbackMessage string
	// IdleDisplay sends the text of the default tariff as a display message with the id
	// IdleDisplayMessageId (NormalCycle, Idle) to a station whose device model has no
	// TariffCostCtrlr.
	IdleDisplay          bool
	IdleDisplayMessageId int
	// Roaming knows the languages of the drivers of the eMSPs. Nil: there are none.
	Roaming store.RoamingTokenFinder
}

// ForAuthorization gives the answer to an accepted token (info) the text of the tariff
// for the driver at the station (I01): info.PersonalMessage, and info.Language1 (the
// language of the token, else of the text). The tariff is pinned when the transaction
// has one (a choice without a tariff id is no tariff), else the one that the Selector
// selects at the EVSE (1 when nil) and connector 1 for the token now. Nothing is added
// for a token that is not accepted, for a station whose device model says that it does
// not show tariffs, or without a tariff. A failure is logged and the answer goes without
// a text: the authorization never waits more than tariffs.SelectTimeout for it.
func (s *Service) ForAuthorization(ctx context.Context, stationKey string, evseId *int, tokenUid string, pinned *tariffs.Choice,
	info *ocpp201.IdTokenInfoType) {
	if s == nil || info == nil || info.Status != ocpp201.AuthorizationStatusEnumTypeAccepted {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, tariffs.SelectTimeout)
	defer cancel()
	msg, language, err := s.tariffMessage(ctx, stationKey, evseId, tokenUid, pinned)
	if err != nil {
		slog.Error("failed to make the tariff text for a token, the answer goes without it", "chargeStationId", stationKey, "err", err)
		trace.SpanFromContext(ctx).RecordError(err)
		return
	}
	if msg != nil {
		info.PersonalMessage, info.Language1 = msg, language
	}
}

func (s *Service) tariffMessage(ctx context.Context, stationKey string, evseId *int, tokenUid string, pinned *tariffs.Choice) (*ocpp201.MessageContentType, *string, error) {
	if !ReadCapabilities(ctx, s.Store, stationKey).ShowsTariff() {
		return nil, nil, nil
	}
	orgId, err := s.Orgs.OrgIdForStation(ctx, stationKey)
	if err != nil {
		return nil, nil, err
	}
	var languages []string
	if tokenUid != "" {
		token, err := s.Store.LookupTokenForOrg(ctx, orgId, tokenUid)
		if err != nil && !errors.Is(err, store.ErrNotImplemented) {
			return nil, nil, fmt.Errorf("looking up the language of token %s: %w", tokenUid, err)
		}
		var language *string
		if token != nil {
			language = token.LanguageCode
		} else if s.Roaming != nil {
			if roaming := s.Roaming.FindRoamingToken(ctx, store.RoamingTokenQuery{OrgId: orgId, StationKey: stationKey, Uid: tokenUid}); roaming != nil {
				language = roaming.Language
			}
		}
		if language != nil && *language != "" {
			languages = []string{*language}
		}
	}
	choice := pinned
	if choice == nil {
		evse := 1
		if evseId != nil && *evseId > 0 {
			evse = *evseId
		}
		selected, err := s.selectTariff(ctx, orgId, stationKey, evse, 1, tokenUid)
		if err != nil {
			return nil, nil, err
		}
		choice = &selected
	}
	v, err := s.version(ctx, *choice)
	if err != nil || v == nil {
		return nil, nil, err
	}
	msg := TariffText(v, languages)
	if msg.Content == "" {
		return nil, nil, nil
	}
	language := msg.Language
	if len(languages) > 0 {
		if code := languageCode(languages[0]); code != nil {
			language = code
		}
	}
	return &msg, language, nil
}

// FinalCost is the text of the final cost of a transaction for the station (I03); nil
// for a station whose device model says that it does not show costs.
func (s *Service) FinalCost(ctx context.Context, stationKey string, totalCost float64, currency string, energyWh int64) *ocpp201.MessageContentType {
	if s == nil || !ReadCapabilities(ctx, s.Store, stationKey).ShowsCost() {
		return nil
	}
	msg := CostText(totalCost, currency, float64(energyWh), true, "")
	return &msg
}

func (s *Service) selectTariff(ctx context.Context, orgId, stationKey string, evseId, connectorId int, tokenUid string) (tariffs.Choice, error) {
	return s.Selector.Select(ctx, tariffs.SelectInput{
		OrgId: orgId, StationKey: stationKey, OcppVersion: string(transport.OcppVersion201),
		EvseId: evseId, ConnectorId: connectorId, TokenUid: tokenUid, At: s.Clock.Now(),
	})
}

// version returns the tariff version of the choice; nil for a choice without a tariff.
func (s *Service) version(ctx context.Context, choice tariffs.Choice) (*store.TariffVersion, error) {
	if choice.TariffId == "" {
		return nil, nil
	}
	v, err := s.Store.LookupTariffVersion(ctx, choice.TariffId, choice.Version)
	if err != nil {
		return nil, fmt.Errorf("reading version %d of tariff %s: %w", choice.Version, choice.TariffId, err)
	}
	return v, nil
}

// defaultTariff is the tariff version of the station for a driver that it does not know:
// the one that the Selector selects at EVSE 1, connector 1, without a token, now.
func (s *Service) defaultTariff(ctx context.Context, orgId, stationKey string) (*store.TariffVersion, error) {
	choice, err := s.selectTariff(ctx, orgId, stationKey, 1, 1, "")
	if err != nil {
		return nil, err
	}
	return s.version(ctx, choice)
}

// SyncStationTariffConfig configures the TariffCostCtrlr of an OCPP 2.0.1 station that
// booted, when its device model has the component: its Currency (of the tariffs of its
// connectors), its TariffFallbackMessage (the text of its default tariff), its
// TotalCostFallbackMessage (TotalCostFallbackMessage) and Enabled with the instances
// Tariff and Cost where Available is true. A variable that the device model does not
// have, or has as ReadOnly, is left out, and so is one whose value the device model has
// already: the rest goes in one SetVariables (more when the station takes fewer items in
// a message), none when nothing differs, so it can be called often. The result of the
// SetVariables updates the device model (Task 11.4).
//
// A station whose device model has no TariffCostCtrlr gets the idle tariff display
// message instead, when IdleDisplay is on. A station that did not boot as OCPP 2.0.1,
// or whose device model is not known, gets nothing. It is safe to call for any station.
func (s *Service) SyncStationTariffConfig(ctx context.Context, stationKey string) error {
	if s == nil || s.Commands == nil {
		return nil
	}
	details, err := s.Store.LookupChargeStationRuntimeDetails(ctx, stationKey)
	if err != nil {
		return fmt.Errorf("looking up the OCPP version of %s: %w", stationKey, err)
	}
	if details == nil {
		return nil
	}
	if version, _ := commands.VersionFromRuntime(details.OcppVersion); version != transport.OcppVersion201 {
		return nil
	}
	rows, known, err := tariffCostRows(ctx, s.Store, stationKey)
	if errors.Is(err, store.ErrNotImplemented) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("reading the TariffCostCtrlr of %s: %w", stationKey, err)
	}
	orgId, err := s.Orgs.OrgIdForStation(ctx, stationKey)
	if err != nil {
		return err
	}
	if !known {
		return s.showIdleTariff(ctx, orgId, stationKey)
	}
	return s.configure(ctx, orgId, stationKey, rows)
}

// setting is a variable of TariffCostCtrlr with the value that the station should have.
type setting struct {
	variable string
	instance *string
	value    string
	// text says that the value is a text, cut to the maxLimit of the variable and
	// compared as it is; another value is compared without case ("TRUE", "eur")
	text bool
}

func (s *Service) configure(ctx context.Context, orgId, stationKey string, rows map[string]*store.DeviceModelVariable) error {
	fallback, err := s.defaultTariff(ctx, orgId, stationKey)
	if err != nil {
		return err
	}
	currency, err := s.currency(ctx, orgId, stationKey, fallback)
	if err != nil {
		return err
	}

	var settings []setting
	if currency != "" {
		settings = append(settings, setting{variable: VariableCurrency, value: currency})
	}
	if fallback != nil {
		if text := TariffText(fallback, nil).Content; text != "" {
			settings = append(settings, setting{variable: VariableTariffFallback, value: text, text: true})
		}
	}
	if s.TotalCostFallbackMessage != "" {
		settings = append(settings, setting{variable: VariableTotalCostFallback, value: s.TotalCostFallbackMessage, text: true})
	}
	for _, instance := range []string{InstanceTariff, InstanceCost} {
		available := rows[variableKey(VariableAvailable, &instance)]
		if available != nil && available.Value != nil && strings.EqualFold(*available.Value, "true") {
			settings = append(settings, setting{variable: VariableEnabled, instance: &instance, value: "true"})
		}
	}

	attribute := ocpp201.AttributeEnumTypeActual
	var data []ocpp201.SetVariableDataType
	for _, set := range settings {
		row := rows[variableKey(set.variable, set.instance)]
		if row == nil || (row.Mutability != nil && *row.Mutability == "ReadOnly") {
			continue
		}
		value := set.value
		if set.text && row.MaxLimit != nil && *row.MaxLimit >= 1 {
			value = Cut(value, int(*row.MaxLimit))
		}
		if row.Value != nil && (*row.Value == value || (!set.text && strings.EqualFold(*row.Value, value))) {
			continue
		}
		data = append(data, ocpp201.SetVariableDataType{
			AttributeType:  &attribute,
			AttributeValue: value,
			Component:      ocpp201.ComponentType{Name: Component},
			Variable:       ocpp201.VariableType{Name: set.variable, Instance: set.instance},
		})
	}

	per := devicemodel.ItemsPerMessage(ctx, s.Store, stationKey, "SetVariables")
	for start := 0; start < len(data); start += per {
		payload, err := json.Marshal(&ocpp201.SetVariablesRequestJson{SetVariableData: data[start:min(start+per, len(data))]})
		if err != nil {
			return fmt.Errorf("building the SetVariables of the TariffCostCtrlr of %s: %w", stationKey, err)
		}
		actor := Actor
		cmd, err := s.Commands.Enqueue(ctx, &store.Command{
			OrgId: orgId, StationKey: stationKey, OcppVersion: string(transport.OcppVersion201), Action: "SetVariables",
			Payload: payload, Actor: &actor,
		})
		if err != nil {
			return fmt.Errorf("queueing the SetVariables of the TariffCostCtrlr of %s: %w", stationKey, err)
		}
		slog.Info("configuring the TariffCostCtrlr of a charge station", "chargeStationId", stationKey, "commandId", cmd.Id)
	}
	return nil
}

// currency is the currency of the tariffs of the connectors of the station (the tariff
// that the Selector selects at each connector of the asset model without a token, and the
// default tariff). When they differ it is the currency of the default tariff of the
// tenant, or "" when there is none; "" leaves the currency of the station as it is.
func (s *Service) currency(ctx context.Context, orgId, stationKey string, fallback *store.TariffVersion) (string, error) {
	currencies := map[string]bool{}
	if fallback != nil {
		currencies[fallback.Currency] = true
	}
	evses, err := s.Store.ListAssetEvsesForStation(ctx, stationKey)
	if err != nil && !errors.Is(err, store.ErrNotImplemented) {
		return "", fmt.Errorf("listing the connectors of %s: %w", stationKey, err)
	}
	for _, evse := range evses {
		for _, c := range evse.Connectors {
			choice, err := s.selectTariff(ctx, orgId, stationKey, evse.OcppEvseId, c.OcppConnectorId, "")
			if err != nil {
				return "", err
			}
			v, err := s.version(ctx, choice)
			if err != nil {
				return "", err
			}
			if v != nil {
				currencies[v.Currency] = true
			}
		}
	}
	switch len(currencies) {
	case 0:
		return "", nil
	case 1:
		for currency := range currencies {
			return currency, nil
		}
	}
	currency, err := s.tenantDefaultCurrency(ctx, orgId)
	if err != nil {
		return "", err
	}
	if currency == "" {
		slog.Warn("the tariffs of the connectors of a charge station have different currencies and the tenant has no default tariff, its currency is left as it is",
			"chargeStationId", stationKey)
		return "", nil
	}
	slog.Warn("the tariffs of the connectors of a charge station have different currencies, it gets the currency of the default tariff of the tenant",
		"chargeStationId", stationKey, "currency", currency)
	return currency, nil
}

// tenantDefaultCurrency is the currency of the default tariff of the tenant of the org;
// "" when it has none.
func (s *Service) tenantDefaultCurrency(ctx context.Context, orgId string) (string, error) {
	if s.Selector.Tenants == nil {
		return "", nil
	}
	cfg, err := s.Selector.Tenants.ConfigForOrg(ctx, orgId)
	if err != nil {
		return "", fmt.Errorf("reading the config of the tenant of org %s: %w", orgId, err)
	}
	ref := cfg.DefaultTariff()
	if ref == "" {
		return "", nil
	}
	tariff, err := s.Store.LookupTariff(ctx, ref)
	if err != nil {
		return "", fmt.Errorf("reading the default tariff of the tenant of org %s: %w", orgId, err)
	}
	if tariff == nil || tariff.DeletedAt != nil || tariff.Current == nil || !strings.EqualFold(tariff.OrgId, orgId) {
		return "", nil
	}
	return tariff.Current.Currency, nil
}

// showIdleTariff sends the text of the default tariff of a station whose device model has
// no TariffCostCtrlr as the display message IdleDisplayMessageId, shown while the station
// is idle, when IdleDisplay is on and the device model of the station is known. A message
// with that id and text that is pending or accepted is not sent again.
func (s *Service) showIdleTariff(ctx context.Context, orgId, stationKey string) error {
	if !s.IdleDisplay {
		return nil
	}
	if _, rows, err := s.Store.ListDeviceModelVariables(ctx, stationKey, store.DeviceModelFilter{Limit: 1}); err != nil || rows == 0 {
		return err
	}
	v, err := s.defaultTariff(ctx, orgId, stationKey)
	if err != nil || v == nil {
		return err
	}
	text := TariffText(v, nil)
	if text.Content == "" {
		return nil
	}
	stored, err := s.Store.GetDisplayMessage(ctx, stationKey, s.IdleDisplayMessageId)
	if err != nil {
		return fmt.Errorf("reading display message %d of %s: %w", s.IdleDisplayMessageId, stationKey, err)
	}
	if stored != nil {
		status := stored.Normalized().SyncStatus
		if stored.Message.Content == text.Content && (status == store.DisplayMessagePending || status == store.DisplayMessageAccepted) &&
			!stored.MissingOnStation {
			return nil
		}
	}
	actor := Actor
	state := store.MessageStateIdle
	cmd, err := displaymessages.Send(ctx, s.Store, s.Commands, &store.Command{OrgId: orgId, StationKey: stationKey, Actor: &actor},
		&store.DisplayMessage{
			Id:       s.IdleDisplayMessageId,
			OrgId:    orgId,
			Priority: store.MessagePriorityNormalCycle,
			State:    &state,
			Message:  store.MessageContent{Content: text.Content, Language: text.Language, Format: store.MessageFormatUTF8},
		})
	if err != nil {
		return fmt.Errorf("sending the idle tariff display message to %s: %w", stationKey, err)
	}
	slog.Info("showing the tariff on a charge station while it is idle", "chargeStationId", stationKey, "commandId", cmd.Id)
	return nil
}

// SyncStationInBackground runs SyncStationTariffConfig for the station without holding up
// the caller: it is not cancelled with ctx, and what fails is logged.
func (s *Service) SyncStationInBackground(ctx context.Context, stationKey string) {
	if s == nil || s.Commands == nil {
		return
	}
	go s.syncLogged(context.WithoutCancel(ctx), stationKey)
}

// SyncOrgInBackground runs SyncStationTariffConfig for every OCPP 2.0.1 station of the
// org, as SyncStationInBackground does.
func (s *Service) SyncOrgInBackground(ctx context.Context, orgId string) {
	if s == nil || s.Commands == nil {
		return
	}
	ctx = context.WithoutCancel(ctx)
	go func() {
		defer func() {
			if r := recover(); r != nil {
				slog.Error("configuring the TariffCostCtrlr of the charge stations of an org panicked", "orgId", orgId, "panic", r)
			}
		}()
		if err := s.syncOrg(ctx, orgId); err != nil {
			slog.Warn("configuring the TariffCostCtrlr of the charge stations of an org", "orgId", orgId, "err", err)
		}
	}()
}

// syncOrg configures the OCPP 2.0.1 stations of the org.
//
// shortcut: one station after the other in one goroutine; move it to a job with a few
// workers when an org has thousands of OCPP 2.0.1 stations.
func (s *Service) syncOrg(ctx context.Context, orgId string) error {
	page := store.PageRequest{Limit: store.MaxPageLimit}
	for {
		stations, next, err := s.Store.ListChargeStations(ctx, store.ChargeStationFilter{OrgIds: []string{orgId}, Page: page})
		if err != nil {
			return fmt.Errorf("listing the charge stations of org %s: %w", orgId, err)
		}
		for _, cs := range stations {
			if cs.Runtime != nil && cs.Runtime.OcppVersion == "2.0.1" {
				s.syncLogged(ctx, cs.StationKey)
			}
		}
		if next == "" {
			return nil
		}
		page.Cursor = next
	}
}

func (s *Service) syncLogged(ctx context.Context, stationKey string) {
	defer func() {
		if r := recover(); r != nil {
			slog.Error("configuring the TariffCostCtrlr of a charge station panicked", "chargeStationId", stationKey, "panic", r)
		}
	}()
	if err := s.SyncStationTariffConfig(ctx, stationKey); err != nil {
		slog.Warn("configuring the TariffCostCtrlr of a charge station", "chargeStationId", stationKey, "err", err)
	}
}
