package strategy

import (
	"log"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/wferreirauy/binance-bot/ai"
	"github.com/wferreirauy/binance-bot/config"
	"github.com/wferreirauy/binance-bot/exchange"
	"github.com/wferreirauy/binance-bot/tui"
)

func BullTrade(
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
	period := cfg.HistoricalPrices.Period     // length period for moving average
	interval := cfg.HistoricalPrices.Interval // time intervals of historical prices for trading

	// refresh interval for price polling (default 10 seconds)
	refreshSecs := cfg.RefreshInterval
	if refreshSecs <= 0 {
		refreshSecs = 10
	}
	refreshInterval := time.Duration(refreshSecs) * time.Second

	// initialize binance api client
	client := exchange.NewClient()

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

	// initialize TUI dashboard
	dash := tui.NewDashboard("BULL", symbol)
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
		trader := &liveTrader{
			dash: dash, client: client, cfg: cfg, aiOrch: aiOrch,
			symbol: symbol, ticker: ticker, scoin: scoin, dcoin: dcoin,
			qty: qty, stopLoss: stopLoss, takeProfit: takeProfit, buyFactor: buyFactor, sellFactor: sellFactor,
			roundPrice: roundPrice, roundAmount: roundAmount, period: period, interval: interval, refresh: refreshInterval,
		}
		trader.init()
		trader.runFixedSide(true, max_ops)
	}()

	if err := dash.Run(); err != nil {
		log.Fatalf("TUI error: %v", err)
	}
}
