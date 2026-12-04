// SPDX-License-Identifier: Apache-2.0

package server_test

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/utils/clock"

	"github.com/thoughtworks/maeve-csms/manager/cdrs"
	"github.com/thoughtworks/maeve-csms/manager/money"
	"github.com/thoughtworks/maeve-csms/manager/server"
	"github.com/thoughtworks/maeve-csms/manager/sessions"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/store/inmemory"
	"github.com/thoughtworks/maeve-csms/manager/tenancy"
)

// The correction of a CDR through the handler of the API listener, with the tokens of the
// platform and the prefix of the API: the operation needs the permission cpms.cdr.write,
// reaches only the CDRs of the orgs of the caller, and records the subject of the token.
func TestCdrCorrectionThroughTheApiHandler(t *testing.T) {
	ctx := context.Background()
	engine := inmemory.NewStore(clock.RealClock{})
	for orgId, orgKey := range map[string]string{orgA: "aaaa", orgB: "bbbb"} {
		require.NoError(t, engine.PutTenant(ctx, &store.Tenant{OrgId: orgId, Path: store.OrgPathLabel(orgId), Slug: "tenant-" + orgKey, OrgKey: orgKey}))
		require.NoError(t, engine.SetChargeStationAuth(ctx, orgKey+".CP001", &store.ChargeStationAuth{SecurityProfile: store.TLSWithBasicAuth, OrgId: orgId}))
	}
	// a CDR of A: 3.30 without and 3.99 with VAT
	start := time.Date(2026, 10, 1, 10, 0, 0, 0, time.UTC)
	original := &store.Cdr{
		OrgId: orgA, StationKey: stationOfA, TransactionId: "tx-1", FinancialType: store.CdrFinancialTypeDebit,
		StartDateTime: start, EndDateTime: start.Add(time.Hour), AuthMethod: store.CdrAuthMethodAuthRequest,
		Token: store.CdrToken{Uid: "04A1B2C3", Type: "RFID", ContractId: "04A1B2C3"}, Currency: "EUR",
		ChargingPeriods: json.RawMessage(`[]`),
		PriceBreakdown:  json.RawMessage(`{"energy": {"wh": 11000, "cost": {"excl_vat": 3.3, "incl_vat": 3.99}}, "total": {"excl_vat": 3.3, "incl_vat": 3.99}}`),
		RatingInput:     json.RawMessage(`{"start": "2026-10-01T10:00:00Z", "stop": "2026-10-01T11:00:00Z", "samples": []}`),
		TotalEnergyWh:   11000, TotalTimeS: 3600, TotalChargingS: 3600,
		TotalCost: money.Price{ExclVat: 3_3000, InclVat: 3_9900}, TotalEnergyCost: money.Price{ExclVat: 3_3000, InclVat: 3_9900},
	}
	require.NoError(t, engine.CreateCdr(ctx, original))

	platform, verifier := newPlatformVerifier(t)
	resolver := &tenancy.Resolver{Mode: tenancy.ModeMulti, Tenants: engine, Stations: engine, DefaultOrgId: store.LegacyOrgId}
	domainEvents := eventsOf(engine, resolver)
	generator := &cdrs.Generator{
		Sessions: &sessions.Service{Transactions: engine, MeterValues: engine, Tariffs: engine, Tx: engine},
		Cdrs:     engine, Orgs: resolver, Tx: engine, Events: domainEvents,
		Tenants: &tenancy.ConfigProvider{Resolver: resolver},
	}
	deps := server.ApiDeps{Engine: engine, Verifier: verifier, Scoper: scoperOf(resolver), Events: domainEvents, Cdrs: generator}
	handler := server.NewApiHandler(deps)
	target := "/api/v0/cdrs/" + original.Id + "/corrections"
	const body = `{"mode":"manual","reason":"agreed with the driver","components":{"energy":{"exclVat":2.5}}}`
	chain := func() []*store.Cdr {
		stored, err := engine.ListCdrsForTransaction(ctx, stationOfA, "tx-1")
		require.NoError(t, err)
		return stored
	}

	// every permission but the one of the operation
	var others []string
	for _, perm := range tenancy.AllPermissions {
		if perm != tenancy.PermCdrWrite {
			others = append(others, perm)
		}
	}
	rr := request(handler, http.MethodPost, target, tokenOf(platform, orgA, others...), body)
	require.Equal(t, http.StatusForbidden, rr.Code, rr.Body.String())
	assert.JSONEq(t, `{"status":"Forbidden","error":"missing permission cpms.cdr.write"}`, rr.Body.String())

	// a caller of another org, with and without a query string: like a CDR that does not exist
	for _, query := range []string{"", "?dryRun=true"} {
		other := request(handler, http.MethodPost, target+query, tokenOf(platform, orgB, tenancy.AllPermissions...), body)
		unknown := request(handler, http.MethodPost, "/api/v0/cdrs/0193b2c6-ffff-7000-8000-000000000000/corrections"+query,
			tokenOf(platform, orgB, tenancy.AllPermissions...), body)
		require.Equal(t, http.StatusNotFound, other.Code, other.Body.String())
		assert.JSONEq(t, `{"status":"Not Found"}`, other.Body.String())
		assert.Equal(t, unknown.Body.String(), other.Body.String())
		assert.Equal(t, unknown.Header(), other.Header())
	}

	// a correction that breaks a rule is refused, with and without a query string
	token := tokenOf(platform, orgA, tenancy.PermCdrWrite)
	for _, query := range []string{"", "?dryRun=true"} {
		rr = request(handler, http.MethodPost, target+query, token, `{"mode":"refund","reason":"r"}`)
		assert.Contains(t, []int{http.StatusBadRequest, http.StatusUnprocessableEntity}, rr.Code, rr.Body.String())
	}
	require.Len(t, chain(), 1, "nothing was corrected")

	// with the permission alone: a dry run, then the correction
	rr = request(handler, http.MethodPost, target+"?dryRun=true", token, body)
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	require.Len(t, chain(), 1)
	rr = request(handler, http.MethodPost, target, token, body)
	require.Equal(t, http.StatusCreated, rr.Code, rr.Body.String())
	var result struct {
		Credit struct {
			Id        string `json:"id"`
			OrgId     string `json:"orgId"`
			TotalCost struct {
				ExclVat float64 `json:"exclVat"`
				InclVat float64 `json:"inclVat"`
			} `json:"totalCost"`
			Correction struct {
				Actor string `json:"actor"`
			} `json:"correction"`
		} `json:"credit"`
		Debit struct {
			Id        string `json:"id"`
			Revision  int    `json:"revision"`
			TotalCost struct {
				ExclVat float64 `json:"exclVat"`
				InclVat float64 `json:"inclVat"`
			} `json:"totalCost"`
		} `json:"debit"`
	}
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &result))
	stored := chain()
	require.Len(t, stored, 3)
	assert.Equal(t, stored[1].Id, result.Credit.Id)
	assert.Equal(t, orgA, result.Credit.OrgId)
	assert.Equal(t, -3.3, result.Credit.TotalCost.ExclVat)
	assert.Equal(t, -3.99, result.Credit.TotalCost.InclVat)
	assert.Equal(t, "user:alice", result.Credit.Correction.Actor)
	assert.Equal(t, stored[2].Id, result.Debit.Id)
	assert.Equal(t, 1, result.Debit.Revision)
	assert.Equal(t, 2.5, result.Debit.TotalCost.ExclVat)
	assert.Equal(t, 3.02, result.Debit.TotalCost.InclVat, "with the VAT that the energy had: 3.99 to 3.30")

	// corrected once
	rr = request(handler, http.MethodPost, target, token, body)
	require.Equal(t, http.StatusConflict, rr.Code, rr.Body.String())
	assert.JSONEq(t, `{"status":"Conflict","error":"already_corrected: the CDR was corrected before","currentCdrId":"`+stored[2].Id+`"}`, rr.Body.String())

	// the events of the correction are in the outbox, in the org of the CDR, with the caller
	// as their actor
	var types, actors []string
	_, err := engine.RelayOutboxEvents(ctx, 10, func(_ context.Context, evs []*store.OutboxEvent) (int, error) {
		for _, ev := range evs {
			assert.Equal(t, orgA, ev.OrgId)
			types, actors = append(types, ev.Type), append(actors, ev.Actor)
		}
		return len(evs), nil
	})
	require.NoError(t, err)
	assert.Equal(t, []string{"cdr.created", "cdr.created", "cdr.corrected"}, types)
	assert.Equal(t, []string{"user:alice", "user:alice", "user:alice"}, actors)

	// a manager whose storage keeps no CDRs has nothing to correct them with
	deps.Cdrs = nil
	rr = request(server.NewApiHandler(deps), http.MethodPost, target, token, body)
	require.Equal(t, http.StatusNotImplemented, rr.Code, rr.Body.String())
	assert.JSONEq(t, `{"status":"Not Implemented","error":"the storage engine of the manager does not keep CDRs"}`, rr.Body.String())
}
