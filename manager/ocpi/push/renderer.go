// SPDX-License-Identifier: Apache-2.0

// Package push sends the objects of the OCPI modules of the CPO parties to the peers of
// their connections: the Enqueuer puts a push of an object in the queue of every
// connection that sees it when a domain event changes it, and the Worker sends what is
// due, renders an object as it is at send time, and retries with a backoff.
package push

import (
	"context"
	"errors"
	"time"

	"github.com/thoughtworks/maeve-csms/manager/ocpi/peer"
	"github.com/thoughtworks/maeve-csms/manager/ocpi/v221"
	"github.com/thoughtworks/maeve-csms/manager/store"
)

// Request is the call of a push to the peer.
type Request struct {
	Method string
	URL    string // absolute; built from the RECEIVER endpoint of the module of the connection
	Body   any
	// ToCountryCode and ToPartyId are the OCPI-to-* routing headers; the item's own
	// ToCountryCode and ToPartyId take their place when they are set.
	ToCountryCode string
	ToPartyId     string
}

// ErrSkip is the object of a push that is gone or that the connection no longer sees:
// the push is completed without a call.
var ErrSkip = errors.New("nothing to push")

// RetryPolicy says when the worker gives up on a push of a module.
type RetryPolicy struct {
	MaxAge          time.Duration // a push that is older is failed at its next failure; 0: never
	SyncFailedAfter int           // ocpi.module.sync_failed when the consecutive failures reach this; 0: never
	// Answer is a module whose pushes a driver waits for: they do not wait for other pushes,
	// any answer of the peer but HTTP 5xx ends them, and MaxAge counts also while the
	// connection is held.
	Answer bool
}

// Renderer renders the pushes of one module.
type Renderer interface {
	Module() v221.ModuleID
	Policy() RetryPolicy
	// Render returns the call of the push of the item to the peer of the connection of
	// the party, or ErrSkip.
	Render(ctx context.Context, t *store.Tenant, p *store.OcpiTenantParty, conn *store.OcpiConnection, item *store.OcpiPushItem) (*Request, error)
	// OnDelivered runs after the peer took the push.
	OnDelivered(ctx context.Context, conn *store.OcpiConnection, item *store.OcpiPushItem, resp *peer.Response) error
}

// Receives reports whether the peer of the connection takes pushes of the module: the
// module is not disabled on the connection and the peer has a RECEIVER endpoint for it.
func Receives(conn *store.OcpiConnection, module v221.ModuleID) bool {
	_, ok := conn.Endpoint(string(module), string(v221.InterfaceRoleReceiver))
	return ok && conn.ModuleEnabled(string(module))
}

// Recipient is the peer party that a push goes to: a hub gets broadcast pushes addressed
// to the hub itself, any other peer its primary role.
func Recipient(conn *store.OcpiConnection) (store.OcpiPeerRole, bool) {
	if conn.Kind == store.OcpiConnectionKindHub {
		for _, r := range conn.PeerRoles {
			if r.Role == string(v221.RoleHUB) {
				return r, true
			}
		}
	}
	return conn.PrimaryPeerRole()
}
