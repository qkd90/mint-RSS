package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"
	_ "time/tzdata"
)

const (
	defaultListenAddr = ":38471"
	defaultFetchLimit = 100
	maxFetchLimit     = 1000
)

// 打包脚本通过 -ldflags -X 注入，页面和 /healthz 用来确认部署是否生效。
var (
	buildVersion = "dev"
	buildTime    = ""
)

func main() {
	if len(os.Args) == 2 && os.Args[1] == "healthcheck" {
		_, port, err := net.SplitHostPort(env("MINT_LISTEN", defaultListenAddr))
		if err == nil {
			client := &http.Client{Timeout: 3 * time.Second, Transport: &http.Transport{}}
			var response *http.Response
			response, err = client.Get("http://127.0.0.1:" + port + "/healthz")
			if err == nil {
				response.Body.Close()
				if response.StatusCode == http.StatusOK {
					return
				}
				err = fmt.Errorf("健康检查返回 HTTP %d", response.StatusCode)
			}
		}
		slog.Error("健康检查失败", "error", err)
		os.Exit(1)
	}
	if err := run(); err != nil {
		slog.Error("Mint RSS 退出", "error", err)
		os.Exit(1)
	}
}

func run() error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	limit, err := strconv.Atoi(env("MINT_DEFAULT_FETCH_LIMIT", strconv.Itoa(defaultFetchLimit)))
	if err != nil || limit < 1 || limit > maxFetchLimit {
		return fmt.Errorf("MINT_DEFAULT_FETCH_LIMIT 必须为 1–%d", maxFetchLimit)
	}
	allowPrivate, err := strconv.ParseBool(env("MINT_ALLOW_PRIVATE_FEEDS", "false"))
	if err != nil {
		return errors.New("MINT_ALLOW_PRIVATE_FEEDS 必须为 true 或 false")
	}
	seed, err := strconv.ParseBool(env("MINT_SEED_FEEDS", "true"))
	if err != nil {
		return errors.New("MINT_SEED_FEEDS 必须为 true 或 false")
	}
	location, err := time.LoadLocation(env("MINT_TIME_ZONE", "Asia/Shanghai"))
	if err != nil {
		return fmt.Errorf("读取 MINT_TIME_ZONE: %w", err)
	}
	store, err := openStore(ctx, env("MINT_DB", "data/mint-rss.db"))
	if err != nil {
		return err
	}
	defer store.db.Close()

	if seed {
		added, err := store.seedFeeds(ctx, limit)
		if err != nil {
			return fmt.Errorf("导入预置订阅: %w", err)
		}
		if added != 0 {
			slog.Info("预置订阅已导入，将在后台刷新", "added", added)
		}
	}

	worker := &refresher{
		store: store, client: feedClient(allowPrivate), wake: make(chan struct{}, 1),
		historyWake:     make(chan struct{}, 1),
		fullArticleWake: make(chan struct{}, 1), zhihuAccessSecret: os.Getenv("MINT_ZHIHU_ACCESS_SECRET"),
	}
	app, err := newWebApp(store, worker, limit, location)
	if err != nil {
		return err
	}
	server := &http.Server{
		Addr: env("MINT_LISTEN", defaultListenAddr), Handler: app.routes(env("MINT_USER", "mint"), os.Getenv("MINT_PASSWORD")),
		ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 30 * time.Second,
		WriteTimeout: 45 * time.Second, IdleTimeout: time.Minute,
		MaxHeaderBytes: 64 << 10,
	}

	listener, err := net.Listen("tcp", server.Addr)
	if err != nil {
		return err
	}
	workerDone := make(chan struct{})
	go func() {
		defer close(workerDone)
		worker.run(ctx)
	}()
	serverErr := make(chan error, 1)
	go func() { serverErr <- server.Serve(listener) }()
	slog.Info("Mint RSS 开始监听", "address", listener.Addr())

	select {
	case <-ctx.Done():
	case err = <-serverErr:
		if errors.Is(err, http.ErrServerClosed) {
			err = nil
		}
	}
	stop()
	shutdown, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if shutdownErr := server.Shutdown(shutdown); shutdownErr != nil {
		err = errors.Join(err, shutdownErr, server.Close())
	}
	<-workerDone
	return err
}

func env(key, fallback string) string {
	if value := os.Getenv(key); value != "" {
		return value
	}
	return fallback
}
