package server

import (
	"context"
	"database/sql"
	"emby-go/internal/cache"
	"emby-go/internal/imageutil"
	"emby-go/internal/nfo"
	"emby-go/internal/scanner"
	"emby-go/internal/store"
	"encoding/json"
	"errors"
	"log/slog"
	"mime/multipart"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
)

type task struct {
	ID        int64  `json:"id"`
	Type      string `json:"type"`
	Status    string `json:"status"`
	StartedAt string `json:"started_at"`
	EndedAt   string `json:"ended_at,omitempty"`
	Error     string `json:"error,omitempty"`
}

func (a *App) adminLibraries(c *gin.Context) {
	libraries, err := a.db.AllLibraries()
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	settings, err := a.db.Settings()
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	items := make([]adminLibraryView, 0, len(libraries))
	for _, library := range libraries {
		autoScrape, _ := strconv.ParseBool(settings[libraryAutoScrapeSettingKey(library.ID)])
		items = append(items, adminLibraryView{Library: library, AutoScrapeNew: autoScrape})
	}
	c.JSON(http.StatusOK, gin.H{"items": items, "total": len(items)})
}

// adminDeleteLibrary 删除媒体库及其影片索引（不删磁盘文件），随后清缓存。
func (a *App) adminDeleteLibrary(c *gin.Context) {
	if !a.claimNFORequest(c, "delete") {
		return
	}
	defer a.releaseNFO("delete")
	a.configEditMu.Lock()
	defer a.configEditMu.Unlock()
	id, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil {
		c.JSON(404, gin.H{"error": "not found"})
		return
	}
	wasMonitored := a.stopLibraryMonitor(id)
	if err = a.db.DeleteLibrary(id); err != nil {
		if wasMonitored {
			a.startLibraryMonitoring()
		}
		if store.NotFound(err) {
			c.JSON(404, gin.H{"error": "library not found"})
			return
		}
		c.JSON(500, gin.H{"error": err.Error()})
		return
	}
	_ = a.db.BumpVersion(id)
	a.invalidateR18Client(id)
	a.invalidateLibraryPlayback(id)

	slog.Info("删除媒体库", "library_id", id)
	c.Status(http.StatusNoContent)
}

func (a *App) adminAddLibrary(c *gin.Context) {
	a.configEditMu.Lock()
	defer a.configEditMu.Unlock()
	var req struct {
		Name             string
		Path             string
		Paths            []string
		Type             string
		ProxyEnabled     bool
		ResolveRedirects bool
		ProxyHeaders     map[string]string
	}
	if c.ShouldBindJSON(&req) != nil || strings.TrimSpace(req.Name) == "" {
		c.JSON(400, gin.H{"error": "请填写媒体库名称和至少一个目录路径"})
		return
	}
	paths := req.Paths
	if paths == nil && strings.TrimSpace(req.Path) != "" {
		paths = []string{req.Path}
	}
	if req.Type == "" {
		req.Type = store.LibraryMovies
	}
	var v store.Library
	var e error
	if req.Paths == nil && req.ProxyHeaders == nil {
		// 旧单路径调用保留重新登记行为；新表单统一使用目录列表。
		v, e = a.db.AddLibraryWithPlaybackSettings(req.Name, req.Path, req.ProxyEnabled, req.ResolveRedirects, req.Type)
	} else {
		v, e = a.db.AddDirectoryLibrary(req.Name, paths, req.Type, req.ProxyEnabled, req.ResolveRedirects, req.ProxyHeaders)
	}
	if e != nil {
		c.JSON(400, gin.H{"error": e.Error()})
		return
	}
	a.watchLibrary(v)
	c.JSON(200, v)
}

func (a *App) adminUpdateLibrary(c *gin.Context) {
	a.configEditMu.Lock()
	defer a.configEditMu.Unlock()
	id, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil || id <= 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid library id"})
		return
	}
	var req struct {
		Name             *string            `json:"Name"`
		Paths            *[]string          `json:"Paths"`
		ProxyEnabled     *bool              `json:"ProxyEnabled"`
		ResolveRedirects *bool              `json:"ResolveRedirects"`
		ProxyHeaders     *map[string]string `json:"ProxyHeaders"`
		Revision         int64              `json:"Revision"`
	}
	if c.ShouldBindJSON(&req) != nil || req.Revision <= 0 ||
		(req.Name == nil && req.Paths == nil && req.ProxyEnabled == nil && req.ResolveRedirects == nil && req.ProxyHeaders == nil) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "请提供 Revision 和需要修改的媒体库设置"})
		return
	}
	library, readErr := a.db.Library(id)
	if readErr != nil {
		if store.NotFound(readErr) {
			c.JSON(http.StatusNotFound, gin.H{"error": "library not found"})
		} else {
			c.JSON(http.StatusInternalServerError, gin.H{"error": readErr.Error()})
		}
		return
	}
	if !library.IsDirectory() {
		c.JSON(http.StatusBadRequest, gin.H{"error": store.ErrLibraryCapability.Error()})
		return
	}
	if library.Revision != req.Revision {
		c.JSON(http.StatusConflict, gin.H{"error": "媒体库已被修改，请刷新后重试"})
		return
	}
	name, paths := library.Name, library.DirectoryPaths()
	if req.Name != nil {
		name = *req.Name
	}
	if req.Paths != nil {
		paths = *req.Paths
	}
	proxyEnabled := library.ProxyEnabled
	if req.ProxyEnabled != nil {
		proxyEnabled = *req.ProxyEnabled
	}
	resolveRedirects := library.ResolveRedirects
	if req.ResolveRedirects != nil {
		resolveRedirects = *req.ResolveRedirects
	}
	headers := library.ProxyHeaders
	if req.ProxyHeaders != nil {
		headers = *req.ProxyHeaders
	}
	pathsChanged := !slices.Equal(library.DirectoryPaths(), paths)
	wasMonitored := false
	if pathsChanged {
		// 目录调整会清理移除范围的索引，必须与扫描及 NFO 编辑互斥。
		if !a.claimNFORequest(c, "edit") {
			return
		}
		defer a.releaseNFO("edit")
		wasMonitored = a.stopLibraryMonitor(id)
	}
	v, err := a.db.UpdateDirectoryLibrary(id, name, paths, proxyEnabled, resolveRedirects, headers, req.Revision)
	if err != nil {
		if wasMonitored {
			_ = a.watchLibrary(library)
		}
		if errors.Is(err, store.ErrConflict) {
			c.JSON(http.StatusConflict, gin.H{"error": "媒体库已被修改，请刷新后重试"})
			return
		}
		if store.NotFound(err) {
			c.JSON(http.StatusNotFound, gin.H{"error": "library not found"})
			return
		}
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	if pathsChanged {
		roots := append(library.DirectoryPaths(), v.DirectoryPaths()...)
		a.invalidateDiskPaths(roots, true)
		a.db.InvalidateLibraryMovies(id)
		_ = a.watchLibrary(v)
	}
	a.finishLibraryCacheRefresh(id)
	a.invalidateLibraryPlayback(id)
	c.JSON(http.StatusOK, v)
}

func (a *App) startTask(kind string) int64 {
	a.taskMu.Lock()
	defer a.taskMu.Unlock()
	a.nextTaskID++
	id := a.nextTaskID
	a.tasks = append([]task{{ID: id, Type: kind, Status: "running", StartedAt: time.Now().UTC().Format(time.RFC3339)}}, a.tasks...)
	if len(a.tasks) > 100 {
		a.tasks = a.tasks[:100]
	}
	slog.Info("任务开始", "task_id", id, "type", kind)
	return id
}

func (a *App) finishTask(id int64, err error) {
	a.taskMu.Lock()
	defer a.taskMu.Unlock()
	for i := range a.tasks {
		if a.tasks[i].ID != id {
			continue
		}
		a.tasks[i].EndedAt = time.Now().UTC().Format(time.RFC3339)
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			a.tasks[i].Status, a.tasks[i].Error = "cancelled", err.Error()
			slog.Info("任务已取消", "task_id", id, "type", a.tasks[i].Type, "reason", err)
			return
		}
		if err != nil {
			a.tasks[i].Status, a.tasks[i].Error = "failed", err.Error()
			slog.Error("任务失败", "task_id", id, "type", a.tasks[i].Type, "error", err)
			return
		}
		a.tasks[i].Status = "success"
		slog.Info("任务成功", "task_id", id, "type", a.tasks[i].Type)
		return
	}
}

// finishTaskBusy 把任务记为「跳过」：上一轮尚未结束，本次不执行也不算失败。
func (a *App) finishTaskBusy(id int64, reason string) {
	a.taskMu.Lock()
	defer a.taskMu.Unlock()
	for i := range a.tasks {
		if a.tasks[i].ID != id {
			continue
		}
		a.tasks[i].EndedAt = time.Now().UTC().Format(time.RFC3339)
		a.tasks[i].Status, a.tasks[i].Error = "skipped", reason
		slog.Info("任务跳过", "task_id", id, "type", a.tasks[i].Type, "reason", reason)
		return
	}
}

// errScanBusy 同一时刻只允许一个扫描任务，避免并发写库与进度互相覆盖。
var errScanBusy = errors.New("扫描正在进行中")

// errScanCancelled 扫描被取消（请求中断、服务器停机或监视器关闭）。不是故障，
// 但会占一条任务记录，所以用人能看懂的说法而不是 context canceled。
var errScanCancelled = scanCancellation{}

type scanCancellation struct{}

func (scanCancellation) Error() string { return "扫描已取消" }
func (scanCancellation) Unwrap() error { return context.Canceled }

// statusClientClosed 请求方已断开（nginx 约定的 499）。扫描被取消时用它回应：
// 此刻客户端通常已经收不到响应，这个状态码主要是给日志和轮询一个明确说法。
const statusClientClosed = 499

// scanTaskError 把取消信号翻译成可读说明；其它错误原样返回。
func scanTaskError(err error) error {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return errScanCancelled
	}
	return err
}

// beginScan / updateScanProgress / endScan 维护管理端可轮询的扫描进度。
// beginScan 返回 false 表示已有扫描在跑，或有探测/刮削占用着同一批 NFO。
func (a *App) beginScan(libraries int) bool {
	a.scanMu.Lock()
	defer a.scanMu.Unlock()
	if a.scanStatus.Running {
		return false
	}
	// 探测/刮削也在写同一批 NFO，且整库扫描的 DeleteMissingSources 需要独占遍历。
	if !a.claimNFO("scan") {
		return false
	}
	a.scanStatus = scanStatus{Running: true, Libraries: libraries, StartedAt: time.Now().UTC().Format(time.RFC3339)}
	return true
}

func (a *App) setScanLibrary(index int, library store.Library) {
	a.scanMu.Lock()
	defer a.scanMu.Unlock()
	a.scanStatus.LibraryIndex = index
	a.scanStatus.LibraryName = library.Name
	a.scanStatus.Total, a.scanStatus.Done, a.scanStatus.Current = 0, 0, ""
	a.scanStatus.Phase = ""
}

func (a *App) updateScanProgress(p scanner.Progress) {
	a.scanMu.Lock()
	defer a.scanMu.Unlock()
	a.scanStatus.LibraryName = p.LibraryName
	a.scanStatus.Phase = p.Phase
	a.scanStatus.Total, a.scanStatus.Done, a.scanStatus.Current = p.Total, p.Done, p.Current
	a.scanStatus.Success, a.scanStatus.Pending = p.Result.Success, p.Result.Pending
	a.scanStatus.Incompatible, a.scanStatus.Failed = p.Result.Incompatible, p.Result.Failed
	a.scanStatus.Added, a.scanStatus.Updated = p.Result.Added, p.Result.Updated
	a.scanStatus.Skipped, a.scanStatus.Deleted = p.Result.Skipped, p.Result.Deleted
}

func (a *App) endScan(err error) {
	a.scanMu.Lock()
	a.scanStatus.Running = false
	a.scanStatus.FinishedAt = time.Now().UTC().Format(time.RFC3339)
	switch {
	case errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded):
		a.scanStatus.Cancelled, a.scanStatus.Error = true, errScanCancelled.Error()
	case err != nil:
		a.scanStatus.Error = err.Error()
	default:
		a.scanStatus.Done = a.scanStatus.Total
	}
	a.scanMu.Unlock()
	// 释放 NFO 通道放在 scanMu 之外：两把锁的获取顺序统一为
	// {scanMu|probeTaskMu|scrapeTaskMu} → nfoGate，混进同一临界区会形成反向依赖。
	a.releaseNFO("scan")
}

func (a *App) adminScanProgress(c *gin.Context) {
	a.scanMu.RLock()
	status := a.scanStatus
	a.scanMu.RUnlock()
	c.JSON(200, status)
}

func (a *App) scanLibraries(ctx context.Context, libraryID int64) (scanner.Result, error) {
	return a.scanLibrariesWithMode(ctx, libraryID, false)
}

// scanLibrariesWithMode 扫描指定媒体库（0 表示全部）。ctx 贯通到遍历与处理循环：
// 取消时已入库的分批保留、删除阶段不执行，返回 context.Canceled。
func (a *App) scanLibrariesWithMode(ctx context.Context, libraryID int64, full bool) (scanner.Result, error) {
	return a.scanLibrariesWithOptions(ctx, libraryID, full, scanner.ScanOptions{})
}

// scanLibrariesWithOptions scans the selected libraries with explicit empty-root cleanup options.
// ctx cancels the scan, libraryID selects one directory library or all libraries when zero, full chooses a complete metadata rebuild, and options controls scanner cleanup.
// It returns combined counters and any scan error.
func (a *App) scanLibrariesWithOptions(ctx context.Context, libraryID int64, full bool, options scanner.ScanOptions) (scanner.Result, error) {
	if libraryID != 0 {
		if err := a.db.RequireDirectory(libraryID); err != nil {
			return scanner.Result{}, err
		}
	}
	libraries, err := a.db.DirectoryLibraries()
	if err != nil {
		return scanner.Result{}, err
	}
	selected := make([]store.Library, 0, len(libraries))
	for _, library := range libraries {
		if libraryID != 0 && library.ID != libraryID {
			continue
		}
		selected = append(selected, library)
	}
	if len(selected) == 0 {
		return scanner.Result{}, sql.ErrNoRows
	}
	if !a.beginScan(len(selected)) {
		return scanner.Result{}, errScanBusy
	}
	// 用 defer 释放扫描状态与 NFO 写入通道：中途 panic 时若走不到 endScan，
	// nfoOwner 会永久停留在 "scan"，此后探测/刮削全部被拒（需要重启才能恢复）。
	result := scanner.Result{}
	var scanErr error
	defer func() { a.endScan(scanErr) }()
	for index, library := range selected {
		if err := ctx.Err(); err != nil {
			scanErr = err
			break
		}
		a.setScanLibrary(index+1, library)
		slog.Info("正在扫描媒体库", "library_id", library.ID, "name", library.Name, "paths", library.DirectoryPaths())
		var current scanner.Result
		var err error
		switch {
		case full:
			current, err = scanner.RebuildWithProgress(ctx, a.db, library, a.updateScanProgress)
		case options.AllowEmptyRemoval:
			current, err = scanner.ScanWithOptions(ctx, a.db, library, options, a.updateScanProgress)
		default:
			current, err = scanner.ScanWithProgress(ctx, a.db, library, a.updateScanProgress)
		}
		if current.Added+current.Updated+current.Deleted > 0 || err != nil {
			a.invalidateDiskPaths(library.DirectoryPaths(), true)
			a.db.InvalidateLibraryMovies(library.ID)
			a.finishLibraryCacheRefresh(library.ID)
		}
		result.Success += current.Success
		result.Pending += current.Pending
		result.Incompatible += current.Incompatible
		result.Failed += current.Failed
		result.Added += current.Added
		result.Updated += current.Updated
		result.Skipped += current.Skipped
		result.Deleted += current.Deleted
		result.AddedSources = append(result.AddedSources, current.AddedSources...)
		result.AddFailureSamples(current)
		if err != nil {
			if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				slog.Info("媒体库扫描已取消", "library", library.Name, "added", current.Added,
					"updated", current.Updated, "skipped", current.Skipped)
			} else {
				slog.Error("媒体库扫描失败", "library", library.Name, "error", err)
			}
			scanErr = err
			break
		}
		slog.Info("媒体库扫描完成", "library", library.Name,
			"success", current.Success, "pending", current.Pending,
			"incompatible", current.Incompatible, "failed", current.Failed,
			"added", current.Added, "updated", current.Updated, "skipped", current.Skipped, "deleted", current.Deleted)
	}
	// endScan 由上面的 defer 负责调用（panic 时也必须释放）。
	return result, scanErr
}

// scanning 返回当前是否已有扫描在跑（仅用于提前拒绝，真正的互斥由 beginScan 保证）。
func (a *App) scanning() bool {
	a.scanMu.RLock()
	defer a.scanMu.RUnlock()
	return a.scanStatus.Running
}

// adminScan 手动扫描媒体库。用请求 context：客户端断开（关页面/刷新）即中止遍历，
// 已入库的分批保留；扫描状态与任务记录都记成「已取消」而不是故障。
func (a *App) adminScan(c *gin.Context) {
	if a.scanning() {
		c.JSON(http.StatusConflict, gin.H{"error": errScanBusy.Error()})
		return
	}
	libraryID, _ := strconv.ParseInt(c.Query("library_id"), 10, 64)
	allowEmptyRemoval := false
	if raw := c.Query("allow_empty_removal"); raw != "" {
		parsed, err := strconv.ParseBool(raw)
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "allow_empty_removal must be a boolean"})
			return
		}
		allowEmptyRemoval = parsed
	}
	if allowEmptyRemoval && libraryID <= 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "清除空目录索引时必须指定单个媒体库"})
		return
	}
	taskID := a.startTask("scan")
	result, err := a.scanLibrariesWithOptions(c.Request.Context(), libraryID, false, scanner.ScanOptions{AllowEmptyRemoval: allowEmptyRemoval})
	a.finishTask(taskID, scanTaskError(err))
	if err != nil {
		if errors.Is(err, errScanBusy) {
			c.JSON(http.StatusConflict, gin.H{"error": err.Error()})
			return
		}
		if store.NotFound(err) {
			c.JSON(404, gin.H{"error": "library not found"})
			return
		}
		if errors.Is(err, scanner.ErrEmptyScanBlocked) {
			c.JSON(http.StatusConflict, gin.H{
				"error":                        "扫描根目录没有找到 .strm 文件，现有索引暂未清除",
				"allow_empty_removal_required": true,
			})
			return
		}
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			c.JSON(statusClientClosed, gin.H{"error": errScanCancelled.Error()})
			return
		}
		c.JSON(500, gin.H{"error": err.Error()})
		return
	}
	a.startAutoScrapeAfterScan(result.AddedSources)
	c.JSON(200, result)
}

func (a *App) adminReindex(c *gin.Context) {
	if a.scanning() {
		c.JSON(http.StatusConflict, gin.H{"error": errScanBusy.Error()})
		return
	}
	slog.Info("开始重建索引")
	taskID := a.startTask("reindex")
	result, err := a.scanLibrariesWithMode(c.Request.Context(), 0, true)
	a.finishTask(taskID, scanTaskError(err))
	if err != nil {
		if errors.Is(err, errScanBusy) {
			c.JSON(http.StatusConflict, gin.H{"error": err.Error()})
			return
		}
		if store.NotFound(err) {
			c.JSON(200, result)
			return
		}
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			c.JSON(statusClientClosed, gin.H{"error": errScanCancelled.Error()})
			return
		}
		c.JSON(500, gin.H{"error": err.Error()})
		return
	}
	slog.Info("重建索引完成", "success", result.Success, "pending", result.Pending,
		"incompatible", result.Incompatible, "failed", result.Failed)
	c.JSON(200, result)
}

// adminWallTelevision holds the episode fields used by wall cards and search suggestions.
type adminWallTelevision struct {
	Title   string `json:"title"`
	Year    int    `json:"year"`
	Season  int    `json:"season"`
	Episode int    `json:"episode"`
}

// adminWallMovie holds only the movie fields used by list cards, search, and quick playback.
type adminWallMovie struct {
	ID                   int64                `json:"id"`
	LibraryID            int64                `json:"library_id"`
	SourcePath           string               `json:"source_path"`
	SourceProtocol       string               `json:"source_protocol"`
	SourceContainer      string               `json:"source_container"`
	Status               string               `json:"Status"`
	Title                string               `json:"Title"`
	Number               string               `json:"Number"`
	Year                 int                  `json:"Year"`
	Rating               float64              `json:"Rating"`
	RuntimeSeconds       int64                `json:"RuntimeSeconds"`
	PosterPath           string               `json:"PosterPath"`
	LandscapePath        string               `json:"LandscapePath"`
	CoverURL             string               `json:"cover_url"`
	AdditionalPartsCount int                  `json:"additional_parts_count"`
	Television           *adminWallTelevision `json:"television,omitempty"`
}

// adminWallItem projects stored metadata into the compact list response shape.
func adminWallItem(movie store.Movie) adminWallMovie {
	item := adminWallMovie{
		ID: movie.ID, LibraryID: movie.LibraryID, SourcePath: movie.SourcePath,
		SourceProtocol: movie.SourceProtocol, SourceContainer: movie.SourceContainer,
		Status: movie.Status, Title: movie.Title, Number: movie.Number,
		Year: movie.Year, Rating: movie.Rating, RuntimeSeconds: movie.RuntimeSeconds,
		PosterPath: movie.PosterPath, LandscapePath: movie.LandscapePath,
		CoverURL: movie.CoverURL, AdditionalPartsCount: len(movie.AdditionalParts),
	}
	if movie.Television != nil {
		item.Television = &adminWallTelevision{
			Title: movie.Television.Title, Year: movie.Television.Year,
			Season: movie.Television.Season, Episode: movie.Television.Episode,
		}
	}
	return item
}

// adminItems lists visible movies and optionally returns a compact card-oriented projection.
func (a *App) adminItems(c *gin.Context) {
	wallFields := strings.EqualFold(strings.TrimSpace(c.Query("fields")), "wall")
	limit, _ := strconv.Atoi(c.DefaultQuery("limit", "100"))
	if limit < 1 || limit > 1000 {
		limit = 100
	}
	offset, _ := strconv.Atoi(c.DefaultQuery("offset", "0"))
	if offset < 0 {
		offset = 0
	}
	// library_id 为 0/缺省表示「全部媒体库」——媒体墙的库筛选 Tab 走这里。
	libraryID, _ := strconv.ParseInt(c.Query("library_id"), 10, 64)
	// 按刮削结果筛选时默认不限状态：刮削失败/待确认的条目多数仍是 pending，
	// 若沿用「只显示可播放」的默认口径，用户会看到筛选结果是空的。
	status := c.Query("status")
	if c.Query("scrape") != "" && status == "" {
		status = store.StatusAll
	}
	query := store.AdminQuery{
		LibraryID:  libraryID,
		MediaType:  c.Query("media_type"),
		Term:       c.Query("search"),
		Status:     status,
		Protocol:   strings.ToLower(c.Query("source_protocol")),
		Genre:      c.Query("genre"),
		Tag:        c.Query("tag"),
		Studio:     c.Query("studio"),
		Person:     c.Query("person"),
		Collection: c.Query("collection"),
		Scrape:     c.Query("scrape"),
		SortBy:     c.DefaultQuery("sort", "title"),
		Desc:       strings.EqualFold(c.Query("order"), "desc"),
		Limit:      limit,
		Offset:     offset,
	}
	if raw := c.Query("favorite"); raw != "" {
		if raw != "true" && raw != "false" {
			c.JSON(400, gin.H{"error": "无效的收藏筛选参数"})
			return
		}
		favorite := raw == "true"
		query.Favorite = &favorite
	}
	if strings.EqualFold(query.SortBy, "random") {
		seed, err := strconv.ParseUint(c.Query("seed"), 10, 31)
		if err != nil || seed == 0 {
			seed = 1
		}
		query.RandomSeed = uint32(seed)
	}
	key := responseKey("adminitems", a.cacheScope(libraryID), a.db.ScrapeVersion(libraryID), a.db.UserDataVersion(), query, wallFields)
	a.cachedResponseContext(c, key, 15*time.Second, func(ctx context.Context) ([]byte, error) {
		ms, total, err := a.db.SearchAdminContext(ctx, query)
		if err != nil {
			return nil, err
		}
		// 媒体墙需要观看状态（已看/收藏/进度）做角标与进度条。
		ids := make([]int64, 0, len(ms))
		for _, movie := range ms {
			ids = append(ids, movie.ID)
		}
		dataMap, err := a.db.DataFor(ids)
		if err != nil {
			return nil, err
		}
		userData := make(map[string]gin.H, len(dataMap))
		for id, data := range dataMap {
			item := gin.H{
				"played": data.Played, "favorite": data.IsFavorite,
				"position_ticks": data.PositionTicks,
			}
			if !wallFields {
				item["play_count"] = data.PlayCount
			}
			userData[strconv.FormatInt(id, 10)] = item
		}
		imageTags := make(map[string]gin.H, len(ms))
		for index, movie := range ms {
			movie = a.movieCovers(movie)
			ms[index] = movie
			tags := gin.H{}
			if movie.PosterPath != "" {
				tags["Primary"] = a.posterTag(movie.PosterPath)
			}
			if movie.LandscapePath != "" {
				tags["Thumb"] = a.posterTag(movie.LandscapePath)
			}
			if len(tags) > 0 {
				imageTags[strconv.FormatInt(movie.ID, 10)] = tags
			}
		}
		var items any = ms
		if wallFields {
			// The full movie objects remain the default API contract. This opt-in keeps repeated card lists small.
			wallItems := make([]adminWallMovie, len(ms))
			for index, movie := range ms {
				wallItems[index] = adminWallItem(movie)
			}
			items = wallItems
		}
		return json.Marshal(gin.H{"items": items, "total": total, "limit": limit, "offset": offset, "userdata": userData, "image_tags": imageTags})
	})
}

func (a *App) adminDelete(c *gin.Context) {
	if !a.claimNFORequest(c, "delete") {
		return
	}
	defer a.releaseNFO("delete")
	if !a.configEditMu.TryLock() {
		c.JSON(http.StatusConflict, gin.H{"error": "正在保存配置，请稍后重试"})
		return
	}
	defer a.configEditMu.Unlock()

	id, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "not found"})
		return
	}
	movie, err := a.db.Movie(id)
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "not found"})
		return
	}
	lib, err := a.db.Library(movie.LibraryID)
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "媒体库不存在"})
		return
	}

	ctx, cancel := context.WithTimeout(a.rootCtx, 2*time.Minute)
	defer cancel()

	if _, err := a.deleteMovieWithFiles(ctx, movie, lib); err != nil {
		slog.Error("删除影片失败", "id", id, "error", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}

	c.Status(http.StatusNoContent)
}

func (a *App) adminManual(c *gin.Context) {
	if !a.claimNFORequest(c, "manual") {
		return
	}
	defer a.releaseNFO("manual")
	var req struct {
		LibraryID     int64    `json:"library_id"`
		SourcePath    string   `json:"source_path"`
		SourceURL     string   `json:"source_url"`
		Title         string   `json:"title"`
		Year          int      `json:"year"`
		Plot          string   `json:"plot"`
		Number        string   `json:"number"`
		OriginalTitle string   `json:"original_title"`
		Director      string   `json:"director"`
		Series        string   `json:"series"`
		Maker         string   `json:"maker"`
		Label         string   `json:"label"`
		PosterPath    string   `json:"poster_path"`
		BackdropPath  string   `json:"backdrop_path"`
		Genres        []string `json:"genres"`
		Tags          []string `json:"tags"`
		Studios       []string `json:"studios"`
	}
	if c.ShouldBindJSON(&req) != nil || req.SourcePath == "" || req.Title == "" || !scanner.ValidHTTP(req.SourceURL) {
		c.JSON(400, gin.H{"error": "source_path、title 和 http(s) source_url required"})
		return
	}
	req.SourcePath = filepath.Clean(req.SourcePath)
	if !strings.EqualFold(filepath.Ext(req.SourcePath), ".strm") {
		c.JSON(400, gin.H{"error": "补录目标必须是 .strm 文件"})
		return
	}
	libraries, err := a.db.DirectoryLibraries()
	if err != nil {
		c.JSON(500, gin.H{"error": err.Error()})
		return
	}
	var libraryRoot string
	for _, library := range libraries {
		if req.LibraryID != 0 && library.ID != req.LibraryID {
			continue
		}
		root := library.RootForPath(req.SourcePath)
		if root != "" && isPathInsideLibrary(root, req.SourcePath) {
			libraryRoot = root
			req.LibraryID = library.ID
			break
		}
	}
	if libraryRoot == "" {
		c.JSON(400, gin.H{"error": "补录路径必须位于启用的目录媒体库内，且上级目录必须已存在"})
		return
	}
	nfoPath := strings.TrimSuffix(req.SourcePath, filepath.Ext(req.SourcePath)) + ".nfo"
	for _, target := range []string{req.SourcePath, nfoPath, nfoPath + ".tmp"} {
		info, err := os.Lstat(target)
		if (err == nil && !info.Mode().IsRegular()) || (err != nil && !errors.Is(err, os.ErrNotExist)) {
			c.JSON(400, gin.H{"error": "补录目标与 NFO 路径必须可写入普通文件"})
			return
		}
	}
	if err := os.WriteFile(req.SourcePath, []byte(req.SourceURL+"\n"), 0644); err != nil {
		c.JSON(400, gin.H{"error": err.Error()})
		return
	}
	meta := nfo.FromFields(req.Title, req.Year)
	meta.Number = req.Number
	meta.OriginalTitle = req.OriginalTitle
	meta.Plot = req.Plot
	meta.Director = req.Director
	meta.Series = req.Series
	meta.Maker = req.Maker
	meta.Label = req.Label
	meta.Genres = req.Genres
	meta.Tags = req.Tags
	meta.Studios = req.Studios
	if err := nfo.SaveAtomic(nfoPath, meta); err != nil {
		c.JSON(500, gin.H{"error": err.Error()})
		return
	}
	size, mtime := scanner.SourceStat(req.SourcePath)
	u, _ := url.Parse(req.SourceURL)
	m := store.Movie{LibraryID: req.LibraryID, SourcePath: req.SourcePath, SourceProtocol: strings.ToLower(u.Scheme), SourceContainer: strings.TrimPrefix(strings.ToLower(filepath.Ext(u.Path)), "."), Status: "manual", NFOPath: nfoPath, OutputDir: filepath.Dir(req.SourcePath), Number: req.Number, Title: req.Title, OriginalTitle: req.OriginalTitle, Year: req.Year, Plot: req.Plot, Director: req.Director, Series: req.Series, Maker: req.Maker, Label: req.Label, Genres: req.Genres, Tags: req.Tags, Studios: req.Studios, PosterPath: req.PosterPath, BackdropPath: req.BackdropPath}
	a.invalidateDiskPaths([]string{m.SourcePath, m.NFOPath, m.PosterPath, m.BackdropPath, m.LandscapePath}, false)
	id, err := a.db.UpsertMovie(m, size, mtime)
	if err == nil {
		err = a.db.BumpVersion(req.LibraryID)
	}

	if err != nil {
		c.JSON(500, gin.H{"error": err.Error()})
		return
	}
	slog.Info("手动补录入库", "movie_id", id, "title", req.Title, "path", req.SourcePath)
	c.JSON(200, gin.H{"id": id, "status": "success"})
}

func (a *App) adminEdit(c *gin.Context) {
	if !a.claimNFORequest(c, "edit") {
		return
	}
	defer a.releaseNFO("edit")
	id, e := strconv.ParseInt(c.Param("id"), 10, 64)
	if e != nil {
		c.JSON(404, gin.H{"error": "not found"})
		return
	}
	m, e := a.db.Movie(id)
	if e != nil {
		c.JSON(404, gin.H{"error": "not found"})
		return
	}
	var req struct {
		Number *string `json:"number"`
		Title  *string `json:"title"`
		Plot   *string `json:"plot"`
		Year   *int    `json:"year"`
	}
	if c.ShouldBindJSON(&req) != nil {
		c.JSON(400, gin.H{"error": "invalid json"})
		return
	}
	nfoPath := strings.TrimSpace(m.NFOPath)
	if nfoPath == "" {
		nfoPath = strings.TrimSuffix(m.SourcePath, filepath.Ext(m.SourcePath)) + ".nfo"
	}
	// 走标签级更新而不是「读成结构体 → 整体重写」：NFO 里可能有外部工具写的
	// 扩展标签，整体重写会静默丢掉它们（见 internal/nfo/update.go 的说明）；
	// UpdateScraped 在 NFO 文件尚不存在时也会原子新建，支持对 pending 待补录条目先补番号再刮削。
	fields := nfo.ScrapeFields{Overwrite: true, ManualEdit: true}
	if req.Number != nil {
		fields.Number = strings.TrimSpace(*req.Number)
	}
	if req.Title != nil {
		fields.Title = strings.TrimSpace(*req.Title)
	}
	if req.Plot != nil {
		fields.Plot = *req.Plot
	}
	if req.Year != nil {
		fields.Year = *req.Year
	}
	if fields.Number == "" && fields.Title == "" && fields.Plot == "" && fields.Year == 0 {
		c.JSON(400, gin.H{"error": "没有可写入的字段"})
		return
	}
	if e = nfo.UpdateScraped(nfoPath, fields); e != nil {
		c.JSON(500, gin.H{"error": e.Error()})
		return
	}
	if m.NFOPath == "" {
		m.NFOPath = nfoPath
	}
	if fields.Number != "" {
		m.Number = fields.Number
	}
	if fields.Title != "" {
		m.Title = fields.Title
	}
	if fields.Plot != "" {
		m.Plot = fields.Plot
	}
	if fields.Year > 0 {
		m.Year = fields.Year
	}
	if m.Status == "pending" && m.Title != "" {
		m.Status = "manual"
	}
	size, mtime := scanner.SourceStat(m.SourcePath)
	a.invalidateMovieDisk(m.ID)
	a.invalidateDiskPaths([]string{nfoPath}, false)
	_, e = a.db.UpsertMovie(m, size, mtime)
	if e == nil {
		e = a.db.BumpVersion(m.LibraryID)
	}

	if e != nil {
		c.JSON(500, gin.H{"error": e.Error()})
		return
	}
	c.JSON(200, gin.H{"status": "success"})
}

func (a *App) adminReread(c *gin.Context) {
	if !a.claimNFORequest(c, "reread") {
		return
	}
	defer a.releaseNFO("reread")
	id, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil {
		c.JSON(404, gin.H{"error": "not found"})
		return
	}
	movie, err := a.db.Movie(id)
	if err != nil {
		c.JSON(404, gin.H{"error": "not found"})
		return
	}
	libraries, err := a.db.DirectoryLibraries()
	if err != nil {
		c.JSON(500, gin.H{"error": err.Error()})
		return
	}
	var library store.Library
	for _, candidate := range libraries {
		if candidate.ID == movie.LibraryID {
			library = candidate
			break
		}
	}
	if library.ID == 0 {
		c.JSON(404, gin.H{"error": "library not found"})
		return
	}
	// 单文件重扫：整库重扫在「点一条重读源」这种场景下代价过高，
	// 且会顺带触发 DeleteMissingSources，风险与收益不成比例。
	a.invalidateMovieDisk(id)
	if _, err = scanner.RescanOne(a.db, library, movie.SourcePath); err != nil {
		c.JSON(500, gin.H{"error": err.Error()})
		return
	}
	a.invalidateMovieDisk(id)
	movie, err = a.db.Movie(id)
	if err != nil {
		c.JSON(404, gin.H{"error": "source no longer indexed"})
		return
	}

	movie, playable := currentMovieSource(movie, movie.SourcePath)
	c.JSON(200, gin.H{"status": movie.Status, "protocol": movie.SourceProtocol, "playable": playable && movie.IsVisible()})
}

func saveUploadedWebP(header *multipart.FileHeader, destination string) error {
	file, err := header.Open()
	if err != nil {
		return err
	}
	defer file.Close()
	return imageutil.EncodeWebP(file, destination+".tmp")
}

func (a *App) adminImage(c *gin.Context) {
	if !a.claimNFORequest(c, "image") {
		return
	}
	defer a.releaseNFO("image")
	id, _ := strconv.ParseInt(c.Param("id"), 10, 64)
	m, e := a.db.Movie(id)
	if e != nil {
		c.Status(404)
		return
	}
	f, e := c.FormFile("file")
	if e != nil {
		c.JSON(400, gin.H{"error": "file required"})
		return
	}
	kind := strings.ToLower(c.Param("kind"))
	names := map[string]string{"poster": "poster.webp", "primary": "poster.webp", "backdrop": "fanart.webp", "fanart": "fanart.webp", "landscape": "landscape.webp"}
	name, ok := names[kind]
	if !ok {
		c.JSON(400, gin.H{"error": "unsupported image kind"})
		return
	}
	dest := imageutil.MovieImageDestination(m.SourcePath, m.OutputDir, strings.TrimSuffix(name, ".webp"))
	if e = saveUploadedWebP(f, dest); e != nil {
		c.JSON(500, gin.H{"error": e.Error()})
		return
	}
	if e = os.Rename(dest+".tmp", dest); e != nil {
		c.JSON(500, gin.H{"error": e.Error()})
		return
	}
	switch kind {
	case "poster", "primary":
		m.PosterPath = dest
	case "backdrop", "fanart":
		m.BackdropPath = dest
		m.BackdropPaths = imageutil.FindMovieImages(m.SourcePath, m.OutputDir, func(path string) bool {
			info, err := os.Stat(path)
			return err == nil && !info.IsDir()
		}).Backdrops
	case "landscape":
		m.LandscapePath = dest
	}
	// 同名图片被覆盖，立即失效它的 tag 缓存，否则客户端几分钟内仍拿旧图。
	a.invalidateImageTag(dest)
	size, mtime := scanner.SourceStat(m.SourcePath)
	a.invalidateMovieDisk(m.ID)
	_, e = a.db.UpsertMovie(m, size, mtime)
	if e == nil {
		e = a.db.BumpVersion(m.LibraryID)
	}

	if e != nil {
		c.JSON(500, gin.H{"error": e.Error()})
		return
	}
	c.JSON(200, gin.H{"status": "success", "path": dest})
}

func (a *App) adminSettings(c *gin.Context) {
	cfg := a.configSnapshot()
	settings := gin.H{
		"listen":                  cfg.Addr(),
		"db_path":                 cfg.DBPath,
		"debug":                   cfg.Debug,
		"cache":                   "redis",
		"redis_addr":              cfg.RedisAddr,
		"redis_db":                cfg.RedisDB,
		"redis_online":            true,
		"redis_failures":          uint64(0),
		"cache_stats":             a.cache.Stats(),
		"library_monitor_mode":    cfg.MonitorMode(),
		"disable_library_monitor": cfg.DisableLibraryMonitor,
	}
	// 探一次真实连通性：缓存故障时请求仍按未命中继续，只有这里能看出后端已经不可用。
	// 探活自带超时预算（见 cache.Redis），不会因为 Redis 卡死把设置页一起拖住。
	if reporter, ok := a.cache.Backend().(cache.HealthReporter); ok {
		online, failures := reporter.Health()
		settings["redis_online"], settings["redis_failures"] = online, failures
	}
	c.JSON(200, settings)
}

func (a *App) adminTasks(c *gin.Context) {
	a.taskMu.Lock()
	items := append([]task(nil), a.tasks...)
	a.taskMu.Unlock()
	running := false
	for _, item := range items {
		if item.Status == "running" {
			running = true
			break
		}
	}
	c.JSON(200, gin.H{"items": items, "running": running})
}

func (a *App) adminStatus(c *gin.Context) {
	const cacheKey = "admin:status"
	if raw, ok := a.imgMeta.Get(cacheKey); ok {
		c.Data(200, "application/json", raw)
		return
	}
	result := gin.H{}
	for _, status := range []string{"success", "manual", "pending", "incompatible"} {
		count, err := a.db.CountByStatus(status)
		if err != nil {
			c.JSON(500, gin.H{"error": err.Error()})
			return
		}
		result[status] = count
	}
	body, err := json.Marshal(result)
	if err != nil {
		c.JSON(500, gin.H{"error": err.Error()})
		return
	}
	a.imgMeta.Set(cacheKey, body, 3*time.Second)
	c.Data(200, "application/json", body)
}

func (a *App) adminProbe(c *gin.Context) {
	v, e := a.db.Probes(100)
	if e != nil {
		c.JSON(500, gin.H{"error": e.Error()})
		return
	}
	c.JSON(200, gin.H{"items": v})
}

func (a *App) adminClearProbes(c *gin.Context) {
	if err := a.clearDiagnosticProbes(); err != nil {
		c.JSON(500, gin.H{"error": err.Error()})
		return
	}
	c.Status(http.StatusNoContent)
}

// —— API 密钥管理：密钥可作 X-Emby-Token / api_key 直接调用 Emby 接口 ——

func (a *App) adminAPIKeys(c *gin.Context) {
	keys, err := a.db.APIKeys()
	if err != nil {
		c.JSON(500, gin.H{"error": err.Error()})
		return
	}
	c.JSON(200, gin.H{"items": keys, "total": len(keys)})
}

func (a *App) adminCreateAPIKey(c *gin.Context) {
	var req struct {
		Name string `json:"name"`
	}
	if c.ShouldBindJSON(&req) != nil || strings.TrimSpace(req.Name) == "" {
		c.JSON(400, gin.H{"error": "name required"})
		return
	}
	key, err := a.db.CreateAPIKey(req.Name)
	if err != nil {
		c.JSON(500, gin.H{"error": err.Error()})
		return
	}
	slog.Info("创建 API 密钥", "name", key.Name)
	c.JSON(200, key)
}

func (a *App) adminDeleteAPIKey(c *gin.Context) {
	key := c.Param("key")
	if err := a.db.DeleteAPIKey(key); err != nil {
		if store.NotFound(err) {
			c.JSON(404, gin.H{"error": "key not found"})
			return
		}
		c.JSON(500, gin.H{"error": err.Error()})
		return
	}
	a.cache.Delete("apikey:" + key)
	prefix := key
	if len(prefix) > 8 {
		prefix = prefix[:8]
	}
	slog.Info("删除 API 密钥", "key_prefix", prefix)
	c.Status(http.StatusNoContent)
}
