// SPDX-License-Identifier: Apache-2.0

package config

import (
	"fmt"
	"time"

	"golang.org/x/exp/slog"
	"k8s.io/utils/clock"

	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/usage"
)

// UsageConfig configures the usage facts that the control plane answers, which are
// counted from the presence ledger.
type UsageConfig struct {
	// CompletenessLag is how long after the end of a UTC day the facts of the day are
	// answered as complete.
	CompletenessLag string `mapstructure:"completeness_lag" toml:"completeness_lag"`
}

// parseUsageConfig checks [usage] and returns the completeness lag: a duration that is
// longer than the time in which the presence ledger can still write a row of a day that
// has ended (usage.CheckCompletenessLag).
func parseUsageConfig(cfg *UsageConfig) (time.Duration, error) {
	lag, err := parsePositiveDuration("usage completeness_lag", cfg.CompletenessLag, false)
	if err != nil {
		return 0, err
	}
	if err := usage.CheckCompletenessLag(lag); err != nil {
		return 0, fmt.Errorf("usage completeness_lag %w", err)
	}
	return lag, nil
}

// getUsageService creates what answers the usage facts of the orgs from the presence
// ledger. It reads the ledger in a transaction of the storage, which is where the ledger
// is written when the storage has read replicas, and answers the days that the ledger
// keeps (the retention of [presence]). It is nil with Firestore storage, which has no
// presence ledger.
func getUsageService(completenessLag time.Duration, presenceCfg *PresenceConfig, storageType string, engine store.Engine) *usage.Service {
	if storageType == "firestore" {
		slog.Warn("the usage facts are not answered: the firestore storage does not implement the presence ledger")
		return nil
	}
	return &usage.Service{
		Presence:        engine,
		Tx:              engine,
		Clock:           clock.RealClock{},
		CompletenessLag: completenessLag,
		RetentionDays:   presenceCfg.RetentionDays,
	}
}
