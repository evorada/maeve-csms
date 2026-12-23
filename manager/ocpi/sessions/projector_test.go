// SPDX-License-Identifier: Apache-2.0

package sessions_test

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thoughtworks/maeve-csms/manager/money"
	"github.com/thoughtworks/maeve-csms/manager/ocpi/sessions"
	"github.com/thoughtworks/maeve-csms/manager/ocpi/v221"
	"github.com/thoughtworks/maeve-csms/manager/rating"
	"github.com/thoughtworks/maeve-csms/manager/store"
)

func TestSessionThatStarts(t *testing.T) {
	f := newFixture(t)
	a := f.authorize(t, testStation, roamingToken, store.OcpiAuthMethodCommand)
	f.start(t, testStation, "tx-1", roamingToken)
	f.event(t, testStation, "tx-1", sessions.KindStarted)

	rec := f.record(t, testStation, "tx-1")
	require.NotNil(t, rec)
	assert.Equal(t, testOrg, rec.OrgId)
	assert.Equal(t, "party-a", rec.PartyRef)
	assert.Equal(t, f.conn.Id, rec.ConnectionId)
	assert.Equal(t, "NL", rec.EmspCountryCode)
	assert.Equal(t, "EMS", rec.EmspPartyId)
	assert.Equal(t, store.OcpiSessionStatusActive, rec.Status)
	require.NotNil(t, rec.AuthorizationId)
	assert.Equal(t, a.Id, *rec.AuthorizationId)

	s := f.session(t, rec)
	assert.Equal(t, rec.Id, s.Id)
	assert.Equal(t, "DE", s.CountryCode)
	assert.Equal(t, "ACM", s.PartyId)
	assert.Equal(t, "LOC-1", s.LocationId)
	assert.Equal(t, "1", s.ConnectorId)
	assert.Equal(t, v221.AuthMethodCommand, s.AuthMethod)
	assert.Equal(t, "REF-1", *s.AuthorizationReference)
	assert.Equal(t, roamingToken, s.CdrToken.Uid)
	assert.Equal(t, "EUR", s.Currency, "the default currency of a session without a price")

	items := f.pending(t)
	require.Len(t, items, 1)
	assert.Equal(t, "sessions", items[0].Module)
	assert.Equal(t, rec.Id, items[0].ObjectKey)
	assert.Equal(t, store.OcpiPushPut, items[0].Operation)
	assert.Equal(t, testNow, items[0].NextAttemptAt)
	assert.Equal(t, "NL", *items[0].ToCountryCode)
	assert.Equal(t, "EMS", *items[0].ToPartyId)

	t.Run("the authorization is not taken again", func(t *testing.T) {
		got, err := f.store.FindOcpiAuthorization(context.Background(), testOrg, testStation, roamingToken, f.clock.Now())
		require.NoError(t, err)
		assert.Nil(t, got)
	})
}

func TestUpdatesOfASessionArePatchedAtMostOnceAMinute(t *testing.T) {
	f := newFixture(t)
	f.start(t, testStation, "tx-1", roamingToken)
	f.event(t, testStation, "tx-1", sessions.KindStarted)
	pushedAt := f.clock.Now()
	f.deliver(t)

	for i := 1; i <= 10; i++ {
		f.clock.Step(5 * time.Second)
		f.meter(t, testStation, "tx-1", float64(1000+100*i))
		f.event(t, testStation, "tx-1", sessions.KindUpdated)
	}
	items := f.pending(t)
	require.Len(t, items, 1, "the updates are one push")
	assert.Equal(t, store.OcpiPushPatch, items[0].Operation)
	assert.Equal(t, pushedAt.Add(time.Minute), items[0].NextAttemptAt, "a minute after the last push")
	s := f.session(t, f.record(t, testStation, "tx-1"))
	assert.Equal(t, 1.0, s.Kwh, "the stored session is the newest")
	assert.Equal(t, f.clock.Now(), s.LastUpdated.Time)
}

func TestUnchangedSessionIsNotWrittenAgain(t *testing.T) {
	f := newFixture(t)
	f.start(t, testStation, "tx-1", roamingToken)
	f.event(t, testStation, "tx-1", sessions.KindStarted)
	f.deliver(t)
	before := f.record(t, testStation, "tx-1")

	f.clock.Step(time.Minute)
	f.event(t, testStation, "tx-1", sessions.KindUpdated)
	after := f.record(t, testStation, "tx-1")
	assert.Equal(t, before.LastUpdated, after.LastUpdated)
	assert.JSONEq(t, string(before.Data), string(after.Data))
	assert.Empty(t, f.pending(t))
}

func TestSessionThatCompletes(t *testing.T) {
	f := newFixture(t)
	f.rater.result = &rating.Result{Currency: "EUR", TotalEnergyWh: 4000, ChargingPeriods: []rating.ChargingPeriod{
		{StartDateTime: testNow, Dimensions: []rating.Dimension{{Type: "ENERGY", Volume: 4}}}},
		Breakdown: rating.PriceBreakdown{Total: money.Price{ExclVat: 12000, InclVat: 14280}}}
	f.start(t, testStation, "tx-1", roamingToken)
	f.event(t, testStation, "tx-1", sessions.KindStarted)
	f.deliver(t)

	f.clock.Step(time.Hour)
	f.stop(t, testStation, "tx-1", roamingToken, 5000)
	f.event(t, testStation, "tx-1", sessions.KindCompleted)

	rec := f.record(t, testStation, "tx-1")
	assert.Equal(t, store.OcpiSessionStatusCompleted, rec.Status)
	s := f.session(t, rec)
	assert.Equal(t, v221.SessionStatusCompleted, s.Status)
	require.NotNil(t, s.EndDateTime)
	assert.Equal(t, f.clock.Now(), s.EndDateTime.Time)
	assert.Equal(t, 4.0, s.Kwh)
	assert.Equal(t, 1.428, *s.TotalCost.InclVat)
	items := f.pending(t)
	require.Len(t, items, 1)
	assert.Equal(t, store.OcpiPushPut, items[0].Operation, "the end is sent whole")
	assert.Equal(t, f.clock.Now(), items[0].NextAttemptAt, "at once")
}

func TestSessionsThatAreNotProjected(t *testing.T) {
	t.Run("a transaction at a station without a location", func(t *testing.T) {
		f := newFixture(t)
		f.start(t, bareStation, "tx-1", roamingToken)
		f.event(t, bareStation, "tx-1", sessions.KindStarted)
		assert.Nil(t, f.record(t, bareStation, "tx-1"))
		assert.Empty(t, f.pending(t))
	})

	t.Run("a transaction of a local token", func(t *testing.T) {
		f := newFixture(t)
		f.start(t, testStation, "tx-1", localToken)
		f.event(t, testStation, "tx-1", sessions.KindStarted)
		f.event(t, testStation, "tx-1", sessions.KindUpdated)
		assert.Nil(t, f.record(t, testStation, "tx-1"))
		assert.Empty(t, f.pending(t))
	})

	t.Run("a transaction that does not exist", func(t *testing.T) {
		f := newFixture(t)
		f.event(t, testStation, "tx-404", sessions.KindStarted)
		assert.Empty(t, f.pending(t))
	})
}

func TestSessionsOfATenantWhateverItsBilling(t *testing.T) {
	ctx := context.Background()
	for _, status := range []store.TenantStatus{store.TenantStatusSuspended, store.TenantStatusCancelled} {
		t.Run(string(status)+" is projected", func(t *testing.T) {
			f := newFixture(t)
			_, err := f.store.SetTenantStatus(ctx, testOrg, status)
			require.NoError(t, err)
			f.start(t, testStation, "tx-1", roamingToken)
			f.event(t, testStation, "tx-1", sessions.KindStarted)
			require.NotNil(t, f.record(t, testStation, "tx-1"))
			c := f.cdr(t, testStation, "tx-1", 0, store.CdrFinancialTypeDebit, nil)
			require.NoError(t, f.projector.OnCdrCreated(ctx, testOrg, c.Id))
			assert.Len(t, f.pending(t), 2, "the session and the CDR")
		})
	}

	t.Run("nothing is projected for a tenant whose data is being deleted", func(t *testing.T) {
		f := newFixture(t)
		f.start(t, testStation, "tx-1", roamingToken)
		f.event(t, testStation, "tx-1", sessions.KindStarted)
		f.deliver(t)
		_, err := f.store.SetTenantStatus(ctx, testOrg, store.TenantStatusCancelled)
		require.NoError(t, err)
		require.NoError(t, f.store.BeginTenantPurge(ctx, testOrg))

		f.start(t, testStation, "tx-2", roamingToken)
		f.event(t, testStation, "tx-2", sessions.KindStarted)
		assert.Nil(t, f.record(t, testStation, "tx-2"))
		f.clock.Step(time.Minute)
		f.stop(t, testStation, "tx-1", roamingToken, 3000)
		f.event(t, testStation, "tx-1", sessions.KindCompleted)
		assert.Equal(t, store.OcpiSessionStatusActive, f.record(t, testStation, "tx-1").Status)
		c := f.cdr(t, testStation, "tx-1", 0, store.CdrFinancialTypeDebit, nil)
		require.NoError(t, f.projector.OnCdrCreated(ctx, testOrg, c.Id))
		assert.Empty(t, f.pending(t))
	})
}

// failingSessions is a store whose writes of OCPI sessions fail.
type failingSessions struct{ store.OcpiSessionStore }

func (failingSessions) UpsertOcpiSession(context.Context, *store.OcpiSessionRecord) error {
	return errors.New("the database is gone")
}

func TestErrorOfTheProjectorLeavesTheTransaction(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	f.projector.Sessions = failingSessions{f.store}
	f.start(t, testStation, "tx-1", roamingToken)
	before, err := f.store.FindTransaction(ctx, testStation, "tx-1")
	require.NoError(t, err)

	assert.Error(t, f.projector.OnSessionEvent(ctx, testOrg, testStation, "tx-1", sessions.KindStarted), "the consumer retries")
	f.rater.err = errors.New("no tariffs today")
	f.projector.Sessions = f.store
	assert.Error(t, f.projector.OnSessionEvent(ctx, testOrg, testStation, "tx-1", sessions.KindStarted))

	after, err := f.store.FindTransaction(ctx, testStation, "tx-1")
	require.NoError(t, err)
	assert.Equal(t, before, after)
	assert.Nil(t, f.record(t, testStation, "tx-1"))

	f.rater.err = store.ErrNotFound
	f.event(t, testStation, "tx-1", sessions.KindStarted)
	assert.NotNil(t, f.record(t, testStation, "tx-1"), "a transaction that the rating knows nothing of has no price")
}

// failingPushes is a push queue that takes nothing.
type failingPushes struct{ store.OcpiPushStore }

func (failingPushes) EnqueueOcpiPush(context.Context, *store.OcpiPushItem) error {
	return errors.New("the database is gone")
}

func TestEndOfASessionIsSentWhenItsFirstEnqueueFailed(t *testing.T) {
	f := newFixture(t)
	f.start(t, testStation, "tx-1", roamingToken)
	f.event(t, testStation, "tx-1", sessions.KindStarted)
	f.deliver(t)
	f.clock.Step(time.Hour)
	f.stop(t, testStation, "tx-1", roamingToken, 5000)

	f.projector.Pushes = failingPushes{f.store}
	assert.Error(t, f.projector.OnSessionEvent(context.Background(), testOrg, testStation, "tx-1", sessions.KindCompleted))
	f.projector.Pushes = f.store
	f.event(t, testStation, "tx-1", sessions.KindCompleted) // JetStream delivers it again

	items := f.pending(t)
	require.Len(t, items, 1)
	assert.Equal(t, store.OcpiPushPut, items[0].Operation)
	assert.Equal(t, store.OcpiSessionStatusCompleted, f.record(t, testStation, "tx-1").Status)
}

func TestCdrs(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	f.start(t, testStation, "tx-1", roamingToken)
	f.event(t, testStation, "tx-1", sessions.KindStarted)
	f.clock.Step(time.Hour)
	f.stop(t, testStation, "tx-1", roamingToken, 5000)
	f.event(t, testStation, "tx-1", sessions.KindCompleted)
	f.deliver(t)
	rec := f.record(t, testStation, "tx-1")

	debit := f.cdr(t, testStation, "tx-1", 0, store.CdrFinancialTypeDebit, nil)
	require.NoError(t, f.projector.OnCdrCreated(ctx, testOrg, debit.Id))
	stored, err := f.store.GetOcpiCdr(ctx, debit.Id)
	require.NoError(t, err)
	require.NotNil(t, stored)
	assert.Equal(t, rec.Id, *stored.SessionId)
	assert.Equal(t, f.conn.Id, stored.ConnectionId)
	assert.False(t, stored.Credit)
	var cdr v221.CDR
	require.NoError(t, json.Unmarshal(stored.Data, &cdr))
	assert.Equal(t, debit.OcpiId, cdr.Id)
	assert.Equal(t, rec.Id, *cdr.SessionId)
	assert.Equal(t, roamingToken, cdr.CdrToken.Uid)

	t.Run("a correction: the credit CDR and the new debit CDR", func(t *testing.T) {
		credit := f.cdr(t, testStation, "tx-1", 0, store.CdrFinancialTypeCredit, &debit.Id)
		again := f.cdr(t, testStation, "tx-1", 1, store.CdrFinancialTypeDebit, nil)
		require.NoError(t, f.projector.OnCdrCreated(ctx, testOrg, credit.Id))
		require.NoError(t, f.projector.OnCdrCreated(ctx, testOrg, again.Id))

		storedCredit, err := f.store.GetOcpiCdr(ctx, credit.Id)
		require.NoError(t, err)
		require.NotNil(t, storedCredit)
		assert.True(t, storedCredit.Credit)
		var c v221.CDR
		require.NoError(t, json.Unmarshal(storedCredit.Data, &c))
		assert.True(t, *c.Credit)
		assert.Equal(t, debit.OcpiId, *c.CreditReferenceId)
		storedAgain, err := f.store.GetOcpiCdr(ctx, again.Id)
		require.NoError(t, err)
		require.NotNil(t, storedAgain)
		assert.False(t, storedAgain.Credit)

		var posts []string
		for _, item := range f.pending(t) {
			assert.Equal(t, "cdrs", item.Module)
			assert.Equal(t, store.OcpiPushPost, item.Operation)
			posts = append(posts, item.ObjectKey)
		}
		assert.ElementsMatch(t, []string{debit.Id, credit.Id, again.Id}, posts)
	})

	t.Run("a delivered CDR is not sent again", func(t *testing.T) {
		f.deliver(t)
		require.NoError(t, f.store.MarkOcpiCdrDelivered(ctx, debit.Id, f.conn.Id, f.clock.Now(), nil))
		require.NoError(t, f.projector.OnCdrCreated(ctx, testOrg, debit.Id))
		assert.Empty(t, f.pending(t))
	})

	t.Run("the CDR of a local session is not projected", func(t *testing.T) {
		f.start(t, testStation, "tx-2", localToken)
		f.stop(t, testStation, "tx-2", localToken, 2000)
		local := f.cdr(t, testStation, "tx-2", 0, store.CdrFinancialTypeDebit, nil)
		require.NoError(t, f.projector.OnCdrCreated(ctx, testOrg, local.Id))
		got, err := f.store.GetOcpiCdr(ctx, local.Id)
		require.NoError(t, err)
		assert.Nil(t, got)
		assert.Empty(t, f.pending(t))
	})

	t.Run("a CDR that comes before the events of its session projects the session first", func(t *testing.T) {
		f.start(t, testStation, "tx-3", roamingToken)
		f.stop(t, testStation, "tx-3", roamingToken, 2000)
		early := f.cdr(t, testStation, "tx-3", 0, store.CdrFinancialTypeDebit, nil)
		require.NoError(t, f.projector.OnCdrCreated(ctx, testOrg, early.Id))
		rec := f.record(t, testStation, "tx-3")
		require.NotNil(t, rec)
		assert.Equal(t, store.OcpiSessionStatusCompleted, rec.Status)
		modules := map[string]int{}
		for _, item := range f.pending(t) {
			modules[item.Module]++
		}
		assert.Equal(t, map[string]int{"sessions": 1, "cdrs": 1}, modules)
	})
}

func TestTariffsOfSessionsAndCdrs(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	version := func(tariffType *store.TariffType, price money.Amount) *store.TariffVersion {
		return &store.TariffVersion{Currency: "EUR", Type: tariffType, CreatedBy: "user:alice",
			Elements: []store.TariffElement{{PriceComponents: []store.PriceComponent{{Type: store.PriceComponentEnergy, Price: price, StepSize: 1}}}}}
	}
	tariff := &store.Tariff{OrgId: testOrg, PartyRef: "party-a", OcpiId: "REGULAR", Name: "Regular"}
	first := version(nil, 3456)
	require.NoError(t, f.store.CreateTariff(ctx, tariff, first))
	f.rater.result = &rating.Result{Currency: "EUR", TariffId: tariff.Id, TariffVersion: 1, ChargingPeriods: []rating.ChargingPeriod{
		{StartDateTime: testNow, TariffId: tariff.Id, Dimensions: []rating.Dimension{{Type: "ENERGY", Volume: 1}}}}}
	// priced gives the tariff of the charging period of a new session
	priced := func(txId string) *string {
		t.Helper()
		f.start(t, testStation, txId, roamingToken)
		f.event(t, testStation, txId, sessions.KindStarted)
		periods := f.session(t, f.record(t, testStation, txId)).ChargingPeriods
		require.Len(t, periods, 1)
		return periods[0].TariffId
	}
	assert.Equal(t, ptr("REGULAR"), priced("tx-1"))
	f.stop(t, testStation, "tx-1", roamingToken, 5000)
	debit := f.cdr(t, testStation, "tx-1", 0, store.CdrFinancialTypeDebit, nil, func(c *store.Cdr) {
		c.TariffId, c.TariffVersion, c.Tariff = &tariff.Id, ptr(1), first
	})
	fallback := f.cdr(t, testStation, "tx-1", 1, store.CdrFinancialTypeDebit, nil)

	payment := store.TariffTypeAdHocPayment
	require.NoError(t, f.store.AddTariffVersion(ctx, tariff.Id, 1, version(&payment, 9999)))
	assert.Nil(t, priced("tx-2"), "the eMSP cannot read a tariff of ad hoc payments")
	require.NoError(t, f.store.DeleteTariff(ctx, tariff.Id))

	rendered := func(cdr *store.Cdr) v221.CDR {
		t.Helper()
		require.NoError(t, f.projector.OnCdrCreated(ctx, testOrg, cdr.Id))
		stored, err := f.store.GetOcpiCdr(ctx, cdr.Id)
		require.NoError(t, err)
		require.NotNil(t, stored)
		var out v221.CDR
		require.NoError(t, json.Unmarshal(stored.Data, &out))
		return out
	}
	cdr := rendered(debit)
	require.Len(t, cdr.Tariffs, 1, "the version that it was priced with, although the tariff changed and is deleted")
	assert.Equal(t, []string{"DE", "ACM", "REGULAR"}, []string{cdr.Tariffs[0].CountryCode, cdr.Tariffs[0].PartyId, cdr.Tariffs[0].Id})
	assert.Equal(t, 0.3456, cdr.Tariffs[0].Elements[0].PriceComponents[0].Price)
	assert.Nil(t, rendered(fallback).Tariffs, "a CDR with the price of the manager has no tariff")
}

func TestConnectorOfASession(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	require.NoError(t, f.store.CreateTransaction(ctx, testStation, "tx-1", roamingToken, "ISO14443", nil, 0, false))
	require.NoError(t, f.store.UpdateTransactionDetails(ctx, testStation, "tx-1", &store.TransactionDetails{
		EvseId: ptr(1), ConnectorId: ptr(2), StartedAt: ptr(f.clock.Now())}))
	f.event(t, testStation, "tx-1", sessions.KindStarted)
	s := f.session(t, f.record(t, testStation, "tx-1"))
	assert.Equal(t, "2B", s.ConnectorId, "the OCPI id of the connector of the transaction")
}

// A whitelisted token at a location that its eMSP does not see: the eMSP would refuse a
// session at a place that it does not know. An authorization says that it was asked.
func TestSessionAtALocationThatTheEmspDoesNotSee(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	evse, err := f.store.LookupAssetEvseByOcpp(ctx, testStation, 1)
	require.NoError(t, err)
	loc, err := f.store.LookupAssetLocation(ctx, evse.LocationId)
	require.NoError(t, err)
	loc.Publish = false
	require.NoError(t, f.store.UpdateAssetLocation(ctx, loc))

	f.start(t, testStation, "tx-1", roamingToken)
	f.event(t, testStation, "tx-1", sessions.KindStarted)
	assert.Nil(t, f.record(t, testStation, "tx-1"))

	f.authorize(t, testStation, roamingToken, store.OcpiAuthMethodCommand)
	f.start(t, testStation, "tx-2", roamingToken)
	f.event(t, testStation, "tx-2", sessions.KindStarted)
	assert.NotNil(t, f.record(t, testStation, "tx-2"))
}

// The clock of a charge station may be fast: its session still takes the authorization
// that is valid now.
func TestSessionOfAStationWhoseClockIsFast(t *testing.T) {
	f := newFixture(t)
	a := f.authorize(t, testStation, roamingToken, store.OcpiAuthMethodCommand)
	f.clock.Step(time.Hour)
	f.start(t, testStation, "tx-1", roamingToken)
	f.clock.SetTime(testNow)
	f.event(t, testStation, "tx-1", sessions.KindStarted)

	rec := f.record(t, testStation, "tx-1")
	require.NotNil(t, rec)
	assert.Equal(t, &a.Id, rec.AuthorizationId)
}
