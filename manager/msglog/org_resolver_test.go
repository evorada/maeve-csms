// SPDX-License-Identifier: Apache-2.0

package msglog_test

import (
	"context"
	"errors"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	clockTest "k8s.io/utils/clock/testing"

	"github.com/thoughtworks/maeve-csms/manager/msglog"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/store/inmemory"
	"github.com/thoughtworks/maeve-csms/manager/tenancy"
)

// The resolver of the recorder gives a frame the org that the API reads it under.
func TestStationOrgResolver(t *testing.T) {
	ctx := context.Background()
	const defaultOrg = "0193b2c4-0000-7000-8000-0000000000d0"

	t.Run("multi mode", func(t *testing.T) {
		engine := inmemory.NewStore(clockTest.NewFakePassiveClock(recorderNow))
		require.NoError(t, engine.PutTenant(ctx, &store.Tenant{OrgId: orgA, Path: store.OrgPathLabel(orgA), Slug: "tenant-a", OrgKey: "aaaa"}))
		require.NoError(t, engine.PutTenant(ctx, &store.Tenant{OrgId: orgB, Path: store.OrgPathLabel(orgB), Slug: "tenant-b", OrgKey: "bbbb"}))
		suspended, err := engine.SetTenantStatus(ctx, orgB, store.TenantStatusSuspended)
		require.NoError(t, err)
		require.True(t, suspended)
		require.NoError(t, engine.SetChargeStationAuth(ctx, "aaaa.CP001", &store.ChargeStationAuth{OrgId: orgA}))
		// a station that was moved to the other org keeps its station key
		require.NoError(t, engine.SetChargeStationAuth(ctx, "aaaa.MOVED", &store.ChargeStationAuth{OrgId: "0193B2C4-0000-7000-8000-0000000000B2"}))
		resolver := msglog.StationOrgResolver{Stations: &tenancy.Scoper{
			Mode:         tenancy.ModeMulti,
			Tenants:      engine,
			Resolver:     &tenancy.Resolver{Mode: tenancy.ModeMulti, Tenants: engine, Stations: engine, DefaultOrgId: defaultOrg},
			DefaultOrgId: defaultOrg,
		}}

		for stationKey, want := range map[string]string{
			"aaaa.CP001": orgA,
			"aaaa.MOVED": orgB, // in lower case, as the API scopes it
			// not registered yet: the tenant of the org key, also when it is suspended
			"aaaa.NEW": orgA,
			"bbbb.NEW": orgB,
		} {
			got, err := resolver.OrgIdForStationKey(ctx, stationKey)
			require.NoError(t, err, stationKey)
			assert.Equal(t, want, got, stationKey)
		}
		for _, stationKey := range []string{"zzzz.CP001", "CP001", ""} {
			_, err := resolver.OrgIdForStationKey(ctx, stationKey)
			assert.ErrorIs(t, err, msglog.ErrUnknownOrg, stationKey)
		}

		// nothing is recorded for a tenant that is being purged: as for a station of no
		// org, so that what records many stations at once goes on with the others
		_, err = engine.SetTenantStatus(ctx, orgA, store.TenantStatusCancelled)
		require.NoError(t, err)
		require.NoError(t, engine.BeginTenantPurge(ctx, orgA))
		resolver.Stations.(*tenancy.Scoper).Resolver.Invalidate(orgA)
		for _, stationKey := range []string{"aaaa.CP001", "aaaa.NEW"} {
			_, err := resolver.OrgIdForStationKey(ctx, stationKey)
			assert.ErrorIs(t, err, msglog.ErrUnknownOrg, stationKey)
			assert.ErrorIs(t, err, tenancy.ErrTenantPurged, stationKey)
		}
		got, err := resolver.OrgIdForStationKey(ctx, "aaaa.MOVED")
		require.NoError(t, err)
		assert.Equal(t, orgB, got, "a station that left the tenant is not refused with it")
	})

	t.Run("single mode", func(t *testing.T) {
		engine := inmemory.NewStore(clockTest.NewFakePassiveClock(recorderNow))
		require.NoError(t, engine.SetChargeStationAuth(ctx, "CP001", &store.ChargeStationAuth{}))
		require.NoError(t, engine.SetChargeStationAuth(ctx, "CP002", &store.ChargeStationAuth{OrgId: store.LegacyOrgId}))
		resolver := msglog.StationOrgResolver{Stations: &tenancy.Scoper{
			Resolver:     &tenancy.Resolver{Stations: engine, DefaultOrgId: defaultOrg},
			DefaultOrgId: defaultOrg,
		}}
		// every station, registered or not, belongs to the default org
		for _, stationKey := range []string{"CP001", "CP002", "UNKNOWN"} {
			got, err := resolver.OrgIdForStationKey(ctx, stationKey)
			require.NoError(t, err, stationKey)
			assert.Equal(t, defaultOrg, got, stationKey)
		}
	})

	t.Run("a lookup that fails", func(t *testing.T) {
		failure := errors.New("the database is down")
		resolver := msglog.StationOrgResolver{Stations: failingLookup{err: failure}}
		_, err := resolver.OrgIdForStationKey(ctx, "aaaa.CP001")
		assert.ErrorIs(t, err, failure)
		assert.NotErrorIs(t, err, msglog.ErrUnknownOrg)
	})
}

type failingLookup struct{ err error }

func (l failingLookup) StationOrg(context.Context, string) (string, bool, error) {
	return "", false, l.err
}

// scriptedOrgs answers with the org that is set for a station key, and counts.
type scriptedOrgs struct {
	mu    sync.Mutex
	orgs  map[string]string
	errs  map[string]error
	calls map[string]int
}

func newScriptedOrgs() *scriptedOrgs {
	return &scriptedOrgs{orgs: map[string]string{}, errs: map[string]error{}, calls: map[string]int{}}
}

func (o *scriptedOrgs) OrgIdForStationKey(_ context.Context, stationKey string) (string, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.calls[stationKey]++
	if err := o.errs[stationKey]; err != nil {
		return "", err
	}
	if orgId, ok := o.orgs[stationKey]; ok {
		return orgId, nil
	}
	return "", msglog.ErrUnknownOrg
}

func (o *scriptedOrgs) set(stationKey, orgId string, err error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if orgId == "" {
		delete(o.orgs, stationKey)
	} else {
		o.orgs[stationKey] = orgId
	}
	o.errs[stationKey] = err
}

func (o *scriptedOrgs) count(stationKey string) int {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.calls[stationKey]
}

func TestCachingOrgResolver(t *testing.T) {
	ctx := context.Background()

	t.Run("keeps an org for the TTL", func(t *testing.T) {
		clk := clockTest.NewFakePassiveClock(recorderNow)
		inner := newScriptedOrgs()
		inner.set(stationA, orgA, nil)
		resolver := msglog.NewCachingOrgResolver(inner, clk, 5*time.Minute, 10)

		for range 3 {
			got, err := resolver.OrgIdForStationKey(ctx, stationA)
			require.NoError(t, err)
			assert.Equal(t, orgA, got)
		}
		assert.Equal(t, 1, inner.count(stationA))

		// the station moves to another org: seen when the entry has expired
		inner.set(stationA, orgB, nil)
		clk.SetTime(recorderNow.Add(5*time.Minute - time.Nanosecond))
		got, err := resolver.OrgIdForStationKey(ctx, stationA)
		require.NoError(t, err)
		assert.Equal(t, orgA, got)
		clk.SetTime(recorderNow.Add(5 * time.Minute))
		got, err = resolver.OrgIdForStationKey(ctx, stationA)
		require.NoError(t, err)
		assert.Equal(t, orgB, got)
		assert.Equal(t, 2, inner.count(stationA))
	})

	t.Run("keeps an unknown org for 30 seconds at most", func(t *testing.T) {
		clk := clockTest.NewFakePassiveClock(recorderNow)
		inner := newScriptedOrgs()
		resolver := msglog.NewCachingOrgResolver(inner, clk, 5*time.Minute, 10)

		for range 3 {
			_, err := resolver.OrgIdForStationKey(ctx, noOrg)
			assert.ErrorIs(t, err, msglog.ErrUnknownOrg)
		}
		assert.Equal(t, 1, inner.count(noOrg))

		// its tenant is created
		inner.set(noOrg, orgA, nil)
		clk.SetTime(recorderNow.Add(30*time.Second - time.Nanosecond))
		_, err := resolver.OrgIdForStationKey(ctx, noOrg)
		assert.ErrorIs(t, err, msglog.ErrUnknownOrg)
		clk.SetTime(recorderNow.Add(30 * time.Second))
		got, err := resolver.OrgIdForStationKey(ctx, noOrg)
		require.NoError(t, err)
		assert.Equal(t, orgA, got)
		assert.Equal(t, 2, inner.count(noOrg))
	})

	t.Run("a shorter TTL also bounds the unknown org", func(t *testing.T) {
		clk := clockTest.NewFakePassiveClock(recorderNow)
		inner := newScriptedOrgs()
		resolver := msglog.NewCachingOrgResolver(inner, clk, 10*time.Second, 10)
		_, err := resolver.OrgIdForStationKey(ctx, noOrg)
		assert.ErrorIs(t, err, msglog.ErrUnknownOrg)
		clk.SetTime(recorderNow.Add(10 * time.Second))
		_, err = resolver.OrgIdForStationKey(ctx, noOrg)
		assert.ErrorIs(t, err, msglog.ErrUnknownOrg)
		assert.Equal(t, 2, inner.count(noOrg))
	})

	t.Run("does not keep a lookup that failed", func(t *testing.T) {
		clk := clockTest.NewFakePassiveClock(recorderNow)
		inner := newScriptedOrgs()
		failure := errors.New("the database is down")
		inner.set(stationA, orgA, failure)
		resolver := msglog.NewCachingOrgResolver(inner, clk, 5*time.Minute, 10)

		_, err := resolver.OrgIdForStationKey(ctx, stationA)
		assert.ErrorIs(t, err, failure)
		inner.set(stationA, orgA, nil)
		got, err := resolver.OrgIdForStationKey(ctx, stationA)
		require.NoError(t, err)
		assert.Equal(t, orgA, got)
		assert.Equal(t, 2, inner.count(stationA))
	})

	t.Run("keeps the stations that were asked for last", func(t *testing.T) {
		clk := clockTest.NewFakePassiveClock(recorderNow)
		inner := newScriptedOrgs()
		for i := range 4 {
			inner.set("aaaa.CP"+strconv.Itoa(i), orgA, nil)
		}
		resolver := msglog.NewCachingOrgResolver(inner, clk, 5*time.Minute, 3)
		ask := func(i int) {
			got, err := resolver.OrgIdForStationKey(ctx, "aaaa.CP"+strconv.Itoa(i))
			require.NoError(t, err)
			assert.Equal(t, orgA, got)
		}

		ask(0)
		ask(1)
		ask(2)
		ask(0) // CP1 is now the one that was asked for longest ago
		ask(3) // which drops it
		ask(0)
		ask(2)
		ask(3)
		assert.Equal(t, 1, inner.count("aaaa.CP0"))
		assert.Equal(t, 1, inner.count("aaaa.CP2"))
		assert.Equal(t, 1, inner.count("aaaa.CP3"))
		ask(1)
		assert.Equal(t, 2, inner.count("aaaa.CP1"))
	})

	t.Run("defaults", func(t *testing.T) {
		clk := clockTest.NewFakePassiveClock(recorderNow)
		inner := newScriptedOrgs()
		inner.set(stationA, orgA, nil)
		resolver := msglog.NewCachingOrgResolver(inner, clk, 0, 0)
		_, err := resolver.OrgIdForStationKey(ctx, stationA)
		require.NoError(t, err)
		clk.SetTime(recorderNow.Add(msglog.DefaultOrgCacheTTL - time.Nanosecond))
		_, err = resolver.OrgIdForStationKey(ctx, stationA)
		require.NoError(t, err)
		assert.Equal(t, 1, inner.count(stationA))
		clk.SetTime(recorderNow.Add(msglog.DefaultOrgCacheTTL))
		_, err = resolver.OrgIdForStationKey(ctx, stationA)
		require.NoError(t, err)
		assert.Equal(t, 2, inner.count(stationA))
		assert.Equal(t, 5*time.Minute, msglog.DefaultOrgCacheTTL)
	})

	t.Run("concurrent use", func(t *testing.T) {
		clk := clockTest.NewFakePassiveClock(recorderNow)
		inner := newScriptedOrgs()
		for i := range 20 {
			inner.set("aaaa.CP"+strconv.Itoa(i), orgA, nil)
		}
		resolver := msglog.NewCachingOrgResolver(inner, clk, time.Minute, 8)
		var wg sync.WaitGroup
		for worker := range 8 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for i := range 200 {
					got, err := resolver.OrgIdForStationKey(ctx, "aaaa.CP"+strconv.Itoa((i+worker)%20))
					assert.NoError(t, err)
					assert.Equal(t, orgA, got)
				}
			}()
		}
		wg.Wait()
	})
}
