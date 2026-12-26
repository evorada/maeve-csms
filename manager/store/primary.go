// SPDX-License-Identifier: Apache-2.0

package store

import "context"

type primaryReadsKey struct{}

// WithPrimaryReads returns a ctx with which a store reads from its primary, never from a
// read replica. It is for work that follows a write of another component (an event, a
// queued item): a replica that lags does not have that write yet, and "not found" would
// be taken for "nothing to do".
func WithPrimaryReads(ctx context.Context) context.Context {
	return context.WithValue(ctx, primaryReadsKey{}, true)
}

// PrimaryReads reports whether ctx is one of WithPrimaryReads.
func PrimaryReads(ctx context.Context) bool {
	return ctx.Value(primaryReadsKey{}) != nil
}
