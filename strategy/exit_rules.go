package strategy

import (
	"math"

	"github.com/wferreirauy/binance-bot/config"
)

type exitReason string

const (
	exitNone       exitReason = ""
	exitTrailing   exitReason = "trailing-stop"
	exitStopLoss   exitReason = "stop-loss"
	exitTime       exitReason = "time-stop"
	exitMACDPeak   exitReason = "macd-peak"
	exitTakeProfit exitReason = "take-profit"
)

// exitTracker holds the state of one open position and decides when to close
// it. The live loops and the backtester share it, so a backtest exercises the
// same stop-loss, trailing, break-even and take-profit rules that trade money.
type exitTracker struct {
	Cfg        *config.Config
	IsBull     bool
	Entry      float64
	StopLoss   float64 // configured stop-loss percent
	TakeProfit float64 // take-profit percent, already including costs
	CostPct    float64 // round-trip fee percent

	best      float64 // most favorable price seen
	breakeven bool
}

type exitInput struct {
	Price    float64
	ATR      float64
	BarsHeld int // candles elapsed since entry, not price polls
	MACD     []float64
	Signal   []float64
	RSI      []float64
}

type exitDecision struct {
	Reason      exitReason
	PnL         float64 // gross percent
	StopPrice   float64
	ProfitPrice float64
	EffectiveTP float64
	EffectiveSL float64
}

func newExitTracker(cfg *config.Config, isBull bool, entry, stopLoss, takeProfit, costPct float64) *exitTracker {
	return &exitTracker{Cfg: cfg, IsBull: isBull, Entry: entry, StopLoss: stopLoss, TakeProfit: takeProfit, CostPct: costPct, best: entry}
}

func (t *exitTracker) direction() float64 {
	if t.IsBull {
		return 1
	}
	return -1
}

func (t *exitTracker) pnl(price float64) float64 {
	return t.direction() * (price - t.Entry) / t.Entry * 100
}

// observe records a price reached by the market.
func (t *exitTracker) observe(price float64) {
	if t.direction()*(price-t.best) > 0 {
		t.best = price
	}
}

// stop returns the active protective price and which rule set it: the tighter
// of the fixed/ATR/break-even stop and the trailing stop.
func (t *exitTracker) stop(atr float64) (float64, exitReason, float64) {
	_, sl := effectiveTPAndSL(t.Cfg, t.TakeProfit, t.StopLoss, atr, t.Entry)
	peak := t.pnl(t.best)
	if mult := t.Cfg.ScalpMode.BreakevenATRMult; mult > 0 && atr > 0 && !t.breakeven {
		// Break-even has to cover fees, so it also waits for enough room above
		// them; otherwise it would arm and trigger on the same candle.
		t.breakeven = peak >= mult*atr/t.Entry*100 && peak >= 1.5*t.CostPct
	}
	if t.breakeven {
		sl = math.Min(sl, -t.CostPct)
	}
	d := t.direction()
	price, reason := t.Entry*(1-d*sl/100), exitStopLoss
	if ts := t.Cfg.TrailingStop; ts.Enabled && peak >= ts.ActivationPct {
		if trail := t.best * (1 - d*ts.TrailingPct/100); d*(trail-price) > 0 {
			price, reason = trail, exitTrailing
		}
	}
	return price, reason, sl
}

// evaluate applies every exit rule at the current price.
func (t *exitTracker) evaluate(in exitInput) exitDecision {
	t.observe(in.Price)
	d := t.direction()
	stopPrice, stopReason, sl := t.stop(in.ATR)
	tp, _ := effectiveTPAndSL(t.Cfg, t.TakeProfit, t.StopLoss, in.ATR, t.Entry)
	dec := exitDecision{
		PnL: t.pnl(in.Price), StopPrice: stopPrice, ProfitPrice: t.Entry * (1 + d*tp/100),
		EffectiveTP: tp, EffectiveSL: sl,
	}
	scalp := t.Cfg.ScalpMode
	reachedTP := dec.PnL >= tp
	switch {
	case d*(in.Price-stopPrice) <= 0:
		dec.Reason = stopReason
	case scalp.TimeStopBars > 0 && in.BarsHeld >= scalp.TimeStopBars && dec.PnL >= 0 && !reachedTP:
		dec.Reason = exitTime
	case dec.PnL > t.CostPct && shouldMACDPeakExit(t.Cfg, in.MACD, in.Signal, t.IsBull, dec.PnL):
		// "In profit" means after fees: exiting at +0.05% gross is a loss.
		dec.Reason = exitMACDPeak
	case reachedTP && t.momentumFading(in.RSI):
		dec.Reason = exitTakeProfit
	}
	return dec
}

func (t *exitTracker) momentumFading(rsi []float64) bool {
	if t.Cfg.ScalpMode.Enabled && !t.Cfg.ScalpMode.RequireRSIExit {
		return true
	}
	n := len(rsi)
	return n >= 2 && t.direction()*(rsi[n-1]-rsi[n-2]) < 0
}
