// SPDX-License-Identifier: Apache-2.0

package tokens

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/exp/slog"
	"k8s.io/utils/clock"

	"github.com/thoughtworks/maeve-csms/manager/jobs"
	"github.com/thoughtworks/maeve-csms/manager/ocpi/connections"
	"github.com/thoughtworks/maeve-csms/manager/ocpi/peer"
	"github.com/thoughtworks/maeve-csms/manager/ocpi/push"
	"github.com/thoughtworks/maeve-csms/manager/ocpi/v221"
	"github.com/thoughtworks/maeve-csms/manager/store"
)

const (
	// pullTimeout bounds the pull of one connection by the job and by a sync.
	pullTimeout = 15 * time.Minute
	// jobInterval is the most time between two looks for the connections whose pull is
	// due: a first pull that failed is made up for after it.
	jobInterval = 15 * time.Minute
	// syncWait is how long a sync waits for its pull before it goes on in the background.
	syncWait = 60 * time.Second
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

	maxPages int           // 0 is the one of peer.Client.List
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
	since, err := p.pulls().Last(ctx, conn.Id)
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
	return p.pulls().Due(ctx, p.Interval, Offered, func(ctx context.Context, conn *store.OcpiConnection, last *time.Time) {
		ctx, cancel := context.WithTimeout(ctx, pullTimeout)
		defer cancel()
		_, _ = p.Pull(ctx, conn, last)
	})
}

func (p *Puller) pulls() connections.Pulls {
	return connections.Pulls{Module: v221.ModuleTokens, Connections: p.Connections, Tenants: p.Tenants, Clock: p.Clock}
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
	return p.pulls().Run(ctx, conn, func() (int, int, error) {
		skipped, err := p.list(ctx, conn, base, since, stored)
		return int(stored.Load()), skipped, err
	})
}

// list goes through the list and stores its tokens; it returns how many tokens were not
// valid.
func (p *Puller) list(ctx context.Context, conn *store.OcpiConnection, base string, since *time.Time, stored *atomic.Int64) (skipped int, err error) {
	party, err := p.Parties.GetOcpiTenantParty(ctx, conn.PartyRef)
	if err == nil && party == nil {
		err = store.ErrNotFound
	}
	if err != nil {
		return 0, fmt.Errorf("read the party of the connection: %w", err)
	}
	req := peer.Request{Connection: conn, From: party, Module: v221.ModuleTokens, URL: base}
	if role, ok := push.Recipient(conn); ok {
		req.ToCountryCode, req.ToPartyId = strings.ToUpper(role.CountryCode), strings.ToUpper(role.PartyId)
	}
	err = p.Client.List(ctx, req, since, p.maxPages, func(raw json.RawMessage) error {
		token, err := p.decode(conn, raw)
		if err != nil {
			skipped++
			slog.Debug("ocpi tokens: a token of a peer is not valid", "connection_id", conn.Id, "err", err)
			return nil
		}
		applied, err := p.Tokens.UpsertOcpiToken(ctx, token)
		if err != nil {
			return fmt.Errorf("store a token: %w", err)
		}
		if applied {
			stored.Add(1)
		}
		return nil
	})
	return skipped, err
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
