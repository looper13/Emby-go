package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"emby-go/internal/config"
	"emby-go/internal/logging"
	"emby-go/internal/server"
)

// 以下变量由发布构建通过 -ldflags "-X main.version=..." 注入，默认值为本地构建。
var (
	version   = "dev"
	commit    = "none"
	buildTime = "unknown"
)

// httpShutdownTimeout 是收到终止信号后留给在途 HTTP 请求的时间。
const httpShutdownTimeout = 10 * time.Second

// main 在 runMain 完成资源清理后将非零退出码交给操作系统。
func main() {
	if code := runMain(); code != 0 {
		os.Exit(code)
	}
}

// runMain 读取命令行与配置，启动应用，并在退出前关闭应用和日志。
// 打印版本或完成优雅停机时返回 0，初始化、监听或停机出错时返回 1。
func runMain() int {
	var (
		configPath = flag.String("c", "", "配置文件路径（默认 config.yaml）")
		showVer    = flag.Bool("version", false, "打印版本号后退出")
	)
	flag.Parse()

	if *showVer {
		fmt.Printf("Emby-go %s (commit %s, built %s)\n", version, commit, buildTime)
		return 0
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// 配置文件优先级：-c > EMBY_CONFIG > config.yaml；端口在配置文件的 port/listen 中设置。
	path := *configPath
	if path == "" {
		path = os.Getenv("EMBY_CONFIG")
	}
	if path == "" {
		path = "config.yaml"
	}
	cfg, err := config.Load(path)
	if err != nil {
		slog.Error("load config", "error", err)
		return 1
	}

	// 日志落盘：程序日志与请求日志分别按天写入 log/，同时保留控制台输出。
	logs := logging.Setup(cfg.Debug)
	defer logs.Close()
	if err := logging.SetRetentionDays(cfg.LogRetentionDays); err != nil {
		slog.Warn("日志保留策略应用失败", "error", err)
	}
	server.BuildVersion, server.BuildCommit, server.BuildTime = version, commit, buildTime

	app, err := server.New(cfg)
	if err != nil {
		slog.Error("create server", "error", err)
		return 1
	}
	defer app.Close()

	httpServer := &http.Server{
		Addr:              cfg.Addr(),
		Handler:           app.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		// ReadTimeout 只覆盖请求头与请求体读取，不限制视频流等长时间响应体输出；
		// 防止客户端慢速发送请求体长期占用连接。MaxHeaderBytes 收紧到 64 KiB。
		ReadTimeout:    30 * time.Second,
		IdleTimeout:    2 * time.Minute,
		MaxHeaderBytes: 64 << 10,
	}
	listener, err := net.Listen("tcp", httpServer.Addr)
	if err != nil {
		slog.Error("listen failed", "addr", httpServer.Addr, "error", err)
		return 1
	}
	slog.Info("Emby-go listening", "addr", httpServer.Addr, "version", version, "config", path)
	if err := serveUntilShutdown(ctx, httpServer, listener, httpShutdownTimeout); err != nil {
		slog.Error("server stopped", "error", err)
		return 1
	}
	return 0
}

// serveUntilShutdown 使用 httpServer 在已绑定的 listener 上处理请求，并由 httpServer 关闭监听器。
// ctx 取消后停止接收新连接，最多等待 shutdownTimeout 让在途请求完成。
// 正常关闭返回 nil。服务或排空出错时返回错误，排空失败时强制关闭连接。
func serveUntilShutdown(ctx context.Context, httpServer *http.Server, listener net.Listener, shutdownTimeout time.Duration) error {
	serveDone := make(chan error, 1)
	// serve 启动 HTTP 服务，并将正常关闭转换为 nil 后通知等待方。
	serve := func() {
		err := httpServer.Serve(listener)
		if errors.Is(err, http.ErrServerClosed) {
			err = nil
		}
		serveDone <- err
	}
	go serve()

	select {
	case err := <-serveDone:
		return err
	case <-ctx.Done():
	}

	slog.Info("shutting down HTTP server", "timeout", shutdownTimeout)
	// 信号上下文已取消，为在途请求单独创建有截止时间的停机上下文。
	shutdownCtx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
	defer cancel()
	if err := httpServer.Shutdown(shutdownCtx); err != nil {
		// 长时媒体流可能超出排空时限，关闭连接以解除阻塞。
		return errors.Join(fmt.Errorf("graceful HTTP shutdown: %w", err), httpServer.Close())
	}
	return <-serveDone
}
