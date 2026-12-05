// SPDX-License-Identifier: Apache-2.0

package config

import (
	"context"
	"fmt"

	"golang.org/x/exp/slog"
	"k8s.io/utils/clock"

	"github.com/thoughtworks/maeve-csms/manager/msglog"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/tenancy"
	"github.com/thoughtworks/maeve-csms/manager/transport/tap"
)

// MessageLogConfig configures the log of the OCPP messages.
type MessageLogConfig struct {
	// Enabled says whether the OCPP frames are recorded. The log that exists is kept, and
	// served by the API, either way.
	Enabled bool `mapstructure:"enabled" toml:"enabled"`
	// MaxPayloadBytes is the largest payload of a frame that is kept: of a larger one
	// only its size and its hash are.
	MaxPayloadBytes int `mapstructure:"max_payload_bytes" toml:"max_payload_bytes"`
	// BufferSize is how many frames can wait to be written. A frame that finds the buffer
	// full is dropped.
	BufferSize int `mapstructure:"buffer_size" toml:"buffer_size"`
	// BatchSize is how many frames are written together at most.
	BatchSize int `mapstructure:"batch_size" toml:"batch_size"`
	// FlushInterval is the longest time that a frame waits for its batch to fill.
	FlushInterval string `mapstructure:"flush_interval" toml:"flush_interval"`
	// RetentionDays is how many days of the log are kept besides today: the job drops the
	// partitions of the days before.
	RetentionDays int `mapstructure:"retention_days" toml:"retention_days"`
	// PrecreateDays is how many days after today get their partition ahead of time.
	PrecreateDays int `mapstructure:"precreate_days" toml:"precreate_days"`
	// MemoryCapacity is how many messages the in-memory storage keeps (the newest).
	MemoryCapacity int `mapstructure:"memory_capacity" toml:"memory_capacity"`
}

// parseMessageLogConfig checks [message_log] and returns the settings of the recorder of
// the frames: each number must be at least 1 and flush_interval must be positive. The
// settings of the recorder are checked also when it is disabled.
func parseMessageLogConfig(cfg *MessageLogConfig) (msglog.RecorderConfig, error) {
	for _, v := range []struct {
		key   string
		value int
	}{
		{"max_payload_bytes", cfg.MaxPayloadBytes},
		{"buffer_size", cfg.BufferSize},
		{"batch_size", cfg.BatchSize},
		{"retention_days", cfg.RetentionDays},
		{"precreate_days", cfg.PrecreateDays},
		{"memory_capacity", cfg.MemoryCapacity},
	} {
		if v.value < 1 {
			return msglog.RecorderConfig{}, fmt.Errorf("message_log %s must be at least 1: %d", v.key, v.value)
		}
	}
	flushInterval, err := parsePositiveDuration("message_log flush_interval", cfg.FlushInterval, false)
	if err != nil {
		return msglog.RecorderConfig{}, err
	}
	return msglog.RecorderConfig{
		Enabled:         cfg.Enabled,
		MaxPayloadBytes: cfg.MaxPayloadBytes,
		BufferSize:      cfg.BufferSize,
		BatchSize:       cfg.BatchSize,
		FlushInterval:   flushInterval,
	}, nil
}

// getMessageLogRecorder creates what records the OCPP frames in the message log, under
// the org that owns the charge station of a frame when it is seen: the org that the API
// reads the log of the station under (the scoper), kept for a few minutes for each
// station. It is nil when the recording is disabled, and with Firestore storage, which
// has no message log.
func getMessageLogRecorder(settings msglog.RecorderConfig, storageType string, engine store.Engine, scoper *tenancy.Scoper) *msglog.Recorder {
	if !settings.Enabled {
		slog.Info("the message log is disabled: the OCPP frames are not recorded")
		return nil
	}
	if storageType == "firestore" {
		slog.Warn("the OCPP frames are not recorded: the firestore storage does not implement the message log")
		return nil
	}
	orgs := msglog.NewCachingOrgResolver(msglog.StationOrgResolver{Stations: scoper}, clock.RealClock{},
		msglog.DefaultOrgCacheTTL, msglog.DefaultOrgCacheSize)
	return msglog.NewRecorder(settings, engine, orgs, clock.RealClock{})
}

// frameObservers returns what sees every OCPP frame that the manager receives or sends:
// the recorder of the message log, when there is one.
func frameObservers(recorder *msglog.Recorder) []tap.Observer {
	var observers []tap.Observer
	if recorder != nil {
		observers = append(observers, recorder)
	}
	return observers
}

// getMessageLogMaintenance creates what keeps the message log: the partitions ahead and
// the retention. It is nil with Firestore storage, which has no message log.
func getMessageLogMaintenance(cfg *MessageLogConfig, storageType string, engine store.Engine) *msglog.Maintenance {
	if storageType == "firestore" {
		return nil
	}
	return &msglog.Maintenance{
		Store:         engine,
		Clock:         clock.RealClock{},
		RetentionDays: cfg.RetentionDays,
		PrecreateDays: cfg.PrecreateDays,
	}
}

// startMessageLog runs the maintenance of the message log once at startup with
// PostgreSQL storage, so that the partitions exist before the first message arrives. An
// error stops the startup. The in-memory storage needs no partitions.
func startMessageLog(ctx context.Context, storageType string, maintenance *msglog.Maintenance) error {
	if storageType != "postgres" || maintenance == nil {
		return nil
	}
	if err := maintenance.Run(ctx); err != nil {
		return fmt.Errorf("prepare the message log: %w", err)
	}
	return nil
}
