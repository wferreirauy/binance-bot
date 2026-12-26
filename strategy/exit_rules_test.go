package strategy

import (
	"math"
	"path/filepath"
	"testing"
	"time"

	"github.com/wferreirauy/binance-bot/config"
	"github.com/wferreirauy/binance-bot/exchange"
	"github.com/wferreirauy/binance-bot/internal/fakebinance"
	"github.com/wferreirauy/binance-bot/tui"
)

type quietUI struct{}

func (quietUI) SetPhase(string)                     {}
func (quietUI) SetOperation(int)                    {}
func (quietUI) SetTradeMode(string)                 {}
func (quietUI) UpdatePrice(float64, float64, uint)  {}
func (quietUI) UpdateIndicators(*tui.IndicatorData) {}
func (quietUI) UpdateAI(*tui.AIConsensusData)       {}
func (quietUI) LogOrder(string)                     {}
func (quietUI) LogInfo(string)                      {}
func (quietUI) LogError(string)                     {}

func sampleConfig(t *testing.T, name string) *config.Config {
	t.Helper()
	var c config.Config
	cfg, err := c.Read("../" + name)
	if err != nil {
		t.Fatal(err)
	}
	cfg.DataDir = filepath.Join(t.TempDir(), "data")
	return cfg
}

func TestExitStopsBothDirections(t *testing.T) {
	cfg := sampleConfig(t, "sample-binance-config.yml")
	for _, c := range []struct {
		name   string
		isBull bool
		path   []float64
		want   exitReason
	}{
		{"bull stop-loss", true, []float64{99, 96.9}, exitStopLoss},
		{"bear stop-loss", false, []float64{101, 103.1}, exitStopLoss},
		{"bull trailing", true, []float64{102, 100.9}, exitTrailing},
		{"bear trailing", false, []float64{98, 99.1}, exitTrailing},
		{"inside the band", true, []float64{101, 99}, exitNone},
	} {
		tracker := newExitTracker(cfg, c.isBull, 100, 3, 2.75, 0.2)
		var got exitReason
		for _, p := range c.path {
			got = tracker.evaluate(exitInput{Price: p}).Reason
		}
		if got != c.want {
			t.Errorf("%s: got %q, want %q", c.name, got, c.want)
		}
	}
}

func TestBreakEvenCoversFees(t *testing.T) {
	cfg := &config.Config{}
	cfg.ScalpMode.BreakevenATRMult = 1
	tracker := newExitTracker(cfg, true, 100, 1, 5, 0.2)
	if dec := tracker.evaluate(exitInput{Price: 100.1, ATR: 0.05}); dec.Reason != exitNone {
		t.Fatalf("break-even armed below the cost of the trade: %+v", dec)
	}
	tracker.evaluate(exitInput{Price: 100.5, ATR: 0.05})
	dec := tracker.evaluate(exitInput{Price: 100.2, ATR: 0.05})
	if dec.Reason != exitStopLoss || math.Abs(dec.StopPrice-100.2) > 1e-9 {
		t.Fatalf("break-even must exit at entry plus fees: %+v", dec)
	}
}

func TestMACDPeakIgnoresProfitBelowFees(t *testing.T) {
	cfg := &config.Config{}
	cfg.ScalpMode.MACDPeakExit = true
	in := exitInput{Price: 100.1, MACD: []float64{1, 3, 2}, Signal: []float64{0, 0, 0}}
	if dec := newExitTracker(cfg, true, 100, 1, 5, 0.2).evaluate(in); dec.Reason != exitNone {
		t.Fatalf("+0.1%% gross is a loss after 0.2%% of fees: %+v", dec)
	}
	in.Price = 100.4
	if dec := newExitTracker(cfg, true, 100, 1, 5, 0.2).evaluate(in); dec.Reason != exitMACDPeak {
		t.Fatalf("expected macd-peak, got %+v", dec)
	}
}

func TestATRNeverTightensTargets(t *testing.T) {
	cfg := &config.Config{}
	cfg.ScalpMode.TPATRMultiplier, cfg.ScalpMode.SLATRMultiplier = 1.2, 1.5
	if tp, sl := effectiveTPAndSL(cfg, 0.75, 1, 50, 100000); tp != 0.75 || sl != 1 {
		t.Fatalf("0.05%% ATR replaced the configured targets: tp=%v sl=%v", tp, sl)
	}
	if tp, sl := effectiveTPAndSL(cfg, 0.75, 1, 2000, 100000); math.Abs(tp-2.4) > 1e-9 || math.Abs(sl-3) > 1e-9 {
		t.Fatalf("2%% ATR must widen both: tp=%v sl=%v", tp, sl)
	}
}

func useFakeExchange(t *testing.T, url string) {
	oldURL, oldDelay := exchange.BaseURL, exchange.OrderLookupDelay
	exchange.BaseURL, exchange.OrderLookupDelay = url, time.Millisecond
	t.Cleanup(func() { exchange.BaseURL, exchange.OrderLookupDelay = oldURL, oldDelay })
}

// fakeTrader connects a liveTrader to a fake exchange with a flat market.
func fakeTrader(t *testing.T, price float64) (*fakebinance.Server, *liveTrader) {
	s, url := fakebinance.New(t)
	useFakeExchange(t, url)
	s.Balances["USDT"], s.Balances["BTC"] = 1000, 0
	for i := range 200 {
		s.Candles = append(s.Candles, fakebinance.Candle{OpenTime: int64(i) * 60000, Open: price, High: price, Low: price, Close: price, Volume: 1})
	}
	cfg := sampleConfig(t, "sample-binance-config.yml")
	l := &liveTrader{
		dash: quietUI{}, client: exchange.NewClient(), cfg: cfg, symbol: "BTC/USDT", ticker: "BTCUSDT", scoin: "BTC", dcoin: "USDT",
		qty: 0.01, stopLoss: 3, takeProfit: 2.5, buyFactor: 0.9999, sellFactor: 1.0001, roundPrice: 2, roundAmount: 5,
		period: 100, interval: "1m", refresh: time.Millisecond,
	}
	l.init()
	return s, l
}

func runExit(t *testing.T, l *liveTrader, pos *position) exitReason {
	t.Helper()
	done := make(chan exitReason, 1)
	go func() { done <- l.manageExit(pos) }()
	select {
	case r := <-done:
		return r
	case <-time.After(20 * time.Second):
		t.Fatal("the position was never closed")
		return ""
	}
}

func TestStopLossSurvivesFailuresAndPartialFills(t *testing.T) {
	s, l := fakeTrader(t, 50000)
	pos, err := l.open(true, 50000, 1)
	if err != nil || pos == nil {
		t.Fatalf("open: %+v, %v", pos, err)
	}
	if math.Abs(pos.Qty-0.00999) > 1e-9 || math.Abs(pos.Entry-49995) > 1e-6 {
		t.Fatalf("position must reflect the real fill net of commission: %+v", pos)
	}
	sells := 0
	s.Do(func() {
		s.Fail = func(method, path string) int { // two outages while selling
			if method == "POST" {
				if sells++; sells <= 1 {
					return 500
				}
			}
			return 0
		}
		s.FillRatio = func(o *fakebinance.Order) float64 { return 1 }
	})
	s.SetPrice(48000)
	if got := runExit(t, l, pos); got != exitStopLoss {
		t.Fatalf("exit reason %q", got)
	}
	if left := s.Balances["BTC"]; left > 0.00001 {
		t.Fatalf("%.8f BTC left without a stop", left)
	}
}

func TestBearRoundTripRecoversProceeds(t *testing.T) {
	s, l := fakeTrader(t, 50000)
	s.Balances["USDT"], s.Balances["BTC"] = 0, 0.01
	pos, err := l.open(false, 50000, 1)
	if err != nil || pos == nil {
		t.Fatalf("open: %+v, %v", pos, err)
	}
	s.SetPrice(52000)
	if got := runExit(t, l, pos); got != exitStopLoss {
		t.Fatalf("exit reason %q", got)
	}
	if btc := s.Balances["BTC"]; btc < 0.0095 || btc > 0.01 {
		t.Fatalf("bought back %.8f BTC", btc)
	}
}

func TestPartialEntryIsManagedAsAPosition(t *testing.T) {
	s, l := fakeTrader(t, 50000)
	s.FillRatio = func(*fakebinance.Order) float64 { return 0.5 }
	s.OnCancel = nil
	l.cfg.OrderManagement.BuyTimeoutMinutes = 1
	// Cancel from outside, as a timeout would.
	go func() {
		time.Sleep(20 * time.Millisecond)
		s.Do(func() { s.Orders[0].Status = "CANCELED" })
	}()
	pos, err := l.open(true, 50000, 1)
	if err != nil || pos == nil || math.Abs(pos.Qty-0.004995) > 1e-9 {
		t.Fatalf("half-filled entry was abandoned: %+v, %v", pos, err)
	}
}

func TestSameCandleIsNotTradedTwice(t *testing.T) {
	_, l := fakeTrader(t, 50000)
	closed := &exchange.OHLCV{OpenTimes: []int64{7}, Closes: []float64{1}}
	l.lastEntryCandle = 7
	if l.entryApproved(bullSignals(), closed, 100, true) {
		t.Fatal("the signal of an already traded candle must be ignored")
	}
	l.lastEntryCandle = 6
	if !l.entryApproved(bullSignals(), closed, 100, true) {
		t.Fatal("a new candle must be evaluated")
	}
}

func TestSLCooldownIsCapped(t *testing.T) {
	cfg := &config.Config{}
	cfg.ScalpMode.SLCooldown = true
	for n, want := range map[int]time.Duration{1: 0, 2: time.Minute, 3: 2 * time.Minute, 90: 10 * time.Minute} {
		if got := slCooldown(cfg, n); got != want {
			t.Errorf("%d stop-losses: %v, want %v", n, got, want)
		}
	}
}
