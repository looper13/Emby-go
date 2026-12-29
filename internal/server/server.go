package server

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/pprof"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gin-gonic/gin"

	"emby-go/internal/cache"
	"emby-go/internal/cloud115"
	"emby-go/internal/cloudguangya"
	"emby-go/internal/config"
	"emby-go/internal/logging"
	"emby-go/internal/metatube"
	"emby-go/internal/offline"
	"emby-go/internal/r18"
	"emby-go/internal/scheduler"
	"emby-go/internal/store"
	"emby-go/internal/subtitle"
)

type App struct {
	*appState
	db *store.Store
}

type appState struct {
	cfgMu           sync.RWMutex
	configEditMu    sync.Mutex // serializes file updates and monitor reconfiguration
	configWarnings  []string   // guarded by configEditMu; retained until monitor reconfiguration
	cfg             config.Config
	router          *gin.Engine
	cache           *cache.Managed
	scopeVersions   sync.Map
	allScopeVersion atomic.Uint64
	adminMu         sync.RWMutex // 保护 adminName：初始化/登录写，其它 handler 并发读
	adminName       string
	credentialMu    sync.Mutex
	serverID        string
	startAt         time.Time
	taskMu          sync.Mutex
	tasks           []task
	nextTaskID      int64

	// 进程内短缓存：图片 mtime tag 与 NFO 流信息解析结果，
	// 避免列表/详情请求对媒体盘反复 stat / XML 解析（媒体盘可能较慢）。
	tagMu        sync.Mutex
	tags         map[string]tagEntry
	diskVersions map[string]diskVersionRecord
	// diskVersionBase 为记录回收后的版本基线；diskVersionSeq 单调分配失效版本。
	diskVersionBase uint64
	diskVersionSeq  uint64
	nfoMu           sync.Mutex
	nfos            *nfoCache
	seasonNFOOnce   sync.Once
	seasonNFOs      *seasonNFOCache

	// 图片链路的进程内缓存：imgMeta 存「影片 id → 图片路径」「演员名 → 头像路径」
	// 这类每次请求都要的元信息（原本每张图一次 DB 查询，单连接下会串行排队）；
	// imgThumb 共用缩略图、刮削预览与 R18 图片字节，并以条目数、单条 payload 和总 payload 限制驻留内存。
	// 这类缓存只在本进程内有意义，走 Redis 每张图一次 RTT 不划算，故使用本地 LRU。
	imgMeta  *cache.Memory
	imgThumb *cache.Memory
	// imgThumbFiles persists generated resize variants independently from the R18 cover budget.
	imgThumbFiles          *cache.Files
	imageThumbDiskOnce     sync.Once
	imageThumbDiskWarnings sync.Once
	imageFlights           imageFlight
	artworkOnce            sync.Once
	artworks               *artworkCache
	// thumbSem 限制同时解码 + 缩放 + 编码的数量：纯 CPU 活，一次海报墙
	// 几百张不加限制会把 CPU 打满、拖慢其它请求。
	thumbSem chan struct{}
	// scrapeSem 限制同时向上游拉取的缩略图数量：刮削预览页一次十几张，
	// 不加限制就是十几路并发上游请求，慢上游会把 goroutine 堆起来。
	scrapeSem chan struct{}

	// 扫描进度：POST /scan 执行期间由进度回调写入，GET /scan/progress 轮询读取。
	scanMu     sync.RWMutex
	scanStatus scanStatus

	// 媒体信息探测任务状态。probeCtx 挂在 rootCtx 之下：
	// 任务在 goroutine 里跑，必须用常驻 context——用请求 context 会在 handler 返回时被取消。
	probeTaskMu sync.RWMutex
	probeStatus probeStatus
	probeCtx    context.Context
	probeCancel context.CancelFunc
	rootCtx     context.Context
	rootCancel  context.CancelFunc

	// 未实现端点的探测记录去重：客户端启动期会反复请求同一路径，
	// 只需记下「哪些端点被调用过」，避免每个 404 都写一次库。
	probeMu        sync.Mutex
	probeSeen      map[string]probeSeenEntry
	probePersistMu sync.Mutex
	probeEpoch     uint64
	probeNow       func() time.Time
	probeTokens    float64
	probeRefillAt  time.Time
	authLimiter    *authRateLimiter

	// 计划任务调度器：定义存 DB，保存后 Reload 即时生效。
	sched    *scheduler.Scheduler
	watchMu  sync.Mutex
	monitors map[int64]*libraryMonitorGroup

	// nfoGate 是「扫库 / 探测 / 刮削」三者共用的 NFO 写入通道：
	// 三者都会「读全文 → 改局部 → 原子写」同一批 NFO，并发会互相覆盖；
	// 刮削与整库扫描并行时 DeleteMissingSources 还可能误删。nfoOwner 记录当前持有者。
	nfoGate  sync.Mutex
	nfoOwner string

	// 刮削任务状态。scratchCtx 挂在 rootCtx 之下，与探测任务同样的理由：
	// 任务在 goroutine 里跑，不能用请求 context（handler 返回即取消）。
	scrapeTaskMu   sync.RWMutex
	scrapeStatus   scrapeStatus
	scrapeCtx      context.Context
	scrapeCancel   context.CancelFunc
	mediaMu        sync.Mutex
	mediaProcesses int
	mediaSessions  map[string]*audioSession
	// ws owns authenticated Emby notification connections until shutdown.
	ws                 *wsHub
	mediaWG            sync.WaitGroup
	mediaSessionsWG    sync.WaitGroup
	hlsProxyMu         sync.Mutex
	hlsProxySessions   map[string]*hlsProxySession
	subtitleSigningKey [32]byte
	subtitleBytes      *cache.Memory
	discoverSubtitles  func(string) []subtitle.File
	r18Mu              sync.Mutex
	r18Clients         map[int64]r18ClientEntry
	r18Open            func(r18.Config) (r18Source, error)
	r18ImageHTTP       *http.Client
	r18CoverOnce       sync.Once
	r18CoverWarnings   sync.Once
	r18CoverMemory     *cache.Managed
	r18CoverFiles      *cache.Files
	cloud115Mu         sync.Mutex
	cloud115Vault      *cloud115.Vault
	cloud115Client     cloud115.Provider
	cloud115Revision   int64
	cloud115Open       func(cloud115.Tokens, func(cloud115.Tokens) error) cloud115.Provider
	cloud115PrepareMu  sync.Mutex
	cloud115Prepared   *cache.Memory
	offlineService     *offline.Service
	guangyaMu          sync.Mutex
	guangyaVault       *cloud115.Vault
	guangyaClient      cloud115.Provider
	guangyaRevision    int64
	guangyaOpen        func(cloudguangya.Tokens, func(cloudguangya.Tokens) error) cloud115.Provider
	guangyaOffline     *offline.Service
}

func (a *App) seasonNFOCache() *seasonNFOCache {
	a.seasonNFOOnce.Do(func() {
		a.seasonNFOs = newSeasonNFOCache(seasonNFOCacheLimit)
	})
	return a.seasonNFOs
}

// scanStatus 管理端可轮询的扫描进度快照。
type scanStatus struct {
	Running      bool   `json:"running"`
	LibraryIndex int    `json:"library_index"`
	Libraries    int    `json:"libraries"`
	LibraryName  string `json:"library_name"`
	Phase        string `json:"phase,omitempty"` // walk=正在遍历目录，process=正在处理候选
	Total        int    `json:"total"`
	Done         int    `json:"done"`
	Current      string `json:"current"`
	Success      int    `json:"success"`
	Pending      int    `json:"pending"`
	Incompatible int    `json:"incompatible"`
	Failed       int    `json:"failed"`
	Added        int    `json:"added"`
	Updated      int    `json:"updated"`
	Skipped      int    `json:"skipped"`
	Deleted      int    `json:"deleted"`
	StartedAt    string `json:"started_at,omitempty"`
	FinishedAt   string `json:"finished_at,omitempty"`
	Cancelled    bool   `json:"cancelled,omitempty"`
	Error        string `json:"error,omitempty"`
}

// tagEntry 图片 mtime tag 的短缓存条目（neg 表示路径不存在，TTL 更短）。
type tagEntry struct {
	tag     string
	ts      time.Time
	neg     bool
	version uint64
}

// New 强制 Redis 为缓存后端：redis_addr 必填，连接失败拒绝启动。
func New(cfg config.Config) (*App, error) {
	if cfg.RedisAddr == "" {
		return nil, errors.New("缺少 redis_addr：Redis 为必选缓存后端")
	}
	redisCache := cache.NewRedis(cfg.RedisAddr, cfg.RedisPassword, cfg.RedisDB)
	if err := redisCache.Ping(); err != nil {
		return nil, fmt.Errorf("redis 连接失败(%s): %w", cfg.RedisAddr, err)
	}
	app, err := newApp(cfg, redisCache)
	if err != nil {
		return nil, err
	}
	// 后台注册目录监听：registerTree 会 WalkDir 整棵树并逐个 Add watch，大库/慢盘同步执行会推迟 HTTP 端口监听。
	// startLibraryMonitoring 内部仅更新加锁保护的 monitors map 并向 rootCtx 下的监听 goroutine 派任务，后台执行安全。
	go app.startLibraryMonitoring()
	return app, nil
}

// newApp 供测试注入任意 cache 实现（如内存版），生产路径不走这里。
func newApp(cfg config.Config, cacheStore cache.Cache) (*App, error) {
	db, err := store.Open(cfg.DBPath)
	if err != nil {
		return nil, err
	}
	a := &App{db: db, appState: &appState{
		cfg: cfg, cache: cache.NewManaged(cacheStore), startAt: time.Now(),
		tags: make(map[string]tagEntry), nfos: newNFOCache(nfoCacheMaxEntries), probeSeen: make(map[string]probeSeenEntry), authLimiter: newAuthRateLimiter(),
		imgMeta: cache.NewMemory(imageMetaCacheSize), imgThumb: cache.NewMemoryBounded(imageThumbCacheSize, imageThumbMaxEntryBytes, imageThumbMaxBytes),
		ws:       newWSHub(),
		thumbSem: make(chan struct{}, maxThumbConcurrency), scrapeSem: make(chan struct{}, maxScrapeImageConcurrency),
	}}
	if _, err := rand.Read(a.subtitleSigningKey[:]); err != nil {
		db.Close()
		return nil, fmt.Errorf("生成字幕签名密钥失败: %w", err)
	}
	a.rootCtx, a.rootCancel = context.WithCancel(context.Background())
	ready := false
	defer func() {
		if !ready {
			a.rootCancel()
		}
	}()
	a.serverID = cfg.ServerID
	if a.serverID == "" {
		// 未显式配置则在本库生成稳定 UUID，避免重启漂移（客户端以 ServerId 识别实例）。
		a.serverID = a.db.Version("server:id")
		if a.serverID == "" {
			buf := make([]byte, 16)
			if _, err := rand.Read(buf); err == nil {
				a.serverID = hex.EncodeToString(buf)
				_ = a.db.SetKV("server:id", a.serverID)
			} else {
				a.serverID = "emby-go"
			}
		}
		// 回写配置文件，方便纳入版本管理/模板；失败不阻断启动（DB 仍是真源）。
		if err := cfg.PersistServerID(a.serverID); err != nil {
			slog.Warn("无法回写 server_id 到配置文件", "error", err)
		}
	}
	if initialized, err := db.HasAdministrator(); err != nil {
		db.Close()
		return nil, err
	} else if initialized {
		if a.adminName, err = db.AdministratorName(); err != nil {
			db.Close()
			return nil, err
		}
	}
	if cfg.Debug {
		gin.SetMode(gin.DebugMode)
	} else {
		gin.SetMode(gin.ReleaseMode)
	}
	r := gin.New()
	middlewares := []gin.HandlerFunc{securityHeaders(), gzipJSONMiddleware(), requestBodyLimit(), requestLogger()}
	if cfg.Debug {
		middlewares = append(middlewares, requestContentLogger())
	}
	// 恢复中间件在 panic 时打印堆栈，写入程序日志出口（同时保留控制台），
	// 否则崩溃信息只会留在终端、落不进日志文件。
	middlewares = append(middlewares, requestRecoveryTo(logging.AppWriter()))
	r.Use(middlewares...)
	a.router = r
	a.routes()

	// 计划任务调度器挂在常驻 rootCtx 之下：Close 取消 ctx 可中止在跑的计划任务。
	a.sched = scheduler.New(a.rootCtx, db, a.runScheduledTask)
	if err := a.sched.Reload(); err != nil {
		slog.Warn("装载计划任务失败", "error", err)
	}
	a.sched.Start()

	// 启动自检：MetaTube 不可达只告警不阻断启动（与 ffprobe 探测的做法一致）——
	// 元数据服务是外部依赖，它挂了不该让整个媒体库服务起不来。
	go a.checkScrapeBackend()
	a.offlineService = offline.New(a.rootCtx, db, a.cloudProvider)
	a.guangyaOffline = offline.NewForProvider(a.rootCtx, db, a.guangyaProvider, "光鸭", func() (string, error) {
		connection, err := db.CloudGuangyaConnection()
		return store.CloudGuangyaAccount(connection.AccountID), err
	})
	ready = true
	return a, nil
}

// checkScrapeBackend 启动时探一次 MetaTube 连通性。
func (a *App) checkScrapeBackend() {
	cfg := a.scrapeConfig()
	if strings.TrimSpace(cfg.BaseURL) == "" {
		return
	}
	ctx, cancel := context.WithTimeout(a.rootCtx, 10*time.Second)
	defer cancel()
	if err := metatube.New(cfg.BaseURL, cfg.Token, cfg.Timeout()).Health(ctx); err != nil {
		slog.Warn("启动自检：MetaTube 不可达（不影响启动，刮削任务会失败）", "url", cfg.BaseURL, "error", err)
		return
	}
	slog.Info("启动自检：MetaTube 可达", "url", cfg.BaseURL)
}

// Close 通知 WebSocket 客户端后取消 rootCtx，再停调度与后台任务并关闭数据库。
//
// 顺序很关键：计划任务与探测/刮削/扫描的 context 都挂在 rootCtx 下，
// 而 scheduler.Stop 会等正在执行的任务结束——先取消才能让在跑的扫描提前收尾，
// 否则一次大库扫描会让停机一直卡到它自然结束。
func (a *App) Close() {
	if a.ws != nil {
		a.ws.shutdown()
	}
	a.rootCancel()
	if a.offlineService != nil {
		a.offlineService.Wait()
	}
	if a.guangyaOffline != nil {
		a.guangyaOffline.Wait()
	}
	a.closeR18Clients()
	a.mediaMu.Lock()
	a.mediaMu.Unlock()
	a.mediaWG.Wait()
	a.mediaSessionsWG.Wait()
	if a.sched != nil {
		<-a.sched.Stop().Done()
	}
	a.probeTaskMu.Lock()
	if a.probeCancel != nil {
		a.probeCancel()
	}
	a.probeTaskMu.Unlock()
	a.closeLibraryMonitors()
	a.db.Close()
}
func (a *App) Handler() http.Handler { return a.router }

func (a *App) routes() {
	r := a.router

	// Web 管理前端与内部初始化端点（无 /emby 前缀）
	r.GET("/favicon.ico", a.bind((*App).favicon))
	r.HEAD("/favicon.ico", a.bind((*App).favicon))
	r.GET("/web/login.js", a.bind((*App).webAsset))
	r.GET("/web/app.js", a.bind((*App).webAsset))
	r.GET("/web/style.css", a.bind((*App).webAsset))
	r.GET("/web/vendor/artplayer.min.js", a.bind((*App).webAsset))
	registerWebUIRoutes(r, webUIFiles)
	r.GET("/api/auth/status", noStore, a.bind((*App).authStatus))
	r.GET("/api/version", noStore, a.bind((*App).buildInfo))
	r.POST("/api/auth/initialize", noStore, a.bind((*App).initialize))
	r.GET("/api/browse/libraries", a.requireAuth, noStore, a.bind((*App).browseLibraries))
	a.registerR18Routes(r)
	a.registerCloud115Routes(r)
	a.registerCloudGuangyaRoutes(r)
	// Browser image requests use the read-only session cookie.
	r.GET("/api/admin/scrape/image", a.requireAuth, a.requireAdministrator, a.bind((*App).adminScrapeImage))

	admin := r.Group("/api/admin", a.requireAuth, a.adminBoundary, noStore)
	// 管理员专用性能诊断入口：GET /api/admin/debug/pprof/{goroutine,heap,profile,...}
	pprofGroup := admin.Group("/debug/pprof")
	pprofGroup.GET("/", gin.WrapF(pprof.Index))
	pprofGroup.GET("/cmdline", gin.WrapF(pprof.Cmdline))
	pprofGroup.GET("/profile", gin.WrapF(pprof.Profile))
	pprofGroup.POST("/symbol", gin.WrapF(pprof.Symbol))
	pprofGroup.GET("/symbol", gin.WrapF(pprof.Symbol))
	pprofGroup.GET("/trace", gin.WrapF(pprof.Trace))
	pprofGroup.GET("/:name", gin.WrapF(pprof.Index))
	admin.GET("/account", a.bind((*App).account))
	admin.PUT("/account", a.bind((*App).updateAccount))
	admin.GET("/users", a.bind((*App).adminUsers))
	admin.POST("/users", a.bind((*App).createUser))
	admin.PUT("/users/:uid", a.bind((*App).editUser))
	admin.DELETE("/users/:uid", a.bind((*App).deleteUser))
	admin.GET("/libraries", a.bind((*App).adminLibraries))
	admin.GET("/libraries/:id/auto-scrape", a.bind((*App).adminLibraryAutoScrape))
	admin.PUT("/libraries/:id/auto-scrape", a.bind((*App).adminSetLibraryAutoScrape))
	admin.GET("/duplicates", a.bind((*App).adminDuplicates))
	admin.GET("/duplicates/selection", a.bind((*App).adminDuplicateSelection))
	admin.GET("/duplicates/items", a.bind((*App).adminDuplicates))
	admin.GET("/duplicates/items/:id/strm", a.bind((*App).adminDuplicateSTRM))
	admin.GET("/duplicates/items/:id/delete-preview", a.bind((*App).adminDuplicateDeletePreview))
	admin.DELETE("/duplicates/items/:id", a.bind((*App).adminDuplicateDelete))
	admin.POST("/libraries", a.bind((*App).adminAddLibrary))
	admin.PUT("/libraries/:id", a.bind((*App).adminUpdateLibrary))
	admin.GET("/shows", a.bind((*App).adminTelevision))
	admin.DELETE("/libraries/:id", a.bind((*App).adminDeleteLibrary))
	admin.POST("/scan", a.bind((*App).adminScan))
	admin.POST("/tasks/scan", a.bind((*App).adminScan))
	admin.GET("/scan/progress", a.bind((*App).adminScanProgress))
	// 媒体信息探测（与扫库相互独立）。路径用 probe/media 以区别于已有的
	// /probe——后者记录客户端调用过的未实现端点，语义完全不同。
	admin.POST("/probe/media", a.bind((*App).adminProbeMedia))
	admin.GET("/probe/media/progress", a.bind((*App).adminProbeMediaProgress))
	admin.POST("/probe/media/cancel", a.bind((*App).adminProbeMediaCancel))
	admin.POST("/reindex", a.bind((*App).adminReindex))
	admin.GET("/items", a.bind((*App).adminItems))
	admin.GET("/items/:id/detail", a.requireLibraryAccess, a.bind((*App).adminItemDetail))
	admin.DELETE("/items/:id", a.bind((*App).adminDelete))
	admin.GET("/probe", a.bind((*App).adminProbe))
	admin.DELETE("/probe", a.bind((*App).adminClearProbes))
	admin.GET("/apikeys", a.bind((*App).adminAPIKeys))
	admin.POST("/apikeys", a.bind((*App).adminCreateAPIKey))
	admin.DELETE("/apikeys/:key", a.bind((*App).adminDeleteAPIKey))
	admin.GET("/status", a.bind((*App).adminStatus))
	admin.GET("/settings", a.bind((*App).adminSettings))
	admin.GET("/config", a.bind((*App).adminConfig))
	admin.PUT("/config", a.bind((*App).adminSaveConfig))
	admin.GET("/logs", a.bind((*App).adminLogs))
	admin.GET("/metrics", a.bind((*App).adminMetrics))
	admin.GET("/tasks", a.bind((*App).adminTasks))
	// 刮削（R4）：配置 + 批量/头像任务 + 单条预览确认 + 图片代理。
	admin.GET("/scrape/settings", a.bind((*App).adminScrapeSettings))
	admin.PUT("/scrape/settings", a.bind((*App).adminSaveScrapeSettings))
	admin.POST("/scrape/test", a.bind((*App).adminScrapeTest))
	admin.GET("/actors", a.bind((*App).adminActors))
	admin.POST("/actors/import/preview", a.bind((*App).adminActorImportPreview))
	admin.POST("/actors/import", a.bind((*App).adminActorImport))
	admin.GET("/scrape/candidates", a.bind((*App).adminScrapeCandidates))
	admin.POST("/scrape/run", a.bind((*App).adminScrapeRun))
	admin.POST("/scrape/avatars", a.bind((*App).adminScrapeAvatars))
	admin.GET("/scrape/progress", a.bind((*App).adminScrapeProgress))
	admin.POST("/scrape/cancel", a.bind((*App).adminScrapeCancel))
	// 计划任务（cron）：保存/启停后调度器即时重建，无需重启。
	admin.GET("/scheduled", a.bind((*App).adminScheduledTasks))
	admin.POST("/scheduled", a.bind((*App).adminCreateScheduledTask))
	admin.POST("/scheduled/validate", a.bind((*App).adminValidateCron))
	admin.PUT("/scheduled/:id", a.bind((*App).adminUpdateScheduledTask))
	admin.DELETE("/scheduled/:id", a.bind((*App).adminDeleteScheduledTask))
	admin.POST("/scheduled/:id/toggle", a.bind((*App).adminToggleScheduledTask))
	admin.POST("/scheduled/:id/run", a.bind((*App).adminRunScheduledTask))
	admin.POST("/items/manual", a.bind((*App).adminManual))
	admin.PUT("/items/:id", a.bind((*App).adminEdit))
	admin.POST("/items/:id/reread", a.bind((*App).adminReread))
	admin.POST("/items/:id/probe", a.bind((*App).adminProbeMediaItem))
	// 单条手动刮削：预览 → 看 diff → 确认写入（无状态，取消零副作用）。
	admin.GET("/items/:id/scrape/preview", a.bind((*App).adminScrapePreview))
	admin.POST("/items/:id/scrape/inspect", a.bind((*App).adminScrapeInspect))
	admin.POST("/items/:id/scrape", a.bind((*App).adminScrapeConfirm))
	admin.POST("/items/:id/images/:kind", a.bind((*App).adminImage))

	// Emby 兼容 API：裸前缀与 /emby 前缀共用同一注册表。
	// 部分客户端以 /emby 为 base（如 https://host/emby），也有直连根路径的。
	a.registerEmby(r.Group(""))
	a.registerEmby(r.Group("/emby"))

	r.NoRoute(a.noRoute)
}

// embyRoute 一条 Emby 兼容端点；auth 为真时挂 requireAuth。
// embyRoute 声明一条 Emby 兼容路由。handle 接收 forRequest 解析后的请求级 App（携带用户身份），
// 避免 handler 绑定在启动时的基础 App（userID=1）上造成跨用户串数据。
type embyRoute struct {
	method string
	path   string
	auth   bool
	handle func(*App, *gin.Context)
}

// embyRouteTable 是启动时构造一次的全部 Emby 兼容端点表。路径按 PascalCase 写，
// 注册时会额外生成全小写变体：真实 Emby 路由大小写不敏感，不同客户端写法不一。
var embyRouteTable = []embyRoute{
	{"POST", "/Users/AuthenticateByName", false, func(app *App, c *gin.Context) { app.authenticate(c) }},
	{"POST", "/Users/:uid/Authenticate", false, func(app *App, c *gin.Context) { app.authenticateByID(c) }},
	{"GET", "/Users", true, func(app *App, c *gin.Context) { app.users(c) }},
	{"GET", "/Users/Public", false, func(app *App, c *gin.Context) { app.publicUsers(c) }},
	{"GET", "/Users/Me", true, func(app *App, c *gin.Context) { app.me(c) }},
	{"GET", "/Users/:uid", true, func(app *App, c *gin.Context) { app.userByID(c) }},
	{"GET", "/Users/:uid/Items/Latest", true, func(app *App, c *gin.Context) { app.latest(c) }},
	{"GET", "/Users/:uid/Suggestions", true, func(app *App, c *gin.Context) { app.suggestions(c) }},
	{"GET", "/System/Info/Public", false, func(app *App, c *gin.Context) { app.publicInfo(c) }},
	{"GET", "/System/Info", true, func(app *App, c *gin.Context) { app.info(c) }},
	{"GET", "/System/Configuration", true, func(app *App, c *gin.Context) { app.configuration(c) }},
	{"GET", "/System/Endpoint", true, func(app *App, c *gin.Context) { app.endpoint(c) }},
	{"GET", "/System/Ping", false, func(app *App, c *gin.Context) { app.ping(c) }},
	{"POST", "/System/Ping", false, func(app *App, c *gin.Context) { app.ping(c) }},
	{"GET", "/embywebsocket", true, func(app *App, c *gin.Context) { app.embyWebSocket(c) }},
	{"POST", "/Sessions/Playing/Ping", true, func(app *App, c *gin.Context) { app.noContent(c) }},
	{"POST", "/Sessions/Capabilities", true, func(app *App, c *gin.Context) { app.noContent(c) }},
	{"POST", "/Sessions/Capabilities/Full", true, func(app *App, c *gin.Context) { app.noContent(c) }},
	{"POST", "/Sessions/Logout", true, func(app *App, c *gin.Context) { app.logout(c) }},
	{"POST", "/Users/:uid/Policy", true, func(app *App, c *gin.Context) { app.updateUserPolicy(c) }},
	{"GET", "/DisplayPreferences/:pref", true, func(app *App, c *gin.Context) { app.displayPreferences(c) }},
	{"POST", "/DisplayPreferences/:pref", true, func(app *App, c *gin.Context) { app.displayPreferences(c) }},
	{"GET", "/System/Ext/ServerDomains", true, func(app *App, c *gin.Context) { app.serverDomains(c) }},
	{"GET", "/Items/Counts", true, func(app *App, c *gin.Context) { app.counts(c) }},
	{"GET", "/Search/Hints", true, func(app *App, c *gin.Context) { app.searchHints(c) }},
	{"GET", "/Genres", true, func(app *App, c *gin.Context) { app.genres(c) }},
	{"GET", "/Tags", true, func(app *App, c *gin.Context) { app.tagsList(c) }},
	{"GET", "/Studios", true, func(app *App, c *gin.Context) { app.studios(c) }},
	{"GET", "/Persons", true, func(app *App, c *gin.Context) { app.persons(c) }},
	{"GET", "/Genres/:name", true, func(app *App, c *gin.Context) { app.namedItemDetail(c, "Genre") }},
	{"GET", "/Persons/:name", true, func(app *App, c *gin.Context) { app.namedItemDetail(c, "Person") }},
	{"GET", "/Studios/:name", true, func(app *App, c *gin.Context) { app.namedItemDetail(c, "Studio") }},
	{"GET", "/Years", true, func(app *App, c *gin.Context) { app.years(c) }},
	{"GET", "/OfficialRatings", true, func(app *App, c *gin.Context) { app.officialRatings(c) }},
	{"GET", "/Library/VirtualFolders", true, func(app *App, c *gin.Context) { app.virtualFolders(c) }},
	{"GET", "/Library/VirtualFolders/Query", true, func(app *App, c *gin.Context) { app.virtualFoldersQuery(c) }},
	{"GET", "/Library/MediaFolders", true, func(app *App, c *gin.Context) { app.mediaFolders(c) }},
	{"GET", "/Users/:uid/Items/Resume", true, func(app *App, c *gin.Context) { app.resume(c) }},
	{"GET", "/Shows/NextUp", true, func(app *App, c *gin.Context) { app.nextUp(c) }},
	{"GET", "/Users/:uid/Shows/NextUp", true, func(app *App, c *gin.Context) { app.nextUp(c) }},
	{"GET", "/Shows/:id/Seasons", true, func(app *App, c *gin.Context) { app.televisionSeasons(c) }},
	{"GET", "/Users/:uid/Shows/:id/Seasons", true, func(app *App, c *gin.Context) { app.televisionSeasons(c) }},
	{"GET", "/Shows/:id/Episodes", true, func(app *App, c *gin.Context) { app.televisionEpisodes(c) }},
	{"GET", "/Users/:uid/Shows/:id/Episodes", true, func(app *App, c *gin.Context) { app.televisionEpisodes(c) }},
	{"GET", "/Shows/:id", true, func(app *App, c *gin.Context) { app.item(c) }},
	{"GET", "/Users/:uid/Shows/:id", true, func(app *App, c *gin.Context) { app.item(c) }},
	{"GET", "/Seasons/:id", true, func(app *App, c *gin.Context) { app.item(c) }},
	{"GET", "/Users/:uid/Seasons/:id", true, func(app *App, c *gin.Context) { app.item(c) }},
	{"GET", "/Episodes/:id", true, func(app *App, c *gin.Context) { app.item(c) }},
	{"GET", "/Users/:uid/Episodes/:id", true, func(app *App, c *gin.Context) { app.item(c) }},
	{"GET", "/Shows/:id/PlaybackInfo", true, func(app *App, c *gin.Context) { app.playback(c) }},
	{"POST", "/Shows/:id/PlaybackInfo", true, func(app *App, c *gin.Context) { app.playback(c) }},
	{"GET", "/Users/:uid/Shows/:id/PlaybackInfo", true, func(app *App, c *gin.Context) { app.playback(c) }},
	{"POST", "/Users/:uid/Shows/:id/PlaybackInfo", true, func(app *App, c *gin.Context) { app.playback(c) }},
	{"GET", "/Episodes/:id/PlaybackInfo", true, func(app *App, c *gin.Context) { app.playback(c) }},
	{"POST", "/Episodes/:id/PlaybackInfo", true, func(app *App, c *gin.Context) { app.playback(c) }},
	{"GET", "/Users/:uid/Episodes/:id/PlaybackInfo", true, func(app *App, c *gin.Context) { app.playback(c) }},
	{"POST", "/Users/:uid/Episodes/:id/PlaybackInfo", true, func(app *App, c *gin.Context) { app.playback(c) }},
	{"GET", "/Users/:uid/Views", true, func(app *App, c *gin.Context) { app.views(c) }},
	{"GET", "/Users/:uid/Items", true, func(app *App, c *gin.Context) { app.items(c) }},
	{"GET", "/Items", true, func(app *App, c *gin.Context) { app.rootItems(c) }},
	{"GET", "/Users/:uid/Items/:id", true, func(app *App, c *gin.Context) { app.item(c) }},
	{"GET", "/Users/:uid/Items/:id/SpecialFeatures", true, func(app *App, c *gin.Context) { app.specialFeatures(c) }},
	{"GET", "/Items/:id", true, func(app *App, c *gin.Context) { app.item(c) }},
	{"GET", "/Items/:id/Collections", true, func(app *App, c *gin.Context) { app.itemCollections(c) }},
	{"GET", "/Users/:uid/Items/:id/Collections", true, func(app *App, c *gin.Context) { app.itemCollections(c) }},
	{"GET", "/Items/:id/Images/:kind", false, func(app *App, c *gin.Context) { app.image(c) }},
	{"HEAD", "/Items/:id/Images/:kind", false, func(app *App, c *gin.Context) { app.image(c) }},
	{"GET", "/Items/:id/Images/:kind/:index", false, func(app *App, c *gin.Context) { app.image(c) }},
	{"HEAD", "/Items/:id/Images/:kind/:index", false, func(app *App, c *gin.Context) { app.image(c) }},
	{"GET", "/Items/:id/Images", true, func(app *App, c *gin.Context) { app.imageInfo(c) }},
	{"GET", "/Items/:id/ThumbnailSet", true, func(app *App, c *gin.Context) { app.thumbnailSet(c) }},
	{"GET", "/Items/:id/Similar", true, func(app *App, c *gin.Context) { app.similar(c) }},
	{"GET", "/Items/:id/PlaybackInfo", true, func(app *App, c *gin.Context) { app.playback(c) }},
	{"POST", "/Items/:id/PlaybackInfo", true, func(app *App, c *gin.Context) { app.playback(c) }},
	// 带用户前缀的同一端点：参考客户端（iPlay / openemby_tv / tsukimi）用的是上面那种，
	// 但真实 Emby 两种都提供，部分客户端（如 Yamby）走这种，补上不增加维护成本。
	{"GET", "/Users/:uid/Items/:id/PlaybackInfo", true, func(app *App, c *gin.Context) { app.playback(c) }},
	{"POST", "/Users/:uid/Items/:id/PlaybackInfo", true, func(app *App, c *gin.Context) { app.playback(c) }},
	{"GET", "/Videos/:id/AdditionalParts", true, func(app *App, c *gin.Context) { app.additionalParts(c) }},
	{"GET", "/Videos/:id/index.bif", true, func(app *App, c *gin.Context) { app.bifSidecar(c) }},
	{"HEAD", "/Videos/:id/index.bif", true, func(app *App, c *gin.Context) { app.bifSidecar(c) }},
	{"DELETE", "/Items/:id", true, func(app *App, c *gin.Context) { app.embyDeleteItem(c) }},
	{"DELETE", "/Users/:uid/Items/:id", true, func(app *App, c *gin.Context) { app.embyDeleteItem(c) }},
	// The handler accepts account authentication or a scoped delivery signature.
	{"GET", "/Videos/:id/:source/Subtitles/:index/Stream.:format", false, func(app *App, c *gin.Context) { app.subtitleStream(c) }},
	{"HEAD", "/Videos/:id/:source/Subtitles/:index/Stream.:format", false, func(app *App, c *gin.Context) { app.subtitleStream(c) }},
	{"GET", "/Videos/:id/:source/Subtitles/:index/:ticks/Stream.:format", false, func(app *App, c *gin.Context) { app.subtitleStream(c) }},
	{"HEAD", "/Videos/:id/:source/Subtitles/:index/:ticks/Stream.:format", false, func(app *App, c *gin.Context) { app.subtitleStream(c) }},
	{"POST", "/Videos/:id/Playback", true, func(app *App, c *gin.Context) { app.startAudioPlayback(c) }},
	{"GET", "/Videos/:id/master.m3u8", true, func(app *App, c *gin.Context) { app.audioMaster(c) }},
	{"DELETE", "/Videos/:id/Playback/:session", true, func(app *App, c *gin.Context) { app.stopAudioPlayback(c) }},
	{"PATCH", "/Videos/:id/Playback/:session", true, func(app *App, c *gin.Context) { app.touchAudioPlayback(c) }},
	{"GET", "/Episode/:id/IntroSkipperSegments", true, func(app *App, c *gin.Context) { app.emptyList(c) }},
	{"GET", "/MediaSegments/:id", true, func(app *App, c *gin.Context) { app.emptyList(c) }},
	{"POST", "/Sessions/Playing", true, func(app *App, c *gin.Context) { app.playing(c) }},
	{"POST", "/Sessions/Playing/Progress", true, func(app *App, c *gin.Context) { app.playing(c) }},
	{"POST", "/Sessions/Playing/Stopped", true, func(app *App, c *gin.Context) { app.playing(c) }},
	{"POST", "/Users/:uid/PlayedItems/:id", true, func(app *App, c *gin.Context) { app.played(c) }},
	{"DELETE", "/Users/:uid/PlayedItems/:id", true, func(app *App, c *gin.Context) { app.unplayed(c) }},
	{"POST", "/Users/:uid/FavoriteItems/:id", true, func(app *App, c *gin.Context) { app.favorite(c) }},
	{"DELETE", "/Users/:uid/FavoriteItems/:id", true, func(app *App, c *gin.Context) { app.unfavorite(c) }},
	{"POST", "/Users/:uid/FavoriteItems/:id/Delete", true, func(app *App, c *gin.Context) { app.unfavorite(c) }},
	{"POST", "/Users/:uid/Items/:id/Rating", true, func(app *App, c *gin.Context) { app.rating(c) }},
	{"DELETE", "/Users/:uid/Items/:id/Rating", true, func(app *App, c *gin.Context) { app.unrate(c) }},
	{"POST", "/Users/:uid/Items/:id/Rating/Delete", true, func(app *App, c *gin.Context) { app.unrate(c) }},
	{"POST", "/Users/:uid/Items/:id/HideFromResume", true, func(app *App, c *gin.Context) { app.hideFromResume(c) }},
}

// noStore 给动态响应加禁止缓存头。Emby 客户端会缓存「无 Cache-Control」的 JSON，
// PlaybackInfo / Items 这类响应一旦被缓存，媒体源与播放进度就不再刷新；
// 视频流的 302 与代理字节流同理，必须禁止客户端与中间层缓存。
func noStore(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
}

// registerEmby 注册全部 Emby 兼容路由，每条同时挂 PascalCase 与全小写变体。
func (a *App) registerEmby(g *gin.RouterGroup) {
	routes := embyRouteTable
	for _, route := range routes {
		routeHandle := route.handle
		handlers := []gin.HandlerFunc{normalizeEmbyQuery}
		// 图片端点除外：serveImage 自己带 public/max-age 与 ETag，挂 noStore 会把
		// 海报墙的缓存打掉（每张图全量重下）；其余 API 一律禁止缓存。
		// imageInfo（/Items/:id/Images 结尾、无斜杠）不在排除之列，走 noStore。
		if !strings.Contains(route.path, "/Images/") {
			handlers = append(handlers, noStore)
		}
		if route.auth {
			handlers = append(handlers, a.requireAuth)
		} else if strings.Contains(route.path, "/Images/:kind") {
			handlers = append(handlers, a.optionalAuth)
		}
		if route.path != "/embywebsocket" && !strings.Contains(route.path, "/Authenticate") && !strings.Contains(route.path, "/Subtitles/") && route.path != "/Users/:uid/Policy" && route.path != "/Users/:uid" {
			handlers = append(handlers, a.requireLibraryAccess)
		}
		handlers = append(handlers, func(c *gin.Context) { routeHandle(a.forRequest(c), c) })
		g.Handle(route.method, route.path, handlers...)
		if lower := strings.ToLower(route.path); lower != route.path {
			g.Handle(route.method, lower, handlers...)
		}
	}
	streams := g.Group("", a.optionalAuth, a.requireLibraryAccess)
	registerStreamRoutes(streams, a.bind((*App).stream))
	registerProxyRoutes(streams, a.bind((*App).proxyStream))
	registerTrailerRoutes(streams, a.bind((*App).trailer))
	for _, base := range []string{"/Videos/:id/hls/:session/:file", "/videos/:id/hls/:session/:file"} {
		g.GET(base, noStore, a.bind((*App).hlsResource))
	}
	for _, base := range []string{"/Videos/:id/hls-proxy/:session/:resource", "/videos/:id/hls-proxy/:session/:resource"} {
		// 随机会话 ID 作为短期播放能力；handler 会按会话所属用户重新检查权限。
		g.GET(base, noStore, a.bind((*App).hlsProxyResource))
		g.HEAD(base, noStore, a.bind((*App).hlsProxyResource))
	}
}

// registerProxyRoutes 网页播放器代理端点（透传 Range），同样注册大小写与可选扩展名。
func registerProxyRoutes(g *gin.RouterGroup, h gin.HandlerFunc) {
	for _, base := range []string{"/Videos/:id/proxy", "/videos/:id/proxy"} {
		g.GET(base, noStore, h)
		g.HEAD(base, noStore, h)
		g.GET(base+".:ext", noStore, h)
		g.HEAD(base+".:ext", noStore, h)
	}
}

// registerTrailerRoutes 详情页预告片代理端点，同样注册大小写与可选扩展名。
func registerTrailerRoutes(g *gin.RouterGroup, h gin.HandlerFunc) {
	for _, base := range []string{"/Videos/:id/trailer", "/videos/:id/trailer"} {
		g.GET(base, noStore, h)
		g.HEAD(base, noStore, h)
		g.GET(base+".:ext", noStore, h)
		g.HEAD(base+".:ext", noStore, h)
	}
}

// registerStreamRoutes 同时注册 /Videos 与 /videos 大小写，吞掉可选扩展名。
func registerStreamRoutes(g *gin.RouterGroup, h gin.HandlerFunc) {
	for _, base := range []string{"/Videos/:id/stream", "/videos/:id/stream"} {
		g.GET(base, noStore, h)
		g.HEAD(base, noStore, h)
		g.GET(base+".:ext", noStore, h)
		g.HEAD(base+".:ext", noStore, h)
	}
}

func (a *App) noRoute(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	path := c.Request.URL.Path
	if !strings.HasPrefix(path, "/api/") && !isScannerProbe(path) {
		method := c.Request.Method
		write, epoch := a.observeProbe(method+" "+path, a.probeClock())
		if write {
			_, query, _ := strings.Cut(redactRequestTarget("/?"+c.Request.URL.RawQuery), "?")
			a.persistDiagnosticProbe(method, path, query, epoch)
		}
	}
	c.JSON(404, gin.H{"error": "not found"})
}
