// SPDX-License-Identifier: Apache-2.0

package push_test

import (
	"context"
	"encoding/json"
	"fmt"
	"k8s.io/utils/clock"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thoughtworks/maeve-csms/manager/events"
	"github.com/thoughtworks/maeve-csms/manager/ocpi/internal/ocpitest"
	"github.com/thoughtworks/maeve-csms/manager/ocpi/v221"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/store/inmemory"
)

func TestPushOfALocation(t *testing.T) {
	f := newFixture(t)
	conn := f.connection(t, store.OcpiConnectionKindDirect)
	loc, evse := f.location(t, "LOC1", true)
	f.enqueue(t, conn, loc.Id, store.OcpiPushPut)

	assert.Equal(t, 1, f.process(t))
	requests := f.emsp.RequestsTo(http.MethodPut, locationsPath+"LOC1")
	require.Len(t, requests, 1)
	r := requests[0]
	for header, want := range map[string]string{
		"OCPI-from-country-code": "DE", "OCPI-from-party-id": "ACM", "OCPI-to-country-code": "NL", "OCPI-to-party-id": "EMS",
	} {
		assert.Equal(t, want, r.Header.Get(header), header)
	}
	assert.Equal(t, "token-of-connection-1", r.Token)

	// what a typical eMSP reads from a location it gets
	var got struct {
		CountryCode string `json:"country_code"`
		PartyId     string `json:"party_id"`
		Id          string `json:"id"`
		Publish     *bool  `json:"publish"`
		Address     string `json:"address"`
		City        string `json:"city"`
		Country     string `json:"country"`
		Coordinates struct {
			Latitude  string `json:"latitude"`
			Longitude string `json:"longitude"`
		} `json:"coordinates"`
		TimeZone string `json:"time_zone"`
		Evses    []struct {
			Uid        string `json:"uid"`
			Status     string `json:"status"`
			Connectors []struct {
				Id        string `json:"id"`
				Standard  string `json:"standard"`
				Format    string `json:"format"`
				PowerType string `json:"power_type"`
			} `json:"connectors"`
		} `json:"evses"`
		LastUpdated string `json:"last_updated"`
	}
	require.NoError(t, json.Unmarshal(r.Body, &got))
	assert.Equal(t, "DE", got.CountryCode)
	assert.Equal(t, "ACM", got.PartyId)
	assert.Equal(t, "LOC1", got.Id)
	assert.Equal(t, "DEU", got.Country)
	assert.Equal(t, "52.520000", got.Coordinates.Latitude)
	assert.Equal(t, "Europe/Berlin", got.TimeZone)
	require.Len(t, got.Evses, 1)
	assert.Equal(t, evse.Id, got.Evses[0].Uid)
	assert.Equal(t, "UNKNOWN", got.Evses[0].Status)
	assert.Equal(t, "1", got.Evses[0].Connectors[0].Id)
	assert.NotEmpty(t, got.LastUpdated)

	assert.Empty(t, f.pushes(t, conn, ""), "a delivered push is done")
	sync := f.syncOf(t, conn)
	require.NotNil(t, sync)
	assert.Equal(t, testNow, *sync.LastSuccessAt)
	assert.Zero(t, sync.ConsecutiveFailures)
	assert.Empty(t, f.events.events())
}

func TestPushOfAnEvseThePeerDoesNotKnow(t *testing.T) {
	f := newFixture(t)
	conn := f.connection(t, store.OcpiConnectionKindDirect)
	loc, evse := f.location(t, "LOC1", true)
	path := locationsPath + "LOC1/" + evse.Id
	f.emsp.Script(http.MethodPatch, path, ocpitest.Scripted{HTTPStatus: http.StatusNotFound, StatusCode: v221.StatusUnknownLocation})
	f.enqueue(t, conn, loc.Id+"/"+evse.Id, store.OcpiPushPatch)

	f.process(t)
	patches := f.emsp.RequestsTo(http.MethodPatch, path)
	require.Len(t, patches, 1)
	patch := decodeBody[v221.EVSEStatusPatch](t, patches[0])
	assert.Equal(t, v221.StatusUnknown, patch.Status)
	assert.Equal(t, evse.UpdatedAt.Truncate(time.Second), patch.LastUpdated.UTC())
	pending := f.pushes(t, conn, store.OcpiPushPending)
	require.Len(t, pending, 1)
	assert.Equal(t, store.OcpiPushPut, pending[0].Operation, "the next attempt sends the whole EVSE")
	assert.Equal(t, testNow, pending[0].NextAttemptAt)

	f.process(t)
	puts := f.emsp.RequestsTo(http.MethodPut, path)
	require.Len(t, puts, 1)
	assert.Equal(t, evse.Id, decodeBody[v221.EVSE](t, puts[0]).Uid)
	assert.Empty(t, f.pushes(t, conn, ""))
}

func TestPushesThatFail(t *testing.T) {
	put := func(t *testing.T, f *fixture, answer ocpitest.Scripted) (*store.OcpiConnection, string) {
		conn := f.connection(t, store.OcpiConnectionKindDirect)
		loc, _ := f.location(t, "LOC1", true)
		f.emsp.Script(http.MethodPut, locationsPath+"LOC1", answer)
		f.enqueue(t, conn, loc.Id, store.OcpiPushPut)
		return conn, loc.Id
	}

	t.Run("an answer of HTTP 503 is retried with a growing backoff", func(t *testing.T) {
		f := newFixture(t)
		conn, _ := put(t, f, ocpitest.Scripted{HTTPStatus: http.StatusServiceUnavailable, StatusCode: v221.StatusServerError})
		f.process(t)
		item := f.pushes(t, conn, store.OcpiPushPending)[0]
		assert.Equal(t, 1, item.Attempts)
		assert.WithinRange(t, item.NextAttemptAt, testNow.Add(8*time.Second), testNow.Add(12*time.Second))
		assert.Contains(t, *item.LastError, "HTTP 503")

		f.clock.SetTime(item.NextAttemptAt)
		f.process(t)
		again := f.pushes(t, conn, store.OcpiPushPending)[0]
		assert.Equal(t, 2, again.Attempts)
		assert.WithinRange(t, again.NextAttemptAt, item.NextAttemptAt.Add(16*time.Second), item.NextAttemptAt.Add(24*time.Second))
		assert.Equal(t, 2, f.syncOf(t, conn).ConsecutiveFailures)
		assert.Empty(t, f.events.events(), "below the threshold")
	})

	t.Run("an answer with the status code 2001 fails for good", func(t *testing.T) {
		f := newFixture(t)
		conn, locationId := put(t, f, ocpitest.Scripted{StatusCode: v221.StatusInvalidParameters, StatusMessage: "invalid location"})
		f.process(t)
		failed := f.pushes(t, conn, store.OcpiPushFailed)
		require.Len(t, failed, 1)
		assert.Contains(t, *failed[0].LastError, "invalid location")
		evs := f.events.events()
		require.Len(t, evs, 1)
		assert.Equal(t, events.TypeOcpiModuleSyncFailed, evs[0].Type)
		assert.Equal(t, testOrg, evs[0].OrgId)
		assert.Equal(t, events.ResourceOcpiConnection, evs[0].ResourceType)
		assert.Equal(t, events.OcpiModuleSyncFailedData{ConnectionId: conn.Id, PartyRef: "party-a", Module: "locations", Direction: "push",
			ObjectKey: locationId, ConsecutiveFailures: 1, Error: *failed[0].LastError}, evs[0].Data)
	})

	t.Run("an answer of HTTP 401 is retried", func(t *testing.T) {
		f := newFixture(t)
		conn, _ := put(t, f, ocpitest.Scripted{HTTPStatus: http.StatusUnauthorized, StatusCode: v221.StatusClientError})
		f.process(t)
		assert.Len(t, f.pushes(t, conn, store.OcpiPushPending), 1)
		assert.Empty(t, f.pushes(t, conn, store.OcpiPushFailed))
	})

	t.Run("a push older than max_age fails at its next failure", func(t *testing.T) {
		f := newFixture(t)
		conn, _ := put(t, f, ocpitest.Scripted{HTTPStatus: http.StatusBadGateway})
		f.clock.Step(25 * time.Hour)
		f.process(t)
		failed := f.pushes(t, conn, store.OcpiPushFailed)
		require.Len(t, failed, 1)
		assert.Contains(t, *failed[0].LastError, "given up after 24h0m0s")
		assert.Len(t, f.events.events(), 1)
	})

	t.Run("ocpi.module.sync_failed is emitted once at the threshold", func(t *testing.T) {
		f := newFixture(t)
		conn, _ := put(t, f, ocpitest.Scripted{HTTPStatus: http.StatusServiceUnavailable})
		for range 4 {
			f.process(t)
			f.clock.SetTime(f.pushes(t, conn, store.OcpiPushPending)[0].NextAttemptAt)
		}
		assert.Equal(t, 4, f.syncOf(t, conn).ConsecutiveFailures)
		evs := f.events.events()
		require.Len(t, evs, 1)
		assert.Equal(t, 3, evs[0].Data.(events.OcpiModuleSyncFailedData).ConsecutiveFailures)
	})
}

func TestPushesToConnectionsThatDoNotTakeThem(t *testing.T) {
	for name, tc := range map[string]struct {
		change  func(c *store.OcpiConnection)
		pending bool
	}{
		"suspended: deferred":   {change: func(c *store.OcpiConnection) { c.Status = store.OcpiConnectionStatusSuspended }, pending: true},
		"closed: dropped":       {change: func(c *store.OcpiConnection) { c.Status = store.OcpiConnectionStatusClosed }},
		"module disabled: drop": {change: func(c *store.OcpiConnection) { c.DisabledModules = []string{"locations"} }},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			conn := f.connection(t, store.OcpiConnectionKindDirect)
			loc, _ := f.location(t, "LOC1", true)
			f.enqueue(t, conn, loc.Id, store.OcpiPushPut)
			f.update(t, conn, tc.change)
			now := f.clock.Now()

			f.process(t)
			assert.Empty(t, f.emsp.Requests(), "no call")
			if !tc.pending {
				assert.Empty(t, f.pushes(t, conn, ""))
				return
			}
			pending := f.pushes(t, conn, store.OcpiPushPending)
			require.Len(t, pending, 1)
			assert.Equal(t, now.Add(5*time.Minute), pending[0].NextAttemptAt)
			assert.Equal(t, "connection not active", *pending[0].LastError)
		})
	}
}

func TestPushesOfATenant(t *testing.T) {
	for _, status := range []store.TenantStatus{store.TenantStatusSuspended, store.TenantStatusCancelled, store.TenantStatusPurging} {
		t.Run(string(status), func(t *testing.T) {
			f := newFixture(t)
			conn := f.connection(t, store.OcpiConnectionKindDirect)
			loc, _ := f.location(t, "LOC1", true)
			f.enqueue(t, conn, loc.Id, store.OcpiPushPut)
			set := status
			if status == store.TenantStatusPurging {
				set = store.TenantStatusCancelled // a purge starts from a cancelled tenant
			}
			_, err := f.store.SetTenantStatus(context.Background(), testOrg, set)
			require.NoError(t, err)
			if status == store.TenantStatusPurging {
				require.NoError(t, f.store.BeginTenantPurge(context.Background(), testOrg))
			}

			f.process(t)
			assert.Empty(t, f.pushes(t, conn, ""))
			sent := len(f.emsp.RequestsTo(http.MethodPut, locationsPath+"LOC1"))
			if status.Purged() {
				assert.Zero(t, sent, "nothing is sent for a tenant whose data is deleted")
			} else {
				assert.Equal(t, 1, sent, "a tenant that does not pay is pushed for")
			}
		})
	}
}

func TestPushesOfOneObjectGoInTheirOrder(t *testing.T) {
	f := newFixture(t)
	conn := f.connection(t, store.OcpiConnectionKindDirect)
	loc, evse := f.location(t, "LOC1", true)
	f.enqueue(t, conn, loc.Id+"/"+evse.Id, store.OcpiPushPatch)
	// a worker that claimed the first push and stopped
	_, err := f.store.ClaimOcpiPushes(context.Background(), f.clock.Now(), time.Second, 10, 0)
	require.NoError(t, err)
	f.enqueue(t, conn, loc.Id+"/"+evse.Id, store.OcpiPushPut)
	f.clock.Step(2 * time.Second)

	assert.Equal(t, 1, f.process(t), "the second waits for the first")
	assert.Equal(t, 1, f.process(t))
	var methods []string
	for _, r := range f.emsp.Requests() {
		methods = append(methods, r.Method)
	}
	assert.Equal(t, []string{http.MethodPatch, http.MethodPut}, methods)
	assert.Empty(t, f.pushes(t, conn, ""))
}

func TestPushesToOneConnectionAreLimited(t *testing.T) {
	var inFlight, most atomic.Int32
	peerServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		n := inFlight.Add(1)
		defer inFlight.Add(-1)
		for {
			m := most.Load()
			if n <= m || most.CompareAndSwap(m, n) {
				break
			}
		}
		time.Sleep(50 * time.Millisecond)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status_code":1000,"timestamp":"2026-12-22T09:00:00Z"}`))
	}))
	t.Cleanup(peerServer.Close)

	f := newFixture(t)
	f.worker.Config.PerConnectionInFlight = 2
	conn := f.connection(t, store.OcpiConnectionKindDirect)
	f.update(t, conn, func(c *store.OcpiConnection) {
		c.PeerEndpoints = []store.OcpiPeerEndpoint{{Identifier: "locations", Role: "RECEIVER", Url: peerServer.URL + "/locations"}}
	})
	for _, id := range []string{"LOC1", "LOC2", "LOC3", "LOC4", "LOC5", "LOC6"} {
		loc, _ := f.location(t, id, true)
		f.enqueue(t, conn, loc.Id, store.OcpiPushPut)
	}
	for range 3 {
		assert.Equal(t, 2, f.process(t))
	}
	assert.Equal(t, int32(2), most.Load(), "two at once to the connection")
	assert.Empty(t, f.pushes(t, conn, ""))
}

func TestPushToAHubIsABroadcast(t *testing.T) {
	f := newFixture(t)
	conn := f.connection(t, store.OcpiConnectionKindHub)
	loc, _ := f.location(t, "LOC1", true)
	f.enqueue(t, conn, loc.Id, store.OcpiPushPut)
	f.process(t)
	requests := f.emsp.RequestsTo(http.MethodPut, locationsPath+"LOC1")
	require.Len(t, requests, 1)
	assert.Equal(t, "NL", requests[0].Header.Get("OCPI-to-country-code"))
	assert.Equal(t, "HUB", requests[0].Header.Get("OCPI-to-party-id"))
}

// A peer that does not answer takes PerConnectionInFlight of the workers, not all.
func TestAPeerThatHangsDoesNotHoldUpTheOthers(t *testing.T) {
	f := newFixture(t)
	f.worker.Clock = clock.RealClock{}
	f.worker.Config.Workers, f.worker.Config.PerConnectionInFlight = 3, 2
	f.worker.Config.PollInterval = 10 * time.Millisecond
	hanging := make(chan struct{})
	peerServer := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-hanging }))
	t.Cleanup(peerServer.Close)
	t.Cleanup(func() { close(hanging) })
	slow, conn := f.connection(t, store.OcpiConnectionKindDirect), f.connection(t, store.OcpiConnectionKindDirect)
	f.update(t, slow, func(c *store.OcpiConnection) {
		c.PeerEndpoints = []store.OcpiPeerEndpoint{{Identifier: "locations", Role: "RECEIVER", Url: peerServer.URL + "/locations"}}
	})
	for i := range 10 {
		loc, _ := f.location(t, fmt.Sprintf("LOC%d", i), true)
		f.enqueue(t, slow, loc.Id, store.OcpiPushPut)
		if i == 9 {
			f.enqueue(t, conn, loc.Id, store.OcpiPushPut)
		}
	}

	ctx, cancel := context.WithCancel(context.Background())
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		_ = f.worker.Run(ctx)
	}()
	assert.Eventually(t, func() bool { return len(f.emsp.RequestsTo(http.MethodPut, locationsPath+"LOC9")) == 1 }, 3*time.Second, 10*time.Millisecond)
	assert.Len(t, f.pushes(t, slow, store.OcpiPushInFlight), 2, "the others are not claimed before they can be sent")
	cancel()
	<-stopped
}

// claims counts the claims of the workers, without those of the answers.
type claims struct {
	*inmemory.Store
	n atomic.Int32
}

func (c *claims) ClaimOcpiPushes(ctx context.Context, now time.Time, lease time.Duration, limit, maxPerConnection int, modules ...string) ([]*store.OcpiPushItem, error) {
	if len(modules) == 0 {
		c.n.Add(1)
	}
	return c.Store.ClaimOcpiPushes(ctx, now, lease, limit, maxPerConnection, modules...)
}

func TestOneIdleWorkerLooksForPushes(t *testing.T) {
	const workers = 16
	f := newFixture(t)
	counted := &claims{Store: f.store}
	f.worker.Pushes, f.worker.Clock = counted, clock.RealClock{}
	f.worker.Config.Workers, f.worker.Config.PollInterval = workers, 200*time.Millisecond
	hanging := make(chan struct{})
	peerServer := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-hanging }))
	t.Cleanup(peerServer.Close)
	t.Cleanup(func() { close(hanging) })
	conn := f.connection(t, store.OcpiConnectionKindDirect)
	f.update(t, conn, func(c *store.OcpiConnection) {
		c.PeerEndpoints = []store.OcpiPeerEndpoint{{Identifier: "locations", Role: "RECEIVER", Url: peerServer.URL + "/locations"}}
	})

	ctx, cancel := context.WithCancel(context.Background())
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		_ = f.worker.Run(ctx)
	}()
	time.Sleep(time.Second)
	// one of each worker at the start, then one in a PollInterval
	assert.LessOrEqual(t, counted.n.Load(), int32(workers+6))

	for i := range workers {
		loc, _ := f.location(t, fmt.Sprintf("LOC%d", i), true)
		f.enqueue(t, conn, loc.Id, store.OcpiPushPut)
	}
	assert.Eventually(t, func() bool { return len(f.pushes(t, conn, store.OcpiPushInFlight)) == workers },
		1500*time.Millisecond, 10*time.Millisecond, "every worker sends, not one more in each PollInterval")
	cancel()
	<-stopped
}

// PostgreSQL refuses a text with half a character or NUL: the failure would not be stored.
func TestTheErrorOfAPeerCanBeStored(t *testing.T) {
	f := newFixture(t)
	conn := f.connection(t, store.OcpiConnectionKindDirect)
	loc, _ := f.location(t, "LOC1", true)
	f.enqueue(t, conn, loc.Id, store.OcpiPushPut)
	for _, prefix := range []string{"\x00", "\x00a"} { // the cut is inside a character for one of them
		f.emsp.Script(http.MethodPut, locationsPath+"LOC1", ocpitest.Scripted{
			HTTPStatus: http.StatusServiceUnavailable, StatusCode: 3000, StatusMessage: prefix + strings.Repeat("ü", 400), Times: 1})
		f.process(t)
		items := f.pushes(t, conn, store.OcpiPushPending)
		require.Len(t, items, 1)
		require.NotNil(t, items[0].LastError)
		assert.True(t, utf8.ValidString(*items[0].LastError))
		assert.NotContains(t, *items[0].LastError, "\x00")
		assert.Contains(t, *items[0].LastError, "üü")
		assert.LessOrEqual(t, len(*items[0].LastError), 500)
		syncs, err := f.store.ListOcpiModuleSyncs(context.Background(), conn.Id)
		require.NoError(t, err)
		require.Len(t, syncs, 1)
		assert.Equal(t, items[0].LastError, syncs[0].LastError, "and with the sync of the module")
		f.clock.Step(time.Hour)
	}
}
