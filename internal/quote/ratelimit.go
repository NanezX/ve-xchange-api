package quote

import (
	"math"
	"sync"
	"time"
)

const (
	defaultIPSweepEvery     = 100
	defaultIPIdleTTL        = 10 * time.Minute
	defaultIPMaxBuckets     = 2000
	defaultIPSweepMinGap    = time.Minute
	overflowBucketIPKeyName = "__overflow__"
)

type tokenBucket struct {
	ratePerMin float64
	burst      float64
	tokens     float64
	lastRefill time.Time
	lastSeen   time.Time
}

func newTokenBucket(ratePerMin float64, burst int, now time.Time) *tokenBucket {
	b := float64(max(burst, 1))
	return &tokenBucket{
		ratePerMin: ratePerMin,
		burst:      b,
		tokens:     b,
		lastRefill: now,
		lastSeen:   now,
	}
}

func (tb *tokenBucket) take(now time.Time) (bool, time.Duration) {
	if tb.ratePerMin <= 0 {
		return true, 0
	}

	if elapsed := now.Sub(tb.lastRefill); elapsed > 0 {
		refill := (float64(elapsed) / float64(time.Minute)) * tb.ratePerMin
		tb.tokens = min(tb.burst, tb.tokens+refill)
		tb.lastRefill = now
	}
	tb.lastSeen = now

	if tb.tokens >= 1.0 {
		tb.tokens -= 1.0
		return true, 0
	}

	deficit := 1.0 - tb.tokens
	waitNs := math.Ceil((deficit / tb.ratePerMin) * float64(time.Minute))
	wait := time.Duration(waitNs)
	if wait < time.Second {
		wait = time.Second
	}
	return false, wait
}

type globalRateLimiter struct {
	mu     sync.Mutex
	bucket *tokenBucket
	now    func() time.Time
}

func newGlobalRateLimiter(ratePerMin float64, burst int, now func() time.Time) *globalRateLimiter {
	return &globalRateLimiter{
		bucket: newTokenBucket(ratePerMin, burst, now()),
		now:    now,
	}
}

func (g *globalRateLimiter) allow() (bool, time.Duration) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.bucket.take(g.now())
}

type ipRateLimiter struct {
	mu          sync.Mutex
	ratePerMin  float64
	burst       int
	now         func() time.Time
	buckets     map[string]*tokenBucket
	calls       int
	sweepEvery  int
	idleTTL     time.Duration
	maxBuckets  int
	sweepMinGap time.Duration
	lastSweep   time.Time
}

func newIPRateLimiter(ratePerMin float64, burst int, now func() time.Time) *ipRateLimiter {
	return &ipRateLimiter{
		ratePerMin:  ratePerMin,
		burst:       burst,
		now:         now,
		buckets:     make(map[string]*tokenBucket),
		sweepEvery:  defaultIPSweepEvery,
		idleTTL:     defaultIPIdleTTL,
		maxBuckets:  defaultIPMaxBuckets,
		sweepMinGap: defaultIPSweepMinGap,
	}
}

func (l *ipRateLimiter) allow(ip string) (bool, time.Duration) {
	if l.ratePerMin <= 0 {
		return true, 0
	}

	l.mu.Lock()
	defer l.mu.Unlock()

	now := l.now()
	l.calls++
	if l.sweepEvery > 0 && l.calls%l.sweepEvery == 0 && (l.lastSweep.IsZero() || now.Sub(l.lastSweep) >= l.sweepMinGap) {
		l.evictStaleLocked(now)
	}

	tb, ok := l.buckets[ip]
	if !ok {
		if l.maxBuckets > 0 && len(l.buckets) >= l.maxBuckets {
			if l.lastSweep.IsZero() || now.Sub(l.lastSweep) >= l.sweepMinGap {
				l.evictStaleLocked(now)
			}
		}
		if l.maxBuckets > 0 && len(l.buckets) >= l.maxBuckets {
			// Hard cap reached: route overflow IPs into a shared O(1) bucket so
			// map size stays strictly bounded and per-request cost stays O(1).
			tb, ok = l.buckets[overflowBucketIPKeyName]
			if !ok {
				tb = newTokenBucket(l.ratePerMin, l.burst, now)
				l.buckets[overflowBucketIPKeyName] = tb
			}
			return tb.take(now)
		}
		tb = newTokenBucket(l.ratePerMin, l.burst, now)
		l.buckets[ip] = tb
	}

	return tb.take(now)
}

func (l *ipRateLimiter) evictStaleLocked(now time.Time) {
	l.lastSweep = now
	for ip, tb := range l.buckets {
		if now.Sub(tb.lastSeen) > l.idleTTL {
			delete(l.buckets, ip)
		}
	}
}
