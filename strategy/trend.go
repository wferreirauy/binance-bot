package strategy

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"

	"github.com/wferreirauy/binance-bot/config"
	"github.com/wferreirauy/binance-bot/exchange"
	"github.com/wferreirauy/binance-bot/storage"
)

// trendState is everything trend-trade must remember across restarts. A position
// can last weeks, so losing it would leave BTC without a stop.
type trendState struct {
	Symbol     string  `json:"symbol"`
	Live       bool    `json:"live"`
	Capital    float64 `json:"capital"` // quote assigned at the start
	Cash       float64 `json:"cash"`    // quote not invested
	Qty        float64 `json:"qty"`     // base held by the strategy
	Entry      float64 `json:"entry"`
	Highest    float64 `json:"highest"`
	EntryAt    int64   `json:"entry_at"`    // Unix ms
	LastCandle int64   `json:"last_candle"` // open time of the last candle acted upon
	Trades     int     `json:"trades"`

	Pending *pendingOrder `json:"pending,omitempty"`
	Stop    *restingStop  `json:"stop,omitempty"` // live only
}

// restingStop is the STOP_LOSS order that protects the position on Binance. Like
// pendingOrder, it is saved before being sent.
type restingStop struct {
	ClientID string  `json:"client_id"`
	Price    float64 `json:"price"`
	Qty      float64 `json:"qty"`
	SentAt   int64   `json:"sent_at"`
}

// pendingOrder is saved before the order is sent. If the process dies in between,
// the next start asks Binance what happened instead of guessing.
type pendingOrder struct {
	ClientID string  `json:"client_id"`
	Side     string  `json:"side"`
	Qty      float64 `json:"qty"`
	Reason   string  `json:"reason"`
	SentAt   int64   `json:"sent_at"`
}

type trendTrader struct {
	cfg    *config.Config
	params config.TrendConfig
	ticker string
	step   time.Duration
	path   string
	state  trendState
	log    io.Writer
	now    func() time.Time
	lastSt string
}

// trendRunner is one side of the strategy.
type trendRunner interface {
	tick() error
	stopped() // logs what stays open
	logf(format string, args ...any)
}

// TrendOptions chooses the side and where orders go. By default they are simulated.
type TrendOptions struct {
	Side    string // long or short
	Live    bool   // real spot orders, long only
	Testnet bool   // Binance futures testnet orders, short only
}

// TrendTrade runs the trend-following strategy until interrupted.
func TrendTrade(configFile, symbol string, capital float64, opts TrendOptions) error {
	side, live := opts.Side, opts.Live
	if side != "long" && side != "short" {
		return fmt.Errorf("invalid --side %q, expected long or short", side)
	}
	if side == "short" && live {
		return fmt.Errorf("--side short cannot use --live: this version sends futures orders only to the testnet (--testnet)")
	}
	if side == "long" && opts.Testnet {
		return fmt.Errorf("--testnet is only for --side short")
	}
	var c config.Config
	cfg, err := c.Read(configFile)
	if err != nil {
		return err
	}
	if cfg.BaseURL != "" {
		exchange.BaseURL = cfg.BaseURL
	}
	if !regexp.MustCompile(`^[0-9A-Z]{1,8}/[0-9A-Z]{2,8}$`).MatchString(symbol) {
		return fmt.Errorf("invalid ticker %q, expected a format like BTC/USDT", symbol)
	}
	if live && (exchange.APIKey == "" || exchange.SecretKey == "") {
		return fmt.Errorf("--live needs BINANCE_API_KEY and BINANCE_SECRET_KEY")
	}
	logFile, err := os.OpenFile("binance-bot.log", os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return fmt.Errorf("trend: open log: %w", err)
	}
	defer logFile.Close()
	out := io.MultiWriter(os.Stdout, logFile)
	var t trendRunner
	if side == "short" {
		var testnet *exchange.FuturesTestnet
		if opts.Testnet {
			if testnet, err = exchange.NewFuturesTestnet(); err != nil {
				return err
			}
		}
		t, err = newShortTrader(cfg, symbol, capital, testnet, out)
	} else {
		t, err = newTrendTrader(cfg, symbol, capital, live, out)
	}
	if err != nil {
		return err
	}

	stop := make(chan os.Signal, 1)
	signal.Notify(stop, os.Interrupt, syscall.SIGTERM)
	refresh := time.Duration(max(cfg.RefreshInterval, 1)) * time.Second
	ticker := time.NewTicker(refresh)
	defer ticker.Stop()
	for {
		if err := t.tick(); err != nil {
			t.logf("ERROR %v — retrying in %s", err, refresh)
		}
		select {
		case <-stop:
			t.stopped()
			return nil
		case <-ticker.C:
		}
	}
}

func (t *trendTrader) stopped() {
	switch st := t.state; {
	case st.Qty > 0 && st.Stop != nil:
		t.logf("Stopped with %.8f open: the stop at %.2f stays active on Binance, but it will not rise until the bot runs again", st.Qty, st.Stop.Price)
	case st.Qty > 0 && st.Live:
		t.logf("WARNING: stopped with %.8f open and NO stop on Binance", st.Qty)
	}
}

func newTrendTrader(cfg *config.Config, symbol string, capital float64, live bool, log io.Writer) (*trendTrader, error) {
	p := cfg.TrendParams()
	if err := errors.Join(p.Validate()...); err != nil {
		return nil, err
	}
	step, err := exchange.IntervalDuration(p.Interval)
	if err != nil {
		return nil, err
	}
	store, err := storage.New(cfg.DataDir)
	if err != nil {
		return nil, err
	}
	mode := "paper"
	if live {
		mode = "live"
	}
	ticker := strings.ReplaceAll(symbol, "/", "")
	t := &trendTrader{
		cfg: cfg, params: p, ticker: ticker, step: step, log: log, now: time.Now,
		path: filepath.Join(store.Dir(), fmt.Sprintf("trend-%s-%s.json", ticker, mode)),
	}
	data, err := os.ReadFile(t.path)
	switch {
	case err == nil:
		if err := json.Unmarshal(data, &t.state); err != nil {
			return nil, fmt.Errorf("trend: %s is corrupt; fix or remove it: %w", t.path, err)
		}
		t.logf("Resuming %s %s: cash %.2f, holding %.8f (entry %.2f). --capital is ignored; delete %s to start over", mode, symbol, t.state.Cash, t.state.Qty, t.state.Entry, t.path)
	case errors.Is(err, os.ErrNotExist):
		if capital <= 0 {
			return nil, fmt.Errorf("--capital must be greater than 0")
		}
		t.state = trendState{Symbol: ticker, Live: live, Capital: capital, Cash: capital}
		if err := t.save(); err != nil {
			return nil, err
		}
		t.logf("Starting %s %s with %.2f", mode, symbol, capital)
	default:
		return nil, err
	}
	return t, nil
}

func (t *trendTrader) logf(format string, args ...any) {
	fmt.Fprintf(t.log, "%s [TREND] %s\n", t.now().Format("2006-01-02 15:04:05"), fmt.Sprintf(format, args...))
}

// save replaces the state file atomically so a crash cannot truncate it.
func (t *trendTrader) save() error {
	return saveState(t.path, t.state)
}

func saveState(path string, state any) error {
	data, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, append(data, '\n'), 0o600); err != nil {
		return fmt.Errorf("trend: save state: %w", err)
	}
	return os.Rename(tmp, path)
}

// tick runs one iteration: settle anything pending, notice a stop that Binance
// executed, check the stop level, and act once on each newly closed candle.
func (t *trendTrader) tick() error {
	if t.state.Pending != nil {
		if err := t.settlePending(); err != nil {
			return err
		}
	}
	if err := t.syncStop(); err != nil {
		return err
	}
	closed, forming, err := exchange.GetClosedAndForming(exchange.NewClient(), t.ticker, t.params.Interval, t.params.WindowBars())
	if err != nil {
		return err
	}
	sig, err := computeTrendSignals(closed, t.params)
	if err != nil {
		return err
	}
	actErr := t.act(sig, closed, forming.Closes[0])
	// Whatever happened above, an open position must not be left without its stop.
	return errors.Join(actErr, t.protect(sig))
}

func (t *trendTrader) act(sig *trendSignals, closed *exchange.OHLCV, price float64) error {
	candle := closed.OpenTimes[len(closed.OpenTimes)-1]
	st := &t.state

	if st.Qty > 0 {
		// The level moves once per closed candle, exactly as in the backtest.
		// Those candles also cover any time the bot was off.
		st.Highest = t.highestSince(closed)
		if stop := trendStop(st.Highest, sig.ATR, t.params); price <= stop {
			// Normally Binance already sold; this covers a missing or lower order.
			return t.sell(price, fmt.Sprintf("atr-stop %.2f", stop))
		}
	}
	t.status(sig, price)
	if candle == st.LastCandle {
		return nil
	}

	switch {
	case st.Qty > 0 && sig.Exit:
		if err := t.sell(price, "channel-exit"); err != nil {
			return err // LastCandle is unchanged, so the exit is retried
		}
	case st.Qty == 0 && sig.Enter:
		closedAt := time.UnixMilli(candle).Add(t.step)
		if age := t.now().Sub(closedAt); age > t.step/4 {
			// The tested entry is the open right after the breakout; joining hours
			// late is a different trade.
			t.logf("Breakout %s ago is stale; waiting for a new signal", age.Round(time.Minute))
		} else if err := t.buy(price, sig); err != nil {
			return err
		}
	}
	st.LastCandle = candle
	return t.save()
}

// syncStop looks up the resting stop and books it if Binance executed it.
func (t *trendTrader) syncStop() error {
	stop := t.state.Stop
	if stop == nil {
		return nil
	}
	order, err := exchange.FindOrderByClientID(t.ticker, stop.ClientID)
	if err != nil {
		return fmt.Errorf("trend: look up the stop: %w", err)
	}
	if order == nil {
		if t.now().Sub(time.UnixMilli(stop.SentAt)) < time.Minute {
			return fmt.Errorf("trend: stop %s not visible yet", stop.ClientID)
		}
		t.logf("The stop never reached Binance; placing it again")
		t.state.Stop = nil
		return t.save()
	}
	if !exchange.IsFinalStatus(order.Status) {
		return nil
	}
	fill, err := exchange.GetOrderFill(t.ticker, order.OrderId, "SELL")
	if err != nil {
		return err
	}
	if fill.Qty <= 0 {
		if order.Status == "FILLED" {
			return fmt.Errorf("trend: trades of stop #%d not available yet", order.OrderId)
		}
		t.logf("Stop #%d is %s on Binance; placing it again if the position is still open", order.OrderId, order.Status)
		t.state.Stop = nil
		return t.save()
	}
	t.state.Stop = nil
	return t.apply("SELL", fill, fmt.Sprintf("atr-stop %.2f on Binance", stop.Price), order.OrderId)
}

// cancelStop frees the BTC locked by the stop. The stop may execute while the
// cancel travels, so its final state is always read back and booked.
func (t *trendTrader) cancelStop() error {
	if t.state.Stop == nil {
		return nil
	}
	order, err := exchange.FindOrderByClientID(t.ticker, t.state.Stop.ClientID)
	if err != nil {
		return fmt.Errorf("trend: look up the stop: %w", err)
	}
	var cancelErr error
	if order != nil && !exchange.IsFinalStatus(order.Status) {
		cancelErr = exchange.CancelOrder(t.ticker, order.OrderId)
	}
	if err := t.syncStop(); err != nil {
		return errors.Join(cancelErr, err)
	}
	if t.state.Stop != nil {
		return errors.Join(fmt.Errorf("trend: the stop is still active"), cancelErr)
	}
	return nil
}

// protect keeps one stop on Binance at the current level for the whole position.
func (t *trendTrader) protect(sig *trendSignals) error {
	st := &t.state
	if !st.Live || st.Qty <= 0 || st.Pending != nil {
		return nil
	}
	filters, err := exchange.GetSymbolFilters(t.ticker)
	if err != nil {
		return err
	}
	level := exchange.RoundPriceDown(trendStop(st.Highest, sig.ATR, t.params), filters)
	if level <= 0 {
		return fmt.Errorf("trend: volatility leaves no valid stop level; the position has no stop on Binance")
	}
	if st.Stop != nil && math.Abs(st.Stop.Price-level) < math.Max(filters.TickSize, 1e-8)/2 {
		return nil
	}
	if err := t.cancelStop(); err != nil {
		return err
	}
	if st.Qty <= 0 {
		return nil // the old stop executed while it was being replaced
	}
	free, err := exchange.GetBalance(filters.BaseAsset)
	if err != nil {
		return err
	}
	qty := exchange.AdjustQuantityDown(math.Min(st.Qty, free), level, filters, 8)
	if qty <= 0 {
		return fmt.Errorf("trend: only %.8f %s free, cannot place the stop on Binance; if you sold it yourself, delete %s", free, filters.BaseAsset, t.path)
	}
	st.Stop = &restingStop{ClientID: exchange.NewClientOrderID(), Price: level, Qty: qty, SentAt: t.now().UnixMilli()}
	if err := t.save(); err != nil {
		st.Stop = nil
		return err
	}
	if _, err := exchange.SubmitStopLossSell(t.ticker, qty, level, st.Stop.ClientID); err != nil {
		if errors.Is(err, exchange.ErrOrderStateUnknown) {
			return err // looked up on the next tick
		}
		st.Stop = nil
		return errors.Join(fmt.Errorf("trend: Binance rejected the stop at %.2f; only the bot protects the position: %w", level, err), t.save())
	}
	t.logf("Stop active on Binance: sell %.8f at %.2f", qty, level)
	return nil
}

func (t *trendTrader) highestSince(closed *exchange.OHLCV) float64 {
	highest := math.Max(t.state.Highest, t.state.Entry)
	for i, openedAt := range closed.OpenTimes {
		// Includes the candle in which the entry happened, as the backtest does.
		if openedAt+t.step.Milliseconds() > t.state.EntryAt {
			highest = math.Max(highest, closed.Highs[i])
		}
	}
	return highest
}

// status logs the situation when it changes, not on every poll.
func (t *trendTrader) status(sig *trendSignals, price float64) {
	st := t.state
	line := fmt.Sprintf("FLAT, waiting for a %s close above %.2f", t.params.Interval, sig.EntryLevel)
	if st.Qty > 0 {
		line = fmt.Sprintf("LONG %.8f from %.2f, stop %.2f, channel exit %.2f", st.Qty, st.Entry, trendStop(st.Highest, sig.ATR, t.params), sig.ExitLevel)
	}
	if line == t.lastSt {
		return
	}
	t.lastSt = line
	equity := st.Cash + st.Qty*price
	t.logf("%s | price %.2f | equity %.2f (%+.2f%%) | volatility %.0f%% -> size %.0f%%", line, price, equity, (equity/st.Capital-1)*100, sig.AnnualVol, sig.Fraction*100)
}

func (t *trendTrader) feePct() float64 {
	if t.cfg.Fees.DefaultTakerPct > 0 {
		return t.cfg.Fees.DefaultTakerPct
	}
	return 0.1
}

func (t *trendTrader) buy(price float64, sig *trendSignals) error {
	filters, err := exchange.GetSymbolFilters(t.ticker)
	if err != nil {
		return err
	}
	budget := t.state.Cash * sig.Fraction
	if t.state.Live {
		free, err := exchange.GetBalance(filters.QuoteAsset)
		if err != nil {
			return err
		}
		budget = math.Min(budget, free)
	}
	// 0.2% of headroom so price drift cannot make a full-size order bounce.
	qty := exchange.AdjustQuantityDown(budget*0.998/price, price, filters, 8)
	if qty <= 0 {
		t.logf("Entry skipped: %.2f %s is below the exchange minimum", budget, filters.QuoteAsset)
		return nil
	}
	return t.submit("BUY", qty, price, fmt.Sprintf("breakout above %.2f", sig.EntryLevel))
}

func (t *trendTrader) sell(price float64, reason string) error {
	if err := t.cancelStop(); err != nil {
		return err
	}
	if t.state.Qty <= 0 {
		return nil // the stop executed first
	}
	filters, err := exchange.GetSymbolFilters(t.ticker)
	if err != nil {
		return err
	}
	qty := t.state.Qty
	if t.state.Live {
		free, err := exchange.GetBalance(filters.BaseAsset)
		if err != nil {
			return err
		}
		qty = math.Min(qty, free)
	}
	qty = exchange.AdjustQuantityDown(qty, price, filters, 8)
	if qty <= 0 {
		return fmt.Errorf("trend: cannot sell %.8f %s (%s): the free balance is below the exchange minimum; if you sold it yourself, delete %s",
			t.state.Qty, filters.BaseAsset, reason, t.path)
	}
	return t.submit("SELL", qty, price, reason)
}

func (t *trendTrader) submit(side string, qty, price float64, reason string) error {
	if !t.state.Live {
		fee, slip := t.feePct()/100, defaultSlippagePct/100
		fill := exchange.OrderFill{Qty: qty}
		if side == "BUY" {
			fill.Quote = qty * price * (1 + slip)
			fill.NetQty, fill.NetQuote = qty*(1-fee), fill.Quote
		} else {
			fill.Quote = qty * price * (1 - slip)
			fill.NetQty, fill.NetQuote = qty, fill.Quote*(1-fee)
		}
		return t.apply(side, fill, reason, 0)
	}
	t.state.Pending = &pendingOrder{ClientID: exchange.NewClientOrderID(), Side: side, Qty: qty, Reason: reason, SentAt: t.now().UnixMilli()}
	if err := t.save(); err != nil {
		t.state.Pending = nil
		return err // never trade without a durable record
	}
	if _, err := exchange.SubmitMarketOrder(t.ticker, side, qty, t.state.Pending.ClientID); err != nil {
		if errors.Is(err, exchange.ErrOrderStateUnknown) {
			return err // stays pending and is looked up on the next tick
		}
		t.state.Pending = nil
		return errors.Join(err, t.save())
	}
	return t.settlePending()
}

// settlePending turns the pending order into its real result.
func (t *trendTrader) settlePending() error {
	p := t.state.Pending
	order, err := exchange.FindOrderByClientID(t.ticker, p.ClientID)
	if err != nil {
		return fmt.Errorf("trend: look up pending %s: %w", p.Side, err)
	}
	if order == nil {
		if t.now().Sub(time.UnixMilli(p.SentAt)) < time.Minute {
			return fmt.Errorf("trend: %s order %s not visible yet", p.Side, p.ClientID)
		}
		t.logf("Pending %s never reached Binance; discarding it", p.Side)
		t.state.Pending = nil
		return t.save()
	}
	if !exchange.IsFinalStatus(order.Status) {
		return fmt.Errorf("trend: order #%d is still %s", order.OrderId, order.Status)
	}
	fill, err := exchange.GetOrderFill(t.ticker, order.OrderId, p.Side)
	if err != nil {
		return err
	}
	if fill.Qty <= 0 {
		if order.Status == "FILLED" {
			return fmt.Errorf("trend: trades of order #%d not available yet", order.OrderId)
		}
		t.logf("Order #%d ended %s without fills", order.OrderId, order.Status)
		t.state.Pending = nil
		return t.save()
	}
	return t.apply(p.Side, fill, p.Reason, order.OrderId)
}

// apply updates the books with an executed order.
func (t *trendTrader) apply(side string, fill exchange.OrderFill, reason string, orderID int64) error {
	st := &t.state
	st.Pending = nil
	if side == "BUY" {
		st.Cash -= fill.NetQuote
		st.Qty += fill.NetQty
		st.Entry, st.Highest, st.EntryAt = fill.AvgPrice(), fill.AvgPrice(), t.now().UnixMilli()
		t.logf("BUY %.8f @ %.2f (%s)", fill.Qty, fill.AvgPrice(), reason)
	} else {
		st.Cash += fill.NetQuote
		st.Qty -= fill.Qty
		st.Trades++
		t.logf("SELL %.8f @ %.2f (%s) | %+.2f%% on entry | equity %.2f", fill.Qty, fill.AvgPrice(), reason, (fill.AvgPrice()/st.Entry-1)*100, st.Cash)
		filters, err := exchange.GetSymbolFilters(t.ticker)
		if err == nil && exchange.AdjustQuantityDown(st.Qty, fill.AvgPrice(), filters, 8) <= 0 {
			st.Qty, st.Entry, st.Highest, st.EntryAt = 0, 0, 0, 0 // only dust is left
		}
	}
	status := "PAPER"
	if st.Live {
		status = "FILLED"
	}
	recordTrade(t.cfg, storage.TradeRecord{
		Time: t.now(), Symbol: t.ticker, Side: side, OrderID: orderID, Status: status, Quantity: fill.Qty,
		Price: fill.AvgPrice(), QuoteQuantity: fill.Quote, ExecutedQty: fill.Qty, Reason: reason, Mode: "trend", Operation: st.Trades + 1,
	})
	return t.save()
}
