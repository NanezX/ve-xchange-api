package quote

import (
	"testing"
	"time"
)

func TestPerIPLimiter_AllowsBurstThenBlocksWithRetryAfter(t *testing.T) {
	current := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	lim := newIPRateLimiter(6, 3, func() time.Time { return current }) // 6/min = 1 token / 10s, burst 3

	for i := range 3 {
		allowed, retry := lim.allow("203.0.113.1")
		if !allowed || retry != 0 {
			t.Fatalf("call %d expected allowed, got allowed=%v retry=%v", i+1, allowed, retry)
		}
	}

	allowed, retry := lim.allow("203.0.113.1")
	if allowed {
		t.Fatal("4th call expected to be rate limited")
	}
	if retry != 10*time.Second {
		t.Fatalf("expected retryAfter=10s, got %v", retry)
	}

	current = current.Add(10 * time.Second)
	allowed, retry = lim.allow("203.0.113.1")
	if !allowed || retry != 0 {
		t.Fatalf("call after 10s refill expected allowed, got allowed=%v retry=%v", allowed, retry)
	}
}

func TestPerIPLimiter_IsolatesDifferentIPs(t *testing.T) {
	current := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	lim := newIPRateLimiter(6, 1, func() time.Time { return current })

	if ok, _ := lim.allow("10.0.0.1"); !ok {
		t.Fatal("expected IP A first request allowed")
	}
	if ok, _ := lim.allow("10.0.0.1"); ok {
		t.Fatal("expected IP A second request blocked")
	}
	if ok, _ := lim.allow("10.0.0.2"); !ok {
		t.Fatal("expected IP B first request allowed independently of IP A")
	}
}

func TestPerIPLimiter_EvictsStaleBuckets(t *testing.T) {
	current := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	lim := newIPRateLimiter(60, 5, func() time.Time { return current })
	lim.sweepEvery = 2
	lim.idleTTL = 10 * time.Minute

	lim.allow("198.51.100.1")
	lim.allow("198.51.100.2")

	current = current.Add(11 * time.Minute)
	lim.allow("198.51.100.3")
	lim.allow("198.51.100.4") // triggers sweep

	lim.mu.Lock()
	count := len(lim.buckets)
	_, hasOld1 := lim.buckets["198.51.100.1"]
	_, hasOld2 := lim.buckets["198.51.100.2"]
	lim.mu.Unlock()

	if hasOld1 || hasOld2 {
		t.Fatalf("expected stale IP buckets to be evicted, remaining count=%d", count)
	}
	if count != 2 {
		t.Fatalf("expected 2 active buckets, got %d", count)
	}
}

func TestPerIPLimiter_HardCapUsesOverflowBucket(t *testing.T) {
	current := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	lim := newIPRateLimiter(6, 1, func() time.Time { return current })
	lim.maxBuckets = 3

	// Fill 3 distinct buckets
	for _, ip := range []string{"1.1.1.1", "1.1.1.2", "1.1.1.3"} {
		if ok, _ := lim.allow(ip); !ok {
			t.Fatalf("expected %s allowed", ip)
		}
	}

	// 4th distinct IP uses shared overflow bucket (allowed once, burst=1)
	if ok, _ := lim.allow("1.1.1.4"); !ok {
		t.Fatal("expected first overflow IP allowed")
	}
	// 5th distinct IP hits the same exhausted overflow bucket -> blocked
	if ok, retry := lim.allow("1.1.1.5"); ok || retry <= 0 {
		t.Fatalf("expected second overflow IP blocked via shared overflow bucket, got ok=%v retry=%v", ok, retry)
	}

	lim.mu.Lock()
	size := len(lim.buckets)
	lim.mu.Unlock()
	// Strict upper bound: maxBuckets + 1 overflow bucket
	if size > lim.maxBuckets+1 {
		t.Fatalf("expected map size <= %d, got %d", lim.maxBuckets+1, size)
	}
}
