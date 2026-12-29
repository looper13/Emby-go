package server

import (
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"

	"emby-go/internal/bif"
	"emby-go/internal/store"
)

// movieBIFPath returns the ordinary-media BIF sidecar path for movie. The
// sidecar always stays beside the indexed NFO, with a source-basename fallback
// for pending or manually constructed movie records.
func movieBIFPath(movie store.Movie) string {
	nfoPath := strings.TrimSpace(movie.NFOPath)
	if nfoPath == "" {
		nfoPath = strings.TrimSuffix(movie.SourcePath, filepath.Ext(movie.SourcePath)) + ".nfo"
	}
	return bif.SidecarPath(nfoPath)
}

// bifSidecar serves an authenticated Roku BIF sidecar for one ordinary movie.
// id is the numeric Emby movie identifier. Missing, malformed, or invalid BIF
// files return 404 so clients can fall back to an empty thumbnail set.
func (a *App) bifSidecar(c *gin.Context) {
	id, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil || id <= 0 {
		c.JSON(http.StatusNotFound, gin.H{"error": "not found"})
		return
	}
	movie, err := a.db.Movie(id)
	if err != nil || !movie.IsVisible() || !a.db.CanAccessLibrary(movie.LibraryID) {
		c.JSON(http.StatusNotFound, gin.H{"error": "not found"})
		return
	}
	path := movieBIFPath(movie)
	if path == "" {
		c.JSON(http.StatusNotFound, gin.H{"error": "preview not found"})
		return
	}
	if _, err := bif.ReadMetadata(path); err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "preview not found"})
		return
	}
	file, err := os.Open(path)
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "preview not found"})
		return
	}
	defer file.Close()
	stat, err := file.Stat()
	if err != nil || !stat.Mode().IsRegular() {
		c.JSON(http.StatusNotFound, gin.H{"error": "preview not found"})
		return
	}
	c.Header("Content-Type", "application/octet-stream")
	c.Header("X-Content-Type-Options", "nosniff")
	http.ServeContent(c.Writer, c.Request, "index.bif", stat.ModTime(), file)
}
