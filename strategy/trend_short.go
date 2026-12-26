package strategy

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/wferreirauy/binance-bot/config"
	"github.com/wferreirauy/binance-bot/exchange"
	"github.com/wferreirauy/binance-bot/storage"
)

// Funding settles every few hours; asking on every poll would waste API weight.
const fundingCheckEvery = 5 * time.Minute

// shortState is what the short side remembers across restarts.
type shortState struct {
	Symbol     string  `json:"symbol"`
	Capital    float64 `json:"capital"`
	Cash       float64 `json:"cash"` // includes the proceeds of an open short
	Qty        float64 `json:"qty"`  // base sold short, positive
	Entry      float64 `json:"entry"`
	Lowest     float64 `json:"lowest"`
	EntryAt    int64   `json:"entry_at"`     // Unix ms
	FundedTo   int64   `json:"funded_to"`    // time of the last settlement booked, Unix ms
	Funding    float64 `json:"funding"`      // received so far, all trades
	EntryCash  float64 `json:"entry_equity"` // equity before the open trade
	LastCandle int64   `json:"last_candle"`
	Trades     int     `json:"trades"`

	Pending *pendingOrder `json:"pending,omitempty"` // testnet only
	Stop    *restingStop  `json:"stop,omitempty"`    // testnet only
}

// shortTrader shorts the USDⓈ-M perpetual. Without testnet it simulates every
// order from real prices and funding; with it, orders go to Binance's testnet.
type shortTrader struct {
	cfg    *config.Config
	params config.TrendConfig
	ticker string
	step   time.Duration
	path   string
	state  shortState
	log    io.Writer
	now    func() time.Time
	lastSt string

	fundingCheck time.Time
	testnet      *exchange.FuturesTestnet // nil → simulated
}

func newShortTrader(cfg *config.Config, symbol string, capital float64, testnet *exchange.FuturesTestnet, log io.Writer) (*shortTrader, error) {
	p := cfg.TrendParams()
	if err := errors.Join(p.Validate()...); err != nil {
		return nil, err
	}
	step, err := exchange.IntervalDuration(p.Interval)
	if err != nil {
		return nil, err
	}
	if err := p.ValidateShort(step); err != nil {
		return nil, err
	}
	store, err := storage.New(cfg.DataDir)
	if err != nil {
		return nil, err
	}
	mode := "paper"
	if testnet != nil {
		mode = "testnet"
	}
	ticker := strings.ReplaceAll(symbol, "/", "")
	t := &shortTrader{
		testnet: testnet, cfg: cfg, params: p, ticker: ticker, step: step, log: log, now: time.Now,
		path: filepath.Join(store.Dir(), fmt.Sprintf("trend-%s-short-%s.json", ticker, mode)),
	}
	data, err := os.ReadFile(t.path)
	switch {
	case err == nil:
		if err := json.Unmarshal(data, &t.state); err != nil {
			return nil, fmt.Errorf("trend: %s is corrupt; fix or remove it: %w", t.path, err)
		}
		t.logf("Resuming %s %s: cash %.2f, short %.8f (entry %.2f). --capital is ignored; delete %s to start over", mode, symbol, t.state.Cash, t.state.Qty, t.state.Entry, t.path)
	case errors.Is(err, os.ErrNotExist):
		if capital <= 0 {
			return nil, fmt.Errorf("--capital must be greater than 0")
		}
		t.state = shortState{Symbol: ticker, Capital: capital, Cash: capital}
		if err := t.save(); err != nil {
			return nil, err
		}
		t.logf("Starting %s %s with %.2f", mode, symbol, capital)
	default:
		return nil, err
	}
	return t, nil
}

func (t *shortTrader) logf(format string, args ...any) {
	fmt.Fprintf(t.log, "%s [TREND-SHORT] %s\n", t.now().Format("2006-01-02 15:04:05"), fmt.Sprintf(format, args...))
}

func (t *shortTrader) save() error { return saveState(t.path, t.state) }

func (t *shortTrader) stopped() {
	switch st := t.state; {
	case st.Qty > 0 && st.Stop != nil:
		t.logf("Stopped with a testnet short of %.8f open: its stop at %.2f stays active, but it will not follow the price until the bot runs again", st.Qty, st.Stop.Price)
	case st.Qty > 0 && t.testnet != nil:
		t.logf("WARNING: stopped with a testnet short of %.8f open and NO stop on Binance", st.Qty)
	case st.Qty > 0:
		t.logf("Stopped with a simulated short of %.8f open; its stop is not checked until the bot runs again", t.state.Qty)
	}
}

// tick mirrors trendTrader.tick: check the stop, then act once per closed candle.
func (t *shortTrader) tick() error {
	if t.state.Pending != nil {
		if err := t.settlePending(); err != nil {
			return err
		}
	}
	if err := t.syncStop(); err != nil {
		return err
	}
	closed, forming, err := exchange.GetFuturesClosedAndForming(t.ticker, t.params.Interval, t.params.ShortWindowBars(t.step))
	if err != nil {
		return err
	}
	sig, err := computeShortSignals(closed, t.params, t.step)
	if err != nil {
		return err
	}
	actErr := t.act(sig, closed, forming.Closes[0])
	// Whatever happened above, an open position must not be left without its stop.
	return errors.Join(actErr, t.protect(shortStop(t.state.Lowest, sig.ATR, t.params), forming.Closes[0]))
}

func (t *shortTrader) act(sig *trendSignals, closed *exchange.OHLCV, price float64) error {
	candle := closed.OpenTimes[len(closed.OpenTimes)-1]
	st := &t.state

	if st.Qty > 0 {
		if t.now().Sub(t.fundingCheck) >= fundingCheckEvery {
			if err := t.settleFunding(price); err != nil {
				return err
			}
		}
		st.Lowest = t.lowestSince(closed)
		if stop := shortStop(st.Lowest, sig.ATR, t.params); price >= stop {
			return t.cover(price, fmt.Sprintf("atr-stop %.2f", stop))
		}
	}
	t.status(sig, price)
	if candle == st.LastCandle {
		return nil
	}

	switch {
	case st.Qty > 0 && sig.Exit:
		if err := t.cover(price, "channel-exit"); err != nil {
			return err
		}
	case st.Qty == 0 && sig.Enter:
		closedAt := time.UnixMilli(candle).Add(t.step)
		if age := t.now().Sub(closedAt); age > t.step/4 {
			t.logf("Breakdown %s ago is stale; waiting for a new signal", age.Round(time.Minute))
		} else if err := t.short(price, sig); err != nil {
			return err
		}
	}
	st.LastCandle = candle
	return t.save()
}

// settleFunding books every settlement not booked yet. A positive rate is paid
// by longs to shorts.
func (t *shortTrader) settleFunding(price float64) error {
	st := &t.state
	if t.testnet != nil {
		return t.settleTestnetFunding()
	}
	rates, err := exchange.GetFundingRates(t.ticker, time.UnixMilli(st.FundedTo+1), t.now())
	if err != nil {
		return err
	}
	t.fundingCheck = t.now()
	if len(rates) == 0 {
		return nil
	}
	for _, r := range rates {
		mark := r.MarkPrice
		if mark <= 0 {
			mark = price
		}
		got := st.Qty * mark * r.Rate
		st.Cash += got
		st.Funding += got
		st.FundedTo = r.Time
		t.logf("Funding %+.4f%%: %+.4f", r.Rate*100, got)
	}
	return t.save()
}

func (t *shortTrader) lowestSince(closed *exchange.OHLCV) float64 {
	lowest := math.Min(t.state.Lowest, t.state.Entry)
	for i, openedAt := range closed.OpenTimes {
		if openedAt+t.step.Milliseconds() > t.state.EntryAt {
			lowest = math.Min(lowest, closed.Lows[i])
		}
	}
	return lowest
}

func (t *shortTrader) status(sig *trendSignals, price float64) {
	st := t.state
	line := fmt.Sprintf("FLAT, waiting for a %s close below %.2f", t.params.Interval, math.Min(sig.EntryLevel, sig.Regime))
	if st.Qty > 0 {
		line = fmt.Sprintf("SHORT %.8f from %.2f, stop %.2f, channel exit %.2f", st.Qty, st.Entry, shortStop(st.Lowest, sig.ATR, t.params), sig.ExitLevel)
	}
	if line == t.lastSt {
		return
	}
	t.lastSt = line
	equity := st.Cash - st.Qty*price
	t.logf("%s | price %.2f | %d-day average %.2f | equity %.2f (%+.2f%%) | volatility %.0f%% -> size %.0f%%", line, price, t.params.ShortRegimeDays, sig.Regime, equity, (equity/st.Capital-1)*100, sig.AnnualVol, sig.Fraction*100)
}

func (t *shortTrader) short(price float64, sig *trendSignals) error {
	getFilters := exchange.GetFuturesFilters
	if t.testnet != nil {
		getFilters = t.testnet.Filters
	}
	filters, err := getFilters(t.ticker)
	if err != nil {
		return err
	}
	budget := t.state.Cash * sig.Fraction
	if t.testnet != nil {
		if err := t.testnet.Prepare(t.ticker); err != nil {
			return err
		}
		free, err := t.testnet.AvailableBalance(filters.QuoteAsset)
		if err != nil {
			return err
		}
		// At 1x the margin is the whole notional, plus fees and price drift.
		budget = math.Min(budget, free*0.97)
	}
	fill := price * (1 - defaultSlippagePct/100)
	qty := exchange.AdjustQuantityDown(budget/fill, fill, filters, 8)
	if qty <= 0 {
		t.logf("Entry skipped: %.2f %s is below the futures minimum", budget, filters.QuoteAsset)
		return nil
	}
	return t.submit("SELL", qty, price, fmt.Sprintf("breakdown below %.2f", sig.EntryLevel))
}

func (t *shortTrader) cover(price float64, reason string) error {
	if err := t.cancelStop(); err != nil {
		return err
	}
	if t.state.Qty <= 0 {
		return nil // the stop executed first
	}
	if err := t.settleFunding(price); err != nil {
		return err // retried on the next tick
	}
	if err := t.checkPosition(); err != nil {
		return err
	}
	return t.submit("BUY", t.state.Qty, price, reason)
}

func (t *shortTrader) submit(side string, qty, price float64, reason string) error {
	if t.testnet == nil {
		fill := price * (1 - defaultSlippagePct/100)
		if side == "BUY" {
			fill = price * (1 + defaultSlippagePct/100)
		}
		return t.apply(side, qty, qty*fill, qty*fill*t.params.FuturesFeePct/100, reason, 0)
	}
	return t.submitTestnet(side, qty, reason)
}

// apply updates the books with an executed order.
func (t *shortTrader) apply(side string, qty, quote, fee float64, reason string, orderID int64) error {
	st := &t.state
	st.Pending = nil
	avg := quote / qty
	op := st.Trades + 1
	if side == "SELL" {
		now := t.now().UnixMilli()
		st.EntryCash = st.Cash
		st.Cash += quote - fee
		st.Qty, st.Entry, st.Lowest, st.EntryAt, st.FundedTo = qty, avg, avg, now, now
		t.logf("SHORT %.8f @ %.2f (%s)", qty, avg, reason)
	} else {
		st.Cash -= quote + fee
		st.Qty -= qty
		if st.Qty < 1e-9 {
			t.logf("COVER %.8f @ %.2f (%s) | %+.2f%% on equity | equity %.2f", qty, avg, reason, (st.Cash/st.EntryCash-1)*100, st.Cash)
			st.Trades++
			st.Qty, st.Entry, st.Lowest, st.EntryAt, st.FundedTo, st.EntryCash = 0, 0, 0, 0, 0, 0
		} else {
			t.logf("COVER %.8f @ %.2f (%s) | %.8f still open", qty, avg, reason, st.Qty)
		}
	}
	mode, status := "trend-short", "PAPER"
	if t.testnet != nil {
		mode, status = "trend-short-testnet", "FILLED"
	}
	recordTrade(t.cfg, storage.TradeRecord{
		Time: t.now(), Symbol: t.ticker, Side: side, OrderID: orderID, Status: status, Quantity: qty, Price: avg,
		QuoteQuantity: quote, ExecutedQty: qty, Reason: reason, Mode: mode, Operation: op,
	})
	return t.save()
}
