// SPDX-License-Identifier: Apache-2.0

package push_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/utils/clock"

	"github.com/thoughtworks/maeve-csms/manager/events"
	"github.com/thoughtworks/maeve-csms/manager/ocpi/internal/ocpitest"
	"github.com/thoughtworks/maeve-csms/manager/ocpi/v221"
	"github.com/thoughtworks/maeve-csms/manager/store"
)

const responsePath = "/2.2.1/commands/START_SESSION/42"

// result stores a command of the eMSP NL*EMS with its result and enqueues the callback, as
// if it was made at the time. It returns the id of the command.
func (f *fixture) result(t *testing.T, conn *store.OcpiConnection, n int, responseUrl, result string, at time.Time) string {
	t.Helper()
	ctx := context.Background()
	id := fmt.Sprintf("0193b2c4-0000-7000-8000-%012d", n)
	require.NoError(t, f.store.CreateOcpiCommand(ctx, &store.OcpiCommand{Id: id, OrgId: testOrg, PartyRef: "party-a", ConnectionId: conn.Id,
		EmspCountryCode: "NL", EmspPartyId: "EMS", Command: "START_SESSION", ResponseUrl: responseUrl, StationKey: testStation, DeadlineAt: at}))
	set, err := f.store.SetOcpiCommandResult(ctx, id, result, nil, at)
	require.NoError(t, err)
	require.True(t, set)
	require.NoError(t, f.store.EnqueueOcpiPush(ctx, &store.OcpiPushItem{ConnectionId: conn.Id, Module: "commands", ObjectKey: id,
		Operation: store.OcpiPushPost, ToCountryCode: new("NL"), ToPartyId: new("EMS"), NextAttemptAt: at, CreatedAt: at}))
	return id
}

func (f *fixture) deliveredAt(t *testing.T, id string) *time.Time {
	t.Helper()
	command, err := f.store.GetOcpiCommand(context.Background(), id)
	require.NoError(t, err)
	return command.DeliveredAt
}

func TestTheResultOfACommandGoesToTheResponseUrl(t *testing.T) {
	f := newFixture(t)
	conn := f.connection(t, store.OcpiConnectionKindHub)
	id := f.result(t, conn, 1, f.emsp.VersionURL()+"/commands/START_SESSION/42?key=secret", "EVSE_OCCUPIED", testNow)

	assert.Equal(t, 1, f.process(t))
	requests := f.emsp.RequestsTo(http.MethodPost, responsePath)
	require.Len(t, requests, 1)
	r := requests[0]
	assert.JSONEq(t, `{"result": "EVSE_OCCUPIED"}`, string(r.Body))
	assert.Equal(t, "key=secret", r.Query)
	assert.Equal(t, "token-of-connection-1", r.Token)
	for header, want := range map[string]string{
		"OCPI-from-country-code": "DE", "OCPI-from-party-id": "ACM", "OCPI-to-country-code": "NL", "OCPI-to-party-id": "EMS",
	} {
		assert.Equal(t, want, r.Header.Get(header), header)
	}
	assert.Equal(t, testNow, *f.deliveredAt(t, id))
	assert.Empty(t, f.pushes(t, conn, ""))
	assert.NotNil(t, f.moduleSyncOf(t, conn, "commands").LastSuccessAt)
}

func TestTheResultOfACommandIsSentAgain(t *testing.T) {
	f := newFixture(t)
	conn := f.connection(t, store.OcpiConnectionKindDirect)
	f.emsp.Script(http.MethodPost, responsePath, ocpitest.Scripted{HTTPStatus: http.StatusServiceUnavailable, StatusCode: v221.StatusServerError})
	id := f.result(t, conn, 1, f.emsp.VersionURL()+"/commands/START_SESSION/42", "ACCEPTED", testNow)

	attempts := 0
	for len(f.pushes(t, conn, store.OcpiPushFailed)) == 0 {
		f.process(t)
		if sent := len(f.emsp.RequestsTo(http.MethodPost, responsePath)); sent > attempts {
			attempts = sent
			assert.WithinRange(t, f.clock.Now(), testNow, testNow.Add(15*time.Minute))
		}
		if pending := f.pushes(t, conn, store.OcpiPushPending); len(pending) == 1 {
			f.clock.SetTime(pending[0].NextAttemptAt)
		}
	}
	assert.Greater(t, attempts, 3)
	failed := f.pushes(t, conn, store.OcpiPushFailed)[0]
	assert.Equal(t, "given up after 15m0s", *failed.LastError)
	assert.Nil(t, f.deliveredAt(t, id))
	assert.NotEmpty(t, f.events.events())
	for _, e := range f.events.events() {
		assert.Equal(t, "commands", e.Data.(events.OcpiModuleSyncFailedData).Module)
	}
}

func TestAPeerThatRefusesTheResultOfACommand(t *testing.T) {
	noEnvelope := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }))
	t.Cleanup(noEnvelope.Close)
	for name, answer := range map[string]ocpitest.Scripted{
		"HTTP 400":                        {HTTPStatus: http.StatusBadRequest, StatusCode: v221.StatusInvalidParameters},
		"HTTP 401":                        {HTTPStatus: http.StatusUnauthorized, StatusCode: v221.StatusClientError},
		"HTTP 404":                        {HTTPStatus: http.StatusNotFound, StatusCode: v221.StatusClientError},
		"2001":                            {StatusCode: v221.StatusInvalidParameters},
		"3000":                            {StatusCode: v221.StatusServerError},
		"HTTP 200 without an OCPI answer": {},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			conn := f.connection(t, store.OcpiConnectionKindDirect)
			f.emsp.Script(http.MethodPost, responsePath, answer)
			target := f.emsp.VersionURL()
			if answer.StatusCode == 0 {
				target = noEnvelope.URL
				f.update(t, conn, func(c *store.OcpiConnection) { c.PeerVersionsUrl = noEnvelope.URL })
			}
			id := f.result(t, conn, 1, target+"/commands/START_SESSION/42", "ACCEPTED", f.clock.Now())
			f.process(t)
			assert.Len(t, f.pushes(t, conn, store.OcpiPushFailed), 1, "it is not sent again")
			assert.Empty(t, f.pushes(t, conn, store.OcpiPushPending))
			assert.Nil(t, f.deliveredAt(t, id))
		})
	}
}

func TestTheResultOfACommandWhenTheConnectionIsHeld(t *testing.T) {
	suspend := func(c *store.OcpiConnection) { c.Status = store.OcpiConnectionStatusSuspended }
	f := newFixture(t)
	conn := f.connection(t, store.OcpiConnectionKindDirect)
	f.update(t, conn, suspend)
	id := f.result(t, conn, 1, f.emsp.VersionURL()+"/commands/START_SESSION/42", "ACCEPTED", f.clock.Now())
	f.process(t)
	assert.Len(t, f.pushes(t, conn, store.OcpiPushPending), 1)
	f.clock.Step(5 * time.Minute)
	f.update(t, conn, func(c *store.OcpiConnection) { c.Status = store.OcpiConnectionStatusConnected })
	f.process(t)
	assert.NotNil(t, f.deliveredAt(t, id), "sent when it is connected again")

	f.update(t, conn, suspend)
	id = f.result(t, conn, 2, f.emsp.VersionURL()+"/commands/START_SESSION/42", "ACCEPTED", f.clock.Now())
	for range 4 {
		f.process(t)
		f.clock.Step(5*time.Minute + time.Second)
	}
	failed := f.pushes(t, conn, store.OcpiPushFailed)
	require.Len(t, failed, 1)
	assert.Equal(t, "given up after 15m0s", *failed[0].LastError)
	assert.Nil(t, f.deliveredAt(t, id))
	require.NoError(t, f.store.CompleteOcpiPush(context.Background(), failed[0].Id))

	f.result(t, conn, 3, f.emsp.VersionURL()+"/commands/START_SESSION/42", "ACCEPTED", f.clock.Now())
	f.update(t, conn, func(c *store.OcpiConnection) { c.Status = store.OcpiConnectionStatusClosed })
	f.process(t)
	assert.Empty(t, f.pushes(t, conn, ""), "closed: dropped")
	assert.Len(t, f.emsp.RequestsTo(http.MethodPost, responsePath), 1)
}

// The call carries the token of the connection: it goes nowhere else, also when the URL was
// one of the peer when the command came.
func TestTheResultOfACommandGoesToThePeerOnly(t *testing.T) {
	elsewhere := 0
	other := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { elsewhere++ }))
	t.Cleanup(other.Close)
	f := newFixture(t)
	conn := f.connection(t, store.OcpiConnectionKindDirect)
	own, err := url.Parse(f.emsp.Server.URL)
	require.NoError(t, err)
	for i, responseUrl := range []string{
		other.URL + "/ocpi" + responsePath, // another port
		strings.Replace(f.emsp.Server.URL, own.Hostname(), "localhost", 1) + "/ocpi" + responsePath, // another host
		"https://" + own.Host + "/ocpi" + responsePath,
	} {
		id := f.result(t, conn, i+1, responseUrl, "ACCEPTED", testNow)
		f.process(t)
		assert.Nil(t, f.deliveredAt(t, id), responseUrl)
	}
	f.update(t, conn, func(c *store.OcpiConnection) {
		c.PeerVersionsUrl = "https://emsp.example.com/versions"
		c.PeerEndpoints = []store.OcpiPeerEndpoint{{Identifier: "sessions", Role: "RECEIVER", Url: "https://emsp.example.com/sessions"}}
	})
	f.result(t, conn, 9, f.emsp.VersionURL()+"/commands/START_SESSION/42", "ACCEPTED", f.clock.Now())
	f.process(t)
	assert.Empty(t, f.pushes(t, conn, ""), "not tried again")
	assert.Zero(t, elsewhere)
	assert.Empty(t, f.emsp.Requests())
}

// A driver waits for the result: a queue full of pushes that the peer takes slowly or
// refuses, and another peer that does not answer, do not hold it up.
func TestTheResultOfACommandDoesNotWaitForOtherPushes(t *testing.T) {
	f := newFixture(t)
	f.worker.Clock = clock.RealClock{}
	f.worker.Config.Workers, f.worker.Config.PerConnectionInFlight, f.worker.Config.BatchSize = 4, 4, 5
	hanging := make(chan struct{})
	slowPeer := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-hanging }))
	t.Cleanup(slowPeer.Close)
	t.Cleanup(func() { close(hanging) })
	slow, conn := f.connection(t, store.OcpiConnectionKindDirect), f.connection(t, store.OcpiConnectionKindDirect)
	f.update(t, slow, func(c *store.OcpiConnection) { c.PeerVersionsUrl = slowPeer.URL })
	for i := range 20 {
		loc, _ := f.location(t, fmt.Sprintf("LOC%d", i), true)
		answer := ocpitest.Scripted{Delay: 3 * time.Second}
		if i%4 == 0 {
			answer = ocpitest.Scripted{HTTPStatus: http.StatusServiceUnavailable}
		}
		f.emsp.Script(http.MethodPut, locationsPath+loc.OcpiId, answer)
		f.enqueue(t, conn, loc.Id, store.OcpiPushPut)
	}

	ctx, cancel := context.WithCancel(context.Background())
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		assert.NoError(t, f.worker.Run(ctx))
	}()
	require.Eventually(t, func() bool { return len(f.emsp.Requests()) >= 4 }, 5*time.Second, 5*time.Millisecond, "the worker is busy")
	f.result(t, slow, 1, slowPeer.URL+"/commands/1", "ACCEPTED", time.Now())
	time.Sleep(1200 * time.Millisecond) // the slow peer has the first one
	for n := 2; n <= 3; n++ {
		id := f.result(t, conn, n, f.emsp.VersionURL()+"/commands/START_SESSION/42", "ACCEPTED", time.Now())
		assert.Eventually(t, func() bool { return f.deliveredAt(t, id) != nil }, 2*time.Second, 5*time.Millisecond)
	}
	assert.NotEmpty(t, f.pushes(t, conn, store.OcpiPushPending), "the other pushes still wait")
	cancel()
	<-stopped
}
