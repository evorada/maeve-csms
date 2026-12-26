// SPDX-License-Identifier: Apache-2.0

package tokens

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thoughtworks/maeve-csms/manager/ocpi/internal/ocpitest"
	"github.com/thoughtworks/maeve-csms/manager/ocpi/v221"
	"github.com/thoughtworks/maeve-csms/manager/store"
)

func (f *fixture) puller() *Puller {
	return &Puller{Client: f.client, Tokens: f.store, Connections: f.store, Parties: f.store, Tenants: f.store, Clock: f.clock,
		Interval: 24 * time.Hour}
}

// page makes the fake answer the next request for the list with the tokens.
func (f *fixture) page(header http.Header, tokens ...any) {
	if tokens == nil {
		tokens = []any{}
	}
	f.emsp.Script(http.MethodGet, tokensPath, ocpitest.Scripted{Data: tokens, Header: header, Times: 1})
}

// queries are the queries of the requests for the list.
func (f *fixture) queries(t *testing.T) []url.Values {
	t.Helper()
	var out []url.Values
	for _, r := range f.emsp.RequestsTo(http.MethodGet, tokensPath) {
		query, err := url.ParseQuery(r.Query)
		require.NoError(t, err)
		out = append(out, query)
	}
	return out
}

func (f *fixture) uids(t *testing.T, conn *store.OcpiConnection) []string {
	t.Helper()
	tokens, _, err := f.store.ListOcpiTokens(context.Background(), conn.Id, 0, 1000)
	require.NoError(t, err)
	out := []string{}
	for _, token := range tokens {
		out = append(out, token.Uid)
	}
	return out
}

func (f *fixture) pullOf(t *testing.T, conn *store.OcpiConnection) *store.OcpiModuleSync {
	t.Helper()
	syncs, err := f.store.ListOcpiModuleSyncs(context.Background(), conn.Id)
	require.NoError(t, err)
	for _, s := range syncs {
		if s.Module == "tokens" && s.Direction == store.OcpiSyncPull {
			return s
		}
	}
	return nil
}

func TestPullFollowsTheLinksOfThePeer(t *testing.T) {
	f := newFixture(t)
	conn := f.connection(t, store.OcpiConnectionKindDirect, nil)
	next := func(link string) http.Header {
		return http.Header{"Link": {link}, "X-Total-Count": {"3"}, "X-Limit": {"1"}}
	}
	f.page(next(`<`+f.emsp.ModuleURL(v221.ModuleTokens)+`?offset=1&limit=1>; rel="next"`), ocpiToken("A", nil))
	f.page(next(`</ocpi/2.2.1/tokens?cursor=xyz>; rel="next"`), ocpiToken("B", nil))
	f.page(http.Header{"X-Total-Count": {"3"}, "X-Limit": {"1"}}, ocpiToken("C", nil))

	n, err := f.puller().Pull(context.Background(), conn, nil)
	require.NoError(t, err)
	assert.Equal(t, 3, n)
	assert.Equal(t, []string{"A", "B", "C"}, f.uids(t, conn))
	queries := f.queries(t)
	require.Len(t, queries, 3)
	assert.Equal(t, url.Values{"offset": {"0"}, "limit": {"100"}}, queries[0], "the first pull asks for all of them")
	assert.Equal(t, url.Values{"offset": {"1"}, "limit": {"1"}}, queries[1])
	assert.Equal(t, url.Values{"cursor": {"xyz"}}, queries[2])
	request := f.emsp.RequestsTo(http.MethodGet, tokensPath)[0]
	assert.Equal(t, "ACM", request.Header.Get("OCPI-from-party-id"))
	assert.Equal(t, "EMS", request.Header.Get("OCPI-to-party-id"))
}

func TestPullWithoutLinks(t *testing.T) {
	for name, c := range map[string]struct {
		pages   func(f *fixture)
		want    []string
		offsets []string
		fails   bool
	}{
		"a lower limit of the peer": {
			pages: func(f *fixture) {
				f.page(http.Header{"X-Limit": {"2"}}, ocpiToken("A", nil), ocpiToken("B", nil))
				f.page(http.Header{"X-Limit": {"2"}}, ocpiToken("C", nil))
			}, want: []string{"A", "B", "C"}, offsets: []string{"0", "2"},
		},
		"until the total": {
			pages: func(f *fixture) {
				f.page(http.Header{"X-Total-Count": {"2"}, "X-Limit": {"1"}}, ocpiToken("A", nil))
				f.page(http.Header{"X-Total-Count": {"2"}, "X-Limit": {"1"}}, ocpiToken("B", nil))
			}, want: []string{"A", "B"}, offsets: []string{"0", "1"},
		},
		"an empty list": {pages: func(f *fixture) { f.page(nil) }, want: []string{}, offsets: []string{"0"}},
		"no headers":    {pages: func(f *fixture) { f.page(nil, ocpiToken("A", nil)) }, want: []string{"A"}, offsets: []string{"0"}},
		"the same page again before the end": {
			pages: func(f *fixture) {
				for range 3 {
					f.page(http.Header{"X-Total-Count": {"5"}, "X-Limit": {"1"}}, ocpiToken("A", nil))
				}
			}, want: []string{"A"}, offsets: []string{"0", "1"}, fails: true,
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			conn := f.connection(t, store.OcpiConnectionKindDirect, nil)
			c.pages(f)
			_, err := f.puller().Pull(context.Background(), conn, nil)
			assert.Equal(t, c.fails, err != nil, err)
			assert.Equal(t, c.want, f.uids(t, conn))
			var offsets []string
			for _, query := range f.queries(t) {
				offsets = append(offsets, query.Get("offset"))
			}
			assert.Equal(t, c.offsets, offsets)
		})
	}
}

func TestAListWithoutAnEndStops(t *testing.T) {
	f := newFixture(t)
	conn := f.connection(t, store.OcpiConnectionKindDirect, nil)
	for i := range 5 {
		f.page(http.Header{"Link": {`<?page=next>; rel="next"`}}, ocpiToken(fmt.Sprint(i), nil))
	}
	p := f.puller()
	p.maxPages = 3
	_, err := p.Pull(context.Background(), conn, nil)
	require.ErrorContains(t, err, "more than 3 pages")
	assert.Len(t, f.queries(t), 3)
}

func TestTheTokenOfTheConnectionGoesOnlyToThePeer(t *testing.T) {
	other := ocpitest.NewFakeEMSP()
	defer other.Close()
	for _, link := range []string{
		`<` + other.ModuleURL(v221.ModuleTokens) + `?offset=1>; rel="next"`,
		`<//tokens.example.com/2.2.1/tokens>; rel=next`,
		`<https://127.0.0.1/ocpi/2.2.1/tokens>; rel="next"`,
	} {
		f := newFixture(t)
		conn := f.connection(t, store.OcpiConnectionKindDirect, nil)
		f.page(http.Header{"Link": {link}}, ocpiToken("A", nil))
		_, err := f.puller().Pull(context.Background(), conn, nil)
		require.ErrorContains(t, err, "leaves the host of the peer", link)
		assert.Len(t, f.queries(t), 1)
		sync := f.pullOf(t, conn)
		assert.Nil(t, sync.LastSuccessAt)
		require.NotNil(t, sync.LastError)
	}
	assert.Empty(t, other.Requests())
}

func TestAPullThatFailsHalfWayIsNotDone(t *testing.T) {
	f := newFixture(t)
	conn := f.connection(t, store.OcpiConnectionKindDirect, nil)
	p := f.puller()
	ctx := context.Background()
	limited := http.Header{"X-Total-Count": {"2"}, "X-Limit": {"1"}}

	// a full pull; the next one asks for what changed since its start
	f.page(nil, ocpiToken("A", nil))
	require.NoError(t, p.OnConnected(ctx, conn))
	require.Equal(t, testNow, *f.pullOf(t, conn).LastSuccessAt)

	f.clock.Step(25 * time.Hour)
	f.page(limited, ocpiToken("B", nil))
	f.emsp.Script(http.MethodGet, tokensPath, ocpitest.Scripted{HTTPStatus: http.StatusBadGateway, Times: 1})
	require.NoError(t, p.PullDue(ctx), "a peer that fails does not fail the job")
	assert.Equal(t, []string{"A", "B"}, f.uids(t, conn), "what arrived stays")
	sync := f.pullOf(t, conn)
	assert.Equal(t, testNow, *sync.LastSuccessAt)
	require.NotNil(t, sync.LastError)
	assert.Contains(t, *sync.LastError, "page 2")

	// the next run asks for the same time again
	f.clock.Step(jobInterval)
	started := f.clock.Now()
	f.page(limited, ocpiToken("B", nil))
	f.page(limited, ocpiToken("C", nil))
	require.NoError(t, p.PullDue(ctx))
	assert.Equal(t, []string{"A", "B", "C"}, f.uids(t, conn))
	assert.Equal(t, started, *f.pullOf(t, conn).LastSuccessAt)
	queries := f.queries(t)
	require.Len(t, queries, 5)
	assert.False(t, queries[0].Has("date_from"))
	for _, query := range queries[1:] {
		assert.Equal(t, "2026-12-22T09:00:00Z", query.Get("date_from"))
	}

	// nothing is due now
	require.NoError(t, p.PullDue(ctx))
	assert.Len(t, f.queries(t), 5)
}

func TestTokensThatAreNotValidAreSkipped(t *testing.T) {
	f := newFixture(t)
	conn := f.connection(t, store.OcpiConnectionKindDirect, nil)
	tokens := []any{
		ocpiToken("A", nil),
		ocpiToken("B", func(t *v221.Token) { t.Whitelist = "MAYBE" }),
		ocpiToken("C", func(t *v221.Token) { t.PartyId = "OTH" }),
		"text", nil, map[string]any{"uid": "D"},
		ocpiToken("E", nil),
	}
	f.page(nil, tokens...)
	n, err := f.puller().Pull(context.Background(), conn, nil)
	require.NoError(t, err)
	assert.Equal(t, 2, n)
	assert.Equal(t, []string{"A", "E"}, f.uids(t, conn))

	// a hub sends the tokens of its parties, and is asked by its own role
	hub := f.connection(t, store.OcpiConnectionKindHub, nil)
	f.page(nil, tokens...)
	n, err = f.puller().Pull(context.Background(), hub, nil)
	require.NoError(t, err)
	assert.Equal(t, 3, n)
	requests := f.emsp.RequestsTo(http.MethodGet, tokensPath)
	assert.Equal(t, "HUB", requests[1].Header.Get("OCPI-to-party-id"))
}

func TestTheJobPullsWhatIsDue(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	failing := f.connection(t, store.OcpiConnectionKindDirect, func(c *store.OcpiConnection) {
		c.PeerEndpoints[0].Url = f.emsp.VersionURL() + "/broken"
	})
	f.emsp.Script(http.MethodGet, "/2.2.1/broken", ocpitest.Scripted{HTTPStatus: http.StatusInternalServerError})
	good := f.connection(t, store.OcpiConnectionKindDirect, nil)
	f.connection(t, store.OcpiConnectionKindDirect, func(c *store.OcpiConnection) { c.Status = store.OcpiConnectionStatusSuspended })
	f.connection(t, store.OcpiConnectionKindDirect, func(c *store.OcpiConnection) { c.DisabledModules = []string{"tokens"} })
	f.connection(t, store.OcpiConnectionKindDirect, func(c *store.OcpiConnection) { c.PeerEndpoints[0].Role = "RECEIVER" })
	p := f.puller()
	assert.Equal(t, jobInterval, p.Job().Interval)

	f.page(nil, ocpiToken("A", nil))
	require.NoError(t, p.Job().Run(ctx))
	assert.Equal(t, []string{"A"}, f.uids(t, good))
	assert.Len(t, f.queries(t), 1)
	assert.Nil(t, f.pullOf(t, failing).LastSuccessAt)

	// the billing state does not matter; a tenant whose data is being deleted is not pulled
	f.clock.Step(25 * time.Hour)
	_, err := f.store.SetTenantStatus(ctx, testOrg, store.TenantStatusCancelled)
	require.NoError(t, err)
	f.page(nil)
	require.NoError(t, p.PullDue(ctx))
	assert.Len(t, f.queries(t), 2)

	f.clock.Step(25 * time.Hour)
	require.NoError(t, f.store.BeginTenantPurge(ctx, testOrg))
	require.NoError(t, p.PullDue(ctx))
	_, err = p.Pull(ctx, good, nil)
	require.NoError(t, err)
	assert.Len(t, f.queries(t), 2)
}

func TestASyncGoesOnInTheBackground(t *testing.T) {
	f := newFixture(t)
	conn := f.connection(t, store.OcpiConnectionKindDirect, nil)
	p := f.puller()
	ctx := context.Background()

	f.page(nil, ocpiToken("A", nil))
	n, err := p.Sync(ctx, conn)
	require.NoError(t, err)
	assert.Equal(t, 1, n)

	p.syncWait = time.Millisecond
	f.emsp.Script(http.MethodGet, tokensPath, ocpitest.Scripted{Data: []any{ocpiToken("B", nil)}, Delay: 300 * time.Millisecond, Times: 1})
	request, cancel := context.WithCancel(ctx)
	for range 2 {
		n, err = p.Sync(request, conn)
		require.NoError(t, err)
		assert.Zero(t, n)
	}
	cancel()
	require.Eventually(t, func() bool { return len(f.uids(t, conn)) == 2 }, 5*time.Second, 10*time.Millisecond)
	assert.Len(t, f.queries(t), 2, "the second sync waited for the first one")

	// the manager stops
	stop, cancel := context.WithCancel(ctx)
	p.Background, p.syncWait = stop, 5*time.Second
	f.emsp.Script(http.MethodGet, tokensPath, ocpitest.Scripted{Delay: time.Minute, Times: 1})
	time.AfterFunc(50*time.Millisecond, cancel)
	before := f.pullOf(t, conn)
	_, err = p.Sync(ctx, conn)
	require.ErrorContains(t, err, "context canceled")
	assert.Equal(t, before, f.pullOf(t, conn), "not a failure of the peer")
}
