package exchange

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"sync"
	"time"

	binance "github.com/binance/binance-connector-go"
	"github.com/binance/binance-connector-go/handlers"
	"github.com/wferreirauy/binance-bot/indicator"
)

// SymbolFilters holds the relevant trading filters for a symbol.
type SymbolFilters struct {
	MinNotional float64
	MinQty      float64
	StepSize    float64
	TickSize    float64 // price increment
	BaseAsset   string
	QuoteAsset  string
}

type ManagedOrderResult struct {
	Order           *binance.GetOrderResponse
	TimedOut        bool
	Canceled        bool
	PartiallyFilled bool
	ExecutedQty     float64
	PartialHandled  bool
}

var ErrInsufficientBalance = errors.New("insufficient balance")

type OrderBalanceCheck struct {
	Symbol    string
	Side      string
	Asset     string
	Quantity  float64
	Price     float64
	Required  float64
	Available float64
}

func (c *OrderBalanceCheck) Sufficient() bool {
	return c.Available+1e-12 >= c.Required
}

func IsInsufficientBalance(err error) bool {
	return errors.Is(err, ErrInsufficientBalance)
}

const symbolFiltersTTL = time.Hour

type cachedFilters struct {
	filters   SymbolFilters
	fetchedAt time.Time
}

var (
	filtersMu    sync.Mutex
	filtersCache = map[string]cachedFilters{}
)

// GetSymbolFilters returns the trading filters for one symbol. Only that symbol
// is requested (the unfiltered exchangeInfo payload is ~18 MB) and the result is
// cached, so placing an order — a stop-loss in particular — never waits for it.
func GetSymbolFilters(symbol string) (*SymbolFilters, error) {
	key := BaseURL + "|" + symbol
	filtersMu.Lock()
	cached, ok := filtersCache[key]
	filtersMu.Unlock()
	if ok && time.Since(cached.fetchedAt) < symbolFiltersTTL {
		f := cached.filters
		return &f, nil
	}

	filters, err := fetchSymbolFilters(symbol)
	if err != nil {
		if ok { // stale filters beat failing to close a position
			f := cached.filters
			return &f, nil
		}
		return nil, err
	}
	filtersMu.Lock()
	filtersCache[key] = cachedFilters{filters: *filters, fetchedAt: time.Now()}
	filtersMu.Unlock()
	return filters, nil
}

func fetchSymbolFilters(symbol string) (*SymbolFilters, error) {
	resp, err := httpClient.Get(BaseURL + "/api/v3/exchangeInfo?symbol=" + url.QueryEscape(symbol))
	if err != nil {
		return nil, fmt.Errorf("exchange info: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("exchange info: %s returned HTTP %d", symbol, resp.StatusCode)
	}
	var info struct {
		Symbols []struct {
			Symbol     string `json:"symbol"`
			BaseAsset  string `json:"baseAsset"`
			QuoteAsset string `json:"quoteAsset"`
			Filters    []struct {
				FilterType  string `json:"filterType"`
				MinNotional string `json:"minNotional"`
				MinQty      string `json:"minQty"`
				StepSize    string `json:"stepSize"`
				TickSize    string `json:"tickSize"`
			} `json:"filters"`
		} `json:"symbols"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&info); err != nil {
		return nil, fmt.Errorf("exchange info: decode: %w", err)
	}
	for _, s := range info.Symbols {
		if s.Symbol != symbol {
			continue
		}
		sf := &SymbolFilters{BaseAsset: s.BaseAsset, QuoteAsset: s.QuoteAsset}
		for _, f := range s.Filters {
			switch f.FilterType {
			case "NOTIONAL", "MIN_NOTIONAL":
				sf.MinNotional, _ = strconv.ParseFloat(f.MinNotional, 64)
			case "PRICE_FILTER":
				sf.TickSize, _ = strconv.ParseFloat(f.TickSize, 64)
			case "LOT_SIZE":
				sf.MinQty, _ = strconv.ParseFloat(f.MinQty, 64)
				sf.StepSize, _ = strconv.ParseFloat(f.StepSize, 64)
			}
		}
		return sf, nil
	}
	return nil, fmt.Errorf("symbol %s not found in exchange info", symbol)
}

func requiredBalance(side string, quantity, price float64, filters *SymbolFilters) (string, float64, error) {
	if filters == nil {
		return "", 0, fmt.Errorf("balance: missing symbol filters")
	}
	switch side {
	case "BUY":
		if filters.QuoteAsset == "" {
			return "", 0, fmt.Errorf("balance: missing quote asset")
		}
		if price <= 0 {
			return "", 0, fmt.Errorf("balance: buy price must be greater than 0")
		}
		return filters.QuoteAsset, quantity * price, nil
	case "SELL":
		if filters.BaseAsset == "" {
			return "", 0, fmt.Errorf("balance: missing base asset")
		}
		return filters.BaseAsset, quantity, nil
	default:
		return "", 0, fmt.Errorf("balance: unsupported order side %q", side)
	}
}

func CheckOrderBalance(symbol, side string, quantity, price float64) (*OrderBalanceCheck, error) {
	filters, err := GetSymbolFilters(symbol)
	if err != nil {
		return nil, err
	}
	return CheckOrderBalanceWithFilters(symbol, side, quantity, price, filters)
}

func CheckOrderBalanceWithFilters(symbol, side string, quantity, price float64, filters *SymbolFilters) (*OrderBalanceCheck, error) {
	asset, required, err := requiredBalance(side, quantity, price, filters)
	if err != nil {
		return nil, err
	}
	free, err := GetBalance(asset)
	if err != nil {
		return nil, err
	}
	return &OrderBalanceCheck{
		Symbol:    symbol,
		Side:      side,
		Asset:     asset,
		Quantity:  quantity,
		Price:     price,
		Required:  required,
		Available: free,
	}, nil
}

func EnsureSufficientBalance(symbol, side string, quantity, price float64) error {
	check, err := CheckOrderBalance(symbol, side, quantity, price)
	if err != nil {
		return err
	}
	if !check.Sufficient() {
		return fmt.Errorf("%w: insufficient %s balance for %s %s order: need %.8f, available %.8f",
			ErrInsufficientBalance, check.Asset, symbol, side, check.Required, check.Available)
	}
	return nil
}

// quantityStep is the coarsest of the exchange step and the user's precision.
func quantityStep(filters *SymbolFilters, precision uint) float64 {
	return math.Max(filters.StepSize, math.Pow(10, -float64(precision)))
}

// floorToStep and ceilToStep tolerate float noise (0.001/0.00001 is not exactly
// 100) and return a value free of trailing binary digits.
func floorToStep(qty, step float64) float64 {
	return indicator.RoundFloat(math.Floor(qty/step+1e-6)*step, 8)
}

func ceilToStep(qty, step float64) float64 {
	return indicator.RoundFloat(math.Ceil(qty/step-1e-6)*step, 8)
}

// AdjustQuantity makes a quantity valid for the exchange. qtyPrecision is the
// number of decimals of the AMOUNT (--round-amount), never of the price. The
// quantity is rounded down so an order never exceeds what was asked for, and is
// raised only when it would otherwise violate MIN_NOTIONAL or LOT_SIZE; the
// boolean reports that raise.
func AdjustQuantity(qty, price float64, filters *SymbolFilters, qtyPrecision uint) (float64, bool) {
	step := quantityStep(filters, qtyPrecision)
	minimum := filters.MinQty
	if filters.MinNotional > 0 && price > 0 {
		if byNotional := filters.MinNotional / price; qty < byNotional {
			minimum = math.Max(minimum, byNotional*1.01) // 1% buffer against price drift
		} else {
			minimum = math.Max(minimum, byNotional)
		}
	}
	if adjusted := floorToStep(qty, step); adjusted >= minimum {
		return adjusted, false
	}
	return ceilToStep(minimum, step), true
}

// AdjustQuantityDown truncates the quantity down to the largest value that
// still meets LOT_SIZE. Unlike AdjustQuantity it never increases the
// quantity — making it suitable for sizing an order to fit a fixed
// available balance. It returns 0 when the truncated quantity violates
// MIN_NOTIONAL or MIN_QTY (i.e. the balance is too small to place any
// valid order on this symbol).
func AdjustQuantityDown(qty, price float64, filters *SymbolFilters, qtyPrecision uint) float64 {
	if qty <= 0 {
		return 0
	}
	qty = floorToStep(qty, quantityStep(filters, qtyPrecision))
	if qty <= 0 || qty < filters.MinQty {
		return 0
	}
	if filters.MinNotional > 0 && price > 0 && qty*price < filters.MinNotional {
		return 0
	}
	return qty
}

func GetAllOrders(symbol string) {
	client := NewClient()
	// Binance Get all account orders; active, canceled, or filled - GET /api/v3/allOrders
	getAllOrders, err := client.NewGetAllOrdersService().Symbol(symbol).
		Do(context.Background())
	if err != nil {
		fmt.Println(err)
		return
	}
	fmt.Println(binance.PrettyPrint(getAllOrders))
}

func GetOrder(symbol string, id int64) (res *binance.GetOrderResponse, err error) {
	client := NewClient()
	order, err := client.NewGetOrderService().Symbol(symbol).OrderId(id).Do(context.Background())
	if err != nil {
		return &binance.GetOrderResponse{}, err
	}
	return order, nil
}

// PlacedOrder identifies an order accepted by Binance.
type PlacedOrder struct {
	OrderID       int64
	ClientOrderID string
	Price         float64 // limit price; 0 for market orders
}

// NewClientOrderID returns an identifier unique enough to find an order again
// when the response to its creation was lost.
func NewClientOrderID() string {
	return fmt.Sprintf("bbot-%d", time.Now().UnixNano())
}

func NewOrder(symbol, side string, quantity, price float64) (*PlacedOrder, error) {
	if err := EnsureSufficientBalance(symbol, side, quantity, price); err != nil {
		return nil, err
	}
	id := NewClientOrderID()
	created, err := NewClient().NewCreateOrderService().Symbol(symbol).Side(side).NewClientOrderId(id).
		Type("LIMIT").TimeInForce("GTC").Quantity(quantity).Price(price).Do(context.Background())
	return resolvePlacedOrder(symbol, id, created, err)
}

func NewMarketOrder(symbol, side string, quantity float64) (*PlacedOrder, error) {
	return NewMarketOrderWithPrice(symbol, side, quantity, 0)
}

func NewMarketOrderWithPrice(symbol, side string, quantity, estimatedPrice float64) (*PlacedOrder, error) {
	price := estimatedPrice
	if side == "BUY" && price <= 0 {
		currentPrice, err := GetPrice(NewClient(), symbol)
		if err != nil {
			return nil, err
		}
		price = currentPrice
	}
	if err := EnsureSufficientBalance(symbol, side, quantity, price); err != nil {
		return nil, err
	}
	return SubmitMarketOrder(symbol, side, quantity, NewClientOrderID())
}

// SubmitMarketOrder sends a market order under a caller-chosen client order ID,
// so the caller can persist the ID first and reconcile after a crash.
func SubmitMarketOrder(symbol, side string, quantity float64, clientOrderID string) (*PlacedOrder, error) {
	created, err := NewClient().NewCreateOrderService().Symbol(symbol).Side(side).NewClientOrderId(clientOrderID).
		Type("MARKET").Quantity(quantity).Do(context.Background())
	return resolvePlacedOrder(symbol, clientOrderID, created, err)
}

// SubmitStopLossSell leaves a sell order resting on Binance that becomes a MARKET
// order when the price trades at or below stopPrice. It protects the position
// even while the bot is not running.
func SubmitStopLossSell(symbol string, quantity, stopPrice float64, clientOrderID string) (*PlacedOrder, error) {
	created, err := NewClient().NewCreateOrderService().Symbol(symbol).Side("SELL").NewClientOrderId(clientOrderID).
		Type("STOP_LOSS").Quantity(quantity).StopPrice(stopPrice).Do(context.Background())
	return resolvePlacedOrder(symbol, clientOrderID, created, err)
}

// RoundPriceDown aligns a price to the symbol's tick size.
func RoundPriceDown(price float64, filters *SymbolFilters) float64 {
	if filters.TickSize <= 0 {
		return price
	}
	return floorToStep(price, filters.TickSize)
}

// IsFinalStatus reports whether an order can no longer change.
func IsFinalStatus(status string) bool {
	switch status {
	case "FILLED", "CANCELED", "REJECTED", "EXPIRED", "EXPIRED_IN_MATCH":
		return true
	}
	return false
}

// ErrOrderStateUnknown means the request may or may not have reached Binance:
// the order must be looked up by client ID before sending another one.
var ErrOrderStateUnknown = errors.New("order state unknown")

// resolvePlacedOrder turns the outcome of a create request into a definitive
// answer. Any failure other than an explicit API rejection (timeout, dropped
// connection, undecodable reply) is ambiguous, so the order is looked up by its
// client ID; resending blindly could duplicate the trade.
func resolvePlacedOrder(symbol, clientOrderID string, created any, createErr error) (*PlacedOrder, error) {
	if createErr == nil {
		switch o := created.(type) {
		case *binance.CreateOrderResponseFULL:
			price, _ := strconv.ParseFloat(o.Price, 64)
			return &PlacedOrder{OrderID: o.OrderId, ClientOrderID: clientOrderID, Price: price}, nil
		case *binance.CreateOrderResponseACK:
			return &PlacedOrder{OrderID: o.OrderId, ClientOrderID: clientOrderID}, nil
		}
	}
	var apiErr *handlers.APIError
	if errors.As(createErr, &apiErr) && apiErr.Code != 0 && apiErr.Code != -1006 && apiErr.Code != -1007 {
		return nil, fmt.Errorf("order: creating new order: %w", createErr)
	}
	var lookupErr error
	for attempt := 0; attempt < 5; attempt++ {
		if attempt > 0 {
			time.Sleep(OrderLookupDelay)
		}
		order, err := FindOrderByClientID(symbol, clientOrderID)
		if err == nil && order != nil {
			price, _ := strconv.ParseFloat(order.Price, 64)
			return &PlacedOrder{OrderID: order.OrderId, ClientOrderID: clientOrderID, Price: price}, nil
		}
		lookupErr = err
	}
	if createErr != nil && lookupErr == nil {
		return nil, fmt.Errorf("order: creating new order: %w", createErr) // confirmed absent
	}
	return nil, fmt.Errorf("%w: %s %s (create: %v, lookup: %v)", ErrOrderStateUnknown, symbol, clientOrderID, createErr, lookupErr)
}

// OrderLookupDelay separates the attempts to find an order whose creation
// response was lost.
var OrderLookupDelay = time.Second

// FindOrderByClientID returns nil without error when Binance has no such order.
func FindOrderByClientID(symbol, clientOrderID string) (*binance.GetOrderResponse, error) {
	order, err := NewClient().NewGetOrderService().Symbol(symbol).OrigClientOrderId(clientOrderID).Do(context.Background())
	var apiErr *handlers.APIError
	if errors.As(err, &apiErr) && apiErr.Code == -2013 {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return order, nil
}

// OrderFill is what an order really exchanged, net of commissions charged in
// the traded assets.
type OrderFill struct {
	Qty      float64 // base executed
	NetQty   float64 // base executed minus commission taken in base
	Quote    float64 // quote executed
	NetQuote float64 // quote received minus (or paid plus) commission taken in quote
}

func (f OrderFill) AvgPrice() float64 {
	if f.Qty <= 0 {
		return 0
	}
	return f.Quote / f.Qty
}

// GetOrderFill sums the order's trades. It exists because the connector maps
// GetOrder's executed quote amount to a misspelled JSON key and always returns
// it empty.
func GetOrderFill(symbol string, orderID int64, side string) (OrderFill, error) {
	filters, err := GetSymbolFilters(symbol)
	if err != nil {
		return OrderFill{}, err
	}
	trades, err := NewClient().NewGetMyTradesService().Symbol(symbol).OrderId(orderID).Limit(1000).Do(context.Background())
	if err != nil {
		return OrderFill{}, fmt.Errorf("order: trades of %d: %w", orderID, err)
	}
	var f OrderFill
	var baseFee, quoteFee float64
	for _, t := range trades {
		qty, _ := strconv.ParseFloat(t.Quantity, 64)
		quote, _ := strconv.ParseFloat(t.QuoteQuantity, 64)
		fee, _ := strconv.ParseFloat(t.Commission, 64)
		f.Qty += qty
		f.Quote += quote
		switch t.CommissionAsset {
		case filters.BaseAsset:
			baseFee += fee
		case filters.QuoteAsset:
			quoteFee += fee
		}
	}
	f.NetQty = f.Qty - baseFee
	f.NetQuote = f.Quote - quoteFee
	if side == "BUY" {
		f.NetQuote = f.Quote + quoteFee
	}
	return f, nil
}

func CancelOrder(symbol string, orderID int64) error {
	client := NewClient()
	_, err := client.NewCancelOrderService().Symbol(symbol).OrderId(orderID).Do(context.Background())
	if err != nil {
		return fmt.Errorf("order: canceling order %d: %w", orderID, err)
	}
	return nil
}

func GetBalance(asset string) (float64, error) {
	client := NewClient()
	account, err := client.NewGetAccountService().Do(context.Background())
	if err != nil {
		return 0, fmt.Errorf("account: %w", err)
	}
	for _, balance := range account.Balances {
		if balance.Asset != asset {
			continue
		}
		free, err := strconv.ParseFloat(balance.Free, 64)
		if err != nil {
			return 0, fmt.Errorf("balance: parse %s: %w", asset, err)
		}
		return free, nil
	}
	return 0, nil
}

func GetTradeFeePct(symbol string, defaultPct float64) float64 {
	client := NewClient()
	fees, err := client.NewTradeFeeService().Symbol(symbol).Do(context.Background())
	if err != nil || len(fees) == 0 {
		return defaultPct
	}
	taker, err := strconv.ParseFloat(fees[0].TakerCommission, 64)
	if err != nil {
		return defaultPct
	}
	return taker * 100
}

// GrossTargetPct is the price move needed to keep targetPct after paying the
// fee on both legs plus the safety buffer.
func GrossTargetPct(targetPct, feePct, bufferPct float64) float64 {
	return targetPct + 2*feePct + bufferPct
}

// WaitForManagedOrder follows an order until its state is final. Network errors
// are reported through onError and retried: giving up would leave a live order
// (and the resulting position) unmanaged. On timeout the order is canceled and
// queried again, because it can fill while the cancel is in flight.
func WaitForManagedOrder(symbol string, orderID int64, side string, timeout time.Duration, pollInterval time.Duration, partialFillAction string, onError func(error)) (*ManagedOrderResult, error) {
	if pollInterval <= 0 {
		pollInterval = 5 * time.Second
	}
	started := time.Now()
	timedOut := false
	for {
		order, err := GetOrder(symbol, orderID)
		if err != nil {
			if onError != nil {
				onError(err)
			}
			time.Sleep(pollInterval)
			continue
		}
		executedQty, _ := strconv.ParseFloat(order.ExecutedQty, 64)
		result := &ManagedOrderResult{
			Order:           order,
			TimedOut:        timedOut,
			ExecutedQty:     executedQty,
			PartiallyFilled: executedQty > 0 && order.Status != "FILLED",
		}
		switch order.Status {
		case "FILLED":
			return result, nil
		case "CANCELED", "REJECTED", "EXPIRED", "EXPIRED_IN_MATCH":
			result.Canceled = order.Status == "CANCELED"
			if timedOut && result.PartiallyFilled && partialFillAction == "reverse" {
				reverseSide := "SELL"
				if side == "SELL" {
					reverseSide = "BUY"
				}
				if _, err := NewMarketOrder(symbol, reverseSide, executedQty); err != nil {
					return result, err // still holding the partial fill
				}
				result.PartialHandled = true
			}
			return result, nil
		}
		if timeout > 0 && time.Since(started) >= timeout {
			timedOut = true
			if err := CancelOrder(symbol, orderID); err != nil {
				if onError != nil {
					onError(err)
				}
				time.Sleep(pollInterval)
			}
			continue // re-read the final state and executed quantity
		}
		time.Sleep(pollInterval)
	}
}
