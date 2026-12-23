package server

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestImageFlightSharesConcurrentLoad(t *testing.T) {
	var flight imageFlight
	var loads atomic.Int32
	started := make(chan struct{})
	release := make(chan struct{})
	load := func(context.Context) (imageFlightResult, error) {
		if loads.Add(1) == 1 {
			close(started)
		}
		<-release
		return imageFlightResult{mime: "image/webp", data: []byte("shared")}, nil
	}

	const count = 20
	results := make(chan imageFlightResult, count)
	errorsCh := make(chan error, count)
	start := make(chan struct{})
	var ready sync.WaitGroup
	for i := 0; i < count; i++ {
		ready.Add(1)
		go func() {
			ready.Done()
			<-start
			result, err := flight.do(context.Background(), "thumbnail:key", load)
			results <- result
			errorsCh <- err
		}()
	}
	ready.Wait()
	close(start)
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("图片任务没有启动")
	}
	time.Sleep(20 * time.Millisecond)
	if got := loads.Load(); got != 1 {
		t.Fatalf("并发同键任务执行了 %d 次", got)
	}
	close(release)
	for i := 0; i < count; i++ {
		if err := <-errorsCh; err != nil {
			t.Fatal(err)
		}
		if result := <-results; string(result.data) != "shared" || result.mime != "image/webp" {
			t.Fatalf("共享结果错误: %+v", result)
		}
	}
}

func TestImageFlightWaiterCanCancelAndFailureDoesNotStick(t *testing.T) {
	var flight imageFlight
	started := make(chan struct{})
	release := make(chan struct{})
	go func() {
		_, _ = flight.do(context.Background(), "key", func(context.Context) (imageFlightResult, error) {
			close(started)
			<-release
			return imageFlightResult{}, nil
		})
	}()
	<-started
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancel()
	if _, err := flight.do(ctx, "key", func(context.Context) (imageFlightResult, error) {
		t.Fatal("取消等待者不应成为 leader")
		return imageFlightResult{}, nil
	}); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("等待者错误 = %v", err)
	}
	close(release)

	wantErr := errors.New("transform failed")
	if _, err := flight.do(context.Background(), "failed", func(context.Context) (imageFlightResult, error) {
		return imageFlightResult{}, wantErr
	}); !errors.Is(err, wantErr) {
		t.Fatalf("首次失败错误 = %v", err)
	}
	called := false
	if _, err := flight.do(context.Background(), "failed", func(context.Context) (imageFlightResult, error) {
		called = true
		return imageFlightResult{data: []byte("recovered")}, nil
	}); err != nil || !called {
		t.Fatalf("失败结果残留，err=%v called=%v", err, called)
	}
}

func TestImageFlightWaiterTakesOverAfterLeaderCancellation(t *testing.T) {
	var flight imageFlight
	started := make(chan struct{})
	leaderCtx, cancelLeader := context.WithCancel(context.Background())
	defer cancelLeader()
	go func() {
		_, _ = flight.do(leaderCtx, "takeover", func(ctx context.Context) (imageFlightResult, error) {
			close(started)
			<-ctx.Done()
			return imageFlightResult{}, ctx.Err()
		})
	}()
	<-started

	resultCh := make(chan imageFlightResult, 1)
	errCh := make(chan error, 1)
	go func() {
		result, err := flight.do(context.Background(), "takeover", func(context.Context) (imageFlightResult, error) {
			return imageFlightResult{data: []byte("recovered")}, nil
		})
		resultCh <- result
		errCh <- err
	}()
	cancelLeader()
	select {
	case err := <-errCh:
		if err != nil {
			t.Fatal(err)
		}
		if result := <-resultCh; string(result.data) != "recovered" {
			t.Fatalf("接管后的图片结果错误: %+v", result)
		}
	case <-time.After(time.Second):
		t.Fatal("等待请求没有接管已取消的图片任务")
	}
}
