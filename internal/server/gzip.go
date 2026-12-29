package server

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"fmt"
	"net"
	"net/http"
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"
)

// jsonGzipMinBytes 小于该字节数的 JSON 不压缩（压缩开销与头部增量大于收益）。
const jsonGzipMinBytes = 1024

// jsonGzipMaxBytes 单次缓冲的 JSON 上限；超出后放弃压缩并立即透传，避免超大响应占用内存。
const jsonGzipMaxBytes = 32 << 20

// gzipCompress 将 data 压缩为独立的 gzip 字节切片；用于一次性预压缩或静态资源。
// data 为待压缩字节，返回压缩后的新切片。
func gzipCompress(data []byte) []byte {
	var out bytes.Buffer
	gz := gzip.NewWriter(&out)
	_, _ = gz.Write(data)
	_ = gz.Close()
	return out.Bytes()
}

// gzipJSONResponseWriter 拦截 Gin 的 WriteHeaderNow/Write，仅对 application/json 缓冲并在收尾压缩。
// 非 JSON（图片、视频流、字幕、文件下载）在首次写出前即判定为直通，行为与未挂中间件一致。
type gzipJSONResponseWriter struct {
	gin.ResponseWriter
	status      int
	size        int
	headerSent  bool // 对上层（Gin/Handler）已表示响应头写出，阻止重复 WriteHeaderNow
	gzipOn      bool
	passthrough bool // 已直接写出到底层 ResponseWriter
	committed   bool // 已向底层 ResponseWriter 写过 header
	decided     bool
	buf         bytes.Buffer
}

// Unwrap 返回底层 gin.ResponseWriter，供 http.ResponseController 穿透访问 Flush/Hijack 等能力。
func (w *gzipJSONResponseWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// Hijack 透传到底层连接接管能力，并禁止后续 finish 向已接管的连接写入数据。
func (w *gzipJSONResponseWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	hijacker, ok := w.ResponseWriter.(http.Hijacker)
	if !ok {
		return nil, nil, fmt.Errorf("underlying writer does not support hijacking")
	}
	w.gzipOn = false
	w.passthrough = true
	w.committed = true
	w.headerSent = true
	w.buf.Reset()
	return hijacker.Hijack()
}

// WriteHeader 记录目标状态码；真正的底层 header 在首次写 body 或 finish 时写出。
func (w *gzipJSONResponseWriter) WriteHeader(code int) {
	if code > 0 && w.status == 0 {
		w.status = code
	}
}

// Status 返回当前状态码（兼容 Gin 日志中间件读取）。
func (w *gzipJSONResponseWriter) Status() int {
	if w.status != 0 {
		return w.status
	}
	return w.ResponseWriter.Status()
}

// Size 返回已写出的字节数（压缩前缓冲字节或底层实际字节）。
func (w *gzipJSONResponseWriter) Size() int {
	if w.passthrough {
		return w.ResponseWriter.Size()
	}
	return w.buf.Len()
}

// Written 对上层返回 header 是否已写出（Gin 的 render 依赖此值决定是否重复 WriteHeaderNow）。
func (w *gzipJSONResponseWriter) Written() bool {
	return w.headerSent
}

// WriteHeaderNow 由 Gin 的 c.JSON/c.Data/render 在写 body 前调用：
// 此时 Content-Type 已由 WriteContentType 设置好，可在此安全决定是否启用 gzip。
func (w *gzipJSONResponseWriter) WriteHeaderNow() {
	if w.headerSent {
		return
	}
	w.headerSent = true
	w.decide()
	if !w.gzipOn {
		w.commitPassthrough()
	}
}

// decide 根据状态码与 Content-Type 判断是否走 gzip 缓冲；只执行一次。
func (w *gzipJSONResponseWriter) decide() {
	if w.decided {
		return
	}
	w.decided = true
	code := w.Status()
	ct := strings.ToLower(w.Header().Get("Content-Type"))
	if code == 200 && strings.HasPrefix(ct, "application/json") && w.Header().Get("Content-Encoding") == "" {
		w.gzipOn = true
	}
}

// commitPassthrough 将未压缩响应头写出到底层 ResponseWriter。
func (w *gzipJSONResponseWriter) commitPassthrough() {
	if w.committed {
		return
	}
	w.committed = true
	w.passthrough = true
	w.ResponseWriter.WriteHeader(w.Status())
}

// Write 写入响应体：gzip 模式下写入内存缓冲，否则直接写底层连接。
// p 为待写数据，返回写入字节数及错误。
func (w *gzipJSONResponseWriter) Write(p []byte) (int, error) {
	if !w.headerSent {
		w.WriteHeaderNow()
	}
	if w.gzipOn {
		if w.buf.Len()+len(p) > jsonGzipMaxBytes {
			// 超大响应放弃压缩，剥离 Content-Encoding 后直接写出。
			w.gzipOn = false
			w.Header().Del("Content-Encoding")
			w.Header().Del("Content-Length")
			w.commitPassthrough()
			_, _ = w.ResponseWriter.Write(w.buf.Bytes())
			w.buf.Reset()
			return w.ResponseWriter.Write(p)
		}
		n, err := w.buf.Write(p)
		w.size = w.buf.Len()
		return n, err
	}
	n, err := w.ResponseWriter.Write(p)
	w.size += n
	return n, err
}

// WriteString 写入字符串响应体。
func (w *gzipJSONResponseWriter) WriteString(s string) (int, error) {
	return w.Write([]byte(s))
}

// Flush 立即刷新：关闭 gzip 缓冲并转为直通，保证流式/SSE 不被缓冲截留。
func (w *gzipJSONResponseWriter) Flush() {
	if w.gzipOn {
		// 显式 Flush 说明调用方在推流（非普通一次性 JSON），转为直通。
		w.gzipOn = false
		if w.buf.Len() > 0 {
			w.commitPassthrough()
			_, _ = w.ResponseWriter.Write(w.buf.Bytes())
			w.buf.Reset()
		} else {
			w.commitPassthrough()
		}
	} else if !w.committed {
		w.headerSent = true
		w.commitPassthrough()
	}
	w.ResponseWriter.Flush()
}

// finish 在 handler 返回后收尾：对缓冲的 JSON 执行压缩并写出，或补写未写出的状态码。
func (w *gzipJSONResponseWriter) finish() {
	if w.gzipOn {
		data := w.buf.Bytes()
		if len(data) >= jsonGzipMinBytes {
			out := gzipCompress(data)
			h := w.Header()
			h.Del("Content-Length")
			h.Del("ETag")
			h.Set("Content-Encoding", "gzip")
			h.Add("Vary", "Accept-Encoding")
			w.committed = true
			w.ResponseWriter.WriteHeader(w.Status())
			_, _ = w.ResponseWriter.Write(out)
			return
		}
		// 过小则不压缩，原样写出（清理可能设置过的 Content-Length 后重写）。
		w.gzipOn = false
		if !w.committed {
			w.commitPassthrough()
		}
		_, _ = w.ResponseWriter.Write(data)
		return
	}
	if !w.committed {
		// 纯状态码响应（如 204/401/304 无 body）在此真正写出状态码。
		w.committed = true
		w.ResponseWriter.WriteHeader(w.Status())
	}
}

// gzipJSONMiddleware 对声明支持 gzip 的非 HEAD 请求开启 JSON 响应压缩。
func gzipJSONMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		// WebSocket 升级与 HEAD 请求不能缓冲/包装响应体（连接会被 Hijack）。
		if c.Request.Method == "HEAD" || strings.Contains(strings.ToLower(c.GetHeader("Connection")), "upgrade") ||
			strings.Contains(strings.ToLower(c.Request.URL.Path), "embywebsocket") ||
			!acceptsGzip(c.GetHeader("Accept-Encoding")) {
			c.Next()
			return
		}
		w := &gzipJSONResponseWriter{ResponseWriter: c.Writer}
		c.Writer = w
		defer w.finish()
		c.Next()
	}
}

// acceptsGzip 判断 Accept-Encoding 值是否包含权重大于 0 的 gzip 编码。
func acceptsGzip(header string) bool {
	if header == "" {
		return false
	}
	for _, part := range strings.Split(strings.ToLower(header), ",") {
		part = strings.TrimSpace(part)
		if part == "gzip" {
			return true
		}
		if !strings.HasPrefix(part, "gzip;") {
			continue
		}
		accepted := true
		for _, param := range strings.Split(part[len("gzip;"):], ";") {
			param = strings.TrimSpace(param)
			if !strings.HasPrefix(param, "q=") {
				continue
			}
			q, err := strconv.ParseFloat(strings.TrimSpace(param[2:]), 64)
			if err != nil || q <= 0 {
				accepted = false
			}
		}
		if accepted {
			return true
		}
	}
	return false
}
