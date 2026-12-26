package strategy

import (
	"fmt"
	"os"
	"strings"
	"sync"

	"github.com/wferreirauy/binance-bot/ai"
	"github.com/wferreirauy/binance-bot/config"
	"github.com/wferreirauy/binance-bot/exchange"
	"github.com/wferreirauy/binance-bot/indicator"
	"github.com/wferreirauy/binance-bot/storage"
	"github.com/wferreirauy/binance-bot/tui"
)

// buyBackBuffer holds the configured safety buffer (in percent) used when
// scaling a fresh order down to fit available wallet balance after fees.
// It defaults to config.DefaultBuyBackBufferPct and is updated once per
// strategy run via SetBuyBackBufferPct.
var (
	buyBackBufferMu  sync.RWMutex
	buyBackBufferPct = config.DefaultBuyBackBufferPct
)

// SetBuyBackBufferPct overrides the package-level safety buffer percent.
// A non-positive value resets it to the built-in default.
func SetBuyBackBufferPct(pct float64) {
	buyBackBufferMu.Lock()
	defer buyBackBufferMu.Unlock()
	if pct <= 0 {
		buyBackBufferPct = config.DefaultBuyBackBufferPct
		return
	}
	buyBackBufferPct = pct
}

// currentBuyBackBufferPct returns the active safety buffer percent.
func currentBuyBackBufferPct() float64 {
	buyBackBufferMu.RLock()
	defer buyBackBufferMu.RUnlock()
	return buyBackBufferPct
}

// reduceQtyForBalance returns the largest qty that respects the symbol's
// exchange filters and the wallet's available balance, leaving the
// configured safety buffer in place. It returns 0 when no valid order
// can be placed with the available balance.
func reduceQtyForBalance(side string, filters *exchange.SymbolFilters, available, price float64, roundAmount uint) float64 {
	if filters == nil || price <= 0 || available <= 0 {
		return 0
	}
	bufferFactor := 1 - currentBuyBackBufferPct()/100
	if bufferFactor <= 0 || bufferFactor > 1 {
		bufferFactor = 1
	}
	var raw float64
	switch side {
	case "BUY":
		raw = (available * bufferFactor) / price
	case "SELL":
		raw = available * bufferFactor
	default:
		return 0
	}
	return exchange.AdjustQuantityDown(raw, price, filters, roundAmount)
}

// tryPlaceOrder runs the given placeFn; if it fails with insufficient
// balance, it scales the qty down to fit the wallet's free balance
// (minus the configured buffer) and retries once. On success it returns
// the order, the effective qty, and any reduction message.
func tryPlaceOrder(label, symbol, side string, qty, price float64, filters *exchange.SymbolFilters, roundAmount uint, placeFn func(qty float64) (*exchange.PlacedOrder, error)) (*exchange.PlacedOrder, float64, error) {
	order, err := placeFn(qty)
	if err == nil {
		return order, qty, nil
	}
	if !exchange.IsInsufficientBalance(err) {
		return nil, qty, err
	}
	// Re-fetch live balance and rescale.
	asset := filters.QuoteAsset
	if side == "SELL" {
		asset = filters.BaseAsset
	}
	available, balErr := exchange.GetBalance(asset)
	if balErr != nil {
		return nil, qty, err
	}
	reducedQty := reduceQtyForBalance(side, filters, available, price, roundAmount)
	if reducedQty <= 0 || reducedQty >= qty {
		return nil, qty, err
	}
	fmt.Printf("%s qty reduced from %.8f to %.8f to fit %.8f %s available (buffer %.2f%%, %s)\n",
		label, qty, reducedQty, available, asset, currentBuyBackBufferPct(), symbol)
	order, err = placeFn(reducedQty)
	if err != nil {
		return nil, reducedQty, err
	}
	return order, reducedQty, nil
}

// TradeBuy places a LIMIT buy order
func TradeBuy(ticker string, qty, basePrice, buyFactor float64, roundPrice, roundAmount uint) (*exchange.PlacedOrder, error) {
	buyPrice := indicator.RoundFloat(basePrice*buyFactor, roundPrice)
	tick := strings.Replace(ticker, "/", "", -1)

	filters, err := exchange.GetSymbolFilters(tick)
	if err != nil {
		return nil, fmt.Errorf("buy: %w", err)
	}
	adjQty, adjusted := exchange.AdjustQuantity(qty, buyPrice, filters, roundAmount)
	if adjusted {
		fmt.Printf("BUY qty adjusted from %.8f to %.8f to meet exchange filters (minNotional=%.2f)\n", qty, adjQty, filters.MinNotional)
	}

	order, _, err := tryPlaceOrder("BUY", tick, "BUY", adjQty, buyPrice, filters, roundAmount, func(q float64) (*exchange.PlacedOrder, error) {
		return exchange.NewOrder(tick, "BUY", q, buyPrice)
	})
	if err != nil {
		return nil, err
	}
	return order, nil
}

// TradeSell places a LIMIT sell order
func TradeSell(ticker string, qty, basePrice, sellFactor float64, roundPrice, roundAmount uint) (*exchange.PlacedOrder, error) {
	sellPrice := indicator.RoundFloat(basePrice*sellFactor, roundPrice)
	tick := strings.Replace(ticker, "/", "", -1)

	filters, err := exchange.GetSymbolFilters(tick)
	if err != nil {
		return nil, fmt.Errorf("sell: %w", err)
	}
	adjQty, adjusted := exchange.AdjustQuantity(qty, sellPrice, filters, roundAmount)
	if adjusted {
		fmt.Printf("SELL qty adjusted from %.8f to %.8f to meet exchange filters (minNotional=%.2f)\n", qty, adjQty, filters.MinNotional)
	}

	order, _, err := tryPlaceOrder("SELL", tick, "SELL", adjQty, sellPrice, filters, roundAmount, func(q float64) (*exchange.PlacedOrder, error) {
		return exchange.NewOrder(tick, "SELL", q, sellPrice)
	})
	if err != nil {
		return nil, err
	}
	return order, nil
}

// TradeMarketBuy places a MARKET buy order
func TradeMarketBuy(ticker string, qty, estimatedPrice float64, roundAmount uint) (*exchange.PlacedOrder, error) {
	tick := strings.Replace(ticker, "/", "", -1)

	filters, err := exchange.GetSymbolFilters(tick)
	if err != nil {
		return nil, fmt.Errorf("market buy: %w", err)
	}
	adjQty, adjusted := exchange.AdjustQuantity(qty, estimatedPrice, filters, roundAmount)
	if adjusted {
		fmt.Printf("MARKET BUY qty adjusted from %.8f to %.8f to meet exchange filters (minNotional=%.2f)\n", qty, adjQty, filters.MinNotional)
	}

	order, _, err := tryPlaceOrder("MARKET BUY", tick, "BUY", adjQty, estimatedPrice, filters, roundAmount, func(q float64) (*exchange.PlacedOrder, error) {
		return exchange.NewMarketOrderWithPrice(tick, "BUY", q, estimatedPrice)
	})
	if err != nil {
		return nil, err
	}
	return order, nil
}

// TradeMarketSell places a MARKET sell order
func TradeMarketSell(ticker string, qty, estimatedPrice float64, roundAmount uint) (*exchange.PlacedOrder, error) {
	tick := strings.Replace(ticker, "/", "", -1)

	filters, err := exchange.GetSymbolFilters(tick)
	if err != nil {
		return nil, fmt.Errorf("market sell: %w", err)
	}
	adjQty, adjusted := exchange.AdjustQuantity(qty, estimatedPrice, filters, roundAmount)
	if adjusted {
		fmt.Printf("MARKET SELL qty adjusted from %.8f to %.8f to meet exchange filters (minNotional=%.2f)\n", qty, adjQty, filters.MinNotional)
	}

	order, _, err := tryPlaceOrder("MARKET SELL", tick, "SELL", adjQty, estimatedPrice, filters, roundAmount, func(q float64) (*exchange.PlacedOrder, error) {
		return exchange.NewMarketOrderWithPrice(tick, "SELL", q, estimatedPrice)
	})
	if err != nil {
		return nil, err
	}
	return order, nil
}

func dataStore(cfg *config.Config) *storage.Store {
	if cfg == nil {
		return nil
	}
	store, err := storage.New(cfg.DataDir)
	if err != nil {
		return nil
	}
	return store
}

// feeAdjustedTakeProfit turns the profit the user wants to keep into the price
// move that delivers it once both fees and the buffer are paid.
func feeAdjustedTakeProfit(cfg *config.Config, takeProfit, feePct float64, dash tradeUI) float64 {
	if cfg == nil || !cfg.Fees.Enabled {
		return takeProfit
	}
	gross := exchange.GrossTargetPct(takeProfit, feePct, cfg.Fees.BufferPct)
	if dash != nil {
		dash.LogInfo(fmt.Sprintf("[yellow]Fee-aware TP[-] keep %.2f%% net -> price must move %.2f%% (fee %.4f%% x2, buffer %.2f%%)",
			takeProfit, gross, feePct, cfg.Fees.BufferPct))
	}
	return gross
}

func recordTrade(cfg *config.Config, record storage.TradeRecord) {
	store := dataStore(cfg)
	if store == nil {
		return
	}
	_ = store.AppendTrade(record)
}

// updateDashAI converts an ai.ConsensusResult into tui.AIConsensusData and updates the dashboard.
func updateDashAI(dash tradeUI, cr *ai.ConsensusResult) {
	data := &tui.AIConsensusData{
		FinalSignal:    string(cr.FinalSignal),
		AvgConfidence:  cr.AvgConfidence,
		BuyScore:       cr.BuyScore,
		SellScore:      cr.SellScore,
		HoldScore:      cr.HoldScore,
		FearGreed:      -1,
		FearGreedLabel: "",
	}
	if cr.SentimentData != nil {
		data.FearGreed = cr.SentimentData.FearGreedIndex
		data.FearGreedLabel = cr.SentimentData.FearGreedLabel
	}
	for _, d := range cr.Decisions {
		data.Agents = append(data.Agents, tui.AgentResult{
			Provider:   string(d.Provider),
			Signal:     string(d.Signal),
			Confidence: d.Confidence,
			Reasoning:  d.Reasoning,
		})
	}
	dash.UpdateAI(data)
}

// entryCondition represents a single scored entry condition with its name and result.
type entryCondition struct {
	Name string
	Met  bool
}

// logEntryConditions logs detailed entry condition breakdown to the orders panel.
func logEntryConditions(dash tradeUI, conditions []entryCondition, score, total, minScore int, scalp bool) {
	label := "Entry"
	if scalp {
		label = "Scalp entry"
	}
	dash.LogInfo(fmt.Sprintf("[yellow]%s: score %d/%d (min %d)[-]", label, score, total, minScore))
	for _, c := range conditions {
		tag := "[green]✓[-]"
		if !c.Met {
			tag = "[red]✗[-]"
		}
		dash.LogInfo(fmt.Sprintf("  %s %s", tag, c.Name))
	}
}

// logStartupStatus logs warnings about missing API keys to the Activity Log
// and updates the AI panel status when keys are not configured.
func logStartupStatus(dash *tui.Dashboard, cfg *config.Config, aiOrch *ai.Orchestrator) {
	// Check Binance API keys
	if exchange.APIKey == "" {
		dash.LogError("[yellow]BINANCE_API_KEY[-] environment variable is not set")
	}
	if exchange.SecretKey == "" {
		dash.LogError("[yellow]BINANCE_SECRET_KEY[-] environment variable is not set")
	}

	// Check AI agent keys and update AI panel
	if cfg.AI.Enabled {
		var missingKeys []string
		if os.Getenv("OPENAI_API_KEY") == "" {
			missingKeys = append(missingKeys, "OPENAI_API_KEY")
		}
		if os.Getenv("DEEPSEEK_API_KEY") == "" {
			missingKeys = append(missingKeys, "DEEPSEEK_API_KEY")
		}
		if os.Getenv("ANTHROPIC_API_KEY") == "" {
			missingKeys = append(missingKeys, "ANTHROPIC_API_KEY")
		}

		if len(missingKeys) > 0 {
			for _, key := range missingKeys {
				dash.LogInfo(fmt.Sprintf("[yellow]⚠[-] %s not set — provider disabled", key))
			}
		}

		if aiOrch != nil {
			dash.LogInfo("AI Agents: [green]ENABLED[-]")
		} else {
			dash.UpdateAIStatus(true, missingKeys)
		}
	} else {
		dash.UpdateAIStatus(false, nil)
	}
}
