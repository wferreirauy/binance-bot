package config

import (
	"fmt"
	"time"
)

// TrendConfig parameterizes the long/flat trend-following strategy. Zero values
// fall back to DefaultTrend, so existing config files keep working.
type TrendConfig struct {
	Interval      string  `yaml:"interval"`       // candle interval for signals
	EntryBars     int     `yaml:"entry-bars"`     // buy when the close breaks the high of the last N candles
	ExitBars      int     `yaml:"exit-bars"`      // sell when the close breaks the low of the last N candles
	ATRPeriod     int     `yaml:"atr-period"`     // volatility lookback for the trailing stop
	ATRMultiplier float64 `yaml:"atr-multiplier"` // trailing stop distance from the highest price, in ATRs
	TargetVolPct  float64 `yaml:"target-vol-pct"` // annualized volatility target; the position shrinks when BTC is wilder
	VolLookback   int     `yaml:"vol-lookback"`   // candles used to measure realized volatility

	// Only for the short side, which trades the USDⓈ-M perpetual.
	ShortRegimeDays int     `yaml:"short-regime-days"` // open shorts only below the average close of the last N days
	FuturesFeePct   float64 `yaml:"futures-fee-pct"`   // taker fee per fill
}

// DefaultTrend was selected on BTC/USDT 2018-08..2022-12 only and then checked
// once on 2023..2026; see "Trend-Trade" in README.md for both results.
var DefaultTrend = TrendConfig{
	Interval: "4h", EntryBars: 120, ExitBars: 60, ATRPeriod: 14, ATRMultiplier: 5, TargetVolPct: 40, VolLookback: 180,
	ShortRegimeDays: 200, FuturesFeePct: 0.05,
}

// TrendParams returns the trend settings with defaults applied.
func (c *Config) TrendParams() TrendConfig {
	t := c.Trend
	if t.Interval == "" {
		t.Interval = DefaultTrend.Interval
	}
	for _, f := range []struct {
		value *int
		def   int
	}{{&t.EntryBars, DefaultTrend.EntryBars}, {&t.ExitBars, DefaultTrend.ExitBars}, {&t.ATRPeriod, DefaultTrend.ATRPeriod}, {&t.VolLookback, DefaultTrend.VolLookback}, {&t.ShortRegimeDays, DefaultTrend.ShortRegimeDays}} {
		if *f.value == 0 {
			*f.value = f.def
		}
	}
	if t.ATRMultiplier == 0 {
		t.ATRMultiplier = DefaultTrend.ATRMultiplier
	}
	if t.TargetVolPct == 0 {
		t.TargetVolPct = DefaultTrend.TargetVolPct
	}
	if t.FuturesFeePct == 0 {
		t.FuturesFeePct = DefaultTrend.FuturesFeePct
	}
	return t
}

// WindowBars is how many closed candles a decision needs, including warm-up for
// the smoothed ATR.
func (t TrendConfig) WindowBars() int {
	return max(t.EntryBars, t.ExitBars, t.VolLookback, 10*t.ATRPeriod) + 1
}

// ShortRegimeBars is the regime filter length in candles of the given duration.
func (t TrendConfig) ShortRegimeBars(step time.Duration) int {
	return int(time.Duration(t.ShortRegimeDays) * 24 * time.Hour / step)
}

// ShortWindowBars is WindowBars for a short decision.
func (t TrendConfig) ShortWindowBars(step time.Duration) int {
	return max(t.WindowBars(), t.ShortRegimeBars(step))
}

// ValidateShort checks what only the short side needs, on top of Validate.
func (t TrendConfig) ValidateShort(step time.Duration) error {
	if t.ATRMultiplier <= 0 {
		return fmt.Errorf("trend.atr-multiplier must be greater than 0: a short without a stop has unlimited losses")
	}
	if n := t.ShortWindowBars(step); n >= 1500 {
		return fmt.Errorf("trend.short-regime-days needs %d candles of %s, but Binance returns at most 1500 per request; use a longer interval", n+1, t.Interval)
	}
	if t.ShortRegimeBars(step) < 1 {
		return fmt.Errorf("trend.short-regime-days must cover at least one candle")
	}
	return nil
}

func (t TrendConfig) Validate() []error {
	var errs []error
	errs = appendInterval(errs, "trend.interval", t.Interval)
	if t.Interval == "1M" {
		errs = append(errs, fmt.Errorf("trend.interval must have a fixed duration; 1M is not supported"))
	}
	errs = appendPositiveInt(errs, "trend.entry-bars", t.EntryBars)
	errs = appendPositiveInt(errs, "trend.exit-bars", t.ExitBars)
	errs = appendPositiveInt(errs, "trend.atr-period", t.ATRPeriod)
	if t.VolLookback < 2 {
		errs = append(errs, fmt.Errorf("trend.vol-lookback must be at least 2"))
	}
	if t.ATRMultiplier < 0 || t.TargetVolPct < 0 {
		errs = append(errs, fmt.Errorf("trend.atr-multiplier and trend.target-vol-pct must be greater than 0"))
	}
	if t.ShortRegimeDays < 0 || t.FuturesFeePct < 0 {
		errs = append(errs, fmt.Errorf("trend.short-regime-days and trend.futures-fee-pct must not be negative"))
	}
	if t.WindowBars() >= 1000 {
		errs = append(errs, fmt.Errorf("trend lookbacks need %d candles, but Binance returns at most 1000 per request", t.WindowBars()+1))
	}
	return errs
}
