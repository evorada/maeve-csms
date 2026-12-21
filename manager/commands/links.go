// SPDX-License-Identifier: Apache-2.0

package commands

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/thoughtworks/maeve-csms/manager/store"
)

// RemoteStartOf returns the remote start of the charge station that began the
// transaction, which is named by the id that it is stored with: the command that the
// Tracker linked to the transaction when it started. It returns nil when no command
// began the transaction, and when the command has been purged since.
func RemoteStartOf(ctx context.Context, s store.CommandStore, stationKey, transactionId string) (*store.Command, error) {
	if transactionId == "" {
		// a progress without a transaction id names none
		return nil, nil
	}
	progress, err := json.Marshal(Progress{State: ProgressTransactionStarted, TransactionId: transactionId})
	if err != nil {
		return nil, fmt.Errorf("the remote start of transaction %s/%s: %w", stationKey, transactionId, err)
	}
	started, _, err := s.ListCommands(ctx, store.CommandFilter{
		StationKey:       stationKey,
		Actions:          []string{actionRemoteStart, actionRequestStart},
		ProgressContains: progress,
		Limit:            1,
	})
	if err != nil {
		return nil, fmt.Errorf("the remote start of transaction %s/%s: %w", stationKey, transactionId, err)
	}
	if len(started) == 0 {
		return nil, nil
	}
	return started[0], nil
}
