// SPDX-License-Identifier: Apache-2.0

package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/go-chi/render"
	openapi_types "github.com/oapi-codegen/runtime/types"
	"golang.org/x/exp/slog"

	"github.com/thoughtworks/maeve-csms/manager/assets"
	"github.com/thoughtworks/maeve-csms/manager/events"
	"github.com/thoughtworks/maeve-csms/manager/money"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/tariffs"
	"github.com/thoughtworks/maeve-csms/manager/tenancy"
)

// errorPreconditionRequired starts the error of the answer to a change that must name
// the version that it changes and does not.
const errorPreconditionRequired = "precondition_required"

const (
	// maxTariffNameLength is the most characters of the name of a tariff and of a token
	// group.
	maxTariffNameLength = 255
	// maxTariffOcpiIdLength is the length of an OCPI id (CiString(36)).
	maxTariffOcpiIdLength = 36
	// internalCountryCode is the country code of a party that is an internal identity of
	// a tenant, not a party of OCPI.
	internalCountryCode = "XX"
	// roleCpo is the role of a party that operates charge stations.
	roleCpo = "CPO"
)

// maxTariffPriceLimit is the limit of the minimum and the maximum price of a tariff, which
// must stay below it: PostgreSQL keeps them with ten digits before the decimal point.
const maxTariffPriceLimit = money.Amount(10_000_000_000 * 10_000)

// errTariffsNotAvailable answers a tariff operation of a manager whose storage engine
// does not keep tariffs.
var errTariffsNotAvailable = &ErrResponse{
	HTTPStatusCode: http.StatusNotImplemented,
	StatusText:     http.StatusText(http.StatusNotImplemented),
	ErrorText:      "the storage engine of the manager does not keep tariffs",
}

// renderTariffError answers a tariff operation that failed with err.
func renderTariffError(w http.ResponseWriter, r *http.Request, err error) {
	if errors.Is(err, store.ErrNotImplemented) {
		_ = render.Render(w, r, errTariffsNotAvailable)
		return
	}
	renderAssetError(w, r, "tariff", err)
}

// snakeName is a name in snake_case, as the fields of a stored tariff version are named.
var snakeName = regexp.MustCompile(`[a-z0-9]+(?:_[a-z0-9]+)+`)

// camelNames returns the text with its names in snake_case written in camelCase, as the
// API names the fields of a tariff: "elements[0].price_components[1].step_size" is
// "elements[0].priceComponents[1].stepSize".
func camelNames(text string) string {
	return snakeName.ReplaceAllStringFunc(text, func(name string) string {
		parts := strings.Split(name, "_")
		for i := 1; i < len(parts); i++ {
			parts[i] = strings.ToUpper(parts[i][:1]) + parts[i][1:]
		}
		return strings.Join(parts, "")
	})
}

// tariffInvalid returns the fields of a tariff version that break a rule of the tariffs
// with the names that the API gives them. A reason that starts with a value of the
// request, in quotes, is left as it is.
func tariffInvalid(invalid []tariffs.ValidationError) []assets.ValidationError {
	out := make([]assets.ValidationError, len(invalid))
	for i, e := range invalid {
		reason := e.Reason
		if !strings.HasPrefix(reason, `"`) {
			reason = camelNames(reason)
		}
		out[i] = assets.ValidationError{Field: camelNames(e.Field), Reason: reason}
	}
	return out
}

// lookupTariff returns the tariff, with its current version, when it exists and the
// caller may reach its org, and otherwise the answer (404) as the error. A deleted tariff
// is returned.
func (s *Server) lookupTariff(ctx context.Context, p *tenancy.Principal, tariffId string) (*store.Tariff, error) {
	tariff, err := s.store.LookupTariff(ctx, tariffId)
	if err != nil {
		return nil, fmt.Errorf("look up tariff %s: %w", tariffId, err)
	}
	if tariff == nil {
		return nil, answerWith(ErrNotFound)
	}
	if err := s.visible(ctx, p, tariff.OrgId); err != nil {
		return nil, err
	}
	return tariff, nil
}

// emitTariffUpdated stores the tariff.updated event of a change of the tariff in the
// store transaction of ctx. Its actor is the caller (ActorMiddleware).
func (s *Server) emitTariffUpdated(ctx context.Context, tariff *store.Tariff, change string) error {
	err := s.events.Emit(ctx, events.Event{
		Type:         events.TypeTariffUpdated,
		OrgId:        tariff.OrgId,
		ResourceType: events.ResourceTariff,
		ResourceId:   tariff.Id,
		Data: events.TariffUpdatedData{
			TariffId: tariff.Id,
			OcpiId:   tariff.OcpiId,
			PartyRef: tariff.PartyRef,
			Version:  tariff.CurrentVersion,
			Change:   change,
		},
	})
	if err != nil {
		return fmt.Errorf("emit %s: %w", events.TypeTariffUpdated, err)
	}
	return nil
}

// publishesTariffs reports whether the party is a party of the tenant of the org that can
// have tariffs: a party that operates charge stations (CPO), or an internal identity of
// the tenant. The party of an org that is not a tenant here cannot be checked and is
// taken as it is.
func (s *Server) publishesTariffs(ctx context.Context, orgId, partyRef string) (bool, error) {
	tenant, err := s.store.GetTenant(ctx, orgId)
	if err != nil {
		return false, fmt.Errorf("look up the tenant of org %s: %w", orgId, err)
	}
	if tenant == nil {
		return true, nil
	}
	for _, party := range tenant.Parties {
		if party.Id == partyRef {
			return strings.EqualFold(party.Role, roleCpo) || strings.EqualFold(party.CountryCode, internalCountryCode), nil
		}
	}
	return false, nil
}

// checkTariffName returns the rule that the name of a tariff, or of a token group, breaks.
func checkTariffName(name string) []assets.ValidationError {
	switch {
	case strings.TrimSpace(name) == "":
		return []assets.ValidationError{{Field: "name", Reason: "is required"}}
	case utf8.RuneCountInString(name) > maxTariffNameLength:
		return []assets.ValidationError{{Field: "name", Reason: fmt.Sprintf("must not be longer than %d characters", maxTariffNameLength)}}
	}
	return nil
}

// checkNewTariff returns the fields of a new tariff, without its version, that break a
// rule.
func (s *Server) checkNewTariff(ctx context.Context, tariff *store.Tariff, givenOcpiId *string) ([]assets.ValidationError, error) {
	invalid := checkTariffName(tariff.Name)
	if tariff.PartyRef == "" {
		invalid = append(invalid, assets.ValidationError{Field: "partyRef", Reason: "is required"})
	} else {
		publishes, err := s.publishesTariffs(ctx, tariff.OrgId, tariff.PartyRef)
		if err != nil {
			return nil, err
		}
		if !publishes {
			invalid = append(invalid, assets.ValidationError{Field: "partyRef", Reason: "is not a CPO party of the tenant of the org"})
		}
	}
	if givenOcpiId != nil && !isOcpiId(*givenOcpiId) {
		invalid = append(invalid, assets.ValidationError{
			Field:  "ocpiId",
			Reason: fmt.Sprintf("must have 1 to %d printable ASCII characters", maxTariffOcpiIdLength),
		})
	}
	return invalid, nil
}

// isOcpiId reports whether the text can be an OCPI id (CiString(36)): 1 to 36 printable
// ASCII characters.
func isOcpiId(id string) bool {
	if id == "" || len(id) > maxTariffOcpiIdLength {
		return false
	}
	for _, c := range []byte(id) {
		if c < 0x20 || c > 0x7e {
			return false
		}
	}
	return true
}

// checkTariffVersion returns the fields of a tariff version of a request that break a
// rule: those that reading the request found, then those of the rules of the tariffs. It
// brings the version into the form in which it is stored.
func checkTariffVersion(version *store.TariffVersion, found []assets.ValidationError) []assets.ValidationError {
	invalid := append(slices.Clone(found), tariffInvalid(tariffs.Validate(version))...)
	for _, limit := range []struct {
		field string
		price *money.Price
	}{{"minPrice", version.MinPrice}, {"maxPrice", version.MaxPrice}} {
		if limit.price == nil {
			continue
		}
		// the limit is a whole number
		reason := "must be below " + strconv.FormatInt(int64(maxTariffPriceLimit)/10_000, 10)
		if limit.price.ExclVat >= maxTariffPriceLimit {
			invalid = append(invalid, assets.ValidationError{Field: limit.field + ".exclVat", Reason: reason})
		}
		if limit.price.InclVat >= maxTariffPriceLimit {
			invalid = append(invalid, assets.ValidationError{Field: limit.field + ".inclVat", Reason: reason})
		}
	}
	return invalid
}

// versionAuthor names who makes a tariff version: the subject of the caller, followed by
// ";act=" and whoever acts as the subject when somebody does.
func versionAuthor(p *tenancy.Principal) string {
	if actor := commandActor(p); actor != nil {
		return *actor
	}
	return ""
}

// ListTariffs answers a page of the tariffs of the orgs that the caller may reach.
func (s *Server) ListTariffs(w http.ResponseWriter, r *http.Request, params ListTariffsParams) {
	p, ok := s.caller(w, r)
	if !ok {
		return
	}
	limit, ok := pageLimit(w, r, params.Limit)
	if !ok {
		return
	}
	filter := store.TariffFilter{
		PartyRef: params.PartyRef,
		Query:    params.Q,
		Page:     store.PageRequest{Limit: limit},
	}
	if params.Cursor != nil {
		filter.Page.Cursor = *params.Cursor
	}
	if params.IncludeDeleted != nil {
		filter.IncludeDeleted = *params.IncludeDeleted
	}
	if params.Type != nil {
		tariffType := store.TariffType(*params.Type)
		if !slices.Contains(tariffTypes, tariffType) {
			_ = render.Render(w, r, ErrInvalidRequest(fmt.Errorf("type %q is not a type of a tariff", *params.Type)))
			return
		}
		filter.Type = &tariffType
	}
	var err error
	if filter.OrgIds, err = s.scoper.OrgIds(r.Context(), p); err != nil {
		renderScopeError(w, r, err)
		return
	}

	found, next, err := s.store.ListTariffs(r.Context(), filter)
	if errors.Is(err, store.ErrInvalidCursor) {
		_ = render.Render(w, r, ErrInvalidRequest(errors.New("cursor is not the nextCursor of a page")))
		return
	}
	if err != nil {
		renderTariffError(w, r, fmt.Errorf("list tariffs: %w", err))
		return
	}

	page := TariffPage{Items: make([]Tariff, len(found))}
	for i, tariff := range found {
		page.Items[i] = apiTariff(tariff)
	}
	if next != "" {
		page.NextCursor = &next
	}
	render.JSON(w, r, page)
}

// tariffTypes are the types that a tariff can have.
var tariffTypes = []store.TariffType{
	store.TariffTypeAdHocPayment, store.TariffTypeProfileCheap, store.TariffTypeProfileFast,
	store.TariffTypeProfileGreen, store.TariffTypeRegular,
}

// CreateTariff creates a tariff of the requested org, or of the org of the caller, with
// the content of the body as its first version.
func (s *Server) CreateTariff(w http.ResponseWriter, r *http.Request) {
	in := new(TariffInput)
	if !decodeBody(w, r, in) {
		return
	}
	orgId, ok := s.targetOrg(w, r, in.OrgId)
	if !ok {
		return
	}
	p, ok := s.caller(w, r)
	if !ok {
		return
	}

	tariff := &store.Tariff{OrgId: orgId, PartyRef: in.PartyRef, Name: in.Name}
	if in.OcpiId != nil {
		tariff.OcpiId = *in.OcpiId
	}
	version, found := storeTariffVersion(tariffContent(in))
	version.CreatedBy = versionAuthor(p)
	err := s.store.RunInTx(r.Context(), func(ctx context.Context) error {
		invalid, err := s.checkNewTariff(ctx, tariff, in.OcpiId)
		if err != nil {
			return err
		}
		if err := validation(nil, append(invalid, checkTariffVersion(version, found)...)...); err != nil {
			return err
		}
		if err := s.store.CreateTariff(ctx, tariff, version); err != nil {
			if errors.Is(err, store.ErrAlreadyExists) {
				return answerWith(ErrConflict(errorAlreadyExists + ": the party already has a tariff with this ocpiId"))
			}
			return fmt.Errorf("create a tariff: %w", err)
		}
		return s.emitTariffUpdated(ctx, tariff, events.TariffChangeCreated)
	})
	if err != nil {
		renderTariffError(w, r, err)
		return
	}

	w.Header().Set("Location", BasePath+"/tariffs/"+tariff.Id)
	renderTariff(w, r, http.StatusCreated, tariff)
}

// GetTariff answers the tariff with its current version.
func (s *Server) GetTariff(w http.ResponseWriter, r *http.Request, tariffId openapi_types.UUID) {
	p, ok := s.caller(w, r)
	if !ok {
		return
	}
	tariff, err := s.lookupTariff(r.Context(), p, tariffId.String())
	if err != nil {
		renderTariffError(w, r, err)
		return
	}
	renderTariff(w, r, http.StatusOK, tariff)
}

// CreateTariffVersion stores the body as the next version of the tariff. The request must
// name the current version of the tariff (If-Match).
func (s *Server) CreateTariffVersion(w http.ResponseWriter, r *http.Request, tariffId openapi_types.UUID, params CreateTariffVersionParams) {
	p, ok := s.caller(w, r)
	if !ok {
		return
	}
	in := new(TariffVersionInput)
	if !decodeBody(w, r, in) {
		return
	}
	version, found := storeTariffVersion(in)
	version.CreatedBy = versionAuthor(p)

	var tariff *store.Tariff
	err := s.store.RunInTx(r.Context(), func(ctx context.Context) error {
		current, err := s.lookupTariff(ctx, p, tariffId.String())
		if err != nil {
			return err
		}
		if current.DeletedAt != nil {
			// a deleted tariff takes no new version
			return answerWith(ErrNotFound)
		}
		if err := s.writable(ctx, current.OrgId); err != nil {
			return err
		}
		if params.IfMatch == nil {
			return answerWith(ErrPreconditionRequired(errorPreconditionRequired +
				`: If-Match must name the current version of the tariff, as "` + strconv.Itoa(current.CurrentVersion) + `", or be *`))
		}
		match, err := parseIfMatch(params.IfMatch)
		if err != nil {
			return answerWith(ErrInvalidRequest(err))
		}
		if err := match.check("tariff", int64(current.CurrentVersion)); err != nil {
			return err
		}
		if err := validation(nil, checkTariffVersion(version, found)...); err != nil {
			return err
		}
		// a version that another request stored since the read is a version conflict
		if err := s.store.AddTariffVersion(ctx, current.Id, current.CurrentVersion, version); err != nil {
			return fmt.Errorf("add a version to tariff %s: %w", current.Id, err)
		}
		if tariff, err = s.store.LookupTariff(ctx, current.Id); err != nil {
			return fmt.Errorf("look up tariff %s: %w", current.Id, err)
		}
		if tariff == nil {
			return fmt.Errorf("tariff %s: %w", current.Id, store.ErrNotFound)
		}
		return s.emitTariffUpdated(ctx, tariff, events.TariffChangeVersioned)
	})
	if err != nil {
		renderTariffError(w, r, err)
		return
	}
	// the stations of the org whose texts or currency come from the tariff
	s.syncOrg(r.Context(), tariff.OrgId)
	renderTariff(w, r, http.StatusOK, tariff)
}

// RenameTariff gives the tariff another name.
func (s *Server) RenameTariff(w http.ResponseWriter, r *http.Request, tariffId openapi_types.UUID) {
	p, ok := s.caller(w, r)
	if !ok {
		return
	}
	in := new(TariffRename)
	if !decodeBody(w, r, in) {
		return
	}

	var tariff *store.Tariff
	err := s.store.RunInTx(r.Context(), func(ctx context.Context) error {
		current, err := s.lookupTariff(ctx, p, tariffId.String())
		if err != nil {
			return err
		}
		if current.DeletedAt != nil {
			// a deleted tariff takes no new name
			return answerWith(ErrNotFound)
		}
		if err := s.writable(ctx, current.OrgId); err != nil {
			return err
		}
		if err := validation(nil, checkTariffName(in.Name)...); err != nil {
			return err
		}
		if err := s.store.RenameTariff(ctx, current.Id, in.Name); err != nil {
			return fmt.Errorf("rename tariff %s: %w", current.Id, err)
		}
		if tariff, err = s.store.LookupTariff(ctx, current.Id); err != nil {
			return fmt.Errorf("look up tariff %s: %w", current.Id, err)
		}
		if tariff == nil {
			return fmt.Errorf("tariff %s: %w", current.Id, store.ErrNotFound)
		}
		return s.emitTariffUpdated(ctx, tariff, events.TariffChangeRenamed)
	})
	if err != nil {
		renderTariffError(w, r, err)
		return
	}
	renderTariff(w, r, http.StatusOK, tariff)
}

// DeleteTariff marks a tariff that nothing refers to as deleted. A tariff that is deleted
// already stays as it is.
func (s *Server) DeleteTariff(w http.ResponseWriter, r *http.Request, tariffId openapi_types.UUID) {
	p, ok := s.caller(w, r)
	if !ok {
		return
	}
	err := s.store.RunInTx(r.Context(), func(ctx context.Context) error {
		tariff, err := s.lookupTariff(ctx, p, tariffId.String())
		if err != nil {
			return err
		}
		if err := s.writable(ctx, tariff.OrgId); err != nil {
			return err
		}
		if tariff.DeletedAt != nil {
			return nil
		}
		if err := s.store.DeleteTariff(ctx, tariff.Id); err != nil {
			if errors.Is(err, store.ErrInUse) {
				return answerWith(ErrConflict(errorInUse +
					": a connector, a location, a token group or the default tariff of the tenant refers to the tariff"))
			}
			return fmt.Errorf("delete tariff %s: %w", tariff.Id, err)
		}
		if err := s.emitTariffUpdated(ctx, tariff, events.TariffChangeDeleted); err != nil {
			return err
		}
		err = s.events.Emit(ctx, events.Event{
			Type:         events.TypeTariffDeleted,
			OrgId:        tariff.OrgId,
			ResourceType: events.ResourceTariff,
			ResourceId:   tariff.Id,
			Data:         events.TariffDeletedData{TariffId: tariff.Id, OcpiId: tariff.OcpiId, PartyRef: tariff.PartyRef},
		})
		if err != nil {
			return fmt.Errorf("emit %s: %w", events.TypeTariffDeleted, err)
		}
		return nil
	})
	if err != nil {
		renderTariffError(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// ListTariffVersions answers every version of the tariff, the newest first.
func (s *Server) ListTariffVersions(w http.ResponseWriter, r *http.Request, tariffId openapi_types.UUID) {
	p, ok := s.caller(w, r)
	if !ok {
		return
	}
	tariff, err := s.lookupTariff(r.Context(), p, tariffId.String())
	if err != nil {
		renderTariffError(w, r, err)
		return
	}
	versions, err := s.store.ListTariffVersions(r.Context(), tariff.Id)
	if err != nil {
		renderTariffError(w, r, fmt.Errorf("list the versions of tariff %s: %w", tariff.Id, err))
		return
	}
	out := make([]TariffVersion, len(versions))
	for i, version := range versions {
		out[i] = apiTariffVersion(version)
	}
	render.JSON(w, r, out)
}

// GetTariffVersion answers one version of the tariff.
func (s *Server) GetTariffVersion(w http.ResponseWriter, r *http.Request, tariffId openapi_types.UUID, version int32) {
	p, ok := s.caller(w, r)
	if !ok {
		return
	}
	tariff, err := s.lookupTariff(r.Context(), p, tariffId.String())
	if err != nil {
		renderTariffError(w, r, err)
		return
	}
	found, err := s.store.LookupTariffVersion(r.Context(), tariff.Id, int(version))
	if err != nil {
		renderTariffError(w, r, fmt.Errorf("look up version %d of tariff %s: %w", version, tariff.Id, err))
		return
	}
	if found == nil {
		_ = render.Render(w, r, ErrNotFound)
		return
	}
	render.JSON(w, r, apiTariffVersion(found))
}

// GetTariffOcpi answers the OCPI Tariff that the current version of the tariff is
// published as.
func (s *Server) GetTariffOcpi(w http.ResponseWriter, r *http.Request, tariffId openapi_types.UUID) {
	p, ok := s.caller(w, r)
	if !ok {
		return
	}
	tariff, err := s.lookupTariff(r.Context(), p, tariffId.String())
	if err != nil {
		renderTariffError(w, r, err)
		return
	}
	countryCode, partyId, err := assets.TenantParties{Tenants: s.store}.ResolveParty(r.Context(), tariff.OrgId, tariff.PartyRef)
	if errors.Is(err, store.ErrNotFound) {
		// the party of the tariff is not (or no longer) a party of its tenant
		_ = render.Render(w, r, ErrConflict(errorUnknownParty+": the party of the tariff is not a party of its tenant"))
		return
	}
	if err != nil {
		renderTariffError(w, r, err)
		return
	}
	rendered, err := tariffs.RenderOcpiTariff(tariff, tariff.Current, countryCode, partyId)
	if err != nil {
		slog.Error("rendering a tariff as OCPI", "tariff", tariff.Id, "err", err)
		_ = render.Render(w, r, errInternal)
		return
	}
	render.JSON(w, r, rendered)
}

// renderTariff answers with the tariff and its ETag, which is its current version.
func renderTariff(w http.ResponseWriter, r *http.Request, code int, tariff *store.Tariff) {
	setETag(w, int64(tariff.CurrentVersion))
	render.Status(r, code)
	render.JSON(w, r, apiTariff(tariff))
}

// tariffContent returns the content of a new tariff: what becomes its first version.
func tariffContent(in *TariffInput) *TariffVersionInput {
	return &TariffVersionInput{
		Currency:      in.Currency,
		Type:          in.Type,
		TariffAltText: in.TariffAltText,
		TariffAltUrl:  in.TariffAltUrl,
		MinPrice:      in.MinPrice,
		MaxPrice:      in.MaxPrice,
		StartDateTime: in.StartDateTime,
		EndDateTime:   in.EndDateTime,
		Elements:      in.Elements,
		EnergyMix:     in.EnergyMix,
		IdleDetection: in.IdleDetection,
	}
}

// storeTariffVersion returns the tariff version of a request body, without what the store
// sets, and the fields that cannot be read as a tariff version. The rules of the tariffs
// are not checked here (see checkTariffVersion).
func storeTariffVersion(in *TariffVersionInput) (*store.TariffVersion, []assets.ValidationError) {
	var invalid []assets.ValidationError
	version := &store.TariffVersion{
		Currency:      in.Currency,
		AltText:       []store.DisplayText{},
		AltUrl:        in.TariffAltUrl,
		MinPrice:      storePrice(in.MinPrice),
		MaxPrice:      storePrice(in.MaxPrice),
		StartDateTime: in.StartDateTime,
		EndDateTime:   in.EndDateTime,
		Elements:      make([]store.TariffElement, len(in.Elements)),
	}
	if in.Type != nil {
		tariffType := store.TariffType(*in.Type)
		version.Type = &tariffType
	}
	if in.TariffAltText != nil {
		for _, text := range *in.TariffAltText {
			version.AltText = append(version.AltText, store.DisplayText{Language: text.Language, Text: text.Text})
		}
	}
	// null stands for no energy mix
	if mix := bytes.TrimSpace(in.EnergyMix); len(mix) > 0 && !bytes.Equal(mix, []byte("null")) {
		if isJSONObject(json.RawMessage(mix)) {
			version.EnergyMix = json.RawMessage(mix)
		} else {
			invalid = append(invalid, assets.ValidationError{Field: "energyMix", Reason: "must be a JSON object"})
		}
	}
	if idle := in.IdleDetection; idle != nil {
		version.IdleDetection = &store.IdleDetection{ChargingPowerShare: idle.ChargingPowerShare, MinChargingPowerW: idle.MinChargingPowerW}
	}

	for i, element := range in.Elements {
		components := make([]store.PriceComponent, len(element.PriceComponents))
		for j, component := range element.PriceComponents {
			components[j] = store.PriceComponent{
				Type:         store.PriceComponentType(component.Type),
				Vat:          component.Vat,
				GracePeriodS: component.GracePeriodS,
				PricePerStep: component.PricePerStep,
			}
			switch {
			case component.Price != nil:
				components[j].Price = *component.Price
			case component.PricePerStep == nil:
				// only a price per step says what the price per hour is
				invalid = append(invalid, assets.ValidationError{
					Field:  fmt.Sprintf("elements[%d].priceComponents[%d].price", i, j),
					Reason: "is required, unless the component has a pricePerStep",
				})
			}
			if component.StepSize != nil {
				components[j].StepSize = *component.StepSize
			}
		}
		version.Elements[i] = store.TariffElement{PriceComponents: components, Restrictions: storeTariffRestrictions(element.Restrictions)}
	}
	return version, invalid
}

func storePrice(price *Price) *money.Price {
	if price == nil {
		return nil
	}
	return &money.Price{ExclVat: price.ExclVat, InclVat: price.InclVat}
}

func storeTariffRestrictions(in *TariffRestrictions) *store.TariffRestrictions {
	if in == nil {
		return nil
	}
	out := &store.TariffRestrictions{
		StartTime:   in.StartTime,
		EndTime:     in.EndTime,
		StartDate:   in.StartDate,
		EndDate:     in.EndDate,
		MinKwh:      in.MinKwh,
		MaxKwh:      in.MaxKwh,
		MinCurrent:  in.MinCurrent,
		MaxCurrent:  in.MaxCurrent,
		MinPower:    in.MinPower,
		MaxPower:    in.MaxPower,
		MinDuration: in.MinDuration,
		MaxDuration: in.MaxDuration,
	}
	if in.DayOfWeek != nil {
		for _, day := range *in.DayOfWeek {
			out.DayOfWeek = append(out.DayOfWeek, store.DayOfWeek(day))
		}
	}
	if in.Reservation != nil {
		reservation := store.ReservationRestriction(*in.Reservation)
		out.Reservation = &reservation
	}
	return out
}

// apiTariff is the tariff as the API shows it, with its current version.
func apiTariff(tariff *store.Tariff) Tariff {
	out := Tariff{
		Id:             tariff.Id,
		OrgId:          tariff.OrgId,
		PartyRef:       tariff.PartyRef,
		OcpiId:         tariff.OcpiId,
		Name:           tariff.Name,
		CurrentVersion: tariff.CurrentVersion,
		DeletedAt:      tariff.DeletedAt,
		CreatedAt:      tariff.CreatedAt,
		UpdatedAt:      tariff.UpdatedAt,
	}
	if tariff.Current != nil {
		out.Current = apiTariffVersion(tariff.Current)
	}
	return out
}

// apiTariffVersion is a version of a tariff as the API shows it.
func apiTariffVersion(version *store.TariffVersion) TariffVersion {
	out := TariffVersion{
		TariffId:      version.TariffId,
		Version:       version.Version,
		Currency:      version.Currency,
		TariffAltUrl:  version.AltUrl,
		StartDateTime: version.StartDateTime,
		EndDateTime:   version.EndDateTime,
		Elements:      make([]TariffElement, len(version.Elements)),
		EnergyMix:     version.EnergyMix,
		CreatedAt:     version.CreatedAt,
	}
	if version.Type != nil {
		tariffType := TariffType(*version.Type)
		out.Type = &tariffType
	}
	if len(version.AltText) > 0 {
		texts := make([]TariffDisplayText, len(version.AltText))
		for i, text := range version.AltText {
			texts[i] = TariffDisplayText{Language: text.Language, Text: text.Text}
		}
		out.TariffAltText = &texts
	}
	if version.MinPrice != nil {
		price := apiPrice(*version.MinPrice)
		out.MinPrice = &price
	}
	if version.MaxPrice != nil {
		price := apiPrice(*version.MaxPrice)
		out.MaxPrice = &price
	}
	if idle := version.IdleDetection; idle != nil {
		out.IdleDetection = &TariffIdleDetection{ChargingPowerShare: idle.ChargingPowerShare, MinChargingPowerW: idle.MinChargingPowerW}
	}
	if version.CreatedBy != "" {
		createdBy := version.CreatedBy
		out.CreatedBy = &createdBy
	}
	for i, element := range version.Elements {
		components := make([]TariffPriceComponent, len(element.PriceComponents))
		for j, component := range element.PriceComponents {
			price, stepSize := component.Price, component.StepSize
			components[j] = TariffPriceComponent{
				Type:         TariffPriceComponentType(component.Type),
				Price:        &price,
				Vat:          component.Vat,
				StepSize:     &stepSize,
				GracePeriodS: component.GracePeriodS,
				PricePerStep: component.PricePerStep,
			}
		}
		out.Elements[i] = TariffElement{PriceComponents: components, Restrictions: apiTariffRestrictions(element.Restrictions)}
	}
	return out
}

func apiTariffRestrictions(in *store.TariffRestrictions) *TariffRestrictions {
	if in == nil {
		return nil
	}
	out := &TariffRestrictions{
		StartTime:   in.StartTime,
		EndTime:     in.EndTime,
		StartDate:   in.StartDate,
		EndDate:     in.EndDate,
		MinKwh:      in.MinKwh,
		MaxKwh:      in.MaxKwh,
		MinCurrent:  in.MinCurrent,
		MaxCurrent:  in.MaxCurrent,
		MinPower:    in.MinPower,
		MaxPower:    in.MaxPower,
		MinDuration: in.MinDuration,
		MaxDuration: in.MaxDuration,
	}
	if len(in.DayOfWeek) > 0 {
		days := make([]TariffRestrictionsDayOfWeek, len(in.DayOfWeek))
		for i, day := range in.DayOfWeek {
			days[i] = TariffRestrictionsDayOfWeek(day)
		}
		out.DayOfWeek = &days
	}
	if in.Reservation != nil {
		reservation := TariffRestrictionsReservation(*in.Reservation)
		out.Reservation = &reservation
	}
	return out
}
