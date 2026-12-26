// SPDX-License-Identifier: Apache-2.0

package ocpp201_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thoughtworks/maeve-csms/manager/events/eventstest"
	types "github.com/thoughtworks/maeve-csms/manager/ocpp/ocpp201"
	"github.com/thoughtworks/maeve-csms/manager/store"
)

// employeesGroup returns the id of the token group that EMP00001 is in.
func employeesGroup(t *testing.T, f *tariffFixture) string {
	t.Helper()
	group, err := f.engine.FindTokenGroupForUid(context.Background(), tariffOrgA, "EMP00001")
	require.NoError(t, err)
	require.NotNil(t, group)
	return group.Id
}

// A transaction that starts is recorded under the token group of its idToken, once: the
// group stays when the token moves to another group later.
func TestStartedEventRecordsTheTokenGroup(t *testing.T) {
	started := types.TransactionEventEnumTypeStarted
	f := newTariffFixture(t)
	groupId := employeesGroup(t, f)

	transaction := f.sendAt(t, tariffStation, transactionEvent(started, "tx-1", "EMP00001", 1, 1))
	assert.Equal(t, &groupId, transaction.TokenGroupId)

	transaction = f.sendAt(t, tariffStation, transactionEvent(started, "tx-2", "RFID0001", 1, 1))
	assert.Nil(t, transaction.TokenGroupId, "a token in no group")

	transaction = f.sendAt(t, tariffStation, transactionEvent(started, "tx-3", "EMP00001"))
	assert.Equal(t, &groupId, transaction.TokenGroupId, "also without the EVSE, which the tariff needs")

	transaction = f.sendAt(t, tariffStation, transactionEvent(started, "tx-4", ""))
	assert.Nil(t, transaction.TokenGroupId, "a transaction that starts without an idToken")

	require.NoError(t, f.engine.SetTokenGroup(context.Background(), tariffOrgA, "EMP00001", nil))
	transaction = f.sendAt(t, tariffStation, transactionEvent(types.TransactionEventEnumTypeUpdated, "tx-1", "EMP00001", 1, 1))
	assert.Equal(t, &groupId, transaction.TokenGroupId)
}

// A transaction of the legacy org is recorded under the group of the token in the org of
// its charge station.
func TestStartedEventOfTheLegacyOrgRecordsTheGroupOfTheOrgOfTheStation(t *testing.T) {
	f := newTariffFixture(t)
	groupId := employeesGroup(t, f)

	transaction := f.sendAt(t, "LEGACY01", transactionEvent(types.TransactionEventEnumTypeStarted, "tx-1", "EMP00001"))
	assert.Equal(t, store.LegacyOrgId, transaction.OrgId)
	assert.Equal(t, &groupId, transaction.TokenGroupId)
}

// Recording the token group does not read the transaction: a transaction that an event
// creates is read before (whether it exists) and after (for its org), with or without an
// EVSE, and not again for its token group.
func TestRecordingTheTokenGroupDoesNotReadTheTransaction(t *testing.T) {
	f := newTariffFixture(t)
	fixture := eventstest.New(f.engine, tariffOrgA, f.handler.Clock)
	backend := &primaryReads{Engine: fixture.Engine(f.engine)}
	f.handler.Store = backend

	_, err := f.handler.HandleCall(context.Background(), tariffStation, transactionEvent(types.TransactionEventEnumTypeStarted, "tx-1", "EMP00001", 1, 1))
	require.NoError(t, err)
	assert.Equal(t, 2, backend.finds)

	_, err = f.handler.HandleCall(context.Background(), tariffStation, transactionEvent(types.TransactionEventEnumTypeStarted, "tx-2", "EMP00001"))
	require.NoError(t, err)
	assert.Equal(t, 4, backend.finds, "no EVSE")

	groupId := employeesGroup(t, f)
	for _, transactionId := range []string{"tx-1", "tx-2"} {
		transaction, err := f.engine.FindTransaction(context.Background(), tariffStation, transactionId)
		require.NoError(t, err)
		assert.Equal(t, &groupId, transaction.TokenGroupId, transactionId)
	}
}
