// SPDX-License-Identifier: Apache-2.0

package tokens

import (
	"bytes"
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	clocktest "k8s.io/utils/clock/testing"

	"github.com/thoughtworks/maeve-csms/manager/ocpi/internal/ocpitest"
	"github.com/thoughtworks/maeve-csms/manager/ocpi/peer"
	"github.com/thoughtworks/maeve-csms/manager/ocpi/v221"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/store/inmemory"
)

const (
	testOrg = "0193b2c4-0000-7000-8000-0000000000a1"
	// tokensPath is the path of the tokens at the fake eMSP.
	tokensPath = "/2.2.1/tokens"
	testUid    = "04C1D2E3F4A580"
)

var testNow = time.Date(2026, 12, 22, 9, 0, 0, 0, time.UTC)

// fixture is the tenant acme with the CPO parties DE*ACM (party-a) and DE*ACB (party-b)
// and a fake eMSP, on a fake clock.
type fixture struct {
	store  *inmemory.Store
	clock  *clocktest.FakeClock
	emsp   *ocpitest.FakeEMSP
	client *peer.Client
	sealer *peer.TokenSealer
	n      int // connections so far
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	ctx := context.Background()
	clk := clocktest.NewFakeClock(testNow)
	s := inmemory.NewStore(clk)
	tenant := &store.Tenant{
		OrgId: testOrg, Path: store.OrgPathLabel(testOrg), Slug: "acme", OrgKey: "acme01", Hostnames: []string{"acme.ocpi.example.com"},
		Parties: []store.TenantParty{
			{Id: "party-a", Role: "CPO", CountryCode: "DE", PartyId: "ACM", Name: "Acme Charging"},
			{Id: "party-b", Role: "CPO", CountryCode: "DE", PartyId: "ACB", Name: "Acme Charging Two"},
		},
	}
	require.NoError(t, s.PutTenant(ctx, tenant))
	var parties []*store.OcpiTenantParty
	for _, p := range tenant.Parties {
		parties = append(parties, &store.OcpiTenantParty{Id: p.Id, OrgId: testOrg, CountryCode: p.CountryCode, PartyId: p.PartyId,
			BusinessDetails: store.OcpiBusinessDetails{Name: p.Name}, Status: store.OcpiTenantPartyStatusActive})
	}
	require.NoError(t, s.SyncOcpiTenantParties(ctx, testOrg, parties))
	sealer, err := peer.NewTokenSealer(map[string][]byte{"k1": bytes.Repeat([]byte{7}, peer.TokenKeySize)}, "k1")
	require.NoError(t, err)
	client, err := peer.NewClient(peer.ClientConfig{AllowHTTP: true, Timeout: 5 * time.Second, MaxResponseBytes: 1 << 20}, sealer)
	require.NoError(t, err)
	emsp := ocpitest.NewFakeEMSP()
	t.Cleanup(emsp.Close)
	return &fixture{store: s, clock: clk, emsp: emsp, client: client, sealer: sealer}
}

// connection adds a connected connection of party-a of the kind to the fake eMSP, which
// takes its token.
func (f *fixture) connection(t *testing.T, kind store.OcpiConnectionKind, change func(c *store.OcpiConnection)) *store.OcpiConnection {
	t.Helper()
	f.n++
	token := fmt.Sprintf("token-of-connection-%d", f.n)
	f.emsp.Accept(token)
	sealed, err := f.sealer.Seal(token)
	require.NoError(t, err)
	role := store.OcpiPeerRole{Role: "EMSP", CountryCode: "NL", PartyId: "EMS"}
	if kind == store.OcpiConnectionKindHub {
		role = store.OcpiPeerRole{Role: "HUB", CountryCode: "NL", PartyId: "HUB"}
	}
	purpose := store.OcpiConnectionPurposeRoaming
	if kind == store.OcpiConnectionKindInternal {
		purpose = store.OcpiConnectionPurposeAdhoc
	}
	conn := &store.OcpiConnection{
		Id: fmt.Sprintf("00000000-0000-4000-8000-%012d", f.n), OrgId: testOrg, PartyRef: "party-a", Name: "peer",
		Kind: kind, Purpose: purpose, Status: store.OcpiConnectionStatusConnected,
		InitiatedBy: store.OcpiConnectionInitiatorUs, Version: "2.2.1",
		PeerVersionsUrl: f.emsp.VersionsURL(), PeerVersionUrl: f.emsp.VersionURL(), PeerRoles: []store.OcpiPeerRole{role},
		PeerEndpoints:    []store.OcpiPeerEndpoint{{Identifier: "tokens", Role: "SENDER", Url: f.emsp.ModuleURL(v221.ModuleTokens)}},
		InboundTokenHash: peer.HashToken(token + "-c"), OutboundToken: &sealed,
	}
	if change != nil {
		change(conn)
	}
	require.NoError(t, f.store.CreateOcpiConnection(context.Background(), conn))
	return conn
}

// ocpiToken is a valid RFID token of NL*EMS.
func ocpiToken(uid string, change func(t *v221.Token)) v221.Token {
	token := v221.Token{CountryCode: "NL", PartyId: "EMS", Uid: uid, Type: v221.TokenTypeRFID, ContractId: "NL-EMS-C12345678-X",
		Issuer: "Example Mobility", Valid: true, Whitelist: v221.WhitelistAllowed,
		LastUpdated: v221.DateTime{Time: testNow.Add(-time.Hour)}}
	if change != nil {
		change(&token)
	}
	return token
}
