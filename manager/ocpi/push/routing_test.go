// SPDX-License-Identifier: Apache-2.0

package push_test

import (
	"context"
	"net/http"
	"regexp"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thoughtworks/maeve-csms/manager/ocpi/connections"
	"github.com/thoughtworks/maeve-csms/manager/ocpi/hubs"
	"github.com/thoughtworks/maeve-csms/manager/ocpi/internal/ocpitest"
	"github.com/thoughtworks/maeve-csms/manager/ocpi/tokens"
	"github.com/thoughtworks/maeve-csms/manager/ocpi/v221"
	"github.com/thoughtworks/maeve-csms/manager/ocpp/ocpp201"
	"github.com/thoughtworks/maeve-csms/manager/services"
	"github.com/thoughtworks/maeve-csms/manager/sessionrules"
	"github.com/thoughtworks/maeve-csms/manager/store"
)

// The routing headers of every message to a peer: what is of an eMSP goes to that eMSP,
// also through a hub, a hub gets what is for all of its parties itself, and it finds the
// eMSP of a token that nobody sent.
func TestRoutingHeadersOfEveryMessage(t *testing.T) {
	const (
		emsp    = "NLEMS" // the eMSP of the session, and the peer of a direct or internal connection
		hub     = "NLHUB"
		open    = ""  // our party alone
		none    = "-" // no routing header at all
		unasked = "?" // the message is not sent on such a connection
	)
	type message struct {
		name, request        string // the method and the path, as a regular expression
		toDirect, throughHub string
	}
	messages := []message{
		{"location push", `PUT /2.2.1/locations/DE/ACM/LOC1`, emsp, hub},
		{"EVSE push", `PATCH /2.2.1/locations/DE/ACM/LOC1/[^/]+`, emsp, hub},
		{"tariff push", `PUT /2.2.1/tariffs/DE/ACM/T1`, emsp, hub},
		{"tariff removal", `DELETE /2.2.1/tariffs/DE/ACM/T1`, emsp, hub},
		{"session push", `PUT /2.2.1/sessions/DE/ACM/[^/]+`, emsp, emsp},
		{"CDR push", `POST /2.2.1/cdrs`, emsp, emsp},
		{"command result", `POST /2.2.1/commands/START_SESSION/42`, emsp, emsp},
		{"token pull", `GET /2.2.1/tokens`, emsp, hub},
		{"hub client info pull", `GET /2.2.1/hubclientinfo`, unasked, none},
		{"authorization of a known token", `POST /2.2.1/tokens/KNOWN/authorize`, emsp, emsp},
		{"authorization of an unknown token", `POST /2.2.1/tokens/UNKNOWN/authorize`, unasked, open},
		{"versions", `GET /versions`, none, none},
		{"version details", `GET /2.2.1`, none, none},
		{"registration", `POST /2.2.1/credentials`, none, none},
		{"new token", `PUT /2.2.1/credentials`, none, none},
		{"end of the registration", `DELETE /2.2.1/credentials`, none, none},
	}
	for _, kind := range []store.OcpiConnectionKind{store.OcpiConnectionKindDirect, store.OcpiConnectionKindInternal, store.OcpiConnectionKindHub} {
		t.Run(string(kind), func(t *testing.T) {
			recipientOf := func(m message) string {
				if kind == store.OcpiConnectionKindHub {
					return m.throughHub
				}
				return m.toDirect
			}
			ctx := context.Background()
			f := newFixture(t)
			conn := f.connection(t, kind)
			f.update(t, conn, func(c *store.OcpiConnection) {
				c.PeerEndpoints = append(c.PeerEndpoints,
					store.OcpiPeerEndpoint{Identifier: "tokens", Role: "SENDER", Url: f.emsp.ModuleURL(v221.ModuleTokens)},
					store.OcpiPeerEndpoint{Identifier: "hubclientinfo", Role: "SENDER", Url: f.emsp.ModuleURL(v221.ModuleHubClientInfo)})
			})
			conn, err := f.store.GetOcpiConnection(ctx, conn.Id)
			require.NoError(t, err)

			loc, evse := f.location(t, "LOC1", true)
			change := func(*store.TariffVersion) {}
			if kind == store.OcpiConnectionKindInternal {
				change = adhocPayment // its only tariffs
			}
			tariff := f.tariff(t, "T1", change)
			f.enqueueTo(t, conn, "locations", loc.Id, store.OcpiPushPut)
			f.enqueueTo(t, conn, "tariffs", tariff.Id, store.OcpiPushPut)
			session := f.ocpiSession(t, conn, 1)
			f.enqueueTo(t, conn, "sessions", session.Id, store.OcpiPushPut)
			f.enqueueTo(t, conn, "cdrs", f.ocpiCdr(t, conn, session, 1).Id, store.OcpiPushPost)
			f.result(t, conn, 1, f.emsp.VersionURL()+"/commands/START_SESSION/42", "ACCEPTED", f.clock.Now())
			f.process(t)
			f.enqueueTo(t, conn, "locations", loc.Id+"/"+evse.Id, store.OcpiPushPatch)
			require.NoError(t, f.store.DeleteTariff(ctx, tariff.Id))
			f.enqueueTo(t, conn, "tariffs", tariff.Id, store.OcpiPushDelete)
			f.process(t)
			require.Empty(t, f.pushes(t, conn, ""), "every push was taken")

			// the pulls
			client := f.worker.Client
			puller := &tokens.Puller{Client: client, Tokens: f.store, Connections: f.store, Parties: f.store, Tenants: f.store, Clock: f.clock}
			f.emsp.Script(http.MethodGet, "/2.2.1/tokens", ocpitest.Scripted{Data: []any{}})
			_, err = puller.Pull(ctx, conn, nil)
			require.NoError(t, err)
			parties := &hubs.Parties{Client: client, Connections: f.store, Tenants: f.store, Clock: f.clock}
			f.emsp.Script(http.MethodGet, "/2.2.1/hubclientinfo", ocpitest.Scripted{Data: []any{}})
			_, err = parties.Pull(ctx, conn)
			require.NoError(t, err)

			// the authorizations
			authorizer := &tokens.Authorizer{Client: client, Store: f.store, Clock: f.clock, TTL: time.Minute, RealtimeTimeout: 5 * time.Second, HubFallback: true}
			known := v221.Token{CountryCode: "NL", PartyId: "EMS", Uid: "KNOWN", Type: v221.TokenTypeRFID, ContractId: "NL-EMS-C12345678-X",
				Issuer: "Example Mobility", Valid: true, Whitelist: v221.WhitelistNever, LastUpdated: v221.DateTime{Time: testNow}}
			stored, err := tokens.FromPeer(conn, &known)
			require.NoError(t, err)
			_, err = f.store.UpsertOcpiToken(ctx, stored)
			require.NoError(t, err)
			for _, uid := range []string{"KNOWN", "UNKNOWN"} {
				token := known
				token.Uid = uid
				f.emsp.Script(http.MethodPost, "/2.2.1/tokens/"+uid+"/authorize", ocpitest.Scripted{
					Data: v221.AuthorizationInfo{Allowed: v221.AllowedTypeAllowed, Token: token}})
				authorizer.AuthorizeRoaming(ctx, services.RoamingRequest{OrgId: testOrg, ChargeStationId: testStation, Stage: sessionrules.StageAuthorize,
					Token: ocpp201.IdTokenType{IdToken: uid, Type: ocpp201.IdTokenEnumTypeISO14443}})
			}

			// the handshake of another connection, once the eMSP has given up this one
			f.update(t, conn, func(c *store.OcpiConnection) { c.Status = store.OcpiConnectionStatusClosed })
			svc := &connections.Service{Tenants: f.store, Parties: f.store, Connections: f.store, Pushes: f.store, Tokens: f.store, Tx: f.store,
				Peer: client, Sealer: f.sealer, Clock: f.clock, Config: connections.Config{PublicURLTemplate: "https://{slug}.ocpi.example.com",
					InternalHostSuffix: ".0.0.1"}} // the fake is at 127.0.0.1
			if kind == store.OcpiConnectionKindHub {
				f.emsp.Roles = []v221.CredentialsRole{{Role: v221.RoleHUB, CountryCode: "NL", PartyId: "HUB", BusinessDetails: v221.BusinessDetails{Name: "Fake hub"}}}
			}
			registered, err := svc.Register(ctx, connections.RegisterInput{PeerVersionsURL: f.emsp.VersionsURL(), PeerToken: f.emsp.IssueTokenA(),
				CreateInput: connections.CreateInput{OrgId: testOrg, PartyRef: "party-a", Name: "peer", Kind: kind, Purpose: conn.Purpose}})
			require.NoError(t, err)
			_, err = svc.RotateToken(ctx, testOrg, registered.Id)
			require.NoError(t, err)
			_, err = svc.Unregister(ctx, testOrg, registered.Id)
			require.NoError(t, err)

			seen := map[string]bool{}
			for _, r := range f.emsp.Requests() {
				i := slices.IndexFunc(messages, func(m message) bool {
					return regexp.MustCompile("^" + m.request + "$").MatchString(r.Method + " " + r.Path)
				})
				require.GreaterOrEqual(t, i, 0, "%s %s is not in the table", r.Method, r.Path)
				name, want := messages[i].name, recipientOf(messages[i])
				sender := r.Header.Get("OCPI-from-country-code") + r.Header.Get("OCPI-from-party-id")
				recipient := r.Header.Get("OCPI-to-country-code") + r.Header.Get("OCPI-to-party-id")
				if want == none {
					assert.Empty(t, sender, name)
					assert.Empty(t, recipient, name)
				} else {
					assert.Equal(t, "DEACM", sender, name)
					assert.Equal(t, want, recipient, name)
				}
				seen[name] = true
			}
			for _, m := range messages {
				assert.Equal(t, recipientOf(m) != unasked, seen[m.name], m.name)
			}
		})
	}
}
