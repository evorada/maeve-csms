// SPDX-License-Identifier: Apache-2.0

package connections

import (
	"context"
	"errors"
	"fmt"
	"time"

	"golang.org/x/exp/slog"
	"k8s.io/utils/clock"

	"github.com/thoughtworks/maeve-csms/manager/ocpi/v221"
	"github.com/thoughtworks/maeve-csms/manager/store"
)

const (
	// recordTimeout bounds the record of a pull that ran out of its time.
	recordTimeout = 10 * time.Second
	tenantPage    = 100
)

// Pulls are the pulls of the list of a module from the peers: when one is due, and its
// record as a sync of the module of the connection.
type Pulls struct {
	Module      v221.ModuleID
	Connections store.OcpiConnectionStore
	Tenants     store.TenantStore
	Clock       clock.PassiveClock
}

// Due runs pull for the connected connections that offer the list and were not pulled for
// the interval, or never, one after the other. A pull that fails does not stop the others.
func (p Pulls) Due(ctx context.Context, interval time.Duration, offered func(conn *store.OcpiConnection) bool,
	pull func(ctx context.Context, conn *store.OcpiConnection, last *time.Time)) error {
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
				slog.Error("ocpi pull: list the connections", "module", p.Module, "org_id", tenant.OrgId, "err", err)
				continue
			}
			for _, conn := range conns {
				if !offered(conn) {
					continue
				}
				last, err := p.Last(ctx, conn.Id)
				if err != nil {
					slog.Error("ocpi pull: read the last pull", "module", p.Module, "connection_id", conn.Id, "err", err)
				} else if last == nil || p.Clock.Now().Sub(*last) >= interval {
					pull(ctx, conn, last)
				}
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

// Last is when the last pull of the connection that ended without an error started, nil
// when there was none.
func (p Pulls) Last(ctx context.Context, connectionId string) (*time.Time, error) {
	syncs, err := p.Connections.ListOcpiModuleSyncs(ctx, connectionId)
	if err != nil {
		return nil, fmt.Errorf("read the last pull of the %s of connection %s: %w", p.Module, connectionId, err)
	}
	for _, s := range syncs {
		if s.Module == string(p.Module) && s.Direction == store.OcpiSyncPull {
			return s.LastSuccessAt, nil
		}
	}
	return nil, nil
}

// Run runs list, which pulls the list of the connection and says how many objects it
// stored and skipped, and records it: one that ends without an error with the time of its
// start, so that the next one can ask for what changes meanwhile. Nothing is asked for a
// tenant whose data is being deleted.
func (p Pulls) Run(ctx context.Context, conn *store.OcpiConnection, list func() (stored, skipped int, err error)) error {
	at := p.Clock.Now()
	tenant, err := p.Tenants.GetTenant(ctx, conn.OrgId)
	if errors.Is(err, store.ErrNotFound) || (err == nil && (tenant == nil || tenant.Status.Purged())) {
		return nil
	}
	var stored, skipped int
	if err == nil {
		stored, skipped, err = list()
	}
	if err != nil && errors.Is(ctx.Err(), context.Canceled) {
		// the manager stops, or nobody waits for the pull: not a failure of the peer
		return err
	}
	var message *string
	if err != nil {
		text := err.Error()
		at, message = p.Clock.Now(), &text
		slog.Warn("ocpi pull: a pull failed", "module", p.Module, "connection_id", conn.Id, "stored", stored, "skipped", skipped, "err", err)
	} else {
		slog.Info("ocpi pull: pulled the list of a peer", "module", p.Module, "connection_id", conn.Id, "stored", stored, "skipped", skipped)
	}
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), recordTimeout)
	defer cancel()
	if _, rerr := p.Connections.RecordOcpiModuleSync(rctx, conn.Id, string(p.Module), store.OcpiSyncPull, at, message); rerr != nil {
		slog.Error("ocpi pull: record a pull", "module", p.Module, "connection_id", conn.Id, "err", rerr)
	}
	return err
}
