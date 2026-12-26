package strategy

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/wferreirauy/binance-bot/config"
	"github.com/wferreirauy/binance-bot/exchange"
)

type fakeFuturesOrder struct {
	id              int64
	client, side    string
	status          string
	qty, exec, avg  float64
	trigger         float64 // conditional orders only
	actual          int64
	algo, published bool
}

// fakeAccount is the signed half of the futures API: one-way, one symbol.
type fakeAccount struct {
	mu       sync.Mutex
	t        *testing.T
	market   *fakeFutures
	position float64
	free     float64
	hedge    bool
	leverage string
	margin   string
	orders   []*fakeFuturesOrder
	income   []map[string]any

	// fail answers a request with an HTTP status and a Binance code before (or,
	// when applied is true, after) it takes effect.
	fail func(method, path string) (status, code int, applied bool)
	// onCancel runs before a stop is canceled.
	onCancel func(*fakeFuturesOrder)
}

func (a *fakeAccount) price() float64 {
	c := a.market.candles.Closes
	return c[len(c)-1]
}

func (a *fakeAccount) execute(side string, qty float64, client string) *fakeFuturesOrder {
	o := &fakeFuturesOrder{id: int64(1000 + len(a.orders)), client: client, side: side, status: "FILLED", qty: qty, exec: qty, avg: a.price(), published: true}
	a.orders = append(a.orders, o)
	if side == "SELL" {
		a.position -= qty
	} else {
		a.position += qty
	}
	a.position = math.Round(a.position*1e8) / 1e8
	return o
}

// trigger runs a resting stop as Binance would.
func (a *fakeAccount) trigger(o *fakeFuturesOrder) {
	o.status = "FINISHED"
	o.actual = a.execute("BUY", -a.position, "algo").id
}

func (a *fakeAccount) stops(status string) []*fakeFuturesOrder {
	a.mu.Lock()
	defer a.mu.Unlock()
	var out []*fakeFuturesOrder
	for _, o := range a.orders {
		if o.algo && o.status == status {
			out = append(out, o)
		}
	}
	return out
}

func (a *fakeAccount) find(match func(*fakeFuturesOrder) bool) *fakeFuturesOrder {
	for _, o := range a.orders {
		if match(o) {
			return o
		}
	}
	return nil
}

// setPrice moves the forming candle and triggers the stops it crosses.
func (a *fakeAccount) setPrice(p float64) {
	a.mu.Lock()
	defer a.mu.Unlock()
	c := a.market.candles
	n := len(c.Closes) - 1
	c.Closes[n], c.Highs[n], c.Lows[n] = p, math.Max(c.Highs[n], p), math.Min(c.Lows[n], p)
	for _, o := range a.orders {
		if o.algo && o.status == "NEW" && p >= o.trigger {
			a.trigger(o)
		}
	}
}

func (a *fakeAccount) serve(w http.ResponseWriter, r *http.Request) bool {
	q := r.URL.Query()
	if q.Get("signature") == "" {
		return false
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	reply := func(status int, v any) {
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(v)
	}
	deny := func(status, code int, msg string) bool {
		reply(status, map[string]any{"code": code, "msg": msg})
		return true
	}
	signed, sig, _ := strings.Cut(r.URL.RawQuery, "&signature=")
	mac := hmac.New(sha256.New, []byte("test-secret"))
	mac.Write([]byte(signed))
	if sig != hex.EncodeToString(mac.Sum(nil)) || r.Header.Get("X-MBX-APIKEY") != "test-key" {
		a.t.Errorf("%s %s: bad signature or key", r.Method, r.URL.Path)
		return deny(401, -1022, "Signature for this request is not valid.")
	}
	status, code, applied := 0, 0, false
	if a.fail != nil {
		status, code, applied = a.fail(r.Method, r.URL.Path)
	}
	if status != 0 && !applied {
		return deny(status, code, "injected")
	}
	answer := func(v any) bool {
		if status != 0 {
			return deny(status, code, "injected after the effect")
		}
		reply(200, v)
		return true
	}
	s := func(v float64) string { return strconv.FormatFloat(v, 'f', -1, 64) }
	num := func(k string) float64 { v, _ := strconv.ParseFloat(q.Get(k), 64); return v }

	switch r.Method + " " + r.URL.Path {
	case "GET /fapi/v1/positionSide/dual":
		return answer(map[string]any{"dualSidePosition": a.hedge})
	case "GET /fapi/v3/positionRisk":
		if a.position == 0 {
			return answer([]any{}) // Binance omits flat symbols
		}
		return answer([]any{map[string]any{"symbol": "BTCUSDT", "positionAmt": s(a.position)}})
	case "GET /fapi/v3/balance":
		return answer([]any{map[string]any{"asset": "USDT", "availableBalance": s(a.free)}})
	case "POST /fapi/v1/marginType":
		if a.margin == q.Get("marginType") {
			return deny(400, -4046, "No need to change margin type.")
		}
		a.margin = q.Get("marginType")
		return answer(map[string]any{"code": 200, "msg": "success"})
	case "POST /fapi/v1/leverage":
		a.leverage = q.Get("leverage")
		return answer(map[string]any{"leverage": int(num("leverage")), "symbol": "BTCUSDT"})
	case "GET /fapi/v1/income":
		out := []any{}
		for _, x := range a.income {
			if x["time"].(int64) >= int64(num("startTime")) {
				out = append(out, x)
			}
		}
		return answer(out)
	case "POST /fapi/v1/order":
		side, qty := q.Get("side"), num("quantity")
		if q.Get("reduceOnly") == "true" && (side != "BUY" || a.position >= 0) {
			return deny(400, -2022, "ReduceOnly Order is rejected.")
		}
		if side == "BUY" && q.Get("reduceOnly") != "true" {
			a.t.Error("a cover must be reduce-only, or it could flip into a long")
		}
		o := a.execute(side, qty, q.Get("newClientOrderId"))
		return answer(map[string]any{"orderId": o.id})
	case "GET /fapi/v1/order":
		o := a.find(func(o *fakeFuturesOrder) bool {
			return !o.algo && (o.client == q.Get("origClientOrderId") || strconv.FormatInt(o.id, 10) == q.Get("orderId"))
		})
		if o == nil {
			return deny(400, -2013, "Order does not exist.")
		}
		return answer(map[string]any{"orderId": o.id, "status": o.status, "executedQty": s(o.exec), "cumQuote": s(o.exec * o.avg)})
	case "GET /fapi/v1/userTrades":
		out := []any{}
		if o := a.find(func(o *fakeFuturesOrder) bool { return strconv.FormatInt(o.id, 10) == q.Get("orderId") }); o != nil && o.published {
			for range 2 { // two partial trades
				out = append(out, map[string]any{"qty": s(o.exec / 2), "quoteQty": s(o.exec * o.avg / 2), "commission": s(o.exec * o.avg / 2 * 0.0005), "commissionAsset": "USDT"})
			}
		}
		return answer(out)
	case "POST /fapi/v1/algoOrder":
		if q.Get("algoType") != "CONDITIONAL" || q.Get("type") != "STOP_MARKET" || q.Get("side") != "BUY" || q.Get("closePosition") != "true" || q.Get("workingType") != "CONTRACT_PRICE" || q.Has("quantity") || q.Has("reduceOnly") {
			a.t.Errorf("invalid stop: %v", q)
		}
		if a.find(func(o *fakeFuturesOrder) bool { return o.algo && o.status == "NEW" }) != nil {
			a.t.Error("two stops at once")
		}
		if num("triggerPrice") <= a.price() {
			return deny(400, -2021, "Order would immediately trigger.")
		}
		a.orders = append(a.orders, &fakeFuturesOrder{id: int64(1000 + len(a.orders)), client: q.Get("clientAlgoId"), side: "BUY", status: "NEW", trigger: num("triggerPrice"), algo: true})
		return answer(map[string]any{"algoStatus": "NEW"})
	case "GET /fapi/v1/algoOrder", "DELETE /fapi/v1/algoOrder":
		o := a.find(func(o *fakeFuturesOrder) bool { return o.algo && o.client == q.Get("clientAlgoId") })
		if o == nil {
			return deny(400, -2013, "Order does not exist.")
		}
		if r.Method == "DELETE" {
			if a.onCancel != nil {
				a.onCancel(o)
			}
			if o.status != "NEW" {
				return deny(400, -2011, "Unknown order sent.")
			}
			o.status = "CANCELED"
			return answer(map[string]any{"code": "200", "msg": "success"})
		}
		actual := ""
		if o.actual != 0 {
			actual = strconv.FormatInt(o.actual, 10)
		}
		return answer(map[string]any{"algoStatus": o.status, "actualOrderId": actual})
	}
	a.t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
	return deny(404, 0, "not found")
}

func newFakeTestnet(t *testing.T) (*fakeAccount, *config.Config, func(time.Duration), func() (*shortTrader, *bytes.Buffer)) {
	t.Setenv(exchange.FuturesTestnetKeyEnv, "test-key")
	t.Setenv(exchange.FuturesTestnetSecretEnv, "test-secret")
	f, advance, _ := newFakeShort(t)
	a := &fakeAccount{t: t, market: f, free: 5000}
	f.account = a
	old := exchange.FuturesTestnetURL
	exchange.FuturesTestnetURL = exchange.FuturesBaseURL
	t.Cleanup(func() { exchange.FuturesTestnetURL = old })
	testnet, err := exchange.NewFuturesTestnet()
	if err != nil {
		t.Fatal(err)
	}
	cfg := sampleConfig(t, "sample-binance-config.yml")
	now := time.UnixMilli(f.candles.OpenTimes[1300]).Add(time.Minute)
	return a, cfg, func(d time.Duration) { now = now.Add(d); advance(d) }, func() (*shortTrader, *bytes.Buffer) {
		var out bytes.Buffer
		tr, err := newShortTrader(cfg, "BTC/USDT", 1000, testnet, &out)
		if err != nil {
			t.Fatal(err)
		}
		tr.now = func() time.Time { return now }
		return tr, &out
	}
}

func openShort(t *testing.T) (*fakeAccount, *shortTrader, func(time.Duration), func() (*shortTrader, *bytes.Buffer)) {
	t.Helper()
	a, _, advance, start := newFakeTestnet(t)
	tr, _ := start()
	tickOK(t, tr)
	oneStop(t, a, tr)
	return a, tr, advance, start
}

func oneStop(t *testing.T, a *fakeAccount, tr *shortTrader) *fakeFuturesOrder {
	t.Helper()
	active := a.stops("NEW")
	if tr.state.Qty <= 0 || a.position != -tr.state.Qty || len(active) != 1 || tr.state.Stop == nil || active[0].client != tr.state.Stop.ClientID {
		t.Fatalf("position %v, books %+v, %d active stops", a.position, tr.state, len(active))
	}
	return active[0]
}

// flat checks that nothing is left and that the books match the fake's fills.
func flat(t *testing.T, a *fakeAccount, tr *shortTrader) {
	t.Helper()
	if a.position != 0 || tr.state.Qty != 0 || tr.state.Pending != nil || tr.state.Stop != nil || len(a.stops("NEW")) != 0 {
		t.Fatalf("not flat: position %v, books %+v, %d stops", a.position, tr.state, len(a.stops("NEW")))
	}
	want := 1000.0
	for _, o := range a.orders {
		v := o.exec * o.avg
		if o.side == "SELL" {
			want += v
		} else {
			want -= v
		}
		want -= v * 0.0005
	}
	for _, x := range a.income {
		v, _ := strconv.ParseFloat(x["income"].(string), 64)
		want += v
	}
	if math.Abs(tr.state.Cash-want) > 1e-6 {
		t.Fatalf("books say %.6f, the exchange %.6f", tr.state.Cash, want)
	}
}

func TestTestnetShortIsProtectedAndUnleveraged(t *testing.T) {
	a, tr, _, _ := openShort(t)
	if a.margin != "ISOLATED" || a.leverage != "1" {
		t.Fatalf("margin %q leverage %q", a.margin, a.leverage)
	}
	if notional := -a.position * a.price(); notional > 1000 {
		t.Fatalf("notional %.2f exceeds the capital", notional)
	}
	before := len(a.orders)
	tickOK(t, tr)
	if len(a.orders) != before {
		t.Fatal("an unchanged market must not send orders")
	}
}

func TestTestnetStopExecutesWhileTheBotIsDown(t *testing.T) {
	a, tr, advance, start := openShort(t)
	a.income = append(a.income, map[string]any{"income": "-0.5", "time": tr.now().UnixMilli() + 1000})
	advance(time.Minute)
	a.setPrice(53000)
	tr, _ = start()
	tickOK(t, tr)
	flat(t, a, tr)
	if tr.state.Trades != 1 || tr.state.Funding != -0.5 {
		t.Fatalf("%+v", tr.state)
	}
}

func TestTestnetStopFollowsPriceDown(t *testing.T) {
	a, tr, advance, _ := openShort(t)
	first := oneStop(t, a, tr).trigger
	a.setPrice(45000)
	advance(fourHours)
	c := a.market.candles
	n := len(c.OpenTimes)
	c.OpenTimes = append(c.OpenTimes, c.OpenTimes[n-1]+fourHours.Milliseconds())
	c.Opens, c.Highs, c.Lows, c.Closes, c.Volumes = append(c.Opens, 45000), append(c.Highs, 45000), append(c.Lows, 45000), append(c.Closes, 45000), append(c.Volumes, 1)
	tickOK(t, tr)
	if second := oneStop(t, a, tr).trigger; second >= first {
		t.Fatalf("the stop went from %.2f to %.2f", first, second)
	}
	a.setPrice(48900)
	tickOK(t, tr)
	flat(t, a, tr)
	if tr.state.Cash <= 1000 {
		t.Fatalf("expected a profit, have %.2f", tr.state.Cash)
	}
}

func TestTestnetStopFiredDuringCancelIsNotCoveredTwice(t *testing.T) {
	a, tr, _, _ := openShort(t)
	a.onCancel = a.trigger
	if err := tr.cover(a.price(), "test"); err != nil {
		t.Fatal(err)
	}
	flat(t, a, tr)
}

func TestTestnetStopRemovedByHandIsRestored(t *testing.T) {
	a, tr, _, _ := openShort(t)
	for _, status := range []string{"CANCELED", "EXPIRED", "REJECTED"} {
		oneStop(t, a, tr).status = status
		tickOK(t, tr)
		oneStop(t, a, tr)
	}
	oneStop(t, a, tr).status = "SOMETHING_NEW"
	if err := tr.tick(); err == nil {
		t.Fatal("an unknown status must be reported, not guessed")
	}
}

func TestTestnetLostResponsesAreNotRepeated(t *testing.T) {
	for _, path := range []string{"/fapi/v1/order", "/fapi/v1/algoOrder"} {
		for _, applied := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s applied=%v", path, applied), func(t *testing.T) {
				a, _, advance, start := newFakeTestnet(t)
				a.fail = func(method, p string) (int, int, bool) {
					if method == "POST" && p == path {
						a.fail = nil
						return 503, 0, applied
					}
					return 0, 0, false
				}
				tr, _ := start()
				if err := tr.tick(); err == nil {
					t.Fatal("an unknown result must be reported")
				}
				tr, _ = start() // the process also dies here
				if !applied {
					_ = tr.tick()
					advance(2 * time.Minute) // never arrived: discarded and sent again
				}
				tickOK(t, tr)
				oneStop(t, a, tr)
			})
		}
	}
}

func TestTestnetRejectedStopIsRetriedAndEnforcedByTheBot(t *testing.T) {
	a, _, _, start := newFakeTestnet(t)
	a.fail = func(method, p string) (int, int, bool) {
		if method == "POST" && p == "/fapi/v1/algoOrder" {
			return 400, -1102, false
		}
		return 0, 0, false
	}
	tr, _ := start()
	if err := tr.tick(); err == nil {
		t.Fatal("a missing stop must be reported")
	}
	a.setPrice(53000)
	tickOK(t, tr)
	flat(t, a, tr)
}

func TestTestnetStopAlreadyCrossedCoversAtOnce(t *testing.T) {
	a, tr, _, _ := openShort(t)
	if err := tr.protect(a.price()-100, a.price()); err != nil {
		t.Fatal(err)
	}
	flat(t, a, tr)
}

func TestTestnetFailedCoverKeepsTheStop(t *testing.T) {
	a, tr, _, _ := openShort(t)
	a.mu.Lock()
	a.market.candles.Closes[1300] = 53000 // without triggering the fake's stop
	a.mu.Unlock()
	a.fail = func(method, p string) (int, int, bool) {
		if method == "POST" && p == "/fapi/v1/order" {
			return 400, -1003, false
		}
		return 0, 0, false
	}
	if err := tr.tick(); err == nil {
		t.Fatal("a failed cover must be reported")
	}
	a.fail = nil
	tickOK(t, tr)
	tickOK(t, tr)
	flat(t, a, tr)
}

func TestTestnetRefusesForeignPositionsAndHedgeMode(t *testing.T) {
	for name, setup := range map[string]func(*fakeAccount){
		"foreign position": func(a *fakeAccount) { a.position = 0.5 },
		"hedge mode":       func(a *fakeAccount) { a.hedge = true },
	} {
		a, _, _, start := newFakeTestnet(t)
		setup(a)
		tr, _ := start()
		if err := tr.tick(); err == nil || len(a.orders) != 0 {
			t.Fatalf("%s: err=%v, %d orders", name, err, len(a.orders))
		}
	}
	a, tr, _, _ := openShort(t)
	a.position = 0 // liquidated or closed by hand; its stop expires
	a.stops("NEW")[0].status = "EXPIRED"
	before := len(a.orders)
	if err := tr.tick(); err == nil || len(a.orders) != before {
		t.Fatalf("a vanished position must stop the bot from trading: %v", err)
	}
}

func TestTestnetWaitsForTradesToBePublished(t *testing.T) {
	a, tr, _, start := openShort(t)
	a.setPrice(53000)
	last := a.orders[len(a.orders)-1]
	last.published = false
	if err := tr.tick(); err == nil || tr.state.Qty == 0 {
		t.Fatal("booked a fill without its commission")
	}
	last.published = true
	tr, _ = start()
	tickOK(t, tr)
	flat(t, a, tr)
}

func TestTestnetCheckLeavesTheAccountFlat(t *testing.T) {
	a, cfg, _, _ := newFakeTestnet(t)
	testnet, _ := exchange.NewFuturesTestnet()
	var out bytes.Buffer
	if err := runTestnetCheck(cfg, "BTC/USDT", testnet, &out); err != nil {
		t.Fatalf("%v\n%s", err, out.String())
	}
	if a.position != 0 || len(a.stops("NEW")) != 0 || len(a.stops("CANCELED")) != 2 {
		t.Fatalf("position %v, stops left %d, canceled %d", a.position, len(a.stops("NEW")), len(a.stops("CANCELED")))
	}

	// A failure halfway must still close the short.
	a, cfg, _, _ = newFakeTestnet(t)
	testnet, _ = exchange.NewFuturesTestnet()
	a.fail = func(method, p string) (int, int, bool) {
		if method == "POST" && p == "/fapi/v1/algoOrder" {
			return 400, -4120, false
		}
		return 0, 0, false
	}
	if err := runTestnetCheck(cfg, "BTC/USDT", testnet, &out); err == nil || a.position != 0 {
		t.Fatalf("err=%v position=%v", err, a.position)
	}
}

func TestTestnetNeedsItsOwnKeys(t *testing.T) {
	t.Setenv(exchange.FuturesTestnetKeyEnv, "")
	t.Setenv(exchange.FuturesTestnetSecretEnv, "")
	if _, err := exchange.NewFuturesTestnet(); err == nil || !strings.Contains(err.Error(), exchange.FuturesTestnetKeyEnv) {
		t.Fatalf("missing keys must be named: %v", err)
	}
	if err := TrendTrade("missing.yml", "BTC/USDT", 1000, TrendOptions{Side: "long", Testnet: true}); err == nil {
		t.Fatal("--testnet with the spot side accepted")
	}
}
