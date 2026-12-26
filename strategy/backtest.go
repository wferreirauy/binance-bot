package strategy

import (
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"os"
	"strings"
	"time"

	"github.com/wferreirauy/binance-bot/config"
	"github.com/wferreirauy/binance-bot/exchange"
	"github.com/wferreirauy/binance-bot/indicator"
	"github.com/wferreirauy/binance-bot/storage"
)

const defaultSlippagePct = 0.05

// BacktestOptions are the per-run settings of a simulation.
type BacktestOptions struct {
	Days       int     // history to replay (0 → 30, or 1825 for trend)
	StopLoss   float64 // percent, as in the trade commands
	TakeProfit float64 // percent, as in the trade commands

	funding []exchange.FundingRate // trend-short only
}

type BacktestTrade struct {
	EntryTime, ExitTime   int64
	EntryPrice, ExitPrice float64
	Quantity              float64
	ReturnPct             float64 // net of fees and slippage, on total equity
	Reason                string
	Short                 bool
}

// PeriodResult compares one calendar year with holding the asset.
type PeriodResult struct {
	Label       string
	ReturnPct   float64
	BuyHoldPct  float64
	Trades      int
	startEquity float64
	startPrice  float64
}

type BacktestResult struct {
	Symbol         string
	Strategy       string
	From, To       time.Time
	Trades         []BacktestTrade
	Wins           int
	Losses         int
	StartBalance   float64
	EndBalance     float64
	ReturnPct      float64
	MaxDrawdownPct float64
	Sharpe         float64 // annualized, from daily returns
	ProfitFactor   float64
	ExposurePct    float64 // share of candles holding a position
	CostsPct       float64 // fees and slippage paid, percent of the starting balance
	FundingPct     float64 // funding received by shorts, percent of the starting balance
	BuyHoldPct     float64
	BuyHoldDDPct   float64
	Periods        []PeriodResult
}

func Backtest(configFile, symbol, strategyName string, opts BacktestOptions) {
	var c config.Config
	cfg, err := c.Read(configFile)
	if err != nil {
		log.Fatal(err)
	}
	if cfg.BaseURL != "" {
		exchange.BaseURL = cfg.BaseURL
	}
	if strategyName == "" {
		strategyName = "classic-bull"
	}
	result, err := RunBacktest(cfg, symbol, strategyName, opts)
	if err != nil {
		log.Fatal(err)
	}
	result.Print(os.Stdout)
	saveBacktestTrades(cfg, result)
}

// RunBacktest downloads the history and replays the strategy on it.
func RunBacktest(cfg *config.Config, symbol, strategyName string, opts BacktestOptions) (*BacktestResult, error) {
	ticker := strings.ReplaceAll(symbol, "/", "")
	interval, warmup := cfg.HistoricalPrices.Interval, 0
	days := opts.Days
	short := strategyName == TrendShortStrategyName
	isTrend := short || strategyName == TrendStrategyName
	if isTrend {
		p := cfg.TrendParams()
		if err := errors.Join(p.Validate()...); err != nil {
			return nil, fmt.Errorf("backtest: invalid config: %w", err)
		}
		interval, warmup = p.Interval, p.WindowBars()
		if days <= 0 {
			days = 1825
		}
	} else {
		if _, err := GetStrategy(strategyName); err != nil {
			return nil, err
		}
		if days <= 0 {
			days = 30
		}
	}
	step, err := exchange.IntervalDuration(interval)
	if err != nil {
		return nil, err
	}
	if !isTrend {
		warmup = percentWarmup(cfg, step)
	}
	end := time.Now()
	start := end.AddDate(0, 0, -days)
	var ohlcv *exchange.OHLCV
	if short {
		p := cfg.TrendParams()
		if err := p.ValidateShort(step); err != nil {
			return nil, fmt.Errorf("backtest: invalid config: %w", err)
		}
		warmup = p.ShortWindowBars(step)
		if opts.funding, err = exchange.GetFundingRates(ticker, start, end); err != nil {
			return nil, fmt.Errorf("backtest: fetch funding: %w", err)
		}
		ohlcv, err = exchange.GetFuturesOHLCVRange(ticker, interval, start.Add(-time.Duration(warmup)*step), end)
	} else {
		ohlcv, err = exchange.GetOHLCVRange(exchange.NewClient(), ticker, interval, start.Add(-time.Duration(warmup)*step), end)
	}
	if err != nil {
		return nil, fmt.Errorf("backtest: fetch OHLCV: %w", err)
	}
	first := 0
	for first < len(ohlcv.OpenTimes) && ohlcv.OpenTimes[first] < start.UnixMilli() {
		first++
	}
	return simulate(cfg, symbol, strategyName, ohlcv, max(first, warmup), step, opts)
}

// percentWarmup is the number of base candles needed before the first decision,
// covering the higher timeframes derived from them.
func percentWarmup(cfg *config.Config, step time.Duration) int {
	bars := max(cfg.HistoricalPrices.Period, 60)
	add := func(interval string, frames int) {
		if d, err := exchange.IntervalDuration(interval); err == nil && d >= step {
			bars = max(bars, (frames+1)*int(d/step))
		}
	}
	tp := cfg.TradingTendencyParams()
	add(tp.Interval, tp.Frames)
	add(cfg.Indicators.Rsi.Interval, cfg.HistoricalPrices.Period)
	if cfg.Tendency.HTFEnabled {
		htp := cfg.HTFTendencyParams()
		add(htp.Interval, htp.Frames)
	}
	return bars + 1
}

// simulate replays candles [first, len) of ohlcv. Signals are read on a candle's
// close and filled at the next open, stops are filled inside the candle, and
// every fill pays fee and slippage.
func simulate(cfg *config.Config, symbol, strategyName string, ohlcv *exchange.OHLCV, first int, step time.Duration, opts BacktestOptions) (*BacktestResult, error) {
	if first < 1 || first >= len(ohlcv.Closes) {
		return nil, fmt.Errorf("backtest: not enough history: %d candles, %d needed for warm-up", len(ohlcv.Closes), first)
	}
	b := newSimBook(cfg, ohlcv, first)
	var err error
	switch strategyName {
	case TrendStrategyName:
		err = b.runTrend(cfg.TrendParams())
	case TrendShortStrategyName:
		err = b.runTrendShort(cfg.TrendParams(), step, opts.funding)
	default:
		err = b.runPercent(symbol, strategyName, step, opts)
	}
	if err != nil {
		return nil, err
	}
	r := b.result(step)
	r.Symbol, r.Strategy = symbol, strategyName
	return r, nil
}

// simBook is the simulated account.
type simBook struct {
	cfg     *config.Config
	o       *exchange.OHLCV
	first   int
	fee     float64 // fraction per fill
	slip    float64 // fraction per fill
	initial float64
	cash    float64
	qty     float64 // negative while short

	open        BacktestTrade
	equityEntry float64
	costs       float64
	funding     float64
	inMarket    int
	trades      []BacktestTrade
	equity      []float64 // at the close of candles first..end
}

func newSimBook(cfg *config.Config, o *exchange.OHLCV, first int) *simBook {
	b := &simBook{cfg: cfg, o: o, first: first, initial: cfg.Backtest.InitialBalance}
	if b.initial <= 0 {
		b.initial = 1000
	}
	b.cash = b.initial
	fee := cfg.Backtest.FeePct
	if fee <= 0 {
		fee = cfg.Fees.DefaultTakerPct
	}
	if fee <= 0 {
		fee = 0.1
	}
	slip := cfg.Backtest.SlippagePct
	if slip <= 0 {
		slip = defaultSlippagePct
	}
	b.fee, b.slip = fee/100, slip/100
	return b
}

func (b *simBook) holding() bool { return b.qty != 0 }

func (b *simBook) buy(i int, price, fraction float64) float64 {
	spend := b.cash * fraction
	fill := price * (1 + b.slip)
	b.equityEntry = b.cash
	b.qty = spend * (1 - b.fee) / fill
	b.costs += spend - b.qty*price
	b.cash -= spend
	b.open = BacktestTrade{EntryTime: b.o.OpenTimes[i], EntryPrice: fill, Quantity: b.qty}
	return fill
}

func (b *simBook) sell(i int, price float64, reason string) {
	fill := price * (1 - b.slip)
	got := b.qty * fill * (1 - b.fee)
	b.costs += b.qty*price - got
	b.cash += got
	b.qty = 0
	t := b.open
	t.ExitTime, t.ExitPrice, t.Reason = b.o.OpenTimes[i], fill, reason
	t.ReturnPct = (b.cash/b.equityEntry - 1) * 100
	b.trades = append(b.trades, t)
}

// short sells a borrowed quantity worth fraction of the equity, never more.
func (b *simBook) short(i int, price, fraction float64) {
	fill := price * (1 - b.slip)
	notional := b.cash * fraction
	b.equityEntry = b.cash
	b.qty = -notional / fill
	b.costs += -b.qty*price - notional*(1-b.fee)
	b.cash += notional * (1 - b.fee)
	b.open = BacktestTrade{EntryTime: b.o.OpenTimes[i], EntryPrice: fill, Quantity: -b.qty, Short: true}
}

func (b *simBook) cover(i int, price float64, reason string) {
	fill := price * (1 + b.slip)
	paid := -b.qty * fill * (1 + b.fee)
	b.costs += paid + b.qty*price
	b.cash -= paid
	b.qty = 0
	t := b.open
	t.ExitTime, t.ExitPrice, t.Reason = b.o.OpenTimes[i], fill, reason
	t.ReturnPct = (b.cash/b.equityEntry - 1) * 100
	b.trades = append(b.trades, t)
}

func (b *simBook) mark(i int) {
	if b.holding() {
		b.inMarket++
	}
	b.equity = append(b.equity, b.cash+b.qty*b.o.Closes[i])
}

// runTrend replays the exact rules of trend-trade.
func (b *simBook) runTrend(p config.TrendConfig) error {
	w := p.WindowBars()
	if b.first < w {
		return fmt.Errorf("backtest: trend needs %d warm-up candles, have %d", w, b.first)
	}
	var highest float64
	prev, err := computeTrendSignals(b.o.Slice(b.first-w, b.first), p)
	if err != nil {
		return err
	}
	for i := b.first; i < len(b.o.Closes); i++ {
		open := b.o.Opens[i]
		if b.holding() && prev.Exit {
			b.sell(i, open, "channel-exit")
		} else if !b.holding() && prev.Enter {
			b.buy(i, open, prev.Fraction)
			highest = open
		}
		if b.holding() {
			if stop := trendStop(highest, prev.ATR, p); b.o.Lows[i] <= stop {
				b.sell(i, math.Min(stop, open), "atr-stop")
			}
			highest = math.Max(highest, b.o.Highs[i])
		}
		b.mark(i)
		if prev, err = computeTrendSignals(b.o.Slice(i+1-w, i+1), p); err != nil {
			return err
		}
	}
	return nil
}

// runTrendShort replays the exact rules of trend-trade --side short on the
// perpetual contract, including the funding of the positions held.
func (b *simBook) runTrendShort(p config.TrendConfig, step time.Duration, funding []exchange.FundingRate) error {
	b.fee = p.FuturesFeePct / 100
	w := p.ShortWindowBars(step)
	if b.first < w {
		return fmt.Errorf("backtest: trend-short needs %d warm-up candles, have %d", w, b.first)
	}
	prev, err := computeShortSignals(b.o.Slice(b.first-w, b.first), p, step)
	if err != nil {
		return err
	}
	var lowest float64
	next := 0
	for i := b.first; i < len(b.o.Closes); i++ {
		open := b.o.Opens[i]
		for ; next < len(funding) && funding[next].Time < b.o.OpenTimes[i]+step.Milliseconds(); next++ {
			if b.holding() && funding[next].Time >= b.o.OpenTimes[i] {
				paid := -b.qty * open * funding[next].Rate
				b.cash += paid
				b.funding += paid
			}
		}
		if b.holding() && prev.Exit {
			b.cover(i, open, "channel-exit")
		} else if !b.holding() && prev.Enter {
			b.short(i, open, prev.Fraction)
			lowest = open
		}
		if b.holding() {
			if stop := shortStop(lowest, prev.ATR, p); b.o.Highs[i] >= stop {
				b.cover(i, math.Max(stop, open), "atr-stop")
			}
			lowest = math.Min(lowest, b.o.Lows[i])
		}
		b.mark(i)
		if prev, err = computeShortSignals(b.o.Slice(i+1-w, i+1), p, step); err != nil {
			return err
		}
	}
	return nil
}

// runPercent replays the entries of a registered strategy with the live exit
// rules (stop-loss, trailing, break-even, time-stop, take-profit).
func (b *simBook) runPercent(symbol, name string, step time.Duration, opts BacktestOptions) error {
	def, err := GetStrategy(name)
	if err != nil {
		return err
	}
	cfg := b.cfg
	costPct := 2 * b.fee * 100
	target := feeAdjustedTakeProfit(cfg, opts.TakeProfit, b.fee*100, nil)
	tp := cfg.TradingTendencyParams()
	var tracker *exitTracker
	var entryBar int
	var atr float64
	pending := SignalHold
	pendingReason := ""

	for i := b.first; i < len(b.o.Closes); i++ {
		open := b.o.Opens[i]
		switch {
		case pending == SignalBuy && !b.holding():
			tracker = newExitTracker(cfg, true, b.buy(i, open, 1), opts.StopLoss, target, costPct)
			entryBar = i
		case pending == SignalSell && b.holding():
			b.sell(i, open, pendingReason)
		}
		pending = SignalHold

		if b.holding() {
			// The stop known before this candle is checked against its low first:
			// OHLC does not tell whether the high came earlier, so assume the worst.
			if stop, reason, _ := tracker.stop(atr); b.o.Lows[i] <= stop {
				b.sell(i, math.Min(stop, open), string(reason))
			} else {
				tracker.observe(b.o.Highs[i])
			}
		}
		b.mark(i)

		window := liveWindow(b.o, i, cfg)
		if cfg.Indicators.Atr.Period > 0 {
			if series := indicator.CalculateATR(window.Highs, window.Lows, window.Closes, cfg.Indicators.Atr.Period); len(series) > 0 {
				atr = series[len(series)-1]
			}
		}
		snapshot := MarketSnapshot{Symbol: symbol, Index: i, OHLCV: b.o, Config: cfg, Position: b.holding(), EntryPrice: b.open.EntryPrice}
		if b.holding() {
			in := exitInput{Price: b.o.Closes[i], ATR: atr, BarsHeld: i - entryBar + 1}
			in.MACD, in.Signal = indicator.CalculateMACD(window.Closes, cfg.Indicators.Macd.FastLength, cfg.Indicators.Macd.SlowLength, cfg.Indicators.Macd.SignalLength)
			in.RSI = indicator.CalculateSmoothedRSI(closesAtInterval(b.o, i, step, cfg.Indicators.Rsi.Interval, cfg.HistoricalPrices.Period), cfg.Indicators.Rsi.Length, cfg.Indicators.Rsi.SmoothLength)
			if dec := tracker.evaluate(in); dec.Reason != exitNone {
				pending, pendingReason = SignalSell, string(dec.Reason)
			} else if def.Decide(snapshot) == SignalSell {
				pending, pendingReason = SignalSell, "strategy"
			}
			continue
		}
		snapshot.Tendency = exchange.TendencyFromCloses(closesAtInterval(b.o, i, step, tp.Interval, tp.Frames), tp.FastLength, tp.SlowLength, tp.ConfirmBars)
		if def.Decide(snapshot) == SignalBuy && b.htfAllows(i, step) {
			pending = SignalBuy
		}
	}
	return nil
}

func (b *simBook) htfAllows(i int, step time.Duration) bool {
	if !b.cfg.Tendency.HTFEnabled || b.cfg.Tendency.HTFInterval == "" {
		return true
	}
	h := b.cfg.HTFTendencyParams()
	return exchange.TendencyFromCloses(closesAtInterval(b.o, i, step, h.Interval, h.Frames), h.FastLength, h.SlowLength, h.ConfirmBars) == "up"
}

// closesAtInterval rebuilds the last `frames` closes of a higher timeframe as the
// API would return them right after candle i, the last one still forming. A
// timeframe that is not a multiple of the base one falls back to base closes.
func closesAtInterval(o *exchange.OHLCV, i int, step time.Duration, interval string, frames int) []float64 {
	d, err := exchange.IntervalDuration(interval)
	if err != nil || d <= step || d%step != 0 {
		return o.Closes[max(0, i+1-frames) : i+1]
	}
	ms := d.Milliseconds()
	out := make([]float64, 0, frames)
	bucket := int64(-1)
	for j := i; j >= 0 && len(out) < frames; j-- {
		if g := o.OpenTimes[j] / ms; g != bucket {
			bucket = g
			out = append(out, o.Closes[j])
			// Jump near the start of this candle; gaps are walked one by one.
			if skip := int((o.OpenTimes[j]-g*ms)/step.Milliseconds()) - 1; skip > 0 && j-skip >= 0 && o.OpenTimes[j-skip]/ms == g {
				j -= skip
			}
		}
	}
	for l, r := 0, len(out)-1; l < r; l, r = l+1, r-1 {
		out[l], out[r] = out[r], out[l]
	}
	return out
}

func (b *simBook) result(step time.Duration) *BacktestResult {
	o, n := b.o, len(b.o.Closes)
	r := &BacktestResult{
		From: time.UnixMilli(o.OpenTimes[b.first]).UTC(), To: time.UnixMilli(o.OpenTimes[n-1]).UTC().Add(step),
		Trades: b.trades, StartBalance: b.initial, EndBalance: b.equity[len(b.equity)-1],
		ExposurePct: 100 * float64(b.inMarket) / float64(len(b.equity)), CostsPct: 100 * b.costs / b.initial, FundingPct: 100 * b.funding / b.initial,
		BuyHoldPct: (o.Closes[n-1]/o.Opens[b.first] - 1) * 100,
	}
	r.ReturnPct = (r.EndBalance/r.StartBalance - 1) * 100
	r.MaxDrawdownPct = maxDrawdownPct(b.initial, b.equity)
	r.BuyHoldDDPct = maxDrawdownPct(o.Opens[b.first], o.Closes[b.first:])
	r.Sharpe = dailySharpe(b.initial, b.equity, o.OpenTimes[b.first:])

	var won, lost float64
	for _, t := range b.trades {
		if t.ReturnPct > 0 {
			r.Wins++
			won += t.ReturnPct
		} else {
			r.Losses++
			lost -= t.ReturnPct
		}
	}
	switch {
	case lost > 0:
		r.ProfitFactor = won / lost
	case won > 0:
		r.ProfitFactor = math.Inf(1)
	}

	equity, price := b.initial, o.Opens[b.first]
	for k := range b.equity {
		label := time.UnixMilli(o.OpenTimes[b.first+k]).UTC().Format("2006")
		if len(r.Periods) == 0 || r.Periods[len(r.Periods)-1].Label != label {
			r.Periods = append(r.Periods, PeriodResult{Label: label, startEquity: equity, startPrice: price})
		}
		equity, price = b.equity[k], o.Closes[b.first+k]
		p := &r.Periods[len(r.Periods)-1]
		p.ReturnPct = (equity/p.startEquity - 1) * 100
		p.BuyHoldPct = (price/p.startPrice - 1) * 100
	}
	for _, t := range b.trades {
		label := time.UnixMilli(t.EntryTime).UTC().Format("2006")
		for k := range r.Periods {
			if r.Periods[k].Label == label {
				r.Periods[k].Trades++
			}
		}
	}
	return r
}

func maxDrawdownPct(start float64, series []float64) float64 {
	peak, dd := start, 0.0
	for _, v := range series {
		peak = math.Max(peak, v)
		dd = math.Max(dd, 1-v/peak)
	}
	return dd * 100
}

func dailySharpe(start float64, equity []float64, openTimes []int64) float64 {
	const day = int64(24 * time.Hour / time.Millisecond)
	var returns []float64
	prev := start
	for i, v := range equity {
		if i+1 < len(equity) && openTimes[i+1]/day == openTimes[i]/day {
			continue
		}
		returns = append(returns, v/prev-1)
		prev = v
	}
	if len(returns) < 2 {
		return 0
	}
	var mean, variance float64
	for _, x := range returns {
		mean += x / float64(len(returns))
	}
	for _, x := range returns {
		variance += (x - mean) * (x - mean) / float64(len(returns)-1)
	}
	if variance == 0 {
		return 0
	}
	return mean / math.Sqrt(variance) * math.Sqrt(365)
}

// Print writes the report.
func (r *BacktestResult) Print(w io.Writer) {
	fmt.Fprintf(w, "Backtest %s using %s, %s to %s\n", r.Symbol, r.Strategy, r.From.Format("2006-01-02"), r.To.Format("2006-01-02"))
	fmt.Fprintf(w, "Trades: %d | Wins: %d | Losses: %d | Profit factor: %.2f | In market: %.0f%%\n", len(r.Trades), r.Wins, r.Losses, r.ProfitFactor, r.ExposurePct)
	fmt.Fprintf(w, "Balance: %.2f -> %.2f | Fees and slippage paid: %.1f%% of the starting balance\n", r.StartBalance, r.EndBalance, r.CostsPct)
	if r.Strategy == TrendShortStrategyName {
		fmt.Fprintf(w, "Funding received: %+.1f%% of the starting balance\n", r.FundingPct)
	}
	fmt.Fprintf(w, "%-10s %10s %13s %8s\n", "", "Return", "Max drawdown", "Sharpe")
	fmt.Fprintf(w, "%-10s %+9.2f%% %12.1f%% %8.2f\n", "Strategy", r.ReturnPct, r.MaxDrawdownPct, r.Sharpe)
	fmt.Fprintf(w, "%-10s %+9.2f%% %12.1f%%\n", "Buy & hold", r.BuyHoldPct, r.BuyHoldDDPct)
	if len(r.Periods) > 1 {
		fmt.Fprintf(w, "\n%-6s %10s %12s %8s\n", "Year", "Strategy", "Buy & hold", "Trades")
		for _, p := range r.Periods {
			fmt.Fprintf(w, "%-6s %+9.1f%% %+11.1f%% %8d\n", p.Label, p.ReturnPct, p.BuyHoldPct, p.Trades)
		}
	}
	if len(r.Trades) < 30 {
		fmt.Fprintf(w, "\nOnly %d trades: too few to tell skill from luck.\n", len(r.Trades))
	}
}

func saveBacktestTrades(cfg *config.Config, r *BacktestResult) {
	store, err := storage.New(cfg.DataDir)
	if err != nil {
		return
	}
	ticker := strings.ReplaceAll(r.Symbol, "/", "")
	for i, t := range r.Trades {
		opened, closed := "BUY", "SELL"
		if t.Short {
			opened, closed = closed, opened
		}
		_ = store.AppendTrade(storage.TradeRecord{Time: time.UnixMilli(t.EntryTime).UTC(), Symbol: ticker, Side: opened, Status: "BACKTEST", Quantity: t.Quantity, Price: t.EntryPrice, QuoteQuantity: t.Quantity * t.EntryPrice, Reason: r.Strategy, Operation: i + 1})
		_ = store.AppendTrade(storage.TradeRecord{Time: time.UnixMilli(t.ExitTime).UTC(), Symbol: ticker, Side: closed, Status: "BACKTEST", Quantity: t.Quantity, Price: t.ExitPrice, QuoteQuantity: t.Quantity * t.ExitPrice, Reason: t.Reason, Operation: i + 1})
	}
}
