package strategy

import (
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"strings"
	"time"

	"github.com/wferreirauy/binance-bot/config"
	"github.com/wferreirauy/binance-bot/exchange"
)

// Signals and prices always come from the real market: testnet candles have
// wicks more than 20% away from it. Only orders, fills and rules are the testnet's.

func (t *shortTrader) submitTestnet(side string, qty float64, reason string) error {
	t.state.Pending = &pendingOrder{ClientID: exchange.NewClientOrderID(), Side: side, Qty: qty, Reason: reason, SentAt: t.now().UnixMilli()}
	if err := t.save(); err != nil {
		t.state.Pending = nil
		return err // never trade without a durable record
	}
	if err := t.testnet.SubmitMarket(t.ticker, side, qty, side == "BUY", t.state.Pending.ClientID); err != nil {
		if errors.Is(err, exchange.ErrOrderStateUnknown) {
			return err // stays pending and is looked up on the next tick
		}
		t.state.Pending = nil
		return errors.Join(err, t.save())
	}
	// A market order is final within moments; do not leave a new short without
	// its stop until the next poll just because the first lookup was early.
	var err error
	for range 3 {
		if err = t.settlePending(); err == nil || t.state.Pending == nil {
			return err
		}
		time.Sleep(exchange.OrderLookupDelay)
	}
	return err
}

// settlePending turns the pending order into its real result.
func (t *shortTrader) settlePending() error {
	p := t.state.Pending
	order, err := t.testnet.FindOrder(t.ticker, p.ClientID)
	if err != nil {
		return fmt.Errorf("trend: look up pending %s: %w", p.Side, err)
	}
	if order == nil {
		if t.now().Sub(time.UnixMilli(p.SentAt)) < time.Minute {
			return fmt.Errorf("trend: %s order %s not visible yet", p.Side, p.ClientID)
		}
		t.logf("Pending %s never reached Binance; discarding it", p.Side)
		t.state.Pending = nil
		return t.save()
	}
	if !exchange.IsFinalStatus(order.Status) {
		return fmt.Errorf("trend: order #%d is still %s", order.ID, order.Status)
	}
	if order.Executed <= 0 {
		t.logf("Order #%d ended %s without fills", order.ID, order.Status)
		t.state.Pending = nil
		return t.save()
	}
	return t.book(p.Side, order, p.Reason)
}

func (t *shortTrader) book(side string, order *exchange.FuturesOrder, reason string) error {
	filters, err := t.testnet.Filters(t.ticker)
	if err != nil {
		return err
	}
	fee, err := t.testnet.Commission(t.ticker, filters.QuoteAsset, order, t.params.FuturesFeePct)
	if err != nil {
		return err
	}
	return t.apply(side, order.Executed, order.Quote, fee, reason, order.ID)
}

// syncStop looks up the resting stop and books it if Binance executed it.
func (t *shortTrader) syncStop() error {
	stop := t.state.Stop
	if stop == nil {
		return nil
	}
	algo, err := t.testnet.FindStop(stop.ClientID)
	if err != nil {
		return fmt.Errorf("trend: look up the stop: %w", err)
	}
	if algo == nil {
		if t.now().Sub(time.UnixMilli(stop.SentAt)) < time.Minute {
			return fmt.Errorf("trend: stop %s not visible yet", stop.ClientID)
		}
		t.logf("The stop never reached Binance; placing it again")
		t.state.Stop = nil
		return t.save()
	}
	switch algo.Status {
	case "NEW":
		return nil
	case "TRIGGERING", "TRIGGERED":
		return fmt.Errorf("trend: the stop is executing (%s)", algo.Status)
	case "FINISHED", "CANCELED", "EXPIRED", "REJECTED":
	default:
		return fmt.Errorf("trend: the stop has the unknown status %q", algo.Status)
	}
	if algo.ID != 0 {
		order, err := t.testnet.FindOrderByID(t.ticker, algo.ID)
		if err != nil {
			return err
		}
		if order == nil || !exchange.IsFinalStatus(order.Status) {
			return fmt.Errorf("trend: the order of the stop is not final yet")
		}
		if order.Executed > 0 {
			if err := t.settleFunding(stop.Price); err != nil {
				return err
			}
			held := t.state.Qty
			t.state.Stop = nil
			err := t.book("BUY", order, fmt.Sprintf("atr-stop %.2f on Binance", stop.Price))
			if err != nil && t.state.Qty == held {
				t.state.Stop = stop // not booked: look it up again
			}
			return err
		}
	}
	t.logf("The stop is %s on Binance; placing it again if the position is still open", algo.Status)
	t.state.Stop = nil
	return t.save()
}

// cancelStop removes the stop before a change. It may execute while the cancel
// travels, so its final state is always read back and booked.
func (t *shortTrader) cancelStop() error {
	if t.state.Stop == nil {
		return nil
	}
	cancelErr := t.testnet.CancelStop(t.state.Stop.ClientID)
	if err := t.syncStop(); err != nil {
		return errors.Join(cancelErr, err)
	}
	if t.state.Stop != nil {
		return errors.Join(fmt.Errorf("trend: the stop is still active"), cancelErr)
	}
	return nil
}

// checkPosition confirms that Binance still holds the short in our books. They
// differ after a liquidation or if someone traded the symbol by hand.
func (t *shortTrader) checkPosition() error {
	if t.testnet == nil {
		return nil
	}
	amount, err := t.testnet.Position(t.ticker)
	if err != nil {
		return err
	}
	if math.Abs(amount+t.state.Qty) > 1e-9 {
		return fmt.Errorf("trend: Binance holds %v and the bot expected %v: it was liquidated or changed by hand; close it and delete %s", amount, -t.state.Qty, t.path)
	}
	return nil
}

// protect keeps one stop on Binance at the given level for the whole position.
func (t *shortTrader) protect(level, price float64) error {
	st := &t.state
	if t.testnet == nil || st.Qty <= 0 || st.Pending != nil {
		return nil
	}
	filters, err := t.testnet.Filters(t.ticker)
	if err != nil {
		return err
	}
	level = exchange.RoundPriceUp(level, filters)
	if st.Stop != nil && math.Abs(st.Stop.Price-level) < math.Max(filters.TickSize, 1e-8)/2 {
		return nil
	}
	if err := t.cancelStop(); err != nil {
		return err
	}
	if st.Qty <= 0 {
		return nil // the old stop executed while it was being replaced
	}
	if err := t.checkPosition(); err != nil {
		return err
	}
	st.Stop = &restingStop{ClientID: exchange.NewClientOrderID(), Price: level, Qty: st.Qty, SentAt: t.now().UnixMilli()}
	if err := t.save(); err != nil {
		st.Stop = nil
		return err
	}
	if err := t.testnet.SubmitStopClose(t.ticker, level, st.Stop.ClientID); err != nil {
		if errors.Is(err, exchange.ErrOrderStateUnknown) {
			return err // looked up on the next tick
		}
		st.Stop = nil
		if exchange.IsFuturesError(err, exchange.FuturesWouldTrigger) {
			return errors.Join(t.save(), t.cover(price, fmt.Sprintf("atr-stop %.2f already crossed", level)))
		}
		return errors.Join(fmt.Errorf("trend: Binance rejected the stop at %.2f; only the bot protects the position: %w", level, err), t.save())
	}
	t.logf("Stop active on Binance: buy back at %.2f", level)
	return nil
}

func (t *shortTrader) settleTestnetFunding() error {
	st := &t.state
	paid, err := t.testnet.FundingIncome(t.ticker, time.UnixMilli(st.FundedTo+1))
	if err != nil {
		return err
	}
	t.fundingCheck = t.now()
	if len(paid) == 0 {
		return nil
	}
	for _, p := range paid {
		st.Cash += p.Amount
		st.Funding += p.Amount
		st.FundedTo = max(st.FundedTo, p.Time)
		t.logf("Funding %+.4f", p.Amount)
	}
	return t.save()
}

// FuturesTestnetCheck runs the order code of --side short --testnet through one
// complete trade, because the strategy itself may not signal for months. It
// always tries to leave the testnet account flat.
func FuturesTestnetCheck(configFile, symbol string, out io.Writer) error {
	var c config.Config
	cfg, err := c.Read(configFile)
	if err != nil {
		return err
	}
	testnet, err := exchange.NewFuturesTestnet()
	if err != nil {
		return err
	}
	dir, err := os.MkdirTemp("", "futures-testnet-check-")
	if err != nil {
		return err
	}
	cfg.DataDir = dir // keeps the check out of the real history and state
	if err := runTestnetCheck(cfg, symbol, testnet, out); err != nil {
		return fmt.Errorf("testnet check FAILED: %w (state kept in %s)", err, dir)
	}
	fmt.Fprintln(out, "Testnet check OK: every step was confirmed by Binance and the position is closed.")
	return os.RemoveAll(dir)
}

func runTestnetCheck(cfg *config.Config, symbol string, testnet *exchange.FuturesTestnet, out io.Writer) (err error) {
	ticker := strings.ReplaceAll(symbol, "/", "")
	filters, err := testnet.Filters(ticker)
	if err != nil {
		return err
	}
	_, forming, err := exchange.GetFuturesClosedAndForming(ticker, "1m", 3)
	if err != nil {
		return err
	}
	price := forming.Closes[0]
	// The smallest valid order, with room for rounding and price drift.
	capital := math.Max(filters.MinNotional*1.2, filters.MinQty*price) + 2*filters.StepSize*price
	t, err := newShortTrader(cfg, symbol, capital, testnet, out)
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			err = errors.Join(err, t.flatten(price))
		}
	}()

	step := func(name string) { fmt.Fprintf(out, "\n== %s\n", name) }
	step("0. Keys accepted, and an unknown stop is reported as unknown")
	if stop, err := testnet.FindStop(exchange.NewClientOrderID()); err != nil || stop != nil {
		return fmt.Errorf("unexpected answer for a stop that does not exist: %+v, %w", stop, err)
	}
	step("1. Isolated margin, 1x, and market short")
	if err := t.short(price, &trendSignals{EntryLevel: price, Fraction: 1}); err != nil {
		return err
	}
	if t.state.Qty <= 0 {
		return fmt.Errorf("no short was opened; does the testnet account have %.0f %s?", capital, filters.QuoteAsset)
	}
	if err := eventually(t.checkPosition); err != nil {
		return err
	}
	// Far enough not to trigger, near enough to pass the exchange price limits.
	for i, pct := range []float64{4, 3} {
		step([]string{"2. Stop resting on Binance", "3. Stop moved, as when price falls"}[i])
		if err := t.protect(price*(1+pct/100), price); err != nil {
			return err
		}
		if t.state.Stop == nil {
			return fmt.Errorf("the stop is not active")
		}
		if err := eventually(func() error {
			stop, err := testnet.FindStop(t.state.Stop.ClientID)
			if err == nil && (stop == nil || stop.Status != "NEW") {
				err = fmt.Errorf("the testnet does not show the stop as active: %+v", stop)
			}
			return err
		}); err != nil {
			return err
		}
	}
	step("4. Stop canceled and short bought back")
	if err := t.cover(price, "testnet check"); err != nil {
		return err
	}
	return eventually(func() error {
		amount, err := testnet.Position(ticker)
		if err == nil && (amount != 0 || t.state.Qty != 0 || t.state.Stop != nil) {
			err = fmt.Errorf("the account is not flat: position %v, books %v", amount, t.state.Qty)
		}
		return err
	})
}

// eventually repeats a read-only check: Binance may take a moment to show the
// effect of an order.
func eventually(check func() error) error {
	var err error
	for range 5 {
		if err = check(); err == nil {
			return nil
		}
		time.Sleep(exchange.OrderLookupDelay)
	}
	return err
}

// flatten closes what a failed check left open, retrying while orders settle.
func (t *shortTrader) flatten(price float64) error {
	var err error
	for range 5 {
		err = nil
		if t.state.Pending != nil {
			err = t.settlePending()
		}
		if err == nil && t.state.Pending == nil {
			if t.state.Qty <= 0 && t.state.Stop == nil {
				return nil
			}
			if err = t.cover(price, "cleanup"); err == nil && t.state.Pending == nil && t.state.Qty <= 0 {
				t.logf("Cleanup done: the short was closed")
				return nil
			}
			if err == nil {
				err = fmt.Errorf("%.8f still open", t.state.Qty)
			}
		}
		time.Sleep(exchange.OrderLookupDelay)
	}
	return fmt.Errorf("cleanup incomplete, close the %s position and its stop on the testnet website: %w", t.ticker, err)
}
