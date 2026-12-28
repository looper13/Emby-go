package server

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"sort"
	"strconv"

	"github.com/gin-gonic/gin"

	"emby-go/internal/scanner"
	"emby-go/internal/scraper"
	"emby-go/internal/store"
)

const libraryAutoScrapeSettingPrefix = "scrape.auto_new."

// adminLibraryView adds per-library options that are stored separately from the core library record.
type adminLibraryView struct {
	store.Library
	AutoScrapeNew bool `json:"auto_scrape_new"`
}

// libraryAutoScrapeSettingKey returns the persisted opt-in setting name for one directory library.
// id is the positive library identifier. The returned key is stored in the existing settings table.
func libraryAutoScrapeSettingKey(id int64) string {
	return libraryAutoScrapeSettingPrefix + strconv.FormatInt(id, 10)
}

// adminLibraryAutoScrape reads whether newly indexed items should be submitted after a scan.
// c contains an authenticated administrator request with a directory-library identifier.
func (a *App) adminLibraryAutoScrape(c *gin.Context) {
	id, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil || id <= 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid library id"})
		return
	}
	if err := a.db.RequireDirectory(id); err != nil {
		if store.NotFound(err) {
			c.JSON(http.StatusNotFound, gin.H{"error": "library not found"})
		} else {
			c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		}
		return
	}
	settings, err := a.db.Settings()
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "library scraping setting unavailable"})
		return
	}
	enabled, _ := strconv.ParseBool(settings[libraryAutoScrapeSettingKey(id)])
	c.JSON(http.StatusOK, gin.H{"library_id": id, "enabled": enabled})
}

// adminSetLibraryAutoScrape persists the administrator's per-library opt-in setting.
// c contains the library identifier and a JSON object with one enabled boolean field.
func (a *App) adminSetLibraryAutoScrape(c *gin.Context) {
	id, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil || id <= 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid library id"})
		return
	}
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 4096)
	decoder := json.NewDecoder(c.Request.Body)
	decoder.DisallowUnknownFields()
	var request struct {
		Enabled *bool `json:"enabled"`
	}
	if err := decoder.Decode(&request); err != nil || request.Enabled == nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "provide only enabled (boolean)"})
		return
	}
	if decoder.Decode(new(any)) != io.EOF {
		c.JSON(http.StatusBadRequest, gin.H{"error": "request must contain one JSON object"})
		return
	}
	if err := a.db.RequireDirectory(id); err != nil {
		if store.NotFound(err) {
			c.JSON(http.StatusNotFound, gin.H{"error": "library not found"})
		} else {
			c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		}
		return
	}
	if err := a.db.SetSetting(libraryAutoScrapeSettingKey(id), strconv.FormatBool(*request.Enabled)); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "library scraping setting could not be saved"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"library_id": id, "enabled": *request.Enabled})
}

// startAutoScrapeAfterScan starts one background task for newly indexed items in opted-in libraries.
// sources are committed scan additions with their owning library identifiers and STRM paths.
func (a *App) startAutoScrapeAfterScan(sources []scanner.AddedSource) {
	if len(sources) == 0 {
		return
	}
	settings, err := a.db.Settings()
	if err != nil {
		slog.Warn("新入库自动刮削设置不可用", "error", err)
		return
	}
	addedLibraryByMovie := make(map[int64]int64, len(sources))
	ids := make([]int64, 0, len(sources))
	for _, source := range sources {
		enabled, _ := strconv.ParseBool(settings[libraryAutoScrapeSettingKey(source.LibraryID)])
		if !enabled {
			continue
		}
		id, err := a.db.MovieIDByPath(source.Path)
		if err != nil {
			if !store.NotFound(err) {
				slog.Warn("无法读取新入库影片编号，跳过自动刮削", "library_id", source.LibraryID, "error", err)
			}
			continue
		}
		if _, exists := addedLibraryByMovie[id]; exists {
			continue
		}
		addedLibraryByMovie[id] = source.LibraryID
		ids = append(ids, id)
	}
	if len(ids) == 0 {
		return
	}
	movies, err := a.db.MoviesByIDs(ids)
	if err != nil {
		slog.Warn("无法读取新入库影片，跳过自动刮削", "error", err)
		return
	}
	candidates := ids[:0]
	for _, id := range ids {
		movie, exists := movies[id]
		if !exists || movie.LibraryID != addedLibraryByMovie[id] || movie.Status != "pending" || movie.NFOPath != "" {
			continue
		}
		candidates = append(candidates, id)
	}
	if len(candidates) == 0 {
		return
	}
	sort.Slice(candidates, func(i, j int) bool { return candidates[i] < candidates[j] })
	cfg := a.scrapeConfig()
	if !cfg.Configured() {
		slog.Info("新入库自动刮削已跳过：未配置 MetaTube", "candidates", len(candidates))
		return
	}
	if !a.beginScrape("scan_discovery", len(candidates)) {
		slog.Info("新入库自动刮削已跳过：刮削任务正在进行", "candidates", len(candidates))
		return
	}
	if !a.claimNFO("scrape") {
		a.endScrape(nil)
		slog.Info("新入库自动刮削已跳过：媒体库正被其他任务占用", "candidates", len(candidates))
		return
	}
	slog.Info("新入库自动刮削已启动", "candidates", len(candidates))
	go func() {
		if err := a.executeScrape(cfg, scraper.RunOptions{OnlyMissing: true, MovieIDs: candidates, Overwrite: false}); err != nil {
			slog.Warn("新入库自动刮削结束时有错误", "error", err)
		}
	}()
}
