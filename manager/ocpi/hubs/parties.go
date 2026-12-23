// SPDX-License-Identifier: Apache-2.0

// Package hubs has the parties behind the OCPI hubs (the hubclientinfo module): the
// lists that the hubs send and that are pulled from them, and who may send through a hub.
package hubs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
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
	// pullInterval is how long after a pull of a hub the job pulls it again: it makes up
	// for the pushes of the hub that got lost.
	pullInterval = 24 * time.Hour
	// jobInterval is the time between two looks for the hubs whose pull is due: a first
	// pull that failed is made up for after it.
	jobInterval = 15 * time.Minute
	// pullTimeout bounds the pull of one hub.
	pullTimeout = 2 * time.Minute
)

var roles = []v221.Role{v221.RoleCPO, v221.RoleEMSP, v221.RoleHUB, v221.RoleNAP, v221.RoleNSP, v221.RoleOTHER, v221.RoleSCSP}

// FromPeer reads a ClientInfo object that the hub of the connection sent, as the store
// keeps it. last_updated is required, but there are hubs that leave it out: at, the time
// of the request, takes its place.
func FromPeer(conn *store.OcpiConnection, data []byte, at time.Time) (*store.OcpiHubParty, error) {
	info := new(v221.ClientInfo)
	if json.Unmarshal(data, info) != nil {
		return nil, errors.New("it is not a ClientInfo object")
	}
	if !slices.Contains(roles, info.Role) {
		return nil, fmt.Errorf("unknown role %q", info.Role)
	}
	party := &store.OcpiHubParty{
		ConnectionId: conn.Id, CountryCode: strings.ToUpper(info.CountryCode), PartyId: strings.ToUpper(info.PartyId),
		Role: string(info.Role), Status: string(info.Status), LastUpdated: info.LastUpdated.Time,
	}
	if party.LastUpdated.IsZero() {
		party.LastUpdated = at
	}
	if err := store.CheckOcpiHubParty(party); err != nil {
		return nil, err
	}
	return party, nil
}

// ToOcpi returns the stored party as the hub sent it.
func ToOcpi(p *store.OcpiHubParty) v221.ClientInfo {
	return v221.ClientInfo{PartyId: p.PartyId, CountryCode: p.CountryCode, Role: v221.Role(p.Role),
		Status: v221.ConnectionStatus(p.Status), LastUpdated: v221.DateTime{Time: p.LastUpdated}}
}

// Offered reports whether the peer of the connection is a hub with a list to ask for: a
// hubclientinfo module as SENDER that is not disabled.
func Offered(conn *store.OcpiConnection) bool {
	_, ok := endpoint(conn)
	return ok
}

func endpoint(conn *store.OcpiConnection) (string, bool) {
	if conn.Kind != store.OcpiConnectionKindHub || !conn.ModuleEnabled(string(v221.ModuleHubClientInfo)) {
		return "", false
	}
	return conn.Endpoint(string(v221.ModuleHubClientInfo), string(v221.InterfaceRoleSender))
}

// Parties keeps the parties of the hubs, and says who may send through a hub. It must not
// be copied after first use.
type Parties struct {
	Client      *peer.Client
	Connections store.OcpiConnectionStore
	Tenants     store.TenantStore
	Clock       clock.PassiveClock
	// Background ends the pulls that a request started when it is done; nil: they run to
	// their end.
	Background context.Context

	mu sync.Mutex
	// warned are the parties of the hubs without a whole list that were logged
	warned map[string]struct{}
	// nextPull is when a request can start a pull of a connection again
	nextPull map[string]time.Time
}

var _ push.Syncer = (*Parties)(nil)

// Module and Sync make it the syncer of the hubclientinfo module (push.Syncer).
func (p *Parties) Module() v221.ModuleID { return v221.ModuleHubClientInfo }

// Sync pulls the list of the hub and returns how many of its parties were stored.
func (p *Parties) Sync(ctx context.Context, conn *store.OcpiConnection) (int, error) {
	return p.Pull(ctx, conn)
}

// OnConnected pulls the list of a new hub. A failure is recorded by the pull itself, and
// made up for by the job.
func (p *Parties) OnConnected(ctx context.Context, conn *store.OcpiConnection) error {
	_, _ = p.Pull(ctx, conn)
	return nil
}

// Job pulls the connected hubs that were not pulled for a day, or never.
func (p *Parties) Job() jobs.Job {
	return jobs.Job{Name: "ocpi-hub-client-info-pull", Interval: jobInterval, Run: p.PullDue}
}

// PullDue is one run of the job.
func (p *Parties) PullDue(ctx context.Context) error {
	return p.pulls().Due(ctx, pullInterval, Offered, func(ctx context.Context, conn *store.OcpiConnection, _ *time.Time) {
		_, _ = p.Pull(ctx, conn)
	})
}

func (p *Parties) pulls() connections.Pulls {
	return connections.Pulls{Module: v221.ModuleHubClientInfo, Connections: p.Connections, Tenants: p.Tenants, Clock: p.Clock}
}

// Pull fetches the whole list of the hub (it is short) and stores the parties that are
// not older than the stored ones; it returns how many. The parties that the list does not
// name stay: a hub suspends a party, it does not delete it. An object that is not valid
// is skipped. Nothing is asked of a peer without a list.
func (p *Parties) Pull(ctx context.Context, conn *store.OcpiConnection) (stored int, err error) {
	url, ok := endpoint(conn)
	if !ok {
		return 0, nil
	}
	ctx, cancel := context.WithTimeout(ctx, pullTimeout)
	defer cancel()
	err = p.pulls().Run(ctx, conn, func() (_, skipped int, _ error) {
		started := p.Clock.Now()
		err := p.Client.List(ctx, peer.Request{Connection: conn, Module: v221.ModuleHubClientInfo, URL: url}, nil, 0, func(raw json.RawMessage) error {
			party, err := FromPeer(conn, raw, started)
			if err != nil {
				skipped++
				slog.Warn("ocpi hubs: a party of the list of a hub is not valid", "connection_id", conn.Id, "err", err)
				return nil
			}
			applied, err := p.Connections.SetOcpiHubParty(ctx, party)
			if err != nil {
				return fmt.Errorf("store a party: %w", err)
			}
			if applied {
				stored++
			}
			return nil
		})
		return stored, skipped, err
	})
	return stored, err
}
