// SPDX-License-Identifier: Apache-2.0

package controlplane

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/thoughtworks/maeve-csms/manager/events"
	"github.com/thoughtworks/maeve-csms/manager/ocpi/cpo"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/tenancy"
	"golang.org/x/exp/slog"
)

const (
	// maxTenantDocumentBytes is the largest body of a PUT of a tenant.
	maxTenantDocumentBytes = 1 << 20
	// maxHostnames is how many hostnames a tenant may have.
	maxHostnames = 20
	// maxPathLabels is how deep in the org tree a tenant may be.
	maxPathLabels = 64
	// maxPartyRecordIdLength is the longest id of a party of a tenant, in characters.
	maxPartyRecordIdLength = 64
	// maxPartyNameLength is the longest name of a party, in characters.
	maxPartyNameLength = 100
	// maxPartyURLLength is the longest website or logo URL of a party, in bytes.
	maxPartyURLLength = 255
)

// codePartyCodeTaken answers a tenant whose party has a code (country code and party id)
// that is another party's.
const codePartyCodeTaken = "party_code_taken"

// The names of the fields in the answers to requests that are not valid.
const (
	fieldBody    = "body"
	fieldOrgId   = "org_id"
	fieldPath    = "path"
	fieldParent  = "parent_id"
	fieldConfig  = "config"
	fieldParties = "parties"
)

var (
	pathPattern        = regexp.MustCompile(`^[0-9a-f]{32}(\.[0-9a-f]{32})*$`)
	countryCodePattern = regexp.MustCompile(`^[A-Z]{2}$`)
	partyIdPattern     = regexp.MustCompile(`^[A-Z0-9]{3}$`)
)

// PutTenant creates the tenant or updates it. Nothing reaches the tenant store before
// the whole document was checked.
func (s *Server) PutTenant(w http.ResponseWriter, r *http.Request, orgId OrgId) {
	id, ok := canonicalOrgId(orgId)
	if !ok {
		writeInvalid(w, invalid(fieldOrgId, "must be a UUID"))
		return
	}

	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxTenantDocumentBytes))
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeError(w, http.StatusRequestEntityTooLarge, codeTooLarge)
			return
		}
		writeInvalid(w, invalid(fieldBody, "cannot be read"))
		return
	}
	var doc TenantDocument
	if err := json.Unmarshal(body, &doc); err != nil {
		writeInvalid(w, jsonProblem("", err))
		return
	}
	tenant, problem := tenantFromDocument(id, &doc)
	if problem != nil {
		writeInvalid(w, problem)
		return
	}

	tariffChanged, err := s.putTenant(r.Context(), tenant)
	// also after an error: the store may have written the tenant and failed to say so
	s.invalidate(id)
	if err != nil {
		s.storeError(w, "put tenant", id, err)
		return
	}
	stored, err := s.Tenants.GetTenant(r.Context(), id)
	if err != nil {
		s.storeError(w, "get tenant", id, err)
		return
	}
	if stored == nil {
		writeError(w, http.StatusNotFound, codeTenantNotFound)
		return
	}
	s.requestTenantCA(stored)
	if s.TariffSync != nil && tariffChanged {
		s.TariffSync.SyncOrgInBackground(r.Context(), id)
	}
	// the tenant is stored whatever becomes of its OCPI parties: the platform sends the
	// document again
	if !s.syncOcpiParties(w, r, stored) {
		return
	}
	writeJSON(w, http.StatusOK, tenantState(stored))
}

// syncOcpiParties makes the OCPI parties of the tenant equal to the CPO parties of its
// stored document. When they cannot be, it answers the request and returns false.
func (s *Server) syncOcpiParties(w http.ResponseWriter, r *http.Request, tenant *store.Tenant) bool {
	if s.OcpiParties == nil {
		return true
	}
	err := cpo.SyncTenantParties(r.Context(), s.OcpiParties, tenant)
	var taken *store.OcpiPartyCodeTakenError
	switch {
	case err == nil:
		return true
	case errors.Is(err, store.ErrNotImplemented):
		slog.Debug("control plane: the storage keeps no OCPI parties: the parties of the tenant are not synced", "org", tenant.OrgId)
		return true
	case errors.As(err, &taken):
		writeProblem(w, http.StatusConflict, codePartyCodeTaken, fieldParties, fmt.Sprintf(
			"the code %s of party %s is used by another party: a party of another org, or another party of this tenant that is not retired",
			taken.Code, taken.PartyId))
	case errors.Is(err, store.ErrAlreadyExists):
		writeProblem(w, http.StatusConflict, codeConflict, fieldParties, "the id of a party is the id of a party of another org")
	default:
		slog.Error("control plane: sync the OCPI parties of the tenant", "org", tenant.OrgId, "error", err)
		writeError(w, http.StatusInternalServerError, codeInternal)
	}
	return false
}

// putTenant stores the tenant and reports whether its default tariff changed. The change
// is an event of the same store transaction: whoever tells the locations of the tenant
// about it (the OCPI push consumer) starts from that event, however many they are.
//
// shortcut: the read before the write takes no lock, so of two writes at the same time the
// second can miss that the first changed the default tariff; lock the row when the platform
// sends the documents of one tenant in parallel.
func (s *Server) putTenant(ctx context.Context, tenant *store.Tenant) (changed bool, err error) {
	put := func(ctx context.Context) error {
		before, err := s.Tenants.GetTenant(ctx, tenant.OrgId)
		if err != nil {
			return err
		}
		if err := s.Tenants.PutTenant(ctx, tenant); err != nil {
			return err
		}
		after, err := s.Tenants.GetTenant(ctx, tenant.OrgId)
		if err != nil {
			return err
		}
		from, to := tenantDefaultTariff(before), tenantDefaultTariff(after)
		changed = from != to
		if !changed || s.Events == nil {
			return nil
		}
		err = s.Events.Emit(ctx, events.Event{
			Type:         events.TypeTenantDefaultTariffChanged,
			OrgId:        tenant.OrgId,
			ResourceType: events.ResourceTenant,
			ResourceId:   tenant.OrgId,
			Data:         events.TenantDefaultTariffChangedData{TariffId: nilIfEmpty(to), PreviousTariffId: nilIfEmpty(from)},
		})
		if err != nil {
			return fmt.Errorf("emit %s: %w", events.TypeTenantDefaultTariffChanged, err)
		}
		return nil
	}
	if s.Stations == nil {
		err = put(ctx)
	} else {
		err = s.Stations.RunInTx(ctx, put)
	}
	return changed, err
}

func nilIfEmpty(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

// tenantDefaultTariff is the default tariff in the config of the tenant; "" when there is
// no tenant, when it has none, or when its config cannot be read.
func tenantDefaultTariff(tenant *store.Tenant) string {
	if tenant == nil {
		return ""
	}
	cfg, err := tenancy.ParseConfig(tenant.Config)
	if err != nil {
		return ""
	}
	return cfg.DefaultTariff()
}

// requestTenantCA asks for the CA of a tenant whose config registers its charge stations
// with certificates by default, so that the CA is there when the first of them asks for
// its certificate. The request of the platform is answered already, and whatever becomes
// of the CA changes nothing about it. The config that decides is the stored one: a
// document that was older than the stored one was not stored. The status of the tenant
// is not looked at.
func (s *Server) requestTenantCA(tenant *store.Tenant) {
	if s.TenantCAs == nil {
		return
	}
	cfg, err := tenancy.ParseConfig(tenant.Config)
	if err != nil {
		// a stored config that cannot be read asks for nothing
		return
	}
	if cfg.SecurityProfile() == store.TLSWithClientSideCertificates {
		s.TenantCAs.RequestTenantCA(tenant.OrgId)
	}
}

// SuspendTenant stops the tenant from changing its data through the API. It does not
// touch its charge stations. Like resuming and cancelling, it answers a tenant that is
// being purged or is purged like one that is not there: the store changes nothing.
func (s *Server) SuspendTenant(w http.ResponseWriter, r *http.Request, orgId OrgId) {
	s.setTenantStatus(w, r, orgId, store.TenantStatusSuspended)
}

func (s *Server) ResumeTenant(w http.ResponseWriter, r *http.Request, orgId OrgId) {
	s.setTenantStatus(w, r, orgId, store.TenantStatusActive)
}

// CancelTenant sets the status of the tenant to cancelled: it has ended its contract. As
// with a suspension the tenant cannot change its data through the API any more, and its
// charge stations are not touched: they stay connected, and charging goes on. Nothing is
// deleted.
func (s *Server) CancelTenant(w http.ResponseWriter, r *http.Request, orgId OrgId) {
	s.setTenantStatus(w, r, orgId, store.TenantStatusCancelled)
}

func (s *Server) setTenantStatus(w http.ResponseWriter, r *http.Request, orgId string, status store.TenantStatus) {
	id, ok := canonicalOrgId(orgId)
	if !ok {
		writeInvalid(w, invalid(fieldOrgId, "must be a UUID"))
		return
	}

	// the store decides what becomes of the status in one step: a cancelled tenant that
	// is asked to be suspended stays cancelled, and the answer says what the status is
	found, err := s.Tenants.SetTenantStatus(r.Context(), id, status)
	// also after an error: the store may have changed the status and failed to say so
	s.invalidate(id)
	if err != nil {
		s.storeError(w, "set tenant status", id, err)
		return
	}
	if !found {
		writeError(w, http.StatusNotFound, codeTenantNotFound)
		return
	}
	s.writeTenantState(w, r, id)
}

// GetTenantEntitlements returns the entitlement document that is stored for the tenant.
// It is read from the tenant store, not from a cache: the platform compares it with what
// it sent.
func (s *Server) GetTenantEntitlements(w http.ResponseWriter, r *http.Request, orgId OrgId, params GetTenantEntitlementsParams) {
	id, ok := canonicalOrgId(orgId)
	if !ok {
		writeInvalid(w, invalid(fieldOrgId, "must be a UUID"))
		return
	}

	tenant, err := s.Tenants.GetTenant(r.Context(), id)
	if err != nil {
		s.storeError(w, "get tenant", id, err)
		return
	}
	// a tenant that is being purged or is purged is answered like one that is not there
	if tenant == nil || tenant.Status.Purged() {
		writeError(w, http.StatusNotFound, codeTenantNotFound)
		return
	}

	etag := `"` + strconv.FormatInt(tenant.EntitlementsVersion, 10) + `"`
	w.Header().Set("ETag", etag)
	if params.IfNoneMatch != nil && etagMatches(*params.IfNoneMatch, etag) {
		w.WriteHeader(http.StatusNotModified)
		return
	}

	document := tenant.Entitlements
	if len(document) == 0 {
		document = json.RawMessage(`{}`)
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(document)
}

// etagMatches reports whether one of the entity tags of an If-None-Match header is the
// entity tag of what is stored. Weak and strong tags are the same here.
func etagMatches(candidates []string, etag string) bool {
	for _, candidate := range candidates {
		candidate = strings.TrimSpace(candidate)
		if candidate == "*" || strings.TrimPrefix(candidate, "W/") == etag {
			return true
		}
	}
	return false
}

func (s *Server) invalidate(orgId string) {
	if s.Resolver != nil {
		s.Resolver.Invalidate(orgId)
	}
}

// writeTenantState answers with the state of the tenant as it is stored, and returns the
// tenant. It returns nil when it answered with an error instead.
func (s *Server) writeTenantState(w http.ResponseWriter, r *http.Request, orgId string) *store.Tenant {
	tenant, err := s.Tenants.GetTenant(r.Context(), orgId)
	if err != nil {
		s.storeError(w, "get tenant", orgId, err)
		return nil
	}
	if tenant == nil {
		writeError(w, http.StatusNotFound, codeTenantNotFound)
		return nil
	}
	writeJSON(w, http.StatusOK, tenantState(tenant))
	return tenant
}

func tenantState(tenant *store.Tenant) TenantState {
	return TenantState{
		OrgId:               tenant.OrgId,
		Status:              TenantStateStatus(tenant.Status),
		EntitlementsVersion: tenant.EntitlementsVersion,
		ConfigVersion:       tenant.ConfigVersion,
		UpdatedAt:           tenant.UpdatedAt,
	}
}

// storeError answers a request that the tenant store refused or failed. What the store
// said only goes to the log.
func (s *Server) storeError(w http.ResponseWriter, action, orgId string, err error) {
	switch {
	case errors.Is(err, store.ErrTenantPurged):
		writeProblem(w, http.StatusConflict, codeTenantPurged, "", "the tenant is being purged or is purged: it is not provisioned again")
	case errors.Is(err, store.ErrTenantImmutable):
		writeError(w, http.StatusConflict, codeImmutableField)
	case errors.Is(err, store.ErrTenantConflict):
		writeError(w, http.StatusConflict, codeConflict)
	case errors.Is(err, store.ErrNotImplemented):
		writeError(w, http.StatusNotImplemented, codeNotImplemented)
	default:
		slog.Error("control plane: "+action, "org", orgId, "error", err)
		writeError(w, http.StatusInternalServerError, codeInternal)
	}
}

// canonicalOrgId returns the lowercase form of an org id. Only the form of 36
// characters with hyphens is an org id, in any case.
func canonicalOrgId(orgId string) (string, bool) {
	if len(orgId) != 36 {
		return "", false
	}
	id, err := uuid.Parse(orgId)
	if err != nil {
		return "", false
	}
	return id.String(), true
}

// tenantFromDocument checks the document that the platform sent for the org and returns
// the tenant to store, or the first field that is not valid.
func tenantFromDocument(orgId string, doc *TenantDocument) (*store.Tenant, *invalidField) {
	if !pathPattern.MatchString(doc.Path) {
		return nil, invalid(fieldPath, "must be the labels of the orgs from the root to the tenant, separated by dots")
	}
	labels := strings.Split(doc.Path, ".")
	if len(labels) > maxPathLabels {
		return nil, invalid(fieldPath, fmt.Sprintf("must not have more than %d labels", maxPathLabels))
	}
	if labels[len(labels)-1] != store.OrgPathLabel(orgId) {
		return nil, invalid(fieldPath, "the last label must be the org of the tenant")
	}
	seen := make(map[string]bool, len(labels))
	for _, label := range labels {
		if seen[label] {
			return nil, invalid(fieldPath, "must not name an org twice")
		}
		seen[label] = true
	}

	var parentId *string
	if doc.ParentId != nil {
		parent, ok := canonicalOrgId(*doc.ParentId)
		if !ok {
			return nil, invalid(fieldParent, "must be a UUID")
		}
		if len(labels) < 2 || labels[len(labels)-2] != store.OrgPathLabel(parent) {
			return nil, invalid(fieldParent, "must be the org of the label before the last one of the path")
		}
		parentId = &parent
	} else if len(labels) > 1 {
		return nil, invalid(fieldParent, "is required when the path has more than one label")
	}

	if doc.Hostnames == nil {
		return nil, invalid(tenancy.IdentityFieldHostnames, "is required")
	}
	if len(doc.Hostnames) > maxHostnames {
		return nil, invalid(tenancy.IdentityFieldHostnames, fmt.Sprintf("must not have more than %d entries", maxHostnames))
	}
	if err := tenancy.ValidateTenantIdentity(doc.Slug, doc.OrgKey, doc.Hostnames); err != nil {
		var identityError *tenancy.IdentityError
		if errors.As(err, &identityError) {
			return nil, invalid(identityError.Field, identityError.Error())
		}
		return nil, invalid(fieldBody, "the slug, the org key or a hostname is not valid")
	}

	parties := []store.TenantParty{}
	if doc.Parties != nil {
		for i, party := range *doc.Parties {
			field := fmt.Sprintf("parties[%d].", i)
			switch {
			case !validPartyRecordId(party.Id):
				return nil, invalid(field+"id", fmt.Sprintf("must be 1 to %d characters, without control characters", maxPartyRecordIdLength))
			case party.Role != TenantPartyRoleCPO && party.Role != TenantPartyRoleEMSP:
				return nil, invalid(field+"role", "must be CPO or EMSP")
			case !countryCodePattern.MatchString(party.CountryCode):
				return nil, invalid(field+"country_code", "must match "+countryCodePattern.String())
			case !partyIdPattern.MatchString(party.PartyId):
				return nil, invalid(field+"party_id", "must match "+partyIdPattern.String())
			case party.Name != nil && !validPartyName(*party.Name):
				return nil, invalid(field+"name", fmt.Sprintf("must be 1 to %d characters, without control characters", maxPartyNameLength))
			case party.Website != nil && !validPartyURL(*party.Website):
				return nil, invalid(field+"website", fmt.Sprintf("must be an absolute http or https URL of at most %d characters", maxPartyURLLength))
			case party.LogoUrl != nil && !validPartyURL(*party.LogoUrl):
				return nil, invalid(field+"logo_url", fmt.Sprintf("must be an absolute http or https URL of at most %d characters", maxPartyURLLength))
			case party.Status != nil && *party.Status != TenantPartyStatusActive && *party.Status != TenantPartyStatusDraft &&
				*party.Status != TenantPartyStatusRetired:
				return nil, invalid(field+"status", "must be active, draft or retired")
			}
			parties = append(parties, store.TenantParty{
				Id:          party.Id,
				Role:        string(party.Role),
				CountryCode: party.CountryCode,
				PartyId:     party.PartyId,
				Name:        deref(party.Name),
				Website:     deref(party.Website),
				LogoUrl:     deref(party.LogoUrl),
				Status:      string(deref(party.Status)),
			})
		}
	}

	entitlementsVersion, entitlements, problem := versionedDocument("entitlements", doc.Entitlements)
	if problem != nil {
		return nil, problem
	}
	if entitlements != nil {
		// an entitlement document that names an org was made for that org
		var owner struct {
			OrgId *string `json:"org_id"`
		}
		if err := json.Unmarshal(entitlements, &owner); err != nil {
			return nil, jsonProblem("entitlements", err)
		}
		if owner.OrgId != nil {
			if id, ok := canonicalOrgId(*owner.OrgId); !ok || id != orgId {
				return nil, invalid("entitlements.org_id", "must be the org of the tenant")
			}
		}
	}
	configVersion, config, problem := versionedDocument(fieldConfig, doc.Config)
	if problem != nil {
		return nil, problem
	}
	if config != nil {
		// also a config that is older than the stored one, which the store will ignore
		if err := tenancy.ValidateConfig(config); err != nil {
			return nil, invalidConfig(err)
		}
	}

	return &store.Tenant{
		OrgId:               orgId,
		ParentId:            parentId,
		Path:                doc.Path,
		Slug:                doc.Slug,
		OrgKey:              doc.OrgKey,
		Hostnames:           doc.Hostnames,
		Parties:             parties,
		EntitlementsVersion: entitlementsVersion,
		Entitlements:        entitlements,
		ConfigVersion:       configVersion,
		Config:              config,
	}, nil
}

// invalidConfig turns what the schema of the tenant config refused into the answer:
// every setting that is wrong, below "config".
func invalidConfig(err error) *invalidField {
	problem := &invalidField{field: fieldConfig, message: "does not fit the schema of the tenant config", code: codeInvalidConfig}
	var configError *tenancy.ConfigError
	if !errors.As(err, &configError) || len(configError.Problems) == 0 {
		return problem
	}
	for _, p := range configError.Problems {
		field := fieldConfig
		if p.Field != "" {
			field += "." + p.Field
		}
		problem.details = append(problem.details, ErrorDetail{Field: field, Message: p.Message})
	}
	problem.field, problem.message = problem.details[0].Field, problem.details[0].Message
	return problem
}

// versionedDocument checks a document that is stored as the platform sent it: it must be
// a JSON object with a version that is not negative. A document that was not sent is
// the empty document at version 0.
func versionedDocument(field string, raw *json.RawMessage) (int64, json.RawMessage, *invalidField) {
	if raw == nil {
		return 0, nil, nil
	}
	var header struct {
		Version *int64 `json:"version"`
	}
	if err := json.Unmarshal(*raw, &header); err != nil {
		return 0, nil, jsonProblem(field, err)
	}
	if header.Version == nil {
		return 0, nil, invalid(field+".version", "is required")
	}
	if *header.Version < 0 {
		return 0, nil, invalid(field+".version", "must not be negative")
	}
	if containsNUL(*raw) {
		return 0, nil, invalid(field, "must not contain the character U+0000")
	}
	return *header.Version, *raw, nil
}

// containsNUL reports whether a string or a key of a valid JSON document has the
// character U+0000, which the PostgreSQL storage cannot keep.
func containsNUL(document []byte) bool {
	if !bytes.Contains(document, []byte(`\u0000`)) {
		return false
	}
	decoder := json.NewDecoder(bytes.NewReader(document))
	for {
		token, err := decoder.Token()
		if err != nil {
			return false
		}
		if text, ok := token.(string); ok && strings.ContainsRune(text, 0) {
			return true
		}
	}
}

func validPartyName(name string) bool {
	return name != "" && utf8.RuneCountInString(name) <= maxPartyNameLength && !strings.ContainsFunc(name, unicode.IsControl)
}

// validPartyURL reports an absolute http or https URL with a host, as OCPI shows it to the
// peers.
func validPartyURL(raw string) bool {
	if raw == "" || len(raw) > maxPartyURLLength || strings.ContainsFunc(raw, unicode.IsControl) {
		return false
	}
	u, err := url.Parse(raw)
	return err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Host != "" && u.User == nil
}

func deref[T any](p *T) T {
	var zero T
	if p == nil {
		return zero
	}
	return *p
}

func validPartyRecordId(id string) bool {
	if id == "" || utf8.RuneCountInString(id) > maxPartyRecordIdLength {
		return false
	}
	return !strings.ContainsFunc(id, unicode.IsControl)
}

// jsonProblem turns an error of the JSON decoder into the field that is not valid.
// field is where the decoded document is in the request, "" for the body itself.
func jsonProblem(field string, err error) *invalidField {
	var typeError *json.UnmarshalTypeError
	if errors.As(err, &typeError) {
		name := typeError.Field
		switch {
		case field != "" && name != "":
			name = field + "." + name
		case field != "":
			name = field
		case name == "":
			name = fieldBody
		}
		return invalid(name, "has the wrong JSON type")
	}
	if field == "" {
		field = fieldBody
	}
	return invalid(field, "must be a JSON document")
}
