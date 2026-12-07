package handler

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"net"
	"net/http"
	"net/netip"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/nanezx/ve-xchange-api/internal/api"
	"github.com/nanezx/ve-xchange-api/internal/db"
	"github.com/nanezx/ve-xchange-api/internal/metrics"
	"github.com/nanezx/ve-xchange-api/internal/provider"
	"github.com/nanezx/ve-xchange-api/internal/quote"
	"github.com/nanezx/ve-xchange-api/internal/state"
)

// Staleness thresholds per currency. A rate older than its threshold is
// reported with `is_stale = true` and forces /health into "degraded" status.
// BCV publishes once per day (~6 PM VZ time); the worker fetches at midnight
// VZ, so data can legitimately be up to 24h old. 26h gives a safe margin.
const (
	stalenessBcv     = 26 * time.Hour
	stalenessBinance = 15 * time.Minute
	minQuoteAmount   = 0.01
	maxQuoteAmount   = 1_000_000_000
	statusClientGone = 499
)

var validPayTypeRe = regexp.MustCompile(`^[A-Za-z0-9_-]{1,40}$`)

// QuoteService provides amount-filtered USDT/VES Binance P2P quotes.
type QuoteService interface {
	GetQuote(ctx context.Context, clientIP string, in quote.Input) (quote.Result, error)
}

type Server struct {
	appState *state.State
	store    db.Store
	quoteSvc QuoteService
	now      func() time.Time
}

// NewServer creates a Server with no database store.
// Use NewServerWithStore when historical data persistence is available.
func NewServer(appState *state.State) Server {
	return Server{appState: appState, now: time.Now}
}

// NewServerWithStore creates a Server backed by a database store for
// historical rate queries.
func NewServerWithStore(appState *state.State, store db.Store) Server {
	return Server{appState: appState, store: store, now: time.Now}
}

// NewServerWithDeps creates a Server with database persistence and an
// on-demand Binance P2P quote service.
func NewServerWithDeps(appState *state.State, store db.Store, quoteSvc QuoteService) Server {
	return Server{appState: appState, store: store, quoteSvc: quoteSvc, now: time.Now}
}

// WriteParamError formats oapi-codegen parameter binding errors as JSON api.Error
// responses matching the OpenAPI 400 schema.
func WriteParamError(w http.ResponseWriter, r *http.Request, err error) {
	if r.URL.Path == "/rates/usdt/quote" {
		metrics.QuoteRequestsTotal.WithLabelValues("invalid").Inc()
	}
	writeJSON(w, http.StatusBadRequest, api.Error{Error: err.Error()})
}

func (h Server) GetRates(w http.ResponseWriter, r *http.Request) {
	if h.store == nil {
		writeJSON(w, http.StatusServiceUnavailable, api.Error{Error: "database not configured"})
		return
	}

	latest, err := h.store.GetLatestRates(r.Context())
	if err != nil {
		writeJSON(w, http.StatusServiceUnavailable, api.Error{Error: "failed to query latest rates"})
		return
	}

	snapshot := h.appState.GetRates()
	now := h.now()

	usdBcv, hasUsdBcv := latest[string(api.UsdBcv)]
	eurBcv, hasEurBcv := latest[string(api.EurBcv)]
	usdt, hasUsdt := latest[string(api.Usdt)]
	usdtCompra, hasUsdtCompra := latest[string(api.UsdtCompra)]
	usdtVenta, hasUsdtVenta := latest[string(api.UsdtVenta)]

	body := api.AllRates{
		UsdBcv:     toStoredRateEntry(usdBcv, hasUsdBcv, snapshot.UsdBcv.ProviderFailing, stalenessBcv, now),
		EurBcv:     toStoredRateEntry(eurBcv, hasEurBcv, snapshot.EurBcv.ProviderFailing, stalenessBcv, now),
		Usdt:       toStoredRateEntry(usdt, hasUsdt, snapshot.Usdt.ProviderFailing, stalenessBinance, now),
		UsdtCompra: toStoredRateEntry(usdtCompra, hasUsdtCompra, snapshot.UsdtCompra.ProviderFailing, stalenessBinance, now),
		UsdtVenta:  toStoredRateEntry(usdtVenta, hasUsdtVenta, snapshot.UsdtVenta.ProviderFailing, stalenessBinance, now),
	}

	writeJSON(w, http.StatusOK, body)
}

func (h Server) GetRatesCurrency(w http.ResponseWriter, r *http.Request, currency api.Currency) {
	if !currency.Valid() {
		writeJSON(w, http.StatusNotFound, api.Error{Error: "unknown currency"})
		return
	}
	if h.store == nil {
		writeJSON(w, http.StatusServiceUnavailable, api.Error{Error: "database not configured"})
		return
	}

	latest, err := h.store.GetLatestRates(r.Context())
	if err != nil {
		writeJSON(w, http.StatusServiceUnavailable, api.Error{Error: "failed to query latest rates"})
		return
	}

	snapshot := h.appState.GetRates()
	now := h.now()

	var entry api.RateEntry
	switch currency {
	case api.UsdBcv:
		stored, ok := latest[string(api.UsdBcv)]
		entry = toStoredRateEntry(stored, ok, snapshot.UsdBcv.ProviderFailing, stalenessBcv, now)
	case api.EurBcv:
		stored, ok := latest[string(api.EurBcv)]
		entry = toStoredRateEntry(stored, ok, snapshot.EurBcv.ProviderFailing, stalenessBcv, now)
	case api.Usdt:
		stored, ok := latest[string(api.Usdt)]
		entry = toStoredRateEntry(stored, ok, snapshot.Usdt.ProviderFailing, stalenessBinance, now)
	case api.UsdtCompra:
		stored, ok := latest[string(api.UsdtCompra)]
		entry = toStoredRateEntry(stored, ok, snapshot.UsdtCompra.ProviderFailing, stalenessBinance, now)
	case api.UsdtVenta:
		stored, ok := latest[string(api.UsdtVenta)]
		entry = toStoredRateEntry(stored, ok, snapshot.UsdtVenta.ProviderFailing, stalenessBinance, now)
	}

	writeJSON(w, http.StatusOK, entry)
}

func (h Server) GetHealth(w http.ResponseWriter, r *http.Request) {
	snapshot := h.appState.GetRates()
	now := h.now()

	stale := make([]api.Currency, 0, 3)
	if isStale(snapshot.UsdBcv, stalenessBcv, now) {
		stale = append(stale, api.UsdBcv)
	}
	if isStale(snapshot.EurBcv, stalenessBcv, now) {
		stale = append(stale, api.EurBcv)
	}
	if isStale(snapshot.Usdt, stalenessBinance, now) {
		stale = append(stale, api.Usdt)
	}
	if isStale(snapshot.UsdtCompra, stalenessBinance, now) {
		stale = append(stale, api.UsdtCompra)
	}
	if isStale(snapshot.UsdtVenta, stalenessBinance, now) {
		stale = append(stale, api.UsdtVenta)
	}

	body := api.Health{Status: api.Ok}
	status := http.StatusOK
	if len(stale) > 0 {
		body.Status = api.Degraded
		body.Stale = &stale
		status = http.StatusServiceUnavailable
	}

	writeJSON(w, status, body)
}

func toStoredRateEntry(entry db.HistoryEntry, found, providerFailing bool, threshold time.Duration, now time.Time) api.RateEntry {
	if !found {
		return api.RateEntry{IsStale: true}
	}

	recordedAt := entry.RecordedAt
	age := max(now.Sub(recordedAt), 0)
	return api.RateEntry{
		Value:          entry.Value,
		LastUpdated:    &recordedAt,
		DataAgeSeconds: int(age.Seconds()),
		IsStale:        providerFailing || age > threshold,
	}
}

func isStale(d state.RateData, threshold time.Duration, now time.Time) bool {
	if d.ProviderFailing {
		return true
	}
	if d.LastUpdated == nil {
		return true
	}
	return now.Sub(*d.LastUpdated) > threshold
}

func (h Server) GetRatesCurrencyHistory(w http.ResponseWriter, r *http.Request, currency api.Currency, params api.GetRatesCurrencyHistoryParams) {
	if !currency.Valid() {
		writeJSON(w, http.StatusNotFound, api.Error{Error: "unknown currency"})
		return
	}
	if h.store == nil {
		writeJSON(w, http.StatusServiceUnavailable, api.Error{Error: "database not configured"})
		return
	}

	from, err := time.Parse(time.DateOnly, params.FromDate)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, api.Error{Error: "invalid fromDate: expected YYYY-MM-DD"})
		return
	}
	to, err := time.Parse(time.DateOnly, params.ToDate)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, api.Error{Error: "invalid toDate: expected YYYY-MM-DD"})
		return
	}
	// Make 'to' exclusive-end: include the full last day.
	to = to.AddDate(0, 0, 1)

	entries, err := h.store.GetHistory(r.Context(), string(currency), from, to)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, api.Error{Error: "failed to query history"})
		return
	}

	apiEntries := make([]api.HistoryEntry, len(entries))
	for i, e := range entries {
		apiEntries[i] = api.HistoryEntry{
			Value:      e.Value,
			RecordedAt: e.RecordedAt,
			IsAverage:  e.IsAverage,
		}
	}

	writeJSON(w, http.StatusOK, api.RateHistory{
		Currency: currency,
		Entries:  apiEntries,
	})
}

func (h Server) GetRatesUsdtQuote(w http.ResponseWriter, r *http.Request, params api.GetRatesUsdtQuoteParams) {
	if h.quoteSvc == nil {
		metrics.QuoteRequestsTotal.WithLabelValues("unavailable").Inc()
		writeJSON(w, http.StatusServiceUnavailable, api.Error{Error: "quote service not configured"})
		return
	}

	if !params.Currency.Valid() {
		metrics.QuoteRequestsTotal.WithLabelValues("invalid").Inc()
		writeJSON(w, http.StatusBadRequest, api.Error{Error: "invalid currency: expected ves or usdt"})
		return
	}

	if math.IsNaN(params.Amount) || math.IsInf(params.Amount, 0) || params.Amount < minQuoteAmount || params.Amount > maxQuoteAmount {
		metrics.QuoteRequestsTotal.WithLabelValues("invalid").Inc()
		writeJSON(w, http.StatusBadRequest, api.Error{Error: "invalid amount: must be between 0.01 and 1000000000"})
		return
	}

	var payType string
	var payTypePtr *string
	if params.PayType != nil {
		trimmed := strings.TrimSpace(*params.PayType)
		if trimmed != "" {
			if !validPayTypeRe.MatchString(trimmed) {
				metrics.QuoteRequestsTotal.WithLabelValues("invalid").Inc()
				writeJSON(w, http.StatusBadRequest, api.Error{Error: "invalid payType: must be 1-40 alphanumeric, '_' or '-' characters"})
				return
			}
			payType = trimmed
			payTypePtr = &payType
		}
	}

	var quoteCurrency provider.QuoteCurrency
	switch params.Currency {
	case api.QuoteCurrencyVes:
		quoteCurrency = provider.QuoteCurrencyVES
	case api.QuoteCurrencyUsdt:
		quoteCurrency = provider.QuoteCurrencyUSDT
	}

	res, err := h.quoteSvc.GetQuote(r.Context(), extractClientIP(r), quote.Input{
		Amount:   params.Amount,
		Currency: quoteCurrency,
		PayType:  payType,
	})
	if err != nil {
		var rlErr *quote.RateLimitError
		switch {
		case errors.As(err, &rlErr):
			retrySeconds := max(int(math.Ceil(rlErr.RetryAfter.Seconds())), 1)
			w.Header().Set("Retry-After", strconv.Itoa(retrySeconds))
			metrics.QuoteRequestsTotal.WithLabelValues("rate_limited").Inc()
			writeJSON(w, http.StatusTooManyRequests, api.Error{Error: "rate limit exceeded"})
		case errors.Is(err, provider.ErrNoMatchingAds):
			metrics.QuoteRequestsTotal.WithLabelValues("no_ads").Inc()
			writeJSON(w, http.StatusNotFound, api.Error{Error: "no matching P2P ads found for the given criteria"})
		case errors.Is(err, quote.ErrReferenceUnavailable):
			metrics.QuoteRequestsTotal.WithLabelValues("unavailable").Inc()
			writeJSON(w, http.StatusServiceUnavailable, api.Error{Error: "reference USDT rate unavailable"})
		case errors.Is(err, context.Canceled) || r.Context().Err() != nil:
			metrics.QuoteRequestsTotal.WithLabelValues("canceled").Inc()
			writeJSON(w, statusClientGone, api.Error{Error: "request canceled"})
		default:
			metrics.QuoteRequestsTotal.WithLabelValues("upstream_error").Inc()
			writeJSON(w, http.StatusBadGateway, api.Error{Error: "failed to fetch live Binance P2P quote"})
		}
		return
	}

	if res.Cached {
		metrics.QuoteRequestsTotal.WithLabelValues("cache_hit").Inc()
	} else {
		metrics.QuoteRequestsTotal.WithLabelValues("upstream_ok").Inc()
	}

	writeJSON(w, http.StatusOK, api.UsdtQuote{
		Amount:    params.Amount,
		Currency:  params.Currency,
		PayType:   payTypePtr,
		Cached:    res.Cached,
		FetchedAt: res.FetchedAt,
		Buy: api.QuoteSide{
			Best:       res.Quote.Buy.Best,
			Average:    res.Quote.Buy.Average,
			Median:     res.Quote.Buy.Median,
			SampleSize: res.Quote.Buy.SampleSize,
		},
		Sell: api.QuoteSide{
			Best:       res.Quote.Sell.Best,
			Average:    res.Quote.Sell.Average,
			Median:     res.Quote.Sell.Median,
			SampleSize: res.Quote.Sell.SampleSize,
		},
		Average: api.QuoteAverage{
			Best:    res.Quote.AvgBest,
			Average: res.Quote.AvgMean,
			Median:  res.Quote.AvgMedian,
			Spread:  res.Quote.Spread,
		},
	})
}

// extractClientIP returns a canonicalized IP address for rate limiting.
// X-Forwarded-For is only consulted when RemoteAddr is a loopback or private
// proxy address, taking the rightmost valid non-private IP to prevent trivial
// leftmost header spoofing.
func extractClientIP(r *http.Request) string {
	remoteHost := strings.TrimSpace(r.RemoteAddr)
	if host, _, err := net.SplitHostPort(remoteHost); err == nil && host != "" {
		remoteHost = host
	}

	remoteAddr, remoteValid := parseIPAddr(remoteHost)
	if remoteValid && isTrustedProxyAddr(remoteAddr) {
		if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
			parts := strings.Split(xff, ",")
			var fallbackPrivate netip.Addr
			for i := len(parts) - 1; i >= 0; i-- {
				addr, ok := parseIPAddr(strings.TrimSpace(parts[i]))
				if !ok {
					continue
				}
				if !isTrustedProxyAddr(addr) {
					return addr.String()
				}
				if !fallbackPrivate.IsValid() {
					fallbackPrivate = addr
				}
			}
			if fallbackPrivate.IsValid() {
				return fallbackPrivate.String()
			}
		}
	}

	if remoteValid {
		return remoteAddr.String()
	}
	return "unknown"
}

func parseIPAddr(raw string) (netip.Addr, bool) {
	addr, err := netip.ParseAddr(raw)
	if err != nil {
		return netip.Addr{}, false
	}
	return addr.Unmap(), true
}

func isTrustedProxyAddr(addr netip.Addr) bool {
	return addr.IsLoopback() || addr.IsPrivate() || addr.IsLinkLocalUnicast()
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}
