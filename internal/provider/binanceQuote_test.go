package provider

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"sync/atomic"
	"testing"
)

func almostEqual(a, b, tol float64) bool {
	return math.Abs(a-b) <= tol
}

func makeQuoteAd(price, minVes, maxVes, dynMaxVes, tradable, surplus string) DataP2P {
	return DataP2P{
		Adv: DataAdv{
			Price:                       price,
			MinSingleTransAmount:        minVes,
			MaxSingleTransAmount:        maxVes,
			DynamicMaxSingleTransAmount: dynMaxVes,
			TradableQuantity:            tradable,
			SurplusAmount:               surplus,
		},
	}
}

func TestFetchQuote_VES_SortsAndFiltersLimits(t *testing.T) {
	buyResp := JsonResponseP2P{
		Success: true,
		Data: []DataP2P{
			// Out-of-order promoted/expensive ad first:
			makeQuoteAd("1095.0", "50000", "500000", "500000", "500", "500"),
			// Valid ads:
			makeQuoteAd("1091.0", "50000", "500000", "500000", "500", "500"),
			makeQuoteAd("1092.0", "50000", "500000", "500000", "500", "500"),
			// Exceeds minSingleTransAmount (200000 > 100000) -> must be excluded:
			makeQuoteAd("1089.0", "200000", "500000", "500000", "500", "500"),
		},
	}
	sellResp := JsonResponseP2P{
		Success: true,
		Data: []DataP2P{
			// Out-of-order ads:
			makeQuoteAd("1086.0", "50000", "500000", "500000", "500", "500"),
			makeQuoteAd("1089.0", "50000", "500000", "500000", "500", "500"),
			makeQuoteAd("1088.0", "50000", "500000", "500000", "500", "500"),
			// dynamicMaxSingleTransAmount (50000 < 100000) -> must be excluded:
			makeQuoteAd("1092.0", "10000", "500000", "50000", "500", "500"),
		},
	}

	fakeClient := &FakeHTTPDoer{
		StatusCode: 200,
		DoFunc: func(req *http.Request) (string, error) {
			var body BodyRequestP2P
			if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
				t.Errorf("decode body: %v", err)
			}
			if body.TransAmount != "100000" {
				t.Errorf("expected transAmount=100000, got %q", body.TransAmount)
			}
			if body.Rows != binanceQuoteFetchRows || body.Page != 1 {
				t.Errorf("expected page=1 rows=%d, got page=%d rows=%d", binanceQuoteFetchRows, body.Page, body.Rows)
			}
			if len(body.PayTypes) != 1 || body.PayTypes[0] != "Banesco" {
				t.Errorf("expected payTypes=[Banesco], got %v", body.PayTypes)
			}

			switch body.TradeType {
			case TypeBuy:
				b, _ := json.Marshal(buyResp)
				return string(b), nil
			case TypeSell:
				b, _ := json.Marshal(sellResp)
				return string(b), nil
			default:
				return "", errors.New("unexpected tradeType")
			}
		},
	}

	p := NewBinanceProvider(fakeClient)
	p.retryBaseDelay = 0

	res, err := p.FetchQuote(context.Background(), QuoteRequest{
		Amount:   100000,
		Currency: QuoteCurrencyVES,
		PayType:  "Banesco",
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	// Valid BUY prices sorted ascending: [1091, 1092, 1095] -> best=1091, avg=1092.6667, med=1092
	if res.Buy.Best != 1091.0 {
		t.Fatalf("expected Buy.Best=1091.0, got %v", res.Buy.Best)
	}
	if res.Buy.Median != 1092.0 {
		t.Fatalf("expected Buy.Median=1092.0, got %v", res.Buy.Median)
	}
	if !almostEqual(res.Buy.Average, (1091.0+1092.0+1095.0)/3, 1e-9) {
		t.Fatalf("unexpected Buy.Average: %v", res.Buy.Average)
	}
	if res.Buy.SampleSize != 3 {
		t.Fatalf("expected Buy.SampleSize=3, got %d", res.Buy.SampleSize)
	}

	// Valid SELL prices sorted descending: [1089, 1088, 1086] -> best=1089, avg=1087.6667, med=1088
	if res.Sell.Best != 1089.0 {
		t.Fatalf("expected Sell.Best=1089.0, got %v", res.Sell.Best)
	}
	if res.Sell.Median != 1088.0 {
		t.Fatalf("expected Sell.Median=1088.0, got %v", res.Sell.Median)
	}
	if !almostEqual(res.Sell.Average, (1089.0+1088.0+1086.0)/3, 1e-9) {
		t.Fatalf("unexpected Sell.Average: %v", res.Sell.Average)
	}
	if res.Sell.SampleSize != 3 {
		t.Fatalf("expected Sell.SampleSize=3, got %d", res.Sell.SampleSize)
	}

	if res.AvgBest != (1091.0+1089.0)/2 {
		t.Fatalf("expected AvgBest=1090.0, got %v", res.AvgBest)
	}
	if !almostEqual(res.Spread, res.Buy.Average-res.Sell.Average, 1e-9) {
		t.Fatalf("expected Spread=%v, got %v", res.Buy.Average-res.Sell.Average, res.Spread)
	}
}

func TestFetchQuote_USDT_EnforcesExactLimitsAndLiquidity(t *testing.T) {
	buyResp := JsonResponseP2P{
		Success: true,
		Data: []DataP2P{
			// Valid: 100 * 1092 = 109200 within [50000, 200000], tradable=150 >= 100
			makeQuoteAd("1092.0", "50000", "200000", "200000", "150", "150"),
			// Boundary-rejected: 100 * 1092 = 109200 < min 109500
			makeQuoteAd("1092.0", "109500", "200000", "200000", "150", "150"),
			// Low liquidity: tradable 80 < 100
			makeQuoteAd("1091.0", "50000", "200000", "200000", "80", "80"),
		},
	}
	sellResp := JsonResponseP2P{
		Success: true,
		Data: []DataP2P{
			// Valid (uses surplus fallback when tradable is empty, and max fallback when dynMax is empty)
			makeQuoteAd("1086.0", "50000", "200000", "", "", "500"),
		},
	}

	fakeClient := &FakeHTTPDoer{
		StatusCode: 200,
		DoFunc: func(req *http.Request) (string, error) {
			var body BodyRequestP2P
			_ = json.NewDecoder(req.Body).Decode(&body)
			switch body.TradeType {
			case TypeBuy:
				if body.TransAmount != "109000" {
					t.Errorf("expected BUY transAmount=109000, got %q", body.TransAmount)
				}
				b, _ := json.Marshal(buyResp)
				return string(b), nil
			case TypeSell:
				if body.TransAmount != "108500" {
					t.Errorf("expected SELL transAmount=108500, got %q", body.TransAmount)
				}
				b, _ := json.Marshal(sellResp)
				return string(b), nil
			default:
				return "", errors.New("unexpected tradeType")
			}
		},
	}

	p := NewBinanceProvider(fakeClient)
	p.retryBaseDelay = 0

	res, err := p.FetchQuote(context.Background(), QuoteRequest{
		Amount:      100,
		Currency:    QuoteCurrencyUSDT,
		RefBuyRate:  1090,
		RefSellRate: 1085,
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if res.Buy.Best != 1092.0 || res.Buy.SampleSize != 1 {
		t.Fatalf("expected Buy.Best=1092.0 SampleSize=1, got %+v", res.Buy)
	}
	if res.Sell.Best != 1086.0 || res.Sell.SampleSize != 1 {
		t.Fatalf("expected Sell.Best=1086.0 SampleSize=1, got %+v", res.Sell)
	}
}

func TestFetchQuote_CapsAtTop10ValidAds(t *testing.T) {
	ads := make([]DataP2P, 15)
	for i := range 15 {
		// Prices 1001..1015
		ads[i] = makeQuoteAd(float64ToStr(float64(1001+i)), "1000", "1000000", "1000000", "1000", "1000")
	}
	respBytes, _ := json.Marshal(JsonResponseP2P{Success: true, Data: ads})
	respStr := string(respBytes)

	p := NewBinanceProvider(&FakeHTTPDoer{
		StatusCode: 200,
		DoFunc:     func(_ *http.Request) (string, error) { return respStr, nil },
	})
	p.retryBaseDelay = 0

	res, err := p.FetchQuote(context.Background(), QuoteRequest{
		Amount:   50000,
		Currency: QuoteCurrencyVES,
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	// BUY takes lowest 10: 1001..1010 -> avg=1005.5, median=(1005+1006)/2=1005.5
	if res.Buy.SampleSize != 10 || res.Buy.Best != 1001.0 || res.Buy.Average != 1005.5 || res.Buy.Median != 1005.5 {
		t.Fatalf("unexpected BUY stats: %+v", res.Buy)
	}
	// SELL takes highest 10: 1015..1006 -> avg=1010.5, median=(1011+1010)/2=1010.5
	if res.Sell.SampleSize != 10 || res.Sell.Best != 1015.0 || res.Sell.Average != 1010.5 || res.Sell.Median != 1010.5 {
		t.Fatalf("unexpected SELL stats: %+v", res.Sell)
	}
}

func TestFetchQuote_PartialEmptySideReturnsErrNoMatchingAds(t *testing.T) {
	buyResp := JsonResponseP2P{
		Success: true,
		Data: []DataP2P{
			makeQuoteAd("1091.0", "50000", "500000", "500000", "500", "500"),
		},
	}
	sellResp := JsonResponseP2P{
		Success: true,
		Data:    []DataP2P{},
	}

	p := NewBinanceProvider(&FakeHTTPDoer{
		StatusCode: 200,
		DoFunc: func(req *http.Request) (string, error) {
			var body BodyRequestP2P
			_ = json.NewDecoder(req.Body).Decode(&body)
			if body.TradeType == TypeBuy {
				b, _ := json.Marshal(buyResp)
				return string(b), nil
			}
			b, _ := json.Marshal(sellResp)
			return string(b), nil
		},
	})
	p.retryBaseDelay = 0

	_, err := p.FetchQuote(context.Background(), QuoteRequest{
		Amount:   100000,
		Currency: QuoteCurrencyVES,
	})
	if !errors.Is(err, ErrNoMatchingAds) {
		t.Fatalf("expected ErrNoMatchingAds, got %v", err)
	}
}

func TestFetchQuote_HonorsContextCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	var calls atomic.Int32
	p := NewBinanceProvider(&FakeHTTPDoer{
		DoFunc: func(req *http.Request) (string, error) {
			calls.Add(1)
			if err := req.Context().Err(); err != nil {
				return "", err
			}
			return "", errors.New("should have been cancelled")
		},
	})
	p.retryBaseDelay = 0

	_, err := p.FetchQuote(ctx, QuoteRequest{
		Amount:   100000,
		Currency: QuoteCurrencyVES,
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
	if calls.Load() > 2 {
		t.Fatalf("expected no retries after context cancellation, got %d calls", calls.Load())
	}
}

func TestFetchQuote_CancelsInFlightRequest(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	started := make(chan struct{}, 2)

	p := NewBinanceProvider(&FakeHTTPDoer{
		DoFunc: func(req *http.Request) (string, error) {
			started <- struct{}{}
			<-req.Context().Done()
			return "", req.Context().Err()
		},
	})
	p.retryBaseDelay = 0

	errCh := make(chan error, 1)
	go func() {
		_, err := p.FetchQuote(ctx, QuoteRequest{
			Amount:   100000,
			Currency: QuoteCurrencyVES,
		})
		errCh <- err
	}()

	<-started
	cancel()

	if err := <-errCh; !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled on in-flight cancel, got %v", err)
	}
}

func TestFetchQuote_SellErrorNotMaskedBySiblingCancel(t *testing.T) {
	sellBoom := errors.New("sell upstream 500")
	p := NewBinanceProvider(&FakeHTTPDoer{
		DoFunc: func(req *http.Request) (string, error) {
			var body BodyRequestP2P
			_ = json.NewDecoder(req.Body).Decode(&body)
			if body.TradeType == TypeSell {
				return "", sellBoom
			}
			// BUY waits until sibling cancel fires
			<-req.Context().Done()
			return "", req.Context().Err()
		},
	})
	p.retryBaseDelay = 0

	_, err := p.FetchQuote(context.Background(), QuoteRequest{
		Amount:   100000,
		Currency: QuoteCurrencyVES,
	})
	if !errors.Is(err, sellBoom) {
		t.Fatalf("expected sell upstream error, got %v", err)
	}
}

func TestFetchQuote_RejectsExplicitZeroDynamicMaxOrTradable(t *testing.T) {
	resp := JsonResponseP2P{
		Success: true,
		Data: []DataP2P{
			// Explicit "0" dynamicMax must NOT fall back to static max=500000:
			makeQuoteAd("1090.0", "50000", "500000", "0", "500", "500"),
			// Explicit "0" tradable must NOT fall back to surplus=500:
			makeQuoteAd("1091.0", "50000", "500000", "500000", "0", "500"),
			// Insufficient liquidity for 100000 VES (50 USDT * 1092 = 54600 < 100000):
			makeQuoteAd("1092.0", "50000", "500000", "", "50", "50"),
			// Only valid ad:
			makeQuoteAd("1095.0", "50000", "500000", "500000", "500", "500"),
		},
	}
	respBytes, _ := json.Marshal(resp)
	respStr := string(respBytes)

	p := NewBinanceProvider(&FakeHTTPDoer{
		StatusCode: 200,
		DoFunc:     func(_ *http.Request) (string, error) { return respStr, nil },
	})
	p.retryBaseDelay = 0

	res, err := p.FetchQuote(context.Background(), QuoteRequest{
		Amount:   100000,
		Currency: QuoteCurrencyVES,
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if res.Buy.SampleSize != 1 || res.Buy.Best != 1095.0 {
		t.Fatalf("expected only ad at 1095.0 to survive, got %+v", res.Buy)
	}
}
