// SPDX-License-Identifier: Apache-2.0

package config

import (
	"fmt"

	"golang.org/x/exp/slog"
	"k8s.io/utils/clock"

	"github.com/thoughtworks/maeve-csms/manager/events"
	"github.com/thoughtworks/maeve-csms/manager/msglog"
	"github.com/thoughtworks/maeve-csms/manager/status"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/tenancy"
)

// StatusHistoryConfig configures the history of the statuses of the connectors and of the
// connections of the charge stations.
type StatusHistoryConfig struct {
	// RetentionDays is how many days of the history are kept: a daily job removes the
	// entries that are older.
	RetentionDays int `mapstructure:"retention_days" toml:"retention_days"`
}

// parseStatusHistoryConfig checks [status_history]: the retention must be at least a day.
func parseStatusHistoryConfig(cfg *StatusHistoryConfig) error {
	if cfg.RetentionDays < 1 {
		return fmt.Errorf("status_history retention_days must be at least 1: %d", cfg.RetentionDays)
	}
	return nil
}

// getStationOrgs creates what gives the org that owns a charge station to what records
// about the stations (the message log, the status history): the org that the API reads
// the station under (the scoper), kept for a few minutes for each station.
func getStationOrgs(scoper *tenancy.Scoper) msglog.OrgResolver {
	return msglog.NewCachingOrgResolver(msglog.StationOrgResolver{Stations: scoper}, clock.RealClock{},
		msglog.DefaultOrgCacheTTL, msglog.DefaultOrgCacheSize)
}

// getStatusRecorder creates what stores the statuses that the connectors report, emits
// their events and keeps the history of the statuses and of the connections of the
// stations. With Firestore storage, which has no status history, it stores the statuses
// and keeps no history.
func getStatusRecorder(storageType string, engine store.Engine, domainEvents events.Emitter, orgs msglog.OrgResolver) *status.Recorder {
	recorder := &status.Recorder{
		Status: engine,
		Clock:  clock.RealClock{},
		Events: domainEvents,
		Tx:     engine,
	}
	if storageType == "firestore" {
		slog.Warn("the status history is not kept: the firestore storage does not implement it")
		return recorder
	}
	recorder.History = engine
	recorder.Orgs = orgs
	return recorder
}

// getStatusHistoryRetention creates what removes the entries of the status history that
// are older than the retention. It is nil with Firestore storage, which has no status
// history.
func getStatusHistoryRetention(cfg *StatusHistoryConfig, storageType string, engine store.Engine) *status.Retention {
	if storageType == "firestore" {
		return nil
	}
	return &status.Retention{
		Store:         engine,
		Clock:         clock.RealClock{},
		RetentionDays: cfg.RetentionDays,
	}
}
