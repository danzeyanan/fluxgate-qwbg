package netx

import (
	"context"
	"crypto/tls"
	"fmt"
	"net"
	"net/http"
	"time"
)

// TransportBundle groups the tuned upstream HTTP client with its DNS cache and connection pool tracker.
type TransportBundle struct {
	Client    *http.Client
	Transport *http.Transport
	DNSCache  *DNSCache
	Tracker   *TraceTracker
}

// NewTransportBundle builds an upstream HTTP/2 + HTTP/1.1 transport tuned for long-lived LLM SSE streams:
//   - Explicit L4 TCP Keepalive probes (Idle=30s, Interval=10s, Count=3) to reap half-open NAT sockets;
//   - IdleConnTimeout=55s (below standard 60s upstream keepalive_timeout) to prevent Keep-Alive ECONNRESET races;
//   - TLS ClientSessionCache for session resumption;
//   - User-space TTL DNS cache with singleflight coalescing and multi-IP failover.
func NewTransportBundle(dnsTTL time.Duration) *TransportBundle {
	dnsCache := NewDNSCache(dnsTTL, net.DefaultResolver)
	tracker := &TraceTracker{}

	baseDialer := &net.Dialer{
		Timeout: 10 * time.Second,
		KeepAliveConfig: net.KeepAliveConfig{
			Enable:   true,
			Idle:     30 * time.Second,
			Interval: 10 * time.Second,
			Count:    3,
		},
	}

	dialCtx := func(ctx context.Context, network, addr string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(addr)
		if err != nil {
			return baseDialer.DialContext(ctx, network, addr)
		}
		t0 := time.Now()
		ips, cached, err := dnsCache.LookupIPAddr(ctx, host)
		markTraceDNS(ctx, time.Since(t0), cached)
		if err != nil || len(ips) == 0 {
			return nil, fmt.Errorf("DNS 解析失败 (%s): %w", host, err)
		}

		offset := dnsCache.PickOffset(len(ips))
		var lastErr error
		for i := range len(ips) {
			ip := ips[(offset+i)%len(ips)]
			target := net.JoinHostPort(ip.String(), port)
			conn, err := baseDialer.DialContext(ctx, network, target)
			if err == nil {
				return conn, nil
			}
			lastErr = err
		}
		return nil, lastErr
	}

	tr := &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		DialContext:           dialCtx,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          64,
		MaxIdleConnsPerHost:   32,
		MaxConnsPerHost:       0,
		IdleConnTimeout:       55 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
		WriteBufferSize:       32 * 1024,
		ReadBufferSize:        32 * 1024,
		TLSClientConfig: &tls.Config{
			MinVersion:         tls.VersionTLS12,
			ClientSessionCache: tls.NewLRUClientSessionCache(64),
		},
	}

	client := &http.Client{
		Transport: tr,
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}

	return &TransportBundle{
		Client:    client,
		Transport: tr,
		DNSCache:  dnsCache,
		Tracker:   tracker,
	}
}
