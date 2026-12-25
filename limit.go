package main

import (
	"net"
	"net/http"
	"net/netip"
	"sync"
	"time"
)

// Limiter обмежує кількість спроб з однієї адреси за проміжок часу.
type Limiter struct {
	mu     sync.Mutex
	max    int
	period time.Duration
	start  time.Time
	counts map[string]int
}

func newLimiter(max int, period time.Duration) *Limiter {
	return &Limiter{max: max, period: period}
}

// Allow рахує спробу. false — ліміт вичерпано.
func (l *Limiter) Allow(key string, now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	// Усі лічильники скидаються разом, тож пам'ять не росте.
	if l.counts == nil || now.Sub(l.start) >= l.period {
		l.start, l.counts = now, map[string]int{}
	}
	if l.counts[key] >= l.max {
		return false
	}
	l.counts[key]++
	return true
}

// clientAddress — адреса, з якої прийшов запит. Для IPv6 це мережа /64: її
// зазвичай має одна людина.
func clientAddress(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	addr, err := netip.ParseAddr(host)
	if err != nil {
		return host
	}
	addr = addr.Unmap()
	if addr.Is6() {
		if prefix, err := addr.WithZone("").Prefix(64); err == nil {
			return prefix.String()
		}
	}
	return addr.String()
}
