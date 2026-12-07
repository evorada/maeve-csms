// SPDX-License-Identifier: Apache-2.0

package firestore

import (
	"context"
	"fmt"
	"time"

	"github.com/thoughtworks/maeve-csms/manager/store"
)

// The Firestore backend has no session rules.

func (s *Store) CreateSessionRule(context.Context, *store.SessionRule) error {
	return fmt.Errorf("CreateSessionRule: %w", store.ErrNotImplemented)
}

func (s *Store) UpdateSessionRule(context.Context, *store.SessionRule) error {
	return fmt.Errorf("UpdateSessionRule: %w", store.ErrNotImplemented)
}

func (s *Store) LookupSessionRule(context.Context, string) (*store.SessionRule, error) {
	return nil, fmt.Errorf("LookupSessionRule: %w", store.ErrNotImplemented)
}

func (s *Store) ListSessionRules(context.Context, []string, store.SessionRuleFilter) ([]*store.SessionRule, string, error) {
	return nil, "", fmt.Errorf("ListSessionRules: %w", store.ErrNotImplemented)
}

func (s *Store) DeleteSessionRule(context.Context, string) error {
	return fmt.Errorf("DeleteSessionRule: %w", store.ErrNotImplemented)
}

func (s *Store) ApplicableSessionRules(context.Context, string, store.SessionRuleKind, store.SessionRuleRefs) ([]*store.SessionRule, error) {
	return nil, fmt.Errorf("ApplicableSessionRules: %w", store.ErrNotImplemented)
}

func (s *Store) TokenEnergyUsage(context.Context, string, string, time.Time, time.Time) (*store.EnergyUsage, error) {
	return nil, fmt.Errorf("TokenEnergyUsage: %w", store.ErrNotImplemented)
}

func (s *Store) TokenGroupEnergyUsage(context.Context, string, string, time.Time, time.Time) (*store.EnergyUsage, error) {
	return nil, fmt.Errorf("TokenGroupEnergyUsage: %w", store.ErrNotImplemented)
}

func (s *Store) RecordSessionRuleEvent(context.Context, *store.SessionRuleEvent, *store.OutboxEvent) (bool, error) {
	return false, fmt.Errorf("RecordSessionRuleEvent: %w", store.ErrNotImplemented)
}

func (s *Store) SetSessionRuleEventCommand(context.Context, string, string) error {
	return fmt.Errorf("SetSessionRuleEventCommand: %w", store.ErrNotImplemented)
}

func (s *Store) ListSessionRuleEvents(context.Context, []string, store.SessionRuleEventFilter) ([]*store.SessionRuleEvent, string, error) {
	return nil, "", fmt.Errorf("ListSessionRuleEvents: %w", store.ErrNotImplemented)
}

func (s *Store) DeleteSessionRuleEventsBefore(context.Context, time.Time, int) (int, error) {
	return 0, fmt.Errorf("DeleteSessionRuleEventsBefore: %w", store.ErrNotImplemented)
}
