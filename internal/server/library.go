package server

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gin-gonic/gin"

	"emby-go/internal/actorassets"
	"emby-go/internal/avatar"
	"emby-go/internal/imageutil"
	"emby-go/internal/store"
)

// settingAvatarsDir 演员头像目录的设置键；未设置时用 <db 同级>/avatars（需求 A4 #20）。
const settingAvatarsDir = "scrape.avatars_dir"

// avatarsDir 返回头像本地副本目录：设置项优先，否则与数据库文件同级。
func (a *App) avatarsDir() string {
	if dir, err := a.db.Setting(settingAvatarsDir); err == nil && strings.TrimSpace(dir) != "" {
		return strings.TrimSpace(dir)
	}
	return avatar.DefaultDir(a.configSnapshot().DBPath)
}

func (a *App) actorAssets() *actorassets.Store {
	cfg := a.configSnapshot()
	_ = cfg.ResolveStorage()
	return actorassets.New(cfg.ActorsDir)
}

// personAvatar 返回演员本地头像副本的路径与内容标识。
// 只有在「索引里有该演员」且「本地副本确实存在」时才返回；否则返回空串，
// 调用方回退到既有的「参演影片海报」占位行为。
//
// 走进程内短缓存：头像网格是「一个演员一张图」，逐张查库 + stat 在单连接
// SQLite 下会串行排队。命中的是查库结果而不是文件内容，文件被替换时
// tag（mtime）随之变化，客户端仍会取到新图。
func (a *App) personAvatar(name string) (string, string) {
	name = strings.TrimSpace(name)
	if name == "" {
		return "", ""
	}
	key := "av:" + a.db.ActorVersion() + ":" + name
	if raw, ok := a.imgMeta.Get(key); ok {
		path, tag, _ := strings.Cut(string(raw), "\n")
		return path, tag
	}
	path, tag := a.loadPersonAvatar(name)
	ttl := 5 * time.Minute
	if path == "" {
		// 负缓存：头像任务可能刚写入，别把「还没有」记太久。
		ttl = 30 * time.Second
	}
	a.imgMeta.Set(key, []byte(path+"\n"+tag), ttl)
	return path, tag
}

func (a *App) loadPersonAvatar(name string) (string, string) {
	actor, err := a.db.ActorAvatar(name)
	if err != nil || actor.Name == "" {
		return "", ""
	}
	if path, tag, err := a.actorAssets().Resolve(actor.Name); err == nil {
		return path, tag
	}
	path := avatar.Path(a.avatarsDir(), actor.Name)
	if info, err := os.Stat(path); err != nil || info.IsDir() {
		return "", ""
	}
	tag := actor.AvatarTag
	if tag == "" {
		// 索引里没记标识（如头像文件由外部直接放入）时按文件 mtime 兜底。
		tag = a.posterTag(path)
	}
	return path, tag
}

// entityPosterPath 返回某实体（Genre/Tag/Studio/Person）的代表性海报路径（带短缓存）。
//
// 缓存走进程内而不是 Redis：实体网格一页就是上百个实体，一个实体一次 Redis GET
// 意味着一个请求上百次网络往返。结果只依赖库内容，本进程缓存即可。
func (a *App) entityPosterPath(kind, name string) string {
	key := "ep:" + a.cacheScope(0) + ":" + kind + ":" + name
	if raw, ok := a.imgMeta.Get(key); ok {
		return string(raw)
	}
	p, err := a.db.EntityPoster(kind, name, 0, "")
	if err != nil {
		p = ""
	}
	p = a.artReference(p, false)
	a.imgMeta.Set(key, []byte(p), 5*time.Minute)
	return p
}

// entityKind 解析 “genre:<base64url>” 这类虚拟实体 id 为规范实体类型与名称。
// 名称 base64url 编码是为了放进 URL 路径时不含 / ? # 等破坏路径的字符。
func entityKind(rawID string) (kind, name string, ok bool) {
	index := strings.IndexByte(rawID, ':')
	if index <= 0 || index == len(rawID)-1 {
		return "", "", false
	}
	switch strings.ToLower(rawID[:index]) {
	case "genre":
		kind = "Genre"
	case "tag":
		kind = "Tag"
	case "studio":
		kind = "Studio"
	case "person":
		kind = "Person"
	default:
		return "", "", false
	}
	encoded := rawID[index+1:]
	if decoded, err := base64.RawURLEncoding.DecodeString(encoded); err == nil {
		return kind, string(decoded), true
	}
	// 兼容旧明文 id（如 genre:Drama）。
	return kind, encoded, true
}

// 合集媒体库（CollectionType=boxsets）在 Views 中使用的固定 Id。
const boxsetViewID = "boxsets"

// 媒体库对外 id = libraryIDBase + 内部库 id。
// 影片 id 是自增小整数，两者相加后永不冲突（对齐 Emby 全局唯一 item id），
// 这样 /Items/{库id}/Images/Primary 能稳定取到库封面而不是撞上同名影片。
const libraryIDBase int64 = 1_000_000_000_000

func externalLibraryID(id int64) string { return strconv.FormatInt(libraryIDBase+id, 10) }

// parseLibraryExternal 判断一个数值 id 是否落在媒体库外部 id 区间；命中返回内部库 id。
// 区间外的数值视为普通影片/旧内部库 id（兼容旧客户端把库 id 直接当 ParentId）。
func parseLibraryExternal(num int64) (int64, bool) {
	if num >= libraryIDBase {
		return num - libraryIDBase, true
	}
	return num, false
}

// boxsetID / parseBoxsetID：单个合集的复合 Id（boxset:<base64(name)>）。
func boxsetID(name string) string {
	return "boxset:" + base64.RawURLEncoding.EncodeToString([]byte(name))
}
func parseBoxsetID(raw string) (string, bool) {
	const prefix = "boxset:"
	if !strings.HasPrefix(raw, prefix) || len(raw) == len(prefix) {
		return "", false
	}
	encoded := raw[len(prefix):]
	if name, err := base64.RawURLEncoding.DecodeString(encoded); err == nil {
		return string(name), true
	}
	return encoded, true // 兼容旧明文 id
}

// parseParentScope 把 ParentId 参数解析为 (媒体库id, 合集作用域)。
// collection：""=不限；"*"=任意合集成员（合集媒体库上下文）；其它=具体合集名。
func parseParentScope(parent string) (int64, string) {
	parent = strings.TrimSpace(parent)
	if parent == "" || parent == "0" {
		return 0, ""
	}
	if id, err := strconv.ParseInt(parent, 10, 64); err == nil {
		internal, _ := parseLibraryExternal(id)
		return internal, ""
	}
	if parent == boxsetViewID {
		return 0, "*"
	}
	if name, ok := parseBoxsetID(parent); ok {
		return 0, name
	}
	return 0, ""
}

// artRatio 依图像文件基础名估算主视觉纵横比：宽图(16:9) vs 海报(2:3)。
// 没有真实解码尺寸时用这个近似值，客户端据此决定卡片比例。
func artRatio(path string) float64 {
	base := strings.ToLower(filepath.Base(path))
	if strings.Contains(base, "fanart") || strings.Contains(base, "backdrop") || strings.Contains(base, "landscape") {
		return 16.0 / 9.0
	}
	return 2.0 / 3.0
}

// posterTag combines mtime and explicit disk invalidation so preserved timestamps
// still change client ImageTags and conditional-request validators.
// 结果做进程内短缓存，避免列表/图片请求对（可能较慢的）媒体盘反复 stat。
func (a *App) posterTag(path string) string {
	now := time.Now()
	version := a.diskVersion(path)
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

const (
	tagCacheLimit = 8192
	tagCacheSlack = tagCacheLimit / 4
)

// pruneTagsLocked bounds historical paths without scanning the map on each
// insert. Eviction only causes another stat; disk versions remain authoritative.
// The caller holds tagMu. Hits never enter this sweep.
func (a *App) pruneTagsLocked(now time.Time) {
	if len(a.tags) <= tagCacheLimit+tagCacheSlack {
		return
	}
	for path, entry := range a.tags {
		ttl := 5 * time.Minute
		if entry.neg {
			ttl = 30 * time.Second
		}
		if now.Sub(entry.ts) >= ttl {
			delete(a.tags, path)
		}
	}
	for path := range a.tags {
		if len(a.tags) <= tagCacheLimit {
			break
		}
		delete(a.tags, path)
	}
}

// invalidateImageTag 立即失效指定图片路径的 tag 缓存。
//
// posterTag 是 5 分钟进程内缓存，响应缓存失效不会自动清除它；
// 覆盖同名图片（上传海报、写入演员头像）后若不显式失效，
// 客户端会拿着旧的 ImageTag 继续显示旧图，最长 5 分钟。
func (a *App) invalidateImageTag(paths ...string) { a.invalidateDiskPaths(paths, false) }

// invalidateNFOStreams 失效指定 NFO 的流信息缓存（刮削/编辑改写 NFO 后调用）。
// 单条写入必须精确失效，否则详情抽屉
// 与 PlaybackInfo 会继续返回旧参数。
func (a *App) invalidateNFOStreams(nfoPaths ...string) {
	for _, path := range nfoPaths {
		a.dropNFOCache(path)
	}
}

// dropNFOCache 丢弃某个 NFO 的缓存条目并失效它的 mtime tag。
// 只删条目还不够：条目命中要求 tag 与磁盘一致，tag 缓存若还是旧值，
// 下一次请求会拿旧 tag 去匹配（虽然版本号已经变了，但显式失效更直白）。
// 两个锁不嵌套获取，避免与 nfoEntry 的取锁顺序相左。
func (a *App) dropNFOCache(nfoPath string) {
	key := cachePathKey(nfoPath)
	a.nfoMu.Lock()
	a.nfos.deleteMatching(func(path string) bool { return cachePathKey(path) == key })
	a.nfoMu.Unlock()
	a.invalidateImageTag(nfoPath) // a.tags 是同一张 tag 缓存，图片与 NFO 共用
}

// libraryCoverPath 返回媒体库封面路径：优先库根目录自带的 poster/folder/cover/default 图片
// （webp/jpg/jpeg/png 均可），没有则借用库内最近入库影片的代表图（宽图优先）。
// 解析要多次 stat 媒体盘并可能回查库，按库版本号缓存（空结果同样缓存）。
func (a *App) libraryCoverPath(l store.Library) string {
	key := "libcover:" + a.cacheScope(l.ID)
	data, err := a.cache.Load(a.rootCtx, key, 5*time.Minute, func() ([]byte, error) {
		path := ""
		for _, root := range l.DirectoryPaths() {
			path = imageutil.FindPoster(root)
			if path != "" {
				break
			}
		}
		if path == "" {
			var err error
			path, err = a.db.RepresentativeArt(l.ID)
			if err != nil {
				return nil, err
			}
			path = a.artReference(path, true)
		}
		return []byte(path), nil
	})
	if err != nil {
		return ""
	}
	return string(data)
}

// libraryCoverPathByID 按库内部 id 解析封面；库不存在返回空串。
func (a *App) libraryCoverPathByID(libraryID int64) string {
	l, err := a.db.Library(libraryID)
	if err != nil {
		return ""
	}
	return a.libraryCoverPath(l)
}

// coverRatio 优先返回图片真实宽高比（webp/jpg/png 均可读），失败再按文件名猜测。
func coverRatio(path string) float64 {
	if ratio := imageutil.AspectRatio(path); ratio > 0 {
		return ratio
	}
	return artRatio(path)
}

// cachedCoverRatio 与 coverRatio 相同，但结果按「路径 + 文件 tag」缓存。
// 真实比例要读图片头解码，而 Views 每次请求都会问一遍每个库的封面比例；
// tag 进 key 保证图片被替换后比例会重新算。
func (a *App) cachedCoverRatio(path string) float64 {
	if path == "" {
		return 0
	}
	key := "ar:" + path + ":" + a.posterTag(path) + ":v" + strconv.FormatUint(a.diskVersion(path), 10)
	if raw, ok := a.imgMeta.Get(key); ok {
		if ratio, err := strconv.ParseFloat(string(raw), 64); err == nil {
			return ratio
		}
	}
	ratio := coverRatio(path)
	a.imgMeta.Set(key, []byte(strconv.FormatFloat(ratio, 'f', 6, 64)), 30*time.Minute)
	return ratio
}

// cachedUnplayed 未播数量（Views 每次都统计，按库 + 全局版本号缓存）。
// 版本号一变（扫描/刮削/标记已看）自动失效，TTL 再兜一层。
func (a *App) cachedUnplayed(libraryID int64) int {
	key := "unplayed:" + a.cacheScope(libraryID) + ":" + strconv.FormatInt(libraryID, 10)
	if raw, ok := a.imgMeta.Get(key); ok {
		if count, err := strconv.Atoi(string(raw)); err == nil {
			return count
		}
	}
	count, err := a.db.UnplayedInLibrary(libraryID)
	if err != nil {
		return 0
	}
	a.imgMeta.Set(key, []byte(strconv.Itoa(count)), 30*time.Second)
	return count
}

// 合集最低影片数（设置键 collection.min_movies）：
// NFO <set> 指向的影片少于这个数量时不算合集——只有一部影片的「合集」
// 在客户端里只是一个多余的文件夹。默认 2。
const (
	settingCollectionMinMovies = "collection.min_movies"
	defaultCollectionMinMovies = 2
)

// collectionMinMovies 读取合集最低影片数：单行主键读取（此前每次全表 SELECT settings）。
func (a *App) collectionMinMovies() int {
	value, err := a.db.Setting(settingCollectionMinMovies)
	if err != nil || strings.TrimSpace(value) == "" {
		return defaultCollectionMinMovies
	}
	minMovies := settingInt(map[string]string{settingCollectionMinMovies: value}, settingCollectionMinMovies, defaultCollectionMinMovies)
	if minMovies < 1 {
		return defaultCollectionMinMovies
	}
	return minMovies
}

// cachedCollections shares the media and access versions used by browsing.
func (a *App) cachedCollections() []string {
	minMovies := a.collectionMinMovies()
	key := "collections:" + a.cacheScope(0) + ":" + strconv.Itoa(minMovies)
	if raw, ok := a.imgMeta.Get(key); ok {
		var names []string
		if json.Unmarshal(raw, &names) == nil {
			return names
		}
	}
	names, err := a.db.Collections(minMovies)
	if err != nil {
		return nil
	}
	if raw, err := json.Marshal(names); err == nil {
		a.imgMeta.Set(key, raw, 30*time.Second)
	}
	return names
}

func zeroUserData() gin.H {
	return gin.H{"PlaybackPositionTicks": 0, "PlayCount": 0, "IsFavorite": false, "Played": false}
}

// collectionFolderDTO 把内部媒体库渲染为 Emby 的 CollectionFolder（电影库）BaseItemDto。
// Id 用外部命名空间（libraryIDBase+内部id），与影片 id 全局不冲突。
func (a *App) collectionFolderDTO(l store.Library) gin.H {
	if l.SourceType == store.SourceR18 {
		return a.r18CollectionDTO(l)
	}
	unplayed := a.cachedUnplayed(l.ID)
	item := gin.H{
		"Id":                   externalLibraryID(l.ID),
		"Name":                 l.Name,
		"Type":                 "CollectionFolder",
		"CollectionType":       l.CollectionType(),
		"ServerId":             a.serverID,
		"DisplayPreferencesId": strconv.FormatInt(l.ID, 10),
		"IsFolder":             true,
		"BackdropImageTags":    []string{},
		"UserData": gin.H{
			"UnplayedItemCount": unplayed, "PlaybackPositionTicks": 0,
			"IsFavorite": false, "Played": false,
		},
	}
	if l.CollectionType() == "" {
		delete(item, "CollectionType")
	}
	if cover := a.libraryCoverPath(l); cover != "" {
		item["ImageTags"] = gin.H{"Primary": a.posterTag(cover)}
		item["PrimaryImageAspectRatio"] = a.cachedCoverRatio(cover)
	}
	return item
}

// boxsetFolderDTO 返回「合集」媒体库文件夹项（Views / 详情共用）。
func (a *App) boxsetFolderDTO(collections []string) gin.H {
	item := gin.H{
		"Id": boxsetViewID, "Name": "合集", "Type": "CollectionFolder",
		"CollectionType": "boxsets", "ServerId": a.serverID,
		"DisplayPreferencesId": boxsetViewID, "IsFolder": true,
		"BackdropImageTags": []string{},
		"UserData":          gin.H{"UnplayedItemCount": len(collections), "PlaybackPositionTicks": 0, "IsFavorite": false, "Played": false},
	}
	for _, name := range collections {
		if reference, _ := a.db.CollectionPoster(name); reference != "" {
			poster := a.artReference(reference, false)
			if poster == "" {
				continue
			}
			item["ImageTags"] = gin.H{"Primary": a.posterTag(poster)}
			item["PrimaryImageAspectRatio"] = artRatio(poster)
			break
		}
	}
	return item
}

// boxsetItemDTO 返回单个合集（BoxSet）的 BaseItemDto。
// 影片数不足最低阈值的合集视为不存在，返回 nil（调用方回 404）——
// 否则客户端仍能通过旧 id 直接翻开一个列表里已经看不到的合集。
func (a *App) boxsetItemDTO(name string) gin.H {
	count, genres, _ := a.db.CollectionSummary(name)
	if count < a.collectionMinMovies() {
		return nil
	}
	poster, _ := a.db.CollectionPoster(name)
	return a.boxsetItemFrom(name, store.CollectionStat{Count: count, Poster: poster, Genres: genres})
}

// boxsetItemFrom 用已取回的聚合信息渲染 BoxSet DTO（列表页批量取数时复用）。
func (a *App) boxsetItemFrom(name string, stat store.CollectionStat) gin.H {
	item := gin.H{
		"Id": boxsetID(name), "Name": name, "Type": "BoxSet", "IsFolder": true,
		"ServerId": a.serverID, "ChildCount": stat.Count,
		"BackdropImageTags": []string{},
		"UserData":          a.itemUserData(boxsetID(name)),
	}
	if poster := a.artReference(stat.Poster, false); poster != "" {
		item["ImageTags"] = gin.H{"Primary": a.posterTag(poster)}
		item["PrimaryImageAspectRatio"] = artRatio(poster)
	}
	if len(stat.Genres) > 0 {
		sort.Strings(stat.Genres)
		item["Genres"] = stat.Genres
		item["GenreItems"] = nameObjects("Genre", stat.Genres)
	}
	return item
}

// counts 处理 GET /Items/Counts：10s 进程内响应缓存避免客户端轮询时反复全量拉取剧集行。
func (a *App) counts(c *gin.Context) {
	key := "items:counts:" + a.cacheScope(0) + ":user:" + a.db.UserDataVersion()
	if raw, ok := a.imgMeta.Get(key); ok {
		c.Data(http.StatusOK, "application/json", raw)
		return
	}
	_, total, err := a.db.SearchFiltered(0, "", "", "", false, "title", false, 1, 0)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	collections := a.cachedCollections()
	series := map[string]bool{}
	episodeIDs := map[int64]bool{}
	localEpisodes, err := a.db.TVEpisodes(0, "")
	if err != nil {
		c.JSON(500, gin.H{"error": err.Error()})
		return
	}
	for _, m := range localEpisodes {
		if !episodeIDs[m.ID] {
			series[store.TVSeriesID(m.LibraryID, m.Television.SeriesPath)] = true
		}
		episodeIDs[m.ID] = true
	}
	episodeCount := len(episodeIDs)
	body, err := json.Marshal(gin.H{
		"MovieCount": total - episodeCount, "SeriesCount": len(series), "EpisodeCount": episodeCount, "GameCount": 0,
		"ArtistCount": 0, "ProgramCount": 0, "GameSystemCount": 0, "TrailerCount": 0,
		"SongCount": 0, "AlbumCount": 0, "MusicVideoCount": 0, "BoxSetCount": len(collections),
		"BookCount": 0, "ItemCount": 0,
	})
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	a.imgMeta.Set(key, body, 10*time.Second)
	c.Data(http.StatusOK, "application/json", body)
}

// genres 处理 GET /Genres（库内流派实体列表，可按媒体库/合集范围过滤）。
func (a *App) genres(c *gin.Context) {
	a.catalogList(c, "Genre")
}

func (a *App) resume(c *gin.Context) {
	if !a.validUser(c) {
		return
	}
	start, _ := strconv.Atoi(c.DefaultQuery("StartIndex", "0"))
	limit, _ := strconv.Atoi(c.DefaultQuery("Limit", "30"))
	if start < 0 {
		start = 0
	}
	if limit < 1 || limit > 1000 {
		limit = 30
	}
	libraryID, _ := parseParentScope(c.Query("ParentId"))
	types := c.Query("IncludeItemTypes")
	key := responseKey("resume", a.cacheScope(libraryID), a.db.UserDataVersion(), libraryID, types, start, limit)
	a.cachedResponseContext(c, key, 15*time.Second, func(context.Context) ([]byte, error) {
		movies, total, err := a.db.ResumedScoped(libraryID, splitQueryTypes(types), limit, start)
		if err != nil {
			return nil, err
		}
		dataMap, _ := a.db.DataFor(movieIDs(movies))
		actorMap, _ := a.db.ActorsFor(movieIDs(movies))
		items := make([]gin.H, 0, len(movies))
		for _, movie := range movies {
			item := a.embyItemActors(movie, dataMap[movie.ID], actorMap[movie.ID], true)
			items = append(items, item)
		}
		return json.Marshal(gin.H{"Items": items, "TotalRecordCount": total, "StartIndex": start})
	})
}

// nextUp returns the next playable main episode from a started series.
func (a *App) nextUp(c *gin.Context) {
	if c.Param("uid") != "" && !a.validUser(c) {
		return
	}
	if !a.validQueryUser(c) {
		c.JSON(http.StatusNotFound, gin.H{"error": "user not found"})
		return
	}
	if a.televisionNextUp(c) {
		return
	}
	a.emptyItems(c)
}

// similar 返回与当前影片共享 流派/标签/制片商 的近似影片。
func (a *App) similar(c *gin.Context) {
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
	limit, _ := strconv.Atoi(c.DefaultQuery("Limit", "12"))
	if limit < 1 || limit > 50 {
		limit = 12
	}
	simKey := responseKey("similar", a.cacheScope(0), id, limit)
	a.cachedResponse(c, simKey, 20*time.Second, func() ([]byte, error) {
		src, err := a.db.Movie(id)
		if err != nil {
			return nil, err
		}
		if !src.IsVisible() {
			return nil, sql.ErrNoRows
		}
		// 候选与特征重合度打分都在 SQL 的倒排表上完成（类型/标签/厂商/导演/演员/系列）。
		candidates, err := a.db.SimilarCandidates(src, similarPoolSize(limit))
		if err != nil {
			return nil, err
		}
		candidateIDs := make([]int64, 0, len(candidates))
		for _, item := range candidates {
			candidateIDs = append(candidateIDs, item.ID)
		}
		movies, err := a.db.MoviesByIDs(candidateIDs)
		if err != nil {
			return nil, err
		}

		type scored struct {
			movie store.Movie
			score int
		}
		results := make([]scored, 0, len(candidates))
		for _, item := range candidates {
			movie, ok := movies[item.ID]
			if !ok {
				continue
			}
			// 倒排分 + 非精确信号（分级/年份/番号前缀）；与 Emby 口径一致，总分 > 2 才算相似。
			score := item.Score + similarBonus(src, movie)
			if score > 2 {
				results = append(results, scored{movie: movie, score: score})
			}
		}
		sort.Slice(results, func(i, j int) bool {
			if results[i].score != results[j].score {
				return results[i].score > results[j].score
			}
			return results[i].movie.Title < results[j].movie.Title
		})
		if len(results) > limit {
			results = results[:limit]
		}
		ids := make([]int64, 0, len(results))
		for _, r := range results {
			ids = append(ids, r.movie.ID)
		}
		dataMap, err := a.db.DataFor(ids)
		if err != nil {
			return nil, err
		}
		actorMap, err := a.db.ActorsFor(ids)
		if err != nil {
			return nil, err
		}
		out := make([]gin.H, 0, len(results))
		for _, r := range results {
			out = append(out, a.embyItemActors(r.movie, dataMap[r.movie.ID], actorMap[r.movie.ID], true))
		}
		return json.Marshal(gin.H{"Items": out, "TotalRecordCount": len(out), "StartIndex": 0})
	})
}

// similarPoolSize 候选池大小：最终只要 limit 条，但年份/番号前缀这类加分只在候选内部
// 排序，取松一点避免它们把本该入选的片子挤出池子。
func similarPoolSize(limit int) int {
	pool := limit * 6
	if pool < 60 {
		pool = 60
	}
	if pool > 400 {
		pool = 400
	}
	return pool
}

// similarBonus 非倒排信号的分值，沿用 Emby 3.5.2 的权重：
// 同分级 +10；年代差 <5 年 +4、<10 年 +2；番号前缀相同（≥2 个字母，如 ABF）+4。
//
// 这些信号要么全库恒定（分级），要么过于宽泛（前缀），所以只用来在候选内部微调排序，
// 不参与倒排候选的召回——否则「只有分级相同」的影片会全部涌进相似列表。
func similarBonus(x, y store.Movie) int {
	score := 0
	if x.OfficialRating != "" && x.OfficialRating == y.OfficialRating {
		score += 10
	}
	if x.Year > 0 && y.Year > 0 {
		diff := x.Year - y.Year
		if diff < 0 {
			diff = -diff
		}
		switch {
		case diff < 5:
			score += 4
		case diff < 10:
			score += 2
		}
	}
	if prefix := numberPrefix(x.Number); prefix != "" && prefix == numberPrefix(y.Number) {
		score += 4
	}
	return score
}

// numberPrefix 取番号开头的字母前缀（AFB-018 → ABF）；不足 2 个字母时返回空串
// （T28-036 这类系列名自带数字的番号，单字母前缀太宽泛，不作为信号）。
func numberPrefix(number string) string {
	number = strings.ToUpper(strings.TrimSpace(number))
	end := 0
	for end < len(number) && number[end] >= 'A' && number[end] <= 'Z' {
		end++
	}
	if end < 2 {
		return ""
	}
	return number[:end]
}

// views 处理 GET /Users/:uid/Views：用 5s 本地缓存避免客户端频繁进首页时逐库算封面与收藏态。
func (a *App) views(c *gin.Context) {
	if !a.validUser(c) {
		return
	}
	key := "views:" + a.cacheScope(0) + ":user:" + strconv.FormatInt(a.db.UserID(), 10) + ":fav:" + a.db.ItemFavoriteVersion()
	if raw, ok := a.imgMeta.Get(key); ok {
		c.Data(http.StatusOK, "application/json", raw)
		return
	}
	libs, e := a.db.UserLibraries()
	if e != nil {
		c.JSON(500, gin.H{"error": e.Error()})
		return
	}
	out := make([]gin.H, 0, len(libs))
	for _, l := range libs {
		out = append(out, a.collectionFolderDTO(l))
	}
	// 有合集（NFO <set>）时追加「合集」媒体库视图（CollectionType=boxsets）。
	if collections := a.cachedCollections(); len(collections) > 0 {
		out = append(out, a.boxsetFolderDTO(collections))
	}
	body, err := json.Marshal(gin.H{"Items": out, "TotalRecordCount": len(out)})
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	a.imgMeta.Set(key, body, 5*time.Second)
	c.Data(http.StatusOK, "application/json", body)
}

// nameObjects 把字符串名列表映射成 Emby 惯用的 {Name, Id} 实体对象。
// Id 使用 URL 安全的复合 id（kind:<base64(name)>），客户端会原样回传用于实体过滤/图片。
func nameObjects(kind string, names []string) []gin.H {
	out := make([]gin.H, 0, len(names))
	for _, name := range names {
		if name = strings.TrimSpace(name); name == "" {
			continue
		}
		out = append(out, gin.H{"Name": name, "Id": entityId(kind, name)})
	}
	return out
}

// peopleOfActors 组装影片人员：导演（若 NFO 有）+ 演员，Type 与真实 Emby 一致。
// 允许调用方传入批量预取的演员（含头像索引）。
// loaded=false 时 actors 视为未预取，回退单条查询；loaded=true 时即使 actors 为空也不查库。
//
// 有头像时补 PrimaryImageTag：客户端据此请求 Items/{personId}/Images/Primary，
// 缺这个字段它们根本不会去取图（见需求 R3b 契约一项）。
func (a *App) peopleOfActors(m store.Movie, actors []store.ActorRef, loaded bool) []gin.H {
	people := make([]gin.H, 0, 4)
	if name := strings.TrimSpace(m.Director); name != "" {
		people = append(people, gin.H{"Name": name, "Id": entityId("Person", name), "Type": "Director"})
	}
	if !loaded {
		if list, err := a.db.Actors(m.ID); err == nil {
			actors = list
		}
	}
	for _, actor := range actors {
		name := strings.TrimSpace(actor.Name)
		if name == "" {
			continue
		}
		person := gin.H{"Name": name, "Id": entityId("Person", name), "Type": "Actor"}
		if _, tag := a.personAvatar(name); tag != "" {
			person["PrimaryImageTag"] = tag
		}
		people = append(people, person)
	}
	return people
}

// embyItem 把 DB 影片映射为 BaseItemDto（Movie）。字段名与真实 Emby 对齐，
// 并保证 iPlay 等脆弱客户端必须的 UserData / ImageTags / BackdropImageTags 恒存在。
func (a *App) embyItem(m store.Movie, d store.UserData) gin.H {
	return a.embyItemWithArtwork(m, d, nil, false, true)
}

// embyItemActors 与 embyItem 相同，但允许传入批量预取的演员列表避免逐片查库。
// loaded=true 表示 actors 已由调用方批量取回（可为空，不再单条回查）。
func (a *App) embyItemActors(m store.Movie, d store.UserData, actors []store.ActorRef, loaded bool) gin.H {
	return a.embyItemWithArtwork(m, d, actors, loaded, false)
}

func (a *App) embyItemWithArtwork(m store.Movie, d store.UserData, actors []store.ActorRef, loaded, includeBackdrops bool) gin.H {
	m = a.resolveMovieArtwork(m, includeBackdrops)
	id := strconv.FormatInt(m.ID, 10)
	sortName := m.SortName
	if sortName == "" {
		sortName = m.Title
	}
	v := gin.H{
		"Id": id, "Name": m.Title, "SortName": sortName,
		"Type": m.ItemType(), "MediaType": "Video", "IsFolder": false,
		"ParentId":  externalLibraryID(m.LibraryID),
		"ServerId":  a.serverID,
		"Container": m.SourceContainer,
		"CanDelete": false, "CanDownload": false, "SupportsSync": false,
		"UserData": d,
	}
	if m.Collection != "" {
		v["CollectionIds"] = []string{boxsetID(m.Collection)}
	}
	if tv := m.Television; tv != nil {
		v["SeriesId"], v["SeriesName"] = store.TVSeriesID(m.LibraryID, tv.SeriesPath), tv.Title
		v["SeasonId"], v["SeasonName"] = store.TVSeasonID(m.LibraryID, tv.SeriesPath, tv.Season), televisionSeasonName(tv.Season)
		v["ParentId"], v["ParentIndexNumber"], v["IndexNumber"] = v["SeasonId"], tv.Season, tv.Episode
	}
	if m.RuntimeSeconds > 0 {
		v["RunTimeTicks"] = m.RuntimeSeconds * 10000000
	}
	if len(m.AdditionalParts) > 0 {
		v["PartCount"] = len(m.AdditionalParts) + 1
	}
	if m.OriginalTitle != "" {
		v["OriginalTitle"] = m.OriginalTitle
	}
	if m.Plot != "" {
		v["Overview"] = m.Plot
	}
	if m.Year > 0 {
		v["ProductionYear"] = m.Year
	}
	if m.Premiere != "" {
		v["PremiereDate"] = normalizeDate(m.Premiere)
	}
	if m.Rating > 0 {
		v["CommunityRating"] = m.Rating
	}
	if m.OfficialRating != "" {
		v["OfficialRating"] = m.OfficialRating
	}
	if len(m.Taglines) > 0 {
		v["Taglines"] = m.Taglines
	}
	if m.ProviderID != "" {
		v["ProviderIds"] = gin.H{"metatube": m.ProviderID}
	}
	if len(m.Genres) > 0 {
		v["Genres"] = m.Genres
		v["GenreItems"] = nameObjects("Genre", m.Genres)
	}
	if len(m.Tags) > 0 {
		v["Tags"] = m.Tags
		v["TagItems"] = nameObjects("Tag", m.Tags)
	}
	if len(m.Studios) > 0 {
		v["Studios"] = nameObjects("Studio", m.Studios)
	}
	if people := a.peopleOfActors(m, actors, loaded); len(people) > 0 {
		v["People"] = people
	}

	imageTags := gin.H{}
	backdrops := make([]string, 0, 1)
	if m.PosterPath != "" {
		imageTags["Primary"] = a.posterTag(m.PosterPath)
	}
	if m.LandscapePath != "" {
		imageTags["Thumb"] = a.posterTag(m.LandscapePath)
	} else if m.PosterPath != "" {
		// 无宽图时 Thumb 回退主海报，保证给客户端的 Thumb 标记总是可取图。
		imageTags["Thumb"] = a.posterTag(m.PosterPath)
	}
	for index, path := range m.Backdrops() {
		tag := a.posterTag(path)
		backdrops = append(backdrops, tag)
		if index == 0 {
			imageTags["Backdrop"] = tag
		}
	}
	// iPlay Android 对 ImageTags / BackdropImageTags 做无条件解引用：
	// 二者必须恒为对象/数组（内容可空），缺失即列表页 NPE。
	v["ImageTags"] = imageTags
	v["BackdropImageTags"] = backdrops
	if m.RuntimeSeconds > 0 && d.PositionTicks > 0 {
		d.PlayedPercentage = float64(d.PositionTicks) / float64(m.RuntimeSeconds*10000000) * 100
		v["UserData"] = d
	}
	return v
}

// normalizeDate 把 NFO 常见的 "2006-01-02" 规整为 Emby 契约的全时间格式；
// 已是完整时间的原样透传，解析失败的字符串原样返回。
func normalizeDate(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return s
	}
	for _, layout := range []string{"2006-01-02", time.RFC3339} {
		if t, err := time.Parse(layout, s); err == nil {
			return t.UTC().Format("2006-01-02T15:04:05.0000000Z")
		}
	}
	return s
}

func (a *App) rootItems(c *gin.Context) {
	if !a.validQueryUser(c) {
		c.JSON(http.StatusNotFound, gin.H{"error": "user not found"})
		return
	}
	a.itemsQuery(c)
}

func (a *App) items(c *gin.Context) {
	if !a.validUser(c) {
		return
	}
	a.itemsQuery(c)
}

// Login uses names instead of publicly enumerating account identities.
func (a *App) publicUsers(c *gin.Context) {
	c.JSON(http.StatusOK, []gin.H{})
}

// searchHints 兼容旧客户端 /Search/Hints：实测真机对该端点返回空数组，
// 本服务检索以 /Users/{uid}/Items?SearchTerm= 为准（iPlay/Yamby 走那条）。
func (a *App) searchHints(c *gin.Context) {
	c.JSON(http.StatusOK, []gin.H{})
}

// latest 首页「最新」：真机返回 BaseItemDto 数组。
func (a *App) latest(c *gin.Context) {
	if !a.validUser(c) {
		return
	}
	// ParentId 可能是媒体库外部 id（libraryIDBase+内部 id）或旧内部 id，统一换算。
	libraryID, _ := parseParentScope(c.Query("ParentId"))
	var libForLatest store.Library
	var libLatestErr error
	if libraryID > 0 {
		libForLatest, libLatestErr = a.db.Library(libraryID)
	}
	if err := libLatestErr; err == nil && libraryID > 0 && libForLatest.SourceType == store.SourceR18 {
		c.Set("r18LibraryID", libraryID)
		a.r18CatalogResponse(c, libForLatest, true)
		return
	}
	limit, _ := strconv.Atoi(c.DefaultQuery("Limit", "20"))
	if limit < 1 || limit > 100 {
		limit = 20
	}
	fields := requestedFields(c)
	key := responseKey("latest", a.cacheScope(libraryID), a.db.UserDataVersion(), limit, c.Query("IncludeItemTypes"), fields.key())
	a.cachedResponse(c, key, 15*time.Second, func() ([]byte, error) {
		movies, err := a.db.Latest(libraryID, limit, 0, splitQueryTypes(c.Query("IncludeItemTypes"))...)
		if err != nil {
			return nil, err
		}
		dataMap, err := a.db.DataFor(movieIDs(movies))
		if err != nil {
			return nil, err
		}
		actorMap, err := a.db.ActorsFor(movieIDs(movies))
		if err != nil {
			return nil, err
		}
		// Latest 返回裸数组（实测真实 Emby 不是 {Items:...} 包裹），同样支持 ?Fields=。
		out := make([]gin.H, 0, len(movies))
		for _, m := range movies {
			item := a.embyItemActors(m, dataMap[m.ID], actorMap[m.ID], true)
			a.applyItemFields(item, m, fields, c)
			out = append(out, item)
		}
		return json.Marshal(out)
	})
}

// suggestions 首页推荐：复用最近入库，返回 QueryResult 形态。
func (a *App) suggestions(c *gin.Context) {
	if !a.validUser(c) {
		return
	}
	limit, _ := strconv.Atoi(c.DefaultQuery("Limit", "20"))
	if limit < 1 || limit > 100 {
		limit = 20
	}
	key := responseKey("suggestions", a.cacheScope(0), a.db.UserDataVersion(), limit, c.Query("IncludeItemTypes"))
	a.cachedResponse(c, key, 15*time.Second, func() ([]byte, error) {
		movies, err := a.db.Latest(0, limit, 0)
		if err != nil {
			return nil, err
		}
		dataMap, err := a.db.DataFor(movieIDs(movies))
		if err != nil {
			return nil, err
		}
		actorMap, err := a.db.ActorsFor(movieIDs(movies))
		if err != nil {
			return nil, err
		}
		out := make([]gin.H, 0, len(movies))
		for _, m := range movies {
			out = append(out, a.embyItemActors(m, dataMap[m.ID], actorMap[m.ID], true))
		}
		return json.Marshal(gin.H{"Items": out, "TotalRecordCount": len(out), "StartIndex": 0})
	})
}

// itemsQuery 处理 GET /Users/{uid}/Items 与 GET /Items。
// 依据 IncludeItemTypes 区分「影片列表」与「流派/标签/制片商/演员实体列表」，
// 不支持的类型（如 Series/Episode）返回空结果而非错把影片当该类型返回。
func (a *App) itemsQuery(c *gin.Context) {
	if !validFavoriteQuery(c) {
		return
	}
	if a.r18CompatItems(c) {
		return
	}
	if a.favoriteRootItems(c) || a.televisionItems(c) {
		return
	}
	parentRaw := c.Query("ParentId")
	lib, collection := parseParentScope(parentRaw)
	isBoxsetView := parentRaw == boxsetViewID

	start, _ := strconv.Atoi(c.DefaultQuery("StartIndex", "0"))
	if start < 0 {
		start = 0
	}
	limit, _ := strconv.Atoi(c.DefaultQuery("Limit", "100"))
	if limit < 1 {
		limit = 100
	}
	if limit > 1000 {
		limit = 1000
	}

	include := splitQueryTypes(c.Query("IncludeItemTypes"))
	virtual := make([]string, 0, 1)
	boxsetWanted := false
	movieWanted := false
	unsupportedOnly := true
	for _, t := range include {
		switch t {
		case "Movie", "Video":
			movieWanted = true
			unsupportedOnly = false
		case "BoxSet":
			boxsetWanted = true
			unsupportedOnly = false
		case "Genre", "Tag", "Studio", "Person":
			virtual = append(virtual, t)
			unsupportedOnly = false
		}
	}

	// 实体（Genre/Tag/Studio/Person）浏览：仅在客户端「只要实体」时处理。
	// 若同时请求了影片（如搜索页的 IncludeItemTypes=Movie,Series,Video,Person），
	// 以影片结果为准，否则 SearchTerm 会被整份实体列表顶掉。
	if len(virtual) > 0 && !movieWanted {
		a.catalogItems(c, virtual, true)
		return
	}

	// 合集媒体库（boxset view）或某个合集内部：以实体之外均按盒集/成员处理。
	if isBoxsetView || (collection != "" && collection != "*") {
		if isBoxsetView {
			a.boxsetListResponse(c, start, limit, c.Query("SearchTerm"))
			return
		}
		// 打开某个合集：列出其成员影片。
		// SortBy 取首键，库用 DateCreated 主排序。
		sortBy := firstSortKey(c.DefaultQuery("SortBy", "SortName"))
		desc := strings.EqualFold(c.DefaultQuery("SortOrder", "Ascending"), "Descending")
		genre := joinEntityNames(c, "Genres", "Genre", "GenreIds")
		tags := joinEntityNames(c, "Tags", "Tag", "TagIds")
		studios := joinEntityNames(c, "Studios", "Studio", "StudioIds")
		person := joinEntityNames(c, "Person", "Person", "PersonIds")
		unplayed := strings.Contains(strings.ToLower(c.Query("Filters")), "isunplayed")
		favorite := favoriteFilter(c)
		ms, total, e := a.db.SearchScopedContext(c.Request.Context(), 0, collection, c.Query("SearchTerm"), c.Query("Years"), genre, tags, studios, person, unplayed, favorite, sortBy, desc, limit, start, c.Query("OfficialRatings"))
		if e != nil {
			c.JSON(500, gin.H{"error": e.Error()})
			return
		}
		a.respondItems(c, ms, total, start, "")
		return
	}

	// 根级或媒体库上下文：请求 BoxSet 类型时给出合集列表。
	if boxsetWanted && len(virtual) == 0 && lib == 0 && !movieWanted {
		a.boxsetListResponse(c, start, limit, c.Query("SearchTerm"))
		return
	}

	if len(include) > 0 && !movieWanted {
		// 客户端请求了不支持的纯类型（如 Series/Episode）：给空结果，避免返回 Movie。
		if unsupportedOnly {
			a.emptyItems(c)
			return
		}
	}

	sortBy := firstSortKey(c.DefaultQuery("SortBy", "SortName"))
	desc := strings.EqualFold(c.DefaultQuery("SortOrder", "Ascending"), "Descending")
	genre := joinEntityNames(c, "Genres", "Genre", "GenreIds")
	tags := joinEntityNames(c, "Tags", "Tag", "TagIds")
	studios := joinEntityNames(c, "Studios", "Studio", "StudioIds")
	person := joinEntityNames(c, "Person", "Person", "PersonIds")
	filterLower := strings.ToLower(c.Query("Filters"))
	unplayed := strings.Contains(filterLower, "isunplayed")
	favorite := favoriteFilter(c)

	// Fields 决定响应体内容，须纳入缓存键，否则不同 Fields 的请求会互相串缓存。
	fields := requestedFields(c)
	term, years := c.Query("SearchTerm"), c.Query("Years")
	// 缓存键不需要带请求来源：响应里的流地址是相对路径，与宿主无关。
	key := responseKey("items", a.cacheScope(lib), term, years, genre, tags, studios, person, c.Query("Filters"), favorite, sortBy, c.Query("SortOrder"), fields.key(), start, limit, c.Query("OfficialRatings"))
	a.cachedResponseContext(c, key, 15*time.Second, func(ctx context.Context) ([]byte, error) {
		ms, total, err := a.db.SearchScopedContext(ctx, lib, "", term, years, genre, tags, studios, person, unplayed, favorite, sortBy, desc, limit, start, c.Query("OfficialRatings"))
		if err != nil {
			return nil, err
		}
		return a.itemsBody(c, ms, total, start)
	})
}

// itemFields 客户端通过 ?Fields= 显式索取的可选字段集合。
// 真实 Emby 的列表接口默认不返回这些内容，只有点名要才给；
// 详情接口则恒返回（见 item handler）。
type itemFields struct {
	mediaSources bool
	dateCreated  bool
	path         bool
}

// key 返回可用于缓存键的稳定标识。
func (f itemFields) key() string {
	mark := make([]string, 0, 3)
	if f.mediaSources {
		mark = append(mark, "src")
	}
	if f.dateCreated {
		mark = append(mark, "date")
	}
	if f.path {
		mark = append(mark, "path")
	}
	return strings.Join(mark, "+")
}

// requestedFields 解析 ?Fields=a,b,c（大小写不敏感）。
// requestedFields 解析 ?Fields= 参数（大小写不敏感），单次遍历提取全部关心的字段。
// c 为当前请求上下文，返回客户端显式请求的附加字段集合。
func requestedFields(c *gin.Context) itemFields {
	raw := strings.ToLower(c.Query("Fields"))
	var f itemFields
	for _, part := range strings.Split(raw, ",") {
		switch strings.TrimSpace(part) {
		case "mediasources":
			f.mediaSources = true
		case "datecreated":
			f.dateCreated = true
		case "path":
			f.path = true
		}
	}
	return f
}

// applyItemFields 按 Fields 补充真实 Emby 需要显式索取才返回的条目字段。
// 实测：Fields=MediaSources 时条目还会额外多出顶层 Bitrate/Container/Size
// （从首个 MediaSource 复制的便捷字段），客户端列表页靠它显示码率与体积。
// item 接收补充字段，m 提供影片与备选来源，fields 指定请求字段，c 提供请求上下文。
// 此方法直接修改 item，不返回值。
func (a *App) applyItemFields(item gin.H, m store.Movie, fields itemFields, c *gin.Context) {
	if fields.path {
		item["Path"] = m.SourcePath
	}
	if fields.dateCreated {
		item["DateCreated"] = embyTime(m.CreatedAt)
		item["DateModified"] = embyTime(m.UpdatedAt)
	}
	if !fields.mediaSources {
		return
	}
	sources := a.itemMediaSources(m, c)
	item["MediaSources"] = sources
	source := sources[0]
	for _, name := range []string{"Bitrate", "Container", "Size"} {
		if value, ok := source[name]; ok {
			item[name] = value
		}
	}
}

// embyTime 把内部存储的 RFC3339 时间转换为 Emby 契约的 7 位小数 UTC 格式
// （如 2026-03-09T11:35:44.0000000Z）。解析失败时原样返回，避免因格式问题丢字段。
func embyTime(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	parsed, err := time.Parse(time.RFC3339, raw)
	if err != nil {
		return raw
	}
	return parsed.UTC().Format("2006-01-02T15:04:05.0000000Z")
}

// respondItems 统一输出影片分页结果。cacheKey 非空时写入 15s 缓存（供 itemsQuery 命中复用）。
// UserData 与演员表按整页批量取回，避免逐片 N+1 查询。
func (a *App) respondItems(c *gin.Context, ms []store.Movie, total, start int, cacheKey string) {
	body, err := a.itemsBody(c, ms, total, start)
	if err != nil {
		c.JSON(500, gin.H{"error": err.Error()})
		return
	}
	if cacheKey != "" {
		a.cache.Set("items:"+cacheKey, body, 15*time.Second)
	}
	c.Data(200, "application/json", body)
}
func (a *App) itemsBody(c *gin.Context, ms []store.Movie, total, start int) ([]byte, error) {
	fields := requestedFields(c)
	ids := movieIDs(ms)
	dataMap, err := a.db.DataFor(ids)
	if err != nil {
		return nil, err
	}
	actorMap, err := a.db.ActorsFor(ids)
	if err != nil {
		return nil, err
	}
	out := make([]gin.H, 0, len(ms))
	for _, m := range ms {
		item := a.embyItemActors(m, dataMap[m.ID], actorMap[m.ID], true)
		a.applyItemFields(item, m, fields, c)
		out = append(out, item)
	}
	v := gin.H{"Items": out, "TotalRecordCount": total, "StartIndex": start}
	return json.Marshal(v)
}

// movieIDs 提取影片列表的 id 切片（供批量查询）。
func movieIDs(ms []store.Movie) []int64 {
	ids := make([]int64, 0, len(ms))
	for _, m := range ms {
		ids = append(ids, m.ID)
	}
	return ids
}

// boxsetListResponse 分页返回「合集」媒体库的 BoxSet 列表。
func (a *App) boxsetListResponse(c *gin.Context, start, limit int, term string) {
	cacheKey := responseKey("boxsets", a.cacheScope(0), a.collectionMinMovies(), a.db.ItemFavoriteVersion(), c.Param("uid"), c.Query("ParentId"), start, limit, term, c.Query("SortOrder"), c.Query("IsFavorite"), c.Query("Filters"), c.Query("ListItemIds"), c.Query("Ids"))
	if raw, ok := a.imgMeta.Get(cacheKey); ok {
		c.Data(http.StatusOK, "application/json", raw)
		return
	}
	lib, _ := parseParentScope(c.Query("ParentId"))
	stats, err := a.db.LibraryCollectionStats(lib, a.collectionMinMovies())
	if err != nil {
		c.JSON(500, gin.H{"error": err.Error()})
		return
	}
	term = strings.ToLower(strings.TrimSpace(term))
	members, present := c.Request.URL.Query()["ListItemIds"]
	owned, err := a.memberCollections(members, lib)
	if err != nil {
		c.JSON(500, gin.H{"error": "item data unavailable"})
		return
	}
	ids, idsPresent := c.Request.URL.Query()["Ids"]
	wanted := make(map[string]bool)
	for _, values := range ids {
		for _, id := range strings.Split(values, ",") {
			wanted[strings.TrimSpace(id)] = true
		}
	}
	names := make([]string, 0, len(stats))
	for name := range stats {
		if (present && !owned[name]) || (idsPresent && !wanted[boxsetID(name)]) {
			continue
		}
		if (term == "" || strings.Contains(strings.ToLower(name), term)) && matchesFavorite(c, a.db.ItemFavorite(boxsetID(name))) {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	if strings.EqualFold(c.Query("SortOrder"), "Descending") {
		sort.Sort(sort.Reverse(sort.StringSlice(names)))
	}
	from := min(start, len(names))
	end := from + min(limit, len(names)-from)
	items := make([]gin.H, 0, end-from)
	for _, name := range names[from:end] {
		items = append(items, a.boxsetItemFrom(name, stats[name]))
	}
	if body, err := json.Marshal(gin.H{"Items": items, "TotalRecordCount": len(names), "StartIndex": start}); err == nil {
		a.imgMeta.Set(cacheKey, body, 10*time.Second)
	}
	c.JSON(http.StatusOK, gin.H{"Items": items, "TotalRecordCount": len(names), "StartIndex": start})
}

func splitQueryTypes(v string) []string {
	var out []string
	for _, t := range strings.Split(v, ",") {
		if t = strings.TrimSpace(t); t != "" {
			out = append(out, t)
		}
	}
	return out
}

// firstSortKey 取 SortBy 逗号列表的首项作主排序键。
func firstSortKey(v string) string {
	for _, part := range strings.Split(v, ",") {
		if part = strings.TrimSpace(part); part != "" {
			return part
		}
	}
	return "SortName"
}

// joinEntityNames 合并「名字参数」与「实体 Id 参数」为逗号分隔的实体名，
// 供 store 按名过滤。实体 Id 是 entityId 生成的 kind:<base64(name)>。
func joinEntityNames(c *gin.Context, nameParam, kind string, idParams ...string) string {
	parts := splitQueryTypes(c.Query(nameParam))
	for _, param := range idParams {
		for _, id := range splitQueryTypes(c.Query(param)) {
			if gotKind, name, ok := entityKind(id); ok && gotKind == kind {
				parts = append(parts, name)
			}
		}
	}
	return strings.Join(parts, ",")
}

func (a *App) emptyItems(c *gin.Context) {
	start, _ := strconv.Atoi(c.DefaultQuery("StartIndex", "0"))
	if start < 0 {
		start = 0
	}
	c.JSON(http.StatusOK, gin.H{"Items": []gin.H{}, "TotalRecordCount": 0, "StartIndex": start})
}

// entityId 把实体（Genre/Tag/Studio/Person）映射成 URL 安全的稳定字符串 Id。
func entityId(kind, name string) string {
	return strings.ToLower(kind) + ":" + base64.RawURLEncoding.EncodeToString([]byte(name))
}

// item serves one authorized Emby item, including all of its playable source versions.
// c provides the item route, requested fields, and authenticated account.
// It writes the item DTO or an HTTP error when the item cannot be viewed.
// typedMovieCache 是进程内影片行缓存（按 MovieMetadataVersion 校验，避免 JSON 序列化/反序列化往返）。
var typedMovieCache = struct {
	mu      sync.Mutex
	entries map[int64]typedMovieEntry
}{entries: make(map[int64]typedMovieEntry)}

type typedMovieEntry struct {
	version string
	movie   store.Movie
}

// cachedMovieValue 返回按元数据版本缓存的影片结构体。
// id 为影片数据库主键，返回影片行及读取错误；元数据版本变化立即重读。
func (a *App) cachedMovieValue(id int64) (store.Movie, error) {
	version := a.db.MovieMetadataVersion(id)
	typedMovieCache.mu.Lock()
	if entry, ok := typedMovieCache.entries[id]; ok && entry.version == version {
		typedMovieCache.mu.Unlock()
		return entry.movie, nil
	}
	typedMovieCache.mu.Unlock()

	m, err := a.db.Movie(id)
	if err != nil {
		return store.Movie{}, err
	}
	typedMovieCache.mu.Lock()
	if len(typedMovieCache.entries) >= 4096 {
		target := len(typedMovieCache.entries) / 2
		for k := range typedMovieCache.entries {
			if len(typedMovieCache.entries) <= target {
				break
			}
			// 清掉一半的容量防止全量淘汰后缓存骤冷。
			delete(typedMovieCache.entries, k)
		}
	}
	typedMovieCache.entries[id] = typedMovieEntry{version: version, movie: m}
	typedMovieCache.mu.Unlock()
	return m, nil
}

func (a *App) item(c *gin.Context) {
	if c.Param("uid") != "" && !a.validUser(c) {
		return
	}
	if !validFavoriteQuery(c) {
		return
	}
	rawID := c.Param("id")
	if strings.HasPrefix(rawID, "r18-") {
		a.r18CompatItem(c)
		return
	}
	if strings.HasPrefix(rawID, "tv-") {
		if item := a.televisionFolder(rawID, c); item != nil {
			c.JSON(200, item)
		} else {
			c.JSON(404, gin.H{"error": "not found"})
		}
		return
	}
	// 合集媒体库文件夹本身（Id="boxsets"）。
	if rawID == boxsetViewID {
		c.JSON(http.StatusOK, a.boxsetFolderDTO(a.cachedCollections()))
		return
	}
	id, err := strconv.ParseInt(rawID, 10, 64)
	if err != nil {
		// 多分段影片的 AdditionalPart（part-<movieID>-<part>）。
		if movieID, part, ok := parseVirtualPartID(rawID); ok {
			if m, e := a.db.Movie(movieID); e == nil && m.IsVisible() && part-2 < len(m.AdditionalParts) {
				if a.db.CanAccessLibrary(m.LibraryID) {
					a.enableDetailTracks(c, m, m.AdditionalParts[part-2])
				}
				item := a.partItem(m, part-2)
				source := a.mediaSourceFor(m, rawID, m.AdditionalParts[part-2], c)
				item["MediaSources"], item["MediaStreams"] = []gin.H{source}, source["MediaStreams"]
				c.JSON(http.StatusOK, item)
				return
			}
			c.JSON(404, gin.H{"error": "not found"})
			return
		}
		// 单个合集（boxset:<b64>）。
		if name, ok := parseBoxsetID(rawID); ok {
			if item := a.boxsetItemDTO(name); item != nil {
				c.JSON(http.StatusOK, item)
				return
			}
			c.JSON(http.StatusNotFound, gin.H{"error": "not found"})
			return
		}
		// 虚拟实体（genre:/tag:/studio:/person:）详情：避免 404，返回最小 BaseItemDto。
		if kind, name, ok := entityKind(rawID); ok {
			exists, err := a.db.EntityExists(kind, name)
			if err != nil {
				c.JSON(500, gin.H{"error": err.Error()})
				return
			}
			if !exists {
				c.JSON(404, gin.H{"error": "not found"})
				return
			}
			c.JSON(http.StatusOK, a.namedItem(kind, name, !strings.EqualFold(c.Query("EnableImages"), "false")))
			return
		}
		c.JSON(404, gin.H{"error": "not found"})
		return
	}
	// 媒体库外部 id（libraryIDBase+内部库 id）：返回 CollectionFolder DTO。
	if libID, ok := parseLibraryExternal(id); ok {
		lib, e := a.db.Library(libID)
		if e != nil {
			c.JSON(http.StatusNotFound, gin.H{"error": "not found"})
			return
		}
		c.JSON(http.StatusOK, a.collectionFolderDTO(lib))
		return
	}
	// 详情恒含 MediaSources，但流地址是相对路径，缓存键无需按宿主分桶。
	// 复用按元数据版本缓存的影片结构体，避免每次请求额外读整行 42 列并解析全部 JSON 字段。
	resolvedMovie, movieErr := a.cachedMovieValue(id)
	resolved := movieErr == nil && resolvedMovie.IsVisible()
	if resolved && resolvedMovie.SourcePath != "" {
		a.enableDetailTracks(c, resolvedMovie, resolvedMovie.SourcePath)
	}
	epoch := uint64(0)
	if v, exists := a.scopeVersions.Load(resolvedMovie.LibraryID); exists {
		epoch = v.(*atomic.Uint64).Load()
	}
	key := "item:" + a.db.MovieVersion(id) + ":" + strconv.FormatInt(id, 10) + ":" + strconv.FormatUint(epoch, 10)
	if resolved {
		if snapshot, exists := c.Get("detailTracks:" + resolvedMovie.SourcePath); exists {
			key += ":tracks:" + snapshot.(trackSnapshot).tag
		}
	}
	// Build the cached item from current metadata and user data; request decorations remain response-scoped.
	a.cachedResponse(c, key, time.Minute, func() ([]byte, error) {
		m, err := a.db.Movie(id)
		if err != nil {
			return nil, err
		}
		if !m.IsVisible() {
			return nil, sql.ErrNoRows
		}
		d, err := a.db.Data(id)
		if err != nil {
			return nil, err
		}
		item := a.embyItemDetail(m, d, c)
		return json.Marshal(item)
	})
}

// embyItemDetail 在列表 DTO 之上补齐详情接口恒返回的字段。
// 实测真实 Emby 详情（/Users/{uid}/Items/{id}）无需 Fields 即包含：
// DateCreated/DateModified、Path/FileName、MediaSources、顶层 MediaStreams，
// 以及从媒体源复制出来的 Bitrate/Container/Size/Width/Height/PartCount/Chapters。
// 缺了它们客户端详情页会显示不出入库时间、文件路径与媒体参数。
// m 提供影片和备选来源，d 提供当前用户数据，c 提供请求上下文。
// 返回主来源在首位的详情 DTO，技术参数从主来源复制到顶层。
func (a *App) embyItemDetail(m store.Movie, d store.UserData, c *gin.Context) gin.H {
	item := a.embyItem(m, d)
	item["Path"] = m.SourcePath
	if name := itemFileName(m); name != "" && name != "." {
		item["FileName"] = name
	}
	if created := embyTime(m.CreatedAt); created != "" {
		item["DateCreated"] = created
		// 未单独记录修改时间时回退入库时间，与 Emby 对未改动条目的取值一致。
		modified := embyTime(m.UpdatedAt)
		if modified == "" {
			modified = created
		}
		item["DateModified"] = modified
	}
	if _, ok := item["PartCount"]; !ok {
		item["PartCount"] = 1
	}

	sources := a.itemMediaSources(m, c)
	source := sources[0]
	item["MediaSources"] = sources
	// 顶层 MediaStreams 与首个媒体的 MediaStreams 同源（实测两者相等）。
	streams, _ := source["MediaStreams"].([]gin.H)
	item["MediaStreams"] = streams
	for _, name := range []string{"Bitrate", "Container", "Size"} {
		if value, ok := source[name]; ok {
			item[name] = value
		}
	}
	if width, height, ok := videoDimensions(streams); ok {
		item["Width"] = width
		item["Height"] = height
	}
	return item
}

// videoDimensions 取首个视频轨的像素尺寸，供条目顶层 Width/Height 使用。
func videoDimensions(streams []gin.H) (int, int, bool) {
	for _, stream := range streams {
		if stream["Type"] != "Video" {
			continue
		}
		width, okW := stream["Width"].(int)
		height, okH := stream["Height"].(int)
		if okW && okH && width > 0 && height > 0 {
			return width, height, true
		}
	}
	return 0, 0, false
}
