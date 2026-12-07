package quote

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nanezx/ve-xchange-api/internal/api"
	"github.com/nanezx/ve-xchange-api/internal/db"
	"github.com/nanezx/ve-xchange-api/internal/provider"
	"github.com/nanezx/ve-xchange-api/internal/rates"
	"github.com/nanezx/ve-xchange-api/internal/state"
)

type fakeFetcher struct {
	fn    func(ctx context.Context, req provider.QuoteRequest) (provider.QuoteResult, error)
	calls atomic.Int32
}

func (f *fakeFetcher) FetchQuote(ctx context.Context, req provider.QuoteRequest) (provider.QuoteResult, error) {
	f.calls.Add(1)
	return f.fn(ctx, req)
}

type fakeStore struct {
	latest map[string]db.HistoryEntry
	err    error
}

func (f *fakeStore) InsertRate(_ context.Context, _ string, _ float64, _ time.Time) error {
	return nil
}
func (f *fakeStore) GetHistory(_ context.Context, _ string, _, _ time.Time) ([]db.HistoryEntry, error) {
	return nil, nil
}
func (f *fakeStore) GetLatestRates(_ context.Context) (map[string]db.HistoryEntry, error) {
	return f.latest, f.err
}
func (f *fakeStore) ConsolidateDay(_ context.Context, _ string, _, _ time.Time) error { return nil }
func (f *fakeStore) Close()                                                           {}

func sampleQuoteResult() provider.QuoteResult {
	return provider.QuoteResult{
		Buy:       provider.QuoteSideStats{Best: 1092.0, Average: 1093.0, Median: 1093.0, SampleSize: 10},
		Sell:      provider.QuoteSideStats{Best: 1088.0, Average: 1087.0, Median: 1087.0, SampleSize: 10},
		AvgBest:   1090.0,
		AvgMean:   1090.0,
		AvgMedian: 1090.0,
		Spread:    6.0,
	}
}

func TestService_CacheHitAndExpiry(t *testing.T) {
	current := time.Date(2026, 12, 6, 15, 0, 0, 0, time.UTC)
	fetcher := &fakeFetcher{
		fn: func(_ context.Context, _ provider.QuoteRequest) (provider.QuoteResult, error) {
			return sampleQuoteResult(), nil
		},
	}

	cfg := DefaultConfig()
	cfg.CacheTTL = 45 * time.Second
	svc := NewService(fetcher, state.NewState(), nil, cfg)
	svc.setNowFunc(func() time.Time { return current })

	in := Input{Amount: 100000, Currency: provider.QuoteCurrencyVES}
	res1, err := svc.GetQuote(context.Background(), "1.2.3.4", in)
	if err != nil {
		t.Fatalf("first call error: %v", err)
	}
	if res1.Cached {
		t.Fatal("expected first call Cached=false")
	}

	current = current.Add(30 * time.Second)
	res2, err := svc.GetQuote(context.Background(), "1.2.3.4", in)
	if err != nil {
		t.Fatalf("second call error: %v", err)
	}
	if !res2.Cached {
		t.Fatal("expected second call within TTL Cached=true")
	}
	if fetcher.calls.Load() != 1 {
		t.Fatalf("expected 1 upstream call, got %d", fetcher.calls.Load())
	}

	current = current.Add(20 * time.Second) // total 50s > 45s TTL
	res3, err := svc.GetQuote(context.Background(), "1.2.3.4", in)
	if err != nil {
		t.Fatalf("third call error: %v", err)
	}
	if res3.Cached {
		t.Fatal("expected third call after TTL expiry Cached=false")
	}
	if fetcher.calls.Load() != 2 {
		t.Fatalf("expected 2 upstream calls after expiry, got %d", fetcher.calls.Load())
	}
}

func TestService_CacheKeyNormalizesAmountAndPayType(t *testing.T) {
	fetcher := &fakeFetcher{
		fn: func(_ context.Context, _ provider.QuoteRequest) (provider.QuoteResult, error) {
			return sampleQuoteResult(), nil
		},
	}
	svc := NewService(fetcher, state.NewState(), nil, DefaultConfig())

	_, err := svc.GetQuote(context.Background(), "1.1.1.1", Input{Amount: 100, Currency: provider.QuoteCurrencyVES, PayType: "Banesco"})
	if err != nil {
		t.Fatalf("err: %v", err)
	}
	res, err := svc.GetQuote(context.Background(), "1.1.1.1", Input{Amount: 100.00, Currency: provider.QuoteCurrencyVES, PayType: "Banesco"})
	if err != nil {
		t.Fatalf("err: %v", err)
	}
	if !res.Cached || fetcher.calls.Load() != 1 {
		t.Fatalf("expected normalized amount to hit cache (cached=%v calls=%d)", res.Cached, fetcher.calls.Load())
	}

	resDiffBank, err := svc.GetQuote(context.Background(), "1.1.1.1", Input{Amount: 100, Currency: provider.QuoteCurrencyVES, PayType: "Mercantil"})
	if err != nil {
		t.Fatalf("err: %v", err)
	}
	if resDiffBank.Cached || fetcher.calls.Load() != 2 {
		t.Fatalf("expected different payType to miss cache (cached=%v calls=%d)", resDiffBank.Cached, fetcher.calls.Load())
	}
}

func TestService_SingleflightCoalescesConcurrentRequests(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	fetcher := &fakeFetcher{
		fn: func(_ context.Context, _ provider.QuoteRequest) (provider.QuoteResult, error) {
			close(started)
			<-release
			return sampleQuoteResult(), nil
		},
	}

	cfg := DefaultConfig()
	cfg.PerIPBurst = 20
	svc := NewService(fetcher, state.NewState(), nil, cfg)

	const callers = 10
	var wg sync.WaitGroup
	errs := make(chan error, callers)
	in := Input{Amount: 50000, Currency: provider.QuoteCurrencyVES}

	// Launch first caller so fetch is guaranteed in-flight before the rest arrive.
	wg.Add(1)
	go func() {
		defer wg.Done()
		_, err := svc.GetQuote(context.Background(), "2.2.2.2", in)
		errs <- err
	}()
	<-started

	for range callers - 1 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := svc.GetQuote(context.Background(), "2.2.2.2", in)
			errs <- err
		}()
	}

	// Give goroutines a moment to park on singleflight.
	time.Sleep(20 * time.Millisecond)
	close(release)
	wg.Wait()
	close(errs)

	for err := range errs {
		if err != nil {
			t.Fatalf("unexpected error from coalesced caller: %v", err)
		}
	}
	if fetcher.calls.Load() != 1 {
		t.Fatalf("expected singleflight to coalesce into 1 upstream call, got %d", fetcher.calls.Load())
	}
}

func TestService_BoundedCacheEvictsWhenFull(t *testing.T) {
	current := time.Date(2026, 12, 6, 15, 0, 0, 0, time.UTC)
	fetcher := &fakeFetcher{
		fn: func(_ context.Context, _ provider.QuoteRequest) (provider.QuoteResult, error) {
			return sampleQuoteResult(), nil
		},
	}

	cfg := DefaultConfig()
	cfg.CacheMaxEntries = 3
	cfg.PerIPBurst = 10
	cfg.GlobalUpstreamBurst = 10
	svc := NewService(fetcher, state.NewState(), nil, cfg)
	svc.setNowFunc(func() time.Time { return current })

	for i := 1; i <= 4; i++ {
		current = current.Add(time.Second)
		if _, err := svc.GetQuote(context.Background(), "3.3.3.3", Input{
			Amount:   float64(i * 10000),
			Currency: provider.QuoteCurrencyVES,
		}); err != nil {
			t.Fatalf("call %d error: %v", i, err)
		}
	}

	svc.mu.Lock()
	size := len(svc.cache)
	_, stillHasOldest := svc.cache[cacheKey(Input{Amount: 10000, Currency: provider.QuoteCurrencyVES})]
	svc.mu.Unlock()

	if size > 3 {
		t.Fatalf("expected bounded cache size <= 3, got %d", size)
	}
	if stillHasOldest {
		t.Fatal("expected oldest entry (10000) to be evicted when cache exceeded capacity")
	}
}

func TestService_USDTLooksUpReferenceRateFromStateThenDBFallback(t *testing.T) {
	var seenReq provider.QuoteRequest
	fetcher := &fakeFetcher{
		fn: func(_ context.Context, req provider.QuoteRequest) (provider.QuoteResult, error) {
			seenReq = req
			return sampleQuoteResult(), nil
		},
	}

	// 1) In-memory state populated
	st := state.NewState()
	state.UpdateBinancePrice(st, rates.PriceResponse{
		Values: map[string]float64{
			state.KeyUsdtBinance:     1090.0,
			state.KeyUsdtBinanceBuy:  1092.0,
			state.KeyUsdtBinanceSell: 1088.0,
		},
	})
	svc := NewService(fetcher, st, nil, DefaultConfig())
	if _, err := svc.GetQuote(context.Background(), "4.4.4.4", Input{Amount: 100, Currency: provider.QuoteCurrencyUSDT}); err != nil {
		t.Fatalf("state lookup err: %v", err)
	}
	if seenReq.RefBuyRate != 1092.0 || seenReq.RefSellRate != 1088.0 {
		t.Fatalf("expected RefBuy=1092 RefSell=1088 from state, got %+v", seenReq)
	}

	// 2) Empty state -> DB fallback
	store := &fakeStore{
		latest: map[string]db.HistoryEntry{
			string(api.UsdtCompra): {Value: 1095.0},
			string(api.UsdtVenta):  {Value: 1085.0},
		},
	}
	svcFallback := NewService(fetcher, state.NewState(), store, DefaultConfig())
	if _, err := svcFallback.GetQuote(context.Background(), "4.4.4.4", Input{Amount: 100, Currency: provider.QuoteCurrencyUSDT}); err != nil {
		t.Fatalf("db fallback err: %v", err)
	}
	if seenReq.RefBuyRate != 1095.0 || seenReq.RefSellRate != 1085.0 {
		t.Fatalf("expected RefBuy=1095 RefSell=1085 from DB fallback, got %+v", seenReq)
	}

	// 3) Neither state nor DB has rates -> ErrReferenceUnavailable without calling Binance
	callsBefore := fetcher.calls.Load()
	svcCold := NewService(fetcher, state.NewState(), &fakeStore{latest: map[string]db.HistoryEntry{}}, DefaultConfig())
	_, err := svcCold.GetQuote(context.Background(), "4.4.4.4", Input{Amount: 100, Currency: provider.QuoteCurrencyUSDT})
	if !errors.Is(err, ErrReferenceUnavailable) {
		t.Fatalf("expected ErrReferenceUnavailable, got %v", err)
	}
	if fetcher.calls.Load() != callsBefore {
		t.Fatal("expected fetcher not to be called when reference rate unavailable")
	}
}

func TestService_EnforcesPerIPAndGlobalUpstreamRateLimits(t *testing.T) {
	current := time.Date(2026, 12, 6, 15, 0, 0, 0, time.UTC)
	fetcher := &fakeFetcher{
		fn: func(_ context.Context, _ provider.QuoteRequest) (provider.QuoteResult, error) {
			return sampleQuoteResult(), nil
		},
	}

	// Per-IP limit blocks even cached hits once burst exhausted.
	cfg := DefaultConfig()
	cfg.PerIPPerMinute = 6
	cfg.PerIPBurst = 2
	cfg.GlobalUpstreamPerMinute = 6
	cfg.GlobalUpstreamBurst = 1
	svc := NewService(fetcher, state.NewState(), nil, cfg)
	svc.setNowFunc(func() time.Time { return current })

	in1 := Input{Amount: 10000, Currency: provider.QuoteCurrencyVES}
	if _, err := svc.GetQuote(context.Background(), "5.5.5.1", in1); err != nil {
		t.Fatalf("first call err: %v", err)
	}
	// Global burst (1) is now exhausted, but cache hit for in1 still succeeds for another IP!
	resHit, err := svc.GetQuote(context.Background(), "5.5.5.2", in1)
	if err != nil || !resHit.Cached {
		t.Fatalf("expected cache hit even when upstream burst exhausted, got cached=%v err=%v", resHit.Cached, err)
	}
	// Cache miss for a new amount hits global upstream limit -> RateLimitError
	_, err = svc.GetQuote(context.Background(), "5.5.5.2", Input{Amount: 20000, Currency: provider.QuoteCurrencyVES})
	var rlErr *RateLimitError
	if !errors.As(err, &rlErr) || rlErr.RetryAfter <= 0 {
		t.Fatalf("expected RateLimitError from global upstream limiter, got %v", err)
	}

	// Per-IP burst (2) on 5.5.5.1: 2nd call ok (cache hit), 3rd call blocked!
	if _, err := svc.GetQuote(context.Background(), "5.5.5.1", in1); err != nil {
		t.Fatalf("2nd call for 5.5.5.1 err: %v", err)
	}
	_, err = svc.GetQuote(context.Background(), "5.5.5.1", in1)
	var rlErr2 *RateLimitError
	if !errors.As(err, &rlErr2) || rlErr2.RetryAfter <= 0 {
		t.Fatalf("expected RateLimitError from per-IP limiter, got %v", err)
	}
}

func TestService_PropagatesErrNoMatchingAdsWithoutCaching(t *testing.T) {
	fetcher := &fakeFetcher{
		fn: func(_ context.Context, _ provider.QuoteRequest) (provider.QuoteResult, error) {
			return provider.QuoteResult{}, provider.ErrNoMatchingAds
		},
	}
	svc := NewService(fetcher, state.NewState(), nil, DefaultConfig())

	in := Input{Amount: 999999999, Currency: provider.QuoteCurrencyVES}
	_, err := svc.GetQuote(context.Background(), "6.6.6.6", in)
	if !errors.Is(err, provider.ErrNoMatchingAds) {
		t.Fatalf("expected provider.ErrNoMatchingAds, got %v", err)
	}
	_, err = svc.GetQuote(context.Background(), "6.6.6.6", in)
	if !errors.Is(err, provider.ErrNoMatchingAds) {
		t.Fatalf("expected provider.ErrNoMatchingAds on 2nd call, got %v", err)
	}
	if fetcher.calls.Load() != 2 {
		t.Fatalf("expected ErrNoMatchingAds not to be cached (2 upstream calls), got %d", fetcher.calls.Load())
	}
}

func TestService_SingleflightCallerCancellationDoesNotKillSharedFetch(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	fetcher := &fakeFetcher{
		fn: func(ctx context.Context, _ provider.QuoteRequest) (provider.QuoteResult, error) {
			close(started)
			select {
			case <-release:
				return sampleQuoteResult(), nil
			case <-ctx.Done():
				return provider.QuoteResult{}, ctx.Err()
			}
		},
	}
	svc := NewService(fetcher, state.NewState(), nil, DefaultConfig())
	in := Input{Amount: 75000, Currency: provider.QuoteCurrencyVES}

	ctx1, cancel1 := context.WithCancel(context.Background())
	errCh1 := make(chan error, 1)
	go func() {
		_, err := svc.GetQuote(ctx1, "7.7.7.1", in)
		errCh1 <- err
	}()
	<-started

	errCh2 := make(chan error, 1)
	go func() {
		_, err := svc.GetQuote(context.Background(), "7.7.7.2", in)
		errCh2 <- err
	}()

	time.Sleep(20 * time.Millisecond)
	cancel1()

	if err := <-errCh1; !errors.Is(err, context.Canceled) {
		t.Fatalf("expected caller 1 to get context.Canceled, got %v", err)
	}

	close(release)
	if err := <-errCh2; err != nil {
		t.Fatalf("expected caller 2 to succeed despite caller 1 cancelling, got %v", err)
	}
}

func TestService_AlreadyCancelledContextDoesNotFetch(t *testing.T) {
	fetcher := &fakeFetcher{
		fn: func(_ context.Context, _ provider.QuoteRequest) (provider.QuoteResult, error) {
			return sampleQuoteResult(), nil
		},
	}
	svc := NewService(fetcher, state.NewState(), nil, DefaultConfig())
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	_, err := svc.GetQuote(ctx, "8.8.8.8", Input{Amount: 50000, Currency: provider.QuoteCurrencyVES})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
	if fetcher.calls.Load() != 0 {
		t.Fatalf("expected 0 upstream calls on pre-cancelled context, got %d", fetcher.calls.Load())
	}
}

func TestService_RecoversPanicInFetcher(t *testing.T) {
	fetcher := &fakeFetcher{
		fn: func(_ context.Context, _ provider.QuoteRequest) (provider.QuoteResult, error) {
			panic("unexpected nil deref")
		},
	}
	svc := NewService(fetcher, state.NewState(), nil, DefaultConfig())
	defer svc.Close()

	_, err := svc.GetQuote(context.Background(), "9.9.9.9", Input{Amount: 50000, Currency: provider.QuoteCurrencyVES})
	if !errors.Is(err, ErrUpstream) {
		t.Fatalf("expected panic to be recovered as ErrUpstream, got %v", err)
	}
}

func TestService_CloseCancelsAndDrainsDetachedFetches(t *testing.T) {
	started := make(chan struct{})
	fetcher := &fakeFetcher{
		fn: func(ctx context.Context, _ provider.QuoteRequest) (provider.QuoteResult, error) {
			close(started)
			<-ctx.Done()
			return provider.QuoteResult{}, ctx.Err()
		},
	}
	svc := NewService(fetcher, state.NewState(), nil, DefaultConfig())

	callerCtx, callerCancel := context.WithCancel(context.Background())
	go func() {
		_, _ = svc.GetQuote(callerCtx, "10.0.0.1", Input{Amount: 50000, Currency: provider.QuoteCurrencyVES})
	}()
	<-started
	callerCancel()

	done := make(chan struct{})
	go func() {
		svc.Close()
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Service.Close did not drain detached fetch promptly")
	}
}
