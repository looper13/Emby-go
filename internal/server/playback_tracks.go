package server

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"emby-go/internal/scanner"
	"emby-go/internal/store"
	"emby-go/internal/subtitle"
	"github.com/gin-gonic/gin"
)

type trackSnapshot struct {
	files          []subtitle.File
	audios         []subtitle.File
	tag            string
	streams        []gin.H
	size, duration int64
	probed         bool
}

// detailTrackCacheMax 限制进程内轨道快照缓存条数，避免大量影片轮询导致内存无限增长。
const detailTrackCacheMax = 512

type detailTrackCacheEntry struct {
	fingerprint string
	tag         string
	snapshot    trackSnapshot
	createdAt   time.Time
}

var detailTrackCache = struct {
	sync.Mutex
	entries map[string]detailTrackCacheEntry
}{entries: make(map[string]detailTrackCacheEntry)}

// enableDetailTracks 为单条详情、播放或字幕流请求准备轨道快照。
// c 为当前请求上下文，movie 为所属影片，path 为当前媒体源 STRM 路径。
// 命中进程内缓存时复用轨道解析结果（仍重新生成带时效窗口的稳定签名 URL），
// 失效依据为源 STRM、NFO、mediainfo.json 和字幕/外挂音频文件的大小与 mtime 指纹；
// 并发请求可安全调用，快照只存于当前 gin.Context 与只读缓存条目中。
func (a *App) enableDetailTracks(c *gin.Context, movie store.Movie, path string) {
	if !movie.IsVisible() || path == "" {
		return
	}
	if _, exists := c.Get("detailTracks:" + path); exists {
		return
	}
	ffmpegEnabled := a.configSnapshot().FFmpegEnabled
	// 自定义 discoverSubtitles 仅用于测试注入计数钩子；保留原有直接发现语义与次数契约。
	if a.discoverSubtitles != nil {
		a.enableDetailTracksUncached(c, movie, path, ffmpegEnabled)
		return
	}

	// 一次 ReadDir 同时用于字幕发现、外挂音频发现、STRM 数量判定（mediaInfoPath）
	// 以及候选 sidecar 文件属性采集，省去原先 3 次重复目录读取。
	dir := filepath.Dir(path)
	entries, entriesErr := os.ReadDir(dir)
	fingerprintKey := trackFingerprintInputs(path, movie.NFOPath, ffmpegEnabled, a.subtitleSigningKey[:], entries, entriesErr)
	if entriesErr == nil {
		if info, err := os.Stat(path); err == nil {
			fingerprintKey += fmt.Sprintf("src:%d:%d\n", info.Size(), info.ModTime().UnixNano())
		}
	}

	detailTrackCache.Lock()
	cached, hit := detailTrackCache.entries[path]
	detailTrackCache.Unlock()
	if hit && cached.fingerprint == fingerprintKey {
		snapshot := cached.snapshot
		c.Set("detailTracks:"+path, snapshot)
		return
	}

	files := subtitle.Discover(path)
	audios := subtitle.DiscoverAudio(path)
	raw, _ := scanner.ReadSource(path)
	snapshot := trackSnapshot{files: files, audios: audios}
	// raw 同时是内容指纹的一部分，避免 STRM 内容改动但 size/mtime 未变的极端情形误用旧流。
	hash := sha256.New()
	hash.Write([]byte(fingerprintKey))
	hash.Write([]byte("\nraw:" + raw + "\n"))
	if file, ok := loadMediaInfo(path, raw); ok {
		if info, err := infoFromMediaInfo(file); err == nil {
			snapshot.streams, snapshot.size, snapshot.duration, snapshot.probed = buildStreams(streamDetailsFromProbe(info)), info.SizeBytes, info.DurationSeconds, true
		}
	}
	snapshot.tag = fmt.Sprintf("%x", hash.Sum(nil))
	cachedTag := snapshot.tag
	detailTrackCache.Lock()
	if len(detailTrackCache.entries) >= detailTrackCacheMax*2 {
		// 超过两倍容量时先清理超过 30 分钟的旧条目，再按容量兜底截断。
		cutoff := time.Now().Add(-30 * time.Minute)
		for key, entry := range detailTrackCache.entries {
			if entry.createdAt.Before(cutoff) {
				delete(detailTrackCache.entries, key)
			}
		}
		for key := range detailTrackCache.entries {
			if len(detailTrackCache.entries) < detailTrackCacheMax {
				break
			}
			delete(detailTrackCache.entries, key)
		}
	}
	detailTrackCache.entries[path] = detailTrackCacheEntry{fingerprint: fingerprintKey, tag: cachedTag, snapshot: snapshot, createdAt: time.Now()}
	detailTrackCache.Unlock()
	c.Set("detailTracks:"+path, snapshot)
}

// enableDetailTracksUncached 在注入自定义字幕发现函数时按原方式直接计算轨道快照。
// c 为请求上下文，movie 为影片，path 为媒体源路径，ffmpegEnabled 为转码开关；无返回值。
func (a *App) enableDetailTracksUncached(c *gin.Context, movie store.Movie, path string, ffmpegEnabled bool) {
	discover := a.discoverSubtitles
	if discover == nil {
		discover = subtitle.Discover
	}
	files := discover(path)
	audios := subtitle.DiscoverAudio(path)
	hash := sha256.New()
	raw, _ := scanner.ReadSource(path)
	fmt.Fprintf(hash, "%s %t %x\n", raw, ffmpegEnabled, a.subtitleSigningKey)
	snapshot := trackSnapshot{files: files, audios: audios}
	if info, err := os.Stat(movie.NFOPath); err == nil {
		fmt.Fprintln(hash, info.Size(), info.ModTime().UnixNano())
	}
	if file, ok := loadMediaInfo(path, raw); ok {
		if info, err := infoFromMediaInfo(file); err == nil {
			snapshot.streams, snapshot.size, snapshot.duration, snapshot.probed = buildStreams(streamDetailsFromProbe(info)), info.SizeBytes, info.DurationSeconds, true
			hash.Write(file.FFProbe)
		}
	}
	for _, file := range append(append([]subtitle.File{}, files...), audios...) {
		fmt.Fprintln(hash, file.Name)
		if info, err := os.Stat(file.Path); err == nil {
			fmt.Fprintln(hash, info.Size(), info.ModTime().UnixNano())
		}
	}
	snapshot.tag = fmt.Sprintf("%x", hash.Sum(nil))
	c.Set("detailTracks:"+path, snapshot)
}

// trackFingerprintInputs 构建轨道快照的磁盘文件指纹（目录内相关 sidecar 与 NFO 属性）。
// path 为媒体源路径，nfoPath 为 NFO 路径，ffmpegEnabled 影响流展示，
// signingKey 为字幕签名密钥，entries 为 path 所在目录列表（读取失败时为 nil）。返回指纹串。
func trackFingerprintInputs(path, nfoPath string, ffmpegEnabled bool, signingKey []byte, entries []os.DirEntry, entriesErr error) string {
	builder := &strings.Builder{}
	fmt.Fprintf(builder, "%t %x\n", ffmpegEnabled, signingKey)
	if entriesErr == nil {
		videoBase := strings.TrimSuffix(filepath.Base(path), filepath.Ext(path))
		var nfoInfo os.FileInfo
		if nfoPath != "" {
			nfoInfo, _ = os.Stat(nfoPath)
		}
		// NFOPath 与默认 <base>.nfo 相同时复用已收集到的目录项属性，减少一次 stat。
		if nfoInfo != nil {
			fmt.Fprintf(builder, "nfo:%d:%d\n", nfoInfo.Size(), nfoInfo.ModTime().UnixNano())
		} else {
			builder.WriteString("nfo:missing\n")
		}
		if len(entries) > 0 {
			sidecarPath := mediaInfoPathFromEntries(path, entries)
			if info, err := os.Stat(sidecarPath); err == nil {
				fmt.Fprintf(builder, "mi:%s:%d:%d\n", filepath.Base(sidecarPath), info.Size(), info.ModTime().UnixNano())
			} else {
				builder.WriteString("mi:missing\n")
			}
		}
		for _, entry := range entries {
			if entry.IsDir() {
				continue
			}
			name := entry.Name()
			lowerExt := strings.ToLower(filepath.Ext(name))
			isSub := isSubtitleExtension(lowerExt)
			isAudio := isAudioExtension(lowerExt)
			isNFODependency := strings.EqualFold(lowerExt, ".nfo") && nfoInfo == nil && strings.EqualFold(strings.TrimSuffix(name, filepath.Ext(name)), videoBase)
			if !isSub && !isAudio && !isNFODependency {
				continue
			}
			if !isNFODependency {
				// 只关心与当前 STRM 基础名匹配的字幕/音轨，避免无关文件改动使缓存失效。
				if _, ok := subtitle.ParseName(videoBase, name); !ok && isSub {
					continue
				}
			}
			if info, err := entry.Info(); err == nil {
				fmt.Fprintf(builder, "f:%s:%d:%d\n", name, info.Size(), info.ModTime().UnixNano())
			} else {
				fmt.Fprintf(builder, "f:%s:err\n", name)
			}
		}
	} else {
		fmt.Fprintf(builder, "direrr:%v\n", entriesErr)
	}
	return builder.String()
}

var subtitleExtSet = map[string]bool{
	".srt": true, ".ass": true, ".ssa": true, ".vtt": true, ".smi": true, ".sami": true, ".sup": true,
}

var audioExtSet = map[string]bool{
	".mka": true, ".flac": true, ".aac": true, ".ac3": true, ".eac3": true,
	".dts": true, ".m4a": true, ".mp3": true, ".ogg": true, ".opus": true, ".wav": true,
}

// isSubtitleExtension 判断扩展名是否为支持的字幕格式。ext 为已转小写含点扩展名；返回是否支持。
func isSubtitleExtension(ext string) bool { return subtitleExtSet[ext] }

// isAudioExtension 判断扩展名是否为支持的外挂音频格式。ext 为已转小写含点扩展名；返回是否支持。
func isAudioExtension(ext string) bool { return audioExtSet[ext] }

func (a *App) detailSource(source gin.H, movie store.Movie, id, path string, c *gin.Context) gin.H {
	value, enabled := c.Get("detailTracks:" + path)
	if !enabled {
		return source
	}
	snapshot := value.(trackSnapshot)
	if snapshot.size > 0 {
		source["Size"] = snapshot.size
	}
	if snapshot.duration > 0 {
		source["RunTimeTicks"] = snapshot.duration * 10000000
	}
	// Cached NFO maps are immutable; decorate private copies for this response.
	tracks := a.resolveDetailTracks(movie, path, snapshot)
	ffmpegEnabled := a.configSnapshot().FFmpegEnabled
	streams := make([]gin.H, 0, len(tracks))
	for _, track := range tracks {
		stream := track.stream
		if stream["Type"] == "Subtitle" && stream["IsExternal"] != true && stream["ContainerIndexKnown"] == true && ffmpegEnabled {
			index, _ := stream["Index"].(int)
			if stream["IsTextSubtitleStream"] == true {
				stream["SupportsExternalStream"] = true
				stream["DeliveryMethod"], stream["DeliveryFormat"] = "External", "vtt"
				stream["DeliveryUrl"] = a.subtitleURL(id, source["Id"].(string), index, "vtt", snapshot.tag)
			}
		}
		if stream["Type"] == "Subtitle" && track.file != nil {
			stream["DeliveryUrl"] = a.subtitleURL(id, source["Id"].(string), stream["Index"].(int), track.file.Codec, snapshot.tag)
		}
		streams = append(streams, stream)
	}
	// 精确计算默认音轨与默认字幕轨（外挂轨排在容器轨之后，需完整扫描一遍）。
	defaultAudio := -1
	defaultSubtitle := -1
	for _, stream := range streams {
		if stream["Type"] == "Audio" && stream["IsExternal"] != true && (defaultAudio == -1 || stream["IsDefault"] == true) {
			defaultAudio = stream["Index"].(int)
			if stream["IsDefault"] == true {
				break
			}
		}
	}
	for _, stream := range streams {
		if stream["Type"] == "Subtitle" && stream["IsDefault"] == true {
			if defaultSubtitle == -1 || stream["IsExternal"] == true {
				defaultSubtitle = stream["Index"].(int)
			}
			if stream["IsExternal"] == true {
				break
			}
		}
	}
	source["MediaStreams"] = streams
	source["DefaultAudioStreamIndex"] = defaultAudio
	source["DefaultSubtitleStreamIndex"] = defaultSubtitle
	source["SupportsAudioSelection"] = ffmpegEnabled
	// Public offsets may shift when files or metadata change; discard saved choices.
	source["TrackRevision"] = snapshot.tag
	return source
}

type resolvedTrack struct {
	stream gin.H
	file   *subtitle.File
}

// One ordering for metadata, subtitle delivery and audio processing.
func (a *App) resolveDetailTracks(movie store.Movie, path string, snapshot trackSnapshot) []resolvedTrack {
	streams := snapshot.streams
	if streams == nil {
		raw, _ := scanner.ReadSource(path)
		streams = a.currentPlaybackStreams(movie, path, raw)
	}
	tracks := make([]resolvedTrack, 0, len(streams)+len(snapshot.audios)+len(snapshot.files))
	for _, stream := range cloneStreams(streams) {
		stream["Index"] = len(tracks)
		tracks = append(tracks, resolvedTrack{stream: stream})
	}
	for i := range snapshot.audios {
		file := snapshot.audios[i]
		tracks = append(tracks, resolvedTrack{file: &snapshot.audios[i], stream: gin.H{"Type": "Audio", "Index": len(tracks), "Language": file.Language,
			"DisplayTitle": firstNonEmpty(file.Title, displayLanguage(file.Language), file.Name), "IsExternal": true,
			"IsDefault": file.Default, "IsForced": false, "IsTextSubtitleStream": false, "SupportsExternalStream": false,
			"ContainerIndexKnown": true, "Protocol": "File"}})
	}
	for i := range snapshot.files {
		file := snapshot.files[i]
		format := file.Codec
		title := firstNonEmpty(file.Title, displayLanguage(file.Language), file.Language, file.Name)
		tracks = append(tracks, resolvedTrack{file: &snapshot.files[i], stream: gin.H{
			"Type": "Subtitle", "Index": len(tracks), "Codec": file.Codec, "Language": file.Language,
			"Title": file.Title, "DisplayTitle": title, "DisplayLanguage": displayLanguage(file.Language),
			"IsExternal": true, "IsDefault": file.Default, "IsForced": file.Forced,
			"IsHearingImpaired": file.HearingImpaired, "IsTextSubtitleStream": subtitle.IsText(file.Codec),
			"SupportsExternalStream": true, "Protocol": "File", "DeliveryMethod": "External",
			"DeliveryFormat": format,
		}})
	}
	return tracks
}

func cloneStreams(streams []gin.H) []gin.H {
	out := make([]gin.H, len(streams))
	for i, stream := range streams {
		out[i] = gin.H{}
		for key, value := range stream {
			out[i][key] = value
		}
	}
	return out
}

// Never apply indexes from a different segment or a replaced remote source.
// Saved raw JSON can upgrade the projection without another network probe.
func (a *App) currentPlaybackStreams(movie store.Movie, path, raw string) []gin.H {
	if file, ok := loadMediaInfo(path, raw); ok {
		if info, err := infoFromMediaInfo(file); err == nil {
			return buildStreams(streamDetailsFromProbe(info))
		}
	}
	if state := nfoProbeState(movie.NFOPath); state.URL != "" && state.URL != raw {
		return genericVideoStream()
	}
	streams, _ := a.streamsFor(movie, path)
	if path != movie.SourcePath {
		streams = cloneStreams(streams)
		for _, stream := range streams {
			stream["ContainerIndexKnown"] = false
			delete(stream, "ContainerIndex")
		}
	}
	return streams
}

func (a *App) subtitleSignature(id, source, index, revision, expires string) []byte {
	hash := hmac.New(sha256.New, a.subtitleSigningKey[:])
	fmt.Fprintf(hash, "%d\n%s\n%s\n%s\n%s\n%s", a.db.UserID(), id, source, index, revision, expires)
	return hash.Sum(nil)
}

// subtitleURL 生成带 HMAC 签名和过期时间的字幕直链。
// id 为影片 ID，source 为 MediaSource ID，index 为轨道下标，format 为输出格式，revision 为轨道版本标签。
// expires 量化到下一个 5 分钟边界再加 5 分钟（窗口内 URL 完全稳定，有效期 5–10 分钟），
// validSubtitleSignature 的 expires > now 校验与 HMAC 校验保持不变。
func (a *App) subtitleURL(id, source string, index int, format, revision string) string {
	expires := strconv.FormatInt(time.Now().Truncate(5*time.Minute).Add(10*time.Minute).Unix(), 10)
	query := url.Values{"SubtitleUserId": {strconv.FormatInt(a.db.UserID(), 10)}, "revision": {revision}, "expires": {expires}, "SubtitleToken": {hex.EncodeToString(a.subtitleSignature(id, source, strconv.Itoa(index), revision, expires))}}
	return "/Videos/" + url.PathEscape(id) + "/" + url.PathEscape(source) + "/Subtitles/" + strconv.Itoa(index) + "/Stream." + format + "?" + query.Encode()
}

func (a *App) validSubtitleSignature(c *gin.Context) bool {
	expires, err := strconv.ParseInt(c.Query("expires"), 10, 64)
	if err != nil || expires <= time.Now().Unix() {
		return false
	}
	provided, err := hex.DecodeString(c.Query("SubtitleToken"))
	return err == nil && hmac.Equal(provided, a.subtitleSignature(c.Param("id"), c.Param("source"), c.Param("index"), c.Query("revision"), c.Query("expires")))
}

// subtitleStream serves a subtitle track belonging to the explicitly selected media source.
// c provides item, source, track, output-format, and signed or session authentication parameters.
// It writes subtitle bytes or an HTTP error when the source, track, or capability is invalid.
func (a *App) subtitleStream(c *gin.Context) {
	authenticated := a.authOK(c)
	if authenticated {
		a = a.forRequest(c)
	} else {
		id, err := strconv.ParseInt(c.Query("SubtitleUserId"), 10, 64)
		user, e := a.db.User(id)
		if err != nil || e != nil || user.Disabled {
			c.Status(401)
			return
		}
		a = &App{appState: a.appState, db: a.db.ForUser(id)}
	}
	if !authenticated && !a.validSubtitleSignature(c) {
		c.AbortWithStatusJSON(401, gin.H{"error": "unauthorized"})
		return
	}
	if !a.validQueryUser(c) || !a.canAccessItem(c.Param("id")) {
		c.Status(404)
		return
	}
	if ticks := c.Param("ticks"); ticks != "" {
		if value, err := strconv.ParseInt(ticks, 10, 64); err != nil || value < 0 {
			c.Status(400)
			return
		}
	}
	movie, path, _, ok := a.resolveSelectedPlaybackTarget(c.Param("id"), c.Param("source"))
	if !ok || !movie.IsVisible() {
		c.Status(404)
		return
	}
	index, err := strconv.Atoi(c.Param("index"))
	if err != nil || index < 0 {
		c.Status(400)
		return
	}
	format := subtitle.NormalizeFormat(c.Param("format"))
	if format != "srt" && format != "vtt" && format != "ass" && format != "ssa" && format != "sup" && format != "smi" {
		c.Status(400)
		return
	}
	a.enableDetailTracks(c, movie, path)
	snapshot, _ := c.Get("detailTracks:" + path)
	if snapshot == nil {
		c.Status(404)
		return
	}
	if !authenticated && c.Query("revision") != snapshot.(trackSnapshot).tag {
		c.Status(404)
		return
	}
	tracks := a.resolveDetailTracks(movie, path, snapshot.(trackSnapshot))
	for _, track := range tracks {
		stream := track.stream
		if stream["Index"] != index || stream["Type"] != "Subtitle" {
			continue
		}
		if track.file == nil {
			if stream["IsExternal"] != true && stream["IsTextSubtitleStream"] == true && stream["ContainerIndexKnown"] == true {
				raw, err := scanner.ReadSource(path)
				if err != nil || !scanner.ValidHTTP(raw) {
					c.Status(404)
					return
				}
				// Keep full source timestamps for both URL variants, including seeks.
				a.extractSubtitle(c, raw, stream["ContainerIndex"].(int), format)
				return
			}
			break
		}
		file := track.file
		data, err := readSubtitleFile(path, file.Path)
		if err != nil {
			c.JSON(404, gin.H{"error": "字幕文件不可用"})
			return
		}
		if !subtitle.IsText(file.Codec) {
			if format != file.Codec {
				c.JSON(415, gin.H{"error": "图形字幕不支持文本转换"})
				return
			}
		} else {
			data, err = subtitle.Convert(data, file.Codec, format)
			if err != nil {
				c.JSON(415, gin.H{"error": err.Error()})
				return
			}
		}
		c.Header("X-Content-Type-Options", "nosniff")
		c.Data(200, subtitle.MIME(format), data)
		return
	}
	c.Status(404)
}

// Resolve symlinks as well as names, then limit bytes before conversion.
func readSubtitleFile(mediaPath, path string) ([]byte, error) {
	return subtitle.ReadLocal(mediaPath, path)
}

func streamSelection(c *gin.Context, key string) (int, bool, error) {
	for name, values := range c.Request.URL.Query() {
		if strings.EqualFold(name, key) && len(values) > 0 {
			value, err := strconv.Atoi(values[0])
			return value, true, err
		}
	}
	return -1, false, nil
}
