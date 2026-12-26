package exchange

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"strconv"
	"strings"
	"sync"
	"time"

	binance_connector "github.com/binance/binance-connector-go"
	color "github.com/fatih/color"
	"github.com/wferreirauy/binance-bot/indicator"
)

// GetPrice gets the price of a ticker symbol
func GetPrice(client *binance_connector.Client, symbol string) (float64, error) {
	p, err := client.NewTickerPriceService().
		Symbol(symbol).Do(context.Background())
	if err != nil {
		return 0.0, fmt.Errorf("price: could not get price: %w", err)
	}
	price, err := strconv.ParseFloat(p.Price, 64)
	if err != nil {
		return 0.0, fmt.Errorf("price: could not convert price to float: %w", err)
	}

	if price > 0 {
		return price, nil
	}
	return 0.0, fmt.Errorf("price: could not get price: %w", err)
}

func GetAllTickerPrices(client *binance_connector.Client) (map[string]float64, error) {
	resp, err := httpClient.Get(BaseURL + "/api/v3/ticker/price")
	if err != nil {
		return nil, fmt.Errorf("price: could not get all prices: %w", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("price: read all prices: %w", err)
	}
	var prices []struct {
		Symbol string `json:"symbol"`
		Price  string `json:"price"`
	}
	if err := json.Unmarshal(body, &prices); err != nil {
		return nil, fmt.Errorf("price: decode all prices: %w", err)
	}
	out := make(map[string]float64, len(prices))
	for _, p := range prices {
		price, err := strconv.ParseFloat(p.Price, 64)
		if err != nil {
			continue
		}
		out[p.Symbol] = price
	}
	return out, nil
}

// PrintPrice prints the current ticker price with color formatting
func PrintPrice(writer io.Writer, ticker string, price, prevPrice float64, round uint) {
	red := color.New(color.FgHiRed, color.Bold).SprintFunc()
	green := color.New(color.FgHiGreen, color.Bold).SprintFunc()
	yellow := color.New(color.FgHiYellow, color.Bold).SprintFunc()
	white := color.New(color.FgHiWhite, color.Bold).SprintFunc()

	scoin, dcoin, found := strings.Cut(ticker, "/")
	if !found {
		log.Fatal("ticker malformed, \"/\" is missing ")
	}

	now := time.Now().Format("02/01/2006 15:04:05")
	switch {
	case price < prevPrice:
		fmt.Fprintf(writer, "%s %s PRICE is %s %s\n",
			now, yellow(scoin), red(strconv.FormatFloat(price, 'f', int(round), 64)), dcoin)
	case price > prevPrice:
		fmt.Fprintf(writer, "%s %s PRICE is %s %s\n",
			now, yellow(scoin), green(strconv.FormatFloat(price, 'f', int(round), 64)), dcoin)
	default:
		fmt.Fprintf(writer, "%s %s PRICE is %s %s\n",
			now, yellow(scoin), white(strconv.FormatFloat(price, 'f', int(round), 64)), dcoin)
	}
}

// GetHistoricalPrices retrieves closing prices for a period
func GetHistoricalPrices(client *binance_connector.Client, symbol, interval string, period int) ([]float64, error) {
	klines, err := client.NewKlinesService().Symbol(symbol).
		Interval(interval).
		Limit(period).
		Do(context.Background())
	if err != nil {
		return nil, err
	}

	var prices []float64
	for _, k := range klines {
		price, err := strconv.ParseFloat(k.Close, 64)
		if err != nil {
			return nil, err
		}
		prices = append(prices, price)
	}
	return prices, nil
}

// GetTendency determines market tendency (up/down) using DEMA(9) vs EMA(period).
// Kept for backward compatibility; new callers should prefer GetTendencyParams.
func GetTendency(client *binance_connector.Client, ticker, interval string, period int) (string, error) {
	t, err := GetTendencyParams(client, ticker, interval, period, 9, period, 1)
	if err != nil {
		return "", err
	}
	// Preserve historic behavior: never return "flat" from this entry point.
	if t == "flat" {
		return "up", nil
	}
	return t, nil
}

// GetTendencyParams determines market tendency comparing a fast DEMA vs a slow EMA on
// the requested interval. It fetches `frames` candles, computes DEMA(fastLen) and
// EMA(slowLen), and requires the last `confirmBars` bars to all agree on the same side
// of the crossover. Returns "up", "down", or "flat" when the signal is unconfirmed.
func GetTendencyParams(client *binance_connector.Client, ticker, interval string, frames, fastLen, slowLen, confirmBars int) (string, error) {
	if frames <= 0 {
		return "", fmt.Errorf("GetTendencyParams: frames must be > 0")
	}
	if fastLen <= 0 {
		fastLen = 9
	}
	if slowLen <= 0 {
		slowLen = frames
	}
	if confirmBars <= 0 {
		confirmBars = 1
	}

	hp, err := GetHistoricalPrices(client, ticker, interval, frames)
	if err != nil {
		return "", err
	}
	return TendencyFromCloses(hp, fastLen, slowLen, confirmBars), nil
}

// TendencyFromCloses is the decision behind GetTendencyParams, shared with the
// backtester.
func TendencyFromCloses(hp []float64, fastLen, slowLen, confirmBars int) string {
	dema := indicator.CalculateDEMA(hp, fastLen)
	ema, emaErr := indicator.CalculateEMA(hp, slowLen)
	if emaErr != nil || len(ema) == 0 || len(dema) == 0 {
		// Not enough data to evaluate — treat as unconfirmed rather than guessing.
		return "flat"
	}

	n := len(dema)
	if len(ema) < n {
		n = len(ema)
	}
	if confirmBars > n {
		confirmBars = n
	}

	up, down := true, true
	for i := n - confirmBars; i < n; i++ {
		if dema[i] <= ema[i] {
			up = false
		}
		if dema[i] >= ema[i] {
			down = false
		}
	}
	switch {
	case up:
		return "up"
	case down:
		return "down"
	default:
		return "flat"
	}
}

// OHLCV stores full candlestick data
type OHLCV struct {
	OpenTimes []int64 // candle open times in Unix milliseconds
	Opens     []float64
	Highs     []float64
	Lows      []float64
	Closes    []float64
	Volumes   []float64
}

// Slice returns the candles in [from, to) without copying the data. Series that
// are absent stay empty.
func (o *OHLCV) Slice(from, to int) *OHLCV {
	cut := func(s []float64) []float64 {
		if to > len(s) {
			return s
		}
		return s[from:to]
	}
	out := &OHLCV{Opens: cut(o.Opens), Highs: cut(o.Highs), Lows: cut(o.Lows), Closes: cut(o.Closes), Volumes: cut(o.Volumes)}
	if to <= len(o.OpenTimes) {
		out.OpenTimes = o.OpenTimes[from:to]
	}
	return out
}

func (o *OHLCV) append(k *binance_connector.KlinesResponse) error {
	for _, field := range []struct {
		name string
		raw  string
		dst  *[]float64
	}{
		{"open", k.Open, &o.Opens}, {"high", k.High, &o.Highs}, {"low", k.Low, &o.Lows},
		{"close", k.Close, &o.Closes}, {"volume", k.Volume, &o.Volumes},
	} {
		v, err := strconv.ParseFloat(field.raw, 64)
		if err != nil {
			return fmt.Errorf("price: could not convert %s to float: %w", field.name, err)
		}
		*field.dst = append(*field.dst, v)
	}
	o.OpenTimes = append(o.OpenTimes, int64(k.OpenTime))
	return nil
}

// GetHistoricalOHLCV retrieves full OHLCV candlestick data for a period. The
// last candle is still forming.
func GetHistoricalOHLCV(client *binance_connector.Client, symbol, interval string, period int) (*OHLCV, error) {
	klines, err := client.NewKlinesService().Symbol(symbol).
		Interval(interval).
		Limit(period).
		Do(context.Background())
	if err != nil {
		return nil, err
	}
	ohlcv := &OHLCV{}
	for _, k := range klines {
		if err := ohlcv.append(k); err != nil {
			return nil, err
		}
	}
	return ohlcv, nil
}

const maxKlinesPerRequest = 1000

// GetClosedAndForming returns `period` closed candles plus the candle still
// forming, whose close is the current price. Decisions taken on closed candles
// do not repaint and match what a backtest sees.
func GetClosedAndForming(client *binance_connector.Client, symbol, interval string, period int) (closed, forming *OHLCV, err error) {
	limit := period + 1
	if limit > maxKlinesPerRequest {
		limit = maxKlinesPerRequest
	}
	all, err := GetHistoricalOHLCV(client, symbol, interval, limit)
	if err != nil {
		return nil, nil, err
	}
	n := len(all.Closes)
	if n < 3 {
		return nil, nil, fmt.Errorf("price: only %d candles available for %s %s", n, symbol, interval)
	}
	return all.Slice(0, n-1), all.Slice(n-1, n), nil
}

// GetOHLCVRange downloads every closed candle opened in [start, end), a page at
// a time with bounded concurrency.
func GetOHLCVRange(client *binance_connector.Client, symbol, interval string, start, end time.Time) (*OHLCV, error) {
	step, err := IntervalDuration(interval)
	if err != nil {
		return nil, err
	}
	stepMs := step.Milliseconds()
	from := (start.UnixMilli() + stepMs - 1) / stepMs * stepMs
	to := end.UnixMilli() / stepMs * stepMs // excludes the forming candle
	if from >= to {
		return nil, fmt.Errorf("price: empty range for %s %s", symbol, interval)
	}
	span := stepMs * maxKlinesPerRequest
	pages := make([][]*binance_connector.KlinesResponse, (to-from+span-1)/span)
	errs := make([]error, len(pages))
	slots := make(chan struct{}, 6)
	var wg sync.WaitGroup
	for i := range pages {
		wg.Add(1)
		slots <- struct{}{}
		go func() {
			defer func() { <-slots; wg.Done() }()
			pageStart := from + int64(i)*span
			pageEnd := min(pageStart+span, to) - 1
			for attempt := 0; attempt < 4; attempt++ {
				time.Sleep(time.Duration(attempt) * time.Second)
				pages[i], errs[i] = client.NewKlinesService().Symbol(symbol).Interval(interval).
					StartTime(uint64(pageStart)).EndTime(uint64(pageEnd)).
					Limit(maxKlinesPerRequest).Do(context.Background())
				if errs[i] == nil {
					return
				}
			}
		}()
	}
	wg.Wait()
	if err := errors.Join(errs...); err != nil {
		return nil, err
	}
	ohlcv := &OHLCV{}
	for _, page := range pages {
		for _, k := range page {
			if err := ohlcv.append(k); err != nil {
				return nil, err
			}
		}
	}
	return ohlcv, nil
}

// IntervalDuration converts a fixed-length Binance interval (every one but 1M).
func IntervalDuration(interval string) (time.Duration, error) {
	if len(interval) < 2 {
		return 0, fmt.Errorf("price: invalid interval %q", interval)
	}
	n, err := strconv.Atoi(interval[:len(interval)-1])
	units := map[byte]time.Duration{'s': time.Second, 'm': time.Minute, 'h': time.Hour, 'd': 24 * time.Hour, 'w': 7 * 24 * time.Hour}
	unit, ok := units[interval[len(interval)-1]]
	if err != nil || n <= 0 || !ok {
		return 0, fmt.Errorf("price: interval %q has no fixed duration", interval)
	}
	return time.Duration(n) * unit, nil
}
