package server

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"time"

	"emby-go/internal/scanner"
	"emby-go/internal/store"

	"github.com/gin-gonic/gin"
)

// sourceRedirectClient 为直链解析复用连接，并保留每一跳的响应供调用方处理。
var sourceRedirectClient = &http.Client{
	Transport: newSourceRedirectTransport(),
	// CheckRedirect 拒绝自动发送下一跳请求 request（via 是已发送的请求），并保留当前响应。
	CheckRedirect: func(request *http.Request, via []*http.Request) error {
		return http.ErrUseLastResponse
	},
}

// newSourceRedirectTransport 返回直链解析专用的连接池，继承默认拨号和 TLS 设置。
func newSourceRedirectTransport() *http.Transport {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.MaxIdleConns = 128
	transport.MaxIdleConnsPerHost = 32
	transport.IdleConnTimeout = 90 * time.Second
	transport.ResponseHeaderTimeout = 8 * time.Second
	return transport
}

// libraryPlaybackURL 根据 library 的播放设置解析原始地址 raw，使用 c 的请求上下文和 User-Agent。
// 返回播放地址，或在请求失败、跳转无效或超出次数限制时返回错误。
func libraryPlaybackURL(c *gin.Context, raw string, library store.Library) (string, error) {
	if library.ProxyEnabled || !library.ResolveRedirects {
		return raw, nil
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), 8*time.Second)
	defer cancel()
	current := raw
	for range 5 {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, current, nil)
		if err != nil {
			return "", errors.New("无效的直链解析地址")
		}
		// Some download services only redirect GET. Do not consume the media body.
		req.Header.Set("Range", "bytes=0-0")
		req.Header.Set("Accept-Encoding", "identity")
		if ua := c.GetHeader("User-Agent"); ua != "" {
			req.Header.Set("User-Agent", ua)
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
