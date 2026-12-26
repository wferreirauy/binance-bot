// Package fakebinance is an in-memory Binance spot API for tests. It charges a
// 0.1% commission in the received asset and lets tests inject failures.
package fakebinance

import (
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
)

type Candle struct {
	OpenTime                       int64
	Open, High, Low, Close, Volume float64
}

type Order struct {
	ID            int64
	ClientID      string
	Side, Type    string
	Qty, Price    float64
	StopPrice     float64
	Executed      float64
	ExecutedPrice float64
	Status        string
}

type Server struct {
	mu       sync.Mutex
	Balances map[string]float64
	Candles  []Candle // served for every interval
	Orders   []*Order
	Requests map[string]int

	// Fail returns a non-zero HTTP status to answer a request with an error.
	Fail func(method, path string) int
	// FillRatio decides how much of a new order executes at once (default 1).
	FillRatio func(o *Order) float64
	// LoseResponse makes a create succeed on the exchange but fail on the wire.
	LoseResponse func(o *Order) bool
	// OnCancel runs before a cancel is processed.
	OnCancel func(o *Order)
}

const feeRate = 0.001

func New(t *testing.T) (*Server, string) {
	t.Helper()
	s := &Server{Balances: map[string]float64{}, Requests: map[string]int{}}
	ts := httptest.NewServer(http.HandlerFunc(s.serve))
	t.Cleanup(ts.Close)
	return s, ts.URL
}

// Do runs fn with the server locked, to inspect or change its state safely.
func (s *Server) Do(fn func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	fn()
}

func (s *Server) SetPrice(p float64) {
	s.Do(func() {
		c := &s.Candles[len(s.Candles)-1]
		c.Close = p
		c.High, c.Low = max(c.High, p), min(c.Low, p)
		for _, o := range s.Orders {
			if o.Type == "STOP_LOSS" && o.Status == "NEW" && p <= o.StopPrice {
				s.unlock(o)
				s.Execute(o, o.Qty)
			}
		}
	})
}

// A resting stop locks the BTC it would sell, as on the real exchange.
func (s *Server) unlock(o *Order) {
	if o.Type == "STOP_LOSS" {
		s.Balances["BTC"] += o.Qty - o.Executed
	}
}

// CancelByUser cancels an order as if done from the Binance app.
func (s *Server) CancelByUser(o *Order) {
	s.Do(func() {
		s.unlock(o)
		o.Status = "CANCELED"
	})
}

// Active returns the orders still resting on the exchange.
func (s *Server) Active() []*Order {
	var out []*Order
	s.Do(func() {
		for _, o := range s.Orders {
			if o.Status == "NEW" || o.Status == "PARTIALLY_FILLED" {
				out = append(out, o)
			}
		}
	})
	return out
}

// Execute fills part of an order at its price or the market's.
func (s *Server) Execute(o *Order, qty float64) {
	price := o.Price
	if price == 0 {
		price = s.Candles[len(s.Candles)-1].Close
	}
	o.Executed += qty
	o.ExecutedPrice = price
	o.Status = "PARTIALLY_FILLED"
	if o.Executed >= o.Qty-1e-12 {
		o.Status = "FILLED"
	}
	if o.Side == "BUY" {
		s.Balances["USDT"] -= qty * price
		s.Balances["BTC"] += qty * (1 - feeRate)
	} else {
		s.Balances["BTC"] -= qty
		s.Balances["USDT"] += qty * price * (1 - feeRate)
	}
}

func apiError(w http.ResponseWriter, code int, msg string) {
	w.WriteHeader(http.StatusBadRequest)
	fmt.Fprintf(w, `{"code":%d,"msg":%q}`, code, msg)
}

func f(v float64) string { return strconv.FormatFloat(v, 'f', 8, 64) }

func (s *Server) orderJSON(o *Order) map[string]any {
	return map[string]any{
		"symbol": "BTCUSDT", "orderId": o.ID, "clientOrderId": o.ClientID, "price": f(o.Price), "origQty": f(o.Qty),
		"executedQty": f(o.Executed), "cummulativeQuoteQty": f(o.Executed * o.ExecutedPrice), // sic, as Binance spells it
		"status": o.Status, "type": o.Type, "side": o.Side,
	}
}

func (s *Server) serve(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	path := strings.TrimPrefix(r.URL.Path, "/api/v3")
	s.Requests[r.Method+" "+path]++
	if s.Fail != nil {
		if status := s.Fail(r.Method, path); status != 0 {
			w.WriteHeader(status)
			return
		}
	}
	_ = r.ParseForm()
	reply := func(v any) { _ = json.NewEncoder(w).Encode(v) }
	find := func() *Order {
		for _, o := range s.Orders {
			if strconv.FormatInt(o.ID, 10) == r.Form.Get("orderId") || (o.ClientID != "" && o.ClientID == r.Form.Get("origClientOrderId")) {
				return o
			}
		}
		return nil
	}

	switch r.Method + " " + path {
	case "GET /exchangeInfo":
		if r.Form.Get("symbol") != "BTCUSDT" {
			apiError(w, -1121, "Invalid symbol: the fake refuses the unfiltered 18 MB request.")
			return
		}
		fmt.Fprint(w, `{"symbols":[{"symbol":"BTCUSDT","baseAsset":"BTC","quoteAsset":"USDT","filters":[
			{"filterType":"PRICE_FILTER","tickSize":"0.01000000"},{"filterType":"LOT_SIZE","minQty":"0.00001000","stepSize":"0.00001000"},{"filterType":"NOTIONAL","minNotional":"5.00000000"}]}]}`)
	case "GET /account":
		var list []map[string]string
		for asset, free := range s.Balances {
			list = append(list, map[string]string{"asset": asset, "free": f(free), "locked": "0"})
		}
		reply(map[string]any{"balances": list})
	case "GET /ticker/price":
		reply(map[string]string{"symbol": "BTCUSDT", "price": f(s.Candles[len(s.Candles)-1].Close)})
	case "GET /klines":
		limit, _ := strconv.Atoi(r.Form.Get("limit"))
		list := s.Candles
		if start, err := strconv.ParseInt(r.Form.Get("startTime"), 10, 64); err == nil {
			end, _ := strconv.ParseInt(r.Form.Get("endTime"), 10, 64)
			var in []Candle
			for _, c := range list {
				if c.OpenTime >= start && c.OpenTime <= end {
					in = append(in, c)
				}
			}
			list = in[:min(len(in), limit)]
		} else if len(list) > limit {
			list = list[len(list)-limit:]
		}
		rows := [][]any{}
		for _, c := range list {
			rows = append(rows, []any{c.OpenTime, f(c.Open), f(c.High), f(c.Low), f(c.Close), f(c.Volume), c.OpenTime + 1, "0", 1, "0", "0", "0"})
		}
		reply(rows)
	case "POST /order":
		qty, _ := strconv.ParseFloat(r.Form.Get("quantity"), 64)
		price, _ := strconv.ParseFloat(r.Form.Get("price"), 64)
		if qty <= 0 {
			apiError(w, -1013, "Filter failure: LOT_SIZE")
			return
		}
		o := &Order{ID: int64(len(s.Orders) + 1), ClientID: r.Form.Get("newClientOrderId"), Side: r.Form.Get("side"), Type: r.Form.Get("type"), Qty: qty, Price: price, Status: "NEW"}
		if o.Type == "STOP_LOSS" {
			o.StopPrice, _ = strconv.ParseFloat(r.Form.Get("stopPrice"), 64)
			if o.StopPrice <= 0 || o.StopPrice >= s.Candles[len(s.Candles)-1].Close {
				apiError(w, -2010, "Stop price would trigger immediately.")
				return
			}
			if ticks := o.StopPrice * 100; math.Abs(ticks-math.Round(ticks)) > 1e-6 {
				apiError(w, -1013, "Filter failure: PRICE_FILTER")
				return
			}
		}
		if o.Side == "SELL" && s.Balances["BTC"] < qty-1e-12 {
			apiError(w, -2010, "Account has insufficient balance for requested action.")
			return
		}
		s.Orders = append(s.Orders, o)
		if o.Type == "STOP_LOSS" {
			s.Balances["BTC"] -= qty
			if s.LoseResponse != nil && s.LoseResponse(o) {
				w.WriteHeader(http.StatusGatewayTimeout)
				return
			}
			reply(map[string]any{"symbol": "BTCUSDT", "orderId": o.ID, "clientOrderId": o.ClientID})
			return
		}
		ratio := 1.0
		if s.FillRatio != nil {
			ratio = s.FillRatio(o)
		}
		if ratio > 0 {
			s.Execute(o, qty*ratio)
		}
		if s.LoseResponse != nil && s.LoseResponse(o) {
			w.WriteHeader(http.StatusGatewayTimeout)
			return
		}
		reply(s.orderJSON(o))
	case "GET /order":
		if o := find(); o != nil {
			reply(s.orderJSON(o))
			return
		}
		apiError(w, -2013, "Order does not exist.")
	case "DELETE /order":
		o := find()
		if o != nil && s.OnCancel != nil {
			s.OnCancel(o)
		}
		if o == nil || o.Status == "FILLED" || o.Status == "CANCELED" {
			apiError(w, -2011, "Unknown order sent.")
			return
		}
		s.unlock(o)
		o.Status = "CANCELED"
		reply(s.orderJSON(o))
	case "GET /myTrades":
		rows := []map[string]any{}
		if o := find(); o != nil && o.Executed > 0 {
			fee, asset := o.Executed*feeRate, "BTC"
			if o.Side == "SELL" {
				fee, asset = o.Executed*o.ExecutedPrice*feeRate, "USDT"
			}
			rows = append(rows, map[string]any{"orderId": o.ID, "price": f(o.ExecutedPrice), "qty": f(o.Executed), "quoteQty": f(o.Executed * o.ExecutedPrice), "commission": f(fee), "commissionAsset": asset})
		}
		reply(rows)
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}
