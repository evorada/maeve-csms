// SPDX-License-Identifier: Apache-2.0

package config

import (
	"context"
	"fmt"

	"k8s.io/utils/clock"

	"github.com/thoughtworks/maeve-csms/manager/msglog"
	"github.com/thoughtworks/maeve-csms/manager/store"
)

// MessageLogConfig configures the log of the OCPP messages.
type MessageLogConfig struct {
	// RetentionDays is how many days of the log are kept besides today: the job drops the
	// partitions of the days before.
	RetentionDays int `mapstructure:"retention_days" toml:"retention_days"`
	// PrecreateDays is how many days after today get their partition ahead of time.
	PrecreateDays int `mapstructure:"precreate_days" toml:"precreate_days"`
	// MemoryCapacity is how many messages the in-memory storage keeps (the newest).
	MemoryCapacity int `mapstructure:"memory_capacity" toml:"memory_capacity"`
}

// checkMessageLogConfig checks [message_log]: each value must be at least 1.
func checkMessageLogConfig(cfg *MessageLogConfig) error {
	for _, v := range []struct {
		key   string
		value int
	}{
		{"retention_days", cfg.RetentionDays},
		{"precreate_days", cfg.PrecreateDays},
		{"memory_capacity", cfg.MemoryCapacity},
	} {
		if v.value < 1 {
			return fmt.Errorf("message_log %s must be at least 1: %d", v.key, v.value)
		}
	}
	return nil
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
