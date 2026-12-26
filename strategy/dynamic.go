package strategy

import (
	"fmt"
	"log"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/wferreirauy/binance-bot/ai"
	"github.com/wferreirauy/binance-bot/config"
	"github.com/wferreirauy/binance-bot/exchange"
	"github.com/wferreirauy/binance-bot/indicator"
	"github.com/wferreirauy/binance-bot/tui"
)

// DynamicTrade automatically detects market tendency and switches between
// bull (buy-low/sell-high) and bear (sell-high/buy-low) strategies per operation.
func DynamicTrade(
	configFile string,
	symbol string,
	qty float64,
	stopLoss float64,
	takeProfit float64,
	buyFactor float64,
	sellFactor float64,
	roundPrice uint,
	roundAmount uint,
	max_ops uint,
	strategy string,
) {

	// read config.yml file
	var c config.Config
	cfg, err := c.Read(configFile)
	if err != nil {
		log.Fatal(err)
	}
	if cfg.BaseURL != "" {
		exchange.BaseURL = cfg.BaseURL
	}
	SetBuyBackBufferPct(cfg.BuyBackBuffer())
	period := cfg.HistoricalPrices.Period
	interval := cfg.HistoricalPrices.Interval

	// refresh interval for price polling (default 10 seconds)
	refreshSecs := cfg.RefreshInterval
	if refreshSecs <= 0 {
		refreshSecs = 10
	}
	refreshInterval := time.Duration(refreshSecs) * time.Second

	// initialize binance api client
	client := exchange.NewClient()

	// validate strategy flag
	strategy = strings.ToLower(strategy)
	if strategy != "auto" && strategy != "bull" && strategy != "bear" {
		log.Fatal("error: --strategy must be 'auto', 'bull', or 'bear'")
	}

	// validate symbol in format 0-9A-Z/0-9A-Z
	if re := regexp.MustCompile(`(?m)^[0-9A-Z]{1,8}/[0-9A-Z]{2,8}$`); !re.Match([]byte(symbol)) {
		log.Fatal("error parsing ticker: must match ^[0-9A-Z]{1,8}/[0-9A-Z]{2,8}$")
	}
	scoin, dcoin, found := strings.Cut(symbol, "/")
	if !found {
		log.Fatal("error parsing ticker: \"/\" is missing ")
	}
	ticker := strings.Replace(symbol, "/", "", -1)

	// initialize AI orchestrator
	var aiOrch *ai.Orchestrator
	if cfg.AI.Enabled {
		aiOrch = ai.NewOrchestrator(
			os.Getenv("OPENAI_API_KEY"),
			os.Getenv("DEEPSEEK_API_KEY"),
			os.Getenv("ANTHROPIC_API_KEY"),
			cfg.AI.Providers.OpenAI.Model,
			cfg.AI.Providers.DeepSeek.Model,
			cfg.AI.Providers.Claude.Model,
		)
		if !aiOrch.IsEnabled() {
			aiOrch = nil
		}
	}

	// initialize TUI dashboard with mode based on strategy
	initialMode := "AUTO"
	if strategy == "bull" {
		initialMode = "BULL (waiting)"
	} else if strategy == "bear" {
		initialMode = "BEAR (waiting)"
	}
	dash := tui.NewDashboard(initialMode, symbol)
	dash.SetConfig(cfg)

	// initialize file logger
	fl, err := tui.NewFileLogger("binance-bot.log")
	if err != nil {
		log.Printf("Warning: could not open log file: %v", err)
	} else {
		defer fl.Close()
		dash.SetFileLogger(fl)
	}

	// run trade logic in a goroutine, TUI runs on main thread
	go func() {
		defer dash.Stop()
		dash.SetRefreshInterval(refreshInterval)
		dash.SetParams(&tui.TradeParams{
			Amount: qty, StopLoss: stopLoss, TakeProfit: takeProfit,
			BuyFactor: buyFactor, SellFactor: sellFactor,
			RoundPrice: roundPrice, RoundAmt: roundAmount, MaxOps: max_ops,
		})
		logStartupStatus(dash, cfg, aiOrch)
		if strategy == "auto" {
			dash.LogInfo("[cyan::b]AUTO MODE[-] — tendency will be detected each operation")
		} else {
			dash.LogInfo(fmt.Sprintf("[cyan::b]%s STRATEGY[-] — will wait for matching tendency before entering", strings.ToUpper(strategy)))
		}
		trader := &liveTrader{
			dash: dash, client: client, cfg: cfg, aiOrch: aiOrch,
			symbol: symbol, ticker: ticker, scoin: scoin, dcoin: dcoin,
			qty: qty, stopLoss: stopLoss, takeProfit: takeProfit, buyFactor: buyFactor, sellFactor: sellFactor,
			roundPrice: roundPrice, roundAmount: roundAmount, period: period, interval: interval, refresh: refreshInterval,
		}
		trader.init()
		trader.dynamicTradeLoop(strategy, max_ops)
	}()

	if err := dash.Run(); err != nil {
		log.Fatalf("TUI error: %v", err)
	}
}

func dynamicEntryBalanceCheck(ticker string, isBull bool, qty, price, buyFactor, sellFactor float64, roundPrice, roundAmount uint) (*exchange.OrderBalanceCheck, error) {
	side := "BUY"
	entryPrice := indicator.RoundFloat(price*buyFactor, roundPrice)
	if !isBull {
		side = "SELL"
		entryPrice = indicator.RoundFloat(price*sellFactor, roundPrice)
	}
	filters, err := exchange.GetSymbolFilters(ticker)
	if err != nil {
		return nil, err
	}
	adjQty, _ := exchange.AdjustQuantity(qty, entryPrice, filters, roundAmount)
	return exchange.CheckOrderBalanceWithFilters(ticker, side, adjQty, entryPrice, filters)
}

func dynamicEntryBalanceAvailable(dash tradeUI, ticker string, isBull bool, qty, price, buyFactor, sellFactor float64, roundPrice, roundAmount uint, lastWaitState *string) bool {
	check, err := dynamicEntryBalanceCheck(ticker, isBull, qty, price, buyFactor, sellFactor, roundPrice, roundAmount)
	if err != nil {
		dash.LogError(fmt.Sprintf("Entry balance check failed: %v", err))
		return false
	}
	if check.Sufficient() {
		return true
	}
	mode := "BULL"
	if !isBull {
		mode = "BEAR"
	}
	state := fmt.Sprintf("balance-wait:%s:%.2f", mode, check.Required-check.Available)
	if lastWaitState == nil || *lastWaitState != state {
		dash.LogInfo(fmt.Sprintf("[yellow]%s entry skipped[-] — %s %s needs %.8f %s, available %.8f; waiting for a compatible tendency",
			mode, check.Symbol, check.Side, check.Required, check.Asset, check.Available))
		if lastWaitState != nil {
			*lastWaitState = state
		}
	}
	return false
}

// dynamicTradeLoop re-detects the tendency on every scan and trades the side it
// points to. An unconfirmed ("flat") tendency never opens a position.
func (l *liveTrader) dynamicTradeLoop(strategy string, maxOps uint) {
	for operation := 1; operation <= int(maxOps); operation++ {
		l.dash.SetOperation(operation)
		l.dash.SetPhase("DETECTING TENDENCY")
		var lastState string // avoids repeating the same waiting message
		var pos *position
		for ; pos == nil; time.Sleep(l.refresh) {
			tendency, err := l.tendency(l.cfg.TradingTendencyParams())
			if err != nil {
				l.dash.LogError(fmt.Sprintf("Tendency detection: %v", err))
				continue
			}
			isBull := tendency == "up"
			if tendency == "flat" || (strategy == "bull" && !isBull) || (strategy == "bear" && isBull) {
				l.dash.SetTradeMode(strings.ToUpper(strategy) + " (waiting)")
				if state := "wait:" + tendency; state != lastState {
					l.dash.LogInfo(fmt.Sprintf("[yellow]Tendency is %s[-] — waiting for one that matches the %s strategy", tendency, strings.ToUpper(strategy)))
					lastState = state
				}
				if sig, _, price, err := l.fetchSignals(tendency); err == nil {
					l.showSignals(sig, price, tendency, macdCrossLabel(sig, isBull))
				}
				continue
			}
			price, err := exchange.GetPrice(l.client, l.ticker)
			if err != nil {
				l.dash.LogError(fmt.Sprintf("Entry balance price check: %v", err))
				continue
			}
			if !dynamicEntryBalanceAvailable(l.dash, l.ticker, isBull, l.qty, price, l.buyFactor, l.sellFactor, l.roundPrice, l.roundAmount, &lastState) {
				l.dash.SetTradeMode(modeName(isBull) + " (waiting balance)")
				continue
			}
			if state := "scan:" + tendency; state != lastState {
				l.dash.SetTradeMode(modeName(isBull))
				l.dash.LogInfo(fmt.Sprintf("[::b]%s[-] tendency detected on %s — scanning for entry", modeName(isBull), l.cfg.Tendency.Interval))
				lastState = state
			}
			l.dash.SetPhase("SCANNING " + map[bool]string{true: "BUY", false: "SELL"}[isBull])
			pos = l.tryEntry(isBull, tendency)
		}
		l.afterOperation(operation, l.manageExit(pos))
	}
}
