package server

import (
	"context"
	"errors"
	"sync"
)

// imageFlightResult 是图片派生任务的共享结果。data 只读，调用方不得修改。
type imageFlightResult struct {
	mime string
	data []byte
}

type imageFlightCall struct {
	done   chan struct{}
	result imageFlightResult
	err    error
}

// imageFlight 按完整缓存键合并同一时间窗口内的派生图片任务。
// 零值可直接使用，失败结果不会留在 calls 中。
type imageFlight struct {
	mu    sync.Mutex
	calls map[string]*imageFlightCall
}

func (f *imageFlight) do(ctx context.Context, key string, load func(context.Context) (imageFlightResult, error)) (imageFlightResult, error) {
	for {
		if err := ctx.Err(); err != nil {
			return imageFlightResult{}, err
		}
		f.mu.Lock()
		if f.calls == nil {
			f.calls = make(map[string]*imageFlightCall)
		}
		if pending := f.calls[key]; pending != nil {
			f.mu.Unlock()
			select {
			case <-pending.done:
				// 首个请求可能在客户端断开后取消。让仍在等待的请求
				// 接管任务，避免一次断开连带失败所有并发图片请求。
				if (errors.Is(pending.err, context.Canceled) || errors.Is(pending.err, context.DeadlineExceeded)) && ctx.Err() == nil {
					continue
				}
				return pending.result, pending.err
			case <-ctx.Done():
				return imageFlightResult{}, ctx.Err()
			}
		}
		pending := &imageFlightCall{done: make(chan struct{})}
		f.calls[key] = pending
		f.mu.Unlock()

		result, err := load(ctx)
		f.mu.Lock()
		delete(f.calls, key)
		pending.result, pending.err = result, err
		close(pending.done)
		f.mu.Unlock()
		return result, err
	}
}
