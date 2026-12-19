// SPDX-License-Identifier: Apache-2.0

package ftp

import (
	"sync"
	"time"
)

// loginWindow is how long a failed login counts against its address.
const loginWindow = time.Minute

// loginLimiter counts the failed logins of each address over the last minute. An address
// with max failures in that minute may not log in until the oldest of them is a minute
// old; a login refused for that counts as a failure too.
type loginLimiter struct {
	max int
	now func() time.Time

	mu sync.Mutex
	// failures holds the times of the failures of each address in the last minute, the
	// oldest first, max at most
	failures map[string][]time.Time
	sweptAt  time.Time
}

// recent returns the failures of the address in the minute before now. Call it with mu
// held.
func (l *loginLimiter) recent(ip string, now time.Time) []time.Time {
	times := l.failures[ip]
	for len(times) > 0 && now.Sub(times[0]) >= loginWindow {
		times = times[1:]
	}
	return times
}

// allowed reports whether the address may try to log in.
func (l *loginLimiter) allowed(ip string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.recent(ip, l.now())) < l.max
}

// failed counts a failed login of the address.
func (l *loginLimiter) failed(ip string) {
	now := l.now()
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.failures == nil {
		l.failures = map[string][]time.Time{}
	}
	times := append(l.recent(ip, now), now)
	if len(times) > l.max {
		times = times[len(times)-l.max:]
	}
	l.failures[ip] = times
	// the addresses that have not failed for a minute are forgotten, once a minute
	if now.Sub(l.sweptAt) >= loginWindow {
		l.sweptAt = now
		for addr := range l.failures {
			if len(l.recent(addr, now)) == 0 {
				delete(l.failures, addr)
			}
		}
	}
}
