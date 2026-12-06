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
