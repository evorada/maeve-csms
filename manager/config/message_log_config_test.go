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
	"github.com/thoughtworks/maeve-csms/manager/handlers"
	"github.com/thoughtworks/maeve-csms/manager/msglog"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/transport/mqtt"
	"github.com/thoughtworks/maeve-csms/manager/transport/nats/natstest"
	"github.com/thoughtworks/maeve-csms/manager/transport/tap"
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
		assert.Equal(t, config.MessageLogConfig{
			Enabled:         true,
			MaxPayloadBytes: 128 * 1024,
			BufferSize:      10_000,
			BatchSize:       500,
			FlushInterval:   "250ms",
			RetentionDays:   90,
			PrecreateDays:   3,
			MemoryCapacity:  10_000,
		}, cfg.MessageLog)

		settings, err := config.Configure(context.TODO(), cfg)
		require.NoError(t, err)
		require.NotNil(t, settings.MessageLogRecorder)
		assert.Equal(t, msglog.RecorderConfig{
			Enabled:         true,
			MaxPayloadBytes: 128 * 1024,
			BufferSize:      10_000,
			BatchSize:       500,
			FlushInterval:   250 * time.Millisecond,
		}, settings.MessageLogRecorder.Config())
		// the recorder sees the frames of both OCPP versions and what the manager sends
		assert.IsType(t, &tap.Handler{}, settings.Ocpp16Handler)
		assert.IsType(t, &tap.Handler{}, settings.Ocpp201Handler)
		assert.IsType(t, &tap.Emitter{}, settings.MsgEmitter)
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
		settings, err := config.Configure(context.TODO(), newConfig(t, "[message_log]\nretention_days = 30\nprecreate_days = 7\n"+
			"max_payload_bytes = 4096\nbuffer_size = 64\nbatch_size = 8\nflush_interval = \"2s\"\n"))
		require.NoError(t, err)
		require.NotNil(t, settings.MessageLog)
		assert.Equal(t, 30, settings.MessageLog.RetentionDays)
		assert.Equal(t, 7, settings.MessageLog.PrecreateDays)
		require.NotNil(t, settings.MessageLogRecorder)
		assert.Equal(t, msglog.RecorderConfig{
			Enabled:         true,
			MaxPayloadBytes: 4096,
			BufferSize:      64,
			BatchSize:       8,
			FlushInterval:   2 * time.Second,
		}, settings.MessageLogRecorder.Config())
	})

	t.Run("disabled: nothing is recorded, the log that exists is kept and read", func(t *testing.T) {
		settings, err := config.Configure(context.TODO(), newConfig(t, "[message_log]\nenabled = false\n"))
		require.NoError(t, err)
		assert.Nil(t, settings.MessageLogRecorder)
		// only the presence ledger stands between the transport and the routers: it sees
		// the frames of the stations all the same, and nothing sees what the manager sends
		require.NotNil(t, settings.Presence)
		assert.IsType(t, &tap.Handler{}, settings.Ocpp16Handler)
		assert.IsType(t, &tap.Handler{}, settings.Ocpp201Handler)
		assert.IsType(t, &handlers.Router{}, tap.UnwrapHandler(settings.Ocpp16Handler))
		assert.IsType(t, &handlers.Router{}, tap.UnwrapHandler(settings.Ocpp201Handler))
		assert.IsType(t, &mqtt.Emitter{}, settings.MsgEmitter)
		// the retention goes on
		require.NotNil(t, settings.MessageLog)
		assert.Equal(t, 90, settings.MessageLog.RetentionDays)
	})

	t.Run("the settings of the recorder are checked when it is disabled", func(t *testing.T) {
		settings, err := config.Configure(context.TODO(), newConfig(t, "[message_log]\nenabled = false\nbatch_size = 0\n"))
		require.Error(t, err)
		assert.ErrorContains(t, err, "message_log batch_size must be at least 1: 0")
		assert.Nil(t, settings)
	})

	t.Run("a frame that a station sends and its answer are recorded", func(t *testing.T) {
		_, url := natstest.RunServer(t, false)
		cfg := newConfig(t, "[transport]\ntype = \"nats\"\n[nats]\nurls = [\""+url+"\"]\n")
		settings, err := config.Configure(context.TODO(), cfg)
		require.NoError(t, err)
		t.Cleanup(settings.NatsConn.Close)
		require.NotNil(t, settings.MessageLogRecorder)

		ctx := context.Background()
		go settings.MessageLogRecorder.Run(ctx)
		from := time.Now().Add(-time.Minute)
		assertHeartbeatRoundTrip(t, settings, url, "ocpp")
		require.NoError(t, settings.MessageLogRecorder.Close(ctx))

		// the station is not registered: in single mode its frames belong to the only org
		orgId, exists, err := settings.TenantScoper.StationOrg(ctx, "CP001")
		require.NoError(t, err)
		require.False(t, exists)
		require.NotEmpty(t, orgId)
		page, err := settings.Storage.QueryMessageLog(ctx, store.MessageLogQuery{
			OrgId: orgId, StationKey: "CP001", From: from, To: time.Now().Add(time.Minute), Limit: 10,
		})
		require.NoError(t, err)
		require.Len(t, page.Entries, 2, "newest first: the answer, then the call")
		answer, call := page.Entries[0], page.Entries[1]

		assert.Equal(t, store.MessageDirectionIn, call.Direction)
		assert.Equal(t, store.MessageLogTypeCall, call.MessageType)
		assert.Equal(t, "Heartbeat", call.Action)
		assert.Equal(t, "hb-1", call.MessageId)
		assert.Equal(t, "1.6", call.OcppVersion)
		assert.JSONEq(t, `{}`, string(call.Payload))
		assert.Equal(t, 2, call.PayloadBytes)

		assert.Equal(t, store.MessageDirectionOut, answer.Direction)
		assert.Equal(t, store.MessageLogTypeCallResult, answer.MessageType)
		assert.Equal(t, "Heartbeat", answer.Action)
		assert.Equal(t, "hb-1", answer.MessageId)
		assert.Equal(t, "1.6", answer.OcppVersion)
		assert.Contains(t, string(answer.Payload), "currentTime")
		assert.False(t, answer.Timestamp.Before(call.Timestamp), "an answer is not older than its call")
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

	for _, key := range []string{"max_payload_bytes", "buffer_size", "batch_size", "retention_days", "precreate_days", "memory_capacity"} {
		for _, value := range []int{0, -1} {
			t.Run(key+" "+strconv.Itoa(value), func(t *testing.T) {
				settings, err := config.Configure(context.TODO(), newConfig(t, "[message_log]\n"+key+" = "+strconv.Itoa(value)+"\n"))
				require.Error(t, err)
				assert.ErrorContains(t, err, "message_log "+key+" must be at least 1: "+strconv.Itoa(value))
				assert.Nil(t, settings)
			})
		}
	}

	for value, want := range map[string]string{
		"soon": "failed to parse message_log flush_interval",
		"0s":   "message_log flush_interval must be positive: 0s",
		"-1s":  "message_log flush_interval must be positive: -1s",
		"":     "failed to parse message_log flush_interval",
	} {
		t.Run("flush_interval "+strconv.Quote(value), func(t *testing.T) {
			settings, err := config.Configure(context.TODO(), newConfig(t, "[message_log]\nflush_interval = "+strconv.Quote(value)+"\n"))
			require.Error(t, err)
			assert.ErrorContains(t, err, want)
			assert.Nil(t, settings)
		})
	}
}
