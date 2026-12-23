// SPDX-License-Identifier: Apache-2.0

package tokens

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/exp/slog"
	"k8s.io/utils/clock"

	"github.com/thoughtworks/maeve-csms/manager/jobs"
	"github.com/thoughtworks/maeve-csms/manager/ocpi/peer"
	"github.com/thoughtworks/maeve-csms/manager/ocpi/push"
	"github.com/thoughtworks/maeve-csms/manager/ocpi/v221"
	"github.com/thoughtworks/maeve-csms/manager/store"
)

const (
	// pageLimit is how many tokens a page is asked for.
	pageLimit = 100
	// defaultMaxPages ends a list that does not end.
	defaultMaxPages = 10_000
	// pullTimeout bounds the pull of one connection by the job and by a sync.
	pullTimeout = 15 * time.Minute
	// jobInterval is the most time between two looks for the connections whose pull is
	// due: a first pull that failed is made up for after it.
	jobInterval = 15 * time.Minute
	// syncWait is how long a sync waits for its pull before it goes on in the background.
	syncWait = 60 * time.Second
	// recordTimeout bounds the record of a pull that ran out of its time.
	recordTimeout = 10 * time.Second
	tenantPage    = 100
)

// Puller fetches the tokens of the eMSPs from the peers (the tokens module of the peer as
// SENDER). It must not be copied after first use.
type Puller struct {
	Client      *peer.Client
	Tokens      store.OcpiTokenStore
	Connections store.OcpiConnectionStore
	Parties     store.OcpiPartyStore
	Tenants     store.TenantStore
	Clock       clock.PassiveClock
	// Interval is how long after a pull of a connection the job pulls it again.
	Interval time.Duration
	// Background ends the pulls that go on after the answer of a sync when it is done; nil:
	// they run to their end.
	Background context.Context

	maxPages int           // 0 is defaultMaxPages
	syncWait time.Duration // 0 is syncWait

	mu    sync.Mutex
	syncs map[string]*syncRun
}

// syncRun is a pull that a sync started.
type syncRun struct {
	stored atomic.Int64
	done   chan struct{}
	err    error // set before done is closed
}

var _ push.Syncer = (*Puller)(nil)

// Module and Sync make the puller the syncer of the tokens module (push.Syncer).
func (p *Puller) Module() v221.ModuleID { return v221.ModuleTokens }

// Sync pulls what changed since the last pull. It returns how many tokens were stored,
// after a minute those that were stored so far: the pull goes on then. A sync of a
// connection that is being synced waits for that pull.
func (p *Puller) Sync(ctx context.Context, conn *store.OcpiConnection) (int, error) {
	since, err := p.lastPull(ctx, conn.Id)
	if err != nil {
		return 0, err
	}
	p.mu.Lock()
	run := p.syncs[conn.Id]
	if run == nil {
		run = &syncRun{done: make(chan struct{})}
		if p.syncs == nil {
			p.syncs = map[string]*syncRun{}
		}
		p.syncs[conn.Id] = run
		background := p.Background
		if background == nil {
			background = context.Background()
		}
		go func() {
			pctx, cancel := context.WithTimeout(background, pullTimeout)
			defer cancel()
			run.err = p.pull(pctx, conn, since, &run.stored)
			p.mu.Lock()
			delete(p.syncs, conn.Id)
			p.mu.Unlock()
			close(run.done)
		}()
	}
	p.mu.Unlock()

	wait := p.syncWait
	if wait == 0 {
		wait = syncWait
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-run.done:
		return int(run.stored.Load()), run.err
	case <-timer.C:
	case <-ctx.Done():
	}
	return int(run.stored.Load()), nil
}

// OnConnected pulls every token of the peer of a new connection. A failure is recorded by
// the pull itself, and made up for by the job.
func (p *Puller) OnConnected(ctx context.Context, conn *store.OcpiConnection) error {
	_, _ = p.Pull(ctx, conn, nil)
	return nil
}

// Job pulls the connected connections that were not pulled for Interval, or never.
func (p *Puller) Job() jobs.Job {
	return jobs.Job{Name: "ocpi-token-pull", Interval: min(jobInterval, p.Interval), Run: p.PullDue}
}

// PullDue is one run of the job: the connections one after the other. A pull that fails
// is recorded and tried again on the next run, and does not stop the others.
func (p *Puller) PullDue(ctx context.Context) error {
	after := ""
	for {
		tenants, err := p.Tenants.ListTenants(ctx, after, tenantPage)
		if err != nil {
			return fmt.Errorf("list the tenants: %w", err)
		}
		for _, tenant := range tenants {
			after = tenant.OrgId
			if tenant.Status.Purged() {
				continue
			}
			conns, err := p.Connections.ListOcpiConnections(ctx, store.OcpiConnectionFilter{OrgId: tenant.OrgId,
				Statuses: []store.OcpiConnectionStatus{store.OcpiConnectionStatusConnected}})
			if err != nil {
				slog.Error("ocpi tokens: list the connections", "org_id", tenant.OrgId, "err", err)
				continue
			}
			for _, conn := range conns {
				p.pullIfDue(ctx, conn)
				if ctx.Err() != nil {
					return nil
				}
			}
		}
		if len(tenants) < tenantPage {
			return nil
		}
	}
}

func (p *Puller) pullIfDue(ctx context.Context, conn *store.OcpiConnection) {
	if !Offered(conn) {
		return
	}
	last, err := p.lastPull(ctx, conn.Id)
	if err != nil {
		slog.Error("ocpi tokens: read the last pull", "connection_id", conn.Id, "err", err)
		return
	}
	if last != nil && p.Clock.Now().Sub(*last) < p.Interval {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, pullTimeout)
	defer cancel()
	_, _ = p.Pull(ctx, conn, last)
}

// lastPull is when the last pull of the connection that ended without an error started,
// nil when there was none.
func (p *Puller) lastPull(ctx context.Context, connectionId string) (*time.Time, error) {
	syncs, err := p.Connections.ListOcpiModuleSyncs(ctx, connectionId)
	if err != nil {
		return nil, fmt.Errorf("read the last pull of the tokens of connection %s: %w", connectionId, err)
	}
	for _, s := range syncs {
		if s.Module == string(v221.ModuleTokens) && s.Direction == store.OcpiSyncPull {
			return s.LastSuccessAt, nil
		}
	}
	return nil, nil
}

// Pull fetches the tokens of the peer that changed since then (nil: all of them), stores
// them and returns how many it stored. It records the pull as a sync of the module: one
// that ends without an error with the time of its start, which the next one starts from,
// so that what changes meanwhile is not missed. The tokens of a pull that fails half-way
// stay. Nothing is asked of a peer without tokens, or for a tenant whose data is being
// deleted.
func (p *Puller) Pull(ctx context.Context, conn *store.OcpiConnection, since *time.Time) (int, error) {
	var stored atomic.Int64
	err := p.pull(ctx, conn, since, &stored)
	return int(stored.Load()), err
}

func (p *Puller) pull(ctx context.Context, conn *store.OcpiConnection, since *time.Time, stored *atomic.Int64) error {
	base, ok := endpoint(conn)
	if !ok {
		return nil
	}
	started := p.Clock.Now()
	var party *store.OcpiTenantParty
	tenant, err := p.Tenants.GetTenant(ctx, conn.OrgId)
	if err == nil {
		party, err = p.Parties.GetOcpiTenantParty(ctx, conn.PartyRef)
	}
	if errors.Is(err, store.ErrNotFound) || (err == nil && (tenant == nil || tenant.Status.Purged() || party == nil)) {
		return nil
	}
	skipped := 0
	if err == nil {
		skipped, err = p.pages(ctx, conn, party, base, since, stored)
	}
	if err != nil && errors.Is(ctx.Err(), context.Canceled) {
		// the manager stops: not a failure of the peer
		return err
	}
	at, message := started, (*string)(nil)
	if err != nil {
		text := err.Error()
		at, message = p.Clock.Now(), &text
		slog.Warn("ocpi tokens: a pull failed", "connection_id", conn.Id, "stored", stored.Load(), "skipped", skipped, "err", err)
	} else {
		slog.Info("ocpi tokens: pulled the tokens of a peer", "connection_id", conn.Id, "stored", stored.Load(), "skipped", skipped)
	}
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), recordTimeout)
	defer cancel()
	if _, rerr := p.Connections.RecordOcpiModuleSync(rctx, conn.Id, string(v221.ModuleTokens), store.OcpiSyncPull, at, message); rerr != nil {
		slog.Error("ocpi tokens: record a pull", "connection_id", conn.Id, "err", rerr)
	}
	return err
}

// pages fetches the pages of the list and stores their tokens; it returns how many tokens
// were not valid.
func (p *Puller) pages(ctx context.Context, conn *store.OcpiConnection, party *store.OcpiTenantParty, base string,
	since *time.Time, stored *atomic.Int64) (skipped int, err error) {
	first, err := url.Parse(base)
	if err != nil {
		return 0, errors.New("the URL of the tokens of the peer cannot be read")
	}
	list := &tokenList{first: first, since: since}
	req := peer.Request{Connection: conn, From: party, Module: v221.ModuleTokens, Method: http.MethodGet, URL: list.at(0)}
	if role, ok := push.Recipient(conn); ok {
		req.ToCountryCode, req.ToPartyId = strings.ToUpper(role.CountryCode), strings.ToUpper(role.PartyId)
	}
	maxPages := p.maxPages
	if maxPages == 0 {
		maxPages = defaultMaxPages
	}
	for page := 1; page <= maxPages; page++ {
		resp, err := p.Client.Do(ctx, req)
		if peer.Classify(resp, err) != peer.Success {
			return skipped, fmt.Errorf("page %d: %s", page, peer.Failure(resp, err))
		}
		var tokens []json.RawMessage
		if len(resp.Envelope.Data) > 0 {
			if err := json.Unmarshal(resp.Envelope.Data, &tokens); err != nil {
				return skipped, fmt.Errorf("page %d: the data is not a list", page)
			}
		}
		next, err := list.next(resp.Header, resp.Envelope.Data, len(tokens))
		if err != nil {
			return skipped, fmt.Errorf("page %d: %w", page, err)
		}
		for _, raw := range tokens {
			token, err := p.decode(conn, raw)
			if err != nil {
				skipped++
				slog.Debug("ocpi tokens: a token of a peer is not valid", "connection_id", conn.Id, "err", err)
				continue
			}
			applied, err := p.Tokens.UpsertOcpiToken(ctx, token)
			if err != nil {
				return skipped, fmt.Errorf("page %d: store a token: %w", page, err)
			}
			if applied {
				stored.Add(1)
			}
		}
		if next == "" {
			return skipped, nil
		}
		req.URL = next
	}
	return skipped, fmt.Errorf("the list has more than %d pages", maxPages)
}

// decode reads a token of the list. A peer that is no hub sends only tokens of its own
// parties.
func (p *Puller) decode(conn *store.OcpiConnection, raw json.RawMessage) (*store.OcpiToken, error) {
	token, err := Decode(raw)
	if err != nil {
		return nil, err
	}
	if conn.Kind != store.OcpiConnectionKindHub && !conn.HasPeerParty(token.CountryCode, token.PartyId) {
		return nil, errors.New("it is a token of another party than the peer")
	}
	return FromPeer(conn, token)
}

// tokenList goes through the pages of a paginated list.
type tokenList struct {
	first  *url.URL
	since  *time.Time
	offset int
	linked bool // the peer links its pages
	last   []byte
}

// at is the URL of the page at the offset.
func (l *tokenList) at(offset int) string {
	u := *l.first
	query := u.Query()
	query.Set("offset", strconv.Itoa(offset))
	query.Set("limit", strconv.Itoa(pageLimit))
	if l.since != nil {
		text, _ := v221.DateTime{Time: *l.since}.MarshalJSON()
		query.Set("date_from", strings.Trim(string(text), `"`))
	}
	u.RawQuery = query.Encode()
	return u.String()
}

// next is the URL of the page after the one with the header and the data of returned
// tokens, "" after the last one: the link to the next page or, for a peer that does not
// link its pages, the next offset until the total or a page that is not full.
func (l *tokenList) next(header http.Header, data []byte, returned int) (string, error) {
	if returned == 0 {
		return "", nil
	}
	total, err := strconv.Atoi(header.Get("X-Total-Count"))
	counted := err == nil && total >= 0
	if bytes.Equal(l.last, data) {
		// the same page again: the list of a peer without pages
		if counted && l.offset < total {
			return "", errors.New("the list repeats a page before its end")
		}
		return "", nil
	}
	l.last = data

	link, err := nextLink(l.first, header)
	if err != nil {
		return "", err
	}
	// the limit of the peer when it is lower than the one that was asked for
	limit := pageLimit
	if own, err := strconv.Atoi(header.Get("X-Limit")); err == nil && own > 0 {
		limit = min(limit, own)
		l.offset += max(limit, returned)
	} else {
		l.offset += returned
	}
	if link != "" {
		l.linked = true
		return link, nil
	}
	if l.linked || (counted && l.offset >= total) || (!counted && returned < limit) {
		return "", nil
	}
	return l.at(l.offset), nil
}

var (
	linkPattern = regexp.MustCompile(`<([^>]*)>([^<]*)`)
	nextPattern = regexp.MustCompile(`(?i);\s*rel\s*=\s*("[^"]*\bnext\b[^"]*"|next\b)`)
)

// nextLink is the URL of the Link header with rel="next", "" when there is none. Every
// request carries the token of the connection, so a link that leaves the scheme or the
// host of the tokens module of the peer is an error.
func nextLink(module *url.URL, header http.Header) (string, error) {
	for _, value := range header.Values("Link") {
		for _, link := range linkPattern.FindAllStringSubmatch(value, -1) {
			if !nextPattern.MatchString(link[2]) {
				continue
			}
			u, err := module.Parse(link[1])
			if err != nil {
				return "", errors.New("the link to the next page cannot be read")
			}
			if u.Scheme != module.Scheme || !strings.EqualFold(hostPort(u), hostPort(module)) || u.User != nil {
				return "", errors.New("the link to the next page leaves the host of the peer")
			}
			return u.String(), nil
		}
	}
	return "", nil
}

// hostPort is the host of the URL with its port, also when that is the one of its scheme.
func hostPort(u *url.URL) string {
	port := u.Port()
	if port == "" {
		port = map[string]string{"http": "80", "https": "443"}[u.Scheme]
	}
	return u.Hostname() + ":" + port
}
