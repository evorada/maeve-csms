// SPDX-License-Identifier: Apache-2.0

package api_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/store/inmemory"
	"github.com/thoughtworks/maeve-csms/manager/tenancy"
)

const (
	securityExtensionPath        = "/cs/%s/ocpp16-security-extension"
	noSecurityExtensionRecordMsg = `{"status":"Not Implemented","error":"the storage engine of the manager does not record the security extension of a charge station"}`
)

// putSecurityExtension records the security extension of the charge station through the
// API and returns the answer, which is checked against the specification.
func putSecurityExtension(t *testing.T, r http.Handler, p *tenancy.Principal, station, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := as(p, http.MethodPut, fmt.Sprintf(securityExtensionPath, station), body)
	rr := inSpec(t, r, req)
	answerInSpec(t, req, rr)
	return rr
}

// statusSecurityExtension returns ocpp16SecurityExtension of the status of the charge
// station as the API answers it: nil for null. The field must be there.
func statusSecurityExtension(t *testing.T, r http.Handler, p *tenancy.Principal, station string) any {
	t.Helper()
	req := as(p, http.MethodGet, "/cs/"+station+"/status", "")
	rr := inSpec(t, r, req)
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	answerInSpec(t, req, rr)
	var body map[string]any
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &body))
	value, ok := body["ocpp16SecurityExtension"]
	require.True(t, ok, "the status always says what is known of the security extension: %s", rr.Body.String())
	return value
}

// withStatus gives the charge stations a status, so that it can be read.
func withStatus(t *testing.T, engine *inmemory.Store, stations ...string) {
	t.Helper()
	for _, station := range stations {
		require.NoError(t, engine.SetChargeStationStatus(context.Background(), station,
			&store.ChargeStationStatus{ChargeStationId: station}))
	}
}

func storedSecurityExtension(t *testing.T, engine *inmemory.Store, station string) *bool {
	t.Helper()
	auth, err := engine.LookupChargeStationAuth(context.Background(), station)
	require.NoError(t, err)
	require.NotNil(t, auth)
	return auth.Ocpp16SecurityExtension
}

func TestOcpp16SecurityExtensionIsSetAndClearedThroughTheApi(t *testing.T) {
	m := newMultiTenant(t)
	r := m.router(t)
	withStatus(t, m.engine, stationOfA, stationOfB)

	assert.Nil(t, statusSecurityExtension(t, r, callerOfA(), stationOfA), "not known at first")

	for _, step := range []struct {
		body string
		want any
	}{
		{`{"supported":true}`, true},
		{`{"supported":false}`, false},
		{`{"supported":null}`, nil},
		{`{"supported":false}`, false},
		{`{"supported":true}`, true},
	} {
		rr := putSecurityExtension(t, r, callerOfA(), stationOfA, step.body)
		require.Equal(t, http.StatusNoContent, rr.Code, "%s: %s", step.body, rr.Body.String())
		assert.Empty(t, rr.Body.String())

		assert.Equal(t, step.want, statusSecurityExtension(t, r, callerOfA(), stationOfA), step.body)
	}

	// one charge station only
	assert.Nil(t, statusSecurityExtension(t, r, callerOfB(), stationOfB))
	// and the auth details of the charge station keep it
	require.NoError(t, m.engine.SetChargeStationAuth(context.Background(), stationOfA,
		&store.ChargeStationAuth{SecurityProfile: store.TLSWithClientSideCertificates, OrgId: orgA}))
	assert.Equal(t, true, statusSecurityExtension(t, r, callerOfA(), stationOfA))
}

func TestOcpp16SecurityExtensionOfAChargeStationOutOfReach(t *testing.T) {
	m := newMultiTenant(t)
	r := m.router(t)
	withStatus(t, m.engine, stationOfA)

	t.Run("the charge station of another tenant is not found", func(t *testing.T) {
		rr := putSecurityExtension(t, r, callerOfB(), stationOfA, `{"supported":true}`)
		require.Equal(t, http.StatusNotFound, rr.Code, rr.Body.String())
		assert.Nil(t, storedSecurityExtension(t, m.engine, stationOfA))
	})

	t.Run("a charge station that does not exist is not found", func(t *testing.T) {
		rr := putSecurityExtension(t, r, callerOfA(), "aaaa.NOPE", `{"supported":true}`)
		require.Equal(t, http.StatusNotFound, rr.Code, rr.Body.String())
		auth, err := m.engine.LookupChargeStationAuth(context.Background(), "aaaa.NOPE")
		require.NoError(t, err)
		assert.Nil(t, auth, "the operation registers no charge station")
	})

	t.Run("a caller above the tenant reaches it", func(t *testing.T) {
		rr := putSecurityExtension(t, r, partner(), stationOfA, `{"supported":false}`)
		require.Equal(t, http.StatusNoContent, rr.Code, rr.Body.String())
		assert.Equal(t, false, statusSecurityExtension(t, r, callerOfA(), stationOfA))
	})

	t.Run("no caller", func(t *testing.T) {
		rr := putSecurityExtension(t, r, nil, stationOfA, `{"supported":true}`)
		require.Equal(t, http.StatusUnauthorized, rr.Code, rr.Body.String())
	})
}

func TestOcpp16SecurityExtensionNeedsThePermissionToWriteStations(t *testing.T) {
	m := newMultiTenant(t)
	r := m.router(t)
	var others []string
	for _, permission := range tenancy.AllPermissions {
		if permission != tenancy.PermStationWrite {
			others = append(others, permission)
		}
	}
	without := &tenancy.Principal{Subject: "user:test", OrgId: orgA, OrgScope: tenancy.OrgScopeSelf, Perms: others}
	writer := &tenancy.Principal{Subject: "user:test", OrgId: orgA, OrgScope: tenancy.OrgScopeSelf, Perms: []string{tenancy.PermStationWrite}}

	rr := putSecurityExtension(t, r, without, stationOfA, `{"supported":true}`)
	require.Equal(t, http.StatusForbidden, rr.Code, rr.Body.String())
	assert.Contains(t, rr.Body.String(), "missing permission "+tenancy.PermStationWrite)
	assert.Nil(t, storedSecurityExtension(t, m.engine, stationOfA))

	rr = putSecurityExtension(t, r, writer, stationOfA, `{"supported":true}`)
	require.Equal(t, http.StatusNoContent, rr.Code, rr.Body.String())
	yes := true
	assert.Equal(t, &yes, storedSecurityExtension(t, m.engine, stationOfA))
}

// A suspended tenant cannot change its charge stations, this record included; its charge
// stations keep asking for their certificates and get them (the OCPP handler never looks
// at the tenant).
func TestOcpp16SecurityExtensionOfASuspendedTenant(t *testing.T) {
	m := newMultiTenant(t)
	r := m.router(t)
	withStatus(t, m.engine, stationOfA)
	no := false
	require.NoError(t, m.engine.SetOcpp16SecurityExtension(context.Background(), stationOfA, &no))
	m.setTenantStatus(t, orgA, store.TenantStatusSuspended)

	rr := putSecurityExtension(t, r, callerOfA(), stationOfA, `{"supported":true}`)
	require.Equal(t, http.StatusForbidden, rr.Code, rr.Body.String())
	assert.Contains(t, rr.Body.String(), "tenant_suspended")

	// it is still read
	assert.Equal(t, false, statusSecurityExtension(t, r, callerOfA(), stationOfA))
}

func TestOcpp16SecurityExtensionRefusesABodyThatBreaksTheSpecification(t *testing.T) {
	m := newMultiTenant(t)
	r := m.router(t)

	for name, body := range map[string]string{
		"no body":             ``,
		"no supported":        `{}`,
		"a string":            `{"supported":"true"}`,
		"a number":            `{"supported":1}`,
		"an object":           `{"supported":{"value":true}}`,
		"not an object":       `[true]`,
		"not a JSON document": `{"supported":tru`,
	} {
		t.Run(name, func(t *testing.T) {
			req := as(callerOfA(), http.MethodPut, fmt.Sprintf(securityExtensionPath, stationOfA), body)
			if body != "" {
				require.Error(t, specProblem(t, req), "the test needs a request that the specification refuses")
			}
			rr := serve(r, req)

			require.Equal(t, http.StatusBadRequest, rr.Code, rr.Body.String())
			assert.Nil(t, storedSecurityExtension(t, m.engine, stationOfA))
		})
	}
}

// noSecurityExtensionRecord is a store that does not record the security extension of
// the charge stations, like the Firestore engine: it reads as not known.
type noSecurityExtensionRecord struct {
	*inmemory.Store
}

func (noSecurityExtensionRecord) SetOcpp16SecurityExtension(context.Context, string, *bool) error {
	return store.ErrNotImplemented
}

func TestOcpp16SecurityExtensionWithoutARecord(t *testing.T) {
	m := newMultiTenant(t)
	withStatus(t, m.engine, stationOfA)
	r, _ := m.withEngine(t, noSecurityExtensionRecord{m.engine})

	rr := putSecurityExtension(t, r, callerOfA(), stationOfA, `{"supported":true}`)
	require.Equal(t, http.StatusNotImplemented, rr.Code, rr.Body.String())
	assert.JSONEq(t, noSecurityExtensionRecordMsg, rr.Body.String())

	assert.Nil(t, statusSecurityExtension(t, r, callerOfA(), stationOfA), "not known, which is how the status reads without a record")
}

// failingSecurityExtension is a store whose writes of the security extension fail.
type failingSecurityExtension struct {
	*inmemory.Store
	err error
}

func (s failingSecurityExtension) SetOcpp16SecurityExtension(context.Context, string, *bool) error {
	return s.err
}

func TestOcpp16SecurityExtensionThatCannotBeStored(t *testing.T) {
	m := newMultiTenant(t)
	r, _ := m.withEngine(t, failingSecurityExtension{Store: m.engine, err: errors.New("the database is gone")})

	rr := putSecurityExtension(t, r, callerOfA(), stationOfA, `{"supported":true}`)

	require.Equal(t, http.StatusInternalServerError, rr.Code, rr.Body.String())
	assert.NotContains(t, rr.Body.String(), "database", "the reason is for the log")
}
