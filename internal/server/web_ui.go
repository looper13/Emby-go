package server

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"io/fs"
	"mime"
	"net/http"
	"path"
	"regexp"
	"strconv"
	"strings"
	"sync"

	"github.com/gin-gonic/gin"
)

var webUIFiles = loadWebUIAssets()

var webUIHashedName = regexp.MustCompile(`[-.][A-Za-z0-9_-]{8,}\.[A-Za-z0-9]+$`)

type webUIBuildInfo struct {
	SchemaVersion int    `json:"schemaVersion"`
	BuiltAt       string `json:"builtAt"`
	Source        struct {
		Commit string `json:"commit"`
		Dirty  bool   `json:"dirty"`
	} `json:"source"`
	Files []webUIBuildFile `json:"files"`
}

type webUIBuildFile struct {
	Path      string `json:"path"`
	SHA256    string `json:"sha256"`
	Size      int64  `json:"size"`
	Immutable bool   `json:"immutable"`
}

// webUICachedAsset 缓存编译期不可变静态资源的响应元数据与字节内容，避免每次请求重复计算 SHA-256 与解析 build-info.json。
type webUICachedAsset struct {
	data         []byte
	gzipData     []byte // 非空时表示已预压缩的 gzip 字节，供声明 Accept-Encoding: gzip 的客户端直接使用
	contentType  string
	digest       string
	gzipDigest   string
	cacheControl string
}

// isStaticEmbeddedWebUI 判断给定文件系统是否为编译期只读嵌入的前端资源（即 staticWebUIFS）。
func isStaticEmbeddedWebUI(files fs.FS) bool {
	if files == nil {
		return false
	}
	marker, ok := files.(interface{ isStaticEmbeddedWebUI() bool })
	return ok && marker.isStaticEmbeddedWebUI()
}

// registerWebUIRoutes 注册前端控制台入口、历史 Vue 重定向及 `/web/ui/*` 静态资源路由。
func registerWebUIRoutes(r gin.IRoutes, files fs.FS) {
	handler := webUIHandler(files)
	for _, entry := range []string{"/", "/web", "/admin", "/web/index.html"} {
		r.GET(entry, handler)
		r.HEAD(entry, handler)
	}
	redirect := func(c *gin.Context) {
		c.Header("Cache-Control", "no-store")
		target := "/admin"
		if c.Request.URL.RawQuery != "" {
			target += "?" + c.Request.URL.RawQuery
		}
		// Browsers preserve the original fragment when Location has no fragment.
		c.Redirect(http.StatusTemporaryRedirect, target)
	}
	r.GET("/admin-vue", redirect)
	r.HEAD("/admin-vue", redirect)
	// Keep the asset root a 404 instead of Gin's automatic slash redirect.
	r.GET("/web/ui", handler)
	r.HEAD("/web/ui", handler)
	r.GET("/web/ui/*asset", handler)
	r.HEAD("/web/ui/*asset", handler)
}

func webUIHandler(files fs.FS) gin.HandlerFunc {
	staticAssets := isStaticEmbeddedWebUI(files)
	var (
		manifestOnce sync.Once
		manifestMap  map[string]webUIBuildFile
		assetCache   sync.Map
	)
	loadStaticManifest := func() map[string]webUIBuildFile {
		manifestOnce.Do(func() {
			manifestMap = parseWebUIManifest(files)
		})
		return manifestMap
	}

	return func(c *gin.Context) {
		c.Header("Cache-Control", "no-store")
		c.Header("X-Content-Type-Options", "nosniff")
		requestPath := c.Request.URL.Path
		// Build URLs are canonical: never decode or clean a path into another asset.
		if strings.Contains(c.Request.URL.EscapedPath(), "%") {
			c.Status(http.StatusNotFound)
			return
		}
		entry := requestPath == "/" || requestPath == "/web" || requestPath == "/admin" || requestPath == "/web/index.html"
		name := "index.html"
		if !entry {
			if !strings.HasPrefix(requestPath, "/web/ui/") {
				c.Status(http.StatusNotFound)
				return
			}
			name = strings.TrimPrefix(requestPath, "/web/ui/")
			if !validWebUIPath(name) {
				c.Status(http.StatusNotFound)
				return
			}
		}

		if staticAssets {
			if cached, ok := assetCache.Load(name); ok {
				serveCachedWebUIAsset(c, cached.(webUICachedAsset))
				return
			}
		}

		data, err := readWebUIFile(files, name)
		if err != nil {
			if entry {
				writeWebUIData(c, http.StatusServiceUnavailable, "text/plain; charset=utf-8", []byte("Web UI unavailable; build the frontend assets first.\n"))
			} else {
				c.Status(http.StatusNotFound)
			}
			return
		}
		contentType := webUIContentType(name)
		asset := webUICachedAsset{
			data:         data,
			contentType:  contentType,
			cacheControl: "no-store",
		}
		if !strings.HasPrefix(contentType, "text/html") {
			sum := sha256.Sum256(data)
			asset.digest = hex.EncodeToString(sum[:])
			asset.cacheControl = "no-cache"
			var immutable bool
			if staticAssets {
				immutable = webUIImmutableFromMap(loadStaticManifest(), name, asset.digest, int64(len(data)))
			} else {
				immutable = webUIImmutable(files, name, asset.digest, int64(len(data)))
			}
			if immutable {
				asset.cacheControl = "public, max-age=31536000, immutable"
			}
			// 文本类静态资源预压缩一次并缓存；非静态 FS 每次请求重算不可变判断，但压缩开销仅发生在未命中 assetCache 时。
			if strings.HasPrefix(contentType, "application/javascript") || strings.HasPrefix(contentType, "text/css") || strings.HasPrefix(contentType, "application/json") {
				compressed := gzipCompress(data)
				if len(compressed) < len(data) {
					asset.gzipData = compressed
					gzSum := sha256.Sum256(compressed)
					asset.gzipDigest = hex.EncodeToString(gzSum[:])
				}
			}
		}
		if staticAssets {
			assetCache.Store(name, asset)
		}
		serveCachedWebUIAsset(c, asset)
	}
}

// serveCachedWebUIAsset 输出已准备好的前端静态资源响应：客户端支持 gzip 且存在预压缩副本时直接发送
// gzip 字节（带独立 ETag 与 Vary: Accept-Encoding），并处理非 HTML 资源的 304 协商缓存。
func serveCachedWebUIAsset(c *gin.Context, asset webUICachedAsset) {
	data, etag := asset.data, asset.digest
	if len(asset.gzipData) > 0 {
		c.Header("Vary", "Accept-Encoding")
		if acceptsGzip(c.GetHeader("Accept-Encoding")) {
			data, etag = asset.gzipData, asset.gzipDigest
			c.Header("Content-Encoding", "gzip")
		}
	}
	if !strings.HasPrefix(asset.contentType, "text/html") {
		c.Header("Cache-Control", asset.cacheControl)
		c.Header("ETag", `"`+etag+`"`)
		if ifNoneMatchHit(c.GetHeader("If-None-Match"), etag) {
			c.Status(http.StatusNotModified)
			return
		}
	}
	writeWebUIData(c, http.StatusOK, asset.contentType, data)
}

func validWebUIPath(name string) bool {
	if !fs.ValidPath(name) || name == "." || strings.ContainsAny(name, "\\:%") {
		return false
	}
	for _, part := range strings.Split(name, "/") {
		if strings.HasPrefix(part, ".") || strings.TrimRight(part, " .") != part || strings.EqualFold(part, "build-info.json") {
			return false
		}
	}
	return !strings.EqualFold(path.Ext(name), ".map")
}

func readWebUIFile(files fs.FS, name string) ([]byte, error) {
	if files == nil {
		return nil, fs.ErrNotExist
	}
	file, err := files.Open(name)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fs.ErrNotExist
	}
	return io.ReadAll(file)
}

// parseWebUIManifest 读取并校验 `build-info.json`，返回路径唯一有效的构建文件映射；格式非法或存在重复路径时返回 nil。
func parseWebUIManifest(files fs.FS) map[string]webUIBuildFile {
	data, err := readWebUIFile(files, "build-info.json")
	if err != nil {
		return nil
	}
	var info webUIBuildInfo
	decoder := json.NewDecoder(strings.NewReader(string(data)))
	if decoder.Decode(&info) != nil || info.SchemaVersion != 1 {
		return nil
	}
	var extra any
	if decoder.Decode(&extra) != io.EOF {
		return nil
	}
	entries := make(map[string]webUIBuildFile, len(info.Files))
	duplicated := make(map[string]bool)
	for _, file := range info.Files {
		if duplicated[file.Path] {
			continue
		}
		if _, exists := entries[file.Path]; exists {
			delete(entries, file.Path)
			duplicated[file.Path] = true
			continue
		}
		entries[file.Path] = file
	}
	return entries
}

// webUIImmutableFromMap 基于已解析的构建清单校验指定资源是否满足一年期不可变缓存条件。
func webUIImmutableFromMap(manifest map[string]webUIBuildFile, name, digest string, size int64) bool {
	if manifest == nil || !webUIHashedName.MatchString(path.Base(name)) {
		return false
	}
	match, ok := manifest[name]
	return ok && match.Immutable && match.SHA256 == digest && match.Size == size
}

func webUIImmutable(files fs.FS, name, digest string, size int64) bool {
	if !webUIHashedName.MatchString(path.Base(name)) {
		return false
	}
	// Recheck bytes and the manifest on each request in dynamic/dev filesystems so a
	// dev rebuild cannot accidentally give changed or partially published content a one-year cache.
	return webUIImmutableFromMap(parseWebUIManifest(files), name, digest, size)
}

func writeWebUIData(c *gin.Context, status int, contentType string, data []byte) {
	c.Header("Content-Type", contentType)
	c.Header("Content-Length", strconv.Itoa(len(data)))
	if c.Request.Method == http.MethodHead {
		c.Status(status)
		return
	}
	c.Data(status, contentType, data)
}

func webUIContentType(name string) string {
	switch strings.ToLower(path.Ext(name)) {
	case ".html", ".htm":
		return "text/html; charset=utf-8"
	case ".js", ".mjs":
		return "application/javascript; charset=utf-8"
	case ".css":
		return "text/css; charset=utf-8"
	case ".svg":
		return "image/svg+xml"
	case ".ico":
		return "image/x-icon"
	case ".woff":
		return "font/woff"
	case ".woff2":
		return "font/woff2"
	case ".ttf":
		return "font/ttf"
	case ".otf":
		return "font/otf"
	case ".eot":
		return "application/vnd.ms-fontobject"
	default:
		if contentType := mime.TypeByExtension(path.Ext(name)); contentType != "" {
			return contentType
		}
		return "application/octet-stream"
	}
}
