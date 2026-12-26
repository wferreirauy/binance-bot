package strategy

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/wferreirauy/binance-bot/config"
	"github.com/wferreirauy/binance-bot/exchange"
)

// fakeFutures serves candles and funding like fapi.binance.com. Any method other
// than GET fails the test: the short side must never send orders.
type fakeFutures struct {
	candles *exchange.OHLCV
	funding []exchange.FundingRate
	account *fakeAccount // testnet tests only
}

func (f *fakeFutures) serve(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if f.account != nil && f.account.serve(w, r) {
			return
		}
		if r.Method != http.MethodGet {
			t.Errorf("%s %s: the simulated short sent a request that can change the account", r.Method, r.URL.Path)
		}
		num := func(k string, def int64) int64 {
			if v, err := strconv.ParseInt(r.URL.Query().Get(k), 10, 64); err == nil {
				return v
			}
			return def
		}
		from, to, limit := num("startTime", -1), num("endTime", math.MaxInt64), int(num("limit", 500))
		var out any
		switch r.URL.Path {
		case "/fapi/v1/klines":
			rows := [][]any{}
			s := func(v float64) string { return strconv.FormatFloat(v, 'f', -1, 64) }
			for i, at := range f.candles.OpenTimes {
				if at >= from && at <= to {
					c := f.candles
					rows = append(rows, []any{at, s(c.Opens[i]), s(c.Highs[i]), s(c.Lows[i]), s(c.Closes[i]), "1", at + 1, "0", 1, "0", "0", "0"})
				}
			}
			if len(rows) > limit && from >= 0 {
				rows = rows[:limit]
			} else if len(rows) > limit {
				rows = rows[len(rows)-limit:]
			}
			out = rows
		case "/fapi/v1/fundingRate":
			rows := []map[string]any{}
			for _, x := range f.funding {
				if x.Time >= from && x.Time <= to && len(rows) < limit {
					rows = append(rows, map[string]any{"fundingTime": x.Time, "fundingRate": fmt.Sprint(x.Rate), "markPrice": fmt.Sprint(x.MarkPrice)})
				}
			}
			out = rows
		case "/fapi/v1/exchangeInfo":
			out = map[string]any{"symbols": []any{map[string]any{"symbol": "BTCUSDT", "baseAsset": "BTC", "quoteAsset": "USDT", "filters": []any{
				map[string]any{"filterType": "MARKET_LOT_SIZE", "minQty": "0.001", "stepSize": "0.001"},
				map[string]any{"filterType": "MIN_NOTIONAL", "notional": "50"},
			}}}}
		default:
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(out)
	}))
	t.Cleanup(ts.Close)
	old, delay := exchange.FuturesBaseURL, exchange.OrderLookupDelay
	exchange.FuturesBaseURL, exchange.OrderLookupDelay = ts.URL, time.Millisecond
	t.Cleanup(func() { exchange.FuturesBaseURL, exchange.OrderLookupDelay = old, delay })
}

// inverted turns rallies into declines so the short rules trigger often.
func inverted(o *exchange.OHLCV) *exchange.OHLCV {
	out := &exchange.OHLCV{OpenTimes: o.OpenTimes, Volumes: o.Volumes}
	inv := func(v float64) float64 { return 50000 * 50000 / v }
	for i := range o.Closes {
		out.Opens = append(out.Opens, inv(o.Opens[i]))
		out.Closes = append(out.Closes, inv(o.Closes[i]))
		out.Highs = append(out.Highs, inv(o.Lows[i]))
		out.Lows = append(out.Lows, inv(o.Highs[i]))
	}
	return out
}

func TestShortBacktestHasNoLookAheadAndAddsUp(t *testing.T) {
	cfg := sampleConfig(t, "sample-binance-config.yml")
	full := inverted(randomMarket(5000, fourHours))
	run := func(o *exchange.OHLCV, funding []exchange.FundingRate) *BacktestResult {
		r, err := simulate(cfg, "BTC/USDT", TrendShortStrategyName, o, 1200, fourHours, BacktestOptions{funding: funding})
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	all, part := run(full, nil), run(full.Slice(0, 3500), nil)
	if len(part.Trades) < 3 || all.Wins == 0 || all.Losses == 0 {
		t.Fatalf("%d trades, %d wins, %d losses: the test proves nothing", len(part.Trades), all.Wins, all.Losses)
	}
	for i, tr := range part.Trades {
		if tr != all.Trades[i] {
			t.Fatalf("trade %d changes when the future is known", i)
		}
		if won := tr.ReturnPct > 0; won && tr.ExitPrice >= tr.EntryPrice {
			t.Fatalf("a short cannot win when price rises: %+v", tr)
		}
	}

	var funding []exchange.FundingRate
	for i := 0; i < len(full.OpenTimes); i += 2 {
		funding = append(funding, exchange.FundingRate{Time: full.OpenTimes[i] + 5, Rate: 0.0001})
	}
	paid := run(full, funding)
	if paid.FundingPct <= 0 || paid.EndBalance <= all.EndBalance {
		t.Fatalf("a positive rate must pay the short: funding %.3f%%, %.2f vs %.2f", paid.FundingPct, paid.EndBalance, all.EndBalance)
	}
}

func TestShortNeedsBearRegime(t *testing.T) {
	p := (&config.Config{}).TrendParams()
	o := &exchange.OHLCV{}
	add := func(price float64) {
		o.OpenTimes = append(o.OpenTimes, int64(len(o.Closes))*fourHours.Milliseconds())
		o.Opens, o.Closes = append(o.Opens, price), append(o.Closes, price)
		o.Highs, o.Lows = append(o.Highs, price+50), append(o.Lows, price-50)
	}
	for range 1000 {
		add(20000) // the long average stays far below the breakdown
	}
	for range 199 {
		add(50000)
	}
	add(49000)
	s, err := computeShortSignals(o, p, fourHours)
	if err != nil {
		t.Fatal(err)
	}
	if s.Close >= s.EntryLevel || s.Enter {
		t.Fatalf("a new low above the 200-day average is not a short: %+v", s)
	}
}

// fallingMarket is flat for 200 days and then breaks down on its last closed candle.
func newFakeShort(t *testing.T) (*fakeFutures, func(time.Duration), func() (*shortTrader, *bytes.Buffer)) {
	f := &fakeFutures{candles: &exchange.OHLCV{}}
	start := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
	c := f.candles
	for i := range 1301 {
		price := 50000 + 50*float64(i%2)
		c.OpenTimes = append(c.OpenTimes, start.Add(time.Duration(i)*fourHours).UnixMilli())
		c.Opens, c.Closes = append(c.Opens, 50000), append(c.Closes, price)
		c.Highs, c.Lows, c.Volumes = append(c.Highs, 50100), append(c.Lows, 49900), append(c.Volumes, 1)
	}
	c.Closes[1299], c.Lows[1299] = 49500, 49500
	c.Opens[1300], c.Highs[1300], c.Lows[1300], c.Closes[1300] = 49500, 49500, 49500, 49500
	f.serve(t)
	now := start.Add(1300*fourHours + time.Minute)
	cfg := sampleConfig(t, "sample-binance-config.yml")
	return f, func(d time.Duration) { now = now.Add(d) }, func() (*shortTrader, *bytes.Buffer) {
		var out bytes.Buffer
		tr, err := newShortTrader(cfg, "BTC/USDT", 1000, nil, &out)
		if err != nil {
			t.Fatal(err)
		}
		tr.now = func() time.Time { return now }
		return tr, &out
	}
}

func tickOK(t *testing.T, tr *shortTrader) {
	t.Helper()
	if err := tr.tick(); err != nil {
		t.Fatal(err)
	}
}

func TestPaperShortRoundTrip(t *testing.T) {
	f, advance, start := newFakeShort(t)
	tr, _ := start()
	tickOK(t, tr)
	st := tr.state
	if st.Qty <= 0 || st.Qty*st.Entry > 1000 {
		t.Fatalf("expected a short of at most the capital: %+v", st)
	}

	// One settlement is booked exactly once, also across a restart.
	advance(10 * time.Minute)
	f.funding = []exchange.FundingRate{{Time: tr.now().UnixMilli() - 1000, Rate: 0.001, MarkPrice: 49000}}
	tickOK(t, tr)
	want := st.Cash + st.Qty*49000*0.001
	if math.Abs(tr.state.Cash-want) > 1e-9 {
		t.Fatalf("cash %.6f, want %.6f after funding", tr.state.Cash, want)
	}
	tr, _ = start()
	tickOK(t, tr)
	if math.Abs(tr.state.Cash-want) > 1e-9 || tr.state.Qty != st.Qty {
		t.Fatalf("restart changed the position or booked funding twice: %+v", tr.state)
	}

	// Price drops, the stop follows, and a bounce closes with a profit.
	last := len(f.candles.Closes) - 1
	f.candles.Closes[last], f.candles.Lows[last] = 45000, 45000
	tickOK(t, tr)
	if tr.state.Qty == 0 {
		t.Fatal("closed a winning short without a reason")
	}
	advance(fourHours)
	c := f.candles
	c.OpenTimes = append(c.OpenTimes, c.OpenTimes[last]+fourHours.Milliseconds())
	c.Opens, c.Highs, c.Lows, c.Closes, c.Volumes = append(c.Opens, 45000), append(c.Highs, 48800), append(c.Lows, 45000), append(c.Closes, 48800), append(c.Volumes, 1)
	tickOK(t, tr)
	if tr.state.Qty != 0 || tr.state.Trades != 1 || tr.state.Cash <= 1000 {
		t.Fatalf("expected a profitable stop above the lowest price: %+v", tr.state)
	}
}

func TestPaperShortStopLimitsTheLoss(t *testing.T) {
	f, _, start := newFakeShort(t)
	tr, _ := start()
	tickOK(t, tr)
	last := len(f.candles.Closes) - 1
	f.candles.Closes[last], f.candles.Highs[last] = 52000, 52000
	tickOK(t, tr)
	if tr.state.Qty != 0 || tr.state.Cash >= 1000 || tr.state.Cash < 930 {
		t.Fatalf("expected a limited loss: %+v", tr.state)
	}
}

func TestPaperShortSkipsStaleBreakdown(t *testing.T) {
	_, advance, start := newFakeShort(t)
	advance(3 * time.Hour)
	tr, _ := start()
	tickOK(t, tr)
	if tr.state.Qty != 0 {
		t.Fatal("joined a breakdown three hours late")
	}
}

func TestShortRefusesLiveAndUnknownSide(t *testing.T) {
	if err := TrendTrade("missing.yml", "BTC/USDT", 1000, TrendOptions{Side: "short", Live: true}); err == nil || !bytes.Contains([]byte(err.Error()), []byte("only to the testnet")) {
		t.Fatalf("live shorts must be refused before anything else: %v", err)
	}
	if err := TrendTrade("missing.yml", "BTC/USDT", 1000, TrendOptions{Side: "down"}); err == nil {
		t.Fatal("unknown side accepted")
	}
}
