package strategy

import (
	"bytes"
	"math"
	"math/rand"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/wferreirauy/binance-bot/config"
	"github.com/wferreirauy/binance-bot/exchange"
	"github.com/wferreirauy/binance-bot/internal/fakebinance"
)

const fourHours = 4 * time.Hour

// randomMarket is a seeded random walk with trends, so every rule triggers.
func randomMarket(n int, step time.Duration) *exchange.OHLCV {
	rng := rand.New(rand.NewSource(7))
	o := &exchange.OHLCV{}
	price, drift := 50000.0, 0.0
	for i := range n {
		if i%150 == 0 {
			drift = (rng.Float64() - 0.45) * 0.006
		}
		open := price
		price *= math.Exp(drift + rng.NormFloat64()*0.01)
		o.OpenTimes = append(o.OpenTimes, int64(i)*step.Milliseconds())
		o.Opens = append(o.Opens, open)
		o.Closes = append(o.Closes, price)
		o.Highs = append(o.Highs, math.Max(open, price)*(1+0.004*rng.Float64()))
		o.Lows = append(o.Lows, math.Min(open, price)*(1-0.004*rng.Float64()))
		o.Volumes = append(o.Volumes, 1000*rng.Float64())
	}
	return o
}

func TestBacktestHasNoLookAhead(t *testing.T) {
	for _, c := range []struct {
		name, file string
		step       time.Duration
		first      int
	}{{TrendStrategyName, "sample-binance-config.yml", fourHours, 181}, {"scalp-bull", "sample-scalp-config.yml", time.Minute, 420}} {
		cfg := sampleConfig(t, c.file)
		full := randomMarket(2400, c.step)
		opts := BacktestOptions{StopLoss: 1, TakeProfit: 0.5}
		all, err := simulate(cfg, "BTC/USDT", c.name, full, c.first, c.step, opts)
		if err != nil {
			t.Fatal(err)
		}
		if len(all.Trades) < 5 {
			t.Fatalf("%s: only %d trades, the test proves nothing", c.name, len(all.Trades))
		}
		cut := 1500
		part, err := simulate(cfg, "BTC/USDT", c.name, full.Slice(0, cut), c.first, c.step, opts)
		if err != nil {
			t.Fatal(err)
		}
		if len(part.Trades) == 0 {
			t.Fatalf("%s: no trades before the cut", c.name)
		}
		for i, tr := range part.Trades {
			if tr != all.Trades[i] {
				t.Fatalf("%s: trade %d changes when the future is known:\n%+v\n%+v", c.name, i, tr, all.Trades[i])
			}
		}
	}
}

func TestBacktestTakesLossesAndPaysCosts(t *testing.T) {
	cfg := sampleConfig(t, "sample-scalp-config.yml")
	r, err := simulate(cfg, "BTC/USDT", "scalp-bull", randomMarket(2400, time.Minute), 420, time.Minute, BacktestOptions{StopLoss: 1, TakeProfit: 0.5})
	if err != nil {
		t.Fatal(err)
	}
	if r.Losses == 0 || r.CostsPct <= 0 {
		t.Fatalf("losses=%d costs=%.2f%%: the old backtester never closed a losing trade", r.Losses, r.CostsPct)
	}
	balance := r.StartBalance
	for _, tr := range r.Trades {
		balance *= 1 + tr.ReturnPct/100
	}
	if r.Trades[len(r.Trades)-1].ExitTime > 0 && r.Wins+r.Losses != len(r.Trades) {
		t.Fatal("every trade must be a win or a loss")
	}
	if diff := math.Abs(balance-r.EndBalance) / r.StartBalance; diff > 0.02 {
		t.Fatalf("trades compound to %.2f but the balance is %.2f", balance, r.EndBalance)
	}
}

func TestClosesAtIntervalMatchesDirectAggregation(t *testing.T) {
	o := randomMarket(1000, time.Minute)
	for _, i := range []int{600, 601, 604, 999} {
		got := closesAtInterval(o, i, time.Minute, "5m", 20)
		var want []float64
		for g := i / 5; len(want) < 20; g-- {
			want = append([]float64{o.Closes[min(g*5+4, i)]}, want...)
		}
		for k := range want {
			if got[k] != want[k] {
				t.Fatalf("i=%d candle %d: %v != %v", i, k, got[k], want[k])
			}
		}
	}
}

func TestTrendSizeShrinksWithVolatility(t *testing.T) {
	p := config.DefaultTrend
	o := randomMarket(400, fourHours)
	s, err := computeTrendSignals(o, p)
	if err != nil {
		t.Fatal(err)
	}
	if s.AnnualVol <= p.TargetVolPct || math.Abs(s.Fraction*s.AnnualVol-p.TargetVolPct) > 1e-9 {
		t.Fatalf("vol %.1f%% fraction %.2f", s.AnnualVol, s.Fraction)
	}
}

// trendMarket is flat and then breaks out on its last closed candle.
func trendMarket(s *fakebinance.Server, start time.Time) {
	s.Candles = nil
	for i := range 185 {
		c := fakebinance.Candle{OpenTime: start.Add(time.Duration(i) * fourHours).UnixMilli(), Open: 50000, High: 50100, Low: 49900, Close: 50000}
		if i%2 == 0 {
			c.Close = 50050
		}
		s.Candles = append(s.Candles, c)
	}
	last := &s.Candles[183]
	last.Close, last.High = 50500, 50500
	s.Candles[184] = fakebinance.Candle{OpenTime: s.Candles[184].OpenTime, Open: 50500, High: 50500, Low: 50500, Close: 50500}
}

func newFakeTrend(t *testing.T, live bool) (*fakebinance.Server, *config.Config, func() (*trendTrader, *bytes.Buffer)) {
	s, url := fakebinance.New(t)
	useFakeExchange(t, url)
	s.Balances["USDT"], s.Balances["BTC"] = 5000, 0
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	trendMarket(s, start)
	now := start.Add(184*fourHours + time.Minute)
	cfg := sampleConfig(t, "sample-binance-config.yml")
	return s, cfg, func() (*trendTrader, *bytes.Buffer) {
		var out bytes.Buffer
		tr, err := newTrendTrader(cfg, "BTC/USDT", 1000, live, &out)
		if err != nil {
			t.Fatal(err)
		}
		tr.now = func() time.Time { return now }
		return tr, &out
	}
}

func TestTrendPaperNeverSendsOrders(t *testing.T) {
	s, _, start := newFakeTrend(t, false)
	tr, _ := start()
	if err := tr.tick(); err != nil {
		t.Fatal(err)
	}
	if tr.state.Qty <= 0 {
		t.Fatal("expected a simulated entry on the breakout")
	}
	s.SetPrice(45000)
	if err := tr.tick(); err != nil {
		t.Fatal(err)
	}
	if tr.state.Qty != 0 || tr.state.Cash >= 1000 {
		t.Fatalf("expected a simulated losing exit: %+v", tr.state)
	}
	if len(s.Orders) != 0 {
		t.Fatalf("paper mode sent %d orders", len(s.Orders))
	}
}

func TestTrendLiveRestartKeepsTheStop(t *testing.T) {
	s, _, start := newFakeTrend(t, true)
	tr, _ := start()
	if err := tr.tick(); err != nil {
		t.Fatal(err)
	}
	if len(s.Orders) != 2 || s.Balances["USDT"] < 4000 { // entry + stop
		t.Fatalf("orders=%d, USDT=%.2f: must invest at most the assigned capital", len(s.Orders), s.Balances["USDT"])
	}
	if err := tr.tick(); err != nil || len(s.Orders) != 2 {
		t.Fatalf("second tick on the same candle traded again: %d orders, %v", len(s.Orders), err)
	}

	tr, out := start() // process restarted
	if tr.state.Qty <= 0 || !strings.Contains(out.String(), "Resuming") {
		t.Fatalf("position forgotten: %+v", tr.state)
	}
	s.SetPrice(45000)
	if err := tr.tick(); err != nil {
		t.Fatal(err)
	}
	if s.Balances["BTC"] > 0.00001 || tr.state.Qty != 0 {
		t.Fatalf("stop not executed after restart: %.8f BTC", s.Balances["BTC"])
	}
	if math.Abs(tr.state.Cash-(1000+s.Balances["USDT"]-5000)) > 0.01 {
		t.Fatalf("books say %.4f, account says %.4f", tr.state.Cash, 1000+s.Balances["USDT"]-5000)
	}
}

func TestTrendRecoversOrderSentBeforeACrash(t *testing.T) {
	s, _, start := newFakeTrend(t, true)
	tr, _ := start()
	s.LoseResponse = func(*fakebinance.Order) bool { // executed, then everything goes dark
		s.Fail = func(_, path string) int {
			if path == "/order" {
				return 503
			}
			return 0
		}
		return true
	}
	if err := tr.tick(); err == nil {
		t.Fatal("expected an error while the exchange is unreachable")
	}
	s.Do(func() { s.Fail, s.LoseResponse = nil, nil })

	tr, _ = start()
	if err := tr.tick(); err != nil {
		t.Fatal(err)
	}
	held := s.Balances["BTC"]
	for _, o := range s.Active() {
		held += o.Qty
	}
	if len(s.Orders) != 2 || s.Orders[1].Type != "STOP_LOSS" || math.Abs(tr.state.Qty-held) > 1e-9 {
		t.Fatalf("%d orders, state %.8f, account %.8f", len(s.Orders), tr.state.Qty, held)
	}
}

func TestTrendSkipsStaleBreakout(t *testing.T) {
	s, _, start := newFakeTrend(t, true)
	tr, _ := start()
	late := tr.now().Add(3 * time.Hour)
	tr.now = func() time.Time { return late }
	if err := tr.tick(); err != nil {
		t.Fatal(err)
	}
	if len(s.Orders) != 0 {
		t.Fatal("joined a breakout three hours late")
	}
}

func TestTrendRefusesCorruptState(t *testing.T) {
	_, cfg, start := newFakeTrend(t, true)
	tr, _ := start()
	if err := os.WriteFile(tr.path, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := newTrendTrader(cfg, "BTC/USDT", 1000, true, &bytes.Buffer{}); err == nil {
		t.Fatal("a corrupt state must stop the bot, not reset it")
	}
}

// enteredTrend returns a live trader holding a position with its stop resting.
func enteredTrend(t *testing.T) (*fakebinance.Server, *trendTrader, func() (*trendTrader, *bytes.Buffer)) {
	t.Helper()
	s, _, start := newFakeTrend(t, true)
	tr, _ := start()
	if err := tr.tick(); err != nil {
		t.Fatal(err)
	}
	assertOneStop(t, s, tr)
	return s, tr, start
}

func assertOneStop(t *testing.T, s *fakebinance.Server, tr *trendTrader) *fakebinance.Order {
	t.Helper()
	active := s.Active()
	if len(active) != 1 || active[0].Type != "STOP_LOSS" || tr.state.Stop == nil || active[0].ClientID != tr.state.Stop.ClientID {
		t.Fatalf("expected exactly the tracked stop on Binance, got %d orders, state %+v", len(active), tr.state.Stop)
	}
	if missing := tr.state.Qty - active[0].Qty; missing < 0 || missing >= 0.00001 {
		t.Fatalf("stop covers %.8f of %.8f", active[0].Qty, tr.state.Qty)
	}
	return active[0]
}

func assertFlat(t *testing.T, s *fakebinance.Server, tr *trendTrader) {
	t.Helper()
	if n := len(s.Active()); n != 0 {
		t.Fatalf("%d orders left on Binance", n)
	}
	sold := 0.0
	for _, o := range s.Orders {
		if o.Side == "SELL" {
			sold += o.Executed
		}
	}
	if bought := s.Orders[0].Executed; sold > bought || bought*0.999-sold > 0.00001 {
		t.Fatalf("bought %.8f, sold %.8f", bought, sold)
	}
	if account := 1000 + s.Balances["USDT"] - 5000; tr.state.Qty != 0 || tr.state.Stop != nil || math.Abs(tr.state.Cash-account) > 0.01 {
		t.Fatalf("books %+v do not match the account (%.4f)", tr.state, account)
	}
}

// nextCandle closes the forming candle at the given price and opens another.
func nextCandle(s *fakebinance.Server, tr *trendTrader, high, closePrice float64) {
	s.Do(func() {
		c := &s.Candles[len(s.Candles)-1]
		c.High, c.Low, c.Close = max(c.High, high), min(c.Low, closePrice), closePrice
		s.Candles = append(s.Candles, fakebinance.Candle{OpenTime: c.OpenTime + fourHours.Milliseconds(), Open: closePrice, High: closePrice, Low: closePrice, Close: closePrice})
	})
	now := tr.now().Add(fourHours)
	tr.now = func() time.Time { return now }
}

func TestExchangeStopWorksWhileTheBotIsDown(t *testing.T) {
	s, tr, start := enteredTrend(t)
	s.SetPrice(tr.state.Stop.Price - 200) // nobody is running
	s.SetPrice(50500)                     // and the price has already recovered

	tr, _ = start()
	if err := tr.tick(); err != nil {
		t.Fatal(err)
	}
	assertFlat(t, s, tr)
}

func TestExchangeStopFollowsTheTrend(t *testing.T) {
	s, tr, _ := enteredTrend(t)
	before := tr.state.Stop.Price
	s.SetPrice(52000)
	if err := tr.tick(); err != nil {
		t.Fatal(err)
	}
	if tr.state.Stop.Price != before {
		t.Fatal("the stop must move once per closed candle, as in the backtest")
	}
	nextCandle(s, tr, 52000, 52000)
	if err := tr.tick(); err != nil {
		t.Fatal(err)
	}
	if got := assertOneStop(t, s, tr); got.StopPrice <= before {
		t.Fatalf("stop did not rise: %.2f -> %.2f", before, got.StopPrice)
	}
	orders := len(s.Orders)
	for range 3 {
		if err := tr.tick(); err != nil {
			t.Fatal(err)
		}
	}
	if len(s.Orders) != orders {
		t.Fatal("the stop is being replaced without a reason")
	}
}

func TestStopCanceledByTheUserIsRestored(t *testing.T) {
	s, tr, _ := enteredTrend(t)
	s.CancelByUser(s.Active()[0])
	if err := tr.tick(); err != nil {
		t.Fatal(err)
	}
	assertOneStop(t, s, tr)
}

func TestChannelExitReleasesTheStop(t *testing.T) {
	s, tr, _ := enteredTrend(t)
	tr.params.ATRMultiplier = 40 // keep the trailing stop out of the way
	nextCandle(s, tr, 50500, 49800)
	if err := tr.tick(); err != nil {
		t.Fatal(err)
	}
	assertFlat(t, s, tr)
}

func TestStopExecutedDuringCancelIsNotSoldTwice(t *testing.T) {
	s, tr, _ := enteredTrend(t)
	tr.params.ATRMultiplier = 40
	s.OnCancel = func(o *fakebinance.Order) {
		s.Balances["BTC"] += o.Qty
		s.Execute(o, o.Qty)
	}
	nextCandle(s, tr, 50500, 49800)
	// The cancel is rejected because the order just filled; that is not an error
	// for the books.
	if err := tr.tick(); err != nil {
		t.Fatal(err)
	}
	assertFlat(t, s, tr)
}

func TestLostStopResponseDoesNotDuplicateIt(t *testing.T) {
	s, _, start := newFakeTrend(t, true)
	s.LoseResponse = func(o *fakebinance.Order) bool { return o.Type == "STOP_LOSS" }
	tr, _ := start()
	if err := tr.tick(); err != nil {
		t.Fatal(err)
	}
	assertOneStop(t, s, tr)
}

func TestFailedExitRestoresTheStop(t *testing.T) {
	s, tr, _ := enteredTrend(t)
	tr.params.ATRMultiplier = 40
	nextCandle(s, tr, 50500, 49800)
	posts := 0
	s.Fail = func(method, _ string) int {
		if method == "POST" {
			if posts++; posts == 1 {
				return 418 // the market sell is refused
			}
		}
		return 0
	}
	first := tr.tick()
	if first == nil {
		t.Fatal("the failed exit must be reported")
	}
	if tr.state.Pending == nil {
		assertOneStop(t, s, tr)
	}
	later := tr.now().Add(2 * time.Minute)
	tr.now = func() time.Time { return later }
	if err := tr.tick(); err != nil {
		t.Fatal(err)
	}
	assertFlat(t, s, tr)
}

func TestBotStillSellsWhenBinanceHasNoStop(t *testing.T) {
	s, _, start := newFakeTrend(t, true)
	posts := 0
	s.Fail = func(method, _ string) int {
		if method == "POST" {
			if posts++; posts == 2 {
				return 418
			}
		}
		return 0
	}
	tr, _ := start()
	if err := tr.tick(); err == nil || tr.state.Qty <= 0 {
		t.Fatalf("a missing stop must be reported: %v, %+v", err, tr.state)
	}
	s.SetPrice(45000)
	if err := tr.tick(); err != nil {
		t.Fatal(err)
	}
	assertFlat(t, s, tr)
}
