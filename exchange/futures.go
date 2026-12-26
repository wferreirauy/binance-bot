package exchange

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"sync"
	"time"

	binance "github.com/binance/binance-connector-go"
)

// FuturesBaseURL serves USDⓈ-M perpetual market data; only public endpoints are
// used with it. Orders exist only for the testnet, see FuturesTestnet.
var FuturesBaseURL = "https://fapi.binance.com"

const (
	maxFuturesKlines  = 1500
	maxFundingRecords = 1000
)

// FundingRate is one funding settlement. When Rate is positive longs pay shorts.
type FundingRate struct {
	Time      int64 // Unix ms
	Rate      float64
	MarkPrice float64 // 0 when Binance does not report it (old records)
}

func futuresGet(base, path string, query url.Values, out any) error {
	var err error
	for attempt := range 3 {
		time.Sleep(time.Duration(attempt) * OrderLookupDelay)
		var retry bool
		if retry, err = futuresGetOnce(base, path, query, out); err == nil || !retry {
			return err
		}
	}
	return err
}

func futuresGetOnce(base, path string, query url.Values, out any) (retry bool, err error) {
	resp, err := httpClient.Get(base + path + "?" + query.Encode())
	if err != nil {
		return true, fmt.Errorf("futures: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 300))
		return resp.StatusCode >= 500, fmt.Errorf("futures: %s: HTTP %d: %s", path, resp.StatusCode, body)
	}
	if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
		return true, fmt.Errorf("futures: decode %s: %w", path, err)
	}
	return false, nil
}

func futuresKlines(query url.Values) (*OHLCV, error) {
	var rows [][]json.RawMessage
	if err := futuresGet(FuturesBaseURL, "/fapi/v1/klines", query, &rows); err != nil {
		return nil, err
	}
	o := &OHLCV{}
	for _, row := range rows {
		if len(row) < 6 {
			return nil, fmt.Errorf("futures: malformed candle")
		}
		var opened uint64
		var v [5]string
		if err := json.Unmarshal(row[0], &opened); err != nil {
			return nil, fmt.Errorf("futures: candle time: %w", err)
		}
		for i := range v {
			if err := json.Unmarshal(row[i+1], &v[i]); err != nil {
				return nil, fmt.Errorf("futures: candle: %w", err)
			}
		}
		if err := o.append(&binance.KlinesResponse{OpenTime: opened, Open: v[0], High: v[1], Low: v[2], Close: v[3], Volume: v[4]}); err != nil {
			return nil, err
		}
	}
	return o, nil
}

// GetFuturesClosedAndForming is GetClosedAndForming for the perpetual contract.
func GetFuturesClosedAndForming(symbol, interval string, period int) (closed, forming *OHLCV, err error) {
	all, err := futuresKlines(url.Values{"symbol": {symbol}, "interval": {interval}, "limit": {strconv.Itoa(min(period+1, maxFuturesKlines))}})
	if err != nil {
		return nil, nil, err
	}
	n := len(all.Closes)
	if n < 3 {
		return nil, nil, fmt.Errorf("futures: only %d candles available for %s %s", n, symbol, interval)
	}
	return all.Slice(0, n-1), all.Slice(n-1, n), nil
}

// GetFuturesOHLCVRange downloads every closed candle opened in [start, end).
func GetFuturesOHLCVRange(symbol, interval string, start, end time.Time) (*OHLCV, error) {
	step, err := IntervalDuration(interval)
	if err != nil {
		return nil, err
	}
	ms := step.Milliseconds()
	to := end.UnixMilli() / ms * ms // excludes the forming candle
	out := &OHLCV{}
	for from := start.UnixMilli(); from < to; {
		page, err := futuresKlines(url.Values{
			"symbol": {symbol}, "interval": {interval}, "limit": {strconv.Itoa(maxFuturesKlines)},
			"startTime": {strconv.FormatInt(from, 10)}, "endTime": {strconv.FormatInt(to-1, 10)},
		})
		if err != nil {
			return nil, err
		}
		n := len(page.OpenTimes)
		if n == 0 {
			break
		}
		out.OpenTimes = append(out.OpenTimes, page.OpenTimes...)
		out.Opens = append(out.Opens, page.Opens...)
		out.Highs = append(out.Highs, page.Highs...)
		out.Lows = append(out.Lows, page.Lows...)
		out.Closes = append(out.Closes, page.Closes...)
		out.Volumes = append(out.Volumes, page.Volumes...)
		from = page.OpenTimes[n-1] + ms
	}
	if len(out.Closes) == 0 {
		return nil, fmt.Errorf("futures: no candles for %s %s", symbol, interval)
	}
	return out, nil
}

// GetFundingRates returns the settlements in [start, end], oldest first.
func GetFundingRates(symbol string, start, end time.Time) ([]FundingRate, error) {
	var out []FundingRate
	for from := start.UnixMilli(); from <= end.UnixMilli(); {
		var page []struct {
			FundingTime int64  `json:"fundingTime"`
			FundingRate string `json:"fundingRate"`
			MarkPrice   string `json:"markPrice"`
		}
		if err := futuresGet(FuturesBaseURL, "/fapi/v1/fundingRate", url.Values{
			"symbol": {symbol}, "limit": {strconv.Itoa(maxFundingRecords)},
			"startTime": {strconv.FormatInt(from, 10)}, "endTime": {strconv.FormatInt(end.UnixMilli(), 10)},
		}, &page); err != nil {
			return nil, err
		}
		for _, r := range page {
			rate, err := strconv.ParseFloat(r.FundingRate, 64)
			if err != nil {
				return nil, fmt.Errorf("futures: funding rate: %w", err)
			}
			mark, _ := strconv.ParseFloat(r.MarkPrice, 64) // empty in old records
			out = append(out, FundingRate{Time: r.FundingTime, Rate: rate, MarkPrice: mark})
			from = r.FundingTime + 1
		}
		if len(page) < maxFundingRecords {
			break
		}
	}
	return out, nil
}

var (
	futuresFiltersMu    sync.Mutex
	futuresFiltersCache = map[string]cachedFilters{}
)

// GetFuturesFilters returns the trading rules of a perpetual contract. They are
// cached because the endpoint always answers with every symbol.
func GetFuturesFilters(symbol string) (*SymbolFilters, error) {
	return futuresFilters(FuturesBaseURL, symbol)
}

func futuresFilters(base, symbol string) (*SymbolFilters, error) {
	futuresFiltersMu.Lock()
	defer futuresFiltersMu.Unlock()
	key := base + " " + symbol
	if c, ok := futuresFiltersCache[key]; ok && time.Since(c.fetchedAt) < symbolFiltersTTL {
		f := c.filters
		return &f, nil
	}
	f, err := fetchFuturesFilters(base, symbol)
	if err != nil {
		return nil, err
	}
	futuresFiltersCache[key] = cachedFilters{filters: *f, fetchedAt: time.Now()}
	return f, nil
}

func fetchFuturesFilters(base, symbol string) (*SymbolFilters, error) {
	var info struct {
		Symbols []struct {
			Symbol     string `json:"symbol"`
			BaseAsset  string `json:"baseAsset"`
			QuoteAsset string `json:"quoteAsset"`
			Filters    []struct {
				Type     string `json:"filterType"`
				MinQty   string `json:"minQty"`
				StepSize string `json:"stepSize"`
				TickSize string `json:"tickSize"`
				Notional string `json:"notional"`
			} `json:"filters"`
		} `json:"symbols"`
	}
	if err := futuresGet(base, "/fapi/v1/exchangeInfo", nil, &info); err != nil {
		return nil, err
	}
	for _, s := range info.Symbols {
		if s.Symbol != symbol {
			continue
		}
		f := &SymbolFilters{BaseAsset: s.BaseAsset, QuoteAsset: s.QuoteAsset}
		for _, x := range s.Filters {
			switch x.Type {
			case "MARKET_LOT_SIZE":
				f.MinQty, _ = strconv.ParseFloat(x.MinQty, 64)
				f.StepSize, _ = strconv.ParseFloat(x.StepSize, 64)
			case "PRICE_FILTER":
				f.TickSize, _ = strconv.ParseFloat(x.TickSize, 64)
			case "MIN_NOTIONAL":
				f.MinNotional, _ = strconv.ParseFloat(x.Notional, 64)
			}
		}
		if f.StepSize <= 0 {
			return nil, fmt.Errorf("futures: %s has no lot size", symbol)
		}
		return f, nil
	}
	return nil, fmt.Errorf("futures: %s is not a USDⓈ-M contract", symbol)
}
