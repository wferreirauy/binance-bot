package exchange

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"time"
)

// FuturesTestnetURL is Binance's USDⓈ-M test environment. It is the only host
// this package signs futures requests for, so no real position can be opened.
var FuturesTestnetURL = "https://demo-fapi.binance.com"

// Testnet keys have their own variables so real keys are never sent there.
const (
	FuturesTestnetKeyEnv    = "BINANCE_FUTURES_TESTNET_API_KEY"
	FuturesTestnetSecretEnv = "BINANCE_FUTURES_TESTNET_SECRET_KEY"
)

// FuturesTestnet trades one-way positions on the futures testnet.
type FuturesTestnet struct{ key, secret string }

func NewFuturesTestnet() (*FuturesTestnet, error) {
	c := &FuturesTestnet{key: os.Getenv(FuturesTestnetKeyEnv), secret: os.Getenv(FuturesTestnetSecretEnv)}
	if c.key == "" || c.secret == "" {
		return nil, fmt.Errorf("the futures testnet needs %s and %s", FuturesTestnetKeyEnv, FuturesTestnetSecretEnv)
	}
	return c, nil
}

// FuturesError is an answer from Binance refusing a request.
type FuturesError struct {
	HTTP int
	Code int    `json:"code"`
	Msg  string `json:"msg"`
}

func (e *FuturesError) Error() string {
	return fmt.Sprintf("futures: Binance error %d: %s (HTTP %d)", e.Code, e.Msg, e.HTTP)
}

// IsFuturesError tells whether err is a refusal with one of the given codes.
func IsFuturesError(err error, codes ...int) bool {
	var e *FuturesError
	if errors.As(err, &e) {
		for _, c := range codes {
			if e.Code == c {
				return true
			}
		}
	}
	return false
}

const (
	futuresUnexpectedResponse = -1006 // execution status unknown
	futuresTimeout            = -1007 // execution status unknown
	futuresCancelRejected     = -2011
	futuresNoSuchOrder        = -2013
	futuresMarginTypeSame     = -4046
	// FuturesWouldTrigger rejects a stop whose level was already crossed.
	FuturesWouldTrigger = -2021
)

func (c *FuturesTestnet) do(method, path string, q url.Values, out any) error {
	if q == nil {
		q = url.Values{}
	}
	q.Set("timestamp", strconv.FormatInt(time.Now().UnixMilli(), 10))
	query := q.Encode()
	mac := hmac.New(sha256.New, []byte(c.secret))
	mac.Write([]byte(query))
	req, err := http.NewRequest(method, FuturesTestnetURL+path+"?"+query+"&signature="+hex.EncodeToString(mac.Sum(nil)), nil)
	if err != nil {
		return fmt.Errorf("futures: %s %s: invalid request", method, path)
	}
	req.Header.Set("X-MBX-APIKEY", c.key)
	resp, err := httpClient.Do(req)
	if err != nil {
		var u *url.Error
		if errors.As(err, &u) {
			err = u.Err // drop the signed URL from logs
		}
		return fmt.Errorf("futures: %s %s: %w", method, path, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return fmt.Errorf("futures: %s %s: %w", method, path, err)
	}
	if resp.StatusCode != http.StatusOK {
		e := &FuturesError{HTTP: resp.StatusCode}
		if json.Unmarshal(body, e) != nil || e.Msg == "" {
			e.Msg = string(body[:min(len(body), 200)])
		}
		return e
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(body, out); err != nil {
		return fmt.Errorf("futures: decode %s: %w", path, err)
	}
	return nil
}

// submitError separates "Binance said no" from "nobody knows", which must be
// looked up by client ID instead of retried.
func submitError(err error) error {
	var e *FuturesError
	if err == nil || errors.As(err, &e) && e.HTTP < 500 && e.Code != futuresTimeout && e.Code != futuresUnexpectedResponse {
		return err
	}
	return fmt.Errorf("%w: %w", ErrOrderStateUnknown, err)
}

// Filters returns the testnet trading rules, which differ from the real ones.
func (c *FuturesTestnet) Filters(symbol string) (*SymbolFilters, error) {
	return futuresFilters(FuturesTestnetURL, symbol)
}

// Prepare puts the symbol in isolated margin at 1x. It requires one-way mode and
// no open position, because the bot treats the whole position as its own.
func (c *FuturesTestnet) Prepare(symbol string) error {
	var mode struct {
		Dual bool `json:"dualSidePosition"`
	}
	if err := c.do("GET", "/fapi/v1/positionSide/dual", nil, &mode); err != nil {
		return err
	}
	if mode.Dual {
		return fmt.Errorf("futures: the account is in hedge mode; switch it to one-way mode")
	}
	amount, err := c.Position(symbol)
	if err != nil {
		return err
	}
	if amount != 0 {
		return fmt.Errorf("futures: %s already has a position of %v that this bot did not open; close it first", symbol, amount)
	}
	err = c.do("POST", "/fapi/v1/marginType", url.Values{"symbol": {symbol}, "marginType": {"ISOLATED"}}, nil)
	if err != nil && !IsFuturesError(err, futuresMarginTypeSame) {
		return fmt.Errorf("futures: set isolated margin: %w", err)
	}
	var lev struct {
		Leverage int `json:"leverage"`
	}
	if err := c.do("POST", "/fapi/v1/leverage", url.Values{"symbol": {symbol}, "leverage": {"1"}}, &lev); err != nil {
		return fmt.Errorf("futures: set 1x leverage: %w", err)
	}
	if lev.Leverage != 1 {
		return fmt.Errorf("futures: asked for 1x leverage and got %dx", lev.Leverage)
	}
	return nil
}

// Position returns the signed base amount held; negative is short.
func (c *FuturesTestnet) Position(symbol string) (float64, error) {
	var rows []struct {
		Symbol string `json:"symbol"`
		Amount string `json:"positionAmt"`
	}
	if err := c.do("GET", "/fapi/v3/positionRisk", url.Values{"symbol": {symbol}}, &rows); err != nil {
		return 0, err
	}
	var total float64
	for _, r := range rows {
		if r.Symbol == symbol {
			v, err := strconv.ParseFloat(r.Amount, 64)
			if err != nil {
				return 0, fmt.Errorf("futures: position amount: %w", err)
			}
			total += v
		}
	}
	return total, nil
}

func (c *FuturesTestnet) AvailableBalance(asset string) (float64, error) {
	var rows []struct {
		Asset     string `json:"asset"`
		Available string `json:"availableBalance"`
	}
	if err := c.do("GET", "/fapi/v3/balance", nil, &rows); err != nil {
		return 0, err
	}
	for _, r := range rows {
		if r.Asset == asset {
			return strconv.ParseFloat(r.Available, 64)
		}
	}
	return 0, nil
}

// SubmitMarket sends a market order. reduceOnly orders can only shrink the
// position, never flip it.
func (c *FuturesTestnet) SubmitMarket(symbol, side string, qty float64, reduceOnly bool, clientID string) error {
	return submitError(c.do("POST", "/fapi/v1/order", url.Values{
		"symbol": {symbol}, "side": {side}, "type": {"MARKET"}, "quantity": {strconv.FormatFloat(qty, 'f', -1, 64)},
		"reduceOnly": {strconv.FormatBool(reduceOnly)}, "newClientOrderId": {clientID},
	}, nil))
}

// FuturesOrder is the state of an order. ID is 0 for a conditional order that
// has not triggered.
type FuturesOrder struct {
	ID       int64
	Status   string
	Executed float64
	Quote    float64
}

func (c *FuturesTestnet) order(q url.Values) (*FuturesOrder, error) {
	var r struct {
		ID       int64  `json:"orderId"`
		Status   string `json:"status"`
		Executed string `json:"executedQty"`
		Quote    string `json:"cumQuote"`
	}
	if err := c.do("GET", "/fapi/v1/order", q, &r); err != nil {
		if IsFuturesError(err, futuresNoSuchOrder) {
			return nil, nil
		}
		return nil, err
	}
	o := &FuturesOrder{ID: r.ID, Status: r.Status}
	var err1, err2 error
	o.Executed, err1 = strconv.ParseFloat(r.Executed, 64)
	o.Quote, err2 = strconv.ParseFloat(r.Quote, 64)
	return o, errors.Join(err1, err2)
}

// FindOrder looks an order up by client ID; nil means Binance does not know it.
func (c *FuturesTestnet) FindOrder(symbol, clientID string) (*FuturesOrder, error) {
	return c.order(url.Values{"symbol": {symbol}, "origClientOrderId": {clientID}})
}

func (c *FuturesTestnet) FindOrderByID(symbol string, id int64) (*FuturesOrder, error) {
	return c.order(url.Values{"symbol": {symbol}, "orderId": {strconv.FormatInt(id, 10)}})
}

// Commission adds up the fees of an order whose executed quantity is known. It
// fails while Binance has not published all of its trades. estimatePct is used
// for trades charged in an asset other than quote.
func (c *FuturesTestnet) Commission(symbol, quote string, o *FuturesOrder, estimatePct float64) (float64, error) {
	var rows []struct {
		Qty      string `json:"qty"`
		QuoteQty string `json:"quoteQty"`
		Fee      string `json:"commission"`
		Asset    string `json:"commissionAsset"`
	}
	if err := c.do("GET", "/fapi/v1/userTrades", url.Values{"symbol": {symbol}, "orderId": {strconv.FormatInt(o.ID, 10)}, "limit": {"1000"}}, &rows); err != nil {
		return 0, err
	}
	var qty, fee float64
	for _, r := range rows {
		q, err1 := strconv.ParseFloat(r.Qty, 64)
		v, err2 := strconv.ParseFloat(r.QuoteQty, 64)
		f, err3 := strconv.ParseFloat(r.Fee, 64)
		if err := errors.Join(err1, err2, err3); err != nil {
			return 0, fmt.Errorf("futures: trade: %w", err)
		}
		if r.Asset != quote {
			f = v * estimatePct / 100
		}
		qty += q
		fee += f
	}
	if math.Abs(qty-o.Executed) > 1e-9 {
		return 0, fmt.Errorf("futures: trades of order #%d not available yet", o.ID)
	}
	return fee, nil
}

// SubmitStopClose rests a conditional order that buys back the whole short when
// price reaches trigger. Binance only accepts these on the algo endpoint. It
// watches the traded price, as the backtest does.
func (c *FuturesTestnet) SubmitStopClose(symbol string, trigger float64, clientID string) error {
	return submitError(c.do("POST", "/fapi/v1/algoOrder", url.Values{
		"algoType": {"CONDITIONAL"}, "symbol": {symbol}, "side": {"BUY"}, "type": {"STOP_MARKET"}, "closePosition": {"true"},
		"triggerPrice": {strconv.FormatFloat(trigger, 'f', -1, 64)}, "workingType": {"CONTRACT_PRICE"}, "clientAlgoId": {clientID},
	}, nil))
}

// FindStop returns a conditional order; ID is that of the market order it turned
// into. nil means Binance does not know it.
func (c *FuturesTestnet) FindStop(clientID string) (*FuturesOrder, error) {
	var r struct {
		Status string `json:"algoStatus"`
		Actual string `json:"actualOrderId"`
	}
	if err := c.do("GET", "/fapi/v1/algoOrder", url.Values{"clientAlgoId": {clientID}}, &r); err != nil {
		if IsFuturesError(err, futuresNoSuchOrder, futuresCancelRejected) {
			return nil, nil
		}
		return nil, err
	}
	o := &FuturesOrder{Status: r.Status}
	if r.Actual != "" {
		id, err := strconv.ParseInt(r.Actual, 10, 64)
		if err != nil {
			return nil, fmt.Errorf("futures: stop order id: %w", err)
		}
		o.ID = id
	}
	return o, nil
}

func (c *FuturesTestnet) CancelStop(clientID string) error {
	return c.do("DELETE", "/fapi/v1/algoOrder", url.Values{"clientAlgoId": {clientID}}, nil)
}

// FundingIncome returns the funding paid to (positive) or by the account since
// start, oldest first.
func (c *FuturesTestnet) FundingIncome(symbol string, start time.Time) ([]FundingPayment, error) {
	var rows []struct {
		Income string `json:"income"`
		Time   int64  `json:"time"`
	}
	if err := c.do("GET", "/fapi/v1/income", url.Values{"symbol": {symbol}, "incomeType": {"FUNDING_FEE"},
		"startTime": {strconv.FormatInt(start.UnixMilli(), 10)}, "limit": {"1000"}}, &rows); err != nil {
		return nil, err
	}
	var out []FundingPayment
	for _, r := range rows {
		v, err := strconv.ParseFloat(r.Income, 64)
		if err != nil {
			return nil, fmt.Errorf("futures: funding income: %w", err)
		}
		out = append(out, FundingPayment{Time: r.Time, Amount: v})
	}
	return out, nil
}

// FundingPayment is one settlement booked by Binance, in the quote asset.
type FundingPayment struct {
	Time   int64
	Amount float64
}

// RoundPriceUp rounds to the next valid price.
func RoundPriceUp(price float64, filters *SymbolFilters) float64 {
	if filters.TickSize <= 0 {
		return price
	}
	return ceilToStep(price, filters.TickSize)
}
