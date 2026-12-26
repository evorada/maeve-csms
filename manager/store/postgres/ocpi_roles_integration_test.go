// SPDX-License-Identifier: Apache-2.0

//go:build integration

package postgres_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/utils/clock"

	"github.com/thoughtworks/maeve-csms/manager/ocpi/connections"
	"github.com/thoughtworks/maeve-csms/manager/ocpi/peer"
	"github.com/thoughtworks/maeve-csms/manager/ocpi/v221"
	"github.com/thoughtworks/maeve-csms/manager/store"
)

// bothList holds the first list of the connections back until the second one is read too,
// or for a second: without a lock both registrations see that the codes are free.
type bothList struct {
	store.Engine
	lists sync.WaitGroup
}

func (s *bothList) ListOcpiConnections(ctx context.Context, filter store.OcpiConnectionFilter) ([]*store.OcpiConnection, error) {
	conns, err := s.Engine.ListOcpiConnections(ctx, filter)
	s.lists.Done()
	both := make(chan struct{})
	go func() {
		s.lists.Wait()
		close(both)
	}()
	select {
	case <-both:
	case <-time.After(time.Second):
	}
	return conns, err
}

// Two peers that register at the same moment cannot both take the same codes: the lock of
// the party makes the second one see the first.
func TestOcpiPeersCannotTakeTheSameCodesAtOnce(t *testing.T) {
	ctx := context.Background()
	s := emptyTestStore(t)
	require.NoError(t, s.SyncOcpiTenantParties(ctx, testOrgA, []*store.OcpiTenantParty{{
		Id: "party-a", CountryCode: "GB", PartyId: "AAA", BusinessDetails: store.OcpiBusinessDetails{Name: "A"},
		Status: store.OcpiTenantPartyStatusActive,
	}}))
	party, err := s.GetOcpiTenantParty(ctx, "party-a")
	require.NoError(t, err)

	mux := http.NewServeMux()
	server := httptest.NewServer(mux)
	defer server.Close()
	answer := func(path string, data any) {
		mux.HandleFunc(path, func(w http.ResponseWriter, _ *http.Request) {
			_ = json.NewEncoder(w).Encode(map[string]any{"status_code": 1000, "timestamp": "2026-12-01T00:00:00Z", "data": data})
		})
	}
	answer("/versions", []v221.Version{{Version: "2.2.1", Url: server.URL + "/2.2.1"}})
	answer("/2.2.1", v221.VersionDetail{Version: "2.2.1", Endpoints: []v221.Endpoint{
		{Identifier: v221.ModuleCredentials, Role: "RECEIVER", Url: server.URL + "/credentials"}}})

	sealer, err := peer.NewTokenSealer(map[string][]byte{"k1": bytes.Repeat([]byte{7}, peer.TokenKeySize)}, "k1")
	require.NoError(t, err)
	client, err := peer.NewClient(peer.ClientConfig{AllowHTTP: true, Timeout: 5 * time.Second, MaxResponseBytes: 1 << 20}, sealer)
	require.NoError(t, err)
	held := &bothList{Engine: s}
	held.lists.Add(2)
	svc := &connections.Service{Tenants: s, Parties: s, Connections: held, Pushes: s, Tokens: s, Tx: s, Peer: client, Sealer: sealer,
		Clock: clock.RealClock{}, Config: connections.Config{PublicURLTemplate: "https://{slug}.ocpi.example.com", HandshakeTimeout: 5 * time.Second}}

	errs := make([]error, 2)
	var registrations sync.WaitGroup
	for i, id := range []string{"0193b2c4-0000-7000-8000-00000000c001", "0193b2c4-0000-7000-8000-00000000c002"} {
		conn := &store.OcpiConnection{Id: id, OrgId: testOrgA, PartyRef: "party-a", Name: "peer",
			Kind: store.OcpiConnectionKindDirect, Purpose: store.OcpiConnectionPurposeRoaming,
			Status: store.OcpiConnectionStatusPending, InitiatedBy: store.OcpiConnectionInitiatorPeer}
		require.NoError(t, s.CreateOcpiConnection(ctx, conn))
		registrations.Go(func() {
			_, errs[i] = svc.AcceptRegistration(ctx, &store.Tenant{OrgId: testOrgA, Slug: "acme"}, party, conn, v221.Credentials{
				Token: "token-of-" + id, Url: server.URL + "/versions",
				Roles: []v221.CredentialsRole{{Role: v221.RoleEMSP, CountryCode: "NL", PartyId: "EMS", BusinessDetails: v221.BusinessDetails{Name: "eMSP"}}}})
		})
	}
	registrations.Wait()

	refused := errs[0]
	if refused == nil {
		refused = errs[1]
	} else {
		assert.NoError(t, errs[1], "one of them registers")
	}
	assert.ErrorContains(t, refused, "NL*EMS")
	conns, err := s.FindOcpiConnectionsForPeerParty(ctx, "party-a", "NL", "EMS")
	require.NoError(t, err)
	assert.Len(t, conns, 1)
}
