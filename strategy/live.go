package strategy

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	binance_connector "github.com/binance/binance-connector-go"
	"github.com/wferreirauy/binance-bot/ai"
	"github.com/wferreirauy/binance-bot/config"
	"github.com/wferreirauy/binance-bot/exchange"
	"github.com/wferreirauy/binance-bot/indicator"
	"github.com/wferreirauy/binance-bot/storage"
	"github.com/wferreirauy/binance-bot/tui"
)

// tradeUI is what the trading loops need from the dashboard.
type tradeUI interface {
	SetPhase(phase string)
	SetOperation(n int)
	SetTradeMode(mode string)
	UpdatePrice(price, prevPrice float64, round uint)
	UpdateIndicators(ind *tui.IndicatorData)
	UpdateAI(data *tui.AIConsensusData)
	LogOrder(text string)
	LogInfo(msg string)
	LogError(msg string)
}

// maxExitLimitWait caps how long a take-profit LIMIT order may rest. The
// stop-loss is not evaluated while it does, so it must stay short.
const maxExitLimitWait = time.Minute

// liveTrader carries the parameters of a trading session through the shared
// entry and exit code of the bull, bear and auto loops.
type liveTrader struct {
	dash   tradeUI
	client *binance_connector.Client
	cfg    *config.Config
	aiOrch *ai.Orchestrator

	symbol, ticker, scoin, dcoin string
	qty, stopLoss, takeProfit    float64
	buyFactor, sellFactor        float64
	roundPrice, roundAmount      uint
	period                       int
	interval                     string
	refresh                      time.Duration
	costPct                      float64 // round-trip taker fee percent

	lastEntryCandle int64 // open time of the candle that produced the last entry
	consecutiveSL   int
}

// position is what an entry really acquired.
type position struct {
	IsBull   bool
	Entry    float64
	Qty      float64 // base held (bull) or sold (bear)
	Proceeds float64 // quote available to buy back (bear)
}

func modeName(isBull bool) string {
	if isBull {
		return "BULL"
	}
	return "BEAR"
}

// init resolves the values that depend on the account's fee tier.
func (l *liveTrader) init() {
	feePct := l.cfg.Fees.DefaultTakerPct
	if feePct <= 0 {
		feePct = 0.1
	}
	feePct = exchange.GetTradeFeePct(l.ticker, feePct)
	l.costPct = 2 * feePct
	l.takeProfit = feeAdjustedTakeProfit(l.cfg, l.takeProfit, feePct, l.dash)
	l.qty = indicator.RoundFloat(l.qty, l.roundAmount)
}

func (l *liveTrader) tendency(p config.TendencyParams) (string, error) {
	return exchange.GetTendencyParams(l.client, l.ticker, p.Interval, p.Frames, p.FastLength, p.SlowLength, p.ConfirmBars)
}

func (l *liveTrader) showSignals(sig *entrySignals, price float64, tendency, cross string) {
	l.dash.UpdateIndicators(&tui.IndicatorData{
		RSI: sig.RSI[len(sig.RSI)-1], RSIUpperLimit: l.cfg.Indicators.Rsi.UpperLimit, RSILowerLimit: l.cfg.Indicators.Rsi.LowerLimit,
		MACDLine: sig.MACDLine[len(sig.MACDLine)-1], SignalLine: sig.SignalLine[len(sig.SignalLine)-1], MACDCross: cross,
		DEMA: sig.DEMA, UpperBand: sig.UpperBand, LowerBand: sig.LowerBand,
		Tendency: tendency, ADX: sig.ADXVal, ADXThreshold: l.cfg.Indicators.Adx.Threshold,
		Volume: sig.CurrentVolume, AvgVolume: sig.AvgVolume,
		ATR: sig.ATRVal, Price: price,
	})
}

// fetchSignals returns the indicators of the last CLOSED candle and the current
// price. A forming candle repaints its crossovers and its partial volume is
// always low against a full-candle average.
func (l *liveTrader) fetchSignals(tendency string) (*entrySignals, *exchange.OHLCV, float64, error) {
	closed, forming, err := exchange.GetClosedAndForming(l.client, l.ticker, l.interval, l.period)
	if err != nil {
		return nil, nil, 0, fmt.Errorf("OHLCV fetch: %w", err)
	}
	price := forming.Closes[0]
	l.dash.UpdatePrice(price, closed.Closes[len(closed.Closes)-1], l.roundPrice)
	sig, err := computeEntrySignals(closed, l.cfg, tendency)
	return sig, closed, price, err
}

// entryApproved evaluates the full entry decision. The AI is consulted last and
// only for setups that already passed every rule: it is slow and billed per call.
func (l *liveTrader) entryApproved(sig *entrySignals, closed *exchange.OHLCV, price float64, isBull bool) bool {
	mode := modeName(isBull)
	candle := closed.OpenTimes[len(closed.OpenTimes)-1]
	if candle == l.lastEntryCandle {
		return false // this signal was already traded
	}

	if l.cfg.ScalpMode.Enabled {
		eval := evaluateScalp(scalpInputFromSignals(sig, l.cfg, isBull, closed.Closes))
		if eval.RegimeBlocked {
			l.dash.LogInfo(fmt.Sprintf("[yellow]Regime gate[-] %s — skipping %s entry", eval.RegimeReason, mode))
			return false
		}
		if eval.ExtremeBlocked {
			l.dash.LogInfo(fmt.Sprintf("[yellow]Recent-extreme gate[-] %s — skipping %s entry", eval.ExtremeReason, mode))
			return false
		}
		if eval.Score < eval.MinScore {
			return false
		}
		logEntryConditions(l.dash, eval.Conditions, eval.Score, eval.MaxScore, eval.MinScore, true)
	} else {
		met, conditions := evaluateClassicEntry(sig, l.cfg, isBull)
		if !met {
			return false
		}
		logEntryConditions(l.dash, conditions, 6, 6, 6, false)
	}

	if l.cfg.Tendency.HTFEnabled && l.cfg.Tendency.HTFInterval != "" {
		expected := "up"
		if !isBull {
			expected = "down"
		}
		htf, err := l.tendency(l.cfg.HTFTendencyParams())
		if err != nil {
			l.dash.LogError(fmt.Sprintf("HTF Tendency: %v — entry blocked", err))
			return false
		}
		if htf != expected {
			l.dash.LogInfo(fmt.Sprintf("[red]HTF GATE[-] %s trend is [red]%s[-] on %s — skipping %s entry", l.symbol, htf, l.cfg.Tendency.HTFInterval, mode))
			return false
		}
	}
	return l.aiApprovesEntry(sig, price, isBull)
}

// aiApprovesEntry blocks the entry when the AI cannot be reached: enabling it
// means requiring its explicit approval.
func (l *liveTrader) aiApprovesEntry(sig *entrySignals, price float64, isBull bool) bool {
	if l.aiOrch == nil {
		return true
	}
	n, m := len(sig.MACDLine), len(sig.SignalLine)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	consensus, err := l.aiOrch.Analyze(ctx, &ai.TechnicalSnapshot{
		Symbol: l.symbol, Price: price, PrevPrice: sig.PrevPrice,
		RSI: sig.RSI[len(sig.RSI)-1], MACDLine: sig.MACDLine[n-1], SignalLine: sig.SignalLine[m-1],
		PrevMACDLine: sig.MACDLine[n-2], PrevSignalLine: sig.SignalLine[m-2],
		UpperBand: sig.UpperBand, LowerBand: sig.LowerBand, DEMA: sig.DEMA, Tendency: sig.Tendency,
		ADX: sig.ADXVal, Volume: sig.CurrentVolume, AvgVolume: sig.AvgVolume,
	}, modeName(isBull))
	if err != nil {
		l.dash.LogError(fmt.Sprintf("AI: %v — entry blocked", err))
		return false
	}
	updateDashAI(l.dash, consensus)
	approved := consensus.ShouldBuyWithMinConfidence(l.cfg.AI.MinConfidence)
	if !isBull {
		approved = consensus.ShouldSellWithMinConfidence(l.cfg.AI.MinConfidence)
	}
	if !approved {
		l.dash.LogInfo("  [red]✗[-] AI approval — entry skipped")
	}
	return approved
}

func (l *liveTrader) aiAllowsExit(price, rsi float64, isBull bool) bool {
	if l.aiOrch == nil {
		return true
	}
	hint, exitSignal := "sell-exit", ai.SignalSell
	if !isBull {
		hint, exitSignal = "buy-exit", ai.SignalBuy
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	consensus, err := l.aiOrch.Analyze(ctx, &ai.TechnicalSnapshot{Symbol: l.symbol, Price: price, PrevPrice: price, RSI: rsi, Tendency: hint}, modeName(isBull))
	if err != nil {
		l.dash.LogError(fmt.Sprintf("AI exit: %v", err))
		return true // never let an AI outage block taking profit
	}
	updateDashAI(l.dash, consensus)
	return consensus.AllowsExit(exitSignal, l.cfg.AI.MinConfidence)
}

// open places the entry order and returns the position actually acquired. A nil
// position without error means nothing was bought or sold.
func (l *liveTrader) open(isBull bool, price float64, candle int64) (*position, error) {
	side, place, factor := "BUY", TradeBuy, l.buyFactor
	if !isBull {
		side, place, factor = "SELL", TradeSell, l.sellFactor
	}
	l.dash.SetPhase(side + "ING")
	order, err := place(l.symbol, l.qty, price, factor, l.roundPrice, l.roundAmount)
	if err != nil {
		return nil, err
	}
	l.dash.LogOrder(fmt.Sprintf("[::b]%s[-] %f %s @ [white::b]%.*f[-] %s", side, l.qty, l.scoin, l.roundPrice, order.Price, l.dcoin))

	timeout := l.cfg.OrderManagement.BuyTimeoutMinutes
	if !isBull {
		timeout = l.cfg.OrderManagement.SellTimeoutMinutes
	}
	fill, ok := l.settle(order.OrderID, side, order.Price, time.Duration(timeout)*time.Minute, "entry")
	if !ok {
		return nil, nil
	}
	filters, err := exchange.GetSymbolFilters(l.ticker)
	if err == nil && exchange.AdjustQuantityDown(fill.NetQty, price, filters, l.roundAmount) <= 0 {
		l.dash.LogInfo(fmt.Sprintf("[yellow]Entry filled only %.8f %s, too little to trade back; ignoring it[-]", fill.Qty, l.scoin))
		return nil, nil
	}
	l.lastEntryCandle = candle
	return &position{IsBull: isBull, Entry: fill.AvgPrice(), Qty: fill.NetQty, Proceeds: fill.NetQuote}, nil
}

// settle waits for an order's final state and returns what it exchanged. Partial
// fills are positions too, so ok is true whenever anything was kept.
func (l *liveTrader) settle(orderID int64, side string, fallbackPrice float64, timeout time.Duration, reason string) (exchange.OrderFill, bool) {
	poll := l.refresh
	if secs := l.cfg.OrderManagement.PollIntervalSecs; secs > 0 {
		poll = min(poll, time.Duration(secs)*time.Second)
	}
	partialAction := l.cfg.OrderManagement.PartialFillAction
	if reason != "entry" {
		partialAction = "keep" // undoing a partial exit would only reopen the position
	}
	result, err := exchange.WaitForManagedOrder(l.ticker, orderID, side, timeout, poll, partialAction, func(err error) {
		l.dash.LogError(fmt.Sprintf("Order #%d: %v — retrying", orderID, err))
	})
	if err != nil {
		l.dash.LogError(fmt.Sprintf("Order #%d: could not reverse partial fill, keeping it: %v", orderID, err))
	}
	status := result.Order.Status
	l.dash.LogInfo(fmt.Sprintf("Order #%d %s %s: executed %.8f %s", orderID, side, status, result.ExecutedQty, l.scoin))
	if result.ExecutedQty <= 0 || result.PartialHandled {
		return exchange.OrderFill{}, false
	}

	fill, err := exchange.GetOrderFill(l.ticker, orderID, side)
	for attempt := 0; attempt < 3 && (err != nil || fill.Qty <= 0); attempt++ {
		time.Sleep(poll)
		fill, err = exchange.GetOrderFill(l.ticker, orderID, side)
	}
	if err != nil || fill.Qty <= 0 {
		l.dash.LogError(fmt.Sprintf("Order #%d: fills unavailable (%v); estimating from the order", orderID, err))
		price := fallbackPrice
		if p, _ := strconv.ParseFloat(result.Order.Price, 64); p > 0 {
			price = p
		}
		q := result.ExecutedQty
		fee := l.costPct / 2 / 100
		fill = exchange.OrderFill{Qty: q, NetQty: q, Quote: q * price, NetQuote: q * price * (1 - fee)}
		if side == "BUY" {
			fill.NetQty, fill.NetQuote = q*(1-fee), q*price
		}
	}
	recordTrade(l.cfg, storage.TradeRecord{
		Symbol: l.ticker, Side: side, OrderID: orderID, Status: status, Quantity: fill.Qty, Price: fill.AvgPrice(),
		QuoteQuantity: fill.Quote, ExecutedQty: fill.Qty, Reason: reason,
	})
	return fill, true
}

// manageExit monitors the position until it is closed and returns why. It never
// gives up on an open position: failed orders and API errors are retried.
func (l *liveTrader) manageExit(pos *position) exitReason {
	phase := "MONITORING SELL"
	if !pos.IsBull {
		phase = "MONITORING BUY-BACK"
	}
	l.dash.SetPhase(phase)
	tracker := newExitTracker(l.cfg, pos.IsBull, pos.Entry, l.stopLoss, l.takeProfit, l.costPct)
	barLength, err := exchange.IntervalDuration(l.interval)
	if err != nil {
		barLength = time.Minute
	}
	opened := time.Now()
	settleDelay := 30 * time.Second
	if l.cfg.ScalpMode.Enabled && l.cfg.ScalpMode.PostBuyDelay > 0 {
		settleDelay = time.Duration(l.cfg.ScalpMode.PostBuyDelay) * time.Second
	}

	for ; ; time.Sleep(l.refresh) {
		closed, forming, err := exchange.GetClosedAndForming(l.client, l.ticker, l.interval, l.period)
		if err != nil {
			l.dash.LogError(fmt.Sprintf("OHLCV fetch: %v", err))
			continue
		}
		price := forming.Closes[0]
		l.dash.UpdatePrice(price, closed.Closes[len(closed.Closes)-1], l.roundPrice)

		in := exitInput{Price: price, BarsHeld: int(time.Since(opened) / barLength)}
		in.MACD, in.Signal = indicator.CalculateMACD(closed.Closes, l.cfg.Indicators.Macd.FastLength, l.cfg.Indicators.Macd.SlowLength, l.cfg.Indicators.Macd.SignalLength)
		if l.cfg.Indicators.Atr.Period > 0 {
			if atr := indicator.CalculateATR(closed.Highs, closed.Lows, closed.Closes, l.cfg.Indicators.Atr.Period); len(atr) > 0 {
				in.ATR = atr[len(atr)-1]
			}
		}
		// The RSI only gates take-profit; without it the stops still work.
		if rsiPrices, err := exchange.GetHistoricalPrices(l.client, l.ticker, l.cfg.Indicators.Rsi.Interval, l.period); err != nil {
			l.dash.LogError(fmt.Sprintf("RSI prices: %v", err))
		} else {
			in.RSI = indicator.CalculateSmoothedRSI(rsiPrices, l.cfg.Indicators.Rsi.Length, l.cfg.Indicators.Rsi.SmoothLength)
		}
		var lastRSI float64
		if len(in.RSI) > 0 {
			lastRSI = in.RSI[len(in.RSI)-1]
		}

		dec := tracker.evaluate(in)
		l.dash.UpdateIndicators(&tui.IndicatorData{
			RSI: lastRSI, RSIUpperLimit: l.cfg.Indicators.Rsi.UpperLimit, RSILowerLimit: l.cfg.Indicators.Rsi.LowerLimit,
			Tendency: fmt.Sprintf("P&L: %+.2f%%", dec.PnL), ATR: in.ATR, Price: price,
		})
		if dec.Reason == exitNone {
			continue
		}
		// post-buy-delay holds back discretionary exits only; protective stops
		// work from the first second.
		protective := dec.Reason == exitStopLoss || dec.Reason == exitTrailing
		if !protective && time.Since(opened) < settleDelay {
			continue
		}
		if dec.Reason == exitTakeProfit && !l.aiAllowsExit(price, lastRSI, pos.IsBull) {
			continue
		}
		l.dash.SetPhase(strings.ToUpper(string(dec.Reason)))
		l.dash.LogInfo(fmt.Sprintf("%s triggered: price %.*f (entry %.*f, stop %.*f, target %.*f, P&L %+.2f%% before fees)",
			dec.Reason, l.roundPrice, price, l.roundPrice, pos.Entry, l.roundPrice, dec.StopPrice, l.roundPrice, dec.ProfitPrice, dec.PnL))
		done, err := l.closePosition(pos, price, dec.Reason)
		if err != nil {
			l.dash.LogError(fmt.Sprintf("%s order failed: %v — position still open, retrying", dec.Reason, err))
		}
		if done {
			return dec.Reason
		}
		l.dash.SetPhase(phase)
	}
}

// closePosition sends one exit order and reports whether the position is closed.
// A partial fill shrinks the position so the next attempt only covers the rest.
func (l *liveTrader) closePosition(pos *position, price float64, reason exitReason) (bool, error) {
	filters, err := exchange.GetSymbolFilters(l.ticker)
	if err != nil {
		return false, err
	}
	side, asset := "SELL", filters.BaseAsset
	if !pos.IsBull {
		side, asset = "BUY", filters.QuoteAsset
	}
	free, err := exchange.GetBalance(asset)
	if err != nil {
		return false, err
	}
	want := math.Min(pos.Qty, free)
	if !pos.IsBull {
		want = math.Min(pos.Proceeds, free) * (1 - currentBuyBackBufferPct()/100) / price
	}
	qty := exchange.AdjustQuantityDown(want, price, filters, l.roundAmount)
	if qty <= 0 {
		l.dash.LogError(fmt.Sprintf("Only %.8f %s left to close the position, below the exchange minimum; considering it closed", math.Max(want, 0), l.scoin))
		return true, nil
	}

	var order *exchange.PlacedOrder
	timeout := time.Duration(0)
	if reason == exitTakeProfit {
		place, factor := TradeSell, l.sellFactor
		minutes := l.cfg.OrderManagement.SellTimeoutMinutes
		if !pos.IsBull {
			place, factor, minutes = TradeBuy, l.buyFactor, l.cfg.OrderManagement.BuyTimeoutMinutes
		}
		timeout = maxExitLimitWait
		if minutes > 0 {
			timeout = min(timeout, time.Duration(minutes)*time.Minute)
		}
		order, err = place(l.symbol, qty, price, factor, l.roundPrice, l.roundAmount)
	} else {
		place := TradeMarketSell
		if !pos.IsBull {
			place = TradeMarketBuy
		}
		order, err = place(l.symbol, qty, price, l.roundAmount)
	}
	if err != nil {
		return false, err
	}
	l.dash.LogOrder(fmt.Sprintf("[::b]%s %s[-] %f %s @ ~[white::b]%.*f[-] %s", strings.ToUpper(string(reason)), side, qty, l.scoin, l.roundPrice, price, l.dcoin))
	fill, ok := l.settle(order.OrderID, side, price, timeout, string(reason))
	if !ok {
		l.dash.LogInfo("[yellow]Exit order did not fill; continuing exit monitoring[-]")
		return false, nil
	}
	pos.Qty -= fill.Qty
	pos.Proceeds -= fill.NetQuote
	remaining := pos.Qty
	if !pos.IsBull {
		remaining = pos.Proceeds / price
	}
	// What cannot be traded anymore (buy-back buffer, dust) is not a position.
	return fill.Qty >= qty*0.999 || exchange.AdjustQuantityDown(remaining, price, filters, l.roundAmount) <= 0, nil
}

// afterOperation applies the stop-loss cooldown and the pause between operations.
func (l *liveTrader) afterOperation(operation int, reason exitReason) {
	scalp := l.cfg.ScalpMode
	if reason == exitStopLoss {
		l.consecutiveSL++
		if cooldown := slCooldown(l.cfg, l.consecutiveSL); cooldown > 0 {
			l.dash.LogInfo(fmt.Sprintf("[red]SL COOLDOWN[-] %d consecutive SLs — waiting %s before next entry", l.consecutiveSL, cooldown))
			time.Sleep(cooldown)
		}
	} else {
		l.consecutiveSL = 0
	}
	delay := 60
	if scalp.Enabled && scalp.InterOpDelay > 0 {
		delay = scalp.InterOpDelay
	}
	l.dash.LogInfo(fmt.Sprintf("Operation #%d complete. Next in %ds...", operation, delay))
	time.Sleep(time.Duration(delay) * time.Second)
}

// slCooldown doubles from the base with each extra stop-loss, up to 10 minutes.
func slCooldown(cfg *config.Config, consecutive int) time.Duration {
	limit := cfg.ScalpMode.MaxConsecutiveSL
	if limit <= 0 {
		limit = 2
	}
	if !cfg.ScalpMode.SLCooldown || consecutive < limit {
		return 0
	}
	base := cfg.ScalpMode.CooldownBaseSecs
	if base <= 0 {
		base = 60
	}
	secs := math.Min(float64(base)*math.Pow(2, float64(consecutive-limit)), 600)
	return time.Duration(secs) * time.Second
}

// runFixedSide is the bull-trade and bear-trade loop.
func (l *liveTrader) runFixedSide(isBull bool, maxOps uint) {
	scanning := "SCANNING BUY"
	if !isBull {
		scanning = "SCANNING SELL"
	}
	for operation := 1; operation <= int(maxOps); operation++ {
		l.dash.SetOperation(operation)
		l.dash.SetPhase(scanning)
		var pos *position
		for ; pos == nil; time.Sleep(l.refresh) {
			tendency, err := l.tendency(l.cfg.TradingTendencyParams())
			if err != nil {
				l.dash.LogError(fmt.Sprintf("Tendency: %v", err))
				continue
			}
			pos = l.tryEntry(isBull, tendency)
			if pos == nil {
				l.dash.SetPhase(scanning)
			}
		}
		l.afterOperation(operation, l.manageExit(pos))
	}
}

// tryEntry runs one scan and returns the position it opened, if any.
func (l *liveTrader) tryEntry(isBull bool, tendency string) *position {
	sig, closed, price, err := l.fetchSignals(tendency)
	if err != nil {
		l.dash.LogError(fmt.Sprintf("Entry signals: %v", err))
		return nil
	}
	l.showSignals(sig, price, tendency, macdCrossLabel(sig, isBull))
	if !l.entryApproved(sig, closed, price, isBull) {
		return nil
	}
	pos, err := l.open(isBull, price, closed.OpenTimes[len(closed.OpenTimes)-1])
	if err != nil {
		l.dash.LogError(fmt.Sprintf("Entry order failed: %v", err))
		if errors.Is(err, exchange.ErrOrderStateUnknown) {
			// Sending another entry could double the exposure.
			l.lastEntryCandle = closed.OpenTimes[len(closed.OpenTimes)-1]
			l.dash.LogError("[red::b]Check your open orders on Binance: the last entry may be live[-]")
		}
		return nil
	}
	return pos
}
