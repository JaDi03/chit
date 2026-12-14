package provider

import (
	"sync"
	"time"
)

// maxTrackedIPs bounds the per-IP table; past it, new IPs are refused until
// the next minute.
const maxTrackedIPs = 10000

// limiter caps channel reads from the RPC per client IP and in total, in
// one-minute windows.
type limiter struct {
	mu     sync.Mutex
	perIP  int
	total  int
	window int64
	byIP   map[string]int
	count  int
}

func newLimiter(perIP, total int) *limiter {
	return &limiter{perIP: perIP, total: total, byIP: map[string]int{}}
}

func (l *limiter) allow(ip string, now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if w := now.Unix() / 60; w != l.window {
		l.window, l.count = w, 0
		clear(l.byIP)
	}
	n, seen := l.byIP[ip]
	if l.count >= l.total || n >= l.perIP || (!seen && len(l.byIP) >= maxTrackedIPs) {
		return false
	}
	l.byIP[ip] = n + 1
	l.count++
	return true
}
