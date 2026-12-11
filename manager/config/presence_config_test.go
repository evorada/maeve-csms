// SPDX-License-Identifier: Apache-2.0

package config_test

import (
	"context"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thoughtworks/maeve-csms/manager/config"
	"github.com/thoughtworks/maeve-csms/manager/handlers"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/transport"
	"github.com/thoughtworks/maeve-csms/manager/transport/nats/natstest"
	"github.com/thoughtworks/maeve-csms/manager/transport/tap"
)

func TestConfigurePresence(t *testing.T) {
	newConfig := func(t *testing.T, toml string) *config.BaseConfig {
		cfg := newTestConfig(t)
		cfg.ContractCertValidator.Ocsp.RootCertProvider.File.FileNames = []string{"testdata/root_ca.pem"}
		require.NoError(t, cfg.Load(strings.NewReader(toml)))
		return cfg
	}

	t.Run("defaults", func(t *testing.T) {
		cfg := newConfig(t, "")
		assert.Equal(t, config.PresenceConfig{Throttle: "15m0s", RetentionDays: 400}, cfg.Presence)

		settings, err := config.Configure(context.TODO(), cfg)
		require.NoError(t, err)

		tracker := settings.Presence
		require.NotNil(t, tracker)
		assert.Equal(t, 15*time.Minute, tracker.Throttle())
		assert.True(t, tracker.Tracking())
		// it sees the frames of the stations of both OCPP versions
		assert.IsType(t, &tap.Handler{}, settings.Ocpp16Handler)
		assert.IsType(t, &tap.Handler{}, settings.Ocpp201Handler)
		// and is told about the stations that the gateways report connected, next to what
		// keeps the history of the connections and what sends the queued commands
		require.NotNil(t, settings.Connectivity)
		assert.Same(t, tracker, settings.Connectivity.Sightings)
		assert.Same(t, settings.StatusRecorder, settings.Connectivity.History)
		assert.Same(t, settings.CommandDispatcher, settings.Connectivity.OnConnected)

		// the job that rolls the connected stations over to a new day
		require.NotNil(t, settings.PresenceRollover)
		assert.Same(t, tracker, settings.PresenceRollover.Tracker)
		assert.Same(t, settings.Storage, settings.PresenceRollover.Stations)
		assert.NotNil(t, settings.PresenceRollover.Clock)
		job := settings.PresenceRollover.Job()
		assert.Equal(t, "presence-rollover", job.Name)
		assert.Equal(t, time.Minute, job.Interval)

		// the job that removes the old days
		require.NotNil(t, settings.PresenceRetention)
		assert.Same(t, settings.Storage, settings.PresenceRetention.Store)
		assert.NotNil(t, settings.PresenceRetention.Clock)
		assert.Equal(t, 400, settings.PresenceRetention.RetentionDays)
		job = settings.PresenceRetention.Job()
		assert.Equal(t, "presence-prune", job.Name)
		assert.Equal(t, time.Hour, job.Interval)
	})

	t.Run("overridden", func(t *testing.T) {
		settings, err := config.Configure(context.TODO(), newConfig(t, "[presence]\nthrottle = \"5m\"\nretention_days = 30\n"))
		require.NoError(t, err)
		require.NotNil(t, settings.Presence)
		assert.Equal(t, 5*time.Minute, settings.Presence.Throttle())
		require.NotNil(t, settings.PresenceRetention)
		assert.Equal(t, 30, settings.PresenceRetention.RetentionDays)
	})

	for value, want := range map[string]string{
		"often": "failed to parse presence throttle",
		"":      "failed to parse presence throttle",
		"0s":    "presence throttle must be positive: 0s",
		"-15m":  "presence throttle must be positive: -15m",
	} {
		t.Run("throttle "+strconv.Quote(value), func(t *testing.T) {
			settings, err := config.Configure(context.TODO(), newConfig(t, "[presence]\nthrottle = "+strconv.Quote(value)+"\n"))
			require.Error(t, err)
			assert.ErrorContains(t, err, want)
			assert.Nil(t, settings)
		})
	}

	for _, value := range []int{0, -1} {
		t.Run("retention_days "+strconv.Itoa(value), func(t *testing.T) {
			settings, err := config.Configure(context.TODO(), newConfig(t, "[presence]\nretention_days = "+strconv.Itoa(value)+"\n"))
			require.Error(t, err)
			assert.ErrorContains(t, err, "presence retention_days must be at least 1: "+strconv.Itoa(value))
			assert.Nil(t, settings)
		})
	}

	// The ledger does not depend on the message log: with the recorder switched off the
	// frames of the stations are still sighted.
	t.Run("a frame of a station is in the ledger when the message log is disabled", func(t *testing.T) {
		_, url := natstest.RunServer(t, false)
		cfg := newConfig(t, "[transport]\ntype = \"nats\"\n[nats]\nurls = [\""+url+"\"]\n[message_log]\nenabled = false\n")
		settings, err := config.Configure(context.TODO(), cfg)
		require.NoError(t, err)
		t.Cleanup(settings.NatsConn.Close)
		require.Nil(t, settings.MessageLogRecorder)
		require.NotNil(t, settings.Presence)
		assert.IsType(t, &handlers.Router{}, tap.UnwrapHandler(settings.Ocpp16Handler))

		// a registered station whose connectors 1 and 2 reported a status
		ctx := context.Background()
		require.NoError(t, settings.Storage.SetChargeStationAuth(ctx, "CP001", &store.ChargeStationAuth{}))
		for _, connectorId := range []int{0, 1, 2} {
			require.NoError(t, settings.Storage.SetConnectorStatus(ctx, "CP001", connectorId, &store.ConnectorStatus{
				ChargeStationId: "CP001", ConnectorId: connectorId, Status: store.ConnectorStatusAvailable,
			}))
		}
		station, err := settings.Storage.LookupChargeStation(ctx, "CP001")
		require.NoError(t, err)
		require.NotNil(t, station)
		require.Equal(t, settings.DefaultOrgId, station.OrgId)

		go settings.Presence.Run(ctx)
		before := time.Now()
		assertHeartbeatRoundTrip(t, settings, url, "ocpp")
		require.NoError(t, settings.Presence.Close(ctx))

		// the day of the frame: the day of before, or the next one when midnight fell in
		// between
		var got []string
		for _, day := range []time.Time{before, before.AddDate(0, 0, 1)} {
			rows, err := settings.Storage.ListConnectorPresence(ctx, station.OrgId, day)
			require.NoError(t, err)
			for _, row := range rows {
				got = append(got, row.SubjectKey)
				assert.False(t, row.FirstSeen.Before(before.Truncate(time.Microsecond)))
				assert.False(t, row.LastSeen.After(time.Now()))
			}
		}
		assert.Equal(t, []string{"CP001#1", "CP001#2"}, got)
	})

	t.Run("an alive event of a gateway is a sighting", func(t *testing.T) {
		settings, err := config.Configure(context.TODO(), newConfig(t, ""))
		require.NoError(t, err)
		ctx := context.Background()
		require.NoError(t, settings.Storage.SetChargeStationAuth(ctx, "CP002", &store.ChargeStationAuth{}))
		require.NoError(t, settings.Storage.SetConnectorStatus(ctx, "CP002", 1, &store.ConnectorStatus{
			ChargeStationId: "CP002", ConnectorId: 1, Status: store.ConnectorStatusAvailable,
		}))

		// the time of the event is the clock of the gateway, and is not the time of the row
		before := time.Now()
		settings.Connectivity.HandleConnectionEvent(ctx, &transport.ConnectionEvent{
			Type: transport.ConnectionEventAlive, StationKey: "CP002", ConnectionId: "conn-1", GatewayId: "gw-1",
			At: before.AddDate(0, 0, -3),
		})
		require.NoError(t, settings.Presence.Close(ctx))

		var got []string
		for _, day := range []time.Time{before, before.AddDate(0, 0, 1)} {
			rows, err := settings.Storage.ListConnectorPresence(ctx, settings.DefaultOrgId, day)
			require.NoError(t, err)
			for _, row := range rows {
				got = append(got, row.SubjectKey)
				assert.False(t, row.FirstSeen.Before(before.Truncate(time.Microsecond)))
			}
		}
		assert.Equal(t, []string{"CP002#1"}, got)
		rows, err := settings.Storage.ListConnectorPresence(ctx, settings.DefaultOrgId, before.AddDate(0, 0, -3))
		require.NoError(t, err)
		assert.Empty(t, rows)
	})
}
