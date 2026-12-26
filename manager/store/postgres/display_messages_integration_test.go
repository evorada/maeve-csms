// SPDX-License-Identifier: Apache-2.0

//go:build integration

package postgres_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/store/storetest"
)

func TestDisplayMessage_SetAndGet(t *testing.T) {
	defer truncateAll(t)
	ctx := context.Background()

	err := testStore.SetChargeStationAuth(ctx, "cs001", &store.ChargeStationAuth{
		SecurityProfile: store.UnsecuredTransportWithBasicAuth,
	})
	require.NoError(t, err)

	msg := &store.DisplayMessage{
		ChargeStationId: "cs001",
		Id:              1,
		Priority:        store.MessagePriorityNormalCycle,
		Message: store.MessageContent{
			Content: "Hello World",
			Format:  store.MessageFormatASCII,
		},
	}

	err = testStore.SetDisplayMessage(ctx, msg)
	require.NoError(t, err)

	got, err := testStore.GetDisplayMessage(ctx, "cs001", 1)
	require.NoError(t, err)
	require.NotNil(t, got)
	assert.Equal(t, "Hello World", got.Message.Content)
}

func TestDisplayMessage_List(t *testing.T) {
	defer truncateAll(t)
	ctx := context.Background()

	err := testStore.SetChargeStationAuth(ctx, "cs001", &store.ChargeStationAuth{
		SecurityProfile: store.UnsecuredTransportWithBasicAuth,
	})
	require.NoError(t, err)

	for i := 1; i <= 3; i++ {
		err := testStore.SetDisplayMessage(ctx, &store.DisplayMessage{
			ChargeStationId: "cs001",
			Id:              i,
			Priority:        store.MessagePriorityNormalCycle,
			Message: store.MessageContent{
				Content: "Message",
				Format:  store.MessageFormatASCII,
			},
		})
		require.NoError(t, err)
	}

	results, err := testStore.ListDisplayMessages(ctx, "cs001", nil, nil)
	require.NoError(t, err)
	assert.Len(t, results, 3)
}

func TestDisplayMessage_Delete(t *testing.T) {
	defer truncateAll(t)
	ctx := context.Background()

	err := testStore.SetChargeStationAuth(ctx, "cs001", &store.ChargeStationAuth{
		SecurityProfile: store.UnsecuredTransportWithBasicAuth,
	})
	require.NoError(t, err)

	err = testStore.SetDisplayMessage(ctx, &store.DisplayMessage{
		ChargeStationId: "cs001",
		Id:              1,
		Priority:        store.MessagePriorityNormalCycle,
		Message: store.MessageContent{
			Content: "Temp",
			Format:  store.MessageFormatASCII,
		},
	})
	require.NoError(t, err)

	err = testStore.DeleteDisplayMessage(ctx, "cs001", 1)
	require.NoError(t, err)

	got, err := testStore.GetDisplayMessage(ctx, "cs001", 1)
	require.NoError(t, err)
	assert.Nil(t, got)
}

func TestDisplayMessage_DeleteAll(t *testing.T) {
	defer truncateAll(t)
	ctx := context.Background()

	err := testStore.SetChargeStationAuth(ctx, "cs001", &store.ChargeStationAuth{
		SecurityProfile: store.UnsecuredTransportWithBasicAuth,
	})
	require.NoError(t, err)

	for i := 1; i <= 3; i++ {
		err := testStore.SetDisplayMessage(ctx, &store.DisplayMessage{
			ChargeStationId: "cs001",
			Id:              i,
			Priority:        store.MessagePriorityNormalCycle,
			Message: store.MessageContent{
				Content: "Msg",
				Format:  store.MessageFormatASCII,
			},
		})
		require.NoError(t, err)
	}

	err = testStore.DeleteAllDisplayMessages(ctx, "cs001")
	require.NoError(t, err)

	results, err := testStore.ListDisplayMessages(ctx, "cs001", nil, nil)
	require.NoError(t, err)
	assert.Empty(t, results)
}

func TestDisplayMessageStore(t *testing.T) {
	storetest.TestDisplayMessageStore(t, emptyTestStore)
}

// The migration keeps the display messages that are there as accepted messages of the
// CSMS, with the org of their charge station (the legacy org without one), and down keeps
// the messages.
func TestMigration_DisplayMessageSync(t *testing.T) {
	ctx := context.Background()
	const (
		versionBefore = 70
		versionAfter  = 71
		orgA          = "0193b2c4-0000-7000-8000-0000000000a1"
	)
	migrationConnString, pool := migrationTestDatabase(t, "maeve_migration_000071")
	exec := func(sql string, args ...any) {
		t.Helper()
		_, err := pool.Exec(ctx, sql, args...)
		require.NoError(t, err)
	}
	type row struct {
		Org, SyncStatus, Source string
		Missing                 bool
		Content                 string
	}
	message := func(station string, id int) row {
		t.Helper()
		var r row
		require.NoError(t, pool.QueryRow(ctx, `SELECT org_id::text, sync_status, source, missing_on_station, content
			FROM display_messages WHERE charge_station_id = $1 AND message_id = $2`, station, id).
			Scan(&r.Org, &r.SyncStatus, &r.Source, &r.Missing, &r.Content))
		return r
	}

	migrateTo(t, migrationConnString, versionBefore)
	exec(`INSERT INTO charge_stations (charge_station_id, security_profile, org_id) VALUES ('csa', 1, $1)`, orgA)
	exec(`INSERT INTO display_messages (charge_station_id, message_id, priority, content, format)
		VALUES ('csa', 1, 'NormalCycle', 'Hello', 'ASCII'), ('gone', 2, 'InFront', 'Bye', 'UTF8')`)

	migrateTo(t, migrationConnString, versionAfter)
	assert.Equal(t, row{Org: orgA, SyncStatus: "accepted", Source: "csms", Content: "Hello"}, message("csa", 1))
	assert.Equal(t, row{Org: store.LegacyOrgId, SyncStatus: "accepted", Source: "csms", Content: "Bye"}, message("gone", 2))
	_, err := pool.Exec(ctx, `INSERT INTO display_messages (org_id, charge_station_id, message_id, priority, content, format, sync_status)
		VALUES ($1, 'csa', 3, 'NormalCycle', 'x', 'ASCII', 'sent')`, orgA)
	assert.ErrorContains(t, err, "display_messages_sync_status_check")
	_, err = pool.Exec(ctx, `INSERT INTO display_messages (org_id, charge_station_id, message_id, priority, content, format, source)
		VALUES ($1, 'csa', 3, 'NormalCycle', 'x', 'ASCII', 'cpo')`, orgA)
	assert.ErrorContains(t, err, "display_messages_source_check")
	_, err = pool.Exec(ctx, `INSERT INTO display_messages (charge_station_id, message_id, priority, content, format)
		VALUES ('csa', 3, 'NormalCycle', 'x', 'ASCII')`)
	assert.ErrorContains(t, err, "org_id", "a message needs an org")
	exec(`INSERT INTO display_messages (org_id, charge_station_id, message_id, priority, content, format, sync_status, source, reported_request_id)
		VALUES ($1, 'csa', 4, 'NormalCycle', 'Theirs', 'UTF8', 'reported', 'station', 9)`, orgA)

	migrateTo(t, migrationConnString, versionBefore)
	var count int
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM display_messages`).Scan(&count))
	assert.Equal(t, 3, count)
	_, err = pool.Exec(ctx, `SELECT org_id FROM display_messages`)
	assert.Error(t, err, "down removes the columns")

	migrateTo(t, migrationConnString, versionAfter)
	assert.Equal(t, row{Org: orgA, SyncStatus: "accepted", Source: "csms", Content: "Theirs"}, message("csa", 4))
}
