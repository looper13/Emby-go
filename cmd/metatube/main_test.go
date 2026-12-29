package main

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"testing"
	"time"
)

// shutdownTestWait 限制测试的网络操作和各次等待，避免停机回归挂住测试。
const shutdownTestWait = 5 * time.Second

// TestServeUntilShutdownDrainsRequest 通过 t 验证终止信号后，在途请求仍能完整返回。
func TestServeUntilShutdownDrainsRequest(t *testing.T) {
	requestStarted := make(chan struct{})
	finishRequest := make(chan struct{})
	shutdownStarted := make(chan struct{})
	// handler 在允许完成后通过 w 写入完整响应，或在 r 丢失连接时退出。
	handler := func(w http.ResponseWriter, r *http.Request) {
		close(requestStarted)
		select {
		case <-finishRequest:
			_, _ = io.WriteString(w, "completed")
		case <-r.Context().Done():
		}
	}
	httpServer := &http.Server{Handler: http.HandlerFunc(handler)}
	// notifyShutdownStarted 在 Shutdown 关闭监听器后通知测试。
	notifyShutdownStarted := func() {
		close(shutdownStarted)
	}
	httpServer.RegisterOnShutdown(notifyShutdownStarted)
	conn, stop, serveDone := startShutdownTestRequest(t, httpServer, shutdownTestWait)

	select {
	case <-requestStarted:
	case <-time.After(shutdownTestWait):
		t.Fatal("request did not reach the handler")
	}
	stop()
	select {
	case <-shutdownStarted:
	case <-time.After(shutdownTestWait):
		t.Fatal("HTTP shutdown did not start")
	}
	select {
	case err := <-serveDone:
		t.Fatalf("HTTP server returned before the request completed: %v", err)
	default:
	}
	close(finishRequest)

	response, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatal(err)
	}
	if response.StatusCode != http.StatusOK || string(body) != "completed" {
		t.Fatalf("in-flight response = %d %q, want 200 completed", response.StatusCode, body)
	}
	select {
	case err := <-serveDone:
		if err != nil {
			t.Fatalf("graceful shutdown returned %v", err)
		}
	case <-time.After(shutdownTestWait):
		t.Fatal("HTTP server did not return after the request completed")
	}
}

// TestServeUntilShutdownClosesLongRequest 通过 t 验证排空超时后服务按时返回并断开在途连接。
func TestServeUntilShutdownClosesLongRequest(t *testing.T) {
	requestStarted := make(chan struct{})
	requestDisconnected := make(chan struct{})
	// handler 保持 r 对应的连接活跃直到被关闭，期间不向响应写入数据。
	handler := func(_ http.ResponseWriter, r *http.Request) {
		close(requestStarted)
		<-r.Context().Done()
		close(requestDisconnected)
	}
	httpServer := &http.Server{Handler: http.HandlerFunc(handler)}
	_, stop, serveDone := startShutdownTestRequest(t, httpServer, 50*time.Millisecond)
	select {
	case <-requestStarted:
	case <-time.After(shutdownTestWait):
		t.Fatal("request did not reach the handler")
	}
	stop()
	select {
	case err := <-serveDone:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("forced shutdown returned %v, want deadline exceeded", err)
		}
	case <-time.After(shutdownTestWait):
		t.Fatal("HTTP server did not return after the shutdown deadline")
	}
	select {
	case <-requestDisconnected:
	case <-time.After(shutdownTestWait):
		t.Fatal("HTTP server did not disconnect the long request")
	}
}

// startShutdownTestRequest 在回环随机端口启动 httpServer，并发送一个 HTTP 请求。
// t 注册服务端和客户端的清理，shutdownTimeout 是服务端排空时限。
// 返回客户端连接、模拟终止信号的取消函数，以及接收服务端停机结果的通道。
// 绑定端口、连接服务或写入请求失败时结束测试。
func startShutdownTestRequest(t *testing.T, httpServer *http.Server, shutdownTimeout time.Duration) (net.Conn, context.CancelFunc, <-chan error) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, stop := context.WithCancel(t.Context())
	// cleanupServer 在测试提前失败时也会取消停机上下文并释放套接字。
	cleanupServer := func() {
		stop()
		_ = httpServer.Close()
		_ = listener.Close()
	}
	t.Cleanup(cleanupServer)
	serveDone := make(chan error, 1)
	// serve 运行真实的 HTTP 停机流程，并把返回值交给测试。
	serve := func() {
		serveDone <- serveUntilShutdown(ctx, httpServer, listener, shutdownTimeout)
	}
	go serve()

	conn, err := net.DialTimeout("tcp", listener.Addr().String(), shutdownTestWait)
	if err != nil {
		t.Fatal(err)
	}
	// closeClient 在测试结束时释放客户端连接。
	closeClient := func() {
		_ = conn.Close()
	}
	t.Cleanup(closeClient)
	if err := conn.SetDeadline(time.Now().Add(shutdownTestWait)); err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(conn, "GET / HTTP/1.1\r\nHost: localhost\r\n\r\n"); err != nil {
		t.Fatal(err)
	}
	return conn, stop, serveDone
}
