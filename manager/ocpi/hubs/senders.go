// SPDX-License-Identifier: Apache-2.0

package hubs

import (
	"context"
	"fmt"
	"time"

	"golang.org/x/exp/slog"

	"github.com/thoughtworks/maeve-csms/manager/ocpi/v221"
	"github.com/thoughtworks/maeve-csms/manager/store"
)

const (
	// repullInterval is the least time between a pull of a hub and the next one that the
	// request of a party that its list does not name starts.
	repullInterval = 5 * time.Minute
	// maxWarned bounds what the process remembers of the parties that it logged.
	maxWarned = 10_000
)

// MaySend reports whether the party (its codes in capitals) may send through the hub of
// the connection. The hub itself may, and a party that its list names, but not one that it
// suspended. A party that is OFFLINE in the list may: its request shows that it is online.
// Through a hub without a list every party may. When the list does not name the party, it
// is pulled in the background, so that a party that is new at the hub may send soon. Until
// the whole list was pulled once, a party that is missing in it may send too: a hub can
// push single parties without a list to pull, and that must not shut out all the others.
func (p *Parties) MaySend(ctx context.Context, conn *store.OcpiConnection, party store.OcpiPartyCode) (bool, error) {
	if conn.HasPeerParty(party.CountryCode, party.PartyId) {
		return true, nil
	}
	if !party.Valid() {
		return false, nil
	}
	sender, err := p.Connections.LookupOcpiHubSender(ctx, conn.Id, party.CountryCode, party.PartyId)
	if err != nil {
		return false, fmt.Errorf("look for a party in the list of its hub: %w", err)
	}
	switch sender {
	case store.OcpiHubSenderListed:
		return true, nil
	case store.OcpiHubSenderNoList:
		p.warn(conn.Id, party)
		return true, nil
	case store.OcpiHubSenderUnknown:
		p.pullAgain(conn)
		var pulled *time.Time
		if Offered(conn) {
			if pulled, err = p.pulls().Last(ctx, conn.Id); err != nil {
				return false, err
			}
		}
		if pulled == nil {
			p.warn(conn.Id, party)
			return true, nil
		}
	}
	slog.Info("ocpi hubs: a party may not send through its hub", "connection_id", conn.Id, "country_code", party.CountryCode,
		"party_id", party.PartyId, "reason", sender)
	return false, nil
}

// OwnsParty reports whether what belongs to the owner is the peer's in a request that
// comes from the party from (OcpiConnection.OwnsParty). A hub that sends itself, as it does
// with what it broadcasts, speaks for every party that may send through it.
func (p *Parties) OwnsParty(ctx context.Context, conn *store.OcpiConnection, from, owner store.OcpiPartyCode) (bool, error) {
	if conn.OwnsParty(from, owner.CountryCode, owner.PartyId) {
		return true, nil
	}
	if conn.Kind != store.OcpiConnectionKindHub || !conn.HasPeerParty(from.CountryCode, from.PartyId) {
		return false, nil
	}
	return p.MaySend(ctx, conn, owner)
}

// warn logs once that a party sends through a hub without a whole list.
func (p *Parties) warn(connectionId string, party store.OcpiPartyCode) {
	key := connectionId + party.CountryCode + party.PartyId
	p.mu.Lock()
	_, known := p.warned[key]
	if !known {
		if p.warned == nil || len(p.warned) >= maxWarned {
			p.warned = map[string]struct{}{}
		}
		p.warned[key] = struct{}{}
	}
	p.mu.Unlock()
	if !known {
		slog.Warn("ocpi hubs: a party is accepted without a check, there is no whole list of its hub", "connection_id", connectionId,
			"country_code", party.CountryCode, "party_id", party.PartyId)
	}
}

// pullAgain pulls the list of the hub in the background, unless it was pulled in the last
// 5 minutes.
func (p *Parties) pullAgain(conn *store.OcpiConnection) {
	if !Offered(conn) {
		return
	}
	now := p.Clock.Now()
	p.mu.Lock()
	defer p.mu.Unlock()
	if now.Before(p.nextPull[conn.Id]) {
		return
	}
	if p.nextPull == nil {
		p.nextPull = map[string]time.Time{}
	}
	p.nextPull[conn.Id] = now.Add(repullInterval)
	// not the context of the request: it ends with the answer, and has its transaction
	background := p.Background
	if background == nil {
		background = context.Background()
	}
	go func() {
		ctx, cancel := context.WithTimeout(background, pullTimeout)
		defer cancel()
		// the job, a sync or another replica may have pulled it
		last, err := p.lastPull(ctx, conn.Id)
		if err != nil {
			slog.Error("ocpi hubs: read the last pull", "connection_id", conn.Id, "err", err)
			return
		}
		if next := last.Add(repullInterval); now.Before(next) {
			p.mu.Lock()
			p.nextPull[conn.Id] = next
			p.mu.Unlock()
			return
		}
		_, _ = p.Pull(ctx, conn)
	}()
}

// lastPull is when the list was last pulled, also in vain; the zero time when it never was.
func (p *Parties) lastPull(ctx context.Context, connectionId string) (last time.Time, err error) {
	syncs, err := p.Connections.ListOcpiModuleSyncs(ctx, connectionId)
	for _, s := range syncs {
		if s.Module != string(v221.ModuleHubClientInfo) || s.Direction != store.OcpiSyncPull {
			continue
		}
		for _, at := range []*time.Time{s.LastSuccessAt, s.LastFailureAt} {
			if at != nil && at.After(last) {
				last = *at
			}
		}
	}
	return last, err
}
