package logging

import (
	"io"
	"log/slog"
	"regexp"
	"strings"
	"sync"
	"time"
)

// RingSize 是 WebUI 运行日志面板保留的最近条数。
const RingSize = 500

// Entry 是运行日志的一条快照，字段名直接作为管理端 JSON 输出。
type Entry struct {
	Time    string `json:"time"`
	Level   string `json:"level"`
	Message string `json:"message"`
}

// Ring 是固定容量的内存环形日志缓冲；写满后覆盖最旧条目。
type Ring struct {
	mu      sync.Mutex
	entries []Entry
	next    int
	full    bool
}

// NewRing 创建容量为 RingSize 的日志缓冲。
func NewRing() *Ring {
	return &Ring{entries: make([]Entry, RingSize)}
}

var defaultRing = NewRing()

// Logs 返回最近 limit 条日志（按时间正序）；limit<=0 或超过容量时取全部。
func Logs(limit int) []Entry {
	return defaultRing.Snapshot(limit)
}

// Snapshot 返回副本，调用方可以安全序列化。
func (r *Ring) Snapshot(limit int) []Entry {
	r.mu.Lock()
	defer r.mu.Unlock()
	size := len(r.entries)
	if !r.full {
		size = r.next
	}
	if limit <= 0 || limit > size {
		limit = size
	}
	out := make([]Entry, 0, limit)
	start := size - limit
	for i := 0; i < limit; i++ {
		idx := start + i
		if r.full {
			idx = (r.next + idx) % len(r.entries)
		}
		out = append(out, r.entries[idx])
	}
	return out
}

func (r *Ring) add(entry Entry) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.entries[r.next] = entry
	r.next = (r.next + 1) % len(r.entries)
	if r.next == 0 {
		r.full = true
	}
}

// RingWriter 把写入的文本日志按行留存到环形缓冲，供管理端查询。
// 它只是 io.Writer，不参与 slog.Handler 链，避免与标准库 log 的桥接互相调用。
type RingWriter struct {
	ring *Ring
	now  func() time.Time
}

// NewRingWriter 创建默认环形缓冲的写出器。
func NewRingWriter() *RingWriter {
	return &RingWriter{ring: defaultRing, now: time.Now}
}

// Write 按行解析日志并写入环形缓冲；整批共享一次时间格式化结果，避免逐行分配。
func (w *RingWriter) Write(p []byte) (int, error) {
	now := w.now
	if now == nil {
		now = time.Now
	}
	stamp := now().Format(time.RFC3339)
	rest := strings.TrimRight(string(p), "\n")
	for len(rest) > 0 {
		var line string
		if idx := strings.IndexByte(rest, '\n'); idx >= 0 {
			line, rest = rest[:idx], rest[idx+1:]
		} else {
			line, rest = rest, ""
		}
		if strings.TrimSpace(line) == "" {
			continue
		}
		entry := Entry{Time: stamp, Level: "INFO", Message: redactLine(line)}
		for _, field := range strings.Fields(line) {
			switch {
			case strings.HasPrefix(field, "time="):
				entry.Time = strings.Trim(strings.TrimPrefix(field, "time="), `"`)
			case strings.HasPrefix(field, "level="):
				entry.Level = strings.Trim(strings.TrimPrefix(field, "level="), `"`)
			}
		}
		w.ring.add(entry)
	}
	return len(p), nil
}

// SetupTo 把 slog 默认处理器设为「文本输出到 console + 环形缓冲留存」。
// 供 Setup 与测试复用，不写磁盘。
func SetupTo(console io.Writer, debug bool) {
	level := slog.LevelInfo
	if debug {
		level = slog.LevelDebug
	}
	slog.SetDefault(slog.New(slog.NewTextHandler(io.MultiWriter(console, NewRingWriter()), &slog.HandlerOptions{Level: level})))
}

var secretAssignment = regexp.MustCompile(`(?i)\b([a-z0-9_]*(?:password|token|secret|authorization|api_key|apikey|cookie)[a-z0-9_]*)([=:]\s*)(?:"(?:\\.|[^"\\])*"|'[^']*'|[^\s&"']+)`)
var authCredential = regexp.MustCompile(`(?i)\b(?:Bearer|Basic)\s+[^\s,"']+`)
var urlCredential = regexp.MustCompile(`(://)[^\s/@]+:[^\s/@]+@`)

// redactionHint 覆盖 redactSecrets 三个正则可能命中的所有关键字/标记：
// secretAssignment 必含 password/token/secret/authorization/api_key/apikey/cookie 之一，
// authCredential 必含 bearer 或 basic，urlCredential 必含 ://。
// 先用单次 MatchString（零字符串分配）预检，普通日志行直接跳过一次正则替换。
var redactionHint = regexp.MustCompile(`(?i)password|token|secret|authorization|api_key|apikey|cookie|bearer|basic|://`)

// redactLine 在不含敏感提示词时直接返回原行，否则执行完整脱敏。
func redactLine(line string) string {
	if !redactionHint.MatchString(line) {
		return line
	}
	return redactSecrets(line)
}

// redactSecrets 兜底清理整行文本里可能出现的凭据（key=value 形式）。
func redactSecrets(line string) string {
	line = authCredential.ReplaceAllString(line, "[REDACTED]")
	line = secretAssignment.ReplaceAllString(line, "${1}${2}[REDACTED]")
	return urlCredential.ReplaceAllString(line, "${1}[REDACTED]@")
}
