package proxy

import (
	"net/http"
	"net/netip"
	"sync"
	"time"

	"golang.org/x/time/rate"
)

const maxClientsPerDomain = 10000

// Each route group owns its buckets, including across unchanged discovery polls.
type ipBuckets struct {
	mu        sync.Mutex
	clients   map[netip.Addr]*rate.Limiter
	nextSweep time.Time
}

func (b *ipBuckets) allow(ip netip.Addr, perSecond, burst int, now time.Time) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.clients == nil {
		b.clients = make(map[netip.Addr]*rate.Limiter)
	}
	if !now.Before(b.nextSweep) {
		// A fully replenished bucket is equivalent to a new one.
		for addr, bucket := range b.clients {
			if bucket.TokensAt(now) >= float64(burst) {
				delete(b.clients, addr)
			}
		}
		b.nextSweep = now.Add(time.Minute)
	}
	bucket := b.clients[ip]
	if bucket == nil {
		if len(b.clients) >= maxClientsPerDomain {
			return false
		}
		bucket = rate.NewLimiter(rate.Limit(perSecond), burst)
		b.clients[ip] = bucket
	}
	return bucket.AllowN(now, 1)
}

func (g *RouteGroup) allowRequest(w http.ResponseWriter, r *http.Request) bool {
	if g.RatePerSecond == 0 {
		return true
	}
	peer, err := netip.ParseAddrPort(r.RemoteAddr)
	if err != nil {
		http.Error(w, "invalid client address", http.StatusBadRequest)
		return false
	}
	if !g.traffic.allow(peer.Addr().Unmap(), g.RatePerSecond, g.RateBurst, time.Now()) {
		w.Header().Set("Retry-After", "1")
		http.Error(w, "too many requests", http.StatusTooManyRequests)
		return false
	}
	return true
}
