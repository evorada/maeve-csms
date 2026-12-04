// SPDX-License-Identifier: Apache-2.0

package config_test

import (
	"context"
	"encoding/json"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thoughtworks/maeve-csms/manager/config"
	"github.com/thoughtworks/maeve-csms/manager/msglog"
	"github.com/thoughtworks/maeve-csms/manager/store"
)

func TestConfigureMessageLog(t *testing.T) {
	newConfig := func(t *testing.T, toml string) *config.BaseConfig {
		cfg := newTestConfig(t)
		cfg.ContractCertValidator.Ocsp.RootCertProvider.File.FileNames = []string{"testdata/root_ca.pem"}
		require.NoError(t, cfg.Load(strings.NewReader(toml)))
		return cfg
	}

	t.Run("defaults", func(t *testing.T) {
		cfg := newConfig(t, "")
		assert.Equal(t, config.MessageLogConfig{RetentionDays: 90, PrecreateDays: 3, MemoryCapacity: 10_000}, cfg.MessageLog)

		settings, err := config.Configure(context.TODO(), cfg)
		require.NoError(t, err)
		require.NotNil(t, settings.MessageLog)
		assert.Same(t, settings.Storage, settings.MessageLog.Store)
		assert.NotNil(t, settings.MessageLog.Clock)
		assert.Equal(t, 90, settings.MessageLog.RetentionDays)
		assert.Equal(t, 3, settings.MessageLog.PrecreateDays)
		job := settings.MessageLog.Job()
		assert.Equal(t, msglog.JobName, job.Name)
		assert.Equal(t, time.Hour, job.Interval)
	})

	t.Run("overridden", func(t *testing.T) {
		settings, err := config.Configure(context.TODO(), newConfig(t, "[message_log]\nretention_days = 30\nprecreate_days = 7\n"))
		require.NoError(t, err)
		require.NotNil(t, settings.MessageLog)
		assert.Equal(t, 30, settings.MessageLog.RetentionDays)
		assert.Equal(t, 7, settings.MessageLog.PrecreateDays)
	})

	t.Run("the in-memory storage keeps memory_capacity messages", func(t *testing.T) {
		settings, err := config.Configure(context.TODO(), newConfig(t, "[message_log]\nmemory_capacity = 3\n"))
		require.NoError(t, err)

		ctx := context.Background()
		at := time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC)
		var entries []*store.MessageLogEntry
		for i := range 4 {
			entries = append(entries, &store.MessageLogEntry{
				Timestamp:   at.Add(time.Duration(i) * time.Second),
				OrgId:       "0193b2c4-0000-7000-8000-0000000000a1",
				StationKey:  "k7f2.cs001",
				OcppVersion: "1.6",
				Direction:   store.MessageDirectionIn,
				MessageType: store.MessageLogTypeCall,
				Action:      "Heartbeat",
				MessageId:   "m" + strconv.Itoa(i),
				Payload:     json.RawMessage(`{}`),
			})
		}
		require.NoError(t, settings.Storage.AppendMessageLog(ctx, entries))
		page, err := settings.Storage.QueryMessageLog(ctx, store.MessageLogQuery{
			OrgId: "0193b2c4-0000-7000-8000-0000000000a1", StationKey: "k7f2.cs001",
			From: at, To: at.Add(time.Minute), Limit: 10,
		})
		require.NoError(t, err)
		var ids []string
		for _, e := range page.Entries {
			ids = append(ids, e.MessageId)
		}
		assert.Equal(t, []string{"m3", "m2", "m1"}, ids, "the oldest is dropped")
	})

	for _, key := range []string{"retention_days", "precreate_days", "memory_capacity"} {
		for _, value := range []int{0, -1} {
			t.Run(key+" "+strconv.Itoa(value), func(t *testing.T) {
				settings, err := config.Configure(context.TODO(), newConfig(t, "[message_log]\n"+key+" = "+strconv.Itoa(value)+"\n"))
				require.Error(t, err)
				assert.ErrorContains(t, err, "message_log "+key+" must be at least 1: "+strconv.Itoa(value))
				assert.Nil(t, settings)
			})
		}
	}
}
