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
	"github.com/thoughtworks/maeve-csms/manager/handlers/ocpp16"
	"github.com/thoughtworks/maeve-csms/manager/handlers/ocpp201"
	"github.com/thoughtworks/maeve-csms/manager/status"
	"github.com/thoughtworks/maeve-csms/manager/store"
)

func TestConfigureStatusHistory(t *testing.T) {
	newConfig := func(t *testing.T, toml string) *config.BaseConfig {
		cfg := newTestConfig(t)
		cfg.ContractCertValidator.Ocsp.RootCertProvider.File.FileNames = []string{"testdata/root_ca.pem"}
		require.NoError(t, cfg.Load(strings.NewReader(toml)))
		return cfg
	}

	t.Run("defaults", func(t *testing.T) {
		cfg := newConfig(t, "")
		assert.Equal(t, config.StatusHistoryConfig{RetentionDays: 400}, cfg.StatusHistory)

		settings, err := config.Configure(context.TODO(), cfg)
		require.NoError(t, err)

		// one recorder stores the statuses, keeps their history and emits their events
		recorder := settings.StatusRecorder
		require.NotNil(t, recorder)
		assert.Same(t, settings.Storage, recorder.Status)
		assert.Same(t, settings.Storage, recorder.History)
		assert.Same(t, settings.Storage, recorder.Tx)
		assert.Equal(t, settings.Events, recorder.Events)
		assert.NotNil(t, recorder.Orgs)
		assert.NotNil(t, recorder.Clock)
		// the handler of the status notifications of OCPP 1.6 records with it
		handler, ok := routerOf(t, settings.Ocpp16Handler).CallRoutes["StatusNotification"].Handler.(ocpp16.StatusNotificationHandler)
		require.True(t, ok)
		assert.Same(t, recorder, handler.Recorder)
		// and so does the one of OCPP 2.0.1
		handler201, ok := routerOf(t, settings.Ocpp201Handler).CallRoutes["StatusNotification"].Handler.(ocpp201.StatusNotificationHandler)
		require.True(t, ok)
		assert.Same(t, recorder, handler201.Recorder)
		// and so does what tracks the connections of the stations
		require.NotNil(t, settings.Connectivity)
		assert.Same(t, recorder, settings.Connectivity.History)

		// the daily job
		require.NotNil(t, settings.StatusHistory)
		assert.Same(t, settings.Storage, settings.StatusHistory.Store)
		assert.NotNil(t, settings.StatusHistory.Clock)
		assert.Equal(t, 400, settings.StatusHistory.RetentionDays)
		job := settings.StatusHistory.Job()
		assert.Equal(t, "status-history-prune", job.Name)
		assert.Equal(t, 24*time.Hour, job.Interval)
	})

	t.Run("overridden", func(t *testing.T) {
		settings, err := config.Configure(context.TODO(), newConfig(t, "[status_history]\nretention_days = 30\n"))
		require.NoError(t, err)
		require.NotNil(t, settings.StatusHistory)
		assert.Equal(t, 30, settings.StatusHistory.RetentionDays)
	})

	for _, value := range []int{0, -1} {
		t.Run("retention_days "+strconv.Itoa(value), func(t *testing.T) {
			settings, err := config.Configure(context.TODO(), newConfig(t, "[status_history]\nretention_days = "+strconv.Itoa(value)+"\n"))
			require.Error(t, err)
			assert.ErrorContains(t, err, "status_history retention_days must be at least 1: "+strconv.Itoa(value))
			assert.Nil(t, settings)
		})
	}

	t.Run("a status and a connection are kept under the org of the station", func(t *testing.T) {
		settings, err := config.Configure(context.TODO(), newConfig(t, ""))
		require.NoError(t, err)
		ctx := context.Background()
		from := time.Now().Add(-time.Minute)

		require.NoError(t, settings.StatusRecorder.RecordConnectivity(ctx, "CP001", true, time.Time{}))
		for _, reported := range []store.ConnectorStatusType{
			store.ConnectorStatusAvailable,
			store.ConnectorStatusAvailable, // again: no change
			store.ConnectorStatusCharging,
		} {
			_, err := settings.StatusRecorder.RecordConnectorStatus(ctx, "CP001", status.ConnectorStatusUpdate{
				ConnectorId: 1, Status: reported, ErrorCode: store.ConnectorErrorCodeNoError,
			})
			require.NoError(t, err)
		}

		// the station is not registered: in single mode it belongs to the only org
		orgId, exists, err := settings.TenantScoper.StationOrg(ctx, "CP001")
		require.NoError(t, err)
		require.False(t, exists)
		require.NotEmpty(t, orgId)
		page, err := settings.Storage.ListStatusHistory(ctx, store.StatusHistoryQuery{
			OrgId: orgId, StationKey: "CP001", From: from, To: time.Now().Add(time.Minute), Limit: 10,
		})
		require.NoError(t, err)
		got := []string{}
		for _, e := range page.Entries {
			got = append(got, string(e.Kind)+" "+strconv.Itoa(e.ConnectorId)+" "+e.Status)
		}
		assert.Equal(t, []string{"connector 1 Charging", "connector 1 Available", "connectivity 0 Connected"}, got, "newest first")

		// the status of the connector is the last one that it reported
		statuses, err := settings.Storage.ListConnectorStatuses(ctx, "CP001")
		require.NoError(t, err)
		require.Len(t, statuses, 1)
		assert.Equal(t, store.ConnectorStatusCharging, statuses[0].Status)
	})
}
