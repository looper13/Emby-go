package server

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"math"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"

	"emby-go/internal/imageutil"
	"emby-go/internal/mediaassets"
	"emby-go/internal/nfo"
	"emby-go/internal/scanner"
	"emby-go/internal/store"
)

// movieImagePath 返回影片某 Emby 图片类型对应的磁盘文件路径。
// Thumb（宽图）在缺 landscape 时回退主海报，保证给客户端的 Thumb 标记始终可取图。
func movieImagePath(m store.Movie, kind string) string {
	switch strings.ToLower(kind) {
	case "primary", "poster":
		return m.PosterPath
	case "thumb":
		if m.LandscapePath != "" {
			return m.LandscapePath
		}
		return m.PosterPath
	case "backdrop", "fanart":
		return m.BackdropPath
	case "landscape":
		return m.LandscapePath
	}
	return ""
}

func (a *App) image(c *gin.Context) {
	if strings.HasPrefix(c.Param("id"), "r18-") {
		a.r18CompatImage(c)
		return
	}
	if strings.HasPrefix(c.Param("id"), "tv-") {
		a.televisionImage(c)
		return
	}
	rawID := c.Param("id")
	kind := c.Param("kind")
	index := 0
	if raw := c.Param("index"); raw != "" {
		var err error
		index, err = strconv.Atoi(raw)
		if err != nil || index < 0 {
			c.Status(http.StatusNotFound)
			return
		}
	}
	if id, err := strconv.ParseInt(rawID, 10, 64); err == nil {
		// 媒体库外部 id：库封面（库根目录自带图优先，否则借库内影片代表图）。
		if libID, ok := parseLibraryExternal(id); ok {
			if poster := a.libraryCoverPathByID(libID); poster != "" {
				a.serveImage(c, poster)
				return
			}
			c.Status(404)
			return
		}
		// 数值 id 优先命中影片；影片不存在/不可见时回退为该媒体库的封面。
		if m, ok := a.cachedMovie(id); ok && m.IsVisible() {
			m = a.resolveMovieArtwork(m, strings.EqualFold(kind, "Backdrop") || strings.EqualFold(kind, "fanart"))
			p := movieImagePath(m, kind)
			if strings.EqualFold(kind, "Backdrop") || strings.EqualFold(kind, "fanart") {
				paths := m.Backdrops()
				p = ""
				if index < len(paths) {
					p = paths[index]
				}
			} else if index != 0 {
				p = ""
			}
			if p != "" {
				a.serveImage(c, p)
				return
			}
			c.Status(404)
			return
		}
		if poster := a.libraryCoverPathByID(id); poster != "" && strings.EqualFold(kind, "Primary") {
			a.serveImage(c, poster)
			return
		}
		c.Status(404)
		return
	}
	// 合集：boxsets 媒体库文件夹用任一合集海报；boxset:<b64> 用该合集海报。
	if p := a.boxsetPoster(rawID); p != "" {
		a.serveImage(c, p)
		return
	}
	// 虚拟实体封面：任何 ImageType 都回代表性海报，保证 Tag/Genre 网格有图。
	if kind, name, ok := entityKind(rawID); ok {
		// 演员优先回本地头像副本；没有头像时保留原占位行为（参演影片海报）。
		if kind == "Person" {
			if path, _ := a.personAvatar(name); path != "" {
				a.serveImage(c, path)
				return
			}
		}
		if poster := a.entityPosterPath(kind, name); poster != "" {
			a.serveImage(c, poster)
			return
		}
	}
	c.Status(404)
}

const (
	// imageMaxAge 图片响应的客户端缓存时长。图片只在刮削/上传后变化，
	// 变化时 ETag（文件 mtime）与 URL 上的 tag 都会变，客户端自然会取新图；
	// 取 5 分钟而非常量级长缓存：管理端海报墙的 URL 不带 tag，
	// 太长会让重刮后的新海报在浏览器里长时间不更新。到期后靠 ETag 走 304，成本极低。
	imageMaxAge = 5 * time.Minute
	// imageMetaTTL 图片元信息（影片图片路径、演员头像路径）的进程内缓存时长。
	imageMetaTTL = time.Minute
	// imageThumbTTL 缩略图字节的进程内缓存时长。
	imageThumbTTL = 30 * time.Minute
	// imageMetaCacheSize 是图片元信息 LRU 的条目上限。
	imageMetaCacheSize = 8192
	// imageThumbCacheSize 是图片字节 LRU 的条目上限。
	imageThumbCacheSize = 512
	// imageThumbMaxEntryBytes 避免单张图片长期占用过多的驻留缓存。
	imageThumbMaxEntryBytes = 2 << 20
	// imageThumbMaxBytes 限制缩略图、刮削预览与 R18 图片共用的总缓存 payload。
	imageThumbMaxBytes = 128 << 20
	// maxThumbConcurrency 限制同时生成缩略图的数量，因为解码、缩放和编码都消耗 CPU。
	maxThumbConcurrency = 4
	// maxThumbEdge 是缩略图目标边长上限，超过后直接发送原图。
	maxThumbEdge = 4000
)

// firstCollectionPoster 返回第一个有海报的合集封面（没有则空串）。
func (a *App) firstCollectionPoster(names []string) string {
	for _, name := range names {
		if poster, _ := a.db.CollectionPoster(name); poster != "" {
			if path := a.artReference(poster, false); path != "" {
				return path
			}
		}
	}
	return ""
}

// cachedMovie 取影片（进程内短缓存）。
// 图片接口每张图都要拿一次图片路径，直接查库会让整页海报串行排队
// （SQLite 写只有一条连接，读虽已放开并发，但每张图一次查询依然是纯浪费）。
func (a *App) cachedMovie(id int64) (store.Movie, bool) {
	key := "m:" + a.db.MovieMetadataVersion(id) + ":" + strconv.FormatInt(id, 10)
	if raw, ok := a.imgMeta.Get(key); ok {
		var m store.Movie
		if json.Unmarshal(raw, &m) == nil {
			return m, true
		}
	}
	m, err := a.db.Movie(id)
	if err != nil {
		return store.Movie{}, false
	}
	if raw, err := json.Marshal(m); err == nil {
		a.imgMeta.Set(key, raw, imageMetaTTL)
	}
	return m, true
}

// serveImage 统一的图片响应：带 ETag/Cache-Control，按需缩放，未请求缩放则原图直出。
// 命中 If-None-Match 时直接 304——连文件都不打开。
func (a *App) serveImage(c *gin.Context, path string) {
	version := a.diskVersion(path)
	tag := a.posterTagForVersion(path, version)
	c.Header("ETag", `"`+tag+`"`)
	setPrivateImageCache(c)
	if ifNoneMatchHit(c.GetHeader("If-None-Match"), tag) {
		c.Status(http.StatusNotModified)
		return
	}
	if data, ok := a.thumbnailVersion(c, path, tag, version); ok {
		if c.Request.Method == http.MethodHead {
			c.Header("Content-Type", "image/webp")
			c.Header("Content-Length", strconv.Itoa(len(data)))
			c.Status(http.StatusOK)
			return
		}
		c.Data(http.StatusOK, "image/webp", data)
		return
	}
	c.File(path)
}

// posterTagForVersion 在已知磁盘失效版本 version 的前提下返回文件的 ETag 标签。
// 复用 posterTag 的缓存逻辑与 5 分钟（不存在时 30 秒）TTL，避免重复查询 diskVersion。
func (a *App) posterTagForVersion(path string, version uint64) string {
	now := time.Now()
	a.tagMu.Lock()
	if a.tags == nil {
		a.tags = make(map[string]tagEntry)
	}
	if e, ok := a.tags[path]; ok {
		ttl := 5 * time.Minute
		if e.neg {
			ttl = 30 * time.Second
		}
		if e.version == version && now.Sub(e.ts) < ttl {
			a.tagMu.Unlock()
			return e.tag
		}
	}
	a.tagMu.Unlock()
	info, err := os.Stat(path)
	if err != nil {
		a.tagMu.Lock()
		if a.diskVersionLocked(cachePathKey(path)) == version {
			a.tags[path] = tagEntry{tag: "0", ts: now, neg: true, version: version}
			a.pruneTagsLocked(now)
		}
		a.tagMu.Unlock()
		return "0"
	}
	stamp := strconv.FormatInt(info.ModTime().UnixNano(), 36) + ":" + strconv.FormatUint(version, 36)
	digest := sha256.Sum256([]byte(stamp))
	tag := hex.EncodeToString(digest[:16])
	a.tagMu.Lock()
	if a.diskVersionLocked(cachePathKey(path)) == version {
		a.tags[path] = tagEntry{tag: tag, ts: now, version: version}
		a.pruneTagsLocked(now)
	}
	a.tagMu.Unlock()
	return tag
}

// thumbnail 返回按请求参数生成的缩略图；未请求缩放或生成失败时返回 false（调用方发原图）。
// 命中顺序是内存缓存、磁盘缓存、合并后的缩放生成。
func (a *App) thumbnail(c *gin.Context, path, tag string) ([]byte, bool) {
	return a.thumbnailVersion(c, path, tag, a.diskVersion(path))
}

// thumbnailVersion 在已知 tag 与磁盘失效版本 version 时生成或读取缩略图。
// 磁盘缓存写入放在 thumbSem 释放之后执行，避免磁盘 I/O 长时间占用 CPU 编码并发名额。
func (a *App) thumbnailVersion(c *gin.Context, path, tag string, version uint64) ([]byte, bool) {
	width, height, quality := imageResizeParams(c)
	if width <= 0 && height <= 0 {
		return nil, false
	}
	key := "t:" + path + ":v" + strconv.FormatUint(version, 10) + ":" + tag + ":" + strconv.Itoa(width) + "x" + strconv.Itoa(height) + ":q" + strconv.Itoa(quality)
	if data, ok := a.loadCachedThumbnail(key); ok {
		return data, true
	}
	result, err := a.imageFlights.do(c.Request.Context(), key, func(ctx context.Context) (imageFlightResult, error) {
		// 限流和二次缓存检查都放在 leader 内，避免同一键的并发请求重复占用 CPU。
		select {
		case a.thumbSem <- struct{}{}:
		case <-ctx.Done():
			return imageFlightResult{}, ctx.Err()
		}
		if data, ok := a.loadCachedThumbnail(key); ok {
			<-a.thumbSem
			return imageFlightResult{data: data}, nil
		}
		data, encodeErr := imageutil.Thumbnail(path, width, height, quality)
		<-a.thumbSem
		if encodeErr != nil || len(data) == 0 {
			return imageFlightResult{}, encodeErr
		}
		// 磁盘与内存缓存写入移到信号量之外，减少慢盘写入对其它缩略图编码的阻塞。
		a.storeCachedThumbnail(key, data)
		return imageFlightResult{data: data}, nil
	})
	if err != nil || len(result.data) == 0 {
		// 生成失败（格式不支持、文件坏）不算错误：回退原图，用户仍能看到图。
		if err != nil && !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
			slog.Debug("生成缩略图失败，回退原图", "path", path, "error", err)
		}
		return nil, false
	}
	return result.data, true
}

// imageResizeParams 解析 Emby 客户端的缩放参数。
// 只认尺寸类参数：只给 quality 时无法判断目标尺寸，按原图处理。
// quality 非法（<=0 或 >100）时规范化为默认画质 82，与未传 quality 共用同一缓存键。
func imageResizeParams(c *gin.Context) (width, height, quality int) {
	width = queryInt(c, "maxWidth", "width")
	height = queryInt(c, "maxHeight", "height")
	quality = queryInt(c, "quality")
	if width > maxThumbEdge {
		width = maxThumbEdge
	}
	if height > maxThumbEdge {
		height = maxThumbEdge
	}
	if width < 0 {
		width = 0
	}
	if height < 0 {
		height = 0
	}
	if quality < 1 || quality > 100 {
		quality = 82 // 与 imageutil 的 defaultQuality 保持一致，避免 q0 与 q82 产生两份缓存
	}
	return width, height, quality
}

// queryInt 取第一个能解析为正整数的查询参数，都没有则返回 0。
func queryInt(c *gin.Context, keys ...string) int {
	for _, key := range keys {
		value := strings.TrimSpace(c.Query(key))
		if value == "" {
			continue
		}
		if number, err := strconv.Atoi(value); err == nil {
			return number
		}
	}
	return 0
}

// ifNoneMatchHit 判断 If-None-Match 是否命中当前 tag（支持多值、弱校验与 *）。
func ifNoneMatchHit(header, tag string) bool {
	for _, part := range strings.Split(header, ",") {
		part = strings.TrimSpace(part)
		part = strings.TrimPrefix(part, "W/")
		part = strings.Trim(part, `"`)
		if part == "*" || (part != "" && part == tag) {
			return true
		}
	}
	return false
}

// boxsetPoster 解析合集相关 id（boxsets 媒体库 / boxset:<b64>）并返回代表海报路径。
func (a *App) boxsetPoster(rawID string) string {
	if rawID == boxsetViewID {
		// 合集文件夹的封面要逐个合集试到第一个有海报的，缓存住避免每张图都扫一遍合集。
		key := "boxcover:" + a.cacheScope(0)
		if raw, ok := a.imgMeta.Get(key); ok {
			return string(raw)
		}
		poster := a.firstCollectionPoster(a.cachedCollections())
		a.imgMeta.Set(key, []byte(poster), 5*time.Minute)
		return a.artReference(poster, false)
	}
	var names []string
	if name, ok := parseBoxsetID(rawID); ok {
		names = append(names, name)
	}
	for _, name := range names {
		if poster, _ := a.db.CollectionPoster(name); poster != "" {
			return a.artReference(poster, false)
		}
	}
	return ""
}

func (a *App) imageInfo(c *gin.Context) {
	if strings.HasPrefix(c.Param("id"), "r18-") {
		a.r18CompatImageInfo(c)
		return
	}
	if strings.HasPrefix(c.Param("id"), "tv-") {
		eps, err := a.db.TVFolderEpisodes(c.Param("id"))
		if err != nil {
			c.Status(404)
			return
		}
		m, count, _ := televisionFolderMovie(c.Param("id"), eps)
		if count == 0 {
			c.Status(404)
			return
		}
		c.JSON(200, a.movieImageInfo(m))
		return
	}
	rawID := c.Param("id")
	if id, err := strconv.ParseInt(rawID, 10, 64); err == nil {
		if libID, ok := parseLibraryExternal(id); ok {
			if poster := a.libraryCoverPathByID(libID); poster != "" {
				c.JSON(http.StatusOK, []gin.H{{"ImageType": "Primary", "Path": poster, "Filename": filepath.Base(poster)}})
				return
			}
			c.JSON(http.StatusNotFound, gin.H{"error": "not found"})
			return
		}
		movie, err := a.db.Movie(id)
		if err == nil && movie.IsVisible() {
			c.JSON(http.StatusOK, a.movieImageInfo(movie))
			return
		}
		// 媒体库（旧内部 id 兼容）：给出库封面，避免列表页拿空数组。
		if poster := a.libraryCoverPathByID(id); poster != "" {
			c.JSON(http.StatusOK, []gin.H{{"ImageType": "Primary", "Path": poster, "Filename": filepath.Base(poster)}})
			return
		}
		c.JSON(http.StatusNotFound, gin.H{"error": "not found"})
		return
	}
	// 合集：仅 Primary（代表海报）。
	if p := a.boxsetPoster(rawID); p != "" {
		c.JSON(http.StatusOK, []gin.H{{"ImageType": "Primary", "Path": p, "Filename": filepath.Base(p), "ImageTag": a.posterTag(p)}})
		return
	}
	// 虚拟实体：仅 Primary（演员优先用本地头像副本，否则回代表性海报）。
	images := []gin.H{}
	if kind, name, ok := entityKind(rawID); ok {
		path, tag := "", ""
		if kind == "Person" {
			path, tag = a.personAvatar(name)
		}
		if path == "" {
			if poster := a.entityPosterPath(kind, name); poster != "" {
				path, tag = poster, a.posterTag(poster)
			}
		}
		if path != "" {
			images = append(images, gin.H{"ImageType": "Primary", "Path": path, "Filename": filepath.Base(path), "ImageTag": tag})
		}
	}
	c.JSON(http.StatusOK, images)
}

// movieImageInfo 组装与真实 Emby 一致的图片清单：
// poster→Primary、thumb/landscape→Thumb，所有背景图按扫描顺序编号为 Backdrop。
func (a *App) movieImageInfo(m store.Movie) []gin.H {
	m = a.movieArtwork(m)
	images := make([]gin.H, 0, 3)
	for _, item := range []struct {
		imageType string
		path      string
	}{
		{"Primary", m.PosterPath},
		{"Thumb", m.LandscapePath},
	} {
		if item.path == "" {
			continue
		}
		// 兼容 3.5.2 的 ImageInfo 契约：带 ImageTag（真机 4.9 列表无此键，多给无害）。
		info := gin.H{"ImageType": item.imageType, "Path": item.path, "Filename": filepath.Base(item.path), "ImageTag": a.posterTag(item.path)}
		images = append(images, info)
	}
	for index, path := range m.Backdrops() {
		images = append(images, gin.H{"ImageType": "Backdrop", "ImageIndex": index, "Path": path,
			"Filename": filepath.Base(path), "ImageTag": a.posterTag(path)})
	}
	return images
}

// currentMovieSource 从当前 STRM 内容刷新响应中的来源协议、容器和可播放状态。
// movie 提供影片元数据，sourcePath 指定本次检查的主文件或备选来源路径。
// 返回补充来源字段的影片副本及 HTTP(S) 地址有效标记，读取失败时清空来源字段并返回 false。
// 多版本 STRM 内容同时参与扫描依赖，此处读取用于保持请求响应与当前文件一致。
func currentMovieSource(movie store.Movie, sourcePath string) (store.Movie, bool) {
	movie.SourceProtocol, movie.SourceContainer = "", ""
	raw, err := scanner.ReadSource(sourcePath)
	if err != nil {
		return movie, false
	}
	if parsed, err := url.Parse(raw); err == nil {
		movie.SourceProtocol = strings.ToLower(parsed.Scheme)
		movie.SourceContainer = strings.TrimPrefix(strings.ToLower(path.Ext(parsed.Path)), ".")
	}
	return movie, scanner.ValidHTTP(raw)
}

// playback returns authorized playback sources and applies the requested source and track selection.
// c provides the item route, optional MediaSourceId query or JSON body, and the authenticated user.
// It writes a source list with the selected source first, or an HTTP error for invalid selections.
func (a *App) playback(c *gin.Context) {
	if strings.HasPrefix(c.Param("id"), "r18-") {
		a.r18CompatPlayback(c)
		return
	}
	movie, sourcePath, id, ok := a.resolvePlaybackTarget(c.Param("id"))
	if !ok || !movie.IsVisible() {
		c.JSON(http.StatusNotFound, gin.H{"error": "not found"})
		return
	}
	var selection struct {
		MediaSourceId       string
		AudioStreamIndex    *int
		SubtitleStreamIndex *int
	}
	if c.Request.Method == http.MethodPost && c.Request.ContentLength != 0 && c.Request.Body != nil {
		c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 256<<10)
		if err := json.NewDecoder(c.Request.Body).Decode(&selection); err != nil && err != io.EOF {
			c.JSON(400, gin.H{"error": "无效的播放请求"})
			return
		}
	}
	querySourceID := c.Query("MediaSourceId")
	if querySourceID != "" && selection.MediaSourceId != "" && querySourceID != selection.MediaSourceId {
		c.JSON(http.StatusBadRequest, gin.H{"error": "MediaSourceId query and body values conflict"})
		return
	}
	selectedSourceID := querySourceID
	if selectedSourceID == "" {
		selectedSourceID = selection.MediaSourceId
	}
	versions := []store.Movie{movie}
	if movie.Television != nil {
		if siblings, err := a.db.TVEpisodeVersions(movie.ID); err == nil {
			versions = siblings
		}
	}
	mediaSourceID := "mediasource_" + id
	_, _, virtualPart := parseVirtualPartID(id)
	selectedDisplayName := ""
	if selectedSourceID != "" {
		found := false
		if virtualPart {
			found = selectedSourceID == mediaSourceID
		} else if movie.Television == nil {
			sourcePath, mediaSourceID, selectedDisplayName, found = resolveMovieMediaSource(movie, selectedSourceID)
		} else if selectedSourceID == mediaSourceID {
			found = true
		} else {
			for _, version := range versions {
				versionID := strconv.FormatInt(version.ID, 10)
				if selectedSourceID == "mediasource_"+versionID {
					movie, sourcePath, id = version, version.SourcePath, versionID
					mediaSourceID = selectedSourceID
					found = true
					break
				}
			}
		}
		if !found {
			c.JSON(http.StatusNotFound, gin.H{"error": "media source not found"})
			return
		}
	}
	raw, err := scanner.ReadSource(sourcePath)
	if err != nil || !scanner.ValidHTTP(raw) {
		c.JSON(http.StatusNotFound, gin.H{"error": "invalid or unavailable media source"})
		return
	}
	trackMovie := movie
	if mediaSourceID != "mediasource_"+id {
		// Match subtitle delivery, whose alternate source resolution excludes primary NFO metadata.
		trackMovie.NFOPath, trackMovie.RuntimeSeconds = "", 0
	}
	a.enableDetailTracks(c, trackMovie, sourcePath)
	source := a.mediaSourceWithIdentity(movie, id, mediaSourceID, sourcePath, raw, c)
	if selectedDisplayName != "" {
		source["Name"] = selectedDisplayName
	}
	// Native players cannot use the browser session cookie. This is the same
	// authorized HTTP source exposed by /stream, without our account token.
	externalRaw := raw
	if library, err := a.db.Library(movie.LibraryID); err == nil {
		externalRaw, err = playbackExternalSourceURL(c, id, mediaSourceID, raw, library)
		if err != nil {
			c.JSON(http.StatusBadGateway, gin.H{"error": err.Error()})
			return
		}
	}
	source["ExternalStreamUrl"] = externalRaw
	if len(versions) > 1 {
		source["Name"] = filepath.Base(sourcePath)
	}
	defaultAudio := source["DefaultAudioStreamIndex"]
	explicitAudio := false
	for key, selected := range map[string]*int{"AudioStreamIndex": selection.AudioStreamIndex, "SubtitleStreamIndex": selection.SubtitleStreamIndex} {
		if value, exists, err := streamSelection(c, key); exists {
			if err != nil {
				c.Status(400)
				return
			}
			selected = &value
		}
		if selected == nil {
			continue
		}
		if key == "AudioStreamIndex" {
			explicitAudio = true
		}
		kind := "Audio"
		if key == "SubtitleStreamIndex" {
			kind = "Subtitle"
		}
		valid := kind == "Subtitle" && *selected == -1
		for _, stream := range source["MediaStreams"].([]gin.H) {
			if stream["Type"] == kind && stream["Index"] == *selected {
				valid = true
			}
		}
		if !valid {
			c.JSON(400, gin.H{"error": "所选轨道不存在，请刷新播放信息"})
			return
		}
		source["Default"+key] = *selected
	}
	playSessionID := randomSessionID()
	progressID := movie.ID
	if len(versions) > 1 {
		progressID = versions[0].ID
	}
	if data, err := a.db.Data(progressID); err == nil && !data.Played {
		source["ResumePositionTicks"] = data.PositionTicks
	}
	if a.configSnapshot().FFmpegEnabled && explicitAudio && source["DefaultAudioStreamIndex"] != defaultAudio {
		for _, stream := range source["MediaStreams"].([]gin.H) {
			if stream["Type"] == "Audio" && stream["Index"] == source["DefaultAudioStreamIndex"] && stream["ContainerIndexKnown"] == true {
				source["SupportsTranscoding"] = true
				source["TranscodingUrl"] = "/Videos/" + id + "/master.m3u8?MediaSourceId=" + url.QueryEscape(mediaSourceID) + "&AudioStreamIndex=" + strconv.Itoa(stream["Index"].(int)) + "&PlaySessionId=" + playSessionID
				source["TranscodingContainer"], source["TranscodingSubProtocol"] = "mp4", "hls"
				if stream["IsExternal"] == true {
					source["SupportsDirectPlay"], source["SupportsDirectStream"] = false, false
				}
			}
		}
	}
	sources := []gin.H{source}
	for _, version := range versions {
		if virtualPart || "mediasource_"+strconv.FormatInt(version.ID, 10) == mediaSourceID {
			continue
		}
		otherRaw, err := scanner.ReadSource(version.SourcePath)
		if err != nil || !scanner.ValidHTTP(otherRaw) {
			continue
		}
		other := a.mediaSourceWithURL(version, strconv.FormatInt(version.ID, 10), version.SourcePath, otherRaw, c)
		other["Name"] = filepath.Base(version.SourcePath)
		if library, err := a.db.Library(version.LibraryID); err == nil {
			if external, err := playbackExternalURL(c, strconv.FormatInt(version.ID, 10), otherRaw, library); err == nil {
				other["ExternalStreamUrl"] = external
			}
		}
		sources = append(sources, other)
	}
	if !virtualPart && movie.Television == nil {
		for _, version := range movie.AlternateVersions {
			versionID := alternateMediaSourceID(version.Path)
			if versionID == mediaSourceID {
				continue
			}
			otherRaw, err := scanner.ReadSource(version.Path)
			if err != nil || !scanner.ValidHTTP(otherRaw) {
				continue
			}
			other := a.mediaSourceWithIdentity(movie, strconv.FormatInt(movie.ID, 10), versionID, version.Path, otherRaw, c)
			if version.Name != "" {
				other["Name"] = version.Name
			}
			if library, err := a.db.Library(movie.LibraryID); err == nil {
				if external, err := playbackExternalSourceURL(c, strconv.FormatInt(movie.ID, 10), versionID, otherRaw, library); err == nil {
					other["ExternalStreamUrl"] = external
				}
			}
			sources = append(sources, other)
		}
	}
	c.JSON(http.StatusOK, gin.H{
		"MediaSources":  sources,
		"PlaySessionId": playSessionID,
	})
}

func (a *App) resolvePlaybackTarget(rawID string) (store.Movie, string, string, bool) {
	if movieID, part, ok := parseVirtualPartID(rawID); ok {
		movie, err := a.db.Movie(movieID)
		if err != nil || !a.db.CanAccessLibrary(movie.LibraryID) || part-2 >= len(movie.AdditionalParts) {
			return store.Movie{}, "", "", false
		}
		return movie, movie.AdditionalParts[part-2], rawID, true
	}
	movieID, err := strconv.ParseInt(rawID, 10, 64)
	if err != nil {
		return store.Movie{}, "", "", false
	}
	movie, err := a.db.Movie(movieID)
	if err != nil || !a.db.CanAccessLibrary(movie.LibraryID) {
		return store.Movie{}, "", "", false
	}
	return movie, movie.SourcePath, rawID, true
}

// resolveStreamSource resolves the authorized source selected by the request query.
// c supplies the item route and optional MediaSourceId. The returned movie owns the STRM path.
// It returns false for unknown, cross-item, or inaccessible sources.
func (a *App) resolveStreamSource(c *gin.Context) (store.Movie, string, bool) {
	movie, sourcePath, _, ok := a.resolveSelectedPlaybackTarget(c.Param("id"), c.Query("MediaSourceId"))
	return movie, sourcePath, ok
}

// resolveSelectedPlaybackTarget resolves an item and a source without crossing its authorization boundary.
// rawID identifies the requested movie or virtual CD part, and selected is an optional MediaSourceId.
// It returns the owning movie, selected STRM path, resolved item ID, and whether the source is authorized.
func (a *App) resolveSelectedPlaybackTarget(rawID, selected string) (store.Movie, string, string, bool) {
	movie, sourcePath, id, ok := a.resolvePlaybackTarget(rawID)
	if !ok {
		return store.Movie{}, "", "", false
	}
	if selected == "" || selected == "mediasource_"+id {
		return movie, sourcePath, id, true
	}
	if _, _, part := parseVirtualPartID(rawID); part {
		return store.Movie{}, "", "", false
	}
	if movie.Television != nil {
		versions, err := a.db.TVEpisodeVersions(movie.ID)
		if err == nil {
			for _, version := range versions {
				if selected == "mediasource_"+strconv.FormatInt(version.ID, 10) {
					return version, version.SourcePath, strconv.FormatInt(version.ID, 10), true
				}
			}
		}
	} else if selectedPath, _, _, found := resolveMovieMediaSource(movie, selected); found {
		// The source has its own probe cache and must not inherit the primary NFO's track indexes.
		movie.NFOPath, movie.RuntimeSeconds = "", 0
		return movie, selectedPath, id, true
	}
	return store.Movie{}, "", "", false
}

// mediaSource 构造 Emby 契约下的 MediaSource。
// Path 是 .strm 在服务器上的文件路径，DirectStreamUrl 是指向本服务流端点、
// 由该端点 302 直拉真实地址的相对路径——两者含义不同，客户端各取所需。
func (a *App) mediaSource(m store.Movie, c *gin.Context) gin.H {
	return a.mediaSourceFor(m, strconv.FormatInt(m.ID, 10), m.SourcePath, c)
}

// itemMediaSources returns all playable sources for one Emby item while preserving its primary item identity.
// m is the visible movie and c supplies request authentication and host details.
// It returns the main source plus TV episode rows or valid same-directory movie alternates.
func (a *App) itemMediaSources(m store.Movie, c *gin.Context) []gin.H {
	if m.Television != nil {
		if versions, err := a.db.TVEpisodeVersions(m.ID); err == nil && len(versions) > 1 {
			sources := make([]gin.H, 0, len(versions))
			for _, version := range versions {
				source := a.mediaSource(version, c)
				source["Name"] = filepath.Base(version.SourcePath)
				sources = append(sources, source)
			}
			return sources
		}
		return []gin.H{a.mediaSource(m, c)}
	}
	itemID := strconv.FormatInt(m.ID, 10)
	sources := []gin.H{a.mediaSource(m, c)}
	for _, version := range m.AlternateVersions {
		raw, err := scanner.ReadSource(version.Path)
		if err != nil || !scanner.ValidHTTP(raw) {
			continue
		}
		sourceID := alternateMediaSourceID(version.Path)
		source := a.mediaSourceWithIdentity(m, itemID, sourceID, version.Path, raw, c)
		if version.Name != "" {
			source["Name"] = version.Name
		}
		sources = append(sources, source)
	}
	return sources
}

// alternateMediaSourceID returns a stable Emby source identifier derived from a STRM path.
// sourcePath is the absolute alternate file path; the function returns its namespaced digest.
func alternateMediaSourceID(sourcePath string) string {
	digest := sha256.Sum256([]byte(filepath.Clean(sourcePath)))
	return "mediasource_alt_" + hex.EncodeToString(digest[:8])
}

// resolveMovieMediaSource resolves a requested source to the main movie or one of its stored alternate paths.
// m is the authorized primary movie and requested is the Emby MediaSourceId.
// It returns the STRM path, stable source ID, display name, and whether the source belongs to m.
func resolveMovieMediaSource(m store.Movie, requested string) (sourcePath, sourceID, displayName string, ok bool) {
	itemID := strconv.FormatInt(m.ID, 10)
	mainID := "mediasource_" + itemID
	if requested == "" || requested == mainID {
		return m.SourcePath, mainID, "", true
	}
	for _, version := range m.AlternateVersions {
		alternateID := alternateMediaSourceID(version.Path)
		if alternateID == requested {
			return version.Path, alternateID, version.Name, true
		}
	}
	return "", "", "", false
}

// mediaSourceFor reads one STRM and builds its primary or virtual-part source DTO.
// m provides movie metadata, id identifies the Emby item, sourcePath is the STRM, and c is the request context.
// It returns the source DTO, with generic media information when the STRM cannot be read.
func (a *App) mediaSourceFor(m store.Movie, id, sourcePath string, c *gin.Context) gin.H {
	raw, _ := scanner.ReadSource(sourcePath)
	return a.mediaSourceWithURL(m, id, sourcePath, raw, c)
}

// mediaSourceWithURL builds a primary or virtual-part source from an already read STRM target.
// m provides metadata, id identifies the item, sourcePath identifies the STRM, raw is its URL, and c provides request context.
// It returns the source DTO without another STRM read.
func (a *App) mediaSourceWithURL(m store.Movie, id, sourcePath, raw string, c *gin.Context) gin.H {
	return a.mediaSourceWithIdentity(m, id, "mediasource_"+id, sourcePath, raw, c)
}

// mediaSourceWithIdentity builds one source DTO with separate item and source identities.
// m supplies metadata, itemID identifies the Emby item route, mediaSourceID identifies the selected STRM, sourcePath is that file, raw is its HTTP target, and c supplies request context.
// It returns an Emby MediaSource DTO with track information and the authorized local redirect URL.
func (a *App) mediaSourceWithIdentity(m store.Movie, itemID, mediaSourceID, sourcePath, raw string, c *gin.Context) gin.H {
	if mediaSourceID != "mediasource_"+itemID {
		// Alternate files have independent technical metadata. Their primary NFO
		// still describes the logical movie and cannot supply alternate track indexes.
		m.NFOPath, m.RuntimeSeconds = "", 0
	}
	parsed, _ := url.Parse(raw)
	container, name := "", m.Title
	if parsed != nil {
		container = strings.TrimPrefix(strings.ToLower(path.Ext(parsed.Path)), ".")
		if base := path.Base(parsed.Path); base != "" && base != "." && base != "/" {
			name = strings.TrimSuffix(base, path.Ext(base))
		}
	}
	stream := streamURL(itemID)
	// 主文件取 NFO 的 streamdetails，分段取它自己的 mediainfo.json；
	// 两者都没有时才给通用视频轨。
	streams, size := a.streamsFor(m, sourcePath)
	// Path 给的是 .strm 在服务器文件系统里的路径，与真实 Emby 一致
	// （真实 Emby 的 MediaSource.Path 也是服务器绝对路径）。
	// 可播放地址在 DirectStreamUrl：客户端若直接拿 Path 当 URL 用会取不到内容，
	// 但 iPlay 只在 Path 以 http 开头时才用它播放（isUseStrmFirst），
	// 真实 Emby 本身也返回本地路径，故这是符合契约的行为。
	// sourcePath 缺失时回退到流地址，避免给出空值。
	mediaPath := sourcePath
	if strings.TrimSpace(mediaPath) == "" {
		mediaPath = stream
	}
	source := gin.H{
		"Id":                         mediaSourceID,
		"Name":                       name,
		"Path":                       mediaPath,
		"DirectStreamUrl":            stream + "?MediaSourceId=" + mediaSourceID + "&Static=true",
		"Protocol":                   "Http",
		"Container":                  container,
		"IsRemote":                   true,
		"HasMixedProtocols":          false,
		"Type":                       "Default",
		"RunTimeTicks":               m.RuntimeSeconds * 10000000,
		"SupportsTranscoding":        false,
		"SupportsDirectStream":       true,
		"SupportsDirectPlay":         true,
		"SupportsProbing":            false,
		"RequiresOpening":            false,
		"RequiresClosing":            false,
		"RequiresLooping":            false,
		"IsInfiniteStream":           false,
		"ItemId":                     itemID,
		"AddApiKeyToDirectStreamUrl": false,
		"MediaStreams":               streams,
		"DefaultAudioStreamIndex":    -1,
		"DefaultSubtitleStreamIndex": -1,
		// 真实 Emby 恒返回的固定形状字段：本服务无附加容器格式、无需附加请求头。
		// Chapters 恒给空数组：openemby_tv 等客户端按可选字段读它做跳过片头，
		// 数组存在但为空比缺字段更省事（部分客户端的 Gson 反序列化对 null 敏感）。
		"Chapters":              []gin.H{},
		"Formats":               []string{},
		"RequiredHttpHeaders":   gin.H{},
		"ReadAtNativeFramerate": false,
	}
	// MediaSourceInfo.Bitrate 是容器总码率：由各轨码率相加得到（NFO 不单存总码率）。
	if total := streamsBitrate(streams); total > 0 {
		source["Bitrate"] = total
	}
	// Size 来自探测写入 NFO 的 <fileinfo><size>；未探测过的条目无从得知，故缺省。
	if size > 0 {
		source["Size"] = size
	}
	for _, item := range streams {
		if item["Type"] == "Audio" {
			if index, ok := item["Index"].(int); ok {
				if source["DefaultAudioStreamIndex"] == -1 || item["IsDefault"] == true {
					source["DefaultAudioStreamIndex"] = index
				}
				if item["IsDefault"] == true {
					break
				}
			}
		}
	}
	if library, err := a.db.Library(m.LibraryID); err == nil && library.ProxyEnabled {
		source["Path"] = source["DirectStreamUrl"]
	}
	return a.detailSource(source, m, itemID, sourcePath, c)
}

// itemFileName 返回条目对应的文件名（含扩展名），即 .strm 文件名。
func itemFileName(m store.Movie) string {
	return filepath.Base(m.SourcePath)
}

// streamsBitrate 累加各轨 BitRate 作为容器总码率。
func streamsBitrate(streams []gin.H) int64 {
	var total int64
	for _, item := range streams {
		switch value := item["BitRate"].(type) {
		case int64:
			total += value
		case int:
			total += int64(value)
		}
	}
	return total
}

// streamsFor 返回指定 .strm 的流信息与体积。
//
// 主文件读影片 NFO（Emby/Kodi 的约定位置）；分段读它自己的 mediainfo.json——
// 一个 NFO 只能描述主文件，分段的技术参数只可能存在于各自的探测缓存里。
// 缺缓存时回退主文件的 NFO，保证客户端至少能看到影片级信息而不是空白。
func (a *App) streamsFor(m store.Movie, strmPath string) ([]gin.H, int64) {
	if strmPath == "" || strmPath == m.SourcePath {
		return a.nfoFileInfo(m)
	}
	if file, ok := readMediaInfoFile(strmPath); ok {
		if info, err := infoFromMediaInfo(file); err == nil {
			return buildStreams(streamDetailsFromProbe(info)), info.SizeBytes
		}
	}
	return a.nfoFileInfo(m)
}

// genericVideoStream 未探测（或 NFO 没有可用流信息）时的回退轨。
// 仅驱动直连播放决策，不伪造具体参数。
func genericVideoStream() []gin.H {
	return []gin.H{{"Type": "Video", "Index": 0, "IsDefault": true, "IsForced": false, "IsExternal": false}}
}

// nfoFileInfo 一次解析出 NFO 的流信息与媒体体积（Size 供 MediaSource.Size 使用）。
func (a *App) nfoFileInfo(m store.Movie) ([]gin.H, int64) {
	entry := a.nfoEntry(m)
	return entry.streams, entry.size
}

// nfoEntry 读取并缓存 NFO 的流信息、体积与「是否已探测」。
//
// 缓存按路径保存，命中条件是「路径 + 文件 mtime tag + 显式失效版本」都与
// 读入时一致：文件没变就一直命中，外部改了 NFO（mtime 变）立刻重读。
// tag 本身有 5 分钟进程内缓存，命中路径不会每次都 stat 媒体盘。
// 读取失败只保留 nfoReadErrorTTL（见 nfo_cache.go）：文件补上后能很快恢复。
func (a *App) nfoEntry(m store.Movie) nfoCacheEntry {
	fallback := nfoCacheEntry{streams: genericVideoStream()}
	if m.NFOPath == "" {
		return fallback
	}
	tag := a.posterTag(m.NFOPath)
	version := a.diskVersion(m.NFOPath)
	key := nfoFlightKey{path: m.NFOPath, tag: tag, version: version}
	now := time.Now()
	a.nfoMu.Lock()
	if entry, ok := a.nfos.get(m.NFOPath, tag, version, now); ok {
		a.nfoMu.Unlock()
		return entry
	}
	if flight, ok := a.nfos.flights[key]; ok {
		a.nfoMu.Unlock()
		<-flight.done
		return flight.entry
	}
	// entry 先填通用回退：万一读盘路径 panic，等待者拿到的也是可用的回退轨，
	// 而不是零值条目（defer 里必须能保证唤醒等待者）。
	flight := &nfoFlight{done: make(chan struct{}), entry: fallback}
	a.nfos.flights[key] = flight
	a.nfoMu.Unlock()
	defer func() {
		a.nfoMu.Lock()
		delete(a.nfos.flights, key)
		close(flight.done)
		a.nfoMu.Unlock()
	}()

	entry := readNFOEntry(m.NFOPath)
	entry.tag, entry.version, entry.readAt = tag, version, now
	flight.entry = entry
	a.nfoMu.Lock()
	// 旧读取可以完成当前请求，但不能把失效前的结果写回新缓存。
	if a.diskVersion(m.NFOPath) == version {
		a.nfos.put(m.NFOPath, entry)
	}
	a.nfoMu.Unlock()
	return entry
}

// buildStreams 把 NFO 的 streamdetails 映射为 Emby 的 MediaStream 数组。
// 独立成函数：主文件走 NFO、分段走各自的 mediainfo.json，两条来源共用同一套映射规则。
func buildStreams(details *nfo.StreamDetails) []gin.H {
	out := make([]gin.H, 0, 2)
	// Public indexes are array offsets. FFmpeg uses the separate container index.
	containerIndex := func(stream gin.H, value *int) {
		stream["ContainerIndexKnown"] = value != nil && *value >= 0
		if value != nil && *value >= 0 {
			stream["ContainerIndex"] = *value
		}
	}
	if video := details.Video; video != nil {
		stream := gin.H{"Type": "Video", "Index": len(out), "IsDefault": isDefaultTrue(video.Default), "IsForced": isExplicitTrue(video.Forced)}
		containerIndex(stream, video.Index)
		setIfNonEmpty(stream, "Codec", video.Codec)
		setIfNonEmpty(stream, "CodecTag", video.CodecTag)
		setIfNonEmpty(stream, "Profile", video.Profile)
		setIfNonEmpty(stream, "PixelFormat", video.PixelFormat)
		setIfNonEmpty(stream, "AspectRatio", video.AspectRatio)
		setIfNonEmpty(stream, "Language", video.Language)
		setIfNonEmpty(stream, "ScanType", video.ScanType)
		setIfNonEmpty(stream, "ColorTransfer", video.ColorTransfer)
		setIfNonEmpty(stream, "ColorPrimaries", video.ColorPrimaries)
		setIfNonEmpty(stream, "ColorSpace", video.ColorSpace)
		setIfNonEmpty(stream, "VideoRange", videoRange(video))
		// DisplayTitle 是客户端展示轨道的首选字段（如 "1080p HEVC"）。
		// 规则按真实 Emby 实测：分辨率标签 + [非 SDR 的 VideoRange] + Codec，不含 Profile。
		setIfNonEmpty(stream, "DisplayTitle", videoDisplayTitle(video))
		setIfNonEmpty(stream, "DisplayLanguage", displayLanguage(video.Language))
		// 以下布尔/枚举字段真实 Emby 恒返回，客户端也会无条件读取，故给出确定值而非缺省。
		stream["IsExternal"] = false
		stream["IsHearingImpaired"] = false
		stream["IsTextSubtitleStream"] = false
		stream["SupportsExternalStream"] = false
		stream["Protocol"] = "Http" // 本服务媒体源均为远程 http(s)（.strm 指向直链）
		stream["AttachmentSize"] = 0
		setIfNonEmpty(stream, "ColorRange", video.ColorRange)
		if video.Width > 0 && video.Height > 0 {
			stream["IsAnamorphic"] = isAnamorphic(video.Width, video.Height, video.AspectRatio)
		}
		if kind, sub, desc := extendedVideo(videoRange(video)); kind != "" {
			stream["ExtendedVideoType"] = kind
			stream["ExtendedVideoSubType"] = sub
			stream["ExtendedVideoSubTypeDescription"] = desc
		}
		if video.Bitrate > 0 {
			stream["BitRate"] = video.Bitrate
		}
		if video.Width > 0 {
			stream["Width"] = video.Width
		}
		if video.Height > 0 {
			stream["Height"] = video.Height
		}
		if video.Level > 0 {
			stream["Level"] = video.Level
		}
		if video.BitDepth > 0 {
			stream["BitDepth"] = video.BitDepth
		}
		if video.RefFrames > 0 {
			stream["RefFrames"] = video.RefFrames
		}
		if video.Framerate > 0 {
			// Emby 契约里 RealFrameRate 是解码帧率、AverageFrameRate 是平均帧率；
			// NFO 只留了一个值，两个都填以免客户端按不同字段取值时拿到空。
			stream["AverageFrameRate"] = video.Framerate
			stream["RealFrameRate"] = video.Framerate
		}
		if video.ScanType != "" {
			stream["IsInterlaced"] = strings.EqualFold(video.ScanType, "interlaced")
		}
		out = append(out, stream)
	}
	for _, audio := range details.AllAudio() {
		stream := gin.H{"Type": "Audio", "Index": len(out), "IsDefault": isExplicitTrue(audio.Default), "IsForced": isExplicitTrue(audio.Forced)}
		containerIndex(stream, audio.Index)
		setIfNonEmpty(stream, "Codec", audio.Codec)
		setIfNonEmpty(stream, "CodecTag", audio.CodecTag)
		setIfNonEmpty(stream, "Profile", audio.Profile)
		setIfNonEmpty(stream, "Language", audio.Language)
		setIfNonEmpty(stream, "ChannelLayout", audio.ChannelLayout)
		setIfNonEmpty(stream, "DisplayTitle", firstNonEmpty(audio.Title, audioDisplayTitle(&audio)))
		setIfNonEmpty(stream, "DisplayLanguage", displayLanguage(audio.Language))
		// 真实 Emby 对音轨同样返回这些字段（非仅视频轨），客户端会统一读取。
		stream["IsExternal"] = false
		stream["IsHearingImpaired"] = false
		stream["IsTextSubtitleStream"] = false
		stream["SupportsExternalStream"] = false
		stream["IsInterlaced"] = false
		stream["Protocol"] = "Http"
		stream["AttachmentSize"] = 0
		stream["ExtendedVideoType"] = "None"
		stream["ExtendedVideoSubType"] = "None"
		stream["ExtendedVideoSubTypeDescription"] = "None"
		if audio.Bitrate > 0 {
			stream["BitRate"] = audio.Bitrate
		}
		if audio.Channels > 0 {
			stream["Channels"] = audio.Channels
		}
		if audio.SamplingRate > 0 {
			stream["SampleRate"] = audio.SamplingRate
		}
		out = append(out, stream)
	}
	for _, subtitle := range details.Subtitles {
		stream := gin.H{
			"Type": "Subtitle", "Index": len(out),
			"IsDefault": isExplicitTrue(subtitle.Default),
			// 强迫字幕必须显式标注：缺省当「非强迫」，否则客户端会把普通字幕当强迫字幕自动烧进画面。
			"IsForced": isExplicitTrue(subtitle.Forced),
			// NFO 只描述轨道；可用外挂文件及交付地址由详情按需发现后补齐。
			"IsExternal":             isExplicitTrue(subtitle.External),
			"IsHearingImpaired":      isExplicitTrue(subtitle.HearingImpaired),
			"IsTextSubtitleStream":   isTextSubtitleCodec(subtitle.Codec),
			"SupportsExternalStream": false,
			"Protocol":               "Http",
			"AttachmentSize":         0,
		}
		containerIndex(stream, subtitle.Index)
		setIfNonEmpty(stream, "Codec", subtitle.Codec)
		setIfNonEmpty(stream, "CodecTag", subtitle.CodecTag)
		setIfNonEmpty(stream, "Language", subtitle.Language)
		setIfNonEmpty(stream, "DisplayTitle", firstNonEmpty(subtitle.Title, subtitle.Language))
		setIfNonEmpty(stream, "DisplayLanguage", displayLanguage(subtitle.Language))
		out = append(out, stream)
	}
	return out
}

// isTextSubtitleCodec 判断字幕是否为文本格式（相对图形字幕如 PGS/VOBSUB，
// 文本字幕可转成外挂 srt 由客户端渲染）。未知编码保守判为文本。
func isTextSubtitleCodec(codec string) bool {
	switch strings.ToLower(strings.TrimSpace(codec)) {
	case "pgs", "hdmv_pgs_subtitle", "dvd_subtitle", "dvb_subtitle", "xsub":
		return false
	case "":
		return true
	}
	return true
}

// firstNonEmpty 返回第一个非空字符串。
func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}

// videoDisplayTitle 生成视频轨展示标题。规则取自真实 Emby 实测：
//
//	组件 = 分辨率标签 + [VideoRange（仅非 SDR 且已知）] + Codec 大写
//
// 实测样例："1080p H264"（Profile=Main 不出现在标题里）、"4K HDR 10 HEVC"。
// 注意 Profile 不参与——Emby 不把 Main/Main 10 放进标题。
func videoDisplayTitle(video *nfo.VideoStream) string {
	parts := make([]string, 0, 3)
	if label := resolutionLabel(video.Width, video.Height); label != "" {
		parts = append(parts, label)
	}
	if rng := videoRange(video); rng != "" && rng != "SDR" {
		parts = append(parts, rng)
	}
	if video.Codec != "" {
		parts = append(parts, strings.ToUpper(video.Codec))
	}
	if len(parts) == 0 {
		return ""
	}
	return strings.Join(parts, " ")
}

// audioDisplayTitle 生成音轨展示标题。实测样例：
//
//	"Japanese AAC stereo (默认)"、"English TRUEHD 7.1 (默认)"、"English DTS-HD MA 7.1"
//
// 规则：DisplayLanguage + 编码显示名 + ChannelLayout + 默认轨的 " (默认)" 标记。
func audioDisplayTitle(audio *nfo.AudioStream) string {
	parts := make([]string, 0, 4)
	if language := displayLanguage(audio.Language); language != "" {
		parts = append(parts, language)
	}
	if name := audioCodecDisplayName(audio.Codec, audio.Profile); name != "" {
		parts = append(parts, name)
	}
	if audio.ChannelLayout != "" {
		parts = append(parts, audio.ChannelLayout)
	} else if audio.Channels > 0 {
		parts = append(parts, strconv.Itoa(audio.Channels)+"ch")
	}
	if len(parts) == 0 {
		return ""
	}
	title := strings.Join(parts, " ")
	if isExplicitTrue(audio.Default) {
		title += " (默认)"
	}
	return title
}

// audioCodecDisplayName 返回编码的展示名。
// 实测 Emby 对 DTS 系把 Profile 当作编码名的一部分（Profile="DTS-HD MA" →
// 标题里的 "DTS-HD MA"），而 AAC 的 Profile（LC）则被丢弃；此处按此规则处理。
func audioCodecDisplayName(codec, profile string) string {
	codec = strings.TrimSpace(codec)
	profile = strings.TrimSpace(profile)
	if codec == "" {
		return ""
	}
	if strings.EqualFold(codec, "dts") && profile != "" {
		return strings.ToUpper(profile)
	}
	return strings.ToUpper(codec)
}

// resolutionLabel 把像素尺寸换算为 Emby 的展示档位。
// 实测 2160 → "4K"（不是 2160p），1080 → "1080p"。
func resolutionLabel(width, height int) string {
	if height <= 0 {
		if width <= 0 {
			return ""
		}
		return strconv.Itoa(width) + "x?"
	}
	switch {
	case height >= 1700: // 2160p / 1440p 等 UHD 档
		return "4K"
	case height >= 1000:
		return "1080p"
	case height >= 700:
		return "720p"
	case height >= 560:
		return "576p"
	case height >= 460:
		return "480p"
	case height >= 340:
		return "360p"
	case height >= 200:
		return "240p"
	}
	return strconv.Itoa(height) + "p"
}

// videoRange 依据色度传输特性判定动态范围，取值与真实 Emby 一致：
// "SDR" / "HDR 10" / "HLG"。
// 不能用位深推断——10bit SDR 片源真实存在，凭位深判 HDR 会误标；
// 拿不到传输特性时返回空串（宁可不报，也不给错值）。
func videoRange(video *nfo.VideoStream) string {
	switch strings.ToLower(strings.TrimSpace(video.ColorTransfer)) {
	case "smpte2084", "bt2020-10", "bt2020-12": // PQ，即 HDR10
		return "HDR 10"
	case "arib-std-b67": // HLG
		return "HLG"
	case "bt709", "bt470bg", "smpte170m", "smpte240m", "iec61966-2-1", "iec61966-2-4":
		return "SDR"
	}
	// 传输特性缺失时退一步看基色：BT.2020 属于广色域，按 HDR 报。
	if strings.EqualFold(strings.TrimSpace(video.ColorPrimaries), "bt2020") {
		return "HDR 10"
	}
	return ""
}

// extendedVideo 返回 ExtendedVideoType/SubType/SubTypeDescription 三元组。
// 真实 Emby 对 SDR 轨给 "None"，对 HDR10 给 "Hdr10"；未知范围时整体缺省。
func extendedVideo(openRange string) (string, string, string) {
	switch openRange {
	case "SDR":
		return "None", "None", "None"
	case "HDR 10":
		return "Hdr10", "Hdr10", "HDR 10"
	case "HLG":
		return "Hlg", "Hlg", "HLG"
	}
	return "", "", ""
}

// isAnamorphic 判定是否变形宽银幕：编码像素比与显示宽高比不一致。
// NFO 的 aspectratio 通常就是显示比例，两者不等即为 anamorphic。
// 无法解析显示比例时返回 false（与 Emby 对非变形源的默认一致）。
func isAnamorphic(width, height int, aspectRatio string) bool {
	if width <= 0 || height <= 0 {
		return false
	}
	raw := strings.TrimSpace(aspectRatio)
	if raw == "" {
		return false
	}
	parts := strings.SplitN(raw, ":", 2)
	if len(parts) != 2 {
		return false
	}
	displayWidth, errW := strconv.ParseFloat(strings.TrimSpace(parts[0]), 64)
	displayHeight, errH := strconv.ParseFloat(strings.TrimSpace(parts[1]), 64)
	if errW != nil || errH != nil || displayWidth <= 0 || displayHeight <= 0 {
		return false
	}
	display := displayWidth / displayHeight
	coded := float64(width) / float64(height)
	// 允许 2% 误差，避免 1440x1080 这类整数比在浮点下误判。
	return math.Abs(display-coded)/display > 0.02
}

// displayLanguage 把 ISO 639-2 语言码转成展示名；未知码原样返回。
func displayLanguage(code string) string {
	switch strings.ToLower(strings.TrimSpace(code)) {
	case "und", "":
		return "" // 未定义语言不展示，避免客户端显示 "und"
	case "jpn":
		return "Japanese"
	case "eng":
		return "English"
	case "chi", "zho":
		return "Chinese"
	case "zh-cn", "zh-sg", "zh-hans", "chs":
		return "简体中文"
	case "zh-tw", "zh-hk", "zh-hant", "cht":
		return "繁體中文"
	case "kor":
		return "Korean"
	}
	return code
}

// isDefaultTrue 判断「是否默认轨」。NFO 里 <default> 缺省即视为默认——
// 若一条轨都不标默认，客户端可能拒绝播放，故缺省取 true。
func isDefaultTrue(raw string) bool {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "true", "1", "yes":
		return true
	}
	return false
}

// isExplicitTrue 判断「显式标注为真」。用于两类字段：
//   - IsForced：缺省当强迫会让客户端自动烧字幕/强制选轨，必须显式才算；
//   - 字幕轨的 IsDefault：缺省当默认会让多条字幕同时声称默认（且客户端会自动开字幕），
//     与音视频轨相反——音视频轨缺省取 true 见 isDefaultTrue。
func isExplicitTrue(raw string) bool {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "true", "1", "yes":
		return true
	}
	return false
}

func setIfNonEmpty(m map[string]any, key, value string) {
	if value != "" {
		m[key] = value
	}
}

// streamURL 返回指向本服务流端点的**相对路径**（不含主机、不含 /emby 前缀）。
//
// 必须相对且不带前缀，这是参考客户端写死的行为：
//   - openemby_tv 用 `${serverUrl}/emby$path` 拼接（serverUrl 不含 /emby），
//     返回绝对地址或带前缀的路径都会拼出 `.../embyhttp://...`、`/emby/emby/...`；
//   - iPlay 的 buildUrl 只在「不以 http 开头」时才把自己的 base 拼上去；
//   - iPlay 鸿蒙版直接 `server + DirectStreamUrl` 拼接。
//
// 相对地址同时避开了反向代理场景下的主机误判（服务看到的 Host 常是内网地址），
// 也让同一份响应可以被所有宿主共用（缓存不必再按请求来源分桶）。
func streamURL(id string) string {
	return "/Videos/" + id + "/stream"
}

func randomSessionID() string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return ""
	}
	return hex.EncodeToString(b)
}

func (a *App) stream(c *gin.Context) {
	if strings.HasPrefix(c.Param("id"), "r18-") {
		if a.r18LocalStream(c) {
			return
		}
		a.r18Stream(c)
		return
	}
	movie, sourcePath, ok := a.resolveStreamSource(c)
	if !ok || !movie.IsVisible() {
		c.JSON(http.StatusNotFound, gin.H{"error": "not found"})
		return
	}
	raw, err := scanner.ReadSource(sourcePath)
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "source not found"})
		return
	}
	if !scanner.ValidHTTP(raw) {
		c.JSON(http.StatusUnsupportedMediaType, gin.H{"error": "unsupported source"})
		return
	}
	if library, err := a.db.Library(movie.LibraryID); err == nil && library.ProxyEnabled {
		// 直接复用已解析的 movie、raw、library 进入代理分支，不再重新查库和读 STRM。
		a.proxyResolvedStream(c, movie, raw, library)
		return
	} else if err == nil {
		raw, err = libraryPlaybackURL(c, raw, library)
		if err != nil {
			c.JSON(http.StatusBadGateway, gin.H{"error": err.Error()})
			return
		}
	}
	if c.Request.Method == http.MethodHead {
		c.Header("Location", raw)
		c.Status(http.StatusFound)
		return
	}
	http.Redirect(c.Writer, c.Request, raw, http.StatusFound)
}

// streamClient 为网页播放器复用上游连接，流式传输由请求 context 控制取消。
var streamClient = &http.Client{Transport: newStreamTransport()}

// newStreamTransport 返回流代理专用的连接池，继承默认拨号和 TLS 设置。
// 响应头有等待上限，响应体可持续传输到播放结束。
func newStreamTransport() *http.Transport {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.MaxIdleConns = 256
	transport.MaxIdleConnsPerHost = 32
	transport.IdleConnTimeout = 90 * time.Second
	transport.ResponseHeaderTimeout = 30 * time.Second
	return transport
}

// trailer serves the movie's local MP4 first, otherwise proxies its NFO URL.
// Neither mode depends on the library's ProxyEnabled switch.
func (a *App) trailer(c *gin.Context) {
	movieID, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "not found"})
		return
	}
	movie, err := a.db.Movie(movieID)
	if err != nil || !movie.IsVisible() || !a.db.CanAccessLibrary(movie.LibraryID) {
		c.JSON(http.StatusNotFound, gin.H{"error": "not found"})
		return
	}
	raw := strings.TrimSpace(movie.TrailerURL)
	if local := mediaassets.LocalTrailer(movie.SourcePath, movie.OutputDir); local != "" {
		c.Header("Cache-Control", "private, no-cache")
		c.File(local)
		return
	}
	if !scanner.ValidHTTP(raw) {
		c.JSON(http.StatusNotFound, gin.H{"error": "trailer not found"})
		return
	}
	a.proxyRemote(c, raw)
}

// proxyStream 代理真实媒体地址：透传 Range/状态码/关键响应头。
// 它既服务网页播放器的回退地址，也服务开启媒体库播放代理后的 /stream。
// c 提供影片编号、可选 MediaSourceId、认证用户和媒体请求头。
// 此方法写入所选来源的代理响应，来源或媒体库不可用时返回 HTTP 错误。
func (a *App) proxyStream(c *gin.Context) {
	movie, sourcePath, ok := a.resolveStreamSource(c)
	if !ok || !movie.IsVisible() {
		c.JSON(http.StatusNotFound, gin.H{"error": "not found"})
		return
	}
	raw, err := scanner.ReadSource(sourcePath)
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "source not found"})
		return
	}
	if !scanner.ValidHTTP(raw) {
		c.JSON(http.StatusUnsupportedMediaType, gin.H{"error": "unsupported source"})
		return
	}
	library, err := a.db.Library(movie.LibraryID)
	if err != nil || !library.Enabled {
		c.JSON(http.StatusNotFound, gin.H{"error": "library not found"})
		return
	}
	a.proxyResolvedStream(c, movie, raw, library)
}

// proxyResolvedStream 使用已经鉴权并读取完成的影片、STRM 内容（raw）与媒体库配置执行上游代理。
// c 提供请求方法、Range、User-Agent 与 MediaSourceId 查询参数；movie 提供影片 ID；
// raw 为已验证的 HTTP(S) 媒体地址；library 为已开启代理的媒体库配置。副作用为向上游发起流式请求并写入 c 的响应。
func (a *App) proxyResolvedStream(c *gin.Context, movie store.Movie, raw string, library store.Library) {
	settings := playbackProxySettings(library, raw)
	settings.movieID = movie.ID
	settings.mediaSourceID = c.Query("MediaSourceId")
	a.proxyRemoteWithHLSSession(c, raw, "", settings)
}

// proxyRemote 将外部视频响应透传给客户端，保留 Range 播放所需的状态和响应头。
func (a *App) proxyRemote(c *gin.Context, raw string) {
	a.proxyRemoteWithHLSSession(c, raw, "")
}

func (a *App) proxyRemoteWithHLSSession(c *gin.Context, raw, hlsSessionID string, playbackSettings ...proxyPlaybackSettings) {
	var settings proxyPlaybackSettings
	if len(playbackSettings) != 0 {
		settings = playbackSettings[0]
	}
	headers := proxyHeadersForTarget(settings, raw)
	parsed, _ := url.Parse(raw)
	knownPlaylist := parsed != nil && strings.EqualFold(path.Ext(parsed.Path), ".m3u8")
	forwardRange := !knownPlaylist
	resp, err := a.doProxyRequest(c, raw, forwardRange, headers)
	if err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": err.Error()})
		return
	}
	if isHLSResponse(resp) {
		if forwardRange && c.GetHeader("Range") != "" && resp.StatusCode == http.StatusPartialContent {
			resp.Body.Close()
			resp, err = a.doProxyRequest(c, raw, false, headers)
			if err != nil {
				c.JSON(http.StatusBadGateway, gin.H{"error": err.Error()})
				return
			}
		}
		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			defer resp.Body.Close()
			if c.Request.Method == http.MethodHead {
				c.Header("Content-Type", "application/vnd.apple.mpegurl")
				c.Status(http.StatusOK)
				return
			}
			body, readErr := io.ReadAll(io.LimitReader(resp.Body, maxHLSPlaylistBytes+1))
			if readErr != nil {
				c.JSON(http.StatusBadGateway, gin.H{"error": "读取 HLS 播放列表失败"})
				return
			}
			if len(body) > maxHLSPlaylistBytes {
				c.JSON(http.StatusBadGateway, gin.H{"error": "HLS 播放列表超过大小限制"})
				return
			}
			if hlsSessionID == "" {
				var createErr error
				hlsSessionID, createErr = a.newHLSProxySession(c.Param("id"), settings)
				if createErr != nil {
					c.JSON(http.StatusInternalServerError, gin.H{"error": "创建 HLS 代理会话失败"})
					return
				}
			}
			baseURL := raw
			if resp.Request != nil && resp.Request.URL != nil {
				baseURL = resp.Request.URL.String()
			}
			rewritten, rewriteErr := a.rewriteHLSPlaylist(c, c.Param("id"), hlsSessionID, baseURL, body)
			if rewriteErr != nil {
				c.JSON(http.StatusBadGateway, gin.H{"error": "改写 HLS 播放列表失败"})
				return
			}
			c.Header("Content-Type", "application/vnd.apple.mpegurl")
			c.Header("Content-Length", strconv.Itoa(len(rewritten)))
			c.Status(http.StatusOK)
			_, _ = c.Writer.Write(rewritten)
			return
		}
	}
	defer resp.Body.Close()
	a.writeProxyResponse(c, raw, resp)
}

func (a *App) doProxyRequest(c *gin.Context, raw string, forwardRange bool, configuredHeaders ...map[string]string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(c.Request.Context(), c.Request.Method, raw, nil)
	if err != nil {
		return nil, err
	}
	if forwardRange {
		if rng := c.GetHeader("Range"); rng != "" {
			req.Header.Set("Range", rng)
		}
	}
	// 必须禁用压缩，避免解压后 Content-Length / Content-Range 失真。
	req.Header.Set("Accept-Encoding", "identity")
	for _, header := range []string{"User-Agent", "Accept", "Accept-Language"} {
		if value := c.GetHeader(header); value != "" {
			req.Header.Set(header, value)
		}
	}
	if parsed, parseErr := url.Parse(raw); parseErr == nil {
		host := strings.ToLower(parsed.Hostname())
		if strings.HasSuffix(host, ".dmm.co.jp") || host == "dmm.co.jp" || strings.HasSuffix(host, ".dmm.com") || host == "dmm.com" {
			req.Header.Set("Referer", "https://www.dmm.co.jp/")
		}
	}
	var headers map[string]string
	if len(configuredHeaders) != 0 {
		headers = configuredHeaders[0]
		for name, value := range headers {
			req.Header.Set(name, value)
		}
	}
	return proxyClientWithHeaders(headers).Do(req)
}

// proxyResponseBufferPool 复用流式复制上游响应体的 64 KiB 缓冲区。
var proxyResponseBufferPool = sync.Pool{
	// New 在池为空时分配缓冲区，并返回切片指针供池复用。
	New: func() any {
		buffer := make([]byte, 64*1024)
		return &buffer
	},
}

// writeProxyResponse 将上游状态、响应头和响应体写入 c 的响应。
// raw 是上游地址，用于在缺少 Content-Type 时推断媒体类型。
// resp 由调用方负责关闭，HEAD 请求只转发状态和响应头。
func (a *App) writeProxyResponse(c *gin.Context, raw string, resp *http.Response) {
	for _, header := range []string{"Content-Type", "Content-Length", "Content-Range", "Accept-Ranges", "Last-Modified", "ETag"} {
		if value := resp.Header.Get(header); value != "" {
			c.Header(header, value)
		}
	}
	if c.Writer.Header().Get("Accept-Ranges") == "" {
		c.Header("Accept-Ranges", "bytes")
	}
	if c.Writer.Header().Get("Content-Type") == "" {
		parsed, _ := url.Parse(raw)
		container := ""
		if parsed != nil {
			container = strings.TrimPrefix(strings.ToLower(path.Ext(parsed.Path)), ".")
		}
		c.Header("Content-Type", containerMIME(container))
	}
	c.Status(resp.StatusCode)
	if c.Request.Method == http.MethodHead {
		return
	}
	buf := proxyResponseBufferPool.Get().(*[]byte)
	defer proxyResponseBufferPool.Put(buf)
	_, _ = io.CopyBuffer(c.Writer, resp.Body, *buf)
}

// containerMIME 给代理播放一个兜底 Content-Type（源站未给时用）。
func containerMIME(container string) string {
	switch strings.ToLower(container) {
	case "mp4", "m4v":
		return "video/mp4"
	case "webm":
		return "video/webm"
	case "mkv":
		return "video/x-matroska"
	case "mov":
		return "video/quicktime"
	case "ts":
		return "video/mp2t"
	}
	return "application/octet-stream"
}

func (a *App) playing(c *gin.Context) {
	body, err := io.ReadAll(c.Request.Body)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid playback payload"})
		return
	}
	if bytes.Equal(bytes.TrimSpace(body), []byte("null")) {
		c.Status(http.StatusNoContent)
		return
	}
	var req struct {
		ItemId        string `json:"ItemId"`
		PositionTicks int64  `json:"PositionTicks"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid playback payload"})
		return
	}
	movie, err := a.resolveUserMedia(req.ItemId)
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "not found"})
		return
	}
	id := movie.ID
	d, err := a.db.Data(id)
	if err != nil {
		c.JSON(500, gin.H{"error": err.Error()})
		return
	}
	positionTicks := req.PositionTicks
	stoppedTicks := int64(-1)
	playCount := d.PlayCount
	if strings.HasSuffix(strings.ToLower(c.Request.URL.Path), "stopped") {
		stoppedTicks = req.PositionTicks
		if d.StoppedTicks != req.PositionTicks {
			playCount++
		}
	}
	if err := a.db.SavePlayback(id, positionTicks, playCount, time.Now().UTC().Format(time.RFC3339), stoppedTicks); err != nil {
		c.JSON(500, gin.H{"error": err.Error()})
		return
	}
	a.notifyUserDataWrite(id, d, req.ItemId)
	// 进度心跳（Progress）几秒一次，若每次都 BumpVersion，列表/实体/详情/相似缓存
	// （key 含 g:version）会被反复打掉，等于没有缓存。进度本身只影响进度条，
	// 落一个 TTL 无所谓（列表 15s），代价远小于全站 cache miss 风暴。
	// Stopped 刷新该库列表及跨库结果；心跳只推进单部详情版本。
	// 管理端列表进度最多延迟 5 秒，Emby 列表最多延迟 15 秒。
	if strings.HasSuffix(strings.ToLower(c.Request.URL.Path), "stopped") {
		if err := a.db.BumpVersion(movie.LibraryID); err != nil {
			c.JSON(500, gin.H{"error": err.Error()})
			return
		}
	}
	c.Status(http.StatusNoContent)
}

func (a *App) setPlayed(c *gin.Context, played bool) {
	if !a.validUser(c) {
		return
	}
	movie, err := a.resolveUserMedia(c.Param("id"))
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "not found"})
		return
	}
	id := movie.ID
	before, _ := a.db.Data(id)
	if err := a.db.SetPlayed(id, played); err != nil {
		c.JSON(500, gin.H{"error": err.Error()})
		return
	}
	if err := a.db.BumpVersion(movie.LibraryID); err != nil {
		c.JSON(500, gin.H{"error": err.Error()})
		return
	}
	a.notifyUserDataWrite(id, before, c.Param("id"))
	c.Status(http.StatusNoContent)
}

func (a *App) played(c *gin.Context) { a.setPlayed(c, true) }

func (a *App) unplayed(c *gin.Context) { a.setPlayed(c, false) }

func (a *App) additionalParts(c *gin.Context) {
	if strings.HasPrefix(c.Param("id"), "r18-") {
		if _, _, ok := a.r18CompatVideo(c); ok {
			a.emptyItems(c)
		}
		return
	}
	id, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "not found"})
		return
	}
	movie, err := a.db.Movie(id)
	if err != nil || !movie.IsVisible() {
		c.JSON(http.StatusNotFound, gin.H{"error": "not found"})
		return
	}
	items := make([]gin.H, 0, len(movie.AdditionalParts))
	for index := range movie.AdditionalParts {
		items = append(items, a.partItem(movie, index))
	}
	c.JSON(http.StatusOK, gin.H{"Items": items, "TotalRecordCount": len(items), "StartIndex": 0})
}

func virtualPartID(movieID int64, part int) string {
	return "part-" + strconv.FormatInt(movieID, 10) + "-" + strconv.Itoa(part)
}

// partItem 渲染影片某 AdditionalPart 的 BaseItemDto，Id 用虚拟 part-<movieID>-<index+2>，
// 元数据与图片共享主影片，保证 iPlay 点开分段项时详情可取图、不白屏。
func (a *App) partItem(m store.Movie, index int) gin.H {
	m = a.movieArtwork(m)
	m, _ = currentMovieSource(m, m.AdditionalParts[index])
	part := index + 2
	imageTags := gin.H{}
	backdrops := make([]string, 0, 1)
	if m.PosterPath != "" {
		imageTags["Primary"] = a.posterTag(m.PosterPath)
	}
	if m.LandscapePath != "" {
		imageTags["Thumb"] = a.posterTag(m.LandscapePath)
	} else if m.PosterPath != "" {
		imageTags["Thumb"] = a.posterTag(m.PosterPath)
	}
	for index, path := range m.Backdrops() {
		tag := a.posterTag(path)
		backdrops = append(backdrops, tag)
		if index == 0 {
			imageTags["Backdrop"] = tag
		}
	}
	item := gin.H{
		"Id":                virtualPartID(m.ID, part),
		"Name":              m.Title + " - CD" + strconv.Itoa(part),
		"SortName":          m.Title,
		"Type":              "Movie",
		"MediaType":         "Video",
		"ParentId":          strconv.FormatInt(m.ID, 10),
		"ServerId":          a.serverID,
		"Container":         m.SourceContainer,
		"PartCount":         len(m.AdditionalParts) + 1,
		"IsFolder":          false,
		"CanDelete":         false,
		"CanDownload":       false,
		"SupportsSync":      false,
		"ImageTags":         imageTags,
		"BackdropImageTags": backdrops,
	}
	if m.RuntimeSeconds > 0 {
		item["RunTimeTicks"] = m.RuntimeSeconds * 10000000
	}
	return item
}

func parseVirtualPartID(raw string) (int64, int, bool) {
	pieces := strings.Split(raw, "-")
	if len(pieces) != 3 || pieces[0] != "part" {
		return 0, 0, false
	}
	movieID, movieErr := strconv.ParseInt(pieces[1], 10, 64)
	part, partErr := strconv.Atoi(pieces[2])
	return movieID, part, movieErr == nil && part >= 2 && partErr == nil
}

// emptyList 供非官方插件探针端点（IntroSkipper / MediaSegments）返回空数组占位。
func (a *App) emptyList(c *gin.Context) {
	c.JSON(http.StatusOK, []gin.H{})
}
