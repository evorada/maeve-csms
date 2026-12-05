// SPDX-License-Identifier: Apache-2.0

package registry

import (
	"context"
	"crypto/x509"
	"sync"
	"time"
)

const (
	// maxCacheEntries is the most charge station lookups that are kept.
	maxCacheEntries = 100_000

	// maxCacheKeyLength is the longest host and client id (together, in bytes) that are
	// kept: a host name has at most 253 characters and a station id 48. Both come from
	// the request of whoever connects, so without a limit the size of the cache would be
	// up to the sender.
	maxCacheKeyLength = 253 + 48
)

// CachingRegistry keeps the charge station lookups of another registry for a short time:
// a charge station that was found for TTL, a host or station that is not known for
// NegativeTTL. A lookup that failed is never kept, and a kept answer is never used after
// its time is over, also not when the inner registry fails.
//
// The answers are kept by normalized host and client id, so an answer for one host is
// never used for another host. A TTL that is not positive turns that kind of caching off.
//
// The trust of an org is kept for TrustTTL by its org id, in the same way: also the answer
// that the manager keeps no trust per org, never a lookup that failed, and never beyond
// its time. A change of the trust anchors or of the revoked certificates of an org is
// therefore seen by new connections within TrustTTL.
//
// A CachingRegistry must not be copied after first use.
type CachingRegistry struct {
	Inner       DeviceRegistry
	TTL         time.Duration
	NegativeTTL time.Duration
	// TrustTTL is how long the trust of an org is kept.
	TrustTTL time.Duration
	// Clock returns the current time; nil is time.Now.
	Clock func() time.Time

	mu        sync.Mutex
	entries   map[cacheKey]cacheEntry
	nextSweep time.Time
	// maxEntries is the most entries that are kept; 0 is maxCacheEntries.
	maxEntries int

	// trust holds the trust of the orgs by org id. The org ids come from the manager, so
	// there are at most as many entries as orgs whose charge stations connected within
	// TrustTTL.
	trust          map[string]trustEntry
	nextTrustSweep time.Time
}

type cacheKey struct {
	host     string
	clientId string
}

type cacheEntry struct {
	cs      *ChargeStation // nil: not known
	expires time.Time
}

type trustEntry struct {
	trust   *TenantTrust // nil: the manager keeps no trust per org
	expires time.Time
}

func (c *CachingRegistry) LookupChargeStation(ctx context.Context, host, clientId string) (*ChargeStation, error) {
	// the inner registry is asked with the host of the key, so that what is kept for a
	// key is always the answer to exactly that key
	key := cacheKey{host: NormalizeHost(host), clientId: clientId}
	cacheable := len(key.host)+len(key.clientId) <= maxCacheKeyLength

	now := c.now()
	if cacheable {
		if cs, ok := c.get(key, now); ok {
			return cs, nil
		}
	}

	cs, err := c.Inner.LookupChargeStation(ctx, key.host, key.clientId)
	if err != nil {
		return nil, err
	}

	ttl := c.TTL
	if cs == nil {
		ttl = c.NegativeTTL
	}
	if cacheable && ttl > 0 {
		// the answer is not newer than the time at which the lookup started
		c.put(key, cacheEntry{cs: copyOf(cs), expires: now.Add(ttl)})
	}
	return cs, nil
}

func (c *CachingRegistry) LookupCertificate(ctx context.Context, certHash string) (*x509.Certificate, error) {
	return c.Inner.LookupCertificate(ctx, certHash)
}

// LookupTrust returns the trust of the org, from the inner registry when none is kept or
// the time of the kept one is over. The trust that is kept is handed out as it is: a
// TenantTrust cannot be changed, so every connection of the org shares it.
func (c *CachingRegistry) LookupTrust(ctx context.Context, orgId string) (*TenantTrust, error) {
	now := c.now()
	if trust, ok := c.getTrust(orgId, now); ok {
		return trust, nil
	}

	trust, err := c.Inner.LookupTrust(ctx, orgId)
	if err != nil {
		return nil, err
	}

	if c.TrustTTL > 0 {
		// the answer is not newer than the time at which the lookup started
		c.putTrust(orgId, trustEntry{trust: trust, expires: now.Add(c.TrustTTL)})
	}
	return trust, nil
}

// RecordOnboardingConnection is never kept: it passes through to the inner registry.
func (c *CachingRegistry) RecordOnboardingConnection(ctx context.Context, host, clientId, transport, credential string) error {
	return c.Inner.RecordOnboardingConnection(ctx, host, clientId, transport, credential)
}

func (c *CachingRegistry) now() time.Time {
	if c.Clock != nil {
		return c.Clock()
	}
	return time.Now()
}

// get returns the answer that is kept for the key; ok is false when there is none or its
// time is over.
func (c *CachingRegistry) get(key cacheKey, now time.Time) (cs *ChargeStation, ok bool) {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.sweep(now)

	entry, found := c.entries[key]
	if !found {
		return nil, false
	}
	if !now.Before(entry.expires) {
		delete(c.entries, key)
		return nil, false
	}
	return copyOf(entry.cs), true
}

func (c *CachingRegistry) put(key cacheKey, entry cacheEntry) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.entries == nil {
		c.entries = make(map[cacheKey]cacheEntry)
	}
	if _, found := c.entries[key]; !found {
		limit := c.maxEntries
		if limit <= 0 {
			limit = maxCacheEntries
		}
		// full: make room by dropping any entry
		for k := range c.entries {
			if len(c.entries) < limit {
				break
			}
			delete(c.entries, k)
		}
	}
	c.entries[key] = entry
}

// getTrust returns the trust that is kept for the org; ok is false when there is none or
// its time is over. It drops the entries whose time is over, at most once per TrustTTL.
func (c *CachingRegistry) getTrust(orgId string, now time.Time) (trust *TenantTrust, ok bool) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if !now.Before(c.nextTrustSweep) {
		for id, entry := range c.trust {
			if !now.Before(entry.expires) {
				delete(c.trust, id)
			}
		}
		c.nextTrustSweep = now.Add(c.TrustTTL)
	}

	entry, found := c.trust[orgId]
	if !found {
		return nil, false
	}
	if !now.Before(entry.expires) {
		delete(c.trust, orgId)
		return nil, false
	}
	return entry.trust, true
}

func (c *CachingRegistry) putTrust(orgId string, entry trustEntry) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.trust == nil {
		c.trust = make(map[string]trustEntry)
	}
	c.trust[orgId] = entry
}

// sweep drops the entries whose time is over. It goes through all entries, so it does
// that at most once per sweep interval. The caller holds the lock.
func (c *CachingRegistry) sweep(now time.Time) {
	if now.Before(c.nextSweep) {
		return
	}
	for k, entry := range c.entries {
		if !now.Before(entry.expires) {
			delete(c.entries, k)
		}
	}
	c.nextSweep = now.Add(c.sweepInterval())
}

// sweepInterval is the longer of the two TTLs: an entry is dropped at the latest one
// interval after its time is over.
func (c *CachingRegistry) sweepInterval() time.Duration {
	if c.NegativeTTL > c.TTL {
		return c.NegativeTTL
	}
	return c.TTL
}

// copyOf returns a copy, so that a caller cannot change what the cache keeps.
func copyOf(cs *ChargeStation) *ChargeStation {
	if cs == nil {
		return nil
	}
	cp := *cs
	if cs.AcceptedCertOrgNames != nil {
		cp.AcceptedCertOrgNames = append([]string{}, cs.AcceptedCertOrgNames...)
	}
	if cs.Onboarding != nil {
		onboarding := *cs.Onboarding
		cp.Onboarding = &onboarding
	}
	return &cp
}
