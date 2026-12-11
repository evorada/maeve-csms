// SPDX-License-Identifier: Apache-2.0

package storetest

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/thoughtworks/maeve-csms/manager/store"
)

// TestOcpp16SecurityExtension runs the contract of the record of the OCPP 1.6 security
// extension of a charge station (ChargeStationAuthStore.SetOcpp16SecurityExtension and
// ChargeStationAuth.Ocpp16SecurityExtension): it is not known until it is set, it is set
// and cleared for one charge station only, setting the auth details of the charge station
// again keeps it, and nothing is created for a charge station that is not registered.
func TestOcpp16SecurityExtension(t *testing.T, newStore func(t *testing.T) store.Engine) {
	ctx := context.Background()
	const (
		station = "k7f2.CP001"
		other   = "k7f2.CP002"
		unknown = "k7f2.CP404"
	)
	yes, no := true, false

	register := func(t *testing.T, s store.Engine) {
		t.Helper()
		for _, key := range []string{station, other} {
			require.NoError(t, s.SetChargeStationAuth(ctx, key, &store.ChargeStationAuth{
				SecurityProfile:      store.TLSWithBasicAuth,
				Base64SHA256Password: "DEADBEEF",
				OrgId:                orgA,
			}))
		}
	}
	recorded := func(t *testing.T, s store.Engine, key string) *bool {
		t.Helper()
		auth, err := s.LookupChargeStationAuth(ctx, key)
		require.NoError(t, err)
		require.NotNil(t, auth)
		return auth.Ocpp16SecurityExtension
	}

	t.Run("it is not known for a charge station that was registered", func(t *testing.T) {
		s := newStore(t)
		register(t, s)
		assert.Nil(t, recorded(t, s, station))
	})

	t.Run("it is set to true, to false and cleared, for the one charge station", func(t *testing.T) {
		s := newStore(t)
		register(t, s)

		require.NoError(t, s.SetOcpp16SecurityExtension(ctx, station, &yes))
		got := recorded(t, s, station)
		require.NotNil(t, got)
		assert.True(t, *got)
		assert.Nil(t, recorded(t, s, other), "the other charge station is not touched")

		require.NoError(t, s.SetOcpp16SecurityExtension(ctx, station, &no))
		got = recorded(t, s, station)
		require.NotNil(t, got, "false is recorded: it is not the same as not known")
		assert.False(t, *got)

		require.NoError(t, s.SetOcpp16SecurityExtension(ctx, station, nil))
		assert.Nil(t, recorded(t, s, station))
		assert.Nil(t, recorded(t, s, other))
	})

	t.Run("the store keeps the value, not the variable of the caller", func(t *testing.T) {
		s := newStore(t)
		register(t, s)
		supported := true
		require.NoError(t, s.SetOcpp16SecurityExtension(ctx, station, &supported))
		supported = false

		got := recorded(t, s, station)
		require.NotNil(t, got)
		assert.True(t, *got)
	})

	t.Run("setting the auth details again keeps it", func(t *testing.T) {
		for _, tc := range []struct {
			name      string
			supported *bool
		}{
			{"true", &yes},
			{"false", &no},
		} {
			t.Run(tc.name, func(t *testing.T) {
				s := newStore(t)
				register(t, s)
				require.NoError(t, s.SetOcpp16SecurityExtension(ctx, station, tc.supported))

				// a new password and profile, as a registration of the charge station
				// that is there already
				require.NoError(t, s.SetChargeStationAuth(ctx, station, &store.ChargeStationAuth{
					SecurityProfile:      store.TLSWithClientSideCertificates,
					Base64SHA256Password: "C0FFEE",
					OrgId:                orgA,
				}))

				auth, err := s.LookupChargeStationAuth(ctx, station)
				require.NoError(t, err)
				require.NotNil(t, auth)
				assert.Equal(t, store.TLSWithClientSideCertificates, auth.SecurityProfile)
				assert.Equal(t, "C0FFEE", auth.Base64SHA256Password)
				require.NotNil(t, auth.Ocpp16SecurityExtension)
				assert.Equal(t, *tc.supported, *auth.Ocpp16SecurityExtension)
			})
		}
	})

	t.Run("the auth details cannot set it", func(t *testing.T) {
		s := newStore(t)
		register(t, s)

		// on a charge station where nothing is recorded
		require.NoError(t, s.SetChargeStationAuth(ctx, station, &store.ChargeStationAuth{
			SecurityProfile: store.TLSWithBasicAuth, OrgId: orgA, Ocpp16SecurityExtension: &yes,
		}))
		assert.Nil(t, recorded(t, s, station))

		// and on one where it is: what the caller read before is not written back
		require.NoError(t, s.SetOcpp16SecurityExtension(ctx, station, &no))
		require.NoError(t, s.SetChargeStationAuth(ctx, station, &store.ChargeStationAuth{
			SecurityProfile: store.TLSWithBasicAuth, OrgId: orgA, Ocpp16SecurityExtension: &yes,
		}))
		got := recorded(t, s, station)
		require.NotNil(t, got)
		assert.False(t, *got)

		// a new charge station does not get it from its auth details either
		require.NoError(t, s.SetChargeStationAuth(ctx, "k7f2.CP003", &store.ChargeStationAuth{
			SecurityProfile: store.TLSWithBasicAuth, OrgId: orgA, Ocpp16SecurityExtension: &yes,
		}))
		assert.Nil(t, recorded(t, s, "k7f2.CP003"))
	})

	t.Run("a charge station that is not registered is not found and not created", func(t *testing.T) {
		s := newStore(t)
		register(t, s)

		for _, supported := range []*bool{&yes, &no, nil} {
			err := s.SetOcpp16SecurityExtension(ctx, unknown, supported)
			require.ErrorIs(t, err, store.ErrNotFound)
		}

		auth, err := s.LookupChargeStationAuth(ctx, unknown)
		require.NoError(t, err)
		assert.Nil(t, auth, "no auth details were created")
		registered, err := s.LookupChargeStation(ctx, unknown)
		require.NoError(t, err)
		assert.Nil(t, registered, "no charge station was created")
		assert.Nil(t, recorded(t, s, station))
	})

	t.Run("a pending charge station keeps it when it is approved", func(t *testing.T) {
		s := newStore(t)
		const pending = "k7f2.CP050"
		pendingStation(t, s, pending)
		require.NoError(t, s.SetOcpp16SecurityExtension(ctx, pending, &yes))
		loc := createAssetLocation(t, s, testAssetLocation("Plaza"))
		approval := testApproval(loc.Id)
		require.NoError(t, s.SetOnboarding(ctx, pending, approvingOnboarding(approval), ptr("C0FFEE")))

		require.NoError(t, s.CompleteApproval(ctx, pending, approval,
			&store.ChargeStationAuth{SecurityProfile: store.TLSWithBasicAuth, Base64SHA256Password: "C0FFEE"}, false))

		auth, err := s.LookupChargeStationAuth(ctx, pending)
		require.NoError(t, err)
		require.NotNil(t, auth)
		assert.Equal(t, "C0FFEE", auth.Base64SHA256Password)
		require.NotNil(t, auth.Ocpp16SecurityExtension)
		assert.True(t, *auth.Ocpp16SecurityExtension)
	})

	t.Run("a charge station of another org with the same id is another charge station", func(t *testing.T) {
		s := newStore(t)
		register(t, s)
		const ofB = "m3x9.CP001"
		require.NoError(t, s.SetChargeStationAuth(ctx, ofB, &store.ChargeStationAuth{SecurityProfile: store.TLSWithBasicAuth, OrgId: orgB}))

		require.NoError(t, s.SetOcpp16SecurityExtension(ctx, station, &yes))
		assert.Nil(t, recorded(t, s, ofB))
		require.NoError(t, s.SetOcpp16SecurityExtension(ctx, ofB, &no))
		got := recorded(t, s, station)
		require.NotNil(t, got)
		assert.True(t, *got)
	})
}
