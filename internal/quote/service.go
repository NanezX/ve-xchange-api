package quote

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"sync"
	"time"

	"github.com/nanezx/ve-xchange-api/internal/api"
	"github.com/nanezx/ve-xchange-api/internal/db"
	"github.com/nanezx/ve-xchange-api/internal/provider"
	"github.com/nanezx/ve-xchange-api/internal/state"
)

var (
	// ErrReferenceUnavailable is returned when a USDT quote cannot resolve a
	// reference VES/USDT rate from in-memory state or PostgreSQL.
	ErrReferenceUnavailable = errors.New("reference USDT rate unavailable")

	// ErrUpstream wraps transient or protocol failures from Binance P2P.
	ErrUpstream = errors.New("upstream quote fetch failed")
)

// RateLimitError indicates that a per-IP or global upstream rate limit was exceeded.
type RateLimitError struct {
	RetryAfter time.Duration
}

func (e *RateLimitError) Error() string {
	return fmt.Sprintf("rate limit exceeded, retry after %s", e.RetryAfter)
}

// Fetcher abstracts the upstream Binance P2P quote client.
type Fetcher interface {
	FetchQuote(ctx context.Context, req provider.QuoteRequest) (provider.QuoteResult, error)
}

// Config controls caching, timeouts, and rate limits for quote lookups.
type Config struct {
	CacheTTL                time.Duration
	CacheMaxEntries         int
	PerIPPerMinute          float64
	PerIPBurst              int
	GlobalUpstreamPerMinute float64
	GlobalUpstreamBurst     int
	FetchTimeout            time.Duration
}

// DefaultConfig returns production defaults protecting Binance P2P against bursts.
func DefaultConfig() Config {
	return Config{
		CacheTTL:                45 * time.Second,
		CacheMaxEntries:         500,
		PerIPPerMinute:          10,
		PerIPBurst:              5,
		GlobalUpstreamPerMinute: 20,
		GlobalUpstreamBurst:     5,
		FetchTimeout:            8 * time.Second,
	}
}

// Input represents a validated quote request from the HTTP layer.
type Input struct {
	Amount   float64
	Currency provider.QuoteCurrency
	PayType  string
}

// Result contains the computed quote along with cache metadata.
type Result struct {
	Quote     provider.QuoteResult
	Cached    bool
	FetchedAt time.Time
}

type cacheEntry struct {
	quote     provider.QuoteResult
	fetchedAt time.Time
	expiresAt time.Time
}

type inflightCall struct {
	done   chan struct{}
	result Result
	err    error
}

// Service coordinates per-IP rate limiting, bounded TTL caching, in-flight
// coalescing (singleflight), reference rate lookup, and upstream throttling.
type Service struct {
	fetcher  Fetcher
	appState *state.State
	store    db.Store
	cfg      Config

	baseCtx    context.Context
	baseCancel context.CancelFunc
	wg         sync.WaitGroup

	now      func() time.Time
	ipLim    *ipRateLimiter
	upLim    *globalRateLimiter
	mu       sync.Mutex
	closed   bool
	cache    map[string]cacheEntry
	inflight map[string]*inflightCall
}

// NewService constructs a quote Service with the given dependencies and config.
func NewService(fetcher Fetcher, appState *state.State, store db.Store, cfg Config) *Service {
	if cfg.CacheMaxEntries <= 0 {
		cfg.CacheMaxEntries = DefaultConfig().CacheMaxEntries
	}
	if cfg.FetchTimeout <= 0 {
		cfg.FetchTimeout = DefaultConfig().FetchTimeout
	}

	baseCtx, baseCancel := context.WithCancel(context.Background())
	nowFn := time.Now
	return &Service{
		fetcher:    fetcher,
		appState:   appState,
		store:      store,
		cfg:        cfg,
		baseCtx:    baseCtx,
		baseCancel: baseCancel,
		now:        nowFn,
		ipLim:      newIPRateLimiter(cfg.PerIPPerMinute, cfg.PerIPBurst, nowFn),
		upLim:      newGlobalRateLimiter(cfg.GlobalUpstreamPerMinute, cfg.GlobalUpstreamBurst, nowFn),
		cache:      make(map[string]cacheEntry),
		inflight:   make(map[string]*inflightCall),
	}
}

// Close cancels all in-flight detached quote fetches and waits for them to exit.
// Call during graceful server shutdown before closing the database store.
func (s *Service) Close() {
	s.mu.Lock()
	s.closed = true
	s.mu.Unlock()
	s.baseCancel()
	s.wg.Wait()
}

// setNowFunc overrides the internal clock for deterministic tests.
func (s *Service) setNowFunc(fn func() time.Time) {
	s.now = fn
	s.ipLim = newIPRateLimiter(s.cfg.PerIPPerMinute, s.cfg.PerIPBurst, fn)
	s.upLim = newGlobalRateLimiter(s.cfg.GlobalUpstreamPerMinute, s.cfg.GlobalUpstreamBurst, fn)
}

// GetQuote returns an executable quote for in, enforcing per-IP rate limiting,
// serving fresh cached results when available, and coalescing concurrent misses.
func (s *Service) GetQuote(ctx context.Context, clientIP string, in Input) (Result, error) {
	if err := ctx.Err(); err != nil {
		return Result{}, err
	}

	if ok, retry := s.ipLim.allow(clientIP); !ok {
		return Result{}, &RateLimitError{RetryAfter: retry}
	}

	key := cacheKey(in)

	s.mu.Lock()
	now := s.now()
	if entry, ok := s.cache[key]; ok && now.Before(entry.expiresAt) {
		s.mu.Unlock()
		return Result{
			Quote:     entry.quote,
			Cached:    true,
			FetchedAt: entry.fetchedAt,
		}, nil
	}

	if existing, ok := s.inflight[key]; ok {
		s.mu.Unlock()
		return waitInflight(ctx, existing)
	}

	if s.closed {
		s.mu.Unlock()
		return Result{}, context.Canceled
	}

	// Reserve a singleflight slot while checking reference rates and upstream quota.
	call := &inflightCall{done: make(chan struct{})}
	s.inflight[key] = call
	s.wg.Add(1)
	s.mu.Unlock()

	go s.executeFetch(key, in, call)
	return waitInflight(ctx, call)
}

func waitInflight(ctx context.Context, call *inflightCall) (Result, error) {
	select {
	case <-call.done:
		return call.result, call.err
	case <-ctx.Done():
		return Result{}, ctx.Err()
	}
}

func (s *Service) executeFetch(key string, in Input, call *inflightCall) {
	defer func() {
		if r := recover(); r != nil {
			call.err = fmt.Errorf("%w: panic: %v", ErrUpstream, r)
		}
		s.mu.Lock()
		delete(s.inflight, key)
		s.mu.Unlock()
		close(call.done)
		s.wg.Done()
	}()

	fetchCtx, cancel := context.WithTimeout(s.baseCtx, s.cfg.FetchTimeout)
	defer cancel()

	req := provider.QuoteRequest{
		Amount:   in.Amount,
		Currency: in.Currency,
		PayType:  in.PayType,
	}

	if in.Currency == provider.QuoteCurrencyUSDT {
		refBuy, refSell, err := s.resolveReferenceRates(fetchCtx)
		if err != nil {
			call.err = err
			return
		}
		req.RefBuyRate = refBuy
		req.RefSellRate = refSell
	}

	if ok, retry := s.upLim.allow(); !ok {
		call.err = &RateLimitError{RetryAfter: retry}
		return
	}

	q, err := s.fetcher.FetchQuote(fetchCtx, req)
	if err != nil {
		if errors.Is(err, provider.ErrNoMatchingAds) {
			call.err = provider.ErrNoMatchingAds
		} else {
			call.err = fmt.Errorf("%w: %w", ErrUpstream, err)
		}
		return
	}

	fetchedAt := s.now()
	if s.cfg.CacheTTL > 0 {
		s.storeCache(key, cacheEntry{
			quote:     q,
			fetchedAt: fetchedAt,
			expiresAt: fetchedAt.Add(s.cfg.CacheTTL),
		}, fetchedAt)
	}

	call.result = Result{
		Quote:     q,
		Cached:    false,
		FetchedAt: fetchedAt,
	}
}

func (s *Service) storeCache(key string, entry cacheEntry, now time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if _, exists := s.cache[key]; !exists && len(s.cache) >= s.cfg.CacheMaxEntries {
		// Evict expired entries first.
		for k, v := range s.cache {
			if !now.Before(v.expiresAt) {
				delete(s.cache, k)
			}
		}
		// If still full, evict the oldest entry by fetchedAt.
		for len(s.cache) >= s.cfg.CacheMaxEntries {
			var oldestKey string
			var oldestTime time.Time
			first := true
			for k, v := range s.cache {
				if first || v.fetchedAt.Before(oldestTime) {
					oldestKey = k
					oldestTime = v.fetchedAt
					first = false
				}
			}
			delete(s.cache, oldestKey)
		}
	}

	s.cache[key] = entry
}

func (s *Service) resolveReferenceRates(ctx context.Context) (float64, float64, error) {
	var refBuy, refSell float64

	if s.appState != nil {
		snap := s.appState.GetRates()
		refBuy = snap.UsdtCompra.Value
		refSell = snap.UsdtVenta.Value
		if refBuy <= 0 && snap.Usdt.Value > 0 {
			refBuy = snap.Usdt.Value
		}
		if refSell <= 0 && snap.Usdt.Value > 0 {
			refSell = snap.Usdt.Value
		}
	}

	if (refBuy <= 0 || refSell <= 0) && s.store != nil {
		latest, err := s.store.GetLatestRates(ctx)
		if err == nil {
			if refBuy <= 0 {
				if e, ok := latest[string(api.UsdtCompra)]; ok && e.Value > 0 {
					refBuy = e.Value
				} else if e, ok := latest[string(api.Usdt)]; ok && e.Value > 0 {
					refBuy = e.Value
				}
			}
			if refSell <= 0 {
				if e, ok := latest[string(api.UsdtVenta)]; ok && e.Value > 0 {
					refSell = e.Value
				} else if e, ok := latest[string(api.Usdt)]; ok && e.Value > 0 {
					refSell = e.Value
				}
			}
		}
	}

	if refBuy <= 0 || refSell <= 0 {
		return 0, 0, ErrReferenceUnavailable
	}

	return refBuy, refSell, nil
}

func cacheKey(in Input) string {
	return fmt.Sprintf("%s:%s:%s", in.Currency, strconv.FormatFloat(in.Amount, 'f', -1, 64), in.PayType)
}
