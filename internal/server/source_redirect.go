package server

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"sync"
	"time"

	"emby-go/internal/scanner"
	"emby-go/internal/store"

	"github.com/gin-gonic/gin"
)

const (
	// redirectCachePositiveTTL 缓存已解析直链的时间。CDN 签名地址的有效期通常以小时计，
	// 取 2 分钟可在大幅减少每次拖动进度条时的 Range 探测的同时，避免签名临期失效。
	redirectCachePositiveTTL = 2 * time.Minute
	// redirectCacheNegativeTTL 缓存失败结果的时间，防止上游故障时并发请求反复打满重试。
	redirectCacheNegativeTTL = 20 * time.Second
	// redirectCacheMaxEntries 限制进程级直链缓存的最大条目数，超出时清理过期项。
	redirectCacheMaxEntries = 2048
)

// sourceRedirectClient 为直链解析复用连接，并保留每一跳的响应供调用方处理。
var sourceRedirectClient = &http.Client{
	Transport: newSourceRedirectTransport(),
	// CheckRedirect 拒绝自动发送下一跳请求 request（via 是已发送的请求），并保留当前响应。
	CheckRedirect: func(request *http.Request, via []*http.Request) error {
		return http.ErrUseLastResponse
	},
}

// redirectCacheEntry 保存一次直链解析的结果、过期时间及完成通知 channel。
type redirectCacheEntry struct {
	url       string
	err       error
	expires   time.Time
	done      chan struct{} // 解析完成后关闭。
	completed bool
}

// redirectURLCache 是进程级的直链解析缓存与并发合并器（singleflight）。
// 条目按 raw + "\n" + User-Agent 区分，自带后台超时 context，避免单个客户端断开拖垮其它请求。
type redirectURLCache struct {
	mu      sync.Mutex
	entries map[string]*redirectCacheEntry
}

// playbackRedirects 缓存所有库共用的直链解析结果（键含 raw 与 User-Agent）。
var playbackRedirects = &redirectURLCache{entries: make(map[string]*redirectCacheEntry)}

// newSourceRedirectTransport 返回直链解析专用的连接池，继承默认拨号和 TLS 设置。
func newSourceRedirectTransport() *http.Transport {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.MaxIdleConns = 128
	transport.MaxIdleConnsPerHost = 32
	transport.IdleConnTimeout = 90 * time.Second
	transport.ResponseHeaderTimeout = 8 * time.Second
	return transport
}

// resolve 返回 raw 在指定 User-Agent 下的最终直链。命中缓存或合并进行中的请求时直接复用结果；
// 调用方传入的 ctx 仅用于等待（取消等待不影响后台共享解析任务）。
func (c *redirectURLCache) resolve(ctx context.Context, raw, userAgent string) (string, error) {
	key := raw + "\n" + userAgent
	for {
		now := time.Now()
		c.mu.Lock()
		entry := c.entries[key]
		if entry != nil {
			if entry.completed {
				if now.Before(entry.expires) {
					resolved, err := entry.url, entry.err
					c.mu.Unlock()
					return resolved, err
				}
				delete(c.entries, key)
				entry = nil
			}
			if entry != nil {
				// 已有同一 key 的解析在后台执行：只等待结果，不重复发起上游请求。
				done := entry.done
				c.mu.Unlock()
				select {
				case <-done:
					continue
				case <-ctx.Done():
					return "", ctx.Err()
				}
			}
		}
		if entry == nil {
			if len(c.entries) >= redirectCacheMaxEntries {
				c.pruneLocked(now)
			}
			entry = &redirectCacheEntry{done: make(chan struct{})}
			c.entries[key] = entry
			c.mu.Unlock()

			flightCtx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
			resolved, err := resolveLibraryPlaybackURL(flightCtx, raw, userAgent)
			timedOut := flightCtx.Err() != nil
			cancel()

			c.mu.Lock()
			entry.url, entry.err = resolved, err
			entry.completed = true
			close(entry.done)
			switch {
			case timedOut || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded):
				// 超时或取消属于临时故障，不写入负缓存，下一次请求立即重试。
				delete(c.entries, key)
			case err != nil:
				entry.expires = time.Now().Add(redirectCacheNegativeTTL)
			default:
				entry.expires = time.Now().Add(redirectCachePositiveTTL)
			}
			c.mu.Unlock()
			return resolved, err
		}
	}
}

// pruneLocked 清理过期且已完成的条目；若仍达到上限则淘汰任意已完成条目，调用方需持有 c.mu。
func (c *redirectURLCache) pruneLocked(now time.Time) {
	for key, entry := range c.entries {
		if entry.completed && now.After(entry.expires) {
			delete(c.entries, key)
		}
	}
	for key, entry := range c.entries {
		if len(c.entries) < redirectCacheMaxEntries {
			break
		}
		// 只淘汰已完成的条目，不中断正在进行的 flight。
		if entry.completed {
			delete(c.entries, key)
		}
	}
}

// libraryPlaybackURL 根据 library 的播放设置解析原始地址 raw，使用 c 的请求头中的 User-Agent。
// 直链结果在进程内短时缓存（成功 2 分钟、失败 20 秒），相同地址的并发解析合并为一次后台请求。
// 返回播放地址，或在请求失败、跳转无效或超出次数限制时返回错误。
func libraryPlaybackURL(c *gin.Context, raw string, library store.Library) (string, error) {
	if library.ProxyEnabled || !library.ResolveRedirects {
		return raw, nil
	}
	return playbackRedirects.resolve(c.Request.Context(), raw, c.GetHeader("User-Agent"))
}

// resolveLibraryPlaybackURL 通过最多 5 跳同源 GET Range 请求解析上游直链。
// ctx 控制整个解析过程的超时与取消，userAgent 非空时透传给上游；跨源 Location 直接返回不再跟随。
func resolveLibraryPlaybackURL(ctx context.Context, raw, userAgent string) (string, error) {
	current := raw
	for range 5 {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, current, nil)
		if err != nil {
			return "", errors.New("无效的直链解析地址")
		}
		// Some download services only redirect GET. Do not consume the media body.
		req.Header.Set("Range", "bytes=0-0")
		req.Header.Set("Accept-Encoding", "identity")
		if userAgent != "" {
			req.Header.Set("User-Agent", userAgent)
		}
		resp, err := sourceRedirectClient.Do(req)
		if err != nil {
			return "", errors.New("获取上游直链失败或超时")
		}
		// 有界排空短跳转响应体，让下一跳可以复用 Keep-Alive 连接。
		if resp.StatusCode >= 300 && resp.StatusCode < 400 {
			_, _ = io.CopyN(io.Discard, resp.Body, 4096)
		}
		resp.Body.Close()
		switch resp.StatusCode {
		case http.StatusMovedPermanently, http.StatusFound, http.StatusSeeOther, http.StatusTemporaryRedirect, http.StatusPermanentRedirect:
			location, err := resp.Location()
			if err != nil || !scanner.ValidHTTP(location.String()) {
				return "", errors.New("上游返回了无效的直链重定向")
			}
			previous, _ := url.Parse(current)
			// AList's cross-origin Location is handed to the player. Never fetch
			// the cloud video merely to discover its URL or a further CDN redirect.
			if location.Scheme != previous.Scheme || location.Host != previous.Host {
				return location.String(), nil
			}
			current = location.String()
		default:
			if resp.StatusCode >= 200 && resp.StatusCode < 300 && current != raw {
				return current, nil
			}
			return "", errors.New("上游未返回可用的直链重定向，请确认已开启 302")
		}
	}
	return "", errors.New("上游直链重定向次数过多")
}
