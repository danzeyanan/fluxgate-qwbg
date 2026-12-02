package netx

import (
	"context"
	"net"
	"sync"
	"sync/atomic"
	"time"
)

type dnsEntry struct {
	ips       []net.IPAddr
	expiresAt time.Time
}

type dnsInflight struct {
	done chan struct{}
	ips  []net.IPAddr
	err  error
}

type DNSStats struct {
	Hits           uint64 `json:"hits"`
	Misses         uint64 `json:"misses"`
	Deduped        uint64 `json:"deduped"`
	StaleFallbacks uint64 `json:"staleFallbacks"`
	Entries        int    `json:"entries"`
}

// DNSCache provides a user-space TTL DNS cache with singleflight request coalescing
// and stale-on-error fallback to shield upstream connections from transient resolver jitter.
type DNSCache struct {
	resolver *net.Resolver
	ttl      time.Duration

	mu       sync.RWMutex
	entries  map[string]dnsEntry
	inflight map[string]*dnsInflight

	hits    atomic.Uint64
	misses  atomic.Uint64
	deduped atomic.Uint64
	stale   atomic.Uint64
	rrIndex atomic.Uint64
}

func NewDNSCache(ttl time.Duration, resolver *net.Resolver) *DNSCache {
	if ttl <= 0 {
		ttl = 5 * time.Minute
	}
	if resolver == nil {
		resolver = net.DefaultResolver
	}
	return &DNSCache{
		resolver: resolver,
		ttl:      ttl,
		entries:  make(map[string]dnsEntry),
		inflight: make(map[string]*dnsInflight),
	}
}

func (c *DNSCache) LookupIPAddr(ctx context.Context, host string) ([]net.IPAddr, bool, error) {
	if ip := net.ParseIP(host); ip != nil {
		return []net.IPAddr{{IP: ip}}, true, nil
	}

	now := time.Now()
	c.mu.RLock()
	entry, ok := c.entries[host]
	c.mu.RUnlock()
	if ok && now.Before(entry.expiresAt) && len(entry.ips) > 0 {
		c.hits.Add(1)
		return entry.ips, true, nil
	}

	c.mu.Lock()
	// Re-check under write lock
	if entry2, ok2 := c.entries[host]; ok2 && time.Now().Before(entry2.expiresAt) && len(entry2.ips) > 0 {
		c.mu.Unlock()
		c.hits.Add(1)
		return entry2.ips, true, nil
	}
	if call, waiting := c.inflight[host]; waiting {
		c.mu.Unlock()
		c.deduped.Add(1)
		select {
		case <-call.done:
			return call.ips, false, call.err
		case <-ctx.Done():
			return nil, false, ctx.Err()
		}
	}
	call := &dnsInflight{done: make(chan struct{})}
	c.inflight[host] = call
	c.mu.Unlock()

	c.misses.Add(1)
	lookupCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	ips, err := c.resolver.LookupIPAddr(lookupCtx, host)
	cancel()

	c.mu.Lock()
	delete(c.inflight, host)
	if err == nil && len(ips) > 0 {
		c.entries[host] = dnsEntry{
			ips:       ips,
			expiresAt: time.Now().Add(c.ttl),
		}
		call.ips = ips
	} else if ok && len(entry.ips) > 0 {
		// Stale-on-error resilience: serve cached IPs when upstream DNS glitches
		c.stale.Add(1)
		call.ips = entry.ips
		call.err = nil
		ips = entry.ips
		err = nil
	} else {
		call.err = err
	}
	close(call.done)
	c.mu.Unlock()

	return ips, false, err
}

func (c *DNSCache) PickOffset(n int) int {
	if n <= 1 {
		return 0
	}
	return int(c.rrIndex.Add(1) % uint64(n))
}

func (c *DNSCache) Stats() DNSStats {
	c.mu.RLock()
	n := len(c.entries)
	c.mu.RUnlock()
	return DNSStats{
		Hits:           c.hits.Load(),
		Misses:         c.misses.Load(),
		Deduped:        c.deduped.Load(),
		StaleFallbacks: c.stale.Load(),
		Entries:        n,
	}
}
