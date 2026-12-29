package server

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"emby-go/internal/cache"
	"emby-go/internal/config"
	"emby-go/internal/scanner"
	"emby-go/internal/subtitle"
	"github.com/gin-gonic/gin"
)

// audioSession owns one user-scoped FFmpeg output and its original item/source authorization.
type audioSession struct {
	userID        int64
	libraryID     int64
	movieID       int64
	item, dir     string
	clientSession string
	// mediaSourceID identifies the STRM version whose authorization must survive playlist reads.
	mediaSourceID string
	cancel        context.CancelFunc
	done          chan struct{}
	touched       atomic.Int64
	// authMu 保护 authCache；分片请求并发到达时避免竞争。
	authMu    sync.Mutex
	authCache audioHLSAuthCache
}

// audioHLSAuthCache 缓存一次音频 HLS 分片授权通过的状态。
// 通过 accessVersion（含用户启停与授权策略修订）和 movieVersion（含影片元数据/库版本）失效。
type audioHLSAuthCache struct {
	accessVersion string
	movieVersion  string
	expires       time.Time
	valid         bool
}

func playbackWorkers(cfg config.Config) int {
	if cfg.PlaybackConcurrency <= 0 {
		return 2
	}
	return min(cfg.PlaybackConcurrency, 4)
}

func playbackCacheMB(cfg config.Config) int {
	if cfg.PlaybackCacheMB <= 0 {
		return 2048
	}
	return cfg.PlaybackCacheMB
}

func (a *App) acquireMediaProcess() (func(), bool) {
	a.mediaMu.Lock()
	defer a.mediaMu.Unlock()
	if a.rootCtx.Err() != nil || a.mediaProcesses >= playbackWorkers(a.configSnapshot()) {
		return nil, false
	}
	a.mediaProcesses++
	a.mediaWG.Add(1)
	var once sync.Once
	return func() {
		once.Do(func() { a.mediaMu.Lock(); a.mediaProcesses--; a.mediaMu.Unlock(); a.mediaWG.Done() })
	}, true
}

func (a *App) ffmpegExecutable() (string, error) {
	cfg := a.configSnapshot()
	if !cfg.FFmpegEnabled {
		return "", errors.New("请先在系统配置中启用 FFmpeg 播放处理")
	}
	path := strings.TrimSpace(cfg.FFmpegPath)
	if path == "" {
		path = "ffmpeg"
	}
	resolved, err := exec.LookPath(path)
	if err != nil {
		return "", errors.New("未找到 FFmpeg，请检查系统配置中的路径")
	}
	return resolved, nil
}

type limitedBuffer struct {
	data []byte
	max  int
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	if len(b.data)+len(p) > b.max {
		return 0, errors.New("字幕提取结果过大")
	}
	b.data = append(b.data, p...)
	return len(p), nil
}

// extractSubtitle 使用 FFmpeg 从所选来源提取一个内封字幕轨并缓存结果。
// c 提供条目与来源路由，source 是真实媒体 URL，index 是容器流索引，format 是目标字幕格式。
// 此方法写入字幕字节或 HTTP 错误，并在返回前回收临时代理和进程配额。
func (a *App) extractSubtitle(c *gin.Context, source string, index int, format string) {
	if format != "vtt" && format != "srt" && format != "ass" && format != "ssa" {
		c.Status(415)
		return
	}
	program, err := a.ffmpegExecutable()
	if err != nil {
		c.JSON(409, gin.H{"error": err.Error()})
		return
	}
	key := fmt.Sprintf("%x:%d:%s", sha256.Sum256([]byte(source)), index, format)
	a.mediaMu.Lock()
	if a.subtitleBytes == nil {
		// 字幕轨数量与多用户并发提取容易超过 8 条；放宽到 64 条并以 64MB 总量封顶。
		a.subtitleBytes = cache.NewMemoryBounded(64, subtitle.MaxFileSize, 64<<20)
	}
	data, hit := a.subtitleBytes.Get(key)
	a.mediaMu.Unlock()
	if hit {
		c.Data(200, subtitle.MIME(format), data)
		return
	}
	release, ok := a.acquireMediaProcess()
	if !ok {
		c.JSON(429, gin.H{"error": "播放处理繁忙，请稍后重试"})
		return
	}
	defer release()
	ctx, cancel := context.WithTimeout(c.Request.Context(), a.configSnapshot().ProbeTimeout())
	defer cancel()
	stop := context.AfterFunc(a.rootCtx, cancel)
	defer stop()
	mux := map[string]string{"vtt": "webvtt", "srt": "srt", "ass": "ass", "ssa": "ass"}[format]
	movie, _, id, valid := a.resolvePlaybackTarget(c.Param("id"))
	if !valid || !movie.IsVisible() {
		c.Status(http.StatusNotFound)
		return
	}
	input, cleanup, err := a.proxyMediaInput(ctx, movie, id, source, c.Param("source"))
	if err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": err.Error()})
		return
	}
	defer cleanup()
	cmd := exec.CommandContext(ctx, program, "-nostdin", "-v", "error", "-protocol_whitelist", "http,https,tcp,tls,crypto,httpproxy", "-i", input,
		"-map", fmt.Sprintf("0:%d", index), "-f", mux, "pipe:1")
	output := &limitedBuffer{max: subtitle.MaxFileSize}
	cmd.Stdout, cmd.Stderr = output, io.Discard
	if err := cmd.Run(); err != nil {
		c.JSON(502, gin.H{"error": "内封字幕提取失败，请检查源地址、字幕格式或超时配置"})
		return
	}
	a.subtitleBytes.Set(key, output.data, 10*time.Minute)
	c.Header("X-Content-Type-Options", "nosniff")
	c.Data(200, subtitle.MIME(format), output.data)
}

// startAudioPlayback starts an FFmpeg audio-selection session for one authorized media source.
// c provides the item route, optional MediaSourceId query or JSON body, audio track, and seek position in ticks.
// It writes session metadata once output is ready, or an HTTP error for invalid selection or processing failure.
func (a *App) startAudioPlayback(c *gin.Context) {
	program, err := a.ffmpegExecutable()
	if err != nil {
		c.JSON(409, gin.H{"error": err.Error()})
		return
	}
	var request struct {
		MediaSourceId    string
		AudioStreamIndex int
		StartTimeTicks   int64
		PreviousSession  string
		PlaySessionId    string
	}
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 8192)
	if c.ShouldBindJSON(&request) != nil || request.StartTimeTicks < 0 {
		c.Status(400)
		return
	}
	selected := c.Query("MediaSourceId")
	if selected != "" && request.MediaSourceId != "" && selected != request.MediaSourceId {
		c.JSON(http.StatusBadRequest, gin.H{"error": "MediaSourceId query and body values conflict"})
		return
	}
	if selected == "" {
		selected = request.MediaSourceId
	}
	movie, path, id, ok := a.resolveSelectedPlaybackTarget(c.Param("id"), selected)
	if !ok || !movie.IsVisible() {
		c.Status(404)
		return
	}
	raw, err := scanner.ReadSource(path)
	if err != nil || !scanner.ValidHTTP(raw) {
		c.Status(404)
		return
	}
	a.enableDetailTracks(c, movie, path)
	value, _ := c.Get("detailTracks:" + path)
	if snapshot := value.(trackSnapshot); snapshot.duration > 0 {
		movie.RuntimeSeconds = snapshot.duration
	}
	if movie.RuntimeSeconds > 0 && request.StartTimeTicks >= movie.RuntimeSeconds*10000000 {
		c.Status(400)
		return
	}
	tracks := a.resolveDetailTracks(movie, path, value.(trackSnapshot))
	valid := false
	external := false
	audioCodec := ""
	externalPath := ""
	containerIndex := -1
	for _, track := range tracks {
		stream := track.stream
		if stream["Type"] == "Audio" && stream["Index"] == request.AudioStreamIndex && stream["ContainerIndexKnown"] == true {
			valid = true
			external = stream["IsExternal"] == true
			audioCodec, _ = stream["Codec"].(string)
			if track.file != nil {
				externalPath, err = subtitle.ResolveLocal(path, track.file.Path)
			} else {
				containerIndex, _ = stream["ContainerIndex"].(int)
			}
			break
		}
	}
	if !valid {
		c.JSON(400, gin.H{"error": "音轨不存在或媒体源已更换，请刷新播放信息"})
		return
	}
	if external && (err != nil || externalPath == "") {
		c.JSON(404, gin.H{"error": "外挂音频文件不可用"})
		return
	}
	if request.PreviousSession != "" {
		a.stopMediaSession(id, request.PreviousSession)
	}
	if request.PlaySessionId != "" {
		var previous string
		a.mediaMu.Lock()
		for key, session := range a.mediaSessions {
			if session.userID == a.db.UserID() && session.item == id && session.clientSession == request.PlaySessionId {
				previous = key
				break
			}
		}
		a.mediaMu.Unlock()
		if previous != "" {
			a.stopMediaSession(id, previous)
		}
	}
	release, ok := a.acquireMediaProcess()
	if !ok {
		c.JSON(429, gin.H{"error": "播放处理繁忙，请稍后重试"})
		return
	}
	dir, err := os.MkdirTemp("", "emby-go-playback-")
	if err != nil {
		release()
		c.Status(500)
		return
	}
	ctx, cancel := context.WithTimeout(a.rootCtx, 4*time.Hour)
	input, cleanupInput, err := a.proxyMediaInput(ctx, movie, id, raw, selected)
	if err != nil {
		cancel()
		os.RemoveAll(dir)
		release()
		c.JSON(http.StatusBadGateway, gin.H{"error": err.Error()})
		return
	}
	sessionID := randomSessionID()
	session := &audioSession{userID: a.db.UserID(), libraryID: movie.LibraryID, movieID: movie.ID, item: id, dir: dir, cancel: cancel, done: make(chan struct{})}
	session.clientSession = request.PlaySessionId
	session.mediaSourceID = selected
	session.touched.Store(time.Now().UnixNano())
	seekTime := strconv.FormatFloat(float64(request.StartTimeTicks)/1e7, 'f', 3, 64)
	args := []string{"-nostdin", "-v", "error", "-y", "-ss", seekTime,
		"-readrate", "1", "-protocol_whitelist", "http,https,tcp,tls,crypto,httpproxy", "-i", input}
	audioMap := fmt.Sprintf("0:%d", containerIndex)
	if externalPath != "" {
		format := map[string]string{".mka": "matroska", ".flac": "flac", ".aac": "aac", ".ac3": "ac3", ".eac3": "eac3", ".dts": "dts", ".m4a": "mov", ".mp3": "mp3", ".ogg": "ogg", ".opus": "ogg", ".wav": "wav"}[strings.ToLower(filepath.Ext(externalPath))]
		args = append(args, "-ss", seekTime, "-protocol_whitelist", "file,crypto", "-f", format, "-i", externalPath)
		audioMap = "1:a:0"
	}
	args = append(args, "-map", "0:v:0", "-map", audioMap, "-c:v", "copy")
	if !external && strings.EqualFold(audioCodec, "aac") {
		args = append(args, "-c:a", "copy")
	} else {
		args = append(args, "-c:a", "aac", "-ac", "2", "-b:a", "192k")
	}
	args = append(args,
		"-f", "hls", "-hls_time", "4", "-hls_list_size", "0", "-hls_playlist_type", "event", "-hls_segment_type", "fmp4",
		"-hls_fmp4_init_filename", "init.mp4",
		"-hls_segment_filename", filepath.Join(dir, "seg%06d.m4s"), filepath.Join(dir, "index.m3u8"))
	cmd := exec.CommandContext(ctx, program, args...)
	cmd.Dir = dir
	cacheLimit := int64(playbackCacheMB(a.configSnapshot())) << 20
	cmd.Stdout, cmd.Stderr = io.Discard, io.Discard
	if err := cmd.Start(); err != nil {
		cancel()
		cleanupInput()
		os.RemoveAll(dir)
		release()
		c.JSON(502, gin.H{"error": "无法启动 FFmpeg"})
		return
	}
	a.mediaMu.Lock()
	if a.mediaSessions == nil {
		a.mediaSessions = map[string]*audioSession{}
	}
	a.mediaSessions[sessionID] = session
	// Register before releasing the process permit; Close waits for both stages.
	a.mediaSessionsWG.Add(1)
	a.mediaMu.Unlock()
	// Retain the output until completion, cancellation, inactivity, or the configured cache budget is reached.
	go func() {
		// Release every process, input, and session resource when this output owner exits.
		defer func() {
			defer a.mediaSessionsWG.Done()
			cancel()
			cleanupInput()
			a.mediaMu.Lock()
			delete(a.mediaSessions, sessionID)
			a.mediaMu.Unlock()
			os.RemoveAll(dir)
			forgetSessionBytes(dir)
			release()
			close(session.done)
		}()
		processDone := make(chan error, 1)
		// Wait for FFmpeg and release its process slot while completed segments remain readable.
		go func() {
			err := cmd.Wait()
			release() // Completed processes do not occupy a slot while segments drain.
			processDone <- err
		}()
		processFinished := false
		ticker := time.NewTicker(5 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				if !processFinished {
					<-processDone
				}
				return
			case err := <-processDone:
				processFinished = true
				if err != nil {
					return
				}
			case <-ticker.C:
				if time.Since(time.Unix(0, session.touched.Load())) > 90*time.Second || sessionBytes(dir) > cacheLimit {
					cancel()
				}
			}
		}
	}()
	// Do not publish a session until a complete playlist and initial segment exist.
	deadline := time.NewTimer(a.configSnapshot().ProbeTimeout())
	defer deadline.Stop()
	poll := time.NewTicker(100 * time.Millisecond)
	defer poll.Stop()
	for {
		select {
		case <-c.Request.Context().Done():
			cancel()
			return
		case <-deadline.C:
			cancel()
			c.JSON(504, gin.H{"error": "音轨处理超时"})
			return
		case <-session.done:
			c.JSON(502, gin.H{"error": "音轨处理失败，可能是源地址或视频编码不支持重封装"})
			return
		case <-poll.C:
			if info, err := os.Stat(filepath.Join(dir, "index.m3u8")); err == nil && info.Size() > 0 {
				if c.GetBool("audioMaster") {
					c.Redirect(http.StatusFound, "/Videos/"+id+"/hls/"+sessionID+"/index.m3u8")
					return
				}
				c.JSON(200, gin.H{"SessionId": sessionID, "Url": "/Videos/" + id + "/hls/" + sessionID + "/index.m3u8", "StartTimeTicks": request.StartTimeTicks, "RunTimeTicks": movie.RuntimeSeconds * 10000000})
				return
			}
		}
	}
}

func (a *App) audioMaster(c *gin.Context) {
	if value, exists, err := streamSelection(c, "SubtitleStreamIndex"); exists && (err != nil || value >= 0) {
		c.JSON(415, gin.H{"error": "此播放地址仅处理音轨；文本字幕请单独加载，图形字幕烧录尚不支持"})
		return
	}
	index, exists, err := streamSelection(c, "AudioStreamIndex")
	if !exists || err != nil {
		c.Status(400)
		return
	}
	start, err := strconv.ParseInt(c.DefaultQuery("StartTimeTicks", "0"), 10, 64)
	if err != nil || start < 0 {
		c.Status(400)
		return
	}
	client := c.Query("PlaySessionId")
	if len(client) > 128 {
		c.Status(400)
		return
	}
	// Reuse the same validation and process owner as the administration player.
	body := fmt.Sprintf(`{"AudioStreamIndex":%d,"StartTimeTicks":%d,"PlaySessionId":%q}`, index, start, client)
	c.Request.Body = io.NopCloser(strings.NewReader(body))
	c.Request.ContentLength = int64(len(body))
	c.Request.Header.Set("Content-Type", "application/json")
	c.Set("audioMaster", true)
	a.startAudioPlayback(c)
}

// sessionDirUsage 增量记录一个会话输出目录中已统计过的文件大小。
// HLS 分片（.m4s / .ts）写完后不再被 FFmpeg 修改，已统计的分片无需每次 ticker 触发都重新 Info()。
type sessionDirUsage struct {
	sizes    map[string]int64
	seenAt   time.Time
	lastRead time.Time
}

// sessionUsageCache 按目录缓存增量字节统计；超过条目数上限时淘汰最久未更新的目录。
var sessionUsageCache = struct {
	mu    sync.Mutex
	items map[string]*sessionDirUsage
}{items: make(map[string]*sessionDirUsage)}

// sessionBytes 返回目录内所有文件的当前字节总量。
// 已统计过的分片直接累加缓存的大小，只对新增或大小可能变化的非分片文件调用 Info()；
// 已被删除的文件会从累计中移除。目录不可读时返回当前已知总量（与原有 os.ReadDir 忽略错误行为一致）。
func sessionBytes(dir string) int64 {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return 0
	}
	key := filepath.Clean(dir)
	now := time.Now()
	sessionUsageCache.mu.Lock()
	defer sessionUsageCache.mu.Unlock()
	usage := sessionUsageCache.items[key]
	if usage == nil {
		usage = &sessionDirUsage{sizes: make(map[string]int64), seenAt: now}
		sessionUsageCache.items[key] = usage
	}
	present := make(map[string]bool, len(entries))
	var total int64
	for _, entry := range entries {
		name := entry.Name()
		present[name] = true
		if size, ok := usage.sizes[name]; ok && isImmutableHLSSegment(name) {
			total += size
			continue
		}
		if info, statErr := entry.Info(); statErr == nil {
			usage.sizes[name] = info.Size()
			total += info.Size()
		} else {
			delete(usage.sizes, name)
		}
	}
	// 清理目录里已不存在的文件记录，避免映射无限增长并反映外部清理后的真实体积。
	for name := range usage.sizes {
		if !present[name] {
			delete(usage.sizes, name)
		}
	}
	usage.lastRead = now
	// 定期清理孤儿目录条目（例如进程启动早期目录被外部删除的情况）。
	if len(sessionUsageCache.items) > 64 {
		for k, item := range sessionUsageCache.items {
			if now.Sub(item.lastRead) > time.Minute {
				delete(sessionUsageCache.items, k)
			}
		}
	}
	return total
}

// isImmutableHLSSegment 判断文件名是否为 FFmpeg 生成后不再改写的 HLS 分片。
func isImmutableHLSSegment(name string) bool {
	ext := strings.ToLower(filepath.Ext(name))
	return ext == ".ts" || ext == ".m4s"
}

// forgetSessionBytes 在会话清理完成后移除目录的增量统计缓存。
func forgetSessionBytes(dir string) {
	sessionUsageCache.mu.Lock()
	delete(sessionUsageCache.items, filepath.Clean(dir))
	sessionUsageCache.mu.Unlock()
}

func (a *App) stopMediaSession(item, id string) {
	a.mediaMu.Lock()
	session := a.mediaSessions[id]
	a.mediaMu.Unlock()
	if session != nil && session.item == item && session.userID == a.db.UserID() {
		session.cancel()
		<-session.done
	}
}

func (a *App) stopAudioPlayback(c *gin.Context) {
	a.mediaMu.Lock()
	session := a.mediaSessions[c.Param("session")]
	a.mediaMu.Unlock()
	if session == nil || session.userID != a.db.UserID() {
		c.Status(404)
		return
	}
	a.stopMediaSession(c.Param("id"), c.Param("session"))
	c.Status(204)
}

func (a *App) touchAudioPlayback(c *gin.Context) {
	a.mediaMu.Lock()
	session := a.mediaSessions[c.Param("session")]
	a.mediaMu.Unlock()
	if session == nil || session.item != c.Param("id") || session.userID != a.db.UserID() {
		c.Status(404)
		return
	}
	session.touched.Store(time.Now().UnixNano())
	c.Status(204)
}

var hlsFile = regexp.MustCompile(`^(index\.m3u8|init\.mp4|seg\d{6,}\.m4s)$`)

// hlsResource serves one output file after revalidating its user, item, and selected source.
// c provides the item, random session capability, and output filename.
// It writes the file or an HTTP error when the owner or source is no longer available.
// 会话归属与存活状态每次校验；用户禁用、权限撤销、媒体库/影片变更通过版本键立即失效，
// 同一版本下最多 5 秒复用一次授权结果，避免每个 4 秒分片都重复查 SQLite。
func (a *App) hlsResource(c *gin.Context) {
	if !hlsFile.MatchString(c.Param("file")) {
		c.Status(404)
		return
	}
	a.mediaMu.Lock()
	session := a.mediaSessions[c.Param("session")]
	a.mediaMu.Unlock()
	if session == nil || session.item != c.Param("id") {
		c.Status(404)
		return
	}
	userID := session.userID
	scopedDB := a.db.ForUser(userID)
	accessVersion := scopedDB.AccessVersion()
	movieVersion := scopedDB.Version("g:version") + ":" + scopedDB.MovieMetadataVersion(session.movieID)

	session.authMu.Lock()
	cached := session.authCache
	if cached.valid && time.Now().Before(cached.expires) && cached.accessVersion == accessVersion && cached.movieVersion == movieVersion {
		session.authMu.Unlock()
		session.touched.Store(time.Now().UnixNano())
		serveAudioHLSSessionFile(c, session)
		return
	}
	session.authMu.Unlock()

	user, err := scopedDB.User(userID)
	if err != nil || user.Disabled {
		c.Status(404)
		return
	}
	scoped := &App{appState: a.appState, db: a.db.ForUser(user.ID)}
	// 必须验证具体影片，删除的影片 ID 不能被通用身份逻辑解释成媒体库 ID。
	movie, _, _, valid := scoped.resolveSelectedPlaybackTarget(session.item, session.mediaSourceID)
	authorized := valid && movie.IsVisible() && movie.ID == session.movieID && movie.LibraryID == session.libraryID

	session.authMu.Lock()
	session.authCache = audioHLSAuthCache{
		accessVersion: accessVersion,
		movieVersion:  movieVersion,
		expires:       time.Now().Add(hlsProxyAuthCacheTTL),
		valid:         authorized,
	}
	session.authMu.Unlock()
	if !authorized {
		c.Status(404)
		return
	}
	session.touched.Store(time.Now().UnixNano())
	serveAudioHLSSessionFile(c, session)
}

// serveAudioHLSSessionFile 向客户端输出已通过权限校验的音频 HLS 会话文件。
// c 提供响应写入上下文，session 提供输出目录路径。
func serveAudioHLSSessionFile(c *gin.Context, session *audioSession) {
	c.Header("X-Content-Type-Options", "nosniff")
	if strings.HasSuffix(c.Param("file"), ".m3u8") {
		c.Header("Content-Type", "application/vnd.apple.mpegurl")
	}
	c.File(filepath.Join(session.dir, c.Param("file")))
}
