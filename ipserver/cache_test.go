package ipserver

import (
	"net/netip"
	"testing"
	"time"

	"git.lovemilk.top/lovemilk/ip-server/ipserver/upstream"
)

func TestResultCacheExpirationAndIPv4MappedNormalization(t *testing.T) {
	now := time.Date(2026, time.January, 2, 3, 4, 5, 0, time.UTC)
	cache := NewResultCache(CacheOptions{TTL: time.Minute, MaxSize: 2, Now: func() time.Time { return now }})
	mapped := netip.MustParseAddr("::ffff:192.0.2.10")
	cache.Set(mapped, upstream.IPInfo{ISOCode: "US"})

	if got := cache.Len(); got != 1 {
		t.Fatalf("Len() = %d, want 1", got)
	}
	info, ok := cache.Get(netip.MustParseAddr("192.0.2.10"))
	if !ok {
		t.Fatal("Get() missed normalized IPv4-mapped address")
	}
	if info.IP == nil || *info.IP != netip.MustParseAddr("192.0.2.10") {
		t.Fatalf("cached IP = %v, want normalized address", info.IP)
	}

	now = now.Add(time.Minute)
	if _, ok := cache.Get(mapped); ok {
		t.Fatal("Get() returned an expired entry")
	}
	if got := cache.Len(); got != 0 {
		t.Fatalf("Len() after expiration = %d, want 0", got)
	}
}

func TestResultCacheEvictsLeastRecentlyUsed(t *testing.T) {
	cache := NewResultCache(CacheOptions{MaxSize: 2})
	first := netip.MustParseAddr("192.0.2.1")
	second := netip.MustParseAddr("192.0.2.2")
	third := netip.MustParseAddr("192.0.2.3")
	cache.Set(first, upstream.IPInfo{City: "first"})
	cache.Set(second, upstream.IPInfo{City: "second"})
	if _, ok := cache.Get(first); !ok {
		t.Fatal("Get(first) missed before eviction")
	}
	cache.Set(third, upstream.IPInfo{City: "third"})
	if _, ok := cache.Get(first); !ok {
		t.Fatal("recently used entry was evicted")
	}
	if _, ok := cache.Get(second); ok {
		t.Fatal("least recently used entry was not evicted")
	}
	if got := cache.Len(); got != 2 {
		t.Fatalf("Len() = %d, want capacity 2", got)
	}
}

func TestResultCacheReturnsIndependentValues(t *testing.T) {
	cache := NewResultCache(CacheOptions{})
	addr := netip.MustParseAddr("198.51.100.4")
	originalIP := netip.MustParseAddr("203.0.113.9")
	cache.Set(addr, upstream.IPInfo{IP: &originalIP, ISOCode: "CA"})

	first, ok := cache.Get(addr)
	if !ok {
		t.Fatal("Get() missed inserted value")
	}
	*first.IP = netip.MustParseAddr("203.0.113.10")
	first.ISOCode = "XX"
	second, ok := cache.Get(addr)
	if !ok {
		t.Fatal("second Get() missed inserted value")
	}
	if *second.IP != addr || second.ISOCode != "CA" {
		t.Fatalf("cache value was mutated through returned copy: %+v", second)
	}
}
