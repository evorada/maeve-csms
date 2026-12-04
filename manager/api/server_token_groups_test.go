// SPDX-License-Identifier: Apache-2.0

package api_test

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thoughtworks/maeve-csms/manager/api"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/tenancy"
)

// unknownGroupId is a UUID that no token group of the tests has.
const unknownGroupId = "0193b2c8-ffff-7000-8000-000000000000"

// groupBody is a token group as the body of a request; the fields that are "" or nil are
// left out.
func groupBody(t *testing.T, name string, prefixMatch *bool, overrideTariffRef string) string {
	t.Helper()
	body := map[string]any{"name": name}
	if prefixMatch != nil {
		body["prefixMatch"] = *prefixMatch
	}
	if overrideTariffRef != "" {
		body["overrideTariffRef"] = overrideTariffRef
	}
	return jsonBody(t, body)
}

func createGroupThroughApi(t *testing.T, r http.Handler, caller *tenancy.Principal, name string) api.TokenGroup {
	t.Helper()
	rr := inSpec(t, r, as(caller, http.MethodPost, "/token-groups", groupBody(t, name, nil, "")))
	require.Equal(t, http.StatusCreated, rr.Code, rr.Body.String())
	return decode[api.TokenGroup](t, rr)
}

func (m *multiTenant) storedGroup(t *testing.T, id string) *store.TokenGroup {
	t.Helper()
	group, err := m.engine.LookupTokenGroup(context.Background(), id)
	require.NoError(t, err)
	return group
}

// groupOfToken returns the token group of the token of the org with the UID, "" when it
// is in none.
func (m *multiTenant) groupOfToken(t *testing.T, orgId, uid string) string {
	t.Helper()
	token, err := m.engine.LookupTokenForOrg(context.Background(), orgId, uid)
	require.NoError(t, err)
	require.NotNil(t, token, uid)
	if token.TokenGroupId == nil {
		return ""
	}
	return *token.TokenGroupId
}

func memberUids(page api.TokenPage) []string {
	uids := make([]string, len(page.Items))
	for i, token := range page.Items {
		uids[i] = token.Uid
	}
	return uids
}

// A token group through its life: it is created, read, changed and deleted.
func TestTokenGroupLifecycle(t *testing.T) {
	m := newMultiTenant(t)
	r := m.router(t)
	callerOfA := callerOf(orgA, tenancy.OrgScopeSelf)
	tariff := m.createTariff(t, orgA, "")
	now := m.clock.Now().UTC().Format("2006-01-02T15:04:05Z")

	rr := inSpec(t, r, as(callerOfA, http.MethodPost, "/token-groups", groupBody(t, "Staff", ptr(true), strings.ToUpper(tariff))))
	require.Equal(t, http.StatusCreated, rr.Code, rr.Body.String())
	created := decode[api.TokenGroup](t, rr)
	assert.Equal(t, "/api/v0/token-groups/"+created.Id, rr.Header().Get("Location"))
	assert.Equal(t, `"1"`, rr.Header().Get("ETag"))
	assert.JSONEq(t, `{
		"id": "`+created.Id+`",
		"orgId": "`+orgA+`",
		"name": "Staff",
		"prefixMatch": true,
		"overrideTariffRef": "`+tariff+`",
		"version": 1,
		"createdAt": "`+now+`",
		"updatedAt": "`+now+`"
	}`, rr.Body.String())
	path := "/token-groups/" + created.Id

	t.Run("read", func(t *testing.T) {
		rr := inSpec(t, r, as(callerOfA, http.MethodGet, path, ""))
		require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
		assert.Equal(t, `"1"`, rr.Header().Get("ETag"))
		assert.Equal(t, created, decode[api.TokenGroup](t, rr))

		rr = inSpec(t, r, as(callerOfA, http.MethodGet, "/token-groups", ""))
		require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
		page := decode[api.TokenGroupPage](t, rr)
		assert.Equal(t, []api.TokenGroup{created}, page.Items)
		assert.Nil(t, page.NextCursor)
	})

	t.Run("a group with only a name", func(t *testing.T) {
		rr := inSpec(t, r, as(callerOfA, http.MethodPost, "/token-groups", `{"name":"Fleet"}`))
		require.Equal(t, http.StatusCreated, rr.Code, rr.Body.String())
		plain := decode[api.TokenGroup](t, rr)
		assert.False(t, plain.PrefixMatch)
		assert.Nil(t, plain.OverrideTariffRef)
		assert.NotContains(t, rr.Body.String(), "overrideTariffRef", "a group without a tariff has no such field")
	})

	t.Run("change", func(t *testing.T) {
		rr := inSpec(t, r, ifMatch(as(callerOfA, http.MethodPut, path, `{"name":"Employees"}`), `"1"`))
		require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
		assert.Equal(t, `"2"`, rr.Header().Get("ETag"))
		changed := decode[api.TokenGroup](t, rr)
		assert.Equal(t, "Employees", changed.Name)
		assert.False(t, changed.PrefixMatch, "a change replaces every field: what it leaves out has its default")
		assert.Nil(t, changed.OverrideTariffRef)
		assert.Equal(t, int64(2), changed.Version)
		assert.Equal(t, created.Id, changed.Id)
		assert.Equal(t, created.CreatedAt, changed.CreatedAt)
		stored := m.storedGroup(t, created.Id)
		assert.Equal(t, "Employees", stored.Name)
		assert.Nil(t, stored.OverrideTariffRef)

		// the version that the caller read is not the version of the group any more
		rr = inSpec(t, r, ifMatch(as(callerOfA, http.MethodPut, path, `{"name":"Stale"}`), `"1"`))
		require.Equal(t, http.StatusPreconditionFailed, rr.Code, rr.Body.String())
		assert.JSONEq(t, `{"status":"Precondition Failed","error":"version_conflict: the token group has version 2"}`, rr.Body.String())
		rr = inSpec(t, r, ifMatch(as(callerOfA, http.MethodPut, path, `{"name":"Stale"}`), `W/"2"`))
		require.Equal(t, http.StatusPreconditionFailed, rr.Code, rr.Body.String())
		rr = inSpec(t, r, ifMatch(as(callerOfA, http.MethodPut, path, `{"name":"Stale"}`), `2`))
		require.Equal(t, http.StatusBadRequest, rr.Code, rr.Body.String())
		assert.Equal(t, "Employees", m.storedGroup(t, created.Id).Name)

		// without If-Match, and with any version
		rr = inSpec(t, r, as(callerOfA, http.MethodPut, path, groupBody(t, "Staff", ptr(true), tariff)))
		require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
		assert.Equal(t, `"3"`, rr.Header().Get("ETag"))
		rr = inSpec(t, r, ifMatch(as(callerOfA, http.MethodPut, path, groupBody(t, "Staff", ptr(true), tariff)), `*`))
		require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
		assert.Equal(t, &tariff, decode[api.TokenGroup](t, rr).OverrideTariffRef)
		// the org of the group can be named, and is the org that it has
		rr = inSpec(t, r, as(callerOfA, http.MethodPut, path, `{"name":"Staff","orgId":"`+strings.ToUpper(orgA)+`"}`))
		require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	})

	t.Run("delete", func(t *testing.T) {
		ctx := context.Background()
		require.NoError(t, m.engine.SetToken(ctx, storedToken(orgA, "MEMBER1", "a member")))
		require.NoError(t, m.engine.SetTokenGroup(ctx, orgA, "MEMBER1", &created.Id))

		rr := inSpec(t, r, as(callerOfA, http.MethodDelete, path, ""))
		require.Equal(t, http.StatusNoContent, rr.Code, rr.Body.String())
		assert.Empty(t, rr.Body.String())
		assert.Nil(t, m.storedGroup(t, created.Id))
		assert.Empty(t, m.groupOfToken(t, orgA, "MEMBER1"), "its tokens are in no group")

		for _, method := range []string{http.MethodGet, http.MethodDelete} {
			rr := inSpec(t, r, as(callerOfA, method, path, ""))
			require.Equal(t, http.StatusNotFound, rr.Code, method)
			assert.JSONEq(t, notFoundBody, rr.Body.String())
		}
		rr = inSpec(t, r, as(callerOfA, http.MethodPut, path, `{"name":"Back again"}`))
		require.Equal(t, http.StatusNotFound, rr.Code, rr.Body.String())
	})
}

// The fields of a token group that break a rule.
func TestTokenGroupValidation(t *testing.T) {
	ctx := context.Background()
	m := newMultiTenant(t)
	r := m.router(t)
	callerOfA := callerOf(orgA, tenancy.OrgScopeSelf)
	staff := createGroupThroughApi(t, r, callerOfA, "Staff")
	fleet := createGroupThroughApi(t, r, callerOfA, "Fleet")
	deleted := m.createTariff(t, orgA, "")
	require.NoError(t, m.engine.DeleteTariff(ctx, deleted))

	for name, tc := range map[string]struct {
		body string
		want map[string]string
	}{
		"no name":                 {`{"name":" "}`, map[string]string{"name": "is required"}},
		"a name that is too long": {jsonBody(t, map[string]string{"name": strings.Repeat("n", 256)}), map[string]string{"name": "must not be longer than 255 characters"}},
		"a tariff that does not exist": {groupBody(t, "Guests", nil, "0193b2c6-0000-7000-8000-00000000ffff"),
			map[string]string{"overrideTariffRef": "is not a tariff of the org"}},
		"a tariff of another org": {groupBody(t, "Guests", nil, m.createTariff(t, orgB, "")), map[string]string{"overrideTariffRef": "is not a tariff of the org"}},
		"a deleted tariff":        {groupBody(t, "Guests", nil, deleted), map[string]string{"overrideTariffRef": "is not a tariff of the org"}},
		"a tariff that is no id":  {groupBody(t, "Guests", nil, "the cheap one"), map[string]string{"overrideTariffRef": "is not a tariff of the org"}},
		"a name and a tariff":     {groupBody(t, "", nil, deleted), map[string]string{"name": "is required", "overrideTariffRef": "is not a tariff of the org"}},
	} {
		t.Run(name, func(t *testing.T) {
			if fields := refusedFields(t, r, as(callerOfA, http.MethodPost, "/token-groups", tc.body)); fields != nil {
				assert.Equal(t, tc.want, fields)
			}
			if fields := refusedFields(t, r, as(callerOfA, http.MethodPut, "/token-groups/"+staff.Id, tc.body)); fields != nil {
				assert.Equal(t, tc.want, fields)
			}
		})
	}

	t.Run("a group does not move to another org", func(t *testing.T) {
		fields := refusedFields(t, r, as(callerOfA, http.MethodPut, "/token-groups/"+staff.Id, `{"name":"Staff","orgId":"`+orgB+`"}`))
		assert.Equal(t, map[string]string{"orgId": "must be the org of the token group: a token group does not move to another org"}, fields)
	})

	t.Run("the name of a group is unique in its org", func(t *testing.T) {
		rr := inSpec(t, r, as(callerOfA, http.MethodPost, "/token-groups", `{"name":"Staff"}`))
		require.Equal(t, http.StatusConflict, rr.Code, rr.Body.String())
		assert.JSONEq(t, `{"status":"Conflict","error":"already_exists: the org already has a token group with this name"}`, rr.Body.String())
		rr = inSpec(t, r, as(callerOfA, http.MethodPut, "/token-groups/"+fleet.Id, `{"name":"Staff"}`))
		require.Equal(t, http.StatusConflict, rr.Code, rr.Body.String())
		assert.JSONEq(t, `{"status":"Conflict","error":"already_exists: another token group of the org has this name"}`, rr.Body.String())
		// a group keeps its own name, and another org can have the name
		rr = inSpec(t, r, as(callerOfA, http.MethodPut, "/token-groups/"+staff.Id, `{"name":"Staff","prefixMatch":true}`))
		require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
		createGroupThroughApi(t, r, callerOf(orgB, tenancy.OrgScopeSelf), "Staff")
	})

	t.Run("a body that is no JSON document of the operation", func(t *testing.T) {
		for _, body := range []string{`{"name":`, `[]`, `{"name":"Guests","prefixMatch":"yes"}`} {
			rr := serve(r, as(callerOfA, http.MethodPost, "/token-groups", body))
			require.Equal(t, http.StatusBadRequest, rr.Code, "%s: %s", body, rr.Body.String())
			rr = serve(r, as(callerOfA, http.MethodPut, "/token-groups/"+staff.Id, body))
			require.Equal(t, http.StatusBadRequest, rr.Code, "%s: %s", body, rr.Body.String())
		}
	})

	t.Run("nothing was stored", func(t *testing.T) {
		groups, _, err := m.engine.ListTokenGroups(ctx, []string{orgA}, store.PageRequest{})
		require.NoError(t, err)
		require.Len(t, groups, 2)
		assert.Equal(t, int64(2), m.storedGroup(t, staff.Id).Version, "only the change that was accepted")
		assert.Equal(t, int64(1), m.storedGroup(t, fleet.Id).Version)
	})
}

// The tokens of a token group: they are put into it, listed and taken out of it. A token
// is in one group at most.
func TestTokenGroupMembers(t *testing.T) {
	ctx := context.Background()
	m := newMultiTenant(t)
	r := m.router(t)
	callerOfA := callerOf(orgA, tenancy.OrgScopeSelf)
	staff := createGroupThroughApi(t, r, callerOfA, "Staff")
	fleet := createGroupThroughApi(t, r, callerOfA, "Fleet")
	groupOfB := createGroupThroughApi(t, r, callerOf(orgB, tenancy.OrgScopeSelf), "Staff")
	for _, uid := range []string{"TAG1", "TAG2", "TAG3", "04:A1/B2 C3"} {
		require.NoError(t, m.engine.SetToken(ctx, storedToken(orgA, uid, "of A")))
	}
	require.NoError(t, m.engine.SetToken(ctx, storedToken(orgB, "TAG1", "of B")))
	require.NoError(t, m.engine.SetToken(ctx, storedToken(orgB, "ONLYB", "of B")))
	members := func(groupId string) string { return "/token-groups/" + groupId + "/members" }
	member := func(groupId, uid string) string { return members(groupId) + "/" + strings.ReplaceAll(uid, " ", "%20") }
	list := func(t *testing.T, groupId, query string) api.TokenPage {
		t.Helper()
		rr := inSpec(t, r, as(callerOfA, http.MethodGet, members(groupId)+query, ""))
		require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
		return decode[api.TokenPage](t, rr)
	}

	assert.Empty(t, list(t, staff.Id, "").Items)
	rr := inSpec(t, r, as(callerOfA, http.MethodGet, members(staff.Id), ""))
	assert.JSONEq(t, `{"items":[],"nextCursor":null}`, rr.Body.String())

	for _, uid := range []string{"TAG1", "TAG2", "TAG3"} {
		rr := inSpec(t, r, as(callerOfA, http.MethodPut, member(staff.Id, uid), ""))
		require.Equal(t, http.StatusNoContent, rr.Code, "%s: %s", uid, rr.Body.String())
		assert.Empty(t, rr.Body.String())
	}
	page := list(t, staff.Id, "")
	assert.Equal(t, []string{"TAG1", "TAG2", "TAG3"}, memberUids(page), "the token that was stored first first")
	assert.Nil(t, page.NextCursor)
	assert.Equal(t, &staff.Id, page.Items[0].TokenGroupId)
	assert.Equal(t, "GBTWK012345678V", page.Items[0].ContractId)
	assert.Empty(t, m.groupOfToken(t, orgB, "TAG1"), "the token of another org with the UID is not touched")
	assert.Equal(t, int64(1), m.storedGroup(t, staff.Id).Version, "the tokens of a group are not part of its version")

	t.Run("a token shows its group", func(t *testing.T) {
		rr := inSpec(t, r, as(callerOfA, http.MethodGet, "/token/TAG1", ""))
		require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
		assert.Equal(t, &staff.Id, decode[api.Token](t, rr).TokenGroupId)
		rr = inSpec(t, r, as(callerOfA, http.MethodGet, "/token/04:A1%2FB2%20C3", ""))
		require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
		assert.Nil(t, decode[api.Token](t, rr).TokenGroupId)
		// and keeps it when it is set again
		rr = inSpec(t, r, as(callerOfA, http.MethodPost, "/token", tokenBody("TAG1", "")))
		require.Equal(t, http.StatusCreated, rr.Code, rr.Body.String())
		assert.Equal(t, staff.Id, m.groupOfToken(t, orgA, "TAG1"))
	})

	t.Run("pages", func(t *testing.T) {
		first := list(t, staff.Id, "?limit=2")
		assert.Equal(t, []string{"TAG1", "TAG2"}, memberUids(first))
		require.NotNil(t, first.NextCursor)
		second := list(t, staff.Id, "?limit=2&cursor="+*first.NextCursor)
		assert.Equal(t, []string{"TAG3"}, memberUids(second))
		assert.Nil(t, second.NextCursor)
		for _, query := range []string{"?limit=0", "?limit=201", "?cursor=%25%25"} {
			rr := serve(r, as(callerOfA, http.MethodGet, members(staff.Id)+query, ""))
			require.Equal(t, http.StatusBadRequest, rr.Code, "%s: %s", query, rr.Body.String())
		}
	})

	t.Run("a token moves to another group", func(t *testing.T) {
		rr := inSpec(t, r, as(callerOfA, http.MethodPut, member(fleet.Id, "TAG2"), ""))
		require.Equal(t, http.StatusNoContent, rr.Code, rr.Body.String())
		assert.Equal(t, []string{"TAG1", "TAG3"}, memberUids(list(t, staff.Id, "")))
		assert.Equal(t, []string{"TAG2"}, memberUids(list(t, fleet.Id, "")))
		// putting it there again changes nothing
		rr = inSpec(t, r, as(callerOfA, http.MethodPut, member(fleet.Id, "TAG2"), ""))
		require.Equal(t, http.StatusNoContent, rr.Code, rr.Body.String())
		assert.Equal(t, []string{"TAG2"}, memberUids(list(t, fleet.Id, "")))
	})

	t.Run("a UID with characters of a path", func(t *testing.T) {
		rr := inSpec(t, r, as(callerOfA, http.MethodPut, members(fleet.Id)+"/04:A1%2FB2%20C3", ""))
		require.Equal(t, http.StatusNoContent, rr.Code, rr.Body.String())
		assert.Equal(t, fleet.Id, m.groupOfToken(t, orgA, "04:A1/B2 C3"))
		rr = inSpec(t, r, as(callerOfA, http.MethodDelete, members(fleet.Id)+"/04:A1%2FB2%20C3", ""))
		require.Equal(t, http.StatusNoContent, rr.Code, rr.Body.String())
		assert.Empty(t, m.groupOfToken(t, orgA, "04:A1/B2 C3"))
	})

	t.Run("a token is taken out of its group", func(t *testing.T) {
		// only out of the group that it is in
		for name, target := range map[string]string{
			"a token of another group":     member(staff.Id, "TAG2"),
			"a token in no group":          member(staff.Id, "04:A1%2FB2%20C3"),
			"a token that the org has not": member(staff.Id, "ONLYB"),
			"a token that does not exist":  member(staff.Id, "NOSUCHTAG"),
			"a group that does not exist":  member(unknownGroupId, "TAG1"),
			"the group of another org":     member(groupOfB.Id, "TAG1"),
			"a UID in another case":        member(staff.Id, "tag1"),
		} {
			rr := inSpec(t, r, as(callerOfA, http.MethodDelete, target, ""))
			require.Equal(t, http.StatusNotFound, rr.Code, "%s: %s", name, rr.Body.String())
			assert.JSONEq(t, notFoundBody, rr.Body.String(), name)
		}
		assert.Equal(t, fleet.Id, m.groupOfToken(t, orgA, "TAG2"), "a token of another group stays in it")
		assert.Equal(t, []string{"TAG1", "TAG3"}, memberUids(list(t, staff.Id, "")))

		rr := inSpec(t, r, as(callerOfA, http.MethodDelete, member(staff.Id, "TAG1"), ""))
		require.Equal(t, http.StatusNoContent, rr.Code, rr.Body.String())
		assert.Empty(t, rr.Body.String())
		assert.Empty(t, m.groupOfToken(t, orgA, "TAG1"))
		assert.Equal(t, []string{"TAG3"}, memberUids(list(t, staff.Id, "")))
		// it is not in the group any more
		rr = inSpec(t, r, as(callerOfA, http.MethodDelete, member(staff.Id, "TAG1"), ""))
		require.Equal(t, http.StatusNotFound, rr.Code, rr.Body.String())
	})

	t.Run("a token that cannot be put into the group", func(t *testing.T) {
		for name, target := range map[string]string{
			"a token that the org has not": member(staff.Id, "ONLYB"),
			"a token that does not exist":  member(staff.Id, "NOSUCHTAG"),
			"a group that does not exist":  member(unknownGroupId, "TAG1"),
			"the group of another org":     member(groupOfB.Id, "TAG1"),
		} {
			rr := inSpec(t, r, as(callerOfA, http.MethodPut, target, ""))
			require.Equal(t, http.StatusNotFound, rr.Code, "%s: %s", name, rr.Body.String())
			assert.JSONEq(t, notFoundBody, rr.Body.String(), name)
		}
		assert.Empty(t, m.groupOfToken(t, orgB, "TAG1"))
		assert.Empty(t, m.groupOfToken(t, orgB, "ONLYB"))
		assert.Empty(t, m.groupOfToken(t, orgA, "TAG1"))
	})
}

// The list of the token groups, in pages.
func TestListTokenGroups(t *testing.T) {
	m := newMultiTenant(t)
	r := m.router(t)
	callerOfA := callerOf(orgA, tenancy.OrgScopeSelf)
	var want []string
	for i := 1; i <= 5; i++ {
		name := fmt.Sprintf("Group %d", i)
		createGroupThroughApi(t, r, callerOfA, name)
		want = append(want, name)
	}
	createGroupThroughApi(t, r, callerOf(orgB, tenancy.OrgScopeSelf), "Group of B")

	var names []string
	query := "?limit=2"
	for pages := 1; ; pages++ {
		rr := inSpec(t, r, as(callerOfA, http.MethodGet, "/token-groups"+query, ""))
		require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
		page := decode[api.TokenGroupPage](t, rr)
		for _, group := range page.Items {
			names = append(names, group.Name)
		}
		if page.NextCursor == nil {
			assert.Equal(t, 3, pages)
			break
		}
		assert.Len(t, page.Items, 2)
		query = "?limit=2&cursor=" + *page.NextCursor
	}
	assert.Equal(t, want, names, "ordered by id, which is the order of creation")

	for name, tc := range map[string]struct {
		caller *tenancy.Principal
		want   int
	}{
		"tenant B":    {callerOf(orgB, tenancy.OrgScopeSelf), 1},
		"tenant C":    {callerOf(orgC, tenancy.OrgScopeSubtree), 0},
		"the partner": {callerOf(orgPartner, tenancy.OrgScopeSubtree), 6},
	} {
		rr := inSpec(t, r, as(tc.caller, http.MethodGet, "/token-groups", ""))
		require.Equal(t, http.StatusOK, rr.Code, "%s: %s", name, rr.Body.String())
		assert.Len(t, decode[api.TokenGroupPage](t, rr).Items, tc.want, name)
		assert.Contains(t, rr.Body.String(), `"items":[`, "a list, not null")
	}
	for _, query := range []string{"?limit=0", "?limit=201", "?cursor=not-a-cursor"} {
		rr := serve(r, as(callerOfA, http.MethodGet, "/token-groups"+query, ""))
		require.Equal(t, http.StatusBadRequest, rr.Code, "%s: %s", query, rr.Body.String())
	}
}

// tokenGroupOperations are the requests of every operation on the token group and on a
// token of it, by what they do.
func tokenGroupOperations(t *testing.T, groupId, uid string) (reads, writes map[string]*http.Request) {
	t.Helper()
	path := "/token-groups/" + groupId
	reads = map[string]*http.Request{
		"read":    as(nil, http.MethodGet, path, ""),
		"members": as(nil, http.MethodGet, path+"/members", ""),
	}
	writes = map[string]*http.Request{
		"change":        as(nil, http.MethodPut, path, `{"name":"Taken over"}`),
		"delete":        as(nil, http.MethodDelete, path, ""),
		"add a member":  as(nil, http.MethodPut, path+"/members/"+uid, ""),
		"remove member": as(nil, http.MethodDelete, path+"/members/"+uid, ""),
	}
	return reads, writes
}

// A token group of an org that the caller may not reach is answered, for every operation,
// exactly like a token group that does not exist.
func TestTokenGroupOfAnotherOrgIsNotFound(t *testing.T) {
	ctx := context.Background()
	m := newMultiTenant(t)
	r := m.router(t)
	callerOfA := callerOf(orgA, tenancy.OrgScopeSelf)
	ofB := createGroupThroughApi(t, r, callerOf(orgB, tenancy.OrgScopeSelf), "Staff of B")
	require.NoError(t, m.engine.SetToken(ctx, storedToken(orgB, "TAGB", "of B")))
	require.NoError(t, m.engine.SetToken(ctx, storedToken(orgA, "TAGB", "of A")))
	require.NoError(t, m.engine.SetTokenGroup(ctx, orgB, "TAGB", &ofB.Id))

	for callerName, caller := range map[string]*tenancy.Principal{
		"a caller of another tenant":           callerOfA,
		"a caller of a tenant on its own":      callerOf(orgC, tenancy.OrgScopeSubtree),
		"a caller of the partner without tree": callerOf(orgPartner, tenancy.OrgScopeSelf),
	} {
		for _, groupId := range []string{ofB.Id, unknownGroupId} {
			reads, writes := tokenGroupOperations(t, groupId, "TAGB")
			for _, requests := range []map[string]*http.Request{reads, writes} {
				for name, req := range requests {
					rr := inSpec(t, r, by(req, caller))
					require.Equal(t, http.StatusNotFound, rr.Code, "%s, %s of %s: %s", callerName, name, groupId, rr.Body.String())
					assert.JSONEq(t, notFoundBody, rr.Body.String(), "%s, %s of %s", callerName, name, groupId)
				}
			}
		}
	}
	assert.Equal(t, "Staff of B", m.storedGroup(t, ofB.Id).Name)
	assert.Equal(t, ofB.Id, m.groupOfToken(t, orgB, "TAGB"))
	assert.Empty(t, m.groupOfToken(t, orgA, "TAGB"))

	// a group is created in an org that the caller may reach
	rr := inSpec(t, r, as(callerOfA, http.MethodPost, "/token-groups", `{"name":"For B","orgId":"`+orgB+`"}`))
	require.Equal(t, http.StatusNotFound, rr.Code, rr.Body.String())
	assert.JSONEq(t, notFoundBody, rr.Body.String())
	partner := callerOf(orgPartner, tenancy.OrgScopeSubtree)
	rr = inSpec(t, r, as(partner, http.MethodPost, "/token-groups", `{"name":"For B"}`))
	require.Equal(t, http.StatusBadRequest, rr.Code, rr.Body.String())
	rr = inSpec(t, r, as(partner, http.MethodPost, "/token-groups", `{"name":"For B","orgId":"`+orgB+`"}`))
	require.Equal(t, http.StatusCreated, rr.Code, rr.Body.String())
	assert.Equal(t, orgB, decode[api.TokenGroup](t, rr).OrgId)
	// the partner reaches the groups of the tenants below it: the token of the org of the
	// group leaves it
	rr = inSpec(t, r, as(partner, http.MethodDelete, "/token-groups/"+ofB.Id+"/members/TAGB", ""))
	require.Equal(t, http.StatusNoContent, rr.Code, rr.Body.String())
	assert.Empty(t, m.groupOfToken(t, orgB, "TAGB"))
}

// The token groups are written with cpms.token.write and read with cpms.token.read.
func TestTokenGroupNeedsThePermission(t *testing.T) {
	ctx := context.Background()
	m := newMultiTenant(t)
	r := m.router(t)
	group := createGroupThroughApi(t, r, callerOf(orgA, tenancy.OrgScopeSelf), "Staff")
	require.NoError(t, m.engine.SetToken(ctx, storedToken(orgA, "TAG1", "of A")))
	only := func(permission string) *tenancy.Principal {
		return &tenancy.Principal{Subject: "user:test", OrgId: orgA, OrgScope: tenancy.OrgScopeSelf, Perms: []string{permission}}
	}
	without := func(permission string) *tenancy.Principal {
		var perms []string
		for _, p := range tenancy.AllPermissions {
			if p != permission {
				perms = append(perms, p)
			}
		}
		return &tenancy.Principal{Subject: "user:test", OrgId: orgA, OrgScope: tenancy.OrgScopeSelf, Perms: perms}
	}

	reads, writes := tokenGroupOperations(t, group.Id, "TAG1")
	reads["list"] = as(nil, http.MethodGet, "/token-groups", "")
	writes["create"] = as(nil, http.MethodPost, "/token-groups", `{"name":"Fleet"}`)
	for permission, requests := range map[string]map[string]*http.Request{tenancy.PermTokenRead: reads, tenancy.PermTokenWrite: writes} {
		for name, req := range requests {
			rr := inSpec(t, r, by(req, without(permission)))
			require.Equal(t, http.StatusForbidden, rr.Code, "%s: %s", name, rr.Body.String())
			assert.JSONEq(t, `{"status":"Forbidden","error":"missing permission `+permission+`"}`, rr.Body.String(), name)
			rr = inSpec(t, r, by(req, nil))
			require.Equal(t, http.StatusUnauthorized, rr.Code, "%s: %s", name, rr.Body.String())
		}
	}
	assert.Equal(t, "Staff", m.storedGroup(t, group.Id).Name)
	assert.Empty(t, m.groupOfToken(t, orgA, "TAG1"))

	// each needs nothing but its own permission
	for _, name := range []string{"list", "read", "members"} {
		rr := inSpec(t, r, by(reads[name], only(tenancy.PermTokenRead)))
		require.Equal(t, http.StatusOK, rr.Code, "%s: %s", name, rr.Body.String())
	}
	for _, name := range []string{"create", "change", "add a member", "remove member", "delete"} {
		rr := inSpec(t, r, by(writes[name], only(tenancy.PermTokenWrite)))
		assert.Less(t, rr.Code, 300, "%s: %s", name, rr.Body.String())
	}
}

// The token groups of a suspended tenant can be read, and not be changed.
func TestTokenGroupOfASuspendedTenant(t *testing.T) {
	ctx := context.Background()
	m := newMultiTenant(t)
	r := m.router(t)
	callerOfA := callerOf(orgA, tenancy.OrgScopeSelf)
	group := createGroupThroughApi(t, r, callerOfA, "Staff")
	require.NoError(t, m.engine.SetToken(ctx, storedToken(orgA, "TAG1", "of A")))
	require.NoError(t, m.engine.SetToken(ctx, storedToken(orgA, "TAG2", "of A")))
	require.NoError(t, m.engine.SetTokenGroup(ctx, orgA, "TAG1", &group.Id))
	m.setTenantStatus(t, orgA, store.TenantStatusSuspended)

	reads, writes := tokenGroupOperations(t, group.Id, "TAG1")
	writes["create"] = as(nil, http.MethodPost, "/token-groups", `{"name":"Fleet"}`)
	writes["add another member"] = as(nil, http.MethodPut, "/token-groups/"+group.Id+"/members/TAG2", "")
	for name, req := range writes {
		rr := inSpec(t, r, by(req, callerOfA))
		require.Equal(t, http.StatusForbidden, rr.Code, "%s: %s", name, rr.Body.String())
		assert.JSONEq(t, suspendedBody, rr.Body.String(), name)
	}
	// a caller that may not reach the tenant does not learn that it is suspended
	rr := inSpec(t, r, by(writes["delete"], callerOf(orgB, tenancy.OrgScopeSelf)))
	require.Equal(t, http.StatusNotFound, rr.Code, rr.Body.String())

	reads["list"] = as(nil, http.MethodGet, "/token-groups", "")
	for name, req := range reads {
		rr := inSpec(t, r, by(req, callerOfA))
		require.Equal(t, http.StatusOK, rr.Code, "%s: %s", name, rr.Body.String())
	}
	assert.Equal(t, "Staff", m.storedGroup(t, group.Id).Name)
	assert.Equal(t, group.Id, m.groupOfToken(t, orgA, "TAG1"))
	assert.Empty(t, m.groupOfToken(t, orgA, "TAG2"))
	groups, _, err := m.engine.ListTokenGroups(ctx, []string{orgA}, store.PageRequest{})
	require.NoError(t, err)
	assert.Len(t, groups, 1)
}

// A manager whose storage engine keeps no token groups says so.
func TestTokenGroupsWithoutATokenGroupStore(t *testing.T) {
	m := newMultiTenant(t)
	r := m.withoutTariffs(t)
	callerOfA := callerOf(orgA, tenancy.OrgScopeSelf)

	reads, writes := tokenGroupOperations(t, unknownGroupId, "TAG1")
	reads["list"] = as(nil, http.MethodGet, "/token-groups", "")
	writes["create"] = as(nil, http.MethodPost, "/token-groups", `{"name":"Fleet"}`)
	for _, requests := range []map[string]*http.Request{reads, writes} {
		for name, req := range requests {
			rr := inSpec(t, r, by(req, callerOfA))
			require.Equal(t, http.StatusNotImplemented, rr.Code, "%s: %s", name, rr.Body.String())
			assert.JSONEq(t, `{"status":"Not Implemented","error":"the storage engine of the manager does not keep token groups"}`, rr.Body.String(), name)
		}
	}
}
