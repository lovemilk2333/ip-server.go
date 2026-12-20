package ipserver

import (
	"container/list"
	"net/netip"
	"sync"
	"time"

	"git.lovemilk.top/lovemilk/ip-server/ipserver/upstream"
)

const DefaultCacheTTL = 10 * time.Minute
const DefaultCacheSize = 10000

// ResultCache stores successful upstream results by normalized IP address.
// Values are copied on both insertion and lookup so request-specific rules
// cannot mutate shared cache entries.
type ResultCache struct {
	mu       sync.Mutex
	ttl      time.Duration
	capacity int
	now      func() time.Time
	entries  map[netip.Addr]*list.Element
	lru      *list.List
}

type cacheEntry struct {
	addr      netip.Addr
	info      upstream.IPInfo
	expiresAt time.Time
}

// CacheOptions controls expiration and the maximum number of cached results.
// Nonpositive values select the documented defaults. Now is intended for
// deterministic tests; nil uses time.Now.
type CacheOptions struct {
	TTL      time.Duration
	MaxSize  int
	Now      func() time.Time
}

func NewResultCache(options CacheOptions) *ResultCache {
	ttl := options.TTL
	if ttl <= 0 {
		ttl = DefaultCacheTTL
	}
	capacity := options.MaxSize
	if capacity <= 0 {
		capacity = DefaultCacheSize
	}
	now := options.Now
	if now == nil {
		now = time.Now
	}
	return &ResultCache{ttl: ttl, capacity: capacity, now: now, entries: make(map[netip.Addr]*list.Element), lru: list.New()}
}

// Get returns a defensive copy and whether a live entry was found. A hit
// updates its LRU position.
func (c *ResultCache) Get(addr netip.Addr) (upstream.IPInfo, bool) {
	if c == nil || !addr.IsValid() {
		return upstream.IPInfo{}, false
	}
	addr = addr.Unmap()
	c.mu.Lock()
	defer c.mu.Unlock()
	element := c.entries[addr]
	if element == nil {
		return upstream.IPInfo{}, false
	}
	entry := element.Value.(*cacheEntry)
	if !c.now().Before(entry.expiresAt) {
		c.remove(element)
		return upstream.IPInfo{}, false
	}
	c.lru.MoveToFront(element)
	return cloneIPInfo(entry.info), true
}

// Set inserts a successful result. addr is authoritative and replaces any IP
// field supplied by a fetch implementation.
func (c *ResultCache) Set(addr netip.Addr, info upstream.IPInfo) {
	if c == nil || !addr.IsValid() {
		return
	}
	addr = addr.Unmap()
	info = cloneIPInfo(info)
	requested := addr
	info.IP = &requested
	c.mu.Lock()
	defer c.mu.Unlock()
	if old := c.entries[addr]; old != nil {
		c.remove(old)
	}
	element := c.lru.PushFront(&cacheEntry{addr: addr, info: info, expiresAt: c.now().Add(c.ttl)})
	c.entries[addr] = element
	for c.lru.Len() > c.capacity {
		c.remove(c.lru.Back())
	}
}

// Len returns the current number of live cache entries, removing expired rows.
func (c *ResultCache) Len() int {
	if c == nil {
		return 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.now()
	for element := c.lru.Back(); element != nil; {
		previous := element.Prev()
		if !now.Before(element.Value.(*cacheEntry).expiresAt) {
			c.remove(element)
		}
		element = previous
	}
	return c.lru.Len()
}

func (c *ResultCache) remove(element *list.Element) {
	if element == nil {
		return
	}
	entry := element.Value.(*cacheEntry)
	delete(c.entries, entry.addr)
	c.lru.Remove(element)
}

func cloneIPInfo(info upstream.IPInfo) upstream.IPInfo {
	if info.IP != nil {
		addr := *info.IP
		info.IP = &addr
	}
	return info
}
