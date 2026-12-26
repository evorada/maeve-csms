// SPDX-License-Identifier: Apache-2.0

package hubs

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thoughtworks/maeve-csms/manager/ocpi/internal/ocpitest"
	"github.com/thoughtworks/maeve-csms/manager/ocpi/v221"
	"github.com/thoughtworks/maeve-csms/manager/store"
)

// maySend asks for the party "<country><party>" with a context that is done right after,
// as that of a request.
func (f *fixture) maySend(t *testing.T, conn *store.OcpiConnection, party string) bool {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ok, err := f.MaySend(ctx, conn, store.OcpiPartyCode{CountryCode: party[:2], PartyId: party[2:]})
	require.NoError(t, err)
	return ok
}

func (f *fixture) set(t *testing.T, conn *store.OcpiConnection, partyId, role, status string) {
	t.Helper()
	_, err := f.store.SetOcpiHubParty(context.Background(), &store.OcpiHubParty{ConnectionId: conn.Id, CountryCode: "NL", PartyId: partyId,
		Role: role, Status: status, LastUpdated: testNow})
	require.NoError(t, err)
}

// pulled records that the whole list of the hub was pulled.
func (f *fixture) pulled(t *testing.T, conn *store.OcpiConnection, at time.Time) {
	t.Helper()
	_, err := f.store.RecordOcpiModuleSync(context.Background(), conn.Id, "hubclientinfo", store.OcpiSyncPull, at, nil)
	require.NoError(t, err)
}

func TestWhoMaySendThroughAHub(t *testing.T) {
	f := newFixture(t)
	conn := f.connection(t, nil)
	f.pulled(t, conn, testNow)
	for _, party := range []string{"DEHUB", "NLEMS", "NLOTH", "NLOTH"} {
		assert.True(t, f.maySend(t, conn, party), "%s, without a list", party)
	}
	assert.Len(t, f.warned, 2, "a warning for each party, none for the hub")
	for _, party := range []string{"nlems", "NLEMSX", "NL\x00MS", "N1EMS"} {
		assert.False(t, f.maySend(t, conn, party), "%q is no party", party)
	}
	assert.Len(t, f.warned, 2)

	f.set(t, conn, "EMS", "EMSP", "CONNECTED")
	f.set(t, conn, "PLA", "EMSP", "PLANNED")
	f.set(t, conn, "OFF", "EMSP", "OFFLINE")
	f.set(t, conn, "NSP", "NSP", "CONNECTED")
	f.set(t, conn, "SUS", "EMSP", "SUSPENDED")
	for party, want := range map[string]bool{"DEHUB": true, "NLEMS": true, "NLPLA": true, "NLOFF": true, "NLNSP": true, "NLSUS": false, "NLOTH": false} {
		assert.Equal(t, want, f.maySend(t, conn, party), party)
	}
	assert.Equal(t, []string{"NLEMS EMSP CONNECTED", "NLNSP NSP CONNECTED", "NLOFF EMSP OFFLINE", "NLPLA EMSP PLANNED", "NLSUS EMSP SUSPENDED"},
		f.lines(t, conn), "a request changes no party")
	assert.Empty(t, f.hub.Requests(), "the list was pulled a moment ago")
}

// A hub can push single parties without a list to pull, or its list cannot be pulled:
// that says nothing of the parties that are missing.
func TestAListThatWasNeverPulledShutsOutNobody(t *testing.T) {
	f := newFixture(t)
	for name, change := range map[string]func(c *store.OcpiConnection){
		"no list to pull":            func(c *store.OcpiConnection) { c.PeerEndpoints = nil },
		"a list that cannot be read": func(c *store.OcpiConnection) { c.PeerEndpoints[0].Url = f.hub.VersionURL() + "/broken" },
	} {
		t.Run(name, func(t *testing.T) {
			conn := f.connection(t, change)
			f.set(t, conn, "EMS", "EMSP", "CONNECTED")
			f.set(t, conn, "SUS", "EMSP", "SUSPENDED")
			warned := len(f.warned)
			for range 2 {
				assert.True(t, f.maySend(t, conn, "NLOTH"))
				assert.False(t, f.maySend(t, conn, "NLSUS"), "the hub said so")
			}
			assert.Len(t, f.warned, warned+1)
			if Offered(conn) {
				require.Eventually(t, func() bool {
					syncs, err := f.store.ListOcpiModuleSyncs(context.Background(), conn.Id)
					return err == nil && len(syncs) == 1 && syncs[0].LastFailureAt != nil
				}, 5*time.Second, 5*time.Millisecond, "the pull is tried")
				assert.True(t, f.maySend(t, conn, "NLOTH"), "after a pull that failed")
			}
			f.pulled(t, conn, testNow)
			assert.Equal(t, !Offered(conn), f.maySend(t, conn, "NLOTH"), "after a pull to the end")
		})
	}
}

func TestTheWarnedPartiesAreBounded(t *testing.T) {
	f := newFixture(t)
	conn := f.connection(t, nil)
	f.warned = map[string]struct{}{}
	for i := range maxWarned {
		f.warned[fmt.Sprint(i)] = struct{}{}
	}
	assert.True(t, f.maySend(t, conn, "NLEMS"))
	assert.Len(t, f.warned, 1)
}

func TestOwnsParty(t *testing.T) {
	f := newFixture(t)
	hub := f.connection(t, nil)
	f.pulled(t, hub, testNow)
	f.set(t, hub, "EMS", "EMSP", "CONNECTED")
	f.set(t, hub, "SUS", "EMSP", "SUSPENDED")
	direct := f.connection(t, func(c *store.OcpiConnection) {
		c.Kind, c.PeerRoles = store.OcpiConnectionKindDirect, []store.OcpiPeerRole{{Role: "EMSP", CountryCode: "NL", PartyId: "EMS"}, {Role: "EMSP", CountryCode: "NL", PartyId: "EM2"}}
	})
	for name, tc := range map[string]struct {
		conn        *store.OcpiConnection
		from, owner string
		want        bool
	}{
		"the party itself":                        {hub, "NLEMS", "NLEMS", true},
		"the hub for a party behind it":           {hub, "DEHUB", "NLEMS", true},
		"the hub for itself":                      {hub, "DEHUB", "DEHUB", true},
		"the hub for a party that it suspended":   {hub, "DEHUB", "NLSUS", false},
		"the hub for a party that is not in it":   {hub, "DEHUB", "NLOTH", false},
		"a party for another one":                 {hub, "NLOTH", "NLEMS", false},
		"an eMSP for its second party":            {direct, "NLEMS", "NLEM2", true},
		"an eMSP for a party that is not its own": {direct, "NLEMS", "NLOTH", false},
	} {
		got, err := f.OwnsParty(context.Background(), tc.conn, store.OcpiPartyCode{CountryCode: tc.from[:2], PartyId: tc.from[2:]},
			store.OcpiPartyCode{CountryCode: tc.owner[:2], PartyId: tc.owner[2:]})
		require.NoError(t, err)
		assert.Equal(t, tc.want, got, name)
	}
}

func TestARefusedPartyMaySendAfterThePullThatItStarted(t *testing.T) {
	f := newFixture(t)
	conn := f.connection(t, nil)
	f.pulled(t, conn, testNow.Add(-time.Hour))
	f.set(t, conn, "EMS", "EMSP", "CONNECTED")
	f.hub.Script("GET", listPath, ocpitest.Scripted{Delay: 50 * time.Millisecond, Times: 1,
		Data: []any{info("NEW", v221.RoleEMSP, v221.ConnectionStatusConnected, testNow)}})

	// none of many requests at once waits for the pull, and one of them starts it
	var requests sync.WaitGroup
	for range 50 {
		requests.Go(func() { assert.False(t, f.maySend(t, conn, "NLNEW")) })
	}
	requests.Wait()
	require.Eventually(t, func() bool { return f.maySend(t, conn, "NLNEW") }, 5*time.Second, 5*time.Millisecond)
	assert.Len(t, f.requests(), 1)
	require.Eventually(t, func() bool { return f.pullOf(t, conn).LastSuccessAt.Equal(testNow) }, 5*time.Second, 5*time.Millisecond)

	// another one that it does not know: not before 5 minutes have passed
	f.clock.Step(repullInterval - time.Second)
	assert.False(t, f.maySend(t, conn, "NLOTH"))
	f.clock.Step(time.Second)
	f.page(nil, info("OTH", v221.RoleEMSP, v221.ConnectionStatusPlanned, testNow))
	assert.False(t, f.maySend(t, conn, "NLOTH"))
	require.Eventually(t, func() bool { return f.maySend(t, conn, "NLOTH") }, 5*time.Second, 5*time.Millisecond)
	assert.Len(t, f.requests(), 2)
}

func TestAPullOfAnotherReplicaCounts(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	conn := f.connection(t, nil)
	f.set(t, conn, "EMS", "EMSP", "CONNECTED")
	f.pulled(t, conn, testNow.Add(-time.Hour))
	failed := "the hub is down"
	_, err := f.store.RecordOcpiModuleSync(ctx, conn.Id, "hubclientinfo", store.OcpiSyncPull, testNow.Add(-4*time.Minute), &failed)
	require.NoError(t, err)

	next := func() time.Time {
		f.mu.Lock()
		defer f.mu.Unlock()
		return f.nextPull[conn.Id]
	}
	assert.False(t, f.maySend(t, conn, "NLNEW"))
	require.Eventually(t, func() bool { return next().Equal(testNow.Add(time.Minute)) }, 5*time.Second, 5*time.Millisecond)
	assert.Empty(t, f.requests())

	f.clock.Step(time.Minute)
	f.page(nil, info("NEW", v221.RoleEMSP, v221.ConnectionStatusConnected, testNow))
	assert.False(t, f.maySend(t, conn, "NLNEW"))
	require.Eventually(t, func() bool { return f.maySend(t, conn, "NLNEW") }, 5*time.Second, 5*time.Millisecond)
	assert.Len(t, f.requests(), 1)
}

func TestNoPullAfterTheManagerStops(t *testing.T) {
	f := newFixture(t)
	conn := f.connection(t, nil)
	f.pulled(t, conn, testNow.Add(-time.Hour))
	f.set(t, conn, "EMS", "EMSP", "CONNECTED")
	background, stop := context.WithCancel(context.Background())
	stop()
	f.Background = background
	assert.False(t, f.maySend(t, conn, "NLNEW"))
	assert.Never(t, func() bool {
		last := f.pullOf(t, conn)
		return len(f.requests()) > 0 || last.LastFailureAt != nil || !last.LastSuccessAt.Equal(testNow.Add(-time.Hour))
	}, 100*time.Millisecond, 10*time.Millisecond)
}
