// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/go-chi/render"
	openapi_types "github.com/oapi-codegen/runtime/types"

	"github.com/thoughtworks/maeve-csms/manager/assets"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/tenancy"
)

// errTokenGroupsNotAvailable answers a token group operation of a manager whose storage
// engine does not keep token groups.
var errTokenGroupsNotAvailable = &ErrResponse{
	HTTPStatusCode: http.StatusNotImplemented,
	StatusText:     http.StatusText(http.StatusNotImplemented),
	ErrorText:      "the storage engine of the manager does not keep token groups",
}

// renderTokenGroupError answers a token group operation that failed with err.
func renderTokenGroupError(w http.ResponseWriter, r *http.Request, err error) {
	if errors.Is(err, store.ErrNotImplemented) {
		_ = render.Render(w, r, errTokenGroupsNotAvailable)
		return
	}
	renderAssetError(w, r, "token group", err)
}

// lookupTokenGroup returns the token group when it exists and the caller may reach its
// org, and otherwise the answer (404) as the error.
func (s *Server) lookupTokenGroup(ctx context.Context, p *tenancy.Principal, groupId string) (*store.TokenGroup, error) {
	group, err := s.store.LookupTokenGroup(ctx, groupId)
	if err != nil {
		return nil, fmt.Errorf("look up token group %s: %w", groupId, err)
	}
	if group == nil {
		return nil, answerWith(ErrNotFound)
	}
	if err := s.visible(ctx, p, group.OrgId); err != nil {
		return nil, err
	}
	return group, nil
}

// checkTokenGroup returns the fields of a token group that break a rule: a name that is
// missing or too long, an override tariff that is not a tariff of the org of the group
// and, on a change, an org that is not the org of the group.
func (s *Server) checkTokenGroup(ctx context.Context, group *store.TokenGroup, requestedOrg *openapi_types.UUID) error {
	invalid := checkTariffName(group.Name)
	if requestedOrg != nil && !strings.EqualFold(requestedOrg.String(), group.OrgId) {
		invalid = append(invalid, assets.ValidationError{Field: "orgId", Reason: "must be the org of the token group: a token group does not move to another org"})
	}
	err := s.checkTariffRefs(ctx, group.OrgId, tariffRef{field: "overrideTariffRef", id: group.OverrideTariffRef})
	var refs assets.ValidationErrors
	if err != nil && !errors.As(err, &refs) {
		return err
	}
	return validation(nil, append(invalid, refs...)...)
}

// storeTokenGroup is the token group of a request body, without what the store sets.
func storeTokenGroup(in *TokenGroupInput) *store.TokenGroup {
	group := &store.TokenGroup{Name: in.Name, OverrideTariffRef: in.OverrideTariffRef}
	if in.PrefixMatch != nil {
		group.PrefixMatch = *in.PrefixMatch
	}
	return group
}

// apiTokenGroup is the token group as the API shows it.
func apiTokenGroup(group *store.TokenGroup) TokenGroup {
	return TokenGroup{
		Id:                group.Id,
		OrgId:             group.OrgId,
		Name:              group.Name,
		PrefixMatch:       group.PrefixMatch,
		OverrideTariffRef: group.OverrideTariffRef,
		Version:           group.Version,
		CreatedAt:         group.CreatedAt,
		UpdatedAt:         group.UpdatedAt,
	}
}

// renderTokenGroup answers with the token group and its ETag.
func renderTokenGroup(w http.ResponseWriter, r *http.Request, code int, group *store.TokenGroup) {
	setETag(w, group.Version)
	render.Status(r, code)
	render.JSON(w, r, apiTokenGroup(group))
}

// ListTokenGroups answers a page of the token groups of the orgs that the caller may
// reach.
func (s *Server) ListTokenGroups(w http.ResponseWriter, r *http.Request, params ListTokenGroupsParams) {
	p, ok := s.caller(w, r)
	if !ok {
		return
	}
	limit, ok := pageLimit(w, r, params.Limit)
	if !ok {
		return
	}
	orgIds, err := s.scoper.OrgIds(r.Context(), p)
	if err != nil {
		renderScopeError(w, r, err)
		return
	}
	request := store.PageRequest{Limit: limit}
	if params.Cursor != nil {
		request.Cursor = *params.Cursor
	}

	groups, next, err := s.store.ListTokenGroups(r.Context(), orgIds, request)
	if errors.Is(err, store.ErrInvalidCursor) {
		_ = render.Render(w, r, ErrInvalidRequest(errors.New("cursor is not the nextCursor of a page")))
		return
	}
	if err != nil {
		renderTokenGroupError(w, r, fmt.Errorf("list token groups: %w", err))
		return
	}

	page := TokenGroupPage{Items: make([]TokenGroup, len(groups))}
	for i, group := range groups {
		page.Items[i] = apiTokenGroup(group)
	}
	if next != "" {
		page.NextCursor = &next
	}
	render.JSON(w, r, page)
}

// CreateTokenGroup creates a token group of the requested org, or of the org of the
// caller.
func (s *Server) CreateTokenGroup(w http.ResponseWriter, r *http.Request) {
	in := new(TokenGroupInput)
	if !decodeBody(w, r, in) {
		return
	}
	orgId, ok := s.targetOrg(w, r, in.OrgId)
	if !ok {
		return
	}

	group := storeTokenGroup(in)
	group.OrgId = orgId
	err := s.store.RunInTx(r.Context(), func(ctx context.Context) error {
		if err := s.checkTokenGroup(ctx, group, nil); err != nil {
			return err
		}
		if err := s.store.CreateTokenGroup(ctx, group); err != nil {
			if errors.Is(err, store.ErrAlreadyExists) {
				return answerWith(ErrConflict(errorAlreadyExists + ": the org already has a token group with this name"))
			}
			return fmt.Errorf("create a token group: %w", err)
		}
		return nil
	})
	if err != nil {
		renderTokenGroupError(w, r, err)
		return
	}

	w.Header().Set("Location", BasePath+"/token-groups/"+group.Id)
	renderTokenGroup(w, r, http.StatusCreated, group)
}

// GetTokenGroup answers the token group.
func (s *Server) GetTokenGroup(w http.ResponseWriter, r *http.Request, groupId openapi_types.UUID) {
	p, ok := s.caller(w, r)
	if !ok {
		return
	}
	group, err := s.lookupTokenGroup(r.Context(), p, groupId.String())
	if err != nil {
		renderTokenGroupError(w, r, err)
		return
	}
	renderTokenGroup(w, r, http.StatusOK, group)
}

// UpdateTokenGroup replaces the name, the prefix match and the override tariff of the
// token group.
func (s *Server) UpdateTokenGroup(w http.ResponseWriter, r *http.Request, groupId openapi_types.UUID, params UpdateTokenGroupParams) {
	p, ok := s.caller(w, r)
	if !ok {
		return
	}
	match, ok := parseIfMatchOf(w, r, params.IfMatch)
	if !ok {
		return
	}
	in := new(TokenGroupInput)
	if !decodeBody(w, r, in) {
		return
	}

	var group *store.TokenGroup
	err := s.store.RunInTx(r.Context(), func(ctx context.Context) error {
		current, err := s.lookupTokenGroup(ctx, p, groupId.String())
		if err != nil {
			return err
		}
		if err := s.writable(ctx, current.OrgId); err != nil {
			return err
		}
		if err := match.check("token group", current.Version); err != nil {
			return err
		}

		group = storeTokenGroup(in)
		group.Id, group.OrgId, group.Version = current.Id, current.OrgId, current.Version
		if err := s.checkTokenGroup(ctx, group, in.OrgId); err != nil {
			return err
		}
		if err := s.store.UpdateTokenGroup(ctx, group); err != nil {
			if errors.Is(err, store.ErrAlreadyExists) {
				return answerWith(ErrConflict(errorAlreadyExists + ": another token group of the org has this name"))
			}
			return fmt.Errorf("update token group %s: %w", group.Id, err)
		}
		return nil
	})
	if err != nil {
		renderTokenGroupError(w, r, err)
		return
	}
	renderTokenGroup(w, r, http.StatusOK, group)
}

// DeleteTokenGroup deletes the token group. Its tokens are in no group afterwards.
func (s *Server) DeleteTokenGroup(w http.ResponseWriter, r *http.Request, groupId openapi_types.UUID) {
	p, ok := s.caller(w, r)
	if !ok {
		return
	}
	err := s.store.RunInTx(r.Context(), func(ctx context.Context) error {
		group, err := s.lookupTokenGroup(ctx, p, groupId.String())
		if err != nil {
			return err
		}
		if err := s.writable(ctx, group.OrgId); err != nil {
			return err
		}
		if err := s.store.DeleteTokenGroup(ctx, group.Id); err != nil {
			return fmt.Errorf("delete token group %s: %w", group.Id, err)
		}
		return nil
	})
	if err != nil {
		renderTokenGroupError(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// ListTokenGroupMembers answers a page of the tokens of the token group.
func (s *Server) ListTokenGroupMembers(w http.ResponseWriter, r *http.Request, groupId openapi_types.UUID, params ListTokenGroupMembersParams) {
	p, ok := s.caller(w, r)
	if !ok {
		return
	}
	limit, ok := pageLimit(w, r, params.Limit)
	if !ok {
		return
	}
	group, err := s.lookupTokenGroup(r.Context(), p, groupId.String())
	if err != nil {
		renderTokenGroupError(w, r, err)
		return
	}
	request := store.PageRequest{Limit: limit}
	if params.Cursor != nil {
		request.Cursor = *params.Cursor
	}

	tokens, next, err := s.store.ListTokenGroupMembers(r.Context(), group.Id, request)
	if errors.Is(err, store.ErrInvalidCursor) {
		_ = render.Render(w, r, ErrInvalidRequest(errors.New("cursor is not the nextCursor of a page")))
		return
	}
	if err != nil {
		renderTokenGroupError(w, r, fmt.Errorf("list the tokens of token group %s: %w", group.Id, err))
		return
	}

	page := TokenPage{Items: make([]Token, len(tokens))}
	for i, token := range tokens {
		item, err := newToken(token)
		if err != nil {
			renderTokenGroupError(w, r, fmt.Errorf("token %s of token group %s: %w", token.Uid, group.Id, err))
			return
		}
		page.Items[i] = *item
	}
	if next != "" {
		page.NextCursor = &next
	}
	render.JSON(w, r, page)
}

// AddTokenGroupMember puts the tokens of the org of the group with the UID into the
// group.
func (s *Server) AddTokenGroupMember(w http.ResponseWriter, r *http.Request, groupId openapi_types.UUID, tokenUid string) {
	s.setTokenGroupMember(w, r, groupId.String(), tokenUid, true)
}

// RemoveTokenGroupMember takes the tokens of the org of the group with the UID out of the
// group. A token that is not in the group is answered like one that does not exist.
func (s *Server) RemoveTokenGroupMember(w http.ResponseWriter, r *http.Request, groupId openapi_types.UUID, tokenUid string) {
	s.setTokenGroupMember(w, r, groupId.String(), tokenUid, false)
}

// setTokenGroupMember puts the tokens of the org of the group with the UID into the group
// (member), or takes them out of it.
func (s *Server) setTokenGroupMember(w http.ResponseWriter, r *http.Request, groupId, tokenUid string, member bool) {
	p, ok := s.caller(w, r)
	if !ok {
		return
	}
	err := s.store.RunInTx(r.Context(), func(ctx context.Context) error {
		group, err := s.lookupTokenGroup(ctx, p, groupId)
		if err != nil {
			return err
		}
		if err := s.writable(ctx, group.OrgId); err != nil {
			return err
		}
		target := &group.Id
		if !member {
			// only a token of this group leaves its group
			token, err := s.store.LookupTokenForOrg(ctx, group.OrgId, tokenUid)
			if err != nil {
				return fmt.Errorf("look up token %s of org %s: %w", tokenUid, group.OrgId, err)
			}
			if token == nil || token.TokenGroupId == nil || *token.TokenGroupId != group.Id {
				return answerWith(ErrNotFound)
			}
			target = nil
		}
		// the org has no token with the UID, or the group was deleted since it was read
		if err := s.store.SetTokenGroup(ctx, group.OrgId, tokenUid, target); err != nil {
			return fmt.Errorf("set the token group of token %s of org %s: %w", tokenUid, group.OrgId, err)
		}
		return nil
	})
	if err != nil {
		renderTokenGroupError(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
