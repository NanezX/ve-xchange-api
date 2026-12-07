package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/nanezx/ve-xchange-api/internal/api"
	"github.com/nanezx/ve-xchange-api/internal/provider"
	"github.com/nanezx/ve-xchange-api/internal/quote"
	"github.com/nanezx/ve-xchange-api/internal/state"
)

type mockQuoteService struct {
	res    quote.Result
	err    error
	lastIP string
	lastIn quote.Input
	called int
}

func (m *mockQuoteService) GetQuote(_ context.Context, clientIP string, in quote.Input) (quote.Result, error) {
	m.called++
	m.lastIP = clientIP
	m.lastIn = in
	return m.res, m.err
}

func TestGetRatesUsdtQuote_OK(t *testing.T) {
	fetchedAt := time.Date(2026, 12, 6, 15, 30, 0, 0, time.UTC)
	svc := &mockQuoteService{
		res: quote.Result{
			Cached:    false,
			FetchedAt: fetchedAt,
			Quote: provider.QuoteResult{
				Buy:       provider.QuoteSideStats{Best: 1092.25, Average: 1093.21, Median: 1093.0, SampleSize: 10},
				Sell:      provider.QuoteSideStats{Best: 1087.52, Average: 1087.51, Median: 1087.51, SampleSize: 10},
				AvgBest:   1089.885,
				AvgMean:   1090.36,
				AvgMedian: 1090.255,
				Spread:    5.70,
			},
		},
	}

	srv := NewServerWithDeps(state.NewState(), &mockStore{}, svc)
	mux := mountMux(t, srv)

	req := httptest.NewRequest(http.MethodGet, "/rates/usdt/quote?amount=100&currency=usdt&payType=Banesco", nil)
	req.RemoteAddr = "198.51.100.10:54321"
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d (%s)", w.Code, w.Body.String())
	}

	var resp api.UsdtQuote
	if err := json.NewDecoder(w.Body).Decode(&resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resp.Amount != 100 || resp.Currency != api.QuoteCurrencyUsdt {
		t.Fatalf("unexpected amount/currency: %+v", resp)
	}
	if resp.PayType == nil || *resp.PayType != "Banesco" {
		t.Fatalf("expected pay_type=Banesco, got %v", resp.PayType)
	}
	if resp.Buy.Best != 1092.25 || resp.Sell.Best != 1087.52 || resp.Average.Spread != 5.70 {
		t.Fatalf("unexpected quote values: %+v", resp)
	}
	if resp.Cached || !resp.FetchedAt.Equal(fetchedAt) {
		t.Fatalf("unexpected cache metadata: cached=%v fetchedAt=%v", resp.Cached, resp.FetchedAt)
	}
	if svc.lastIn.Currency != provider.QuoteCurrencyUSDT || svc.lastIn.PayType != "Banesco" {
		t.Fatalf("unexpected service input: %+v", svc.lastIn)
	}
}

func TestGetRatesUsdtQuote_ValidationErrors(t *testing.T) {
	tests := []struct {
		name  string
		query string
	}{
		{"zero amount", "amount=0&currency=ves"},
		{"sub-cent amount", "amount=0.004&currency=ves"},
		{"negative amount", "amount=-50&currency=ves"},
		{"amount exceeds max", "amount=1000000001&currency=ves"},
		{"amount NaN", "amount=NaN&currency=ves"},
		{"amount Inf", "amount=Inf&currency=ves"},
		{"amount non-numeric", "amount=abc&currency=ves"},
		{"missing amount", "currency=ves"},
		{"missing currency", "amount=100"},
		{"invalid currency", "amount=100&currency=btc"},
		{"invalid payType chars", "amount=100&currency=usdt&payType=bad%3Bvalue!"},
		{"invalid payType symbol", "amount=100&currency=usdt&payType=bad$value"},
		{"payType too long", "amount=100&currency=usdt&payType=aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			svc := &mockQuoteService{}
			srv := NewServerWithDeps(state.NewState(), &mockStore{}, svc)
			mux := mountMux(t, srv)

			req := httptest.NewRequest(http.MethodGet, "/rates/usdt/quote?"+tc.query, nil)
			w := httptest.NewRecorder()
			mux.ServeHTTP(w, req)

			if w.Code != http.StatusBadRequest {
				t.Fatalf("expected 400, got %d (%s)", w.Code, w.Body.String())
			}
			if ct := w.Header().Get("Content-Type"); ct != "application/json" {
				t.Fatalf("expected JSON error response, got Content-Type=%q", ct)
			}
			var errResp api.Error
			if err := json.NewDecoder(w.Body).Decode(&errResp); err != nil || errResp.Error == "" {
				t.Fatalf("expected JSON api.Error payload, decode err=%v resp=%+v", err, errResp)
			}
			if svc.called != 0 {
				t.Fatalf("expected quote service not to be called on invalid input, got %d calls", svc.called)
			}
		})
	}
}

func TestGetRatesUsdtQuote_NoMatchingAds_Returns404(t *testing.T) {
	svc := &mockQuoteService{err: provider.ErrNoMatchingAds}
	srv := NewServerWithDeps(state.NewState(), &mockStore{}, svc)
	mux := mountMux(t, srv)

	req := httptest.NewRequest(http.MethodGet, "/rates/usdt/quote?amount=100&currency=usdt", nil)
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)

	if w.Code != http.StatusNotFound {
		t.Fatalf("expected 404, got %d", w.Code)
	}
}

func TestGetRatesUsdtQuote_RateLimited_Returns429WithRetryAfter(t *testing.T) {
	svc := &mockQuoteService{err: &quote.RateLimitError{RetryAfter: 12 * time.Second}}
	srv := NewServerWithDeps(state.NewState(), &mockStore{}, svc)
	mux := mountMux(t, srv)

	req := httptest.NewRequest(http.MethodGet, "/rates/usdt/quote?amount=100&currency=usdt", nil)
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)

	if w.Code != http.StatusTooManyRequests {
		t.Fatalf("expected 429, got %d", w.Code)
	}
	if got := w.Header().Get("Retry-After"); got != "12" {
		t.Fatalf("expected Retry-After=12, got %q", got)
	}
}

func TestGetRatesUsdtQuote_UpstreamError_Returns502(t *testing.T) {
	svc := &mockQuoteService{err: quote.ErrUpstream}
	srv := NewServerWithDeps(state.NewState(), &mockStore{}, svc)
	mux := mountMux(t, srv)

	req := httptest.NewRequest(http.MethodGet, "/rates/usdt/quote?amount=100&currency=ves", nil)
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)

	if w.Code != http.StatusBadGateway {
		t.Fatalf("expected 502, got %d", w.Code)
	}
}

func TestGetRatesUsdtQuote_ReferenceUnavailable_Returns503(t *testing.T) {
	svc := &mockQuoteService{err: quote.ErrReferenceUnavailable}
	srv := NewServerWithDeps(state.NewState(), &mockStore{}, svc)
	mux := mountMux(t, srv)

	req := httptest.NewRequest(http.MethodGet, "/rates/usdt/quote?amount=100&currency=usdt", nil)
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)

	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503, got %d", w.Code)
	}
}

func TestGetRatesUsdtQuote_ServiceNotConfigured_Returns503(t *testing.T) {
	srv := NewServerWithStore(state.NewState(), &mockStore{})
	mux := mountMux(t, srv)

	req := httptest.NewRequest(http.MethodGet, "/rates/usdt/quote?amount=100&currency=ves", nil)
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)

	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 when quote service nil, got %d", w.Code)
	}
}

func TestGetRatesUsdtQuote_ExtractsClientIPFromXForwardedFor(t *testing.T) {
	svc := &mockQuoteService{res: quote.Result{FetchedAt: time.Now()}}
	srv := NewServerWithDeps(state.NewState(), &mockStore{}, svc)
	mux := mountMux(t, srv)

	// Behind loopback proxy: rightmost non-private IP in XFF is trusted (ignores spoofed leftmost IP)
	req := httptest.NewRequest(http.MethodGet, "/rates/usdt/quote?amount=50&currency=usdt", nil)
	req.Header.Set("X-Forwarded-For", "198.51.100.99, 203.0.113.5, 10.0.0.1")
	req.RemoteAddr = "127.0.0.1:12345"
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", w.Code)
	}
	if svc.lastIP != "203.0.113.5" {
		t.Fatalf("expected rightmost public clientIP=203.0.113.5, got %q", svc.lastIP)
	}

	// Direct public connection: ignore spoofed X-Forwarded-For completely
	reqDirect := httptest.NewRequest(http.MethodGet, "/rates/usdt/quote?amount=50&currency=usdt", nil)
	reqDirect.Header.Set("X-Forwarded-For", "203.0.113.77")
	reqDirect.RemoteAddr = "198.51.100.9:43210"
	wDirect := httptest.NewRecorder()
	mux.ServeHTTP(wDirect, reqDirect)

	if svc.lastIP != "198.51.100.9" {
		t.Fatalf("expected direct RemoteAddr 198.51.100.9 (XFF ignored), got %q", svc.lastIP)
	}

	// Behind proxy with garbage XFF -> falls back to proxy RemoteAddr instead of storing garbage key
	reqBadXFF := httptest.NewRequest(http.MethodGet, "/rates/usdt/quote?amount=50&currency=usdt", nil)
	reqBadXFF.Header.Set("X-Forwarded-For", "not-an-ip-at-all")
	reqBadXFF.RemoteAddr = "127.0.0.1:12345"
	wBadXFF := httptest.NewRecorder()
	mux.ServeHTTP(wBadXFF, reqBadXFF)

	if svc.lastIP != "127.0.0.1" {
		t.Fatalf("expected fallback to 127.0.0.1 on invalid XFF, got %q", svc.lastIP)
	}
}

func TestGetRatesUsdtQuote_ClientCanceledNot502(t *testing.T) {
	svc := &mockQuoteService{err: context.Canceled}
	srv := NewServerWithDeps(state.NewState(), &mockStore{}, svc)
	mux := mountMux(t, srv)

	req := httptest.NewRequest(http.MethodGet, "/rates/usdt/quote?amount=100&currency=ves", nil)
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)

	if w.Code != statusClientGone {
		t.Fatalf("expected %d on client cancel, got %d", statusClientGone, w.Code)
	}
}
