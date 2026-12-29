package server

import (
	"errors"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"emby-go/internal/store"
	"github.com/gin-gonic/gin"
)

const (
	maxHLSPlaylistBytes = 1 << 20
	maxHLSSessionCount  = 64
	maxHLSResourceCount = 8192
	maxHLSResourceBytes = 1 << 20
	hlsProxySessionTTL  = 30 * time.Minute
	// hlsProxyAuthCacheTTL 单个 HLS 会话内分片授权结果的短时缓存时长。
	hlsProxyAuthCacheTTL = 5 * time.Second
)

var hlsURIAttribute = regexp.MustCompile(`URI="([^"]*)"`)

// hlsProxyAuthCache 缓存一次分片授权校验得到的用户和代理设置。
// 仅在 accessVersion、libraryVersion、movieVersion 均未变化且未超过 TTL 时复用，
// 因此权限撤销、用户禁用、影片删除与媒体库设置修改都会立即令缓存失效。
type hlsProxyAuthCache struct {
	user          store.User
	settings      proxyPlaybackSettings
	accessVersion string
	libraryVer    string
	movieVer      string
	expires       time.Time
	valid         bool
}

// hlsProxySession scopes rewritten playlist resources to one user, item, and source.
type hlsProxySession struct {
	item      string
	userID    int64
	libraryID int64
	movieID   int64
	// mediaSourceID retains the selected version for authorization checks after source changes.
	mediaSourceID string
	sourceURL     string
	expires       time.Time
	nextID        uint64
	byteCount     int
	resources     map[string]string
	// authMu 保护 authCache，避免同一播放会话的并发分片请求发生数据竞争。
	authMu    sync.Mutex
	authCache hlsProxyAuthCache
}

// newHLSProxySession creates a bounded proxy capability and preserves its selected media source.
// item identifies the Emby route, and playbackSettings optionally supplies library and source authorization.
// It returns a random session ID or an error when the capability cannot be generated.
func (a *App) newHLSProxySession(item string, playbackSettings ...proxyPlaybackSettings) (string, error) {
	id := randomSessionID()
	if id == "" {
		return "", errors.New("生成 HLS 代理会话 ID 失败")
	}
	now := time.Now()
	a.hlsProxyMu.Lock()
	defer a.hlsProxyMu.Unlock()
	if a.hlsProxySessions == nil {
		a.hlsProxySessions = make(map[string]*hlsProxySession)
	}
	for key, session := range a.hlsProxySessions {
		if now.After(session.expires) {
			delete(a.hlsProxySessions, key)
		}
	}
	if len(a.hlsProxySessions) >= maxHLSSessionCount {
		var oldestID string
		var oldest time.Time
		for key, session := range a.hlsProxySessions {
			if oldestID == "" || session.expires.Before(oldest) {
				oldestID, oldest = key, session.expires
			}
		}
		delete(a.hlsProxySessions, oldestID)
	}
	var settings proxyPlaybackSettings
	if len(playbackSettings) != 0 {
		settings = playbackSettings[0]
	}
	a.hlsProxySessions[id] = &hlsProxySession{
		item:          item,
		userID:        a.db.UserID(),
		libraryID:     settings.libraryID,
		movieID:       settings.movieID,
		mediaSourceID: settings.mediaSourceID,
		sourceURL:     settings.sourceURL,
		expires:       now.Add(hlsProxySessionTTL),
		resources:     make(map[string]string),
	}
	return id, nil
}

func (a *App) addHLSProxyResource(item, sessionID, raw string) (string, error) {
	parsed, err := url.Parse(raw)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
		return "", errors.New("HLS 资源 URI 不是有效 HTTP 地址")
	}
	now := time.Now()
	a.hlsProxyMu.Lock()
	defer a.hlsProxyMu.Unlock()
	session := a.hlsProxySessions[sessionID]
	if session == nil || session.item != item || now.After(session.expires) {
		return "", errors.New("HLS 代理会话已失效")
	}
	if len(session.resources) >= maxHLSResourceCount {
		return "", errors.New("HLS 资源数量超过限制")
	}
	resourceURL := parsed.String()
	if session.byteCount+len(resourceURL) > maxHLSResourceBytes {
		return "", errors.New("HLS 资源地址总大小超过限制")
	}
	resourceID := "r" + strconv.FormatUint(session.nextID, 36)
	session.nextID++
	session.resources[resourceID] = resourceURL
	session.byteCount += len(resourceURL)
	session.expires = now.Add(hlsProxySessionTTL)
	return resourceID, nil
}

func (a *App) hlsProxyTarget(item, sessionID, resourceID string) (string, int64, bool) {
	now := time.Now()
	a.hlsProxyMu.Lock()
	defer a.hlsProxyMu.Unlock()
	session := a.hlsProxySessions[sessionID]
	if session == nil {
		return "", 0, false
	}
	if now.After(session.expires) {
		delete(a.hlsProxySessions, sessionID)
		return "", 0, false
	}
	if session.item != item {
		return "", 0, false
	}
	target, ok := session.resources[resourceID]
	if !ok {
		return "", 0, false
	}
	session.expires = now.Add(hlsProxySessionTTL)
	return target, session.userID, true
}

func (a *App) rewriteHLSPlaylist(c *gin.Context, item, sessionID, base string, body []byte) ([]byte, error) {
	baseURL, err := url.Parse(base)
	if err != nil || baseURL.Host == "" || (baseURL.Scheme != "http" && baseURL.Scheme != "https") {
		return nil, errors.New("HLS 播放列表地址无效")
	}
	rewriteURI := func(raw string) (string, error) {
		ref, parseErr := url.Parse(strings.TrimSpace(raw))
		if parseErr != nil {
			return "", parseErr
		}
		target := baseURL.ResolveReference(ref)
		if target.Scheme != "http" && target.Scheme != "https" {
			return raw, nil
		}
		resourceID, addErr := a.addHLSProxyResource(item, sessionID, target.String())
		if addErr != nil {
			return "", addErr
		}
		prefix := ""
		if strings.HasPrefix(strings.ToLower(c.Request.URL.Path), "/emby/") {
			prefix = "/emby"
		}
		return prefix + "/Videos/" + url.PathEscape(item) + "/hls-proxy/" + sessionID + "/" + resourceID, nil
	}
	return rewriteHLSPlaylistURIs(body, rewriteURI)
}

func rewriteHLSPlaylistURIs(body []byte, rewriteURI func(string) (string, error)) ([]byte, error) {
	content := strings.TrimPrefix(string(body), "\uFEFF")
	playlist := strings.TrimSpace(content)
	header, _, _ := strings.Cut(playlist, "\n")
	if strings.TrimSpace(header) != "#EXTM3U" {
		return nil, errors.New("响应不是有效的 HLS 播放列表")
	}
	var out strings.Builder
	for _, chunk := range strings.SplitAfter(content, "\n") {
		if chunk == "" {
			continue
		}
		line, ending := splitHLSLineEnding(chunk)
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "#") {
			if err := validateHLSURIAttributes(trimmed); err != nil {
				return nil, err
			}
			var rewriteErr error
			line = hlsURIAttribute.ReplaceAllStringFunc(line, func(attribute string) string {
				if rewriteErr != nil {
					return attribute
				}
				match := hlsURIAttribute.FindStringSubmatch(attribute)
				rewritten, uriErr := rewriteURI(match[1])
				if uriErr != nil {
					rewriteErr = uriErr
					return attribute
				}
				return `URI="` + rewritten + `"`
			})
			if rewriteErr != nil {
				return nil, rewriteErr
			}
		} else if trimmed != "" {
			leading := len(line) - len(strings.TrimLeft(line, " \t"))
			trailing := line[len(strings.TrimRight(line, " \t")):]
			rewritten, rewriteErr := rewriteURI(trimmed)
			if rewriteErr != nil {
				return nil, rewriteErr
			}
			line = line[:leading] + rewritten
			line += trailing
		}
		out.WriteString(line)
		out.WriteString(ending)
	}
	return []byte(out.String()), nil
}

// 浏览器会容忍未加引号的 URI，代理必须拒绝它，防止密钥绕过改写直连。
func validateHLSURIAttributes(line string) error {
	_, attributes, found := strings.Cut(line, ":")
	if !found {
		return nil
	}
	validate := func(attribute string) error {
		trim := func(value string) string {
			return strings.TrimFunc(value, func(r rune) bool { return unicode.IsSpace(r) || r == '\uFEFF' })
		}
		attribute = trim(attribute)
		name, _, found := strings.Cut(attribute, "=")
		if !found || !strings.EqualFold(trim(name), "URI") {
			return nil
		}
		if !strings.HasPrefix(attribute, `URI="`) || !strings.HasSuffix(attribute, `"`) || strings.Count(attribute, `"`) != 2 {
			return errors.New("HLS URI 必须使用规范的双引号属性")
		}
		return nil
	}
	start, quoted := 0, false
	for i := range len(attributes) {
		switch attributes[i] {
		case '"':
			quoted = !quoted
		case ',':
			if !quoted {
				if err := validate(attributes[start:i]); err != nil {
					return err
				}
				start = i + 1
			}
		}
	}
	if quoted {
		return errors.New("HLS 属性引号不完整")
	}
	return validate(attributes[start:])
}

func splitHLSLineEnding(chunk string) (string, string) {
	if !strings.HasSuffix(chunk, "\n") {
		return chunk, ""
	}
	line := strings.TrimSuffix(chunk, "\n")
	if strings.HasSuffix(line, "\r") {
		return strings.TrimSuffix(line, "\r"), "\r\n"
	}
	return line, "\n"
}

func isHLSResponse(resp *http.Response) bool {
	if resp == nil {
		return false
	}
	contentType := strings.ToLower(resp.Header.Get("Content-Type"))
	if strings.Contains(contentType, "mpegurl") {
		return true
	}
	return resp.Request != nil && resp.Request.URL != nil && strings.EqualFold(path.Ext(resp.Request.URL.Path), ".m3u8")
}

// hlsProxyResource revalidates the original user and source before proxying one playlist resource.
// c provides item, session capability, and resource identifiers. The resource target comes only from the session.
// It writes a proxied response or returns 404 when the capability or original source is no longer authorized.
// 会话归属、会话过期与资源白名单每次请求都会校验；昂贵的用户/权限/媒体库查询在同一授权版本下缓存 5 秒。
func (a *App) hlsProxyResource(c *gin.Context) {
	item, sessionID, resourceID := c.Param("id"), c.Param("session"), c.Param("resource")
	target, userID, ok := a.hlsProxyTarget(item, sessionID, resourceID)
	if !ok {
		c.Status(404)
		return
	}
	owner := &App{appState: a.appState, db: a.db.ForUser(userID)}
	a.hlsProxyMu.Lock()
	session := a.hlsProxySessions[sessionID]
	a.hlsProxyMu.Unlock()
	if session == nil || session.userID != userID {
		c.Status(http.StatusNotFound)
		return
	}

	// 版本键只读取原子计数器与进程内快照（不查 SQLite）：访问策略/用户启停变化会推进
	// AccessVersion，媒体库配置修改推进 gversion，影片更新/删除推进 MovieMetadataVersion。
	accessVersion := a.db.AccessVersion()
	libraryVer := a.db.Version("g:version")
	movieVer := a.db.MovieMetadataVersion(session.movieID)

	session.authMu.Lock()
	cached := session.authCache
	if cached.valid && time.Now().Before(cached.expires) &&
		cached.accessVersion == accessVersion && cached.libraryVer == libraryVer && cached.movieVer == movieVer {
		settings := cached.settings
		session.authMu.Unlock()
		owner.proxyRemoteWithHLSSession(c, target, sessionID, settings)
		return
	}
	session.authMu.Unlock()

	settings, ok := a.authorizeHLSProxySession(owner, session, item)
	session.authMu.Lock()
	session.authCache = hlsProxyAuthCache{
		settings:      settings,
		accessVersion: accessVersion,
		libraryVer:    libraryVer,
		movieVer:      movieVer,
		expires:       time.Now().Add(hlsProxyAuthCacheTTL),
		// 失败结果不缓存，让紧随其后的重试能立即重新检查。
		valid: ok,
	}
	session.authMu.Unlock()
	if !ok {
		c.Status(http.StatusNotFound)
		return
	}
	owner.proxyRemoteWithHLSSession(c, target, sessionID, settings)
}

// authorizeHLSProxySession 执行一次完整的 HLS 分片权限与媒体库代理设置检查。
// owner 绑定会话所属用户的数据库视图，session 提供会话保存的来源边界，item 为请求路径中的条目 id。
// 返回带请求头的代理设置及校验是否通过；校验失败时调用方应返回 404。
func (a *App) authorizeHLSProxySession(owner *App, session *hlsProxySession, item string) (proxyPlaybackSettings, bool) {
	var settings proxyPlaybackSettings
	settings.libraryID, settings.sourceURL = session.libraryID, session.sourceURL
	settings.movieID = session.movieID
	settings.mediaSourceID = session.mediaSourceID

	user, err := owner.db.User(session.userID)
	if err != nil || user.Disabled {
		return settings, false
	}
	if !owner.canAccessItem(item) {
		return settings, false
	}
	movie, _, _, valid := owner.resolveSelectedPlaybackTarget(item, settings.mediaSourceID)
	if !valid || !movie.IsVisible() {
		return settings, false
	}
	if settings.movieID != 0 && settings.movieID != movie.ID {
		selected, err := owner.db.Movie(settings.movieID)
		if err != nil || !selected.IsVisible() || !owner.db.CanAccessLibrary(selected.LibraryID) {
			return settings, false
		}
		movie = selected
	}
	if settings.libraryID != 0 {
		library, err := owner.db.Library(settings.libraryID)
		if err != nil || movie.LibraryID != settings.libraryID || !library.Enabled || !library.IsDirectory() || !library.ProxyEnabled {
			return settings, false
		}
		settings.headers = library.ProxyHeaders
	}
	return settings, true
}
