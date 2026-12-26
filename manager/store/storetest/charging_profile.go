// SPDX-License-Identifier: Apache-2.0

package storetest

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thoughtworks/maeve-csms/manager/store"
)

// TestChargingProfileTransactions tests the transaction of a stored TxProfile: the number
// of an OCPP 1.6 transaction and the string of an OCPP 2.0.1 one are read back as they
// were set, and a profile that replaces another keeps only its own.
func TestChargingProfileTransactions(t *testing.T, newStore func(t *testing.T) store.Engine) {
	ctx := context.Background()
	s := newStore(t)
	registerStation(t, s, cdrStation, orgA)

	txProfile := func(id int, transactionId *int, ocpp201TransactionId *string) *store.ChargingProfile {
		return &store.ChargingProfile{
			ChargeStationId:        cdrStation,
			ConnectorId:            1,
			ChargingProfileId:      id,
			TransactionId:          transactionId,
			Ocpp201TransactionId:   ocpp201TransactionId,
			ChargingProfilePurpose: store.ChargingProfilePurposeTxProfile,
			ChargingProfileKind:    store.ChargingProfileKindAbsolute,
			ChargingSchedule: store.ChargingSchedule{
				ChargingRateUnit:       store.ChargingRateUnitA,
				ChargingSchedulePeriod: []store.ChargingSchedulePeriod{{StartPeriod: 0, Limit: 16}},
			},
		}
	}
	transactions := func() map[int][2]any {
		t.Helper()
		profiles, err := s.GetChargingProfiles(ctx, cdrStation, nil, nil, nil)
		require.NoError(t, err)
		found := map[int][2]any{}
		for _, p := range profiles {
			found[p.ChargingProfileId] = [2]any{p.TransactionId, p.Ocpp201TransactionId}
		}
		return found
	}

	require.NoError(t, s.SetChargingProfile(ctx, txProfile(7, ptr(7), nil)))
	require.NoError(t, s.SetChargingProfile(ctx, txProfile(8, nil, ptr("c6a3e1f0-tx-201"))))
	require.NoError(t, s.SetChargingProfile(ctx, txProfile(9, nil, nil)))
	assert.Equal(t, map[int][2]any{
		7: {ptr(7), (*string)(nil)},
		8: {(*int)(nil), ptr("c6a3e1f0-tx-201")},
		9: {(*int)(nil), (*string)(nil)},
	}, transactions())

	// a profile with the same id replaces the transaction too
	require.NoError(t, s.SetChargingProfile(ctx, txProfile(8, nil, nil)))
	require.NoError(t, s.SetChargingProfile(ctx, txProfile(9, nil, ptr("tx-9"))))
	assert.Equal(t, map[int][2]any{
		7: {ptr(7), (*string)(nil)},
		8: {(*int)(nil), (*string)(nil)},
		9: {(*int)(nil), ptr("tx-9")},
	}, transactions())
}
