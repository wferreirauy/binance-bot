package exchange

import (
	"errors"
	"math"
	"testing"
	"time"

	"github.com/wferreirauy/binance-bot/internal/fakebinance"
)

var btc = &SymbolFilters{MinNotional: 5, MinQty: 0.00001, StepSize: 0.00001, BaseAsset: "BTC", QuoteAsset: "USDT"}

func near(a, b float64) bool { return math.Abs(a-b) < 1e-9 }

func fake(t *testing.T) *fakebinance.Server {
	s, url := fakebinance.New(t)
	oldURL, oldDelay := BaseURL, OrderLookupDelay
	BaseURL, OrderLookupDelay = url, time.Millisecond
	t.Cleanup(func() { BaseURL, OrderLookupDelay = oldURL, oldDelay })
	s.Balances["USDT"], s.Balances["BTC"] = 1000, 1
	s.Candles = []fakebinance.Candle{{OpenTime: 1, Open: 50000, High: 50000, Low: 50000, Close: 50000}}
	return s
}

func TestAdjustQuantityKeepsBTCSize(t *testing.T) {
	// Before v0.15.0 the price precision (2) was applied here: 0.001 BTC became
	// 0 and 0.005 BTC became 0.01.
	for _, qty := range []float64{0.001, 0.004, 0.005, 0.012, 0.03} {
		if got, raised := AdjustQuantity(qty, 49000, btc, 5); !near(got, qty) || raised {
			t.Errorf("AdjustQuantity(%v) = %v, %v", qty, got, raised)
		}
	}
	if got, _ := AdjustQuantity(0.0012399, 49000, btc, 5); !near(got, 0.00123) {
		t.Errorf("must round down, got %v", got)
	}
	if got, raised := AdjustQuantity(0.00001, 50000, btc, 5); !raised || got*50000 < 5 {
		t.Errorf("must be raised to the minimum notional, got %v", got)
	}
	if got := AdjustQuantityDown(0.0019999, 49000, btc, 3); !near(got, 0.001) {
		t.Errorf("AdjustQuantityDown rounded up: %v", got)
	}
}

func TestGrossTargetCoversCosts(t *testing.T) {
	gross := GrossTargetPct(0.5, 0.1, 0.05)
	if net := ((1+gross/100)*0.999*0.999 - 1) * 100; net < 0.5 {
		t.Fatalf("a %.3f%% move leaves %.3f%%, less than the 0.5%% requested", gross, net)
	}
}

func TestSymbolFiltersAreCached(t *testing.T) {
	s := fake(t)
	for range 3 {
		if _, err := GetSymbolFilters("BTCUSDT"); err != nil {
			t.Fatal(err)
		}
	}
	if n := s.Requests["GET /exchangeInfo"]; n != 1 {
		t.Fatalf("expected 1 request, got %d", n)
	}
}

func TestLostResponseDoesNotLoseTheOrder(t *testing.T) {
	s := fake(t)
	s.LoseResponse = func(*fakebinance.Order) bool { return true }
	order, err := NewMarketOrderWithPrice("BTCUSDT", "BUY", 0.01, 50000)
	if err != nil || order.OrderID != 1 {
		t.Fatalf("order must be found by client ID: %+v, %v", order, err)
	}
	if len(s.Orders) != 1 {
		t.Fatalf("the order was sent %d times", len(s.Orders))
	}
}

func TestUnreachableExchangeIsReportedAsUnknown(t *testing.T) {
	s := fake(t)
	s.Fail = func(method, path string) int {
		if path == "/order" {
			return 503
		}
		return 0
	}
	if _, err := NewMarketOrderWithPrice("BTCUSDT", "BUY", 0.01, 50000); !errors.Is(err, ErrOrderStateUnknown) {
		t.Fatalf("expected ErrOrderStateUnknown, got %v", err)
	}
}

func TestOrderFillUsesRealTradesAndCommission(t *testing.T) {
	fake(t)
	order, err := NewMarketOrderWithPrice("BTCUSDT", "BUY", 0.01, 50000)
	if err != nil {
		t.Fatal(err)
	}
	fill, err := GetOrderFill("BTCUSDT", order.OrderID, "BUY")
	if err != nil {
		t.Fatal(err)
	}
	if !near(fill.AvgPrice(), 50000) || !near(fill.NetQty, 0.00999) || !near(fill.NetQuote, 500) {
		t.Fatalf("unexpected fill %+v", fill)
	}
}

func TestWaitSurvivesNetworkErrors(t *testing.T) {
	s := fake(t)
	order, err := NewMarketOrderWithPrice("BTCUSDT", "BUY", 0.01, 50000)
	if err != nil {
		t.Fatal(err)
	}
	failures := 3
	s.Do(func() {
		s.Fail = func(string, string) int {
			if failures > 0 {
				failures--
				return 502
			}
			return 0
		}
	})
	seen := 0
	r, err := WaitForManagedOrder("BTCUSDT", order.OrderID, "BUY", 0, time.Millisecond, "keep", func(error) { seen++ })
	if err != nil || r.Order.Status != "FILLED" || seen != 3 {
		t.Fatalf("got %+v, %v after %d errors", r, err, seen)
	}
}

func TestWaitDetectsFillDuringCancel(t *testing.T) {
	s := fake(t)
	s.FillRatio = func(*fakebinance.Order) float64 { return 0 }
	s.OnCancel = func(o *fakebinance.Order) { s.Execute(o, o.Qty) }
	order, err := NewOrder("BTCUSDT", "BUY", 0.01, 49000)
	if err != nil {
		t.Fatal(err)
	}
	r, err := WaitForManagedOrder("BTCUSDT", order.OrderID, "BUY", time.Millisecond, time.Millisecond, "keep", nil)
	if err != nil || r.Order.Status != "FILLED" || !near(r.ExecutedQty, 0.01) {
		t.Fatalf("the fill was missed: %+v, %v", r, err)
	}
}

func TestWaitReportsPartialFillOnTimeout(t *testing.T) {
	s := fake(t)
	s.FillRatio = func(*fakebinance.Order) float64 { return 0.4 }
	order, err := NewOrder("BTCUSDT", "BUY", 0.01, 49000)
	if err != nil {
		t.Fatal(err)
	}
	r, err := WaitForManagedOrder("BTCUSDT", order.OrderID, "BUY", time.Millisecond, time.Millisecond, "keep", nil)
	if err != nil || !r.TimedOut || !r.PartiallyFilled || !near(r.ExecutedQty, 0.004) {
		t.Fatalf("got %+v, %v", r, err)
	}
}

func TestOHLCVRangePagesInOrderAndSkipsFormingCandle(t *testing.T) {
	s := fake(t)
	s.Candles = nil
	for i := range 2500 {
		p := float64(i + 1)
		s.Candles = append(s.Candles, fakebinance.Candle{OpenTime: int64(i) * 60000, Open: p, High: p, Low: p, Close: p})
	}
	o, err := GetOHLCVRange(NewClient(), "BTCUSDT", "1m", time.UnixMilli(0), time.UnixMilli(2400*60000+30000))
	if err != nil || len(o.Closes) != 2400 {
		t.Fatalf("got %d candles, %v", len(o.Closes), err)
	}
	for i, c := range o.Closes {
		if c != float64(i+1) || o.OpenTimes[i] != int64(i)*60000 {
			t.Fatalf("candle %d out of order", i)
		}
	}
}
