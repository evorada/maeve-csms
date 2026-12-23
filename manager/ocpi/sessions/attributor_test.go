// SPDX-License-Identifier: Apache-2.0

package sessions_test

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thoughtworks/maeve-csms/manager/ocpi/sessions"
	"github.com/thoughtworks/maeve-csms/manager/ocpi/v221"
	"github.com/thoughtworks/maeve-csms/manager/store"
)

func TestAttributor(t *testing.T) {
	ctx := context.Background()

	t.Run("an authorization of a command wins over a token of the whitelist", func(t *testing.T) {
		f := newFixture(t)
		a := f.authorize(t, testStation, roamingToken, store.OcpiAuthMethodCommand)
		got, err := f.projector.Attributor.Attribute(ctx, testOrg, "party-a", testStation, roamingToken, f.clock.Now())
		require.NoError(t, err)
		require.NotNil(t, got)
		assert.Equal(t, v221.AuthMethodCommand, got.AuthMethod)
		assert.Equal(t, a.Id, *got.AuthorizationId)
		assert.Equal(t, *a.AuthorizationReference, *got.AuthorizationReference)
		assert.Equal(t, f.conn.Id, got.Connection.Id)
		assert.Equal(t, "NL-EMS-C12345678-X", got.Token.ContractId)
	})

	t.Run("an expired authorization is ignored and the whitelist attributes the token", func(t *testing.T) {
		f := newFixture(t)
		f.authorize(t, testStation, roamingToken, store.OcpiAuthMethodCommand)
		got, err := f.projector.Attributor.Attribute(ctx, testOrg, "party-a", testStation, roamingToken, f.clock.Now().Add(2*time.Minute))
		require.NoError(t, err)
		require.NotNil(t, got)
		assert.Equal(t, v221.AuthMethodWhitelist, got.AuthMethod)
		assert.Nil(t, got.AuthorizationId)
		assert.Nil(t, got.AuthorizationReference)
		assert.Equal(t, "NL", got.Token.CountryCode)
		assert.Equal(t, "EMS", got.Token.PartyId)
	})

	t.Run("an authorization of another party is ignored", func(t *testing.T) {
		f := newFixture(t)
		f.authorize(t, testStation, roamingToken, store.OcpiAuthMethodAuthRequest)
		f.projector.Attributor.Tokens = nil
		got, err := f.projector.Attributor.Attribute(ctx, testOrg, "party-b", testStation, roamingToken, f.clock.Now())
		require.NoError(t, err)
		assert.Nil(t, got)
	})

	t.Run("a local token is attributed to nobody", func(t *testing.T) {
		f := newFixture(t)
		got, err := f.projector.Attributor.Attribute(ctx, testOrg, "party-a", testStation, localToken, f.clock.Now())
		require.NoError(t, err)
		assert.Nil(t, got)

		without := &sessions.Attributor{Sessions: f.store, Connections: f.store}
		got, err = without.Attribute(ctx, testOrg, "party-a", testStation, roamingToken, f.clock.Now())
		require.NoError(t, err)
		assert.Nil(t, got, "without a resolver only the authorizations attribute sessions")
	})
}
