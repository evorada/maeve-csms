// SPDX-License-Identifier: Apache-2.0

package firestore

import (
	"context"
	"fmt"
	"time"

	"github.com/thoughtworks/maeve-csms/manager/store"
)

// The Firestore backend has no CDRs, and no list of the transactions of every charge
// station.

func (s *Store) CreateCdr(context.Context, *store.Cdr) error {
	return fmt.Errorf("CreateCdr: %w", store.ErrNotImplemented)
}

func (s *Store) LookupCdr(context.Context, string) (*store.Cdr, error) {
	return nil, fmt.Errorf("LookupCdr: %w", store.ErrNotImplemented)
}

func (s *Store) LookupCdrByOcpiId(context.Context, string) (*store.Cdr, error) {
	return nil, fmt.Errorf("LookupCdrByOcpiId: %w", store.ErrNotImplemented)
}

func (s *Store) ListCdrs(context.Context, store.CdrFilter) ([]*store.Cdr, string, error) {
	return nil, "", fmt.Errorf("ListCdrs: %w", store.ErrNotImplemented)
}

func (s *Store) ListCdrsForTransaction(context.Context, string, string) ([]*store.Cdr, error) {
	return nil, fmt.Errorf("ListCdrsForTransaction: %w", store.ErrNotImplemented)
}

func (s *Store) CreateCdrCorrection(context.Context, *store.Cdr, *store.Cdr) error {
	return fmt.Errorf("CreateCdrCorrection: %w", store.ErrNotImplemented)
}

func (s *Store) ListEndedTransactionsWithoutCdr(context.Context, time.Time, int, int) ([]*store.Transaction, error) {
	return nil, fmt.Errorf("ListEndedTransactionsWithoutCdr: %w", store.ErrNotImplemented)
}

func (s *Store) SummarizeCdrs(context.Context, store.CdrFilter) ([]store.CdrSummaryRow, error) {
	return nil, fmt.Errorf("SummarizeCdrs: %w", store.ErrNotImplemented)
}

func (s *Store) QueryTransactions(context.Context, store.TransactionQuery) ([]*store.TransactionRecord, string, error) {
	return nil, "", fmt.Errorf("QueryTransactions: %w", store.ErrNotImplemented)
}
