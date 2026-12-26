package main

import (
	"fmt"
	"log"
	"os"
	"strings"
	"time"

	"github.com/urfave/cli/v2"
	"github.com/wferreirauy/binance-bot/config"
	"github.com/wferreirauy/binance-bot/server"
	"github.com/wferreirauy/binance-bot/strategy"
	"github.com/wferreirauy/binance-bot/tui"
)

func main() {
	app := &cli.App{
		Name:     "binance-bot",
		Version:  "v0.15.0",
		Compiled: time.Now(),
		Authors: []*cli.Author{
			{
				Name:  "Walter Ferreira",
				Email: "wferreirauy@gmail.com",
			},
		},
		HelpName:             "binance-bot",
		Usage:                "A program bot to trade in Binance",
		UsageText:            "binance-bot [global options] command <command args>",
		EnableBashCompletion: true,
		Flags: []cli.Flag{
			&cli.StringFlag{
				Name:    "config-file",
				Usage:   "Load configuration from `FILE`",
				Aliases: []string{"f"},
				Value:   os.Getenv("HOME") + "/binance-config.yml",
			},
		},
		Commands: []*cli.Command{
			{
				Name:    "bull-trade",
				Usage:   "Start a bull trade run",
				Aliases: []string{"bt"},
				Flags: []cli.Flag{
					&cli.StringFlag{
						Name:     "ticker",
						Usage:    "ticker to trade, format ABC/USD eg. BTC/USDT",
						Aliases:  []string{"t"},
						Required: true,
					},
					&cli.Float64Flag{
						Name:     "amount",
						Usage:    "how much to trade",
						Aliases:  []string{"a"},
						Required: true,
					},
					&cli.Float64Flag{
						Name:    "stop-loss",
						Usage:   "Stop-Loss percentage float, eg. 3.0",
						Value:   3.0,
						Aliases: []string{"sl"},
					},
					&cli.Float64Flag{
						Name:    "take-profit",
						Usage:   "Take profit percentage float, eg. 2.5",
						Value:   2.5,
						Aliases: []string{"tp"},
					},
					&cli.Float64Flag{
						Name:    "buy-factor",
						Usage:   "target factor for LIMIT buy",
						Value:   0.9999,
						Aliases: []string{"b"},
					},
					&cli.Float64Flag{
						Name:    "sell-factor",
						Usage:   "target factor for LIMIT sell",
						Value:   1.0001,
						Aliases: []string{"s"},
					},
					&cli.IntFlag{
						Name:     "round-price",
						Usage:    "price decimals round",
						Aliases:  []string{"rp"},
						Required: true,
					},
					&cli.IntFlag{
						Name:     "round-amount",
						Usage:    "amount decimals round",
						Aliases:  []string{"ra"},
						Required: true,
					},
					&cli.IntFlag{
						Name:    "operations",
						Usage:   "number of operations",
						Value:   100,
						Aliases: []string{"o"},
					},
				},
				Action: func(cCtx *cli.Context) error {
					strategy.BullTrade(cCtx.String("config-file"), cCtx.String("ticker"), cCtx.Float64("amount"), cCtx.Float64("stop-loss"), cCtx.Float64("take-profit"),
						cCtx.Float64("buy-factor"), cCtx.Float64("sell-factor"), cCtx.Uint("round-price"), cCtx.Uint("round-amount"),
						cCtx.Uint("operations"))
					return nil
				},
			},
			{
				Name:    "bear-trade",
				Usage:   "Start a bear trade run (sell high, buy back low)",
				Aliases: []string{"brt"},
				Flags: []cli.Flag{
					&cli.StringFlag{
						Name:     "ticker",
						Usage:    "ticker to trade, format ABC/USD eg. BTC/USDT",
						Aliases:  []string{"t"},
						Required: true,
					},
					&cli.Float64Flag{
						Name:     "amount",
						Usage:    "how much to trade (amount of source coin to sell)",
						Aliases:  []string{"a"},
						Required: true,
					},
					&cli.Float64Flag{
						Name:    "stop-loss",
						Usage:   "Stop-Loss percentage float (price rises above entry), eg. 3.0",
						Value:   3.0,
						Aliases: []string{"sl"},
					},
					&cli.Float64Flag{
						Name:    "take-profit",
						Usage:   "Take profit percentage float (price drops below entry), eg. 2.5",
						Value:   2.5,
						Aliases: []string{"tp"},
					},
					&cli.Float64Flag{
						Name:    "buy-factor",
						Usage:   "target factor for LIMIT buy back",
						Value:   0.9999,
						Aliases: []string{"b"},
					},
					&cli.Float64Flag{
						Name:    "sell-factor",
						Usage:   "target factor for LIMIT sell entry",
						Value:   1.0001,
						Aliases: []string{"s"},
					},
					&cli.IntFlag{
						Name:     "round-price",
						Usage:    "price decimals round",
						Aliases:  []string{"rp"},
						Required: true,
					},
					&cli.IntFlag{
						Name:     "round-amount",
						Usage:    "amount decimals round",
						Aliases:  []string{"ra"},
						Required: true,
					},
					&cli.IntFlag{
						Name:    "operations",
						Usage:   "number of operations",
						Value:   100,
						Aliases: []string{"o"},
					},
				},
				Action: func(cCtx *cli.Context) error {
					strategy.BearTrade(cCtx.String("config-file"), cCtx.String("ticker"), cCtx.Float64("amount"), cCtx.Float64("stop-loss"), cCtx.Float64("take-profit"),
						cCtx.Float64("buy-factor"), cCtx.Float64("sell-factor"), cCtx.Uint("round-price"), cCtx.Uint("round-amount"),
						cCtx.Uint("operations"))
					return nil
				},
			},
			{
				Name:    "auto-trade",
				Usage:   "Automatically detect market tendency and trade accordingly (bull or bear)",
				Aliases: []string{"at"},
				Flags: []cli.Flag{
					&cli.StringFlag{
						Name:     "ticker",
						Usage:    "ticker to trade, format ABC/USD eg. BTC/USDT",
						Aliases:  []string{"t"},
						Required: true,
					},
					&cli.Float64Flag{
						Name:     "amount",
						Usage:    "how much to trade",
						Aliases:  []string{"a"},
						Required: true,
					},
					&cli.Float64Flag{
						Name:    "stop-loss",
						Usage:   "Stop-Loss percentage float, eg. 3.0",
						Value:   3.0,
						Aliases: []string{"sl"},
					},
					&cli.Float64Flag{
						Name:    "take-profit",
						Usage:   "Take profit percentage float, eg. 2.5",
						Value:   2.5,
						Aliases: []string{"tp"},
					},
					&cli.Float64Flag{
						Name:    "buy-factor",
						Usage:   "target factor for LIMIT buy",
						Value:   0.9999,
						Aliases: []string{"b"},
					},
					&cli.Float64Flag{
						Name:    "sell-factor",
						Usage:   "target factor for LIMIT sell",
						Value:   1.0001,
						Aliases: []string{"s"},
					},
					&cli.IntFlag{
						Name:     "round-price",
						Usage:    "price decimals round",
						Aliases:  []string{"rp"},
						Required: true,
					},
					&cli.IntFlag{
						Name:     "round-amount",
						Usage:    "amount decimals round",
						Aliases:  []string{"ra"},
						Required: true,
					},
					&cli.IntFlag{
						Name:    "operations",
						Usage:   "number of operations",
						Value:   100,
						Aliases: []string{"o"},
					},
					&cli.StringFlag{
						Name:    "strategy",
						Usage:   "force entry strategy: 'bull', 'bear', or 'auto' (detect automatically)",
						Value:   "auto",
						Aliases: []string{"st"},
					},
				},
				Action: func(cCtx *cli.Context) error {
					strategy.DynamicTrade(cCtx.String("config-file"), cCtx.String("ticker"), cCtx.Float64("amount"), cCtx.Float64("stop-loss"), cCtx.Float64("take-profit"),
						cCtx.Float64("buy-factor"), cCtx.Float64("sell-factor"), cCtx.Uint("round-price"), cCtx.Uint("round-amount"),
						cCtx.Uint("operations"), cCtx.String("strategy"))
					return nil
				},
			},
			{
				Name:    "trend-trade",
				Usage:   "Follow the multi-week trend, long (or short, simulated or on the testnet) or in cash",
				Aliases: []string{"tt"},
				Flags: []cli.Flag{
					&cli.StringFlag{
						Name:    "ticker",
						Usage:   "ticker to trade, format ABC/USD",
						Value:   "BTC/USDT",
						Aliases: []string{"t"},
					},
					&cli.Float64Flag{
						Name:     "capital",
						Usage:    "quote amount assigned to the strategy, eg. 1000 USDT",
						Aliases:  []string{"c"},
						Required: true,
					},
					&cli.BoolFlag{
						Name:  "live",
						Usage: "send real orders (long side only); without it every order is simulated",
					},
					&cli.StringFlag{
						Name:  "side",
						Usage: "long (spot), or short (USDⓈ-M perpetual, simulated or on the testnet)",
						Value: "long",
					},
					&cli.BoolFlag{
						Name:  "testnet",
						Usage: "with --side short, send the orders to the Binance futures testnet (no real money)",
					},
				},
				Action: func(cCtx *cli.Context) error {
					return strategy.TrendTrade(cCtx.String("config-file"), cCtx.String("ticker"), cCtx.Float64("capital"), strategy.TrendOptions{
						Side: cCtx.String("side"), Live: cCtx.Bool("live"), Testnet: cCtx.Bool("testnet"),
					})
				},
			},
			{
				Name:    "futures-testnet-check",
				Usage:   "Open, protect and close a minimum-size short on the Binance futures testnet",
				Aliases: []string{"ftc"},
				Flags: []cli.Flag{
					&cli.StringFlag{
						Name:    "ticker",
						Usage:   "ticker to test, format ABC/USD",
						Value:   "BTC/USDT",
						Aliases: []string{"t"},
					},
				},
				Action: func(cCtx *cli.Context) error {
					return strategy.FuturesTestnetCheck(cCtx.String("config-file"), cCtx.String("ticker"), os.Stdout)
				},
			},
			{
				Name:    "top-gainers",
				Usage:   "Monitor top market gainers in real-time",
				Aliases: []string{"tg"},
				Action: func(cCtx *cli.Context) error {
					strategy.TopGainers(cCtx.String("config-file"))
					return nil
				},
			},
			{
				Name:    "rotate-trade",
				Usage:   "Scout a basket of assets and rotate through the configured bridge asset",
				Aliases: []string{"rt"},
				Action: func(cCtx *cli.Context) error {
					strategy.RotationTrade(cCtx.String("config-file"))
					return nil
				},
			},
			{
				Name:    "backtest",
				Usage:   "Backtest a strategy on Binance history, with costs and a buy & hold comparison",
				Aliases: []string{"btst"},
				Flags: []cli.Flag{
					&cli.StringFlag{
						Name:     "ticker",
						Usage:    "ticker to backtest, format ABC/USD eg. BTC/USDT",
						Aliases:  []string{"t"},
						Required: true,
					},
					&cli.StringFlag{
						Name:    "strategy",
						Usage:   "strategy to simulate: " + strings.Join(strategy.StrategyNames(), ", "),
						Value:   "classic-bull",
						Aliases: []string{"st"},
					},
					&cli.IntFlag{
						Name:    "days",
						Usage:   "days of history to replay (default: 30, or 1825 for the trend strategies)",
						Aliases: []string{"d"},
					},
					&cli.Float64Flag{
						Name:    "stop-loss",
						Usage:   "Stop-Loss percentage (ignored by the trend strategies)",
						Value:   3.0,
						Aliases: []string{"sl"},
					},
					&cli.Float64Flag{
						Name:    "take-profit",
						Usage:   "Take profit percentage (ignored by the trend strategies)",
						Value:   2.5,
						Aliases: []string{"tp"},
					},
				},
				Action: func(cCtx *cli.Context) error {
					strategy.Backtest(cCtx.String("config-file"), cCtx.String("ticker"), cCtx.String("strategy"), strategy.BacktestOptions{
						Days: cCtx.Int("days"), StopLoss: cCtx.Float64("stop-loss"), TakeProfit: cCtx.Float64("take-profit"),
					})
					return nil
				},
			},
			{
				Name:    "serve",
				Usage:   "Serve persisted trade, scout, and value history over HTTP",
				Aliases: []string{"srv"},
				Action: func(cCtx *cli.Context) error {
					return server.Serve(cCtx.String("config-file"))
				},
			},
			{
				Name:    "validate-config",
				Usage:   "Validate the configured YAML file without starting a trading session",
				Aliases: []string{"vc"},
				Action: func(cCtx *cli.Context) error {
					var c config.Config
					cfg, err := c.Read(cCtx.String("config-file"))
					if err != nil {
						return err
					}
					errs := cfg.Validate()
					if len(errs) > 0 {
						for _, err := range errs {
							fmt.Fprintf(os.Stderr, "- %v\n", err)
						}
						return fmt.Errorf("config validation failed with %d issue(s)", len(errs))
					}
					fmt.Printf("Config OK: %s\n", cCtx.String("config-file"))
					return nil
				},
			},
		},
	}

	tui.Version = app.Version
	if err := app.Run(os.Args); err != nil {
		log.Fatal(err)
	}
}
