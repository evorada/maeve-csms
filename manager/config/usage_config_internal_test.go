// SPDX-License-Identifier: Apache-2.0

package config

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	clockTest "k8s.io/utils/clock/testing"

	"github.com/thoughtworks/maeve-csms/manager/presence"
	"github.com/thoughtworks/maeve-csms/manager/store/inmemory"
	"github.com/thoughtworks/maeve-csms/manager/usage"
)

func TestParseUsageConfig(t *testing.T) {
	for value, want := range map[string]time.Duration{
		"10m":      10 * time.Minute,
		"10m0s":    10 * time.Minute,
		"5m10.5s":  5*time.Minute + 10*time.Second + 500*time.Millisecond,
		"310001ms": 5*time.Minute + 10*time.Second + time.Millisecond,
		"1h":       time.Hour,
		"24h":      24 * time.Hour,
	} {
		lag, err := parseUsageConfig(&UsageConfig{CompletenessLag: value})
		require.NoError(t, err, value)
		assert.Equal(t, want, lag, value)
	}

	// a day must not be answered as complete while the presence ledger can still write a
	// row of it: a sighting of its last moment waits up to 5 minutes and is written
	// within 10 seconds
	require.Equal(t, 5*time.Minute+10*time.Second, presence.MaxWriteDelay)
	const tooShort = "usage completeness_lag must be longer than 5m10s, the time that a row of a finished day can still be written to the presence ledger: "
	for value, want := range map[string]string{
		"":       "failed to parse usage completeness_lag",
		"soon":   "failed to parse usage completeness_lag",
		"10":     "failed to parse usage completeness_lag",
		"0s":     "usage completeness_lag must be positive: 0s",
		"-10m":   "usage completeness_lag must be positive: -10m",
		"1ns":    tooShort + "1ns",
		"1m":     tooShort + "1m0s",
		"5m":     tooShort + "5m0s",
		"5m10s":  tooShort + "5m10s",
		"310s":   tooShort + "5m10s",
		"0h5m9s": tooShort + "5m9s",
	} {
		lag, err := parseUsageConfig(&UsageConfig{CompletenessLag: value})
		assert.ErrorContains(t, err, want, value)
		assert.Zero(t, lag, value)
	}
}

func TestGetUsageService(t *testing.T) {
	presenceCfg := &PresenceConfig{Throttle: "15m", RetentionDays: 30}
	engine := inmemory.NewStore(clockTest.NewFakePassiveClock(time.Now()))

	assert.Nil(t, getUsageService(10*time.Minute, presenceCfg, "firestore", engine), "Firestore has no presence ledger")
	for _, storageType := range []string{"postgres", "in_memory"} {
		service := getUsageService(12*time.Minute, presenceCfg, storageType, engine)
		require.NotNil(t, service, storageType)
		assert.Same(t, engine, service.Presence)
		// the ledger is read in a transaction of the storage: on the primary, with replicas
		assert.Same(t, engine, service.Tx)
		assert.NotNil(t, service.Clock)
		assert.Equal(t, 12*time.Minute, service.CompletenessLag)
		// the days that are answered are the days that the prune of the ledger keeps
		assert.Equal(t, 30, service.RetentionDays)
		assert.Equal(t, getPresenceRetention(presenceCfg, storageType, engine).RetentionDays, service.RetentionDays)
	}
}

func TestDefaultUsageConfig(t *testing.T) {
	assert.Equal(t, UsageConfig{CompletenessLag: "10m0s"}, DefaultConfig.Usage)
	lag, err := parseUsageConfig(&DefaultConfig.Usage)
	require.NoError(t, err)
	assert.Equal(t, usage.DefaultCompletenessLag, lag)
	assert.Greater(t, lag, presence.MaxWriteDelay)
}
