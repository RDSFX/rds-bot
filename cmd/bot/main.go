package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"
	_ "time/tzdata"

	"rds-bot/internal/app"
)

func main() {
	configPath := flag.String("config", ".config", "配置目录路径")
	check := flag.Bool("check", false, "检查配置后退出")
	initDB := flag.Bool("init-db", false, "初始化 PostgreSQL 业务表后退出")
	flag.Parse()
	cfg, err := app.LoadConfig(*configPath)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	tools := app.NewRegistry()
	if err = app.RegisterConfiguredTools(tools, cfg); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	if err = app.RegisterBuiltinTools(tools); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	if *check {
		fmt.Println("配置检查通过")
		return
	}
	if *initDB {
		if err := app.InitDatabase(cfg.Database); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		fmt.Println("PostgreSQL 初始化完成")
		return
	}
	store, err := app.OpenStore(cfg.Database)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	defer store.Close()
	logs := app.NewLogHub(500)
	model := &app.HTTPModel{Client: &http.Client{Timeout: time.Duration(cfg.Limits.RequestSeconds) * time.Second}}
	agent := &app.Agent{Config: cfg, Store: store, Tools: tools, Model: model, HTTP: &http.Client{Timeout: 20 * time.Second}, Logs: logs}
	logger := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo}))
	transport := app.NewOneBot(cfg.OneBot.URL, cfg.OneBot.AccessToken)
	bot := app.NewBot(cfg, store, transport, agent, logger)
	transport.Attach(bot)
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	if cfg.LogAddr != "off" {
		addr, logErr := app.StartLogServer(ctx, cfg.LogAddr, logs)
		if logErr != nil {
			logger.Warn("日志面板启动失败", "addr", cfg.LogAddr, "error", logErr)
		} else {
			logger.Info("日志面板已启动", "url", "http://"+addr)
		}
	}
	bot.Start(ctx)
	defer bot.Stop()
	errCh := make(chan error, 1)
	go func() { errCh <- transport.Start(ctx) }()
	select {
	case err = <-errCh:
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
		}
	case <-ctx.Done():
	}
}
