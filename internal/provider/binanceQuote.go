package provider

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	binanceQuoteFetchRows   = 20
	binanceQuoteSampleCap   = 10
	binanceQuoteMaxAttempts = 2
	binanceQuoteRetryDelay  = 250 * time.Millisecond
)

// ErrNoMatchingAds indicates that Binance P2P returned zero executable ads for
// either the BUY or SELL side under the requested amount and payment filter.
var ErrNoMatchingAds = errors.New("no matching P2P ads found")

// QuoteCurrency specifies the currency unit of the quote request amount.
type QuoteCurrency string

const (
	QuoteCurrencyVES  QuoteCurrency = "ves"
	QuoteCurrencyUSDT QuoteCurrency = "usdt"
)

// QuoteRequest holds parameters for an amount-filtered Binance P2P quote lookup.
type QuoteRequest struct {
	Amount      float64
	Currency    QuoteCurrency
	PayType     string
	RefBuyRate  float64
	RefSellRate float64
}

// QuoteSideStats summarizes executable ad prices for one side (BUY or SELL).
type QuoteSideStats struct {
	Best       float64
	Average    float64
	Median     float64
	SampleSize int
}

// QuoteResult contains executable BUY, SELL, and midpoint summary rates.
type QuoteResult struct {
	Buy       QuoteSideStats
	Sell      QuoteSideStats
	AvgBest   float64
	AvgMean   float64
	AvgMedian float64
	Spread    float64
}

// FetchQuote queries Binance P2P BUY and SELL books concurrently for the
// requested amount (and optional payment method), filters ads strictly against
// per-ad fiat limits and available USDT liquidity, sorts by best price, and
// summarizes up to the top 10 executable ads per side.
func (p *BinanceProvider) FetchQuote(ctx context.Context, req QuoteRequest) (QuoteResult, error) {
	if err := ctx.Err(); err != nil {
		return QuoteResult{}, err
	}
	if math.IsNaN(req.Amount) || math.IsInf(req.Amount, 0) || req.Amount <= 0 {
		return QuoteResult{}, errors.New("invalid quote amount")
	}

	var buyTransAmount, sellTransAmount float64
	switch req.Currency {
	case QuoteCurrencyVES:
		buyTransAmount = req.Amount
		sellTransAmount = req.Amount
	case QuoteCurrencyUSDT:
		if req.RefBuyRate <= 0 || math.IsNaN(req.RefBuyRate) || math.IsInf(req.RefBuyRate, 0) ||
			req.RefSellRate <= 0 || math.IsNaN(req.RefSellRate) || math.IsInf(req.RefSellRate, 0) {
			return QuoteResult{}, errors.New("invalid reference rates for USDT quote")
		}
		buyTransAmount = req.Amount * req.RefBuyRate
		sellTransAmount = req.Amount * req.RefSellRate
	default:
		return QuoteResult{}, fmt.Errorf("unsupported quote currency: %q", req.Currency)
	}

	sideCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	var (
		buyAds  []DataP2P
		sellAds []DataP2P
		buyErr  error
		sellErr error
		wg      sync.WaitGroup
	)

	wg.Add(2)
	go func() {
		defer wg.Done()
		buyAds, buyErr = p.fetchQuoteAds(sideCtx, TypeBuy, buyTransAmount, req.PayType)
		if buyErr != nil {
			cancel()
		}
	}()
	go func() {
		defer wg.Done()
		sellAds, sellErr = p.fetchQuoteAds(sideCtx, TypeSell, sellTransAmount, req.PayType)
		if sellErr != nil {
			cancel()
		}
	}()
	wg.Wait()

	if buyErr != nil || sellErr != nil {
		if ctx.Err() != nil {
			return QuoteResult{}, ctx.Err()
		}
		if buyErr != nil && !errors.Is(buyErr, context.Canceled) {
			return QuoteResult{}, buyErr
		}
		if sellErr != nil && !errors.Is(sellErr, context.Canceled) {
			return QuoteResult{}, sellErr
		}
		if buyErr != nil {
			return QuoteResult{}, buyErr
		}
		return QuoteResult{}, sellErr
	}

	buyPrices := filterQuotePrices(buyAds, req)
	sellPrices := filterQuotePrices(sellAds, req)

	if len(buyPrices) == 0 || len(sellPrices) == 0 {
		return QuoteResult{}, ErrNoMatchingAds
	}

	// Explicitly sort so promoted/out-of-order ads cannot corrupt Best or top-N.
	// BUY (user buys USDT): lowest price is best.
	slices.Sort(buyPrices)
	// SELL (user sells USDT): highest price is best.
	slices.SortFunc(sellPrices, func(a, b float64) int {
		return cmp.Compare(b, a)
	})

	buyStats := summarizeQuoteSide(buyPrices)
	sellStats := summarizeQuoteSide(sellPrices)

	return QuoteResult{
		Buy:       buyStats,
		Sell:      sellStats,
		AvgBest:   (buyStats.Best + sellStats.Best) / 2,
		AvgMean:   (buyStats.Average + sellStats.Average) / 2,
		AvgMedian: (buyStats.Median + sellStats.Median) / 2,
		Spread:    buyStats.Average - sellStats.Average,
	}, nil
}

func (p *BinanceProvider) fetchQuoteAds(ctx context.Context, tradeType TradeType, vesAmount float64, payType string) ([]DataP2P, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !tradeType.isValid() {
		return nil, errors.New("invalid trade type")
	}

	bodyData := BodyRequestP2P{
		Asset:         "USDT",
		Fiat:          "VES",
		TradeType:     tradeType,
		PublisherType: "merchant",
		Page:          1,
		Rows:          binanceQuoteFetchRows,
		TransAmount:   formatTransAmount(vesAmount),
	}
	if payType != "" {
		bodyData.PayTypes = []string{payType}
	}

	jsonBody, err := json.Marshal(bodyData)
	if err != nil {
		return nil, err
	}

	retryDelay := time.Duration(0)
	if p.retryBaseDelay > 0 {
		retryDelay = binanceQuoteRetryDelay
	}

	data, err := withRetryContext(ctx, binanceQuoteMaxAttempts, retryDelay, func() (JsonResponseP2P, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.baseURL, bytes.NewBuffer(jsonBody))
		if err != nil {
			return JsonResponseP2P{}, err
		}
		req.Header.Set("Content-Type", "application/json")
		return fetchJson[JsonResponseP2P](p.client, req)
	})
	if err != nil {
		return nil, fmt.Errorf("P2P quote [%s] - %w", tradeType, err)
	}
	if !data.Success {
		return nil, fmt.Errorf("P2P quote [%s] - unsuccessful response", tradeType)
	}

	return data.Data, nil
}

func withRetryContext[T any](ctx context.Context, maxAttempts int, baseDelay time.Duration, fn func() (T, error)) (T, error) {
	var zero T
	delay := baseDelay
	var lastErr error
	for i := range maxAttempts {
		if err := ctx.Err(); err != nil {
			return zero, err
		}
		res, err := fn()
		if err == nil {
			return res, nil
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			return zero, ctxErr
		}
		lastErr = err
		if i < maxAttempts-1 && delay > 0 {
			timer := time.NewTimer(delay)
			select {
			case <-ctx.Done():
				timer.Stop()
				return zero, ctx.Err()
			case <-timer.C:
			}
			delay *= 2
		}
	}
	return zero, fmt.Errorf("after %d attempts: %w", maxAttempts, lastErr)
}

func formatTransAmount(ves float64) string {
	rounded := math.Round(ves*100) / 100
	if rounded <= 0 {
		return strconv.FormatFloat(ves, 'f', -1, 64)
	}
	return strconv.FormatFloat(rounded, 'f', -1, 64)
}

func filterQuotePrices(ads []DataP2P, req QuoteRequest) []float64 {
	prices := make([]float64, 0, len(ads))
	for _, item := range ads {
		adv := item.Adv
		price, ok := parsePositiveFloat(adv.Price)
		if !ok {
			continue
		}
		minVes, ok := parsePositiveFloat(adv.MinSingleTransAmount)
		if !ok {
			continue
		}
		maxVes, ok := parsePrimaryOrFallbackPositiveFloat(adv.DynamicMaxSingleTransAmount, adv.MaxSingleTransAmount)
		if !ok {
			continue
		}
		liquidity, ok := parsePrimaryOrFallbackPositiveFloat(adv.TradableQuantity, adv.SurplusAmount)
		if !ok {
			continue
		}

		switch req.Currency {
		case QuoteCurrencyVES:
			if req.Amount < minVes || req.Amount > maxVes || liquidity*price < req.Amount {
				continue
			}
		case QuoteCurrencyUSDT:
			vesTotal := req.Amount * price
			if vesTotal < minVes || vesTotal > maxVes || liquidity < req.Amount {
				continue
			}
		}

		prices = append(prices, price)
	}
	return prices
}

func parsePositiveFloat(raw string) (float64, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0, false
	}
	val, err := strconv.ParseFloat(raw, 64)
	if err != nil || math.IsNaN(val) || math.IsInf(val, 0) || val <= 0 {
		return 0, false
	}
	return val, true
}

// parsePrimaryOrFallbackPositiveFloat uses primary whenever it is non-empty
// (so an explicit "0" rejects the ad instead of falling back to static limits).
// It falls back to fallback only when primary is absent/empty.
func parsePrimaryOrFallbackPositiveFloat(primary, fallback string) (float64, bool) {
	if strings.TrimSpace(primary) != "" {
		return parsePositiveFloat(primary)
	}
	return parsePositiveFloat(fallback)
}

// summarizeQuoteSide computes Best, Average, Median, and SampleSize over at
// most the top binanceQuoteSampleCap sorted prices. Caller must guarantee
// len(sortedPrices) > 0.
func summarizeQuoteSide(sortedPrices []float64) QuoteSideStats {
	n := min(len(sortedPrices), binanceQuoteSampleCap)
	top := sortedPrices[:n]

	var sum float64
	for _, p := range top {
		sum += p
	}

	var median float64
	mid := n / 2
	if n%2 == 1 {
		median = top[mid]
	} else {
		median = (top[mid-1] + top[mid]) / 2
	}

	return QuoteSideStats{
		Best:       top[0],
		Average:    sum / float64(n),
		Median:     median,
		SampleSize: n,
	}
}
