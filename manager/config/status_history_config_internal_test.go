// SPDX-License-Identifier: Apache-2.0

package config

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	clockTest "k8s.io/utils/clock/testing"

	"github.com/thoughtworks/maeve-csms/manager/events"
	"github.com/thoughtworks/maeve-csms/manager/store/inmemory"
	"github.com/thoughtworks/maeve-csms/manager/tenancy"
)

func TestParseStatusHistoryConfig(t *testing.T) {
	for _, days := range []int{1, 30, 400, 3650} {
		assert.NoError(t, parseStatusHistoryConfig(&StatusHistoryConfig{RetentionDays: days}), days)
	}
	assert.EqualError(t, parseStatusHistoryConfig(&StatusHistoryConfig{}), "status_history retention_days must be at least 1: 0")
	assert.EqualError(t, parseStatusHistoryConfig(&StatusHistoryConfig{RetentionDays: -7}), "status_history retention_days must be at least 1: -7")
}

func TestGetStatusRecorder(t *testing.T) {
	engine := inmemory.NewStore(clockTest.NewFakePassiveClock(time.Now()))
	orgs := getStationOrgs(&tenancy.Scoper{})

	for _, storageType := range []string{"postgres", "in_memory"} {
		recorder := getStatusRecorder(storageType, engine, events.NopEmitter{}, orgs)
		require.NotNil(t, recorder, storageType)
		assert.Same(t, engine, recorder.Status)
		assert.Same(t, engine, recorder.History)
		assert.Same(t, engine, recorder.Tx)
		assert.Equal(t, orgs, recorder.Orgs)
		assert.Equal(t, events.NopEmitter{}, recorder.Events)
		assert.NotNil(t, recorder.Clock)
	}

	// Firestore has no status history: the statuses of the connectors are stored all the
	// same, and no org is looked up for a history that is not kept
	recorder := getStatusRecorder("firestore", engine, events.NopEmitter{}, orgs)
	require.NotNil(t, recorder)
	assert.Same(t, engine, recorder.Status)
	assert.Same(t, engine, recorder.Tx)
	assert.Nil(t, recorder.History)
	assert.Nil(t, recorder.Orgs)
}

func TestGetStatusHistoryRetention(t *testing.T) {
	cfg := &StatusHistoryConfig{RetentionDays: 30}
	engine := inmemory.NewStore(clockTest.NewFakePassiveClock(time.Now()))

	assert.Nil(t, getStatusHistoryRetention(cfg, "firestore", engine), "Firestore has no status history")
	for _, storageType := range []string{"postgres", "in_memory"} {
		retention := getStatusHistoryRetention(cfg, storageType, engine)
		require.NotNil(t, retention, storageType)
		assert.Same(t, engine, retention.Store)
		assert.NotNil(t, retention.Clock)
		assert.Equal(t, 30, retention.RetentionDays)
	}
}
