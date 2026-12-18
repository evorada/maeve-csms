// SPDX-License-Identifier: Apache-2.0

package msglog

import (
	"container/list"
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"k8s.io/utils/clock"

	"github.com/thoughtworks/maeve-csms/manager/tenancy"
)

const (
	// DefaultOrgCacheTTL is how long the org of a charge station is kept by a
	// CachingOrgResolver.
	DefaultOrgCacheTTL = 5 * time.Minute
	// DefaultOrgCacheSize is how many charge stations a CachingOrgResolver keeps.
	DefaultOrgCacheSize = 50_000
	// unknownOrgCacheTTL is the longest time that "no org owns this station key" is kept:
	// the tenant of the key may be created at any moment.
	unknownOrgCacheTTL = 30 * time.Second
)

// ErrUnknownOrg is returned for a station key that no org owns.
var ErrUnknownOrg = errors.New("no org owns the charge station")

// OrgResolver maps a station key to the org that owns the charge station now.
type OrgResolver interface {
	// OrgIdForStationKey returns the org of the station key, ErrUnknownOrg when no org
	// owns it, and any other error when the org could not be looked up.
	OrgIdForStationKey(ctx context.Context, stationKey string) (string, error)
}

// StationOrgLookup gives the org that owns a station key (*tenancy.Scoper): the org of
// the charge station when it is registered, and otherwise the org that it would belong
// to, "" when there is none.
type StationOrgLookup interface {
	StationOrg(ctx context.Context, stationKey string) (orgId string, exists bool, err error)
}

// StationOrgResolver is the OrgResolver over the lookup that also scopes the API, so that
// a frame is stored under the org whose callers can read it.
//
// A charge station that is registered belongs to the org of its record. A station that is
// not registered yet (it connects for the first time, or waits to be approved) belongs to
// the default org in single mode and, in multi mode, to the tenant that has the org key
// that its station key starts with; without such a tenant no org owns it.
type StationOrgResolver struct {
	Stations StationOrgLookup
}

func (r StationOrgResolver) OrgIdForStationKey(ctx context.Context, stationKey string) (string, error) {
	orgId, _, err := r.Stations.StationOrg(ctx, stationKey)
	if errors.Is(err, tenancy.ErrTenantPurged) {
		// nothing is written for a tenant that is being purged: as for a station of no org
		return "", fmt.Errorf("%w: %w", ErrUnknownOrg, err)
	}
	if err != nil {
		return "", err
	}
	if orgId == "" {
		return "", ErrUnknownOrg
	}
	return orgId, nil
}

// CachingOrgResolver keeps the answers of another OrgResolver: the org of a station key
// for its TTL, ErrUnknownOrg for at most 30 seconds, another error not at all. It keeps
// the station keys that were asked for last, up to its size. It is safe for concurrent
// use.
//
// A charge station that moves to another org is seen with its former org until its entry
// expires.
type CachingOrgResolver struct {
	inner OrgResolver
	clock clock.PassiveClock
	ttl   time.Duration
	size  int

	mu      sync.Mutex
	entries map[string]*list.Element
	// order holds the entries, the one that was asked for last first
	order *list.List
}

type cachedOrg struct {
	stationKey string
	orgId      string // "" for a station key that no org owns
	expires    time.Time
}

// NewCachingOrgResolver returns a CachingOrgResolver over inner. A ttl or a size that is
// not positive is DefaultOrgCacheTTL or DefaultOrgCacheSize.
func NewCachingOrgResolver(inner OrgResolver, clk clock.PassiveClock, ttl time.Duration, size int) *CachingOrgResolver {
	if ttl <= 0 {
		ttl = DefaultOrgCacheTTL
	}
	if size <= 0 {
		size = DefaultOrgCacheSize
	}
	return &CachingOrgResolver{
		inner:   inner,
		clock:   clk,
		ttl:     ttl,
		size:    size,
		entries: make(map[string]*list.Element),
		order:   list.New(),
	}
}

func (r *CachingOrgResolver) OrgIdForStationKey(ctx context.Context, stationKey string) (string, error) {
	if orgId, found := r.cached(stationKey); found {
		if orgId == "" {
			return "", ErrUnknownOrg
		}
		return orgId, nil
	}

	orgId, err := r.inner.OrgIdForStationKey(ctx, stationKey)
	switch {
	case err == nil:
		r.keep(stationKey, orgId, r.ttl)
	case errors.Is(err, ErrUnknownOrg):
		r.keep(stationKey, "", min(r.ttl, unknownOrgCacheTTL))
	}
	return orgId, err
}

// cached returns the org that is kept for the station key, and whether one is.
func (r *CachingOrgResolver) cached(stationKey string) (string, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	element, ok := r.entries[stationKey]
	if !ok {
		return "", false
	}
	entry := element.Value.(*cachedOrg)
	if !r.clock.Now().Before(entry.expires) {
		r.order.Remove(element)
		delete(r.entries, stationKey)
		return "", false
	}
	r.order.MoveToFront(element)
	return entry.orgId, true
}

// keep stores the org of the station key for ttl, and drops the station keys that were
// asked for longest ago when there are more than the size.
func (r *CachingOrgResolver) keep(stationKey, orgId string, ttl time.Duration) {
	r.mu.Lock()
	defer r.mu.Unlock()
	entry := &cachedOrg{stationKey: stationKey, orgId: orgId, expires: r.clock.Now().Add(ttl)}
	if element, ok := r.entries[stationKey]; ok {
		element.Value = entry
		r.order.MoveToFront(element)
		return
	}
	r.entries[stationKey] = r.order.PushFront(entry)
	for r.order.Len() > r.size {
		oldest := r.order.Back()
		r.order.Remove(oldest)
		delete(r.entries, oldest.Value.(*cachedOrg).stationKey)
	}
}
