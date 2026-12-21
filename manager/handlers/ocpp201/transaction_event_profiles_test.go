// SPDX-License-Identifier: Apache-2.0

package ocpp201_test

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	types "github.com/thoughtworks/maeve-csms/manager/ocpp/ocpp201"
	"github.com/thoughtworks/maeve-csms/manager/store"
)

// storeProfile stores a charging profile of the tariff station; transactionId is its
// OCPP 2.0.1 transaction, none when "".
func storeProfile(t *testing.T, engine store.Engine, id int, purpose store.ChargingProfilePurpose, transactionId string) {
	t.Helper()
	profile := &store.ChargingProfile{ChargeStationId: tariffStation, ConnectorId: 1, ChargingProfileId: id,
		ChargingProfilePurpose: purpose, ChargingProfileKind: store.ChargingProfileKindAbsolute,
		ChargingSchedule: store.ChargingSchedule{ChargingRateUnit: store.ChargingRateUnitA,
			ChargingSchedulePeriod: []store.ChargingSchedulePeriod{{Limit: 16}}}}
	if transactionId != "" {
		profile.Ocpp201TransactionId = &transactionId
	}
	require.NoError(t, engine.SetChargingProfile(context.Background(), profile))
}

// profileIds returns the ids of the stored profiles of the tariff station.
func profileIds(t *testing.T, engine store.Engine) []int {
	t.Helper()
	profiles, err := engine.GetChargingProfiles(context.Background(), tariffStation, nil, nil, nil)
	require.NoError(t, err)
	var ids []int
	for _, p := range profiles {
		ids = append(ids, p.ChargingProfileId)
	}
	return ids
}

// The station discards the TxProfiles of a transaction when it ends: the manager removes
// those that it keeps, and only those.
func TestTheTxProfilesOfATransactionLeaveTheStoreWhenItEnds(t *testing.T) {
	f := newTariffFixture(t)
	storeProfile(t, f.engine, 1, store.ChargingProfilePurposeTxProfile, "tx-1")
	storeProfile(t, f.engine, 2, store.ChargingProfilePurposeTxProfile, "tx-1")
	storeProfile(t, f.engine, 3, store.ChargingProfilePurposeTxProfile, "tx-2")
	storeProfile(t, f.engine, 4, store.ChargingProfilePurposeTxDefaultProfile, "")
	storeProfile(t, f.engine, 5, store.ChargingProfilePurposeTxProfile, "")

	f.send(t, analysisEvent(types.TransactionEventEnumTypeStarted, "tx-1", 0, 0, 100_000, 1, 1))
	f.send(t, analysisEvent(types.TransactionEventEnumTypeUpdated, "tx-1", 1, 30, 105_500, 1, 1))
	assert.ElementsMatch(t, []int{1, 2, 3, 4, 5}, profileIds(t, f.engine), "kept while the transaction runs")

	f.send(t, analysisEvent(types.TransactionEventEnumTypeEnded, "tx-1", 2, 60, 111_000, 1, 1))
	assert.ElementsMatch(t, []int{3, 4, 5}, profileIds(t, f.engine),
		"the TxProfiles of another transaction, of none, and the other profiles stay")
}

// failingProfiles is a store whose charging profiles cannot be read or cleared.
type failingProfiles struct {
	store.Engine
	readErr, clearErr error
}

func (s failingProfiles) GetChargingProfiles(ctx context.Context, csId string, connectorId *int, purpose *store.ChargingProfilePurpose,
	stackLevel *int) ([]*store.ChargingProfile, error) {
	if s.readErr != nil {
		return nil, s.readErr
	}
	return s.Engine.GetChargingProfiles(ctx, csId, connectorId, purpose, stackLevel)
}

func (s failingProfiles) ClearChargingProfile(ctx context.Context, csId string, profileId, connectorId *int,
	purpose *store.ChargingProfilePurpose, stackLevel *int) (int, error) {
	if s.clearErr != nil {
		return 0, s.clearErr
	}
	return s.Engine.ClearChargingProfile(ctx, csId, profileId, connectorId, purpose, stackLevel)
}

// What fails while the TxProfiles are removed is logged: the end of the transaction is
// answered as ever.
func TestTheEndOfATransactionIsAnsweredWhenItsTxProfilesCannotBeRemoved(t *testing.T) {
	for name, failing := range map[string]failingProfiles{
		"read":  {readErr: errors.New("store down")},
		"clear": {clearErr: errors.New("store down")},
	} {
		t.Run(name, func(t *testing.T) {
			f := newTariffFixture(t)
			storeProfile(t, f.engine, 1, store.ChargingProfilePurposeTxProfile, "tx-1")
			failing.Engine = f.engine
			f.handler.Store = failing

			f.send(t, analysisEvent(types.TransactionEventEnumTypeStarted, "tx-1", 0, 0, 100_000, 1, 1))
			ended := f.send(t, analysisEvent(types.TransactionEventEnumTypeEnded, "tx-1", 1, 60, 111_000, 1, 1))
			assert.Positive(t, ended.EndedSeqNo, "the transaction ended")
			assert.Equal(t, []int{1}, profileIds(t, f.engine), "the profile is kept")
		})
	}
}
