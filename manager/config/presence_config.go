// SPDX-License-Identifier: Apache-2.0

package config

import (
	"fmt"
	"time"

	"golang.org/x/exp/slog"
	"k8s.io/utils/clock"

	"github.com/thoughtworks/maeve-csms/manager/msglog"
	"github.com/thoughtworks/maeve-csms/manager/presence"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/transport/tap"
)

// PresenceConfig configures the presence ledger: the days on which each connector was
// registered to its org while its charge station was connected or talked. The usage of
// an org is counted from it.
type PresenceConfig struct {
	// Throttle is how often, at most, an instance writes the sightings of one charge
	// station within a day; the first sighting of a day is always written.
	Throttle string `mapstructure:"throttle" toml:"throttle"`
	// RetentionDays is how many days of the ledger are kept besides today: a job removes
	// the days before.
	RetentionDays int `mapstructure:"retention_days" toml:"retention_days"`
}

// parsePresenceConfig checks [presence] and returns the throttle: it must be a positive
// duration, and the retention at least a day.
func parsePresenceConfig(cfg *PresenceConfig) (time.Duration, error) {
	throttle, err := parsePositiveDuration("presence throttle", cfg.Throttle, false)
	if err != nil {
		return 0, err
	}
	if cfg.RetentionDays < 1 {
		return 0, fmt.Errorf("presence retention_days must be at least 1: %d", cfg.RetentionDays)
	}
	return throttle, nil
}

// getPresenceTracker creates what keeps the presence ledger from the sightings of the
// charge stations: it counts an active station of an org with the connectors that the
// asset model has of it (the inventory of the org), looked up when a sighting is written.
// It is nil with Firestore storage, which has no presence ledger.
func getPresenceTracker(throttle time.Duration, storageType string, engine store.Engine) *presence.Tracker {
	if storageType == "firestore" {
		slog.Warn("the presence of the connectors is not recorded: the firestore storage does not implement the presence ledger")
		return nil
	}
	resolver := &presence.AssetResolver{Registry: engine, Assets: engine, Status: engine}
	return presence.NewTracker(engine, engine, resolver, clock.RealClock{}, presence.TrackerConfig{Throttle: throttle})
}

// getPresenceRollover creates what gives the charge stations that are connected their
// rows of a new day. It is nil when there is no tracker.
func getPresenceRollover(tracker *presence.Tracker, engine store.Engine) *presence.Rollover {
	if tracker == nil {
		return nil
	}
	return &presence.Rollover{Tracker: tracker, Stations: engine, Clock: clock.RealClock{}}
}

// getPresenceRetention creates what removes the days of the presence ledger that are
// older than the retention. It is nil with Firestore storage, which has no presence
// ledger.
func getPresenceRetention(cfg *PresenceConfig, storageType string, engine store.Engine) *presence.Retention {
	if storageType == "firestore" {
		return nil
	}
	return &presence.Retention{
		Store:         engine,
		Clock:         clock.RealClock{},
		RetentionDays: cfg.RetentionDays,
	}
}

// frameObservers returns what sees the OCPP frames, each when there is one: the recorder
// of the message log sees every frame that the manager sends (sent) and receives
// (received); the tracker of the presence ledger sees the frames that it receives, which
// are the signs of the charge stations, whether the message log records or not.
func frameObservers(recorder *msglog.Recorder, tracker *presence.Tracker) (sent, received []tap.Observer) {
	if recorder != nil {
		sent = append(sent, recorder)
		received = append(received, recorder)
	}
	if tracker != nil {
		received = append(received, tracker)
	}
	return sent, received
}
