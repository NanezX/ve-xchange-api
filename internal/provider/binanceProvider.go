package provider

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"slices"
	"strconv"
	"time"

	"github.com/nanezx/ve-xchange-api/internal/rates"
)

type BinanceProvider struct {
	baseURL        string
	client         HTTPDoer
	retryBaseDelay time.Duration
}

func NewBinanceProvider(client HTTPDoer) *BinanceProvider {
	return &BinanceProvider{
		baseURL:        "https://p2p.binance.com/bapi/c2c/v2/friendly/c2c/adv/search",
		client:         client,
		retryBaseDelay: time.Second,
	}
}

type TradeType string

const (
	TypeBuy  TradeType = "BUY"
	TypeSell TradeType = "SELL"

	binanceP2PRows = 10
)

func (t *TradeType) isValid() bool {
	if *t == TypeBuy || *t == TypeSell {
		return true
	}

	return false
}

type BodyRequestP2P struct {
	Asset         string    `json:"asset"`
	Fiat          string    `json:"fiat"`
	TradeType     TradeType `json:"tradeType"`
	PublisherType string    `json:"publisherType"`
	Page          uint      `json:"page"`
	Rows          uint      `json:"rows"`
	PayTypes      []string  `json:"payTypes"`
	TransAmount   string    `json:"transAmount,omitempty"`
}

// Advertisement
type DataAdv struct {
	TradeType                   TradeType `json:"tradeType"`
	Asset                       string    `json:"asset"`
	FiatUnit                    string    `json:"fiatUnit"`
	Price                       string    `json:"price"`
	MinSingleTransAmount        string    `json:"minSingleTransAmount"`
	MaxSingleTransAmount        string    `json:"maxSingleTransAmount"`
	DynamicMaxSingleTransAmount string    `json:"dynamicMaxSingleTransAmount"`
	TradableQuantity            string    `json:"tradableQuantity"`
	SurplusAmount               string    `json:"surplusAmount"`
}

type DataP2P struct {
	Adv DataAdv `json:"adv"`
}

type JsonResponseP2P struct {
	Total   uint      `json:"total"`
	Success bool      `json:"success"`
	Data    []DataP2P `json:"data"`
}

// Generate only USDT-VES
func (p *BinanceProvider) generateBodyP2P(tradeType TradeType, page uint) (BodyRequestP2P, error) {
	if !tradeType.isValid() {
		return BodyRequestP2P{}, errors.New("invalid trade type")
	}

	return BodyRequestP2P{
		Asset:         "USDT",
		Fiat:          "VES",
		TradeType:     tradeType,
		PublisherType: "merchant",
		Page:          page,
		Rows:          binanceP2PRows,
	}, nil
}

func (p *BinanceProvider) getOrders(tradeType TradeType, page uint) ([]float64, error) {
	// Get the basic body for the P2P Asset/Fiat page 1
	bodyData, err := p.generateBodyP2P(tradeType, page)
	if err != nil {
		return nil, err
	}

	// Convert from struct to json
	jsonBody, err := json.Marshal(bodyData)
	if err != nil {
		return nil, err
	}

	data, err := withRetry(3, p.retryBaseDelay, func() (JsonResponseP2P, error) {
		req, err := http.NewRequest(http.MethodPost, p.baseURL, bytes.NewBuffer(jsonBody))
		if err != nil {
			return JsonResponseP2P{}, err
		}
		req.Header.Set("Content-Type", "application/json")
		return fetchJson[JsonResponseP2P](p.client, req)
	})

	if err != nil {
		return nil, fmt.Errorf("P2P [%s] prices - Error %w", tradeType, err)
	}

	if !data.Success {
		return nil, fmt.Errorf("P2P [%s] prices - Error No success Data: %v", tradeType, data)

	}

	var response []float64

	for _, v := range data.Data {
		val, err := strconv.ParseFloat(v.Adv.Price, 64)

		if err != nil {
			continue
		}

		response = append(response, val)
	}

	if len(response) == 0 {
		return nil, fmt.Errorf("P2P [%s] prices - No prices found", tradeType)
	}

	return response, nil

}

func (p *BinanceProvider) GetPrices() (rates.PriceResponse, error) {
	sellPrices, err := p.getOrders(TypeSell, 1)
	if err != nil {
		return rates.PriceResponse{}, err
	}

	buyPrices, err := p.getOrders(TypeBuy, 1)
	if err != nil {
		return rates.PriceResponse{}, err
	}

	sellAvg, err := averageValid(sellPrices)
	if err != nil {
		return rates.PriceResponse{}, fmt.Errorf("binance sell prices - %w", err)
	}

	buyAvg, err := averageValid(buyPrices)
	if err != nil {
		return rates.PriceResponse{}, fmt.Errorf("binance buy prices - %w", err)
	}

	combined := slices.Concat(sellPrices, buyPrices)

	overallAvg, err := averageValid(combined)
	if err != nil {
		return rates.PriceResponse{}, fmt.Errorf("binance prices - %w", err)
	}

	return rates.PriceResponse{
		Values: map[string]float64{
			"USDT": overallAvg,
			// User wants to BUY USDT: tradeType="BUY" returns merchants' SELL ads.
			"USDT_BINANCE_BUY": buyAvg,
			// User wants to SELL USDT: tradeType="SELL" returns merchants' BUY ads.
			"USDT_BINANCE_SELL": sellAvg,
		},
	}, nil

}

// averageValid computes the arithmetic mean of valid (positive, finite) prices.
// Returns an error if no valid prices remain.
func averageValid(prices []float64) (float64, error) {
	var acc float64
	var validCount int

	for _, val := range prices {
		if math.IsNaN(val) || math.IsInf(val, 0) || val <= 0 {
			continue
		}
		acc += val
		validCount++
	}

	if validCount == 0 {
		return 0, errors.New("no valid (positive, finite) prices found")
	}

	avg := acc / float64(validCount)
	if math.IsNaN(avg) || math.IsInf(avg, 0) {
		return 0, fmt.Errorf("computed average is non-finite: %v", avg)
	}

	return avg, nil
}

func (p *BinanceProvider) GetName() string {
	return "USDT"
}
