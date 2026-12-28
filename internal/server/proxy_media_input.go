package server

import (
	"context"
	"errors"
	"net"
	"net/http"
	"strconv"
	"time"

	"emby-go/internal/probe"
	"emby-go/internal/store"
	"github.com/gin-gonic/gin"
)

// proxyMediaInput 为 FFmpeg 和 ffprobe 创建带来源鉴权的本机短期代理输入。
// ctx 控制输入生命周期，movie 提供媒体库归属，id 为条目编号，raw 是真实 HTTP 源。
// mediaSourceIDs 可选的首个值指定备选来源，省略或空值时使用该条目的默认来源。
// 返回可读取的输入 URL、必须调用的清理函数及错误，所有回源经过库请求头和重定向边界。
func (a *App) proxyMediaInput(ctx context.Context, movie store.Movie, id, raw string, mediaSourceIDs ...string) (string, func(), error) {
	if err := ctx.Err(); err != nil {
		return "", nil, err
	}
	library, err := a.db.Library(movie.LibraryID)
	if err != nil || !library.Enabled {
		return "", nil, errors.New("媒体库不可用")
	}
	if !library.IsDirectory() || !library.ProxyEnabled {
		return raw, func() {}, nil
	}
	mediaSourceID := ""
	if len(mediaSourceIDs) > 0 {
		mediaSourceID = mediaSourceIDs[0]
	}
	capability := randomSessionID()
	if capability == "" {
		return "", nil, errors.New("生成播放输入能力失败")
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", nil, errors.New("创建本机播放输入失败")
	}
	// 单次输入独立管理 HLS 会话，后台探测不会挤占网页播放的会话数量。
	owner := &App{db: a.db, appState: &appState{rootCtx: ctx}}
	router := gin.New()
	inputPath := "/" + capability + "/input"
	// c 提供 FFmpeg 或 ffprobe 的读取请求，每次读取都复验所选来源与当前媒体库状态。
	handler := func(c *gin.Context) {
		current, _, _, valid := owner.resolveSelectedPlaybackTarget(id, mediaSourceID)
		currentLibrary, readErr := owner.db.Library(movie.LibraryID)
		if !valid || !current.IsVisible() || current.LibraryID != movie.LibraryID || readErr != nil || !currentLibrary.Enabled || !currentLibrary.ProxyEnabled {
			c.Status(http.StatusNotFound)
			return
		}
		c.Params = append(c.Params, gin.Param{Key: "id", Value: id})
		settings := playbackProxySettings(currentLibrary, raw)
		settings.movieID = current.ID
		settings.mediaSourceID = mediaSourceID
		owner.proxyRemoteWithHLSSession(c, raw, "", settings)
	}
	router.GET(inputPath, handler)
	router.HEAD(inputPath, handler)
	for _, base := range []string{"/Videos/:id/hls-proxy/:session/:resource", "/videos/:id/hls-proxy/:session/:resource"} {
		router.GET(base, owner.hlsProxyResource)
		router.HEAD(base, owner.hlsProxyResource)
	}
	server := &http.Server{Handler: router, ReadHeaderTimeout: 5 * time.Second, BaseContext: func(net.Listener) context.Context { return ctx }}
	stop := context.AfterFunc(ctx, func() { _ = server.Close() })
	go func() { _ = server.Serve(listener) }()
	cleanup := func() {
		stop()
		_ = server.Close()
		_ = listener.Close()
	}
	return "http://" + listener.Addr().String() + inputPath, cleanup, nil
}

// runMediaProbe 对一个已授权来源调用 ffprobe，必要时使用本机代理注入媒体库请求头。
// ctx 控制取消，ffprobe 是可执行文件路径，raw 是源 URL，target 指定主文件、CD 分段或备选来源。
// 返回完整探测结果及调用错误，临时代理在返回前关闭。
func (a *App) runMediaProbe(ctx context.Context, ffprobe, raw string, target probeTarget) (probe.Result, error) {
	ctx, cancel := context.WithTimeout(ctx, a.configSnapshot().ProbeTimeout())
	defer cancel()
	id := strconv.FormatInt(target.Movie.ID, 10)
	if !target.Primary && target.MediaSourceID == "" {
		id = virtualPartID(target.Movie.ID, target.Index)
	}
	input, cleanup, err := a.proxyMediaInput(ctx, target.Movie, id, raw, target.MediaSourceID)
	if err != nil {
		if contextErr := ctx.Err(); contextErr != nil {
			return probe.Result{}, contextErr
		}
		return probe.Result{}, err
	}
	defer cleanup()
	return probe.Run(ctx, ffprobe, input, a.configSnapshot().ProbeTimeout())
}
