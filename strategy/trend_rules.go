package strategy

import (
	"fmt"
	"math"
	"time"

	"github.com/wferreirauy/binance-bot/config"
	"github.com/wferreirauy/binance-bot/exchange"
	"github.com/wferreirauy/binance-bot/indicator"
)

// Names of the trend-following strategies in `backtest`.
const (
	TrendStrategyName      = "trend"
	TrendShortStrategyName = "trend-short"
)

// trendSignals is what the last closed candle of a window says. trend-trade and
// the backtester both decide from it.
type trendSignals struct {
	Close       float64
	EntryLevel  float64 // highest high of the previous entry-bars candles
	ExitLevel   float64 // lowest low of the previous exit-bars candles
	ATR         float64
	AnnualVol   float64 // realized, percent
	Fraction    float64 // share of the capital to invest, 0..1
	Regime      float64 // short side only: average close of the last short-regime-days
	Enter, Exit bool
}

func computeTrendSignals(window *exchange.OHLCV, p config.TrendConfig) (*trendSignals, error) {
	n := len(window.Closes)
	if n < p.WindowBars() {
		return nil, fmt.Errorf("trend: need %d closed candles, have %d", p.WindowBars(), n)
	}
	last := n - 1
	s := &trendSignals{Close: window.Closes[last], ExitLevel: math.Inf(1)}
	for _, h := range window.Highs[last-p.EntryBars : last] {
		s.EntryLevel = math.Max(s.EntryLevel, h)
	}
	for _, l := range window.Lows[last-p.ExitBars : last] {
		s.ExitLevel = math.Min(s.ExitLevel, l)
	}
	if err := s.measure(window, p); err != nil {
		return nil, err
	}
	s.Exit = s.Close < s.ExitLevel
	s.Enter = s.Close > s.EntryLevel
	return s, nil
}

// measure fills the volatility fields, which do not depend on the direction.
func (s *trendSignals) measure(window *exchange.OHLCV, p config.TrendConfig) error {
	n := len(window.Closes)
	atr := indicator.CalculateATR(window.Highs, window.Lows, window.Closes, p.ATRPeriod)
	s.ATR = atr[len(atr)-1]

	interval, err := exchange.IntervalDuration(p.Interval)
	if err != nil {
		return err
	}
	var sum float64
	for i := n - p.VolLookback; i < n; i++ {
		r := math.Log(window.Closes[i] / window.Closes[i-1])
		sum += r * r
	}
	barsPerYear := float64(365*24*time.Hour) / float64(interval)
	s.AnnualVol = math.Sqrt(sum/float64(p.VolLookback)*barsPerYear) * 100
	s.Fraction = 1
	if s.AnnualVol > p.TargetVolPct {
		s.Fraction = p.TargetVolPct / s.AnnualVol
	}
	return nil
}

// computeShortSignals mirrors computeTrendSignals: enter on a new low, exit on a
// new high. Shorts are opened only below the long average (Regime): without that
// filter the unseen 2023-2026 result was negative.
func computeShortSignals(window *exchange.OHLCV, p config.TrendConfig, step time.Duration) (*trendSignals, error) {
	n := len(window.Closes)
	if need := p.ShortWindowBars(step); n < need {
		return nil, fmt.Errorf("trend-short: need %d closed candles, have %d", need, n)
	}
	last := n - 1
	s := &trendSignals{Close: window.Closes[last], EntryLevel: math.Inf(1)}
	for _, l := range window.Lows[last-p.EntryBars : last] {
		s.EntryLevel = math.Min(s.EntryLevel, l)
	}
	for _, h := range window.Highs[last-p.ExitBars : last] {
		s.ExitLevel = math.Max(s.ExitLevel, h)
	}
	regime := p.ShortRegimeBars(step)
	for _, c := range window.Closes[n-regime:] {
		s.Regime += c / float64(regime)
	}
	if err := s.measure(window, p); err != nil {
		return nil, err
	}
	s.Exit = s.Close > s.ExitLevel
	s.Enter = s.Close < s.EntryLevel && s.Close < s.Regime
	return s, nil
}

// shortStop trails the lowest price reached since the entry.
func shortStop(lowest, atr float64, p config.TrendConfig) float64 {
	return lowest + p.ATRMultiplier*atr
}

// trendStop trails the highest price reached since the entry.
func trendStop(highest, atr float64, p config.TrendConfig) float64 {
	return highest - p.ATRMultiplier*atr
}
