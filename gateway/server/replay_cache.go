// SPDX-License-Identifier: Apache-2.0

package server

import (
	"container/heap"
	"sync"
	"time"
)

// replayCache remembers the ids of the accepted station assertions until they expire, so
// that none is accepted twice. It holds at most limit ids: when it is full, a new id is
// refused (ErrAssertionReplayCacheFull) rather than an unexpired one forgotten, which
// would let that one be replayed.
type replayCache struct {
	mu    sync.Mutex
	limit int
	// until is when each id may be forgotten
	until map[string]time.Time
	// queue orders the ids by the time when they may be forgotten
	queue replayQueue
}

func newReplayCache(limit int) *replayCache {
	return &replayCache{limit: limit, until: make(map[string]time.Time)}
}

// add remembers id until the time until, at the time now. It returns ErrAssertionReplayed
// when the id is remembered already, and ErrAssertionReplayCacheFull when the cache holds
// limit ids that have not expired.
func (c *replayCache) add(id string, until, now time.Time) error {
	c.mu.Lock()
	defer c.mu.Unlock()

	// forget what has expired: an assertion that expired is refused by its time claims
	for len(c.queue) > 0 && !now.Before(c.queue[0].until) {
		entry := heap.Pop(&c.queue).(replayEntry)
		delete(c.until, entry.id)
	}

	if _, seen := c.until[id]; seen {
		return ErrAssertionReplayed
	}
	if len(c.until) >= c.limit {
		return ErrAssertionReplayCacheFull
	}
	c.until[id] = until
	heap.Push(&c.queue, replayEntry{id: id, until: until})
	return nil
}

type replayEntry struct {
	id    string
	until time.Time
}

// replayQueue is a min-heap of the entries by until.
type replayQueue []replayEntry

func (q replayQueue) Len() int           { return len(q) }
func (q replayQueue) Less(i, j int) bool { return q[i].until.Before(q[j].until) }
func (q replayQueue) Swap(i, j int)      { q[i], q[j] = q[j], q[i] }

func (q *replayQueue) Push(x any) {
	*q = append(*q, x.(replayEntry))
}

func (q *replayQueue) Pop() any {
	old := *q
	n := len(old)
	entry := old[n-1]
	old[n-1] = replayEntry{}
	*q = old[:n-1]
	return entry
}
